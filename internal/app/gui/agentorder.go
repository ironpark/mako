package gui

import (
	"fmt"
	"image/color"
	"maps"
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
	agentHeadingSlop = 24.0 // agentDragSlop above a project's group: its own heading, short of the group before
	agentEaseTime    = 200 * time.Millisecond
	agentDragSlop    = 40.0  // how far past the list's ends a drag still counts as over it
	agentTeamSlop    = 12.0  // agentDragSlop of a team's agents, short of the rows around it
	agentAside       = 150.0 // the least a row dragged is aside for a team, past the names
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

// withNewAgents is saved, the user's order, with the agents of sessions it
// lacks after the rest, the oldest first. Absent IDs in keep (undoable closes)
// are always retained; any remaining absent IDs beyond maxClosedSessions are
// forgotten in departure order (oldest departed first, then any pre-existing
// absent IDs from earlier runs), not by list position.
func withNewAgents(saved []string, sessions []*protocol.SessionInfo, keep map[string]bool, departed []string) []string {
	live := make(map[string]bool, len(sessions))
	for _, s := range sessions {
		live[s.GetId()] = true
	}
	inSaved := make(map[string]bool, len(saved))
	for _, id := range saved {
		inSaved[id] = true
	}
	var added []*protocol.SessionInfo
	for _, s := range sessions {
		if !inSaved[s.GetId()] {
			added = append(added, s)
		}
	}
	agentOrdered(added, nil)

	evictable := 0
	for _, id := range saved {
		if !live[id] && !keep[id] {
			evictable++
		}
	}
	excess := evictable - maxClosedSessions
	if len(added) == 0 && excess <= 0 {
		return saved
	}
	drop := make(map[string]bool, max(excess, 0))
	if excess > 0 {
		depSet := make(map[string]bool, len(departed))
		for _, id := range departed {
			depSet[id] = true
		}
		// Prefer dropping absent IDs that were already missing before this run
		// (not tracked in departed), then the oldest-departed IDs from this run.
		for _, id := range saved {
			if excess <= 0 {
				break
			}
			if !live[id] && !keep[id] && !depSet[id] && !drop[id] {
				drop[id] = true
				excess--
			}
		}
		for _, id := range departed {
			if excess <= 0 {
				break
			}
			if inSaved[id] && !live[id] && !keep[id] && !drop[id] {
				drop[id] = true
				excess--
			}
		}
	}
	kept := make([]string, 0, len(saved)-len(drop)+len(added))
	for _, id := range saved {
		if !drop[id] {
			kept = append(kept, id)
		}
	}
	return append(kept, sessionIDs(added)...)
}

// closedOrderKeep returns the set of session IDs currently in the undo-close
// stack so AgentOrder pruning never drops a session the user can still restore.
func (m *model) closedOrderKeep() map[string]bool {
	if len(m.sessions.closed) == 0 {
		return nil
	}
	keep := make(map[string]bool, len(m.sessions.closed))
	for _, c := range m.sessions.closed {
		if id := c.info.GetId(); id != "" {
			keep[id] = true
		}
	}
	return keep
}

// syncDeparted updates m.sessions.departed (oldest departure first) against
// saved and live sessions, removing IDs that returned or were pruned.
func (m *model) syncDeparted(saved []string, sessions []*protocol.SessionInfo) []string {
	live := make(map[string]bool, len(sessions))
	for _, s := range sessions {
		live[s.GetId()] = true
	}
	inSaved := make(map[string]bool, len(saved))
	for _, id := range saved {
		inSaved[id] = true
	}
	dep := slices.DeleteFunc(m.sessions.departed, func(id string) bool {
		return live[id] || !inSaved[id]
	})
	seen := make(map[string]bool, len(dep))
	for _, id := range dep {
		seen[id] = true
	}
	for _, id := range saved {
		if !live[id] && !seen[id] {
			dep = append(dep, id)
			seen[id] = true
		}
	}
	m.sessions.departed = dep
	return dep
}

// noteAgents gives the agents not yet in the user's order their places in
// it, while the agents are sorted by it. A place once given stays, though the
// session starts again.
func (m *model) noteAgents() {
	p := signal.Peek(m.Prefs)
	if p.AgentSort != agentSortManual {
		return
	}
	sessions := m.sessions.peekList()
	dep := m.syncDeparted(p.AgentOrder, sessions)
	if order := withNewAgents(p.AgentOrder, sessions, m.closedOrderKeep(), dep); !slices.Equal(order, p.AgentOrder) {
		m.syncDeparted(order, sessions)
		signal.Update(m.Prefs, func(p prefs) prefs { p.AgentOrder = order; return p })
	}
}

// tabOrder is the user's order as the sidebar lists it and the tabs follow
// it: the pinned agents first, then the rest with the new sessions placed
// among them.
func (m *model) tabOrder() []string {
	sessions := m.sessions.peekList()
	order := withNewAgents(signal.Peek(m.Prefs).AgentOrder, sessions, m.closedOrderKeep(), m.sessions.departed)
	family := indexSessions(sessions)
	lists := m.agentLists(sessions)
	under := family.underPins(order, signal.Peek(m.Spaces).Pinned, lists)
	var pinned, rest []string
	for _, id := range order {
		if under[id] {
			pinned = append(pinned, id)
		} else {
			rest = append(rest, id)
		}
	}
	rows := signal.Peek(m.sessions.RowOrder)
	rest = placeRows(rest, slices.DeleteFunc(slices.Clone(rows), func(id string) bool { return !isLaunchTab(id) }), rows)
	return append(teamed(pinned, family.teamLeads(pinned, lists), true), teamed(rest, family.teamLeads(rest, lists), true)...)
}

// agentLists is, of each agent of sessions, the space that lists it, and
// grouped by project that as well: teams keep to one.
func (m *model) agentLists(sessions []*protocol.SessionInfo) map[string]string {
	byProject := signal.Peek(m.Prefs).AgentGroup == agentGroupFolder
	return signal.Untrack(func() map[string]string {
		lists := map[string]string{}
		st, n := newSidebarState(m), len(m.spaces().Spaces)
		for i := min(allSpace+1, n); i <= n; i++ {
			for _, g := range m.spaceSectionsOf(st, i, sessions) {
				for _, s := range g.Sessions {
					lists[s.GetId()] = fmt.Sprint(i, "|", pick(byProject, projectKey(g), ""))
				}
			}
		}
		return lists
	})
}

// arrangeAgents keeps listed, the agents and new sessions a sidebar lists
// from its top, as the user's order, sorts by it, and puts the tabs in it.
// Those not listed keep their places, so a session closed and brought back
// returns to its. Only the agents' order is written down with the settings.
func (m *model) arrangeAgents(listed []string) {
	m.keepRowOrder(mergeOrder(signal.Peek(m.sessions.RowOrder), listed))
	m.keepAgentOrder(slices.DeleteFunc(slices.Clone(listed), isLaunchTab), agentSortManual)
	m.arrangeTabs()
}

// keepAgentOrder puts the agents ids in that order in the user's order, and
// sorts the agents as the sort called by has them.
func (m *model) keepAgentOrder(ids []string, by string) {
	sessions := m.sessions.peekList()
	keep := m.closedOrderKeep()
	signal.Update(m.Prefs, func(p prefs) prefs {
		merged := mergeOrder(p.AgentOrder, ids)
		dep := m.syncDeparted(merged, sessions)
		p.AgentOrder = withNewAgents(merged, sessions, keep, dep)
		m.syncDeparted(p.AgentOrder, sessions)
		p.AgentSort = by
		return p
	})
}

// sortAgentsBy sorts the agents as the sort called by has them. The user's
// order starts as the sidebar would list it, and the tabs follow it at once.
func (m *model) sortAgentsBy(by string) {
	if by != agentSortManual {
		m.setAgentView(func(p *prefs) { p.AgentSort = by })
		return
	}
	m.arrangeAgents(signal.Untrack(func() []string {
		st := newSidebarState(m)
		v := signal.Get(st.view)
		v.Sort = by
		return m.listAgents(st, m.spaces().Space, v).ids()
	}))
}

// arrangeTabs puts the tabs of every layout in the user's order, if the
// agents are sorted by it.
func (m *model) arrangeTabs() {
	if signal.Peek(m.Prefs).AgentSort != agentSortManual {
		return
	}
	order := m.tabOrder()
	keys := []string{m.ws.layoutKey}
	for key := range m.ws.layouts {
		if key != m.ws.layoutKey {
			keys = append(keys, key)
		}
	}
	for _, key := range keys {
		if orderTabs(m.peekLayoutForKey(key).clone(), order) {
			m.editLayoutForKey(key, func(root *layoutNode) int {
				orderTabs(root, order)
				return 0
			})
		}
	}
}

// orderTabs puts each pane's tabs that order has in its order, the other
// tabs staying where they are, and reports whether any moved.
func orderTabs(root *layoutNode, order []string) bool {
	moved := false
	for _, g := range root.groups() {
		var in []string
		for _, id := range order {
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
	switch {
	case signal.Peek(m.Prefs).AgentSort != agentSortManual || !isSessionTab(id) && !isLaunchTab(id):
		return slices.Index(g.Tabs, g.Active) + 1
	case isLaunchTab(id):
		return len(g.Tabs)
	}
	order := m.tabOrder()
	at := slices.Index(order, id)
	if at < 0 {
		return len(g.Tabs)
	}
	for i, t := range g.Tabs {
		if o := slices.Index(order, t); o > at || o < 0 && isSessionTab(t) {
			return i
		}
	}
	return len(g.Tabs)
}

// agentDrags are the drags of a sidebar's agents by group, kept while the
// list is built anew under them with the group still in it.
type agentDrags map[string]*agentDrag

func (d agentDrags) of(group string) *agentDrag {
	if d[group] == nil {
		d[group] = &agentDrag{lists: d, above: agentDragSlop, below: agentDragSlop, shift: map[string]*ggui.Motion{}, drawn: map[string]float64{}}
	}
	return d[group]
}

// keep drops the drags of groups that are not in the list, but for one that
// has a row picked up.
func (d agentDrags) keep(groups map[string]bool) {
	maps.DeleteFunc(d, func(group string, drag *agentDrag) bool { return !groups[group] && drag.id == "" })
}

// agentDrag is a group's drag and its rows' easing.
type agentDrag struct {
	id       string // the row dragged, "" for none
	at, grab ggui.Point
	over     bool // the list is where it would drop
	to       int  // the index it would drop before
	last     time.Time
	// above and below are how far past the list's ends it still drops there.
	above, below float64

	shift  map[string]*ggui.Motion // how far each row is off its place
	drawn  map[string]float64      // where each was last drawn, from the list's top
	rects  []ggui.Rect             // where each row is at rest, from the list's top
	settle bool                    // rows moved: ease them from where they were drawn
	reveal string                  // the row the keyboard moved, to scroll into view, "" for none
	aim    teamAim                 // where an agent dragged over the list would join a team or leave one
	lists  agentDrags              // those of the whole sidebar, any of which the row can be over
	aside  ggui.Motion             // how far the row dragged is off its list, not to hide where it would go
}

// aims reports whether the row dragged would change teams where it is.
func (d agentDrags) aims() bool {
	for _, drag := range d {
		if drag.aim != (teamAim{}) {
			return true
		}
	}
	return false
}

// rowAt is the index of the row that one dropped foot above the list's end
// goes before.
func (d *agentDrag) rowAt(foot float64) int {
	at, height := 0, d.height()
	for _, row := range d.rects {
		if height-row.Origin.Y-row.Size.H/2 > foot {
			at++
		}
	}
	return at
}

// height is how tall the list is.
func (d *agentDrag) height() float64 {
	if len(d.rects) == 0 {
		return 0
	}
	last := d.rects[len(d.rects)-1]
	return last.Origin.Y + last.Size.H
}

// agentRowKey is the identity of agent id's row in the list drag is of. The
// row's button takes it as its key, and its menu ofMenu's, so focus on
// either follows the row as it moves.
type agentRowKey struct {
	drag *agentDrag
	id   string
	menu bool
}

func (k agentRowKey) ofMenu() agentRowKey { k.menu = true; return k }

// agentOrderList is a group's rows, which the user reorders by dragging or
// with Alt+Up and Alt+Down.
type agentOrderList struct {
	m    *model
	st   *agentDrag
	ids  []string
	rows []ggui.Widget
	// fixed are the rows that stay put: those on their way out of the list.
	fixed []bool
	move  func(ids []string)
	stays func(id string) // hears of a row dropped in the list it is of, moved or not

	rects []ggui.Rect
	env   ggui.Env
	fill  color.Color
	edge  color.Color
}

// agentOrderRows lists rows, those of the agents ids, calling move with
// ids as reordered. Each row's button has its agentRowKey. Only rows drags
// says can be picked up. stays, if not nil, hears of one dropped here again.
func agentOrderRows(m *model, st *agentDrag, ids []string, rows []ggui.Widget, drags func(id string) bool, move func([]string), stays func(id string)) ggui.Widget {
	l := &agentOrderList{m: m, st: st, ids: ids, move: move, stays: stays}
	for i, row := range rows {
		fixed := !drags(ids[i])
		l.fixed = append(l.fixed, fixed)
		l.rows = append(l.rows, surface.Widget(&agentOrderRow{list: l, id: ids[i], child: row, fixed: fixed}))
	}
	return surface.Widget(l)
}

func (l *agentOrderList) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	l.env, l.fill, l.edge = env, ggui.ResolveColor(skin.Sidebar, env), ggui.ResolveColor(skin.BorderAccent, env)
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
		aside := 0.0
		if st.lists.aims() {
			aside = max(r.Size.W/2, agentAside)
		}
		st.aside.MoveTo(aside, now, l.env.Motion(agentEaseTime))
		lifted, slot = l.lifted(r, from, now)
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
	focused := focusedAgentRow(dst)
	clear(st.drawn)
	st.rects = append(st.rects[:0], l.rects...)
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
		if from < 0 && !l.fixed[i] && focused == (agentRowKey{drag: st, id: id}) {
			dst.Shortcut(agentMoveUp, func() { l.step(i, i-1) })
			dst.Shortcut(agentMoveDown, func() { l.step(i, i+2) })
		}
		if st.reveal == id {
			st.reveal = ""
			dst.RequestReveal(ggui.Rct(r.Origin.Add(l.rects[i].Origin), l.rects[i].Size))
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

// focusedAgentRow is the row that has the keyboard, if one does where it
// shows: one scrolled out of view takes no keys.
func focusedAgentRow(dst *ggui.Canvas) agentRowKey {
	if _, shown := dst.FocusBounds(); !shown {
		return agentRowKey{}
	}
	if h, ok := dst.Focused().(ggui.Identified); ok {
		if key, ok := h.HitID().(agentRowKey); ok {
			key.menu = false
			return key
		}
	}
	return agentRowKey{}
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
// pointer, its own place kept. Where a drop would change its team it is aside,
// with the names and the place beside it in view (paintAim). Only where it is drawn stops at the list's
// ends: held there, its middle would never pass that of a last row as tall.
func (l *agentOrderList) lifted(r ggui.Rect, from int, now time.Time) (at ggui.Rect, slot int) {
	st, size := l.st, l.rects[from].Size
	if !st.over {
		at := st.at.Sub(st.grab)
		if x := st.aside.Value(now); x > 0 {
			at.X = r.Origin.X + x
		}
		return ggui.Rct(at, size), from
	}
	y := st.at.Y - st.grab.Y
	middle := y - r.Origin.Y + size.H/2
	for i, o := range l.rects {
		if i != from && o.Origin.Y+o.Size.H/2 < middle {
			slot++
		}
	}
	y = min(max(y, r.Origin.Y), r.Origin.Y+r.Size.H-size.H)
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
	zone := ggui.Rct(ggui.Pt(r.Origin.X, top-l.st.above), ggui.Sz(r.Size.W, max(bottom-top, 0)+l.st.above+l.st.below))
	dst.Overlay(func(o *ggui.Canvas) {
		o.HitPointer(zone, l)
		draw := func(o *ggui.Canvas) {
			o.FillRoundRect(lifted, 8, l.fill)
			o.Paint(l.rows[from], lifted)
		}
		solid := func(o *ggui.Canvas) {
			o.Shadow(lifted, 8, ggui.ShadowStyle{Offset: ggui.Pt(0, 4), Blur: 12, Color: color.NRGBA{A: 72}})
			draw(o.Inert())
		}
		switch {
		case l.st.over:
			solid(o)
			return
		case l.st.lists.aims(): // over what paintAim draws, two overlays deep
			o.Overlay(func(o *ggui.Canvas) {
				o.Overlay(func(o *ggui.Canvas) {
					solid(o)
					o.StrokeRoundRect(lifted, 8, 1, l.edge)
				})
			})
			return
		}
		o.Inert().Layer(ggui.LayerOptions{Fade: 0.3, Bounds: lifted}, draw)
	})
	if clipped && (l.st.over || l.st.lists.aims()) && dst.TakesInput() {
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

// step is place for the keyboard, which the list scrolls to follow.
func (l *agentOrderList) step(from, to int) {
	if to < 0 || to > len(l.ids) {
		return
	}
	l.st.reveal = l.ids[from]
	l.place(from, to)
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
		id := l.st.id
		l.place(from, l.st.to)
		if l.stays != nil {
			l.stays(id)
		}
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
		st.aside.MoveTo(0, st.last, 0)
		w.list.m.layout.startSessionDrag()
	}
	st.at = at
}

func (w *agentOrderRow) DragEnded(bool) {
	w.list.st.id, w.list.st.over, w.list.st.settle = "", false, true
	w.list.m.endDrag()
}
