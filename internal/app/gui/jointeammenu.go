package gui

import (
	"cmp"
	"slices"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// Joining and leaving a team without dragging: from an agent's menu and the
// command palette, with a picker of the agents whose team it can join.

// teamPick is the picker of the lead for an agent, in one window.
type teamPick struct {
	open  *ggui.StateValue[bool]
	query *ggui.StateValue[string]
	id    string   // the agent to join
	leads []string // whose teams it can, as the picker opened
	list  *picker
}

// teamPickIn is the picker of the window owner.
func (s *pickerState) teamPickIn(owner string) *teamPick {
	p := s.teams[owner]
	if p == nil {
		p = &teamPick{open: ggui.State(false), query: ggui.State("")}
		s.teams[owner] = p
	}
	return p
}

// teamPicker is that picker over its window.
func teamPicker(m *model, owner string) ggui.Widget {
	p := m.pickers.teamPickIn(owner)
	p.list = newPicker(p.open, p.query, func(q string) []pickRow { return m.leadRows(p, q) })
	p.list.Placeholder = T("Add to the team of…")
	p.list.Name = T("Agents")
	p.list.Empty = T("No agents here.")
	p.list.Action = T("Add to team")
	return p.list.dialog()
}

// askTeamLead opens the picker for agent id in the window the user is in.
func (m *model) askTeamLead(id string) {
	p := m.pickers.teamPickIn(m.focusedWindow())
	p.id, p.leads = id, m.teamsToJoin(id)
	signal.Set(p.query, "")
	if p.list != nil {
		p.list.refresh()
	}
	signal.Set(p.open, true)
}

// teamsToJoin are the agents whose team agent id can join, those of its own
// project first, and of each the latest to say something first.
func (m *model) teamsToJoin(id string) []string {
	own, _ := m.session(id)
	sessions := slices.DeleteFunc(slices.Clone(m.sessions.peekList()), func(s *protocol.SessionInfo) bool {
		return m.archived(s.GetId()) || !m.canJoinTeam(id, s.GetId())
	})
	projects, printed := m.projectsNow(), signal.Peek(m.sessions.Printed)
	away := func(s *protocol.SessionInfo) int {
		return pick(sectionID(projects, s) == sectionID(projects, own), 0, 1)
	}
	slices.SortStableFunc(sessions, func(a, b *protocol.SessionInfo) int {
		return cmp.Or(cmp.Compare(away(a), away(b)), printed[b.GetId()].Compare(printed[a.GetId()]))
	})
	return sessionIDs(sessions)
}

// leadRows are the agents p offers that match q.
func (m *model) leadRows(p *teamPick, q string) []pickRow {
	sessions := m.sessions.peekList()
	type ranked struct {
		row   pickRow
		score int
	}
	var found []ranked
	for _, id := range p.leads {
		s, ok := sessionIn(sessions, id)
		if !ok {
			continue
		}
		label := m.nameOf(id)
		score, hits, ok := fuzzyMatch(label, q)
		if !ok {
			continue
		}
		detail := prettyPath(s.GetProject())
		if n := len(teamOf(sessions, id)); n > 0 {
			detail = Tf("Team of %d", n) + " · " + detail
		}
		agent := p.id
		found = append(found, ranked{pickRow{Label: label, Hits: hits, Detail: detail, Icon: agentGlyph(s.GetAgent(), skin.Muted).Size(15), Run: func() { m.joinTeam(agent, id) }}, score})
	}
	slices.SortStableFunc(found, func(a, b ranked) int { return cmp.Compare(b.score, a.score) })
	rows := make([]pickRow, len(found))
	for i, f := range found {
		rows[i] = f.row
	}
	return rows
}

// joinTeam puts agent id in the team of lead, last of it.
func (m *model) joinTeam(id, lead string) {
	m.setTeam(id, lead, func() {
		m.placeLast(id, lead)
		m.followProject(id, lead)
	})
}

// leaveTeam takes agent id out of its team.
func (m *model) leaveTeam(id string) { m.setTeam(id, "", func() {}) }

// placeLast puts agent id after the others of lead's team in the user's order,
// which the row over the lead's reply box has whatever the agents are sorted by.
// Where the sidebar has it too, those of its own team go along.
func (m *model) placeLast(id, lead string) {
	p := signal.Peek(m.Prefs)
	if p.AgentSort != agentSortManual {
		team := signal.Untrack(func() []string { return sessionIDs(m.teamInOrder(lead)) })
		m.arrangeTeam(append(slices.DeleteFunc(team, func(o string) bool { return o == id }), id))
		return
	}
	family := indexSessions(m.sessions.peekList())
	own, team := sessionIDs(family.family(id)), sessionIDs(family.family(lead))
	var block, order []string
	for _, o := range p.AgentOrder {
		if slices.Contains(own, o) {
			block = append(block, o)
		} else {
			order = append(order, o)
		}
	}
	last := -1
	for i, o := range order {
		if slices.Contains(team, o) {
			last = i
		}
	}
	m.arrangeAgents(slices.Insert(order, last+1, block...))
}

// memberItems are the entries of agent id's menu for its team.
func memberItems(m *model, id string) []ui.MenuEntry {
	var items []ui.MenuEntry
	if len(m.teamsToJoin(id)) > 0 {
		items = append(items, ui.MenuItem(T("Add to team…"), func(ggui.UI) { m.askTeamLead(id) }))
	}
	if m.canLeaveTeam(id) {
		items = append(items, ui.MenuItem(T("Take out of team"), func(ggui.UI) { m.leaveTeam(id) }))
	}
	return items
}
