package daemon

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/mesh/meshstate"
	"github.com/ironpark/mako/internal/mesh/p2p"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

// mutePeer is a node of a's mesh, let in both ways, that welcomes each
// request stream and then does as answer says with the request: nothing,
// for a node that took a request and is not heard of again.
func mutePeer(ctx context.Context, t *testing.T, a *Daemon, name string, answer func(*transport.Stream, *protocol.Envelope)) *p2p.Host {
	t.Helper()
	host, err := p2p.New(ctx, p2p.Config{Dir: t.TempDir(), Host: "127.0.0.1", NoNAT: true, LANOnly: true,
		Node: name, Name: name, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { host.Close() })
	if err := a.p2p.Keys().Add(host.Key(), name); err != nil {
		t.Fatal(err)
	}
	a.p2p.Reconsider()
	if err := host.Keys().Add(a.p2p.Key(), "a"); err != nil {
		t.Fatal(err)
	}
	host.Reconsider()
	host.HandleStreams(func(s *p2p.Stream) {
		defer s.Close()
		stream := transport.NewPeerStream(s)
		env, err := stream.Recv()
		if err != nil || env.Type() != protocol.TypeHello {
			return
		}
		if stream.Send(protocol.TypeWelcome, env.GetId(), &protocol.Welcome{Node: &protocol.Node{Id: name, Name: name}}) != nil {
			return
		}
		req, err := stream.Recv()
		if err != nil {
			return
		}
		answer(stream, req)
	})
	if err := host.Ensure(ctx, a.peerID(), a.p2p.Addrs()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "trust both ways with "+name, func() bool {
		ours, ok := a.p2p.Peer(host.ID().String())
		theirs, known := host.Peer(a.peerID())
		return ok && ours.Trusts && ours.TrustedBy && known && theirs.Trusts && theirs.TrustedBy
	})
	state, err := proto.Marshal(&protocol.NodeState{Node: &protocol.Node{
		Id: name, Name: name, Revision: protocol.Revision, PeerId: host.ID().String(), Multiaddrs: host.Addrs(),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := host.SendState(ctx, a.p2p.ID(), meshstate.New(state)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "a's record of "+name, func() bool {
		n, err := a.node(name)
		return err == nil && n.GetPeerId() != ""
	})
	return host
}

// A request passed on to a node that takes it and does not answer fails by
// its asker's bound, which the asker's own "context deadline exceeded" says
// nothing of. The daemon passing it on keeps a margin of the bound to say
// which node did not answer, and the asker hears that while it still waits.
func TestARequestNotAnsweredSaysWhichNodeDidNot(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	a := meshDaemon(t, "a")
	var within atomic.Int64
	mutePeer(ctx, t, a, "mute", func(_ *transport.Stream, req *protocol.Envelope) {
		within.Store(int64(transport.Within(req)))
		<-ctx.Done() // takes the request, and is not heard of again
	})
	c := dialDaemon(t, a)

	const bound = 4 * time.Second // of which the daemon keeps 400ms to answer in
	asked, stop := context.WithTimeout(ctx, bound)
	defer stop()
	began := time.Now()
	_, err := c.ReadChat(asked, &protocol.ReadChat{NodeId: "mute", SessionId: "s"})
	took := time.Since(began)
	node, stage, why, ok := protocol.NodeUnreachableOf(err)
	if !ok || node != "mute" || stage != protocol.ReachReply || why != "" {
		t.Fatalf("a request never answered failed after %v by %v, want mute not answering in time", took, err)
	}
	if asked.Err() != nil {
		t.Fatalf("the daemon said so after %v, past the asker's own %v", took, bound)
	}
	if !strings.Contains(err.Error(), "mute did not answer in time") || strings.Contains(err.Error(), "deadline") {
		t.Fatalf("the failure reads %q", err)
	}
	// The node is told to answer sooner than the asker waits, so what it
	// says of a node past it is heard as well.
	if got := time.Duration(within.Load()); got <= 0 || got >= bound {
		t.Fatalf("the node was given %v to answer in, the asker's whole %v", got, bound)
	}
}

// What the node itself answers, an error too, is passed on as it said it:
// it was reached.
func TestANodesOwnErrorIsNotUnreachable(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	a := meshDaemon(t, "a")
	mutePeer(ctx, t, a, "curt", func(s *transport.Stream, req *protocol.Envelope) {
		_ = protocol.WriteError(s, req.GetId(), errors.New(`unknown session "s"`))
	})
	c := dialDaemon(t, a)
	asked, stop := context.WithTimeout(ctx, 10*time.Second)
	defer stop()
	_, err := c.ReadChat(asked, &protocol.ReadChat{NodeId: "curt", SessionId: "s"})
	if err == nil || protocol.HasCode(err, protocol.CodeNodeUnreachable) {
		t.Fatalf("a node's own error: %v, want it as the node said it", err)
	}
	// Passed on by one daemon, it is marked once as a daemon's answer.
	if got, want := err.Error(), `remote: unknown session "s"`; got != want {
		t.Fatalf("a node's own error reads %q, want %q", got, want)
	}
}

// A node that goes while it holds a request ends the stream the request
// went on: the asker is told which node went, not left with a stream that
// closed on it.
func TestANodeGoneBeforeItAnswersIsSaid(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	a := meshDaemon(t, "a")
	mutePeer(ctx, t, a, "quitter", func(*transport.Stream, *protocol.Envelope) {}) // closes the stream unanswered
	c := dialDaemon(t, a)
	asked, stop := context.WithTimeout(ctx, 10*time.Second)
	defer stop()
	_, err := c.ReadChat(asked, &protocol.ReadChat{NodeId: "quitter", SessionId: "s"})
	node, stage, why, ok := protocol.NodeUnreachableOf(err)
	if !ok || node != "quitter" || stage != protocol.ReachReply || why == "" {
		t.Fatalf("a request whose node closed the stream on it: %v, want no answer from quitter and why", err)
	}
}

// A node that is known and gone is not linked to: the asker is told there
// is no link to it, within its bound.
func TestARequestToANodeThatIsGoneSaysThereIsNoLink(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	a := meshDaemon(t, "a")
	host := mutePeer(ctx, t, a, "gone", func(*transport.Stream, *protocol.Envelope) {})
	c := dialDaemon(t, a)
	host.Close()
	waitFor(t, "the link to the node to go", func() bool { return !a.p2p.Connected(host.ID().String()) })

	const bound = 4 * time.Second
	asked, stop := context.WithTimeout(ctx, bound)
	defer stop()
	_, err := c.ReadChat(asked, &protocol.ReadChat{NodeId: "gone", SessionId: "s"})
	node, stage, _, ok := protocol.NodeUnreachableOf(err)
	if !ok || node != "gone" || stage != protocol.ReachLink {
		t.Fatalf("a request to a node that is gone: %v, want no link to gone", err)
	}
	if asked.Err() != nil {
		t.Fatalf("the daemon said so past the asker's own %v", bound)
	}
}
