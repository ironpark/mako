package gui

import (
	"math"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
)

// latestKeeper is what a chat's feed scrolls, and keeps a reader who is at
// the latest message there. The scroll's own FollowEnd loses them in three
// ways: turns above the window that turn out shorter than estimated move it
// up by more than the feed's end moved, a feed that grows while it is
// scrolled to its end leaves it at where the end was, and the least nudge
// of a trackpad, a pixel up, counts as having left.
type latestKeeper struct {
	child  ggui.Widget
	scroll *widget.ScrollController
	find   *chatFinder // may be nil; what it goes to is not to be left for the latest
	// back is how far the reader is from the latest by their own scrolling,
	// without what came below them since. Nearer than toLatestFar they are
	// still reading the latest.
	back float64
	// offset is the scroll's at the last paint, and painted that no layout
	// ran since: what moved it by the next one is the reader, or a jump.
	offset  float64
	painted bool
	shown   bool      // painted at all, so back is known
	movedAt time.Time // when they last moved
	// sawScroll / lastTrackpad distinguish precise trackpad nudges from
	// discrete mouse-wheel notches or programmatic jumps: only a trackpad
	// nudge snaps back when less than followSnap from the end.
	sawScroll    bool
	lastTrackpad bool
	wheel        bool // the last scroll was a wheel's, which is meant as leaving
	fingers      bool // on the trackpad, in a scroll
	// moving is whether an animated scroll is under way, and end the
	// feed's end before it began.
	moving bool
	end    float64
}

// followPause is how long a reader near the latest has stopped scrolling
// before they are taken back to it, so that a scroll away is not fought.
const followPause = 250 * time.Millisecond

// followSnap is how near the latest a reader is taken back to it with
// nothing new below: about a row, which would stay cut off at the feed's
// foot for as long as the agent is at a long call.
const followSnap = 48

// HandlePointerWithin observes scrolls over the feed without consuming them so
// latestKeeper knows whether the latest move came from a trackpad gesture and
// releases any explicit find/jump anchor once the reader scrolls.
func (k *latestKeeper) HandlePointerWithin(ev ggui.PointerEvent) bool {
	if ev.Kind == ggui.PointerScroll {
		k.sawScroll = true
		k.lastTrackpad = ev.ScrollPixels
		if ev.Scroll.Y != 0 {
			k.wheel = !ev.ScrollPixels
		}
		lifted := k.fingers && !fingersMove(ev.ScrollPhase)
		if k.fingers = fingersMove(ev.ScrollPhase); lifted {
			ggui.RepaintAll() // a lift moves nothing, and Paint is to take a nudge back
		}
		if k.find != nil {
			k.find.pinned = false
		}
	}
	return false
}

// feedScrolls has keeper hear what scrolls the feed in child. It is around the
// scroll, as the rest of a trackpad's gesture goes to the scroll that took its
// start, past what is inside.
type feedScrolls struct {
	child  ggui.Widget
	keeper *latestKeeper
}

func (f *feedScrolls) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	return ggui.MeasureWidget(f.child, c, env)
}

func (f *feedScrolls) Paint(dst *ggui.Canvas, r ggui.Rect) {
	dst.HitWithin(r, f.keeper)
	dst.Paint(f.child, r)
}

// Layout runs inside the scroll's, whose offset is still the one the reader
// left it at.
func (k *latestKeeper) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	if k.painted {
		k.painted = false
		if by := k.scroll.Offset() - k.offset; by != 0 {
			if !k.sawScroll {
				k.lastTrackpad = false
			}
			k.back = max(k.back-by, 0)
			k.movedAt = ggui.FrameTime()
		}
		k.sawScroll = false
	}
	return ggui.MeasureWidget(k.child, c, env)
}

func (k *latestKeeper) Paint(dst *ggui.Canvas, r ggui.Rect) {
	dst.Paint(k.child, r)
	if !dst.TakesInput() {
		return
	}
	k.offset, k.painted = k.scroll.Offset(), true
	short := k.scroll.MaxOffset() - k.offset
	if !k.shown || k.back >= toLatestFar || short < k.back {
		k.shown, k.back = true, short
	}
	if k.scroll.Animating() {
		k.moving = true
		return
	}
	if k.moving && k.offset >= k.end-0.5 {
		k.back = 0
	}
	k.moving, k.end = false, k.scroll.MaxOffset()
	if short <= 0.5 {
		k.lastTrackpad, k.wheel = false, false
		if k.find != nil && k.find.pending == nil {
			k.find.pinned = false
		}
		return
	}
	if k.wheel && k.back > 0 {
		k.back = short // what comes below them now is more to have left
		return
	}
	grown := short > k.back+0.5
	canSnap := k.lastTrackpad && !k.fingers && short < followSnap
	pinned := k.find != nil && (k.find.pending != nil || k.find.pinned)
	if !grown && !canSnap || k.back >= toLatestFar || pinned {
		return
	}
	if until := k.movedAt.Add(followPause); k.back > 0 && ggui.FrameTime().Before(until) {
		ggui.WakeAt(until)
		return
	}
	// After the paint, which has the offset it began with.
	if host, ok := ggui.LookupHost(); ok {
		host.Post(func() {
			if grown {
				k.scroll.JumpTo(math.Inf(1))
			} else {
				k.scroll.ScrollTo(math.Inf(1))
			}
		})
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
