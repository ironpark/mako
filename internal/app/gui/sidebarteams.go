package gui

import (
	"fmt"
	"image/color"
	"maps"
	"slices"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/app/gui/surface"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// The agents an agent spawned through Mako are listed under it, as its team:
// its own row first, a double rule, then theirs, those they spawned in turn
// among them. A chevron before the lead's icon folds the rest away. A team
// holds only what its group of the list does, so an agent whose lead is in
// another group, or filtered out, has a row of its own. Grouped by project, so
// has one whose lead works in another project, pinned or not, but the lead's
// chevron folds those away too. The projects' headings stay.

// projectKey is the project of section g to teams: the chats in none are
// together.
func projectKey(g sessionGroup) string { return pick(g.None, "", g.Key) }

// teamLeads are, of the agents ids listed together, those under another of
// them, by each. Those of a team have the same in lists, as their project.
func (x sessionIndex) teamLeads(ids []string, lists map[string]string) map[string]string {
	in := map[string][]string{}
	for _, id := range ids {
		in[lists[id]] = append(in[lists[id]], id)
	}
	leads := map[string]string{}
	for _, ids := range in {
		maps.Copy(leads, x.tabHosts(ids))
	}
	return leads
}

// underPins are those of the agents ids, all a list has, that go under Pinned:
// those pinned, and the team each of these leads, by lists as in teamLeads.
func (x sessionIndex) underPins(ids, pinned []string, lists map[string]string) map[string]bool {
	leads := map[string][]string{}
	for _, id := range ids {
		if slices.Contains(pinned, id) {
			leads[lists[id]] = append(leads[lists[id]], id)
		}
	}
	under := map[string]bool{}
	for _, id := range ids {
		under[id] = slices.Contains(pinned, id) || x.hostIn(leads[lists[id]], id) != ""
	}
	return under
}

// teamed is ids with each team together, its lead first and the others in the
// order they had. leads has the lead of each that is under one. A team goes
// where its lead was, or without byLead where the first of it was.
func teamed(ids []string, leads map[string]string, byLead bool) []string {
	under := map[string][]string{}
	for _, id := range ids {
		if lead := leads[id]; lead != "" {
			under[lead] = append(under[lead], id)
		}
	}
	out := make([]string, 0, len(ids))
	placed := map[string]bool{}
	for _, id := range ids {
		lead := leads[id]
		if lead == "" {
			lead = id
		} else if byLead {
			continue
		}
		if !placed[lead] {
			placed[lead] = true
			out = append(append(out, lead), under[lead]...)
		}
	}
	return out
}

// listTeams puts the agents of l's groups in their teams. Where the latest or
// those waiting come first, one of its agents brings up the whole team. A
// status picked shows all of that status, so no team is folded then.
func (m *model) listTeams(l *agentList, family sessionIndex, projects map[string]string, v agentView) {
	l.leads, l.under, l.folded, l.hides, l.unfolds = map[string]string{}, map[string][]string{}, map[string]bool{}, map[string]bool{}, v.Filter != ""
	for i, g := range l.groups {
		leads := family.teamLeads(g.IDs, projects)
		l.groups[i].IDs = teamed(g.IDs, leads, v.Sort == agentSortManual || v.Sort == agentSortName)
		maps.Copy(l.leads, leads)
	}
	l.findUnder(family)
	folded := signal.Get(m.sessions.FoldedTeams)
	for lead, ids := range l.under {
		if !folded[lead] || l.unfolds {
			continue
		}
		l.folded[lead] = true
		for _, id := range ids {
			l.hides[id] = true
		}
	}
}

// findUnder finds the agents each lead folds away: those of its team and, among
// the projects, all it spawned in any of them, and they in turn. One pinned
// without its lead stays, and one in another's team has no chevron of its own.
func (l *agentList) findUnder(family sessionIndex) {
	if !l.byProject() {
		for _, id := range l.ids() {
			if lead := l.leads[id]; lead != "" {
				l.under[lead] = append(l.under[lead], id)
			}
		}
		return
	}
	pinned := map[string]bool{} // of each agent listed, whether it is
	for _, g := range l.groups {
		for _, id := range g.IDs {
			pinned[id] = g.Pinned
		}
	}
	for _, id := range l.ids() {
		for _, lead := range family.ancestors(id) {
			at, listed := pinned[lead]
			if !listed || l.leads[lead] != "" || pinned[id] && !at || slices.Contains(family.ancestors(lead), id) {
				continue
			}
			l.under[lead] = append(l.under[lead], id)
		}
	}
}

// leading reports whether agent id has a team to fold, folded or not.
func (l agentList) leading(id string) bool { return len(l.under[id]) > 0 }

// carded reports whether agent id has rows of its team on a card under it.
func (l agentList) carded(id string) bool {
	for kid, lead := range l.leads {
		if lead == id && !l.hidden(kid) {
			return true
		}
	}
	return false
}

// hidden reports whether agent id is folded away under one that leads it.
func (l agentList) hidden(id string) bool { return l.hides[id] }

// foldedUnder are the agents the folded team of lead hides.
func (l agentList) foldedUnder(lead string) []string {
	if !l.folded[lead] {
		return nil
	}
	return l.under[lead]
}

// rows are the agents the list has rows of, from its top.
func (l agentList) rows() []string { return slices.DeleteFunc(l.ids(), l.hidden) }

// withFolded is rows, those the list has as the user put them, with the agents
// folded away in their places too: after the one before each in its group, so
// after its lead, or in a project that all are away in, after those above it.
func (l agentList) withFolded(rows []string) []string {
	rows = slices.Clone(rows)
	end := 0 // of the groups so far
	for _, g := range l.groups {
		in := slices.DeleteFunc(slices.Clone(g.IDs), func(id string) bool { return slices.Contains(l.gone, id) })
		at := end
		if first := slices.IndexFunc(in, func(id string) bool { return slices.Contains(rows, id) }); first >= 0 {
			at = slices.Index(rows, in[first])
		}
		for _, id := range in {
			if i := slices.Index(rows, id); i >= 0 {
				at = i + 1
			} else {
				rows = slices.Insert(rows, at, id)
				at++
				end++
			}
			end = max(end, at)
		}
	}
	return rows
}

// teams are the rows ids of a group by team, each lead with those under it,
// and every other row alone.
func (l agentList) teams(ids []string) [][]string {
	var teams [][]string
	for _, id := range ids {
		if n := len(teams) - 1; n >= 0 && l.leads[id] != "" && l.leads[id] == teams[n][0] {
			teams[n] = append(teams[n], id)
		} else {
			teams = append(teams, []string{id})
		}
	}
	return teams
}

// inTeams is heads, the first of each of teams, with the rest of each.
func inTeams(heads []string, teams [][]string) []string {
	var ids []string
	for _, head := range heads {
		for _, team := range teams {
			if team[0] == head {
				ids = append(ids, team...)
			}
		}
	}
	return ids
}

// foldTeam folds the team of session lead in the sidebar, or opens it. The
// lead's node is noted at once, for a lead gone before the next poll.
func (m *model) foldTeam(lead string, fold bool) {
	if s, listed := sessionIn(m.sessions.peekList(), lead); listed && fold {
		m.sessions.foldedLeads[lead] = foldedLead{node: s.GetNodeId()}
	}
	signal.Update(m.sessions.FoldedTeams, func(folded map[string]bool) map[string]bool {
		next := maps.Clone(folded)
		if next == nil {
			next = map[string]bool{}
		}
		if fold {
			next[lead] = true
		} else {
			delete(next, lead)
		}
		return next
	})
}

// foldedLead is the node the lead of a folded team works on, and since when it
// is missing there, zero while it is not.
type foldedLead struct {
	node    string
	missing time.Time
}

// tidyFoldedTeams forgets that the teams of leads gone for good are folded:
// missing for leftoverAfter while their node was live, and not to be brought
// back with an undo. One whose node is out of reach may come back. UI
// goroutine.
func (m *model) tidyFoldedTeams(sessions []*protocol.SessionInfo, live map[string]bool, now time.Time) {
	folded, leads := signal.Peek(m.sessions.FoldedTeams), m.sessions.foldedLeads
	maps.DeleteFunc(leads, func(id string, _ foldedLead) bool { return !folded[id] })
	for id := range folded {
		lead, known := leads[id]
		s, listed := sessionIn(sessions, id)
		switch {
		case listed:
			lead = foldedLead{node: s.GetNodeId()}
		case known && !live[lead.node], m.sessions.canUndoClose(id):
			lead.missing = time.Time{}
		case lead.missing.IsZero():
			lead.missing = now
		case now.Sub(lead.missing) >= leftoverAfter:
			delete(leads, id)
			m.foldTeam(id, false)
			continue
		}
		leads[id] = lead
	}
}

// teamColor is the color of what the agents ids, hidden in a folded team, are
// at: one that waits on the user before those at work.
func teamColor(m *model, ids []string) color.Color {
	if len(ids) == 0 {
		return skin.Muted // following no session
	}
	status := signal.Get(ggui.Derived(func(ggui.Read) agentStatus {
		m.sessions.unread()
		most := agentIdle
		for _, s := range m.sessions.list() {
			if slices.Contains(ids, s.GetId()) {
				most = min(most, m.statusOf(s))
			}
		}
		return most
	}))
	if status == agentWaiting || status == agentWorking {
		return statusColor(status)
	}
	return skin.Muted
}

// foldedTeam is a row's title and how many agents its folded team hides.
func foldedTeam(m *model, title ggui.Widget, hidden []string) ggui.Widget {
	if len(hidden) == 0 {
		return title
	}
	count := ggui.Reactive(func() ggui.Widget {
		return widget.Text(fmt.Sprintf("+%d", len(hidden))).Size(11).Weight(ggui.WeightSemibold).Color(teamColor(m, hidden)).NoWrap()
	})
	return surface.Widget(&countedTitle{title: title, count: count})
}

// countedTitle has a count right after a title, left out where the title would
// have less than countedTitleMin beside it.
type countedTitle struct {
	title, count ggui.Widget
	at           ggui.Size // the title's
	beside       ggui.Size // the count's, zero when left out
}

const (
	countedTitleMin = 40.0
	countedTitleGap = 6.0
)

func (t *countedTitle) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	loose := ggui.Constraints{MaxW: c.MaxW, MaxH: c.MaxH}
	t.beside = ggui.MeasureWidget(t.count, loose, env)
	if room := c.MaxW - t.beside.W - countedTitleGap; room >= countedTitleMin {
		loose.MaxW = room
	} else {
		t.beside = ggui.Size{}
	}
	t.at = ggui.MeasureWidget(t.title, loose, env)
	w := t.at.W
	if t.beside.W > 0 {
		w += countedTitleGap + t.beside.W
	}
	return c.Constrain(ggui.Sz(w, max(t.at.H, t.beside.H)))
}

func (t *countedTitle) Paint(dst *ggui.Canvas, r ggui.Rect) {
	middle := func(x float64, size ggui.Size) ggui.Rect {
		return ggui.Rct(r.Origin.Add(ggui.Pt(x, (r.Size.H-size.H)/2)), size)
	}
	dst.Paint(t.title, middle(0, t.at))
	if t.beside.W > 0 {
		dst.Paint(t.count, middle(t.at.W+countedTitleGap, t.beside))
	}
}

// teamToggleKey is the identity of the chevron in the row of key.
type teamToggleKey struct{ row agentRowKey }

// teamLeadRow is row, a team lead's, with the chevron that folds its team, or
// opens it over the agents hidden, in the margin before its icon, so that what
// is in the row lines up with those around it, on the team's card or not.
func teamLeadRow(m *model, row ggui.Widget, key agentRowKey, hidden []string, carded bool) ggui.Widget {
	folded := len(hidden) > 0
	label := pick(folded, T("Expand team"), T("Collapse team"))
	face := ggui.Reactive(func() ggui.Widget {
		return widget.Center(icon(pick(folded, "chevron-right", "chevron-down")).Size(10).Color(teamColor(m, hidden)))
	})
	chevron := ui.ButtonWith(face, func(ggui.UI) { m.foldTeam(key.id, !folded) }).
		Ghost().Pad(0).Radius(4).Name(label).Key(teamToggleKey{key})
	return surface.Widget(&teamLead{row: row, chevron: ui.Tooltip(chevron, label), out: pick(carded, teamFrameSide, 0)})
}

// teamChevronWidth is how much of a row's start its chevron takes.
const teamChevronWidth = 13.0

type teamLead struct {
	row, chevron ggui.Widget
	out          float64 // how far before the row the chevron starts, on the team's card
}

func (t *teamLead) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	size := ggui.MeasureWidget(t.row, c, env)
	ggui.MeasureWidget(t.chevron, ggui.Tight(ggui.Sz(teamChevronWidth, size.H)), env)
	return size
}

func (t *teamLead) Paint(dst *ggui.Canvas, r ggui.Rect) {
	dst.Paint(t.row, r)
	dst.Paint(t.chevron, ggui.Rct(r.Origin.Sub(ggui.Pt(t.out, 0)), ggui.Sz(teamChevronWidth, r.Size.H)))
}

// teamRows is an open team: its lead's row over those of its agents, kids.
// The rule between folds with the last of either.
func teamRows(lead, kids ggui.Widget, team []string, folds []rowFold) ggui.Widget {
	line := func() ggui.Widget { return widget.EmptyBox().Height(1).Fill(skin.BorderAccent) }
	rule := ggui.Widget(widget.Box(widget.Column(line(), line()).Gap(2).Stretch()).Pad(2, 8))
	f, going := foldOf(folds, team[0])
	if !going {
		f, going = groupFold(agentGroup{IDs: team[1:]}, folds)
	}
	if going {
		rule = folding(rule, f, true)
	}
	return surface.Widget(&teamFrame{child: widget.Column(lead, rule, kids).Stretch()})
}

// teamFrame is a card with a team's rows on it, as wide as any other row: what
// it takes at their sides agentTag.side leaves out of their margins.
type teamFrame struct {
	child      ggui.Widget
	fill, line color.Color
}

const (
	teamFrameSide   = 3.0
	teamFrameRadius = 8 + teamFrameSide
)

func (f *teamFrame) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	f.fill, f.line = ggui.ResolveColor(skin.Surface2, env), ggui.ResolveColor(skin.BorderAccent, env)
	c.MinW, c.MaxW = max(c.MinW-2*teamFrameSide, 0), c.MaxW-2*teamFrameSide
	size := ggui.MeasureWidget(f.child, c, env)
	return ggui.Sz(size.W+2*teamFrameSide, size.H+2*teamFrameSide)
}

func (f *teamFrame) Paint(dst *ggui.Canvas, r ggui.Rect) {
	dst.FillRoundRect(r, teamFrameRadius, f.fill)
	dst.StrokeRoundRect(r, teamFrameRadius, 1, f.line)
	dst.Paint(f.child, ggui.Rct(r.Origin.Add(ggui.Pt(teamFrameSide, teamFrameSide)), ggui.Sz(r.Size.W-2*teamFrameSide, r.Size.H-2*teamFrameSide)))
}
