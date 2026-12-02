package uiblock

import (
	"context"
	"errors"
	"time"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// ErrGone ends a stream whose block went.
var ErrGone = errors.New("the block went")

// View is a block as a stream sends it, at a moment: its tree, who it
// comes from and how that stands, and a channel closed when any of it
// next changes.
type View struct {
	Tree *protocol.UiNode
	// Plugin names a plugin's block's plugin; Session and Agent an
	// agent's block's session and its agent's name.
	Plugin, Session, Agent string
	Title, State, Err      string
	Chrome                 string
	Stale                  bool
	Changed                <-chan struct{}
	Gone                   bool
}

func (v View) sameAs(o View) bool {
	return v.Plugin == o.Plugin && v.Session == o.Session && v.Agent == o.Agent && v.Title == o.Title &&
		v.State == o.State && v.Err == o.Err && v.Chrome == o.Chrome && v.Stale == o.Stale
}

// followBurst is how many updates Follow sends one after another before it
// keeps to one an interval: a call that shows what it did, then what it
// loaded, goes at once, while a stream of changes is still held down.
const followBurst = 3

// Follow sends a block of the name to send, as view tells it: its tree
// whole, then the ops from each tree to the next, on average no more often
// than every, so that a burst of changes goes as one; a few in a row after
// a quiet spell go at once. It ends when ctx does, send fails, or the block
// goes, after it says so.
func Follow(ctx context.Context, name string, every time.Duration, view func() View, send func(*protocol.BlockUpdate) error) error {
	var last View
	var seq uint64
	// tokens are the updates that may go at once, refilled one an every.
	tokens, filled := float64(followBurst), time.Now()
	refill := func() {
		if every <= 0 {
			tokens = followBurst
			return
		}
		now := time.Now()
		tokens = min(followBurst, tokens+float64(now.Sub(filled))/float64(every))
		filled = now
	}
	for {
		v := view()
		upd := &protocol.BlockUpdate{Block: name, Plugin: v.Plugin, SessionId: v.Session, Agent: v.Agent,
			Title: v.Title, State: v.State, Error: v.Err, Chrome: v.Chrome, Stale: v.Stale, Gone: v.Gone}
		switch {
		case seq == 0 || last.Tree == nil && v.Tree != nil:
			upd.Tree = v.Tree
		case v.Tree != nil && v.Tree != last.Tree:
			upd.Ops = protocol.DiffUi(last.Tree, v.Tree)
		}
		if seq == 0 || upd.Tree != nil || len(upd.Ops) > 0 || !v.sameAs(last) || v.Gone {
			seq++
			upd.Seq = seq
			if err := send(upd); err != nil {
				return err
			}
			last = v
			refill()
			tokens--
		}
		if v.Gone {
			return ErrGone
		}
		select {
		case <-v.Changed:
		case <-ctx.Done():
			return ctx.Err()
		}
		refill()
		if tokens < 1 {
			wait := time.Duration((1 - tokens) * float64(every))
			select {
			case <-time.After(wait):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
	}
}
