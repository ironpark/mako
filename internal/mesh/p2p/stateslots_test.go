package p2p

import (
	"context"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/mesh/meshstate"
)

// A stream a peer opened and gave up looks open to this host for as long as it
// waits for a state on it. They must not hold up those the peer sends after.
func TestStreamsGivenUpHoldUpNoState(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	a, b := newHost(t), newHost(t)
	received := make(chan string, 1)
	a.HandleState(func(_ Peer, data []byte) { received <- string(data) })
	letIn(t, a, b)
	letIn(t, b, a)
	if err := b.Ensure(ctx, a.ID().String(), a.Addrs()); err != nil {
		t.Fatal(err)
	}
	for range maxStateHandlersPerSession {
		c, err := b.dest.DialStream(ctx, net.JoinHostPort(a.ID().String(), strconv.Itoa(portState)))
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
	}
	waitFor(t, "a to wait on the streams given up", func() bool {
		sess := a.getControl(b.ID())
		if sess == nil {
			return false
		}
		sess.stateSlots.mu.Lock()
		defer sess.stateSlots.mu.Unlock()
		return len(sess.stateSlots.held) == maxStateHandlersPerSession
	})

	if err := b.SendState(ctx, a.ID(), meshstate.New([]byte("news"))); err != nil {
		t.Fatalf("send past the streams given up: %v", err)
	}
	select {
	case got := <-received:
		if got != "news" {
			t.Fatalf("received %q", got)
		}
	case <-ctx.Done():
		t.Fatal("the state did not come")
	}
}

func TestStateSlots(t *testing.T) {
	conn := func() net.Conn {
		c, far := net.Pipe()
		t.Cleanup(func() { c.Close(); far.Close() })
		return c
	}
	closed := func(c net.Conn) bool { return c.SetDeadline(time.Time{}) != nil }

	var s stateSlots
	busy, silent, next := conn(), conn(), conn()
	if !s.take(busy, true) || !s.take(silent, true) || !s.heard(busy) {
		t.Fatal("a free slot was not given")
	}
	if !s.take(next, true) || !closed(silent) || closed(busy) {
		t.Fatal("the silent stream did not give way, or the one heard did")
	}
	// The one that gave way neither goes on nor frees the slot it gave.
	if s.heard(silent) {
		t.Fatal("a stream goes on without a slot")
	}
	s.free(silent)
	if !s.heard(next) || s.take(conn(), true) {
		t.Fatal("more streams than slots")
	}
	s.free(busy)
	if !s.take(conn(), false) {
		t.Fatal("a slot given back was not free")
	}
}
