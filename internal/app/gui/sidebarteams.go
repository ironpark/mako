package gui

import (
	"image/color"
	"maps"
	"slices"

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
// another group, or filtered out, has a row of its own.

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
func (m *model) listTeams(l *agentList, family sessionIndex, v agentView) {
	l.leads, l.folded = map[string]string{}, map[string]bool{}
	folded := signal.Get(m.sessions.FoldedTeams)
	for i, g := range l.groups {
		leads := family.tabHosts(g.IDs)
		l.groups[i].IDs = teamed(g.IDs, leads, v.Sort == agentSortManual || v.Sort == agentSortName)
		for id, lead := range leads {
			l.leads[id] = lead
			if folded[lead] && v.Filter == "" {
				l.folded[lead] = true
			}
		}
	}
}

// leading reports whether agent id has others listed under it, folded or not.
func (l agentList) leading(id string) bool {
	for _, lead := range l.leads {
		if lead == id {
			return true
		}
	}
	return false
}

// hidden reports whether agent id's team is folded over it.
func (l agentList) hidden(id string) bool { return l.folded[l.leads[id]] }

// foldedUnder are the agents hidden in the folded team of lead.
func (l agentList) foldedUnder(lead string) []string {
	if !l.folded[lead] {
		return nil
	}
	return slices.DeleteFunc(l.ids(), func(id string) bool { return l.leads[id] != lead })
}

// rows are the agents the list has rows of, from its top.
func (l agentList) rows() []string { return slices.DeleteFunc(l.ids(), l.hidden) }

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

// foldTeam folds the team of session lead in the sidebar, or opens it.
func (m *model) foldTeam(lead string, fold bool) {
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

// foldedTeamMarks says in a lead's row how the agents hidden in its team are.
func foldedTeamMarks(m *model, ids []string) ggui.Widget {
	var kids []*protocol.SessionInfo
	for _, id := range ids {
		if s, ok := sessionIn(m.sessions.peekList(), id); ok {
			kids = append(kids, s)
		}
	}
	return familyMarks(m, kids)
}

// teamToggleKey is the identity of the chevron in the row of key.
type teamToggleKey struct{ row agentRowKey }

// teamLeadRow is row, a team lead's, with the chevron that folds its team in
// the margin before its icon, so that what is in it lines up with the rows
// around it.
func teamLeadRow(m *model, row ggui.Widget, key agentRowKey, folded bool) ggui.Widget {
	label := pick(folded, T("Expand team"), T("Collapse team"))
	chevron := ui.ButtonWith(widget.Center(icon(pick(folded, "chevron-right", "chevron-down")).Size(10).Color(skin.Muted)),
		func(ggui.UI) { m.foldTeam(key.id, !folded) }).Ghost().Pad(0).Radius(4).Name(label).Key(teamToggleKey{key})
	return surface.Widget(&teamLead{row: row, chevron: ui.Tooltip(chevron, label)})
}

// teamChevronWidth is how much of a row's start its chevron takes.
const teamChevronWidth = 13.0

type teamLead struct{ row, chevron ggui.Widget }

func (t *teamLead) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	size := ggui.MeasureWidget(t.row, c, env)
	ggui.MeasureWidget(t.chevron, ggui.Tight(ggui.Sz(teamChevronWidth, size.H)), env)
	return size
}

func (t *teamLead) Paint(dst *ggui.Canvas, r ggui.Rect) {
	dst.Paint(t.row, r)
	dst.Paint(t.chevron, ggui.Rct(r.Origin, ggui.Sz(teamChevronWidth, r.Size.H)))
}

// teamRows is an open team: its lead's row over those of its agents, kids.
// The rule between folds with the last of either.
func teamRows(lead, kids ggui.Widget, team []string, folds []rowFold) ggui.Widget {
	rule := ggui.Widget(widget.Box(widget.Column(hline(), hline()).Gap(2).Stretch()).Pad(2, 8))
	f, going := foldOf(folds, team[0])
	if !going {
		f, going = groupFold(agentGroup{IDs: team[1:]}, folds)
	}
	if going {
		rule = folding(rule, f, true)
	}
	return surface.Widget(&teamFrame{child: widget.Column(lead, rule, kids).Stretch()})
}

// teamFrame is a card behind a team's rows. It reaches into the margins of the
// list, so that the rows in it line up with those around it.
type teamFrame struct {
	child      ggui.Widget
	fill, line color.Color
}

const (
	teamFrameSide = 3.0 // how far the card reaches past the rows' sides
	teamFrameEnd  = 3.0 // the room over and under the rows
)

func (f *teamFrame) Layout(c ggui.Constraints, env ggui.Env) ggui.Size {
	f.fill, f.line = ggui.ResolveColor(skin.Surface2, env), ggui.ResolveColor(skin.BorderAccent, env)
	size := ggui.MeasureWidget(f.child, c, env)
	size.H += 2 * teamFrameEnd
	return size
}

func (f *teamFrame) Paint(dst *ggui.Canvas, r ggui.Rect) {
	card := ggui.Rct(r.Origin.Sub(ggui.Pt(teamFrameSide, 0)), ggui.Sz(r.Size.W+2*teamFrameSide, r.Size.H))
	dst.FillRoundRect(card, 8+teamFrameSide, f.fill)
	dst.StrokeRoundRect(card, 8+teamFrameSide, 1, f.line)
	dst.Paint(f.child, ggui.Rct(r.Origin.Add(ggui.Pt(0, teamFrameEnd)), ggui.Sz(r.Size.W, r.Size.H-2*teamFrameEnd)))
}
