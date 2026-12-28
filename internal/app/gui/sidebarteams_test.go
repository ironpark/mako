package gui

import (
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/inspect"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// teamSessions are the sessions ant, bee, cat and dog, bee and dog spawned by
// ant.
func teamSessions() []*protocol.SessionInfo {
	all := slotSessions("ant", "bee", "cat", "dog")
	all[1].ParentSessionId, all[3].ParentSessionId = "ant000000", "ant000000"
	return all
}

func namesOf(ids []string) []string {
	var names []string
	for _, id := range ids {
		names = append(names, id[:3])
	}
	return names
}

// An agent's team is listed under it, in each group what of it the group has.
func TestATeamIsListedUnderItsLead(t *testing.T) {
	m := newShortcutsTestModel(t)
	sessions := teamSessions()
	sessions[0].Status, sessions[1].Status, sessions[2].Status = protocol.AgentWorking, protocol.AgentWorking, protocol.AgentWaiting
	signal.Set(m.sessions.Sessions, sessions)
	st := newSidebarState(m)
	list := func(v agentView) agentList {
		return signal.Untrack(func() agentList { return m.listAgents(st, 0, v) })
	}
	check := func(when string, l agentList, want ...string) {
		t.Helper()
		if got := namesOf(l.rows()); !slices.Equal(got, want) {
			t.Errorf("%s: %v, want %v", when, got, want)
		}
	}
	check("by name", list(agentView{Group: agentGroupNone, Sort: agentSortName}), "ant", "bee", "dog", "cat")
	check("waiting first", list(agentView{Group: agentGroupNone, Sort: agentSortStatus}), "cat", "ant", "bee", "dog")
	check("by status", list(agentView{Group: agentGroupStatus, Sort: agentSortName}), "cat", "ant", "bee", "dog")
	check("working", list(agentView{Group: agentGroupNone, Sort: agentSortName, Filter: "working"}), "ant", "bee")

	m.foldTeam("ant000000", true)
	l := list(agentView{Group: agentGroupNone, Sort: agentSortName})
	check("folded", l, "ant", "cat")
	if l.shown() != 4 || l.counts[""] != 4 || l.counts["working"] != 2 {
		t.Errorf("folded, the list counts %d, and %v", l.shown(), l.counts)
	}
	// A status picked shows every agent of it.
	check("working, folded", list(agentView{Group: agentGroupNone, Sort: agentSortName, Filter: "working"}), "ant", "bee")
	m.foldTeam("ant000000", false)

	// One that waits brings its team up, where those come first.
	sessions = teamSessions()
	sessions[2].Status, sessions[3].Status = protocol.AgentWorking, protocol.AgentWaiting
	signal.Set(m.sessions.Sessions, sessions)
	check("one of the team waits", list(agentView{Group: agentGroupNone, Sort: agentSortStatus}), "ant", "dog", "bee", "cat")

	// A pinned lead takes its team along, and one pinned alone leaves it.
	m.togglePin("dog000000")
	check("dog pinned", list(agentView{Group: agentGroupNone, Sort: agentSortName}), "dog", "ant", "bee", "cat")
	m.togglePin("dog000000")
	m.togglePin("cat000000")
	m.togglePin("ant000000")
	l = list(agentView{Group: agentGroupNone, Sort: agentSortName})
	check("ant and cat pinned", l, "ant", "bee", "dog", "cat")
	if len(l.groups) != 1 || !l.groups[0].Pinned {
		t.Errorf("ant's team is not pinned with it: %v", l.groups)
	}
}

// The chevron folds a team and opens it. The numbers go to the rows there are,
// and a row folded away can not be renamed in place.
func TestATeamFoldsInTheSidebar(t *testing.T) {
	useEnglish(t)
	m := newShortcutsTestModel(t)
	signal.Set(m.sessions.Sessions, teamSessions())
	m.setAgentView(func(p *prefs) { p.AgentSort, p.AgentCompact = agentSortName, true })
	p := newShortcutsProbe(t, m)
	row := func(name string) (ggui.Rect, bool) {
		for _, f := range p.FindAll(ggui.RoleButton) {
			if f.Label == name && f.Rect.Origin.X < 200 && f.Rect.Origin.Y > 100 {
				return f.Rect, true
			}
		}
		return ggui.Rect{}, false
	}
	goes := func(chord, want string) {
		t.Helper()
		m.selectSession(pick(want == "ant000000", "cat000000", "ant000000"))
		p.Frame()
		p.Key(chord)
		p.Frame()
		if got := m.layout.peekActiveTab(); got != want {
			t.Fatalf("%s went to %s, want %s", chord, got, want)
		}
	}
	p.Frame()
	ant, _ := row("ant")
	bee, okBee := row("bee")
	cat, okCat := row("cat")
	if !okBee || !okCat || ant.Origin.Y >= bee.Origin.Y || bee.Origin.Y >= cat.Origin.Y {
		t.Fatalf("ant at %v, bee at %v, cat at %v", ant, bee, cat)
	}
	if math.Abs(ant.Size.H-cat.Size.H) > .01 || math.Abs(bee.Size.H-cat.Size.H) > .01 || ant.Origin.X != bee.Origin.X || ant.Origin.X != cat.Origin.X+teamFrameSide {
		t.Fatalf("the rows do not line up: ant %v, bee %v, cat %v", ant, bee, cat)
	}
	// Their card takes from the rows' margins: what is in them is in line.
	drawn := map[string]float64{} // where each text starts
	p.OnInspect(func(f *inspect.Frame) {
		f.DescribeAll()
		clear(drawn)
		for _, n := range f.Nodes {
			if n.Name == "Text" {
				drawn[n.Label] = n.Rect.Origin.X
			}
		}
	})
	p.Frame()
	at := func(text string) float64 {
		t.Helper()
		x, ok := drawn[text]
		if !ok {
			t.Fatalf("no %s in the list:\n%s", text, p.Semantics())
		}
		return x
	}
	labels := agentSlotLabels(signal.Peek(m.Prefs), nil)
	if a, c := at("ant"), at("cat"); math.Abs(a-c) > .01 {
		t.Fatalf("ant's name is at %v and cat's at %v", a, c)
	}
	if a, c := at(labels[1]), at(labels[3]); math.Abs(a-c) > .01 {
		t.Fatalf("bee's shortcut is at %v and cat's at %v", a, c)
	}
	goes("cmd+2", "bee000000")
	goes("cmd+4", "cat000000")

	p.Tap("Collapse team")
	p.Frame()
	if _, ok := row("bee"); ok {
		t.Fatalf("bee has a row in a folded team:\n%s", p.Semantics())
	}
	if _, ok := drawn["+2"]; !ok {
		t.Fatalf("the folded team does not say how many it hides: %v", drawn)
	}
	goes("cmd+2", "cat000000")
	if signal.Untrack(func() bool { return m.showsAgentRow("", "bee000000") }) {
		t.Fatal("bee would be renamed in a row that is not there")
	}

	p.Tap("Expand team")
	p.Frame()
	if _, ok := row("bee"); !ok {
		t.Fatalf("bee has no row in the team opened again:\n%s", p.Semantics())
	}
}

// A lead dragged takes its team with it, and an agent dragged in its team
// stays in it.
func TestATeamIsDraggedAsOne(t *testing.T) {
	for _, folded := range []bool{false, true} {
		t.Run(fmt.Sprintf("folded %v", folded), func(t *testing.T) {
			m := newShortcutsTestModel(t)
			signal.Set(m.sessions.Sessions, teamSessions())
			m.setAgentView(func(p *prefs) { p.AgentSort, p.AgentCompact = agentSortName, true })
			m.foldTeam("ant000000", folded)
			p := newShortcutsProbe(t, m)
			check := func(when string, want ...string) {
				t.Helper()
				l := signal.Untrack(func() agentList { return m.listAgents(newSidebarState(m), 0, signal.Peek(newSidebarState(m).view)) })
				if got := namesOf(l.ids()); !slices.Equal(got, want) {
					t.Fatalf("%s: %v, want %v", when, got, want)
				}
			}
			dragRow(t, p, sidebarRowAt(t, p, "ant"), sidebarRowAt(t, p, "cat").Add(ggui.Pt(0, 34)))
			check("ant dragged under cat", "cat", "ant", "bee", "dog")
			if folded {
				return
			}
			dragRow(t, p, sidebarRowAt(t, p, "dog"), sidebarRowAt(t, p, "bee").Add(ggui.Pt(0, -8)))
			check("dog dragged over bee", "cat", "ant", "dog", "bee")
			dragRow(t, p, sidebarRowAt(t, p, "cat"), sidebarRowAt(t, p, "bee").Add(ggui.Pt(0, 34)))
			check("cat dragged under the team", "ant", "dog", "bee", "cat")
		})
	}
}

// Grouped by project, a team is all in its lead's, wherever its agents work,
// and the headings count it there. Dragged within its team, an agent stays in
// the project it works in.
func TestATeamAcrossProjectsIsInItsLeads(t *testing.T) {
	m := newShortcutsTestModel(t)
	sessions := append(teamSessions(), slotSessions("eel")...)
	for i, dir := range []string{"/w/app", "/w/web", "/w/web", "/w/lib", "/w/web"} {
		// At work, one moved to another project would wait to go.
		sessions[i].Project, sessions[i].Agent, sessions[i].Status = dir, "claude", protocol.AgentWorking
	}
	signal.Set(m.sessions.Conn, connState{OK: true, Self: &protocol.Node{Id: "n1", Revision: protocol.Revision}})
	signal.Set(m.sessions.Sessions, sessions)
	m.setAgentView(func(p *prefs) { p.AgentGroup, p.AgentSort, p.AgentCompact = agentGroupFolder, agentSortName, true })
	groups := func() map[string][]string {
		st := newSidebarState(m)
		l := signal.Untrack(func() agentList { return m.listAgents(st, 0, signal.Peek(st.view)) })
		in := map[string][]string{}
		for _, g := range l.groups {
			in[l.where[g.IDs[0]]] = namesOf(g.IDs)
		}
		return in
	}
	check := func(when string, want map[string][]string) {
		t.Helper()
		if got := groups(); !maps.EqualFunc(got, want, slices.Equal) {
			t.Fatalf("%s: %v, want %v", when, got, want)
		}
	}
	p := newShortcutsProbe(t, m)
	var texts []string
	p.OnInspect(func(f *inspect.Frame) {
		f.DescribeAll()
		texts = nil
		for _, n := range f.Nodes {
			if n.Name == "Text" {
				texts = append(texts, n.Label)
			}
		}
	})
	counts := func(when string, want map[string]string) {
		t.Helper()
		p.Frame()
		for name, n := range want {
			found := false
			for i := range len(texts) - 1 {
				found = found || texts[i] == name && texts[i+1] == n
			}
			if !found {
				t.Fatalf("%s: the heading of %s does not count %s: %q", when, name, n, texts)
			}
		}
	}
	// lib has only dog, which is with ant, so it has no group.
	check("open", map[string][]string{"app": {"ant", "bee", "dog"}, "web": {"cat", "eel"}})
	counts("open", map[string]string{"app": "3", "web": "2"})
	m.foldTeam("ant000000", true)
	check("folded", map[string][]string{"app": {"ant", "bee", "dog"}, "web": {"cat", "eel"}})
	counts("folded", map[string]string{"app": "3", "web": "2"})
	m.foldTeam("ant000000", false)
	p.Frame()

	dragRow(t, p, sidebarRowAt(t, p, "dog"), sidebarRowAt(t, p, "bee").Add(ggui.Pt(0, -8)))
	check("dog dragged over bee", map[string][]string{"app": {"ant", "dog", "bee"}, "web": {"cat", "eel"}})
	for _, id := range []string{"bee000000", "dog000000"} {
		if mv := m.moveOf(id); mv != nil {
			t.Fatalf("%s is moved to %s by a drag in its team", id, mv.dir)
		}
	}

	// Without its lead, each is in its own project again.
	signal.Set(m.sessions.Sessions, sessions[1:])
	check("ant closed", map[string][]string{"web": {"bee", "cat", "eel"}, "lib": {"dog"}})
	counts("ant closed", map[string]string{"web": "3", "lib": "1"})
}

// Whoever spawned whom, whatever is folded and however they are listed, every
// agent is listed once, right after its lead or another of its team, and has a
// row unless its team is folded.
func TestTeamsLoseNoAgent(t *testing.T) {
	m := newShortcutsTestModel(t)
	st := newSidebarState(m)
	r := rand.New(rand.NewPCG(3, 38))
	for range 400 {
		var sessions []*protocol.SessionInfo
		n := 1 + r.IntN(9)
		folded := map[string]bool{}
		id := func(i int) string { return fmt.Sprintf("s%d", i) }
		for i := range n {
			s := &protocol.SessionInfo{Id: id(i), NodeId: "n1", Agent: []string{"claude", "codex"}[r.IntN(2)], Project: []string{"/w/a", "/w/b"}[r.IntN(2)], State: protocol.StateRunning,
				Status: []string{"", protocol.AgentWorking, protocol.AgentWaiting}[r.IntN(3)]}
			if r.IntN(3) > 0 {
				s.ParentSessionId = id(r.IntN(n)) // itself, or in a ring, too
			}
			sessions = append(sessions, s)
			folded[s.Id] = r.IntN(4) == 0
		}
		signal.Set(m.sessions.Sessions, sessions)
		signal.Set(m.sessions.FoldedTeams, folded)
		signal.Update(m.Spaces, func(l spaceList) spaceList { l.Pinned = []string{id(r.IntN(n))}; return l })
		v := agentView{Group: agentGroups[r.IntN(len(agentGroups))], Sort: agentSorts[r.IntN(len(agentSorts))]}
		l := signal.Untrack(func() agentList { return m.listAgents(st, 0, v) })
		if got, want := slices.Sorted(slices.Values(l.ids())), sessionIDs(sessions); !slices.Equal(got, want) {
			t.Fatalf("%v lists %v of %v", v, got, want)
		}
		if v.Group == agentGroupFolder {
			// Among the projects a team is never apart, but for what is pinned.
			var rest []string
			for _, g := range l.groups {
				if !g.Pinned {
					rest = append(rest, g.IDs...)
				}
			}
			for id, lead := range indexSessions(sessions).tabHosts(rest) {
				if l.leads[id] != lead {
					t.Fatalf("%s is apart from its lead %s", id, lead)
				}
			}
		}
		for _, g := range l.groups {
			for i, id := range g.IDs {
				if lead := l.leads[id]; lead != "" && (i == 0 || g.IDs[i-1] != lead && l.leads[g.IDs[i-1]] != lead) {
					t.Fatalf("%v: %s is not with its lead %s in %v", v, id, lead, g.IDs)
				}
			}
			for _, id := range g.IDs {
				if want := l.leads[id] == "" || !l.folded[l.leads[id]]; slices.Contains(l.rows(), id) != want {
					t.Fatalf("%v: %s has a row: %v, want %v", v, id, !want, want)
				}
			}
		}
	}
}
