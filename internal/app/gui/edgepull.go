package gui

import (
	"math"

	"github.com/ironpark/ggui"
)

// edgePull follows two fingers that pull something out from an edge of the
// sidebar and put it back: the search from the top (searchpull.go), the
// archive from the foot (archivepull.go).
//
// Only a scroll that says where the fingers are on their way is a pull. A
// wheel's does not, nor does any on Windows or X11, touchpads' included: there
// the shortcuts and the command palette do the same.
type edgePull struct {
	way    float64                   // 1 for what is pulled down, -1 for what is pulled up
	opened func() bool               // whether it is out
	from   func(pos ggui.Point) bool // whether a pull may begin at pos
	begin  func()                    // a pull begins, not when nil
	reach  func() float64            // how far out its place is
	stays  func(drag float64) bool   // whether, let go at drag, it is to be out
	show   func()
	hide   func()

	intent  swipeIntent
	out     float64 // how far out the fingers went, back below 0
	phase   ggui.ScrollPhase
	paired  bool // the latest scroll was the way across of two
	allowed bool // the gesture began where it is pulled from
	active  bool
	coast   bool        // what the fingers threw is let go
	drag    float64     // how far they have it, while active
	place   ggui.Motion // how far it is out, let go
}

// follow tells a pull from the other scrolls, as pageSwipe.follow does a
// swipe across: a scroll both ways comes as two, the way across first, and
// a frame's scrolls come as one, in the phase of the last.
func (p *edgePull) follow(pos, d ggui.Point, phase ggui.ScrollPhase) bool {
	if phase == ggui.ScrollPhaseMomentum || phase == ggui.ScrollPhaseMomentumEnded {
		return p.coast
	}
	if phase == ggui.ScrollPhaseNone {
		return false // no gesture: a wheel, or a window system that tells of none
	}
	d.Y *= p.way
	moved := d.X != 0 || d.Y != 0
	if phase == ggui.ScrollPhaseBegan && p.phase != ggui.ScrollPhaseBegan ||
		phase == ggui.ScrollPhaseEnded && moved && !fingersMove(p.phase) && !p.paired {
		p.intent, p.out, p.coast = swipeIntent{}, 0, false
		p.allowed = p.from(pos)
	}
	p.phase, p.paired = phase, d.X != 0 && d.Y == 0
	if !p.active {
		p.intent.add(d)
		p.out += d.Y
		// The way along of this scroll, if any, is yet to come.
		if d.X == 0 {
			p.intent.judge()
		}
		if !p.allowed || !p.intent.along || p.out < 0 != p.opened() {
			return false
		}
		p.active, p.coast = true, true
		if p.begin != nil {
			p.begin()
		}
		p.drag = p.place.Value(ggui.FrameTime())
		d.Y = p.out - math.Copysign(min(math.Abs(p.out), swipeSlop)-1, p.out)
	}
	p.pull(d.Y)
	if phase == ggui.ScrollPhaseEnded {
		p.release()
	}
	return true
}

// pull moves it by y, less and less of it past its place.
func (p *edgePull) pull(y float64) {
	h := p.reach()
	raw := p.drag
	if raw > h {
		raw = h + (raw-h)/pullEdge
	}
	raw = max(raw+y, 0)
	if raw > h {
		raw = h + (raw-h)*pullEdge
	}
	p.drag = raw
}

// release shows it or puts it away, by how far it is out.
func (p *edgePull) release() {
	p.active = false
	p.place.MoveTo(p.drag, ggui.FrameTime(), 0)
	if p.stays(p.drag) {
		p.show()
	} else {
		p.hide()
	}
}
