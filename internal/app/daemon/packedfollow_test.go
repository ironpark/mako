//go:build unix

package daemon

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/mesh/p2p"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

// tapped keeps a copy of what is written to a stream between nodes.
type tapped struct {
	*p2p.Stream
	mu  sync.Mutex
	out bytes.Buffer
}

func (s *tapped) Write(b []byte) (int, error) {
	n, err := s.Stream.Write(b)
	s.mu.Lock()
	s.out.Write(b[:n])
	s.mu.Unlock()
	return n, err
}

// followed is the largest of the taps' streams with frames packed as one: its
// bytes, how many of its frames came so, and the size of what they unpack to.
func followed(t *testing.T, taps []*tapped) (wire, streamed, plain int) {
	t.Helper()
	for _, s := range taps {
		s.mu.Lock()
		b := bytes.Clone(s.out.Bytes())
		s.mu.Unlock()
		frames := 0
		for at := 0; at+4 <= len(b); {
			n := binary.BigEndian.Uint32(b[at:])
			if n&(1<<30) != 0 {
				frames++
			}
			at += 4 + int(n&^(3<<30))
		}
		if frames <= streamed {
			continue
		}
		var out bytes.Buffer
		if err := protocol.UnpackFrames(&out, bytes.NewReader(b)); err != nil {
			t.Fatal(err)
		}
		wire, streamed, plain = len(b), frames, out.Len()
	}
	return wire, streamed, plain
}

// A reply being written is told whole each time it grows. Followed from
// another node, it reaches the front-end as it was told, and crosses between
// the nodes at about the size of what is new.
func TestAReplyFollowedAcrossNodesIsNotSentWholeEachTime(t *testing.T) {
	follows := map[string]func(ctx context.Context, front, node string, t *testing.T, d *Daemon, told func(*protocol.ChatLive)){
		"watch_chat": func(ctx context.Context, _, node string, t *testing.T, d *Daemon, told func(*protocol.ChatLive)) {
			_ = dialDaemon(t, d).WatchChat(ctx, &protocol.WatchChat{NodeId: node, SessionId: "agent"}, told)
		},
		"subscribe_session": func(ctx context.Context, front, node string, t *testing.T, d *Daemon, told func(*protocol.ChatLive)) {
			_ = dialDaemon(t, d).SubscribeSession(ctx, &protocol.SubscribeSession{NodeId: node, SessionId: "agent", ClientId: front}, func(first *protocol.HostSubscribed, ev *protocol.HostEvent) error {
				if first != nil {
					told(first.GetState().GetLive())
				} else if l := ev.GetLive(); l != nil {
					told(l)
				}
				return nil
			})
		},
	}
	for name, follow := range follows {
		t.Run(name, func(t *testing.T) {
			laptop := meshDaemon(t, "laptop")
			server := meshDaemon(t, "server", p2pAddr(laptop))
			letIn(t, server, laptop)
			letIn(t, laptop, server)
			addSessionOf(t, server, "agent", "claude")
			s, _ := server.sessions.get("agent")
			log := filepath.Join(t.TempDir(), "c.jsonl")
			if err := os.WriteFile(log, []byte("{}\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			s.SetConversation("c", log)
			waitFor(t, "the server's session", func() bool { return lists(t.Context(), dialDaemon(t, laptop), "agent") })

			var mu sync.Mutex
			var taps []*tapped
			server.p2p.HandleStreams(func(s *p2p.Stream) {
				defer s.Close()
				tap := &tapped{Stream: s}
				mu.Lock()
				taps = append(taps, tap)
				mu.Unlock()
				server.serveRequests(withPeer(t.Context(), s.RemotePeer().String()), transport.NewPeerStream(tap), true, "peer stream")
			})

			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			got := make(chan *protocol.ChatLive, 256)
			go follow(ctx, "desk", server.config().NodeID, t, laptop, func(l *protocol.ChatLive) { got <- proto.CloneOf(l) })
			until := func(want string) {
				t.Helper()
				for {
					select {
					case l := <-got:
						if texts(l.GetBlocks()) == want {
							return
						}
					case <-ctx.Done():
						t.Fatalf("the front-end was not told %d bytes of the reply", len(want))
					}
				}
			}
			until("")

			hc := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "unix", server.liveSocket)
			}}}
			defer hc.CloseIdleConnections()
			token := server.liveToken("agent")
			var reply strings.Builder
			for i := range 30 {
				piece := fmt.Sprintf("Step %d reads part %d of the file and says what it found there. ", i, i*7919%1000)
				reply.WriteString(piece)
				resp, err := hc.Post("http://mako/live", "application/json", strings.NewReader(fmt.Sprintf(`{"session":"agent","token":%q,"step":"t:0","pieces":[{"k":"text","i":0,"t":%q}]}`, token, piece)))
				if err != nil {
					t.Fatal(err)
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if resp.StatusCode != http.StatusNoContent {
					t.Fatalf("the live socket answered %s", resp.Status)
				}
				until(reply.String())
			}

			mu.Lock()
			wire, streamed, plain := followed(t, taps)
			mu.Unlock()
			t.Logf("%d bytes for %d, in %d frames", wire, plain, streamed)
			if streamed < 30 {
				t.Fatalf("%d frames came packed as one stream, want every one of the reply", streamed)
			}
			if wire > plain/5 {
				t.Fatalf("%d bytes crossed for %d of frames", wire, plain)
			}
		})
	}
}
