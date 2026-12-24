package gui

import (
	"image/color"
	"math"
	"slices"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// The agents in the user's own order: a row dragged up or down its group
// of the sidebar's list goes where it is dropped, and the tabs follow, so
// that the agents' numbers (agentslots.go) count both. The drag is a
// tab's, so a row still drops into a pane; widget.Reorderable, whose look
// this has, keeps its drags to itself.

const (
	agentRowGap      = 1.0
	agentEaseTime    = 200 * time.Millisecond
	agentDragSlop    = 40.0  // how far past the list's ends a drag still counts as over it
	agentScrollEdge  = 48.0  // how near the edge of what shows a drag scrolls the list
	agentScrollSpeed = 900.0 // logical pixels per second, at the very edge
)

// agentOrdered puts sessions in the user's order: those
// dragged first, then the rest, the oldest first, so that a new one takes
// no other's number.
func agentOrdered(sessions []*protocol.SessionInfo, saved []string) {
	rank := make(map[string]int, len(saved))
	for i, id := range saved {
		rank[id] = i + 1
	}
	slices.SortStableFunc(sessions, func(a, b *protocol.SessionInfo) int {
		ra, rb := rank[a.GetId()], rank[b.GetId()]
		switch {
		case ra != 0 && rb != 0:
			return ra - rb
		case ra != 0:
			return -1
		case rb != 0:
			return 1
		}
		return a.GetStartedAt().AsTime().Compare(b.GetStartedAt().AsTime())
	})
}

// arrangeAgents keeps listed, the agents a sidebar lists from its top, as
// the user's order, sorts by it, and puts the tabs in it. Those not listed
// keep their places, so a session closed and brought back returns to its.
func (m *model) arrangeAgents(listed []string) {
	signal.Update(m.Prefs, func(p prefs) prefs {
		p.AgentOrder = mergeOrder(p.AgentOrder, listed)
		p.AgentSort = agentSortManual
		return p
	})
	keys := []string{m.ws.layoutKey}
	for key := range m.ws.layouts {
		if key != m.ws.layoutKey {
			keys = append(keys, key)
		}
	}
	for _, key := range keys {
		if arrangeTabs(m.peekLayoutForKey(key).clone(), listed) {
			m.editLayoutForKey(key, func(root *layoutNode) int {
				arrangeTabs(root, listed)
				return 0
			})
		}
	}
}

// arrangeTabs puts each pane's tabs of agents in listed's order, the other
// tabs staying where they are, and reports whether any moved.
func arrangeTabs(root *layoutNode, listed []string) bool {
	moved := false
	for _, g := range root.groups() {
		var in []string
		for _, id := range listed {
			if slices.Contains(g.Tabs, id) {
				in = append(in, id)
			}
		}
		tabs := mergeOrder(g.Tabs, in)
		moved = moved || !slices.Equal(tabs, g.Tabs)
		g.Tabs = tabs
	}
	return moved
}

// newTabPlace is where among g's tabs one opened goes: after the tab
// shown, or with the agents in the user's order, an agent's where the
// sidebar has it and a new session's last.
func (m *model) newTabPlace(g *tabGroup, id string) int {
	p := signal.Peek(m.Prefs)
	switch {
	case p.AgentSort != agentSortManual || !isSessionTab(id) && !isLaunchTab(id):
		return slices.Index(g.Tabs, g.Active) + 1
	case isLaunchTab(id):
		return len(g.Tabs)
	}
	at := slices.Index(p.AgentOrder, id)
	if at < 0 {
		return len(g.Tabs)
	}
	for i, t := range g.Tabs {
		if !isSessionTab(t) {
			continue
		}
		if o := slices.Index(p.AgentOrder, t); o < 0 || o > at {
			return i
		}
	}
	return len(g.Tabs)
}

// agentDrags are the drags of a sidebar's agents by group, kept while the
// list is built anew under them.
type agentDrags map[string]*agentDrag

func (d agentDrags) of(group string) *agentDrag {
	if d[group] == nil {
		d[group] = &agentDrag{shift: map[string]*ggui.Motion{}, drawn: map[string]float64{}}
	}
	return d[group]
}

// agentDrag is a group's drag and its rows' easing.
type agentDrag struct {
	id       string // the row dragged, "" for none
	at, grab ggui.Point
	over     bool // the list is where it would drop
	to       int  // the index it would drop before
	last     time.Time

	shift  map[string]*ggui.Motion // how far each row is off its place
	drawn  map[string]float64      // where each was last drawn, from the list's top
	settle bool                    // rows moved: ease them from where they were drawn
}

// agentOrderList is a group's rows, which the user reorders by dragging or
// with Alt+Up and Alt+Down.
type agentOrderList struct {
	m    *model
	st   *agentDrag
	ids  []string
	rows []ggui.Widget
	move func(ids []string)

	rects []ggui.Rect
	env   ggui.Env
	fill  color.Color
}

// agentOrderRows lists rows, those of the agents ids, calling move with
// ids as reordered. Only rows drags says can be picked up.
func agentOrderRows(m *model, st *agentDrag, ids []string, rows []ggui.Widget, drags func(id string) bool, move func([]string)) ggui.Widget {
	l := &agentOrderList{m: m, st: st, ids: ids, move: move}
	for i, row := range rows {
		l.rows = append(l.rows, surface.Widget(&agentOrderRow{list: l, id: ids[i], child: row, fixed: !drags(ids[i])}))
	}
	return surface.Widget(l)
}

func (l *agentOrderList) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	l.env, l.fill = env, ggui.ResolveColor(skin.Sidebar, env)
	l.rects = l.rects[:0]
	size := ggui.Sz(c.MaxW, 0)
	for i, row := range l.rows {
		if i > 0 {
			size.H += agentRowGap
		}
		h := ggui.MeasureWidget(row, ggui.Constraints{MinW: c.MaxW, MaxW: c.MaxW, MaxH: math.Inf(1)}, env).H
		l.rects = append(l.rects, ggui.Rct(ggui.Pt(0, size.H), ggui.Sz(c.MaxW, h)))
		size.H += h
	}
	return size
}

func (l *agentOrderList) Paint(dst *ggui.Canvas, r ggui.Rect) {
	st, now := l.st, ggui.FrameTime()
	from := slices.Index(l.ids, st.id)
	if from < 0 {
		st.id = "" // the agent went away mid-drag
	}
	var lifted ggui.Rect
	slot, span := from, 0.0
	if from >= 0 {
		lifted, slot = l.lifted(r, from)
		st.to = pick(slot <= from, slot, slot+1)
		span = l.rects[from].Size.H + agentRowGap
	}
	if st.settle {
		st.settle = false
		for i, id := range l.ids {
			if y, ok := st.drawn[id]; ok {
				l.motion(id, now).MoveTo(y-l.rects[i].Origin.Y, now, 0)
			}
		}
	}
	focus, focused := dst.FocusBounds()
	clear(st.drawn)
	for i, row := range l.rows {
		id := l.ids[i]
		if i == from {
			st.drawn[id] = lifted.Origin.Y - r.Origin.Y
			continue
		}
		target := 0.0
		switch {
		case from >= 0 && i < from && i >= slot:
			target = span
		case from >= 0 && i > from && i <= slot:
			target = -span
		}
		shift := l.motion(id, now)
		shift.MoveTo(target, now, l.env.Motion(agentEaseTime))
		at := l.rects[i]
		at.Origin = r.Origin.Add(at.Origin).Add(ggui.Pt(0, shift.Value(now)))
		st.drawn[id] = at.Origin.Y - r.Origin.Y
		if from < 0 && focused && at.Contains(focus.Center()) {
			dst.Shortcut(agentMoveUp, func() { l.place(i, i-1) })
			dst.Shortcut(agentMoveDown, func() { l.place(i, i+2) })
		}
		dst.Paint(row, at)
	}
	for id := range st.shift {
		if _, ok := st.drawn[id]; !ok {
			delete(st.shift, id)
		}
	}
	if from >= 0 {
		l.paintLifted(dst, r, lifted, from, now)
	}
}

var (
	agentMoveUp   = ggui.MustChord("alt+up")
	agentMoveDown = ggui.MustChord("alt+down")
)

func (l *agentOrderList) motion(id string, now time.Time) *ggui.Motion {
	m := l.st.shift[id]
	if m == nil {
		m = new(ggui.Motion)
		m.MoveTo(0, now, 0)
		l.st.shift[id] = m
	}
	return m
}

// lifted is where the row dragged, at from, is drawn, and how many of the
// others it is below: in the list while over it, and off it under the
// pointer, its own place kept.
func (l *agentOrderList) lifted(r ggui.Rect, from int) (at ggui.Rect, slot int) {
	st, size := l.st, l.rects[from].Size
	if !st.over {
		return ggui.Rct(st.at.Sub(st.grab), size), from
	}
	y := min(max(st.at.Y-st.grab.Y, r.Origin.Y), r.Origin.Y+r.Size.H-size.H)
	middle := y - r.Origin.Y + size.H/2
	for i, o := range l.rects {
		if i != from && o.Origin.Y+o.Size.H/2 < middle {
			slot++
		}
	}
	return ggui.Rct(ggui.Pt(r.Origin.X, y), size), slot
}

// paintLifted draws the row dragged over everything, and takes its drop on
// what shows of the list and a little past its ends.
func (l *agentOrderList) paintLifted(dst *ggui.Canvas, r, lifted ggui.Rect, from int, now time.Time) {
	top, bottom := r.Origin.Y, r.Origin.Y+r.Size.H
	clip, clipped := dst.ClipBounds()
	if clipped {
		top, bottom = max(top, clip.Origin.Y), min(bottom, clip.Origin.Y+clip.Size.H)
	}
	zone := ggui.Rct(ggui.Pt(r.Origin.X, top-agentDragSlop), ggui.Sz(r.Size.W, max(bottom-top, 0)+2*agentDragSlop))
	dst.Overlay(func(o *ggui.Canvas) {
		o.HitPointer(zone, l)
		draw := func(o *ggui.Canvas) {
			o.FillRoundRect(lifted, 8, l.fill)
			o.Paint(l.rows[from], lifted)
		}
		if l.st.over {
			o.Shadow(lifted, 8, ggui.ShadowStyle{Offset: ggui.Pt(0, 4), Blur: 12, Color: color.NRGBA{A: 72}})
			draw(o.Inert())
			return
		}
		o.Inert().Layer(ggui.LayerOptions{Fade: 0.3, Bounds: lifted}, draw)
	})
	if clipped && l.st.over && dst.TakesInput() {
		l.scroll(dst, r, clip, now)
	}
}

// scroll scrolls the list while the row is held near an edge of what of it
// shows, faster the nearer it is.
func (l *agentOrderList) scroll(dst *ggui.Canvas, r, clip ggui.Rect, now time.Time) {
	st := l.st
	dt := min(max(now.Sub(st.last).Seconds(), 0), 0.05)
	st.last = now
	top, bottom := clip.Origin.Y, clip.Origin.Y+clip.Size.H
	edge := min(agentScrollEdge, clip.Size.H/4)
	reveal := func(y float64) {
		ggui.Now() // keep scrolling while the row is held still
		if dt > 0 {
			dst.RequestReveal(ggui.Rct(ggui.Pt(r.Origin.X, y), ggui.Sz(1, 1)))
		}
	}
	step := func(depth float64) float64 { return min(depth/edge, 1) * agentScrollSpeed * dt }
	switch y := st.at.Y; {
	case edge <= 0:
	case y < top+edge && r.Origin.Y < top:
		reveal(max(top-step(top+edge-y), r.Origin.Y))
	case y > bottom-edge && r.Origin.Y+r.Size.H > bottom:
		reveal(min(bottom+step(y-bottom+edge), r.Origin.Y+r.Size.H) - 1)
	}
}

// place moves the row at from before the one at to, as widget.MoveItem
// counts them.
func (l *agentOrderList) place(from, to int) {
	l.st.settle = true
	if ids := widget.MoveItem(l.ids, from, to); !slices.Equal(ids, l.ids) {
		l.move(ids)
	}
}

// The list is where its own rows drop.

func (l *agentOrderList) HitID() any                           { return l.st }
func (l *agentOrderList) HandlePointer(ggui.PointerEvent) bool { return false }
func (l *agentOrderList) DropHover(over bool)                  { l.st.over = over }
func (l *agentOrderList) DropOver(any, ggui.Point)             {}

func (l *agentOrderList) AcceptsDrop(v any) bool {
	d, ok := v.(tabDrag)
	return ok && d.ID != "" && d.ID == l.st.id
}

func (l *agentOrderList) Drop(any, ggui.Point) {
	if from := slices.Index(l.ids, l.st.id); from >= 0 {
		l.place(from, l.st.to)
	}
}

// agentOrderRow is a row picked up as a tab is.
type agentOrderRow struct {
	list  *agentOrderList
	id    string
	child ggui.Widget
	fixed bool // it is on its way out of the list
}

func (w *agentOrderRow) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	return ggui.MeasureWidget(w.child, c, env)
}

func (w *agentOrderRow) Paint(dst *ggui.Canvas, r ggui.Rect) {
	if !w.fixed {
		dst.HitDrag(r, w)
	}
	dst.Paint(w.child, r)
}

func (w *agentOrderRow) DragValue() any { return tabDrag{ID: w.id} }

func (w *agentOrderRow) DragMoved(at, grab ggui.Point) {
	st := w.list.st
	if st.id == "" {
		// Picked up in the list, it is over it before the zone is painted.
		st.id, st.grab, st.over, st.last = w.id, grab, true, ggui.FrameTime()
		w.list.m.layout.startSessionDrag()
	}
	st.at = at
}

func (w *agentOrderRow) DragEnded(bool) {
	w.list.st.id, w.list.st.over, w.list.st.settle = "", false, true
	w.list.m.endDrag()
}
