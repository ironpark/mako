package meshreach

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/mesh/p2p"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// The margin a daemon keeps of a request's time is a part of it, never the
// whole, and at most a second of a long one.
func TestMargin(t *testing.T) {
	for _, tc := range []struct{ left, want time.Duration }{
		{10 * time.Second, time.Second},
		{2 * time.Minute, time.Second},
		{2 * time.Second, 200 * time.Millisecond},
		{10 * time.Millisecond, time.Millisecond},
		{0, 0},
		{-time.Second, 0},
	} {
		if got := Margin(tc.left); got != tc.want {
			t.Errorf("Margin(%v) = %v, want %v", tc.left, got, tc.want)
		}
	}
}

// Each daemon along a chain gives the next less than it was given, so the
// one nearest a failure says so before any behind it gives up; an asker
// that set no bound is given the daemon's own.
func TestBoundShrinksAlongAChain(t *testing.T) {
	asked, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	ctx, last := asked, 10*time.Second
	for hop := range 4 {
		var stop context.CancelFunc
		ctx, stop = Bound(ctx, time.Minute)
		defer stop()
		deadline, _ := ctx.Deadline()
		left := time.Until(deadline)
		if left >= last || left < last*8/10 {
			t.Fatalf("daemon %d gives %v of the %v it was given", hop+1, left, last)
		}
		last = left
	}

	ctx, stop := Bound(context.Background(), time.Minute)
	defer stop()
	deadline, ok := ctx.Deadline()
	if left := time.Until(deadline); !ok || left > time.Minute || left < 59*time.Second {
		t.Fatalf("an asker that set no bound is given %v, want the daemon's minute", left)
	}
}

// How far a stream got to a peer is how far the request got to the node,
// told with the peer's cause and not the words p2p wrapped it in.
func TestUnreachedTellsTheStageTheStreamFailedAt(t *testing.T) {
	to := &protocol.Node{Id: "n1", Name: "Studio"}
	for _, tc := range []struct {
		err   error
		stage string
		why   string
	}{
		{&p2p.OpenError{Stage: p2p.StageLink, Err: context.DeadlineExceeded}, protocol.ReachLink, ""},
		{&p2p.OpenError{Stage: p2p.StageTrust, Err: p2p.ErrIntroTimeout}, protocol.ReachTrust, ""},
		{&p2p.OpenError{Stage: p2p.StageStream, Err: errors.New("refused")}, protocol.ReachStream, "refused"},
		{fmt.Errorf("hail: %w", io.ErrClosedPipe), protocol.ReachReply, "hail: io: read/write on closed pipe"},
	} {
		node, stage, why, ok := protocol.NodeUnreachableOf(Unreached(nil, to, protocol.ReachReply, tc.err))
		if !ok || node != "Studio" || stage != tc.stage || why != tc.why {
			t.Errorf("%v is told as %q %q %q %v, want Studio %q %q", tc.err, node, stage, why, ok, tc.stage, tc.why)
		}
	}
	if node, _, _, _ := protocol.NodeUnreachableOf(Unreached(nil, &protocol.Node{Id: "n1"}, protocol.ReachLink, io.EOF)); node != "n1" {
		t.Errorf("a node without a name is told as %q, want its ID", node)
	}
	// One given up, its asker gone, stays what it was: a stream that
	// closed, which no error is written to.
	gone := &p2p.OpenError{Stage: p2p.StageLink, Err: context.Canceled}
	if err := Unreached(nil, to, protocol.ReachReply, gone); !errors.Is(err, context.Canceled) || Answered(err) {
		t.Errorf("a request given up is told as %v", err)
	}
	if !Answered(&protocol.CodedError{Message: "remote: unknown session"}) || Answered(io.EOF) {
		t.Error("a node's own answer is not told from a stream that failed")
	}
}
