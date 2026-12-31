package p2p

import (
	"context"
	"fmt"
	"log/slog"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/ironpark/mako/internal/mesh/meshstate"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// said is a state of a node with a session titled title, as of now.
func said(title string) *meshstate.State {
	now := timestamppb.Now()
	return meshstate.NewEncoder(slog.New(slog.DiscardHandler)).Encode(meshstate.Full, &protocol.NodeState{
		Node:     &protocol.Node{Id: "n", LastSeen: now},
		Peers:    []*protocol.Node{{Id: "p", LastSeen: now}},
		Sessions: []*protocol.SessionInfo{{Id: "s", NodeId: "n", Title: title}},
	})
}

// States go over one stream, one that says nothing new does not go, and one
// whose stream broke goes over another.
func TestAStreamIsKeptForStatesWithNews(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	a, b, got := linked(t, ctx)
	sess := b.getControl(a.ID())
	kept := func() any {
		sess.sentMu.Lock()
		defer sess.sentMu.Unlock()
		return sess.out
	}
	sendAndTake(t, ctx, b, a.ID(), got, said("0"))
	first := kept()
	if first == nil {
		t.Fatal("no stream was kept")
	}
	for i := 1; i < 5; i++ {
		sendAndTake(t, ctx, b, a.ID(), got, said(fmt.Sprint(i)))
		seq := sess.sentLast().seq
		if err := b.SendState(ctx, a.ID(), said(fmt.Sprint(i))); err != nil {
			t.Fatal(err)
		}
		if kept() != first || sess.sentLast().seq != seq || len(got) != 0 {
			t.Fatalf("state %d: another stream was opened, or a state without news sent", i)
		}
	}
	resetConn(sess.out)
	sendAndTake(t, ctx, b, a.ID(), got, said("after"))
	if c := kept(); c == nil || c == first {
		t.Fatal("no new stream was kept")
	}

	// What a peer let in was sent over goes when it no longer is.
	if err := b.SendStateFor(ctx, a.ID(), true, said("private")); err != nil {
		t.Fatal(err)
	}
	b.shutTrusted(a.ID())
	if _, sent := b.sendKept(ctx, a.ID(), sess, false, b.nextStateSeq(), 0, said("later").Whole()); sent {
		t.Fatal("the stream outlived the trust it was used by")
	}
}

// A peer of a build that keeps no streams is sent each state, on a stream of
// its own.
func TestAPeerThatKeepsNoStatesIsSentEach(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	a, b := newHost(t), newHost(t)
	a.trust.self.KeepsStates = false
	got := make(chan []byte, 8)
	a.HandleState(func(_ Peer, data []byte) { got <- data })
	letIn(t, a, b)
	letIn(t, b, a)
	if err := b.Ensure(ctx, a.ID().String(), a.Addrs()); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		sendAndTake(t, ctx, b, a.ID(), got, said("same"))
		if s := b.getControl(a.ID()); s.out != nil || s.stillHolds() != nil {
			t.Fatal("a stream was kept, or a ping has the number of the state")
		}
	}
}

// The last state is said again as long as the peer's daemon says it holds, and
// no longer though the link lives.
func TestAStateIsSaidAgainWhileItHolds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		link := func() *ctrlSession {
			return &ctrlSession{stateNotify: make(chan struct{}, 1), closed: make(chan struct{}), created: time.Now()}
		}
		from, to := link(), link()
		tr := newTrust(NewKeys(t.TempDir()), NewSSHKeys(""), intro{Node: "local"}, nil, slog.New(slog.DiscardHandler))
		done := make(chan struct{})
		close(done)
		tr.peers["peer"] = &trustState{sess: to, done: done, peer: Peer{ID: "peer", Node: "n", Trusts: true, TrustedBy: true, KeepsStates: true}}
		to.remote = "peer"
		var heard atomic.Int32
		h := &Host{trust: tr, done: make(chan struct{})}
		h.stateHandler = func(Peer, []byte) { heard.Add(1) }
		go h.consumeStates(to)

		st := said("x")
		from.answered(1, st, to.takeState(packedState{seq: 1, packed: st.Whole()}))
		// Its daemon has its state sent every 5 s for a while; its host pings
		// every 15 s all along, as the link has it.
		run := func(d time.Duration, daemon bool) int32 {
			before := heard.Load()
			for i := range int(d / time.Second) {
				time.Sleep(time.Second)
				from.lastTrafficNano.Store(time.Now().UnixNano())
				if daemon && i%5 == 4 && !from.quiet(said("x")) {
					t.Fatal("a state without news was to be sent")
				}
				if i%15 == 14 {
					to.pinged(from.stillHolds())
				}
			}
			synctest.Wait()
			return heard.Load() - before
		}
		if n := run(45*time.Second, true); n < 8 || n > 10 {
			t.Fatalf("the state was said %d times in 45 s", n)
		}
		if run(45*time.Second, false); run(60*time.Second, false) != 0 {
			t.Fatal("the state of a daemon that stopped is still said again")
		}
		if from.quiet(said("x")) {
			t.Fatal("no state is sent after a minute")
		}
		close(to.closed)
	})
}
