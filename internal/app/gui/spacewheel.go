package gui

import (
	"math"
	goruntime "runtime"
	"strconv"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/blockview"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/surface"
)

// The wheel turned with ⌘ held, anywhere on the window's page, moves between
// spaces: down or to the right the next, up or to the left the one before. A
// block that zooms on it keeps it.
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

// spaceWheelOn is whether there is such a wheel: on macOS alone. Elsewhere
// Ctrl and the wheel are the terminal programs', and Super or Win and the
// wheel the window manager's. A variable for the tests.
var spaceWheelOn = goruntime.GOOS == "darwin"

// spaceWheel tells the scrolls that move between spaces from the others. A
// trackpad's gesture is one or the other from its start to the end of its
// momentum, so ⌘ pressed for a shortcut while a list still rolls moves
// nothing, and ⌘ let go first does not scroll what is under the pointer.
type spaceWheel struct {
	// spaces is the space shown, and whether there is another to move to:
	// with none, the wheel is left to what is under the pointer.
	spaces func() (shown string, others bool)
	move   func(by int)
	zoom   blockview.WheelZoom // the blocks that keep it

	fingers    bool             // a trackpad's gesture is under way
	taken      bool             // the latest gesture is this one's
	splitPhase ggui.ScrollPhase // phase of a split diagonal X event awaiting its Y half
	splitAxisX bool             // true right after an X-only phased scroll in splitPhase
	splitAt    time.Time        // when the X-only half arrived
	sum        ggui.Point       // pixels gone toward the next space, each way
	at         string           // the space/workspace key they were gone in
	last       time.Time        // the latest scroll of this one's
	moved      time.Time        // the latest move
}

func (s *spaceWheel) scroll(ev ggui.PointerEvent) bool {
	shown, others := s.spaces()
	if shown != s.at {
		s.at, s.sum = shown, ggui.Point{}
	}
	held := others && ev.Mods == ggui.Mods{Meta: true}
	now := ggui.ClockTime()
	splitHalf := s.splitAxisX && ev.ScrollPhase == s.splitPhase && ev.Scroll.X == 0 && ev.Scroll.Y != 0 && now.Sub(s.splitAt) <= 16*time.Millisecond
	s.splitAxisX = false
	switch ev.ScrollPhase {
	case ggui.ScrollPhaseMomentum, ggui.ScrollPhaseMomentumEnded:
		return s.taken
	case ggui.ScrollPhaseNone:
		if !held || s.zoom.Zooms() {
			s.sum = ggui.Point{}
			return false
		}
	default:
		// ggui delivers a diagonal trackpad scroll as X then Y with the same
		// phase; keep the decision and accumulated delta across the pair.
		if !splitHalf {
			// A slow frame may bring a whole gesture as its lift.
			if ev.ScrollPhase == ggui.ScrollPhaseBegan || !s.fingers && ev.Scroll != (ggui.Point{}) {
				s.taken, s.sum = held && !s.zoom.Zooms(), ggui.Point{}
			}
			s.fingers = ev.ScrollPhase != ggui.ScrollPhaseEnded
			if ev.Scroll.X != 0 && ev.Scroll.Y == 0 {
				s.splitPhase, s.splitAxisX, s.splitAt = ev.ScrollPhase, true, now
			}
		}
		if !s.taken || !held {
			s.sum = ggui.Point{}
			return s.taken
		}
	}
	far := 0.0 // a wheel's notch, whatever the system made of its speed
	if ev.ScrollPixels {
		far = pick(ev.ScrollPhase == ggui.ScrollPhaseNone, float64(spaceWheelPixels), spaceWheelFingers)
	}
	s.turn(ev.Scroll, far)
	return true
}

// turn moves a space once the scrolls of one way have come to far. A scroll
// both ways comes as two, the way across first, so each way is counted by
// itself, and the one that comes to far first is the way that was meant.
func (s *spaceWheel) turn(by ggui.Point, far float64) {
	now := ggui.ClockTime()
	if now.Sub(s.last) > swipeGap {
		s.sum = ggui.Point{}
	}
	s.last = now
	d, sum := by.Y, &s.sum.Y
	if d == 0 {
		d, sum = by.X, &s.sum.X
	}
	if *sum*d < 0 {
		*sum = 0
	}
	if d == 0 || now.Sub(s.moved) < spaceWheelRest {
		return
	}
	if *sum += d; math.Abs(*sum) < far {
		return
	}
	s.sum, s.moved = ggui.Point{}, now
	s.move(pick(d < 0, 1, -1))
}

// spaceWheelArea is child with the scrolls that move between spaces taken
// before anything in it has them.
type spaceWheelArea struct {
	spaceWheel
	child ggui.Widget
}

// spacesToWheel is the space shown (scoped to the active link and workspace
// generation), and whether the wheel has another space to move to. It has none
// while the chat search is visibly open in the sidebar.
func (m *model) spacesToWheel() (shown string, others bool) {
	p := m.spacesNow()
	searching := signal.Peek(m.chatSearch.open) && signal.Untrack(func() bool { return m.chrome.panelVisible(false) })
	key := strconv.Itoa(m.link.generation()) + ":" + strconv.Itoa(m.ws.gen) + ":" + p.spaceID(p.Space)
	return key, (p.hasSpace(p.Space-1) || p.hasSpace(p.Space+1)) && !searching
}

func newSpaceWheelArea(m *model, child ggui.Widget) ggui.Widget {
	if !spaceWheelOn {
		return child
	}
	a := &spaceWheelArea{spaceWheel: spaceWheel{spaces: m.spacesToWheel, move: m.moveSpace}}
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
