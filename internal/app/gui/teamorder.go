package gui

import (
	"image/color"
	"slices"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A team's capsules in the user's own order: one dragged along the row goes
// where it is dropped, as an agent's row in the sidebar (agentorder.go), and
// both keep the one order. widget.Reorderable, whose look this has, lays its
// rows out downward only.

// teamInOrder is teamOf in the user's order, those not in it yet last.
func (m *model) teamInOrder(id string) []*protocol.SessionInfo {
	saved := signal.Get(m.Prefs).AgentOrder
	rank := make(map[string]int, len(saved))
	for i, id := range saved {
		rank[id] = i - len(saved)
	}
	team := teamOf(m.sessions.list(), id)
	slices.SortStableFunc(team, func(a, b *protocol.SessionInfo) int { return rank[a.GetId()] - rank[b.GetId()] })
	return team
}

// arrangeTeam keeps ids, a team's agents, in that order. The sidebar and the
// tabs follow if the agents are sorted by the user's order, and keep the
// sort they have if not.
func (m *model) arrangeTeam(ids []string) {
	if by := signal.Peek(m.Prefs).AgentSort; by != agentSortManual {
		m.keepAgentOrder(ids, by)
		return
	}
	m.arrangeAgents(ids)
}

// capsuleDrag is the drag of a row's capsules and their easing, kept while
// the row is built anew under it.
type capsuleDrag struct {
	id       string // the capsule dragged, "" for none
	at, grab ggui.Point
	to       int // the place it would drop at
	last     time.Time

	shift  map[string]*ggui.Motion // how far each capsule is off its place
	drawn  map[string]float64      // where each was last drawn, from the row's start
	settle bool                    // capsules moved: ease them from where they were drawn
	reveal string                  // the capsule just moved, to scroll into view, "" for none
}

func newCapsuleDrag() *capsuleDrag {
	return &capsuleDrag{shift: map[string]*ggui.Motion{}, drawn: map[string]float64{}}
}

// keep ends the drag of a capsule that is not among ids, the row's agents:
// one that comes back is not held anymore.
func (d *capsuleDrag) keep(ids []string) {
	if !slices.Contains(ids, d.id) {
		d.id = ""
	}
}

// capsuleKey is the identity of agent id's capsule in the row drag is of,
// so that focus follows it as it moves.
type capsuleKey struct {
	drag *capsuleDrag
	id   string
}

func (d *capsuleDrag) motion(id string, now time.Time) *ggui.Motion {
	m := d.shift[id]
	if m == nil {
		m = new(ggui.Motion)
		m.MoveTo(0, now, 0)
		d.shift[id] = m
	}
	return m
}

// Paint draws the capsules, those between the one dragged and where it would
// drop moved out of its way.
func (s *capsuleStrip) Paint(dst *ggui.Canvas, r ggui.Rect) {
	d, now, step := s.drag, ggui.FrameTime(), s.w+s.gap
	s.at, s.shown = r, r
	if clip, ok := dst.ClipBounds(); ok {
		s.shown = r.Intersect(clip)
	}
	from := slices.Index(s.ids, d.id)
	var lifted ggui.Rect
	if from >= 0 {
		lifted, d.to = s.lifted(), s.nearest()
	}
	if d.settle {
		d.settle = false
		for i, id := range s.ids {
			if x, ok := d.drawn[id]; ok {
				d.motion(id, now).MoveTo(x-float64(i)*step, now, 0)
			}
		}
	}
	focused := focusedCapsule(dst)
	clear(d.drawn)
	for i, child := range s.children {
		id := s.ids[i]
		if i == from {
			d.drawn[id] = lifted.Origin.X - r.Origin.X
			continue
		}
		target := 0.0
		switch {
		case from >= 0 && i < from && i >= d.to:
			target = step
		case from >= 0 && i > from && i <= d.to:
			target = -step
		}
		shift := d.motion(id, now)
		shift.MoveTo(target, now, s.env.Motion(agentEaseTime))
		x := float64(i)*step + shift.Value(now)
		d.drawn[id] = x
		if from < 0 && focused == (capsuleKey{drag: d, id: id}) {
			dst.Shortcut(agentMoveUp, func() { s.step(i, i-1) })
			dst.Shortcut(agentMoveDown, func() { s.step(i, i+1) })
		}
		if d.reveal == id {
			d.reveal = ""
			dst.RequestReveal(ggui.Rct(r.Origin.Add(ggui.Pt(float64(i)*step, 0)), ggui.Sz(s.w, s.h)))
		}
		at := ggui.Rct(r.Origin.Add(ggui.Pt(x, 0)), ggui.Sz(s.w, s.h))
		if len(s.ids) > 1 {
			dst.HitDrag(at, &capsuleSource{strip: s, id: id})
		}
		dst.Paint(child, at)
	}
	for id := range d.shift {
		if _, ok := d.drawn[id]; !ok {
			delete(d.shift, id)
		}
	}
	if from >= 0 {
		s.paintLifted(dst, r, lifted, s.children[from], now)
	}
}

// focusedCapsule is the capsule that has the keyboard, if one does where it
// shows.
func focusedCapsule(dst *ggui.Canvas) capsuleKey {
	if _, shown := dst.FocusBounds(); shown {
		if h, ok := dst.Focused().(ggui.Identified); ok {
			key, _ := h.HitID().(capsuleKey)
			return key
		}
	}
	return capsuleKey{}
}

// lifted is where the capsule dragged is drawn, under the pointer along the
// row and no further than what shows of it.
func (s *capsuleStrip) lifted() ggui.Rect {
	left, right := s.shown.Origin.X, s.shown.Origin.X+s.shown.Size.W
	x := max(min(s.drag.at.X-s.drag.grab.X, right-s.w), left)
	return ggui.Rct(ggui.Pt(x, s.at.Origin.Y), ggui.Sz(s.w, s.h))
}

// nearest is the place the capsule dragged is nearest to as drawn, however
// far outside the row the pointer is.
func (s *capsuleStrip) nearest() int {
	place := (s.lifted().Origin.X-s.at.Origin.X)/(s.w+s.gap) + .5
	return int(min(max(place, 0), float64(len(s.ids)-1)))
}

// paintLifted draws the capsule dragged over everything, and takes its drop
// wherever the pointer is: only Escape puts it back.
func (s *capsuleStrip) paintLifted(dst *ggui.Canvas, r, lifted ggui.Rect, child ggui.Widget, now time.Time) {
	dst.Overlay(func(o *ggui.Canvas) {
		o.HitPointer(ggui.Rct(ggui.Pt(-1e6, -1e6), ggui.Sz(2e6, 2e6)), s)
		o.Shadow(lifted, capsuleRadius, ggui.ShadowStyle{Offset: ggui.Pt(0, 4), Blur: 12, Color: color.NRGBA{A: 72}})
		o.Inert().Paint(child, lifted)
	})
	if clip, ok := dst.ClipBounds(); ok && dst.TakesInput() {
		s.scroll(dst, r, clip, now)
	}
}

// scroll scrolls the row while a capsule is held near an end of what of it
// shows, faster the nearer it is.
func (s *capsuleStrip) scroll(dst *ggui.Canvas, r, clip ggui.Rect, now time.Time) {
	d := s.drag
	dt := min(max(now.Sub(d.last).Seconds(), 0), 0.05)
	d.last = now
	left, right := clip.Origin.X, clip.Origin.X+clip.Size.W
	edge := min(agentScrollEdge, clip.Size.W/4)
	reveal := func(x float64) {
		ggui.Now() // keep scrolling while the capsule is held still
		if dt > 0 {
			dst.RequestReveal(ggui.Rct(ggui.Pt(x, r.Origin.Y), ggui.Sz(1, 1)))
		}
	}
	step := func(depth float64) float64 { return min(depth/edge, 1) * agentScrollSpeed * dt }
	switch x := d.at.X; {
	case edge <= 0:
	case x < left+edge && r.Origin.X < left:
		reveal(max(left-step(left+edge-x), r.Origin.X))
	case x > right-edge && r.Origin.X+r.Size.W > right:
		reveal(min(right+step(x-right+edge), r.Origin.X+r.Size.W) - 1)
	}
}

// place moves the capsule at from to the place to.
func (s *capsuleStrip) place(from, to int) {
	s.drag.settle = true
	if from != to {
		s.move(widget.MoveItem(s.ids, from, pick(to < from, to, to+1)))
	}
}

// step is place for the keyboard, which the row scrolls to follow.
func (s *capsuleStrip) step(from, to int) {
	if to < 0 || to >= len(s.ids) {
		return
	}
	s.drag.reveal = s.ids[from]
	s.place(from, to)
}

// The row is where its own capsules drop.

func (s *capsuleStrip) HitID() any                           { return s.drag }
func (s *capsuleStrip) HandlePointer(ggui.PointerEvent) bool { return false }
func (s *capsuleStrip) DropHover(bool)                       {}
func (s *capsuleStrip) DropOver(any, ggui.Point)             {}

func (s *capsuleStrip) AcceptsDrop(v any) bool {
	key, ok := v.(capsuleKey)
	return ok && key.drag == s.drag && key.id == s.drag.id
}

// Drop takes the place from where the pointer is now, which no frame may
// have shown yet.
func (s *capsuleStrip) Drop(any, ggui.Point) {
	if from := slices.Index(s.ids, s.drag.id); from >= 0 {
		s.drag.reveal = s.drag.id // the place may show in part
		s.place(from, s.nearest())
	}
}

// capsuleSource is a capsule picked up. What it carries only its own row
// takes, so that none is dropped into a pane by the way.
type capsuleSource struct {
	strip *capsuleStrip
	id    string
}

// DragValue is asked for once, as the drag starts: DragMoved does not start
// one that capsuleDrag.keep ended.
func (c *capsuleSource) DragValue() any {
	d := c.strip.drag
	d.id, d.last = c.id, ggui.FrameTime()
	return capsuleKey{drag: d, id: c.id}
}

func (c *capsuleSource) DragMoved(at, grab ggui.Point) {
	c.strip.drag.at, c.strip.drag.grab = at, grab
}

func (c *capsuleSource) DragEnded(bool) {
	c.strip.drag.id, c.strip.drag.settle = "", true
}
