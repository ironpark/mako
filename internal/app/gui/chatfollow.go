package gui

import (
	"math"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
)

// latestKeeper is what a chat's feed scrolls, and keeps a reader who is at
// the latest message there. The scroll's own FollowEnd loses them in two
// ways: turns above the window that turn out shorter than estimated move it
// up by more than the feed's end moved, and a feed that grows while it is
// scrolled to its end leaves it at where the end was.
type latestKeeper struct {
	child  ggui.Widget
	scroll *widget.ScrollController
	find   *chatFinder // may be nil; what it goes to is not to be left for the latest
	// atLatest is whether the reader was at the end before a layout since
	// the last paint.
	atLatest bool
	// moving is whether an animated scroll is under way, and end the
	// feed's end before it began.
	moving bool
	end    float64
}

func (k *latestKeeper) short() bool { return k.scroll.Offset() < k.scroll.MaxOffset()-0.5 }

// Layout runs inside the scroll's, whose offset and extent are still those
// of the layout before.
func (k *latestKeeper) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	if k.scroll.MaxOffset() > 0 && !k.scroll.Animating() && !k.short() {
		k.atLatest = true
	}
	return ggui.MeasureWidget(k.child, c, env)
}

func (k *latestKeeper) Paint(dst *ggui.Canvas, r ggui.Rect) {
	dst.Paint(k.child, r)
	if !dst.TakesInput() {
		return
	}
	if k.scroll.Animating() {
		k.moving, k.atLatest = true, false
		return
	}
	keep := k.atLatest || k.moving && k.scroll.Offset() >= k.end-0.5
	k.moving, k.atLatest, k.end = false, false, k.scroll.MaxOffset()
	if !keep || !k.short() || k.find != nil && k.find.pending != nil {
		return
	}
	// After the paint, which has the offset it began with.
	if host, ok := ggui.LookupHost(); ok {
		host.Post(func() { k.scroll.JumpTo(math.Inf(1)) })
	}
}

// returnToLatest takes a chat to its latest message as the window it is in
// is come back to, when the settings ask for it.
func returnToLatest(m *model, state *chatState, scroll *widget.ScrollController) {
	host, _ := ggui.LookupHost()
	window, ok := host.(*ggui.Window)
	if !ok || window == nil {
		return
	}
	wasFocused := signal.Peek(window.Focused())
	signal.Watch(window.Focused(), func(focused bool) {
		returned := focused && !wasFocused
		wasFocused = focused
		if returned && signal.Peek(m.Prefs).ReturnToLatest {
			jumpToLatest(state, scroll)
		}
	})
}

// jumpToLatest shows a chat's latest message at once, cancelling any pending
// search seek and letting go of older pages read for a reader who scrolled back.
func jumpToLatest(state *chatState, scroll *widget.ScrollController) {
	signal.Set(state.seek, chatSeek{})
	scroll.JumpTo(math.Inf(1))
	signal.Set(state.older, chatPages{})
}
