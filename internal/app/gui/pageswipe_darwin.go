//go:build darwin && !ios

package gui

import (
	"math"

	"github.com/ebitengine/purego/objc"
	"github.com/ironpark/ggui"
	"github.com/ironpark/ggwd"
)

// webSwipe is the gesture over a web view, as AppKit tells of it.
type webSwipe struct {
	intent swipeIntent
	taken  bool // the page's, and not the web view's
}

// NSEventPhase
const (
	nsPhaseBegan     = 1 << 0
	nsPhaseChanged   = 1 << 2
	nsPhaseEnded     = 1 << 3
	nsPhaseCancelled = 1 << 4
)

// scroll takes the next scroll of the gesture, over is whether it is over
// the page's web view, and reports whether to keep it from the web view.
// It calls send with those of a swipe.
func (g *webSwipe) scroll(d ggui.Point, phase, momentum uint, over func() bool, send func(x float64, phase ggui.ScrollPhase)) bool {
	switch {
	case momentum != 0:
		return g.taken // what a swipe threw is no scroll of the web view's
	case phase&nsPhaseBegan != 0:
		*g = webSwipe{}
	case phase&(nsPhaseEnded|nsPhaseCancelled) != 0:
		if g.taken {
			send(0, ggui.ScrollPhaseEnded)
		}
		return g.taken
	case phase&nsPhaseChanged == 0:
		return false // a wheel, or fingers at rest
	}
	if g.taken {
		send(d.X, ggui.ScrollPhaseChanged)
		return true
	}
	g.intent.add(d)
	g.intent.judge()
	if !g.intent.across || !over() {
		return false
	}
	g.taken = true
	send(g.intent.x, ggui.ScrollPhaseBegan)
	return true
}

// watchPageSwipe hands s the swipes over a web view in its page. The system
// gives a web view its scrolls past ggui, so AppKit's own are watched, on
// its thread.
func watchPageSwipe(m *model, s *pageSwipe) func() {
	const scrollWheelMask = uint64(1) << 22
	var token objc.ID
	ggwd.RunOnMainThread(func() {
		var g webSwipe
		handler := objc.NewBlock(func(_ objc.Block, event objc.ID) objc.ID {
			if !objc.Send[bool](event, objc.RegisterName("hasPreciseScrollingDeltas")) {
				return event
			}
			d := ggui.Pt(objc.Send[float64](event, objc.RegisterName("scrollingDeltaX")), objc.Send[float64](event, objc.RegisterName("scrollingDeltaY")))
			took := g.scroll(d, objc.Send[uint](event, objc.RegisterName("phase")), objc.Send[uint](event, objc.RegisterName("momentumPhase")),
				func() bool { return overPageWeb(event, s.page.Load()) },
				func(x float64, phase ggui.ScrollPhase) { m.post(func() { s.overWeb(x, phase) }) })
			if took {
				return 0
			}
			return event
		})
		defer handler.Release()
		token = objc.ID(objc.GetClass("NSEvent")).Send(objc.RegisterName("addLocalMonitorForEventsMatchingMask:handler:"), scrollWheelMask, handler)
	})
	return func() {
		if token != 0 {
			ggwd.RunOnMainThread(func() { objc.ID(objc.GetClass("NSEvent")).Send(objc.RegisterName("removeMonitor:"), token) })
		}
	}
}

// overPageWeb reports whether event is over a web view at page. Another
// window's is told apart by the window's size, and what ggui draws over a
// web view by AppKit, which finds that first.
func overPageWeb(event objc.ID, page *pageArea) bool {
	window := event.Send(objc.RegisterName("window"))
	web := objc.GetClass("WKWebView")
	if page == nil || window == 0 || web == 0 {
		return false
	}
	content := window.Send(objc.RegisterName("contentView"))
	size := objc.Send[nsRect](content, objc.RegisterName("bounds")).Size
	at := objc.Send[nsPoint](event, objc.RegisterName("locationInWindow"))
	if math.Abs(size.W-page.size.W) > 1 || math.Abs(size.H-page.size.H) > 1 || !page.rect.Contains(ggui.Pt(at.X, size.H-at.Y)) {
		return false
	}
	// The frame view's coordinates are the window's.
	view := content.Send(objc.RegisterName("superview")).Send(objc.RegisterName("hitTest:"), at)
	for ; view != 0; view = view.Send(objc.RegisterName("superview")) {
		if objc.Send[bool](view, objc.RegisterName("isKindOfClass:"), web) {
			return true
		}
	}
	return false
}
