package gui

import (
	"math"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/blockview"
	"github.com/ironpark/mako/internal/app/gui/surface"
)

// The wheel turned with ⌘ held, anywhere on the window's page, moves between
// spaces: down or to the right the next, up or to the left the one before. It
// is ⌘ on every platform: elsewhere Ctrl and the wheel are the terminal
// programs'. A block that zooms on it keeps it.
const (
	// spaceWheelRest is the least time between two spaces, so a wheel spun
	// fast goes through them one by one.
	spaceWheelRest = 120 * time.Millisecond
	// spaceWheelPixels is how far a scroll told in pixels goes for a space:
	// less than a notch of a mouse whose driver smooths its wheel.
	// spaceWheelFingers is how far fingers on a trackpad do.
	spaceWheelPixels  = 24
	spaceWheelFingers = 80
)

// spaceWheel tells the scrolls that move between spaces from the others. A
// trackpad's gesture is one or the other from its start to the end of its
// momentum, so ⌘ pressed for a shortcut while a list still rolls moves
// nothing, and ⌘ let go first does not scroll what is under the pointer.
type spaceWheel struct {
	move func(by int)
	zoom blockview.WheelZoom // the blocks that keep it

	fingers bool      // a trackpad's gesture is under way
	taken   bool      // the latest gesture is this one's
	sum     float64   // pixels gone toward the next space
	last    time.Time // the latest scroll of this one's
	moved   time.Time // the latest move
}

func (s *spaceWheel) scroll(ev ggui.PointerEvent) bool {
	held := ev.Mods == ggui.Mods{Meta: true}
	switch ev.ScrollPhase {
	case ggui.ScrollPhaseMomentum, ggui.ScrollPhaseMomentumEnded:
		return s.taken
	case ggui.ScrollPhaseNone:
		if !held || s.zoom.Zooms() {
			return false
		}
	default:
		// A slow frame may bring a whole gesture as its lift.
		if ev.ScrollPhase == ggui.ScrollPhaseBegan || !s.fingers && ev.Scroll != (ggui.Point{}) {
			s.taken, s.sum = held && !s.zoom.Zooms(), 0
		}
		s.fingers = ev.ScrollPhase != ggui.ScrollPhaseEnded
		if !s.taken || !held {
			return s.taken
		}
	}
	far := 0.0 // a wheel's notch, whatever the system made of its speed
	if ev.ScrollPixels {
		far = pick(ev.ScrollPhase == ggui.ScrollPhaseNone, float64(spaceWheelPixels), spaceWheelFingers)
	}
	s.turn(ev.Scroll.X+ev.Scroll.Y, far)
	return true
}

// turn moves a space once the scrolls of one way have come to far.
func (s *spaceWheel) turn(d, far float64) {
	now := ggui.ClockTime()
	if now.Sub(s.last) > swipeGap || s.sum*d < 0 {
		s.sum = 0
	}
	s.last = now
	if d == 0 || now.Sub(s.moved) < spaceWheelRest {
		return
	}
	if s.sum += d; math.Abs(s.sum) < far {
		return
	}
	s.sum, s.moved = 0, now
	s.move(pick(d < 0, 1, -1))
}

// spaceWheelArea is child with the scrolls that move between spaces taken
// before anything in it has them.
type spaceWheelArea struct {
	spaceWheel
	child ggui.Widget
}

func newSpaceWheelArea(m *model, child ggui.Widget) ggui.Widget {
	a := &spaceWheelArea{spaceWheel: spaceWheel{move: m.moveSpace}}
	a.child = ggui.Provide(blockview.WheelZoomKey, &a.zoom, child)
	return surface.Widget(a)
}

func (a *spaceWheelArea) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	return ggui.MeasureWidget(a.child, c, env)
}

func (a *spaceWheelArea) Paint(dst *ggui.Canvas, r ggui.Rect) {
	dst.HitWithin(r, a)
	dst.Paint(a.child, r)
}

func (a *spaceWheelArea) HandlePointerWithin(ev ggui.PointerEvent) bool {
	return ev.Kind == ggui.PointerScroll && a.scroll(ev)
}
