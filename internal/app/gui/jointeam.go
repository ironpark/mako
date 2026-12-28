package gui

import (
	"cmp"
	"context"
	"image/color"
	"slices"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
	shared "github.com/ironpark/mako/internal/wire/workspace"
)

// The user puts an agent in another's team, or takes it out of the one it is
// in, one that agent spawned as well. Its daemon keeps who leads it and tells
// both leads, and it runs on. The window follows once the daemon has answered:
// the agent is then in its lead's space, those of its own team that were with
// it as well, and every other session stays where it is.

// canJoinTeam reports whether the user can put agent id in the team of agent
// lead: another of its node, which is neither its lead already nor in its own
// team, and which could reach it.
func (m *model) canJoinTeam(id, lead string) bool {
	s, ok := m.session(id)
	to, found := m.session(lead)
	if !ok || !found || id == lead || !m.changesTeam(s) || !leadable(to) || s.GetNodeId() != to.GetNodeId() {
		return false
	}
	mine, leads := m.sessionConfiguredSandbox(s), m.sessionConfiguredSandbox(to)
	if leads != "" && agentspec.InheritedSandbox(mine, leads) != mine {
		return false // the lead's is stricter
	}
	family := indexSessions(m.sessions.peekList())
	if p := family.parent(s); p != nil && p.GetId() == lead {
		return false
	}
	return !slices.ContainsFunc(family.spawned(id), func(o *protocol.SessionInfo) bool { return o.GetId() == lead })
}

// canLeaveTeam reports whether agent id is in a team the user can take it out
// of.
func (m *model) canLeaveTeam(id string) bool {
	s, ok := m.session(id)
	return ok && m.changesTeam(s) && indexSessions(m.sessions.peekList()).parent(s) != nil
}

// changesTeam reports whether the daemon of agent s lets the user choose who
// leads it. One led from another node it leaves to that one.
func (m *model) changesTeam(s *protocol.SessionInfo) bool {
	return leadable(s) && cmp.Or(s.GetParentNodeId(), s.GetNodeId()) == s.GetNodeId() &&
		m.nodeHas(s.GetId(), protocol.RevisionSessionParent)
}

// leadable reports whether s is an agent of a daemon, as every one in a team is.
func leadable(s *protocol.SessionInfo) bool {
	return s.GetAgent() != agentspec.ShellName && !directSSH(s)
}

// setTeam puts agent id in the team of lead, or in none with "", then calls
// then, for what else the user asked for with it, and offers to undo it all.
func (m *model) setTeam(id, lead string, then func()) {
	m.inTeamTurn(id, func() { m.setTeamNow(id, lead, then) })
}

// inTeamTurn calls change, which may ask for a change of the team of agent id,
// once those asked for before have been answered: the daemon might make them in
// another order, and each rests on what the one before made.
func (m *model) inTeamTurn(id string, change func()) {
	if waiting, asked := m.sessions.teamTurns[id]; asked {
		m.sessions.teamTurns[id] = append(waiting, change)
		return
	}
	change()
}

// endTeamTurn has the changes that wait for the answer about agent id go on.
func (m *model) endTeamTurn(id string) {
	waiting := m.sessions.teamTurns[id]
	delete(m.sessions.teamTurns, id)
	for _, change := range waiting {
		m.inTeamTurn(id, change)
	}
}

func (m *model) setTeamNow(id, lead string, then func()) {
	s, ok := m.session(id)
	if !ok {
		return
	}
	window, name := m.moveWindow(id), m.nameOf(id)
	prev := "" // a plugin that started it, or a lead deleted since, leads no team to go back to
	if p := indexSessions(m.sessions.peekList()).parent(s); p != nil {
		prev = p.GetId()
	}
	title := Tf("Added %s to the team of %s", name, m.nameOf(lead))
	if lead == "" {
		title = Tf("Took %s out of the team of %s", name, m.nameOf(prev))
	}
	m.askTeam(id, lead, nil, window, func(land func(edit func([]space) []space)) {
		was := m.teamPlaces()
		land(nil)
		moving := m.moveOf(id).shown()
		then()
		restoreAim := func() {}
		if lead != "" {
			restoreAim = m.landIn(id, lead)
		}
		made := m.moveOf(id).shown() // the move the drop asked for, if one is new
		if made == moving {
			made = nil
		}
		now := m.teamPlaces()
		undo := func() {
			m.askTeam(id, prev, &lead, window, func(land func(edit func([]space) []space)) {
				back := Tf("%s is in no team again", name)
				if prev != "" {
					back = Tf("%s is back in the team of %s", name, m.nameOf(prev))
				}
				moved := m.leaveMove(made, back)
				restoreAim()
				m.restorePlaces(was, now)
				land(func(spaces []space) []space { return restoreSessions(spaces, was.spaces, now.spaces) })
				if moved {
					m.toastIn(window, ui.Toast(back, staysNote(made)))
				}
			})
		}
		m.toastIn(window, ui.Toast(title, "").Action(T("Undo"), signal.Action(func() { m.inTeamTurn(id, undo) })))
	})
}

// leaveMove takes back mv, the move that joining a team asked for, nil for none,
// as that is undone, and reports whether the agent has moved, and stays there. One
// on its way stays too, if that goes through, which is said then, titled undone.
func (m *model) leaveMove(mv *folderMove, undone string) (moved bool) {
	if mv == nil {
		return false
	}
	switch cur := m.moveOf(mv.id); {
	case mv.state == moveWaiting:
		m.takeBack(mv)
	case cur == mv && mv.state == moveSending && mv.next == nil:
		mv.undone = undone
		m.takeBack(mv)
	default:
		s, ok := m.session(mv.id)
		return ok && mv.state != moveSending && s.GetProject() == mv.dir
	}
	return false
}

// staysNote says that the agent of mv is not moved back.
func staysNote(mv *folderMove) string {
	if mv.none {
		return T("It had left its project already, and stays out of it.")
	}
	return Tf("It had moved to %s already, and stays there.", mv.name)
}

// nameOf is what the lists call session id.
func (m *model) nameOf(id string) string {
	s, ok := m.session(id)
	if !ok {
		return short(id)
	}
	return sessionTitle(s, signal.Peek(m.sessions.Titles)[id])
}

// askTeam has the daemon put agent id in the team of lead, with from only while
// that leads it, then calls done,
// which has land show that, with edit in place of the change of the spaces it
// makes itself, unless nil.
func (m *model) askTeam(id, lead string, from *string, window string, done func(land func(edit func([]space) []space))) {
	s, ok := m.session(id)
	if !ok {
		return
	}
	req := &protocol.SetSessionParent{NodeId: m.remoteID(s.GetNodeId()), SessionId: id, ParentSessionId: lead, FromSessionId: from}
	m.sessions.teamTurns[id] = nil // asked, with none waiting
	was, gen := m.whereabouts(), m.link.generation()
	fetch(m, 10*time.Second, func(ctx context.Context, c *client.Client) (*protocol.SessionInfo, error) {
		if m.link.generation() != gen {
			return nil, errLeftDaemon
		}
		return c.SetSessionParent(ctx, req)
	}, func(info *protocol.SessionInfo, err error) {
		if m.link.generation() != gen {
			return
		}
		defer m.endTeamTurn(id)
		if err != nil {
			m.toastIn(window, ui.Toast(T("Could not change the team"), nodeErr(err)).Destructive())
			return
		}
		if _, ok := m.session(id); !ok {
			return // closed meanwhile
		}
		done(func(edit func([]space) []space) { m.landTeam(info, was, edit) })
	})
}

// landTeam shows the agent of info, whose team its daemon changed, in the one
// it is in now. was are the whereabouts before.
func (m *model) landTeam(info *protocol.SessionInfo, was whereabouts, edit func([]space) []space) {
	id := info.GetId()
	m.sessions.leads[id] = ledSince{info: info, at: time.Now()}
	m.editSession(id, func(s *protocol.SessionInfo) { followLead(s, info) })
	if s, ok := m.session(id); ok {
		m.noteSubagentParent(s)
	}
	if edit == nil {
		edit = m.holdTeam(id, was)
	}
	m.updateSpaces(edit)
	now := m.whereabouts()
	for _, s := range m.sessions.peekList() {
		m.moveSessionTab(s, was.set.spaceID(was.of(s)), now.set.spaceID(now.of(s)))
	}
	m.arrangeTabs()
}

func followLead(s, info *protocol.SessionInfo) {
	s.ParentSessionId, s.ParentNodeId, s.Joined = info.GetParentSessionId(), info.GetParentNodeId(), info.GetJoined()
}

// ledSince is who leads an agent as its daemon answered at a time.
type ledSince struct {
	info *protocol.SessionInfo
	at   time.Time
}

// keepLeads has the agents of sessions, those of a poll begun at start, led by
// whom their daemons have answered since.
func (s *sessionViewState) keepLeads(sessions []*protocol.SessionInfo, start time.Time) {
	for id, led := range s.leads {
		if start.After(led.at) {
			delete(s.leads, id)
			continue
		}
		if i := slices.IndexFunc(sessions, func(o *protocol.SessionInfo) bool { return o.GetId() == id }); i >= 0 {
			sessions[i] = proto.CloneOf(sessions[i])
			followLead(sessions[i], led.info)
		}
	}
}

// holdTeam is the edit of the spaces for agent id, whose lead is another since
// the whereabouts was: it goes to its lead's space, or without one stays in its
// own. Those of its own team that were there with it go along, and the others
// stay where they are.
func (m *model) holdTeam(id string, was whereabouts) func([]space) []space {
	l, sessions := signal.Peek(m.Spaces), m.sessions.peekList()
	groups, remembered := m.sectionsNow(l, sessions), m.sessions.rememberedParents()
	family := indexSessions(sessions)
	s := family.byID[id]
	from := was.of(s)
	to := from
	if lead := family.parent(s); lead != nil {
		to = spaceIndex(was.set.Spaces, m.listedSpace(was, lead)) + 1
	}
	return func(spaces []space) []space {
		// The spaces may have been put in another order, or removed, since.
		here := func(n int) int {
			if n < 1 || n > len(was.set.Spaces) {
				return n
			}
			return spaceIndex(spaces, was.set.spaceID(n)) + 1
		}
		at := func(o *protocol.SessionInfo) int {
			l.Spaces = spaces
			return whereaboutsIn(spaceSet{spaceList: l}, groups, remembered).of(o)
		}
		for _, o := range family.family(id) { // the nearest first, as one held holds those below it
			key, want := shared.KeyOf(o), was.of(o)
			if want == from {
				want = to
			}
			want = here(want)
			if directSSH(o) || want < 1 || want > len(spaces) || o != s && at(o) == want {
				continue
			}
			for i := range spaces {
				spaces[i].Sessions = slices.DeleteFunc(spaces[i].Sessions, func(k string) bool { return k == key })
			}
			if at(o) != want {
				spaces[want-1].Sessions = append(spaces[want-1].Sessions, key)
			}
		}
		return spaces
	}
}

// teamPlaces is what a change of a team also changes: the order of the agents
// and the spaces they are kept in.
type teamPlaces struct {
	order, rows []string
	sort        string
	spaces      []space
}

func (m *model) teamPlaces() teamPlaces {
	p := signal.Peek(m.Prefs)
	return teamPlaces{order: p.AgentOrder, sort: p.AgentSort, rows: signal.Peek(m.sessions.RowOrder), spaces: signal.Peek(m.Spaces).Spaces}
}

// restorePlaces puts the agents in the order of was again, unless the user has
// changed it since now.
func (m *model) restorePlaces(was, now teamPlaces) {
	if p := signal.Peek(m.Prefs); p.AgentSort != now.sort || !slices.Equal(p.AgentOrder, now.order) {
		return
	}
	signal.Update(m.Prefs, func(p prefs) prefs { p.AgentOrder, p.AgentSort = was.order, was.sort; return p })
	m.keepRowOrder(was.rows)
}

// Dropping --------------------------------------------------------------------

// teamDrops says where in a list an agent dropped joins a team or leaves one,
// and does it.
type teamDrops struct {
	m    *model
	list agentList
	// rows is the list's order without the agents moving, for their new places.
	rows func() []string
	// group is the project whose group the list is, nil for none, and stays
	// hears of an agent dropped in it, to be there.
	group *sessionGroup
	stays func(id string)
}

// here reports whether agent id is one of the list's project, if it has one.
func (t *teamDrops) here(id string) bool {
	if t.group == nil {
		return true
	}
	_, ok := sessionIn(t.group.Sessions, id)
	return ok
}

// joins reports whether agent id, dropped on the team of lead, joins it. One
// on its card already only moves there.
func (t *teamDrops) joins(id, lead string) bool {
	return t.list.leads[id] != lead && t.m.canJoinTeam(id, lead)
}

// leaves reports whether agent id, dropped off the card it is on, leaves.
func (t *teamDrops) leaves(id string) bool { return t.list.leads[id] != "" && t.m.canLeaveTeam(id) }

// join puts agent id in the team of the row team, its lead first, before the
// at-th of the others, or last of them for -1. Grouped by project it also
// moves to its lead's.
func (t *teamDrops) join(id string, team []string, at int) {
	lead := team[0]
	t.m.setTeam(id, lead, func() {
		if at < 0 {
			t.m.placeLast(id, lead)
		} else if kids := team[1:]; at < len(kids) {
			t.place(id, "", kids[at])
		} else {
			t.place(id, team[len(team)-1], "")
		}
		t.m.followProject(id, lead)
	})
}

// leave takes agent id out of its team, and puts it after the row after or
// before the row before, if there is either.
func (t *teamDrops) leave(id, after, before string) {
	t.m.setTeam(id, "", func() {
		if after != "" || before != "" {
			t.place(id, after, before)
		}
		if t.stays != nil {
			t.stays(id)
		}
	})
}

// place puts agent id, with those of its own team listed with it, before the
// row before, or after the row after if there is none.
func (t *teamDrops) place(id, after, before string) {
	card := cmp.Or(t.list.leads[id], id)
	family := indexSessions(t.m.sessions.peekList())
	block := []string{id}
	for _, o := range t.rows() {
		if t.list.leads[o] == card && slices.Contains(family.ancestors(o), id) {
			block = append(block, o)
		}
	}
	moving := func(o string) bool { return slices.Contains(block, o) }
	rows := slices.DeleteFunc(t.rows(), moving)
	to := max(slices.Index(rows, before), 0)
	if before == "" {
		to = slices.Index(rows, after) + 1
	}
	l := t.list
	l.gone = append(slices.Clone(l.gone), block...)
	t.m.arrangeAgents(l.withFolded(slices.Insert(rows, to, block...)))
}

// followProject moves agent id, now in the team of lead, to its lead's project,
// or the one that waits to move to, if the agents are grouped by project, where
// it would not be on the lead's card otherwise.
func (m *model) followProject(id, lead string) {
	if signal.Peek(m.Prefs).AgentGroup != agentGroupFolder {
		return
	}
	sections := signal.Untrack(func() []sessionGroup {
		sessions, _ := m.previewMoves(m.sessions.peekList())
		return m.sectionsNow(signal.Peek(m.Spaces), sessions)
	})
	i := slices.IndexFunc(sections, func(g sessionGroup) bool { _, ok := sessionIn(g.Sessions, lead); return ok })
	if i < 0 {
		return
	}
	m.moveSession(id, sections[i])
}

// landIn has the move of agent id, if there is one, end in the space agent lead
// is listed in. What it returns has it end where it did before, unless it was
// put elsewhere since.
func (m *model) landIn(id, lead string) (restore func()) {
	mv := m.moveOf(id).shown()
	to, ok := m.session(lead)
	if mv == nil || !ok {
		return func() {}
	}
	was := *mv
	w := m.whereabouts()
	mv.space = m.listedSpace(w, to)
	if at, _ := w.set.placeOf(mv.section, mv.owners); w.set.spaceID(at) != mv.space {
		mv.section, mv.owners = "", nil // the lead is kept apart from it
	}
	is := *mv
	m.setMove(id, m.moveOf(id))
	return func() {
		if cur := m.moveOf(id); cur.shown() == mv && mv.space == is.space && mv.section == is.section && mv.from == is.from {
			mv.space, mv.section, mv.owners, mv.from = was.space, was.section, was.owners, was.from
			m.setMove(id, cur)
		}
	}
}

// listedSpace is the ID of the space of w that the sidebar lists session s in:
// where it goes, while it is on the move.
func (m *model) listedSpace(w whereabouts, s *protocol.SessionInfo) string {
	if mv := m.moveOf(s.GetId()).shown(); mv != nil {
		return mv.spaceAhead(w, s)
	}
	return w.set.spaceID(w.of(s))
}

// teamDropRows is child, a group's rows, each of which is of one of teams, with
// where on them an agent dropped joins or leaves a team.
//
// The middle of a lead's row, or of the row of one that leads none yet, and a
// team's card but for its edges take it in. The edges, and what is around the
// cards, are left to the drags that order the rows, and to one of a card for
// leaving it. All of it is where the rows are at rest: they make no room for a
// row that would leave the list they are of.
type teamDropRows struct {
	*teamDrops
	child ggui.Widget
	drag  *agentDrag
	teams [][]string
	// kids are the drags of the teams' cards, by lead.
	kids map[string]*agentDrag
	line color.Color
}

// teamEdge is how much of a row, at either end of it or of its card, a drop
// beside it has. Between two there is twice as much.
const teamEdge = 0.3

func (w *teamDropRows) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	w.line = ggui.ResolveColor(skin.AccentBright, env)
	return ggui.MeasureWidget(w.child, c, env)
}

func (w *teamDropRows) Paint(dst *ggui.Canvas, r ggui.Rect) {
	dst.Paint(w.child, r)
	if !signal.Get(w.m.layout.Dragging) {
		return
	}
	w.leaveZones(dst, r)
	clip, clipped := dst.ClipBounds()
	// Over the zone of the list the agent is dragged in, whichever that is: one
	// painted after this has its own in an overlay as well.
	dst.Overlay(func(o *ggui.Canvas) {
		o.Overlay(func(o *ggui.Canvas) {
			for i, team := range w.teams {
				zone := w.drag.rects[i]
				edge := teamEdge * zone.Size.H
				if kids := w.kids[team[0]]; kids != nil {
					edge = teamEdge * kids.rects[0].Size.H
				}
				top, bottom := r.Origin.Y+zone.Origin.Y+edge, r.Origin.Y+zone.Origin.Y+zone.Size.H-edge
				if clipped {
					top, bottom = max(top, clip.Origin.Y), min(bottom, clip.Origin.Y+clip.Size.H)
				}
				if bottom > top {
					o.HitPointer(ggui.Rct(ggui.Pt(r.Origin.X, top), ggui.Sz(r.Size.W, bottom-top)),
						&joinDrop{list: w, team: team, foot: r.Origin.Y + zone.Origin.Y + zone.Size.H - top})
				}
			}
			if clipped {
				o = o.Clip(clip)
			}
			w.paintAim(o.Inert(), r)
		})
	})
}

// teamAim is what a drag over a list would do there: join the team of lead,
// before the at-th of the others on its card or, for -1, as the last of them,
// or leave its own for between two rows, y down the list.
type teamAim struct {
	lead   string
	at     int
	leaves bool
	y      float64
}

// paintAim outlines the row or card of the team the agent dragged would join,
// and draws a line where it would go among the rows of the card, or of the list
// for one that leaves.
func (w *teamDropRows) paintAim(dst *ggui.Canvas, r ggui.Rect) {
	if card, radius, ok := w.outlined(); ok {
		dst.StrokeRoundRect(ggui.Rct(r.Origin.Add(card.Origin), card.Size), radius, 1, w.line)
	}
	if y, ok := w.landsAt(); ok {
		dst.FillRoundRect(ggui.Rct(r.Origin.Add(ggui.Pt(agentRowSide, y-1)), ggui.Sz(r.Size.W-2*agentRowSide, 2)), 1, w.line)
	}
}

// outlined is where in the list the row or card is that the agent dragged would
// join, and how round it is.
func (w *teamDropRows) outlined() (card ggui.Rect, radius float64, ok bool) {
	lead := w.drag.aim.lead
	i := slices.IndexFunc(w.teams, func(team []string) bool { return team[0] == lead })
	if i < 0 {
		return ggui.Rect{}, 0, false
	}
	return w.drag.rects[i], pick(w.kids[lead] != nil, teamFrameRadius, 8.0), true
}

// landsAt is how far down the list, between two rows, the agent dragged would
// go, if it would be put between two.
func (w *teamDropRows) landsAt() (y float64, ok bool) {
	aim := w.drag.aim
	if aim.leaves {
		return aim.y, true
	}
	card, _, ok := w.outlined()
	kids := w.kids[aim.lead]
	if !ok || kids == nil || aim.at < 0 {
		return 0, false
	}
	y = kids.height()
	if aim.at < len(kids.rects) {
		y = kids.rects[aim.at].Origin.Y
	}
	return card.Origin.Y + card.Size.H - teamFrameSide - kids.height() + y, true
}

// leaveZones has the halves of each row, and what is past the list's ends, take
// an agent dragged off the card it is on, short of that card.
func (w *teamDropRows) leaveZones(dst *ggui.Canvas, r ggui.Rect) {
	zone := func(top, height float64, z leaveDrop) {
		z.list = w
		dst.HitPointer(ggui.Rct(r.Origin.Add(ggui.Pt(0, top)), ggui.Sz(r.Size.W, height)), &z)
	}
	for i, team := range w.teams {
		first, last, row := team[0], team[len(team)-1], w.drag.rects[i]
		half := row.Size.H / 2
		if i == 0 {
			above := min(w.drag.above, agentHeadingSlop)
			zone(-above, above, leaveDrop{before: first, end: true})
		}
		zone(row.Origin.Y, half, leaveDrop{row: first, before: first, y: row.Origin.Y})
		zone(row.Origin.Y+half, half+agentRowGap, leaveDrop{row: first, after: last, y: row.Origin.Y + row.Size.H})
		if i == len(w.teams)-1 {
			zone(row.Origin.Y+row.Size.H, w.drag.below, leaveDrop{after: last, end: true, y: row.Origin.Y + row.Size.H})
		}
	}
}

// joinDrop is a team that an agent is dropped on to join it.
type joinDrop struct {
	list *teamDropRows
	team []string
	foot float64 // how far the zone's top is above the card's end
}

type joinDropKey struct {
	drag *agentDrag
	lead string
}

func (z *joinDrop) HitID() any                           { return joinDropKey{z.list.drag, z.team[0]} }
func (z *joinDrop) HandlePointer(ggui.PointerEvent) bool { return false }
func (z *joinDrop) DropOver(_ any, at ggui.Point)        { z.list.drag.aim.at = z.place(at.Y) }

func (z *joinDrop) DropHover(over bool) {
	z.list.drag.aim = teamAim{}
	if over {
		z.list.drag.aim = teamAim{lead: z.team[0], at: -1}
	}
}

func (z *joinDrop) AcceptsDrop(v any) bool {
	d, ok := v.(tabDrag)
	return ok && z.list.joins(d.ID, z.team[0])
}

func (z *joinDrop) Drop(v any, at ggui.Point) {
	z.list.m.endDrag()
	z.list.join(v.(tabDrag).ID, z.team, z.place(at.Y))
}

// place is the index among the others of the team's card that a drop y down
// the zone goes before, -1 on their lead.
func (z *joinDrop) place(y float64) int {
	kids := z.list.kids[z.team[0]]
	if kids == nil {
		return -1
	}
	foot := z.foot - y - teamFrameSide
	if foot > kids.height() {
		return -1
	}
	return kids.rowAt(foot)
}

// leaveDrop is where an agent dragged off its own card is dropped to leave its
// team: half a row or card, whose first agent is row, or past an end of the
// list. It goes after the row after, or before the row before. One of another
// project is left to the list's group (agentGroupDrop), which it moves to.
type leaveDrop struct {
	list               *teamDropRows
	row, after, before string
	end                bool
	y                  float64 // where between the list's rows that is
}

type leaveDropKey struct {
	drag          *agentDrag
	after, before string
	end           bool
}

func (z *leaveDrop) HitID() any                           { return leaveDropKey{z.list.drag, z.after, z.before, z.end} }
func (z *leaveDrop) HandlePointer(ggui.PointerEvent) bool { return false }
func (z *leaveDrop) DropOver(any, ggui.Point)             {}

func (z *leaveDrop) DropHover(over bool) {
	z.list.drag.aim = teamAim{}
	if over {
		z.list.drag.aim = teamAim{leaves: true, y: z.y}
	}
}

func (z *leaveDrop) AcceptsDrop(v any) bool {
	d, ok := v.(tabDrag)
	return ok && z.list.here(d.ID) && z.list.leaves(d.ID) && z.list.list.leads[d.ID] != z.row
}

func (z *leaveDrop) Drop(v any, _ ggui.Point) {
	z.list.m.endDrag()
	z.list.leave(v.(tabDrag).ID, z.after, z.before)
}
