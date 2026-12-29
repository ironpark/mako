// Package meshreach is what the daemons that pass a request on to another
// node share of it: how long the node is given to answer, and how a request
// that failed on its way is told to its asker.
package meshreach

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/ironpark/mako/internal/mesh/p2p"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// Margin is the part of the time left to a request passed on that its
// passer keeps to itself, to say how the request failed while its asker
// still waits: a tenth of it, a second at most.
//
// The asker's bound, passed on whole, ends at the asker and at the passer
// in the same instant, and which is heard is a race the asker wins: it
// reads "context deadline exceeded" of its own, and the passer's account,
// which node and how far the request got, is written to a stream nobody
// reads. Each daemon along a chain keeps its margin of what it was given,
// so the one nearest the failure is the one heard.
func Margin(left time.Duration) time.Duration {
	return min(max(left, 0)/10, time.Second)
}

// Bound is ctx as a request passed on is bounded: by ctx's deadline less
// this daemon's Margin of what is left to it, or by unbounded from now for
// an asker that set none, as an older front-end.
func Bound(ctx context.Context, unbounded time.Duration) (context.Context, context.CancelFunc) {
	deadline, ok := ctx.Deadline()
	if !ok {
		return context.WithTimeout(ctx, unbounded)
	}
	return context.WithDeadline(ctx, deadline.Add(-Margin(time.Until(deadline))))
}

// Unreached is a request that failed on its way to the node to, at stage or
// at the one err names (p2p.OpenError), as its asker is told: which node,
// and how far the request got (protocol.NodeUnreachable). One given up, its
// asker gone, is told to nobody, and stays what it was. What the asker is
// told is brief, time that ran out being only that: all err said is logged.
func Unreached(log *slog.Logger, to *protocol.Node, stage string, err error) error {
	if errors.Is(err, context.Canceled) {
		return err
	}
	if failed, ok := errors.AsType[*p2p.OpenError](err); ok {
		switch failed.Stage {
		case p2p.StageLink:
			stage = protocol.ReachLink
		case p2p.StageTrust:
			stage = protocol.ReachTrust
		default:
			stage = protocol.ReachStream
		}
		err = failed.Err
	}
	name := to.GetName()
	if name == "" {
		name = to.GetId()
	}
	if log != nil {
		log.Debug("a request did not reach its node", "node", name, "stage", stage, "err", err)
	}
	return protocol.NodeUnreachable(name, stage, err)
}

// Answered reports whether err, a request's of a node, is what the node
// itself answered: it was reached, and its error is passed on as it is.
func Answered(err error) bool {
	_, ok := errors.AsType[*protocol.CodedError](err)
	return ok
}
