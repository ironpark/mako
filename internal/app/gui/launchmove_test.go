package gui

import (
	"cmp"
	"slices"
	"testing"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A new session dragged among the agents stays there, with its tab and its
// number, and so does the session started from it.
func TestNewSessionDragsAmongAgents(t *testing.T) {
	for _, by := range []string{agentGroupNone, agentGroupFolder} {
		t.Run(by, func(t *testing.T) { testNewSessionDrags(t, by) })
	}
}

func testNewSessionDrags(t *testing.T, by string) {
	useEnglish(t)
	const ant, bee = "ant000000", "bee000000"
	m := newShortcutsTestModel(t)
	signal.Set(m.sessions.Sessions, slotSessions("ant", "bee"))
	m.setAgentView(func(p *prefs) { p.AgentSort, p.AgentGroup = agentSortName, by })
	p := newShortcutsProbe(t, m)
	m.selectSession(ant)
	m.selectSession(bee)
	id, _ := m.newLaunch(newSession{Agent: "claude", NodeID: "n1", Project: signal.Peek(m.sessions.Sessions)[0].GetProject()})
	p.Frame()
	check := func(when string, want ...string) {
		t.Helper()
		if got := signal.Untrack(m.slotTabs); !slices.Equal(got, want) {
			t.Fatalf("%s the rows are %q, want %q", when, got, want)
		}
		if got := m.layout.peekTabs(); !slices.Equal(got, want) {
			t.Fatalf("%s the tabs are %q, want %q", when, got, want)
		}
	}
	newRow := func() ggui.Point { return sidebarRowAt(t, p, "New session") }

	check("at first", ant, bee, id)
	dragRow(t, p, newRow(), sidebarRowAt(t, p, "ant").Add(ggui.Pt(0, -14)))
	check("dragged up", id, ant, bee)
	dragRow(t, p, newRow(), sidebarRowAt(t, p, "ant").Add(ggui.Pt(0, 14)))
	check("dragged down", ant, id, bee)
	dragRow(t, p, sidebarRowAt(t, p, "bee"), sidebarRowAt(t, p, "ant").Add(ggui.Pt(0, -14)))
	check("with an agent dragged over it", bee, ant, id)
	dragRow(t, p, newRow(), sidebarRowAt(t, p, "ant").Add(ggui.Pt(0, -14)))
	check("dragged between", bee, id, ant)
	if got := signal.Peek(m.Prefs).AgentOrder; slices.ContainsFunc(got, isLaunchTab) {
		t.Fatalf("a new session was written down: %q", got)
	}

	cow := slotSessions("cow")[0]
	m.sessions.appendIfMissing(cow)
	m.noteAgents() // as a poll does, before the window hears of the start
	m.showStarted(origin{tab: id}, cow)
	p.Frame()
	check("started", bee, cow.GetId(), ant)
	if got := signal.Peek(m.Prefs).AgentOrder; !slices.Equal(got, []string{bee, cow.GetId(), ant}) {
		t.Fatalf("started, the order is %q", got)
	}
	if signal.Peek(m.sessions.RowOrder) != nil {
		t.Fatal("the order of a new session gone is kept")
	}
}

// The keyboard moves a new session as it does an agent.
func TestNewSessionMovesByKeyboard(t *testing.T) {
	useEnglish(t)
	m := newShortcutsTestModel(t)
	signal.Set(m.sessions.Sessions, slotSessions("ant", "bee"))
	m.setAgentView(func(p *prefs) { p.AgentSort = agentSortName })
	p := newShortcutsProbe(t, m)
	id, _ := m.newLaunch(newSession{Agent: "claude", NodeID: "n1", Project: "/w/app"})
	p.Frame()
	row := sidebarRowAt(t, p, "New session")
	p.Click(row)
	p.Frame()
	for range 80 {
		if n, ok := p.Semantics().Focused(); ok && n.Name == "New session" && n.Rect.Contains(row) {
			break
		}
		p.Key("tab")
		p.Frame()
	}
	for _, want := range [][]string{{"ant000000", id, "bee000000"}, {id, "ant000000", "bee000000"}} {
		p.Key("alt+up")
		p.Frame()
		p.Advance(2 * agentEaseTime)
		p.Frame()
		if got := signal.Untrack(m.slotTabs); !slices.Equal(got, want) {
			t.Fatalf("the rows are %q, want %q", got, want)
		}
	}
}

// Dropped on a project, or on its group of the agents, a new session starts
// there, its tab among that project's and what was typed in it kept.
func TestNewSessionDraggedToProject(t *testing.T) {
	for _, target := range []string{"project", "group"} {
		t.Run(target, func(t *testing.T) {
			useEnglish(t)
			m := newShortcutsTestModel(t)
			session := func(id, project string) *protocol.SessionInfo {
				return &protocol.SessionInfo{Id: id + "000000", Name: id, NodeId: "n1", Agent: "claude", Project: project, State: protocol.StateRunning}
			}
			signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{session("ant", "/w/from"), session("cat", "/w/dest")})
			m.setAgentView(func(p *prefs) {
				p.AgentSort = agentSortName
				if target == "group" {
					p.AgentGroup = agentGroupFolder
				}
			})
			p := newShortcutsProbe(t, m)
			m.selectSession("ant000000")
			id, l := m.newLaunch(newSession{Agent: "claude", NodeID: "n1", Project: "/w/from", Prompt: "hello"})
			m.setScope(scopeKey{})
			for range 3 {
				p.Frame()
			}
			var to ggui.Point
			if target == "group" {
				to = sidebarRowAt(t, p, "cat")
			} else {
				row, ok := p.Semantics().Find(ggui.RoleButton, "dest")
				if !ok {
					t.Fatalf("no project dest:\n%s", p.Semantics().String())
				}
				to = row.Rect.Origin.Add(ggui.Pt(row.Rect.Size.W/2, row.Rect.Size.H/2))
			}
			from := m.findLayoutOfTab(id)
			dragRow(t, p, sidebarRowAt(t, p, "New session"), to)
			if f := signal.Peek(l.Form); f.Project != "/w/dest" || f.NodeID != "n1" || f.Prompt != "hello" {
				t.Fatalf("it is to start with %+v", f)
			}
			dest, _ := m.session("cat000000")
			want := layoutKey(keySpace(from), projectContext(sectionID(m.projectsNow(), dest)))
			if got := m.layoutsOfTab(keySpace(from), id); !slices.Equal(got, []string{want}) {
				t.Fatalf("its tab is in %q, want %q", got, want)
			}
			if m.layout.peekActiveTab() != id || m.sessions.peekLaunch(id) != l {
				t.Fatal("it is no longer shown")
			}
		})
	}
}

// fitProjectRows keeps the target under the point measured before a drag.
// Picking up a clipped last row would scroll the list under the pointer.
func fitProjectRows(t *testing.T, p *ggui.Probe) {
	t.Helper()
	p.Resize(ggui.Sz(1280, 1000))
	if !p.Settle(time.Second) {
		t.Fatal("the sidebar did not settle")
	}
}

// With the agents grouped by project, a new session is below the projects, in
// none of them, until it is dropped in a group: at that very place, whether it
// is its own project's or another's.
func TestNewSessionDropsIntoProjectGroup(t *testing.T) {
	const ant, bee, cat = "ant000000", "bee000000", "cat000000"
	for _, c := range []struct {
		name, on string
		off      float64
		project  string
		want     func(id string) []string
	}{
		{"own", "bee", -14, "/w/a", func(id string) []string { return []string{ant, id, bee, cat} }},
		{"own first", "ant", -14, "/w/a", func(id string) []string { return []string{id, ant, bee, cat} }},
		{"other", "cat", -14, "/w/b", func(id string) []string { return []string{ant, bee, id, cat} }},
		{"other last", "cat", 14, "/w/b", func(id string) []string { return []string{ant, bee, cat, id} }},
	} {
		t.Run(c.name, func(t *testing.T) {
			useEnglish(t)
			m := newShortcutsTestModel(t)
			sessions := slotSessions("ant", "bee", "cat")
			sessions[0].Project, sessions[1].Project, sessions[2].Project = "/w/a", "/w/a", "/w/b"
			signal.Set(m.sessions.Sessions, sessions)
			m.setAgentView(func(p *prefs) { p.AgentSort, p.AgentGroup, p.AgentCompact = agentSortName, agentGroupFolder, true })
			p := newShortcutsProbe(t, m)
			id, l := m.newLaunch(newSession{Agent: "claude", NodeID: "n1", Project: "/w/a"})
			m.setScope(scopeKey{})
			fitProjectRows(t, p)
			if got, want := signal.Untrack(m.slotTabs), []string{ant, bee, cat, id}; !slices.Equal(got, want) {
				t.Fatalf("at first the rows are %q, want %q", got, want)
			}
			dragRow(t, p, sidebarRowAt(t, p, "New session"), sidebarRowAt(t, p, c.on).Add(ggui.Pt(0, c.off)))
			if !signal.Peek(l.Placed) {
				t.Fatal("the project group did not take the drop")
			}
			m.setScope(scopeKey{})
			p.Frame()
			if got, want := signal.Untrack(m.slotTabs), c.want(id); !slices.Equal(got, want) {
				t.Fatalf("the rows are %q, want %q", got, want)
			}
			if got := signal.Peek(l.Form).Project; got != c.project {
				t.Fatalf("it is to start in %s, want %s", got, c.project)
			}
		})
	}
}

// A row dragged leaves a new session the user has not moved in no agent's
// place: not in the tabs, not in one list, nor for the session started from it.
func TestDraggedAgentsLeaveNewSessionUnplaced(t *testing.T) {
	const ant, bee, cat, dog = "ant000000", "bee000000", "cat000000", "dog000000"
	for _, c := range []struct {
		name, row string
		agents    []string // in their order after row is dropped above ant
		rows      func(other, id string) []string
	}{
		{"an agent", "bee", []string{bee, ant, cat}, func(other, id string) []string { return []string{bee, ant, cat, other, id} }},
		{"another new session", "New session", []string{ant, bee, cat}, func(other, id string) []string { return []string{other, ant, bee, cat, id} }},
	} {
		setup := func(t *testing.T) (m *model, p *ggui.Probe, other, id string) {
			useEnglish(t)
			m = newShortcutsTestModel(t)
			sessions := slotSessions("ant", "bee", "cat")
			sessions[0].Project, sessions[1].Project, sessions[2].Project = "/w/a", "/w/a", "/w/b"
			signal.Set(m.sessions.Sessions, sessions)
			m.setAgentView(func(p *prefs) { p.AgentSort, p.AgentGroup, p.AgentCompact = agentSortName, agentGroupFolder, true })
			p = newShortcutsProbe(t, m)
			m.selectSession(cat)
			other, _ = m.newLaunch(newSession{Agent: "claude", NodeID: "n1", Project: "/w/b"})
			id, _ = m.newLaunch(newSession{Agent: "claude", NodeID: "n1", Project: "/w/b"})
			p.Frame()
			dragRow(t, p, sidebarRowAt(t, p, c.row), sidebarRowAt(t, p, "ant").Add(ggui.Pt(0, -14)))
			if got := signal.Peek(m.Prefs).AgentOrder; !slices.Equal(got, c.agents) {
				t.Fatalf("the agents' order is %q, want %q", got, c.agents)
			}
			return m, p, other, id
		}
		t.Run(c.name+"/tabs", func(t *testing.T) {
			m, _, _, id := setup(t)
			if got := m.layout.peekTabs(); got[0] != cat || got[len(got)-1] != id {
				t.Fatalf("the tabs are %q, want %q first and %q last", got, cat, id)
			}
		})
		t.Run(c.name+"/one list", func(t *testing.T) {
			m, p, other, id := setup(t)
			m.setAgentView(func(p *prefs) { p.AgentGroup = agentGroupNone })
			m.setScope(scopeKey{})
			p.Frame()
			if got, want := signal.Untrack(m.slotTabs), c.rows(other, id); !slices.Equal(got, want) {
				t.Fatalf("the rows are %q, want %q", got, want)
			}
		})
		t.Run(c.name+"/started", func(t *testing.T) {
			m, _, _, id := setup(t)
			s := slotSessions("dog")[0]
			s.Project = "/w/b"
			m.sessions.appendIfMissing(s)
			m.noteAgents() // as a poll does, before the window hears of the start
			m.showStarted(origin{tab: id}, s)
			if got, want := signal.Peek(m.Prefs).AgentOrder, append(slices.Clone(c.agents), dog); !slices.Equal(got, want) {
				t.Fatalf("the agents' order is %q, want %q", got, want)
			}
		})
	}
}

// Nor is a new session in no project, listed with the chats in none, given a
// place as an agent of a project is dragged. Among those chats it has one.
func TestDraggedAgentsLeaveNewSessionInNoProjectUnplaced(t *testing.T) {
	home := setHome(t)
	for _, c := range []struct {
		row, above  string
		sessions    []*protocol.SessionInfo
		first, want []string // grouped, and then in one list; "" is the new session
	}{
		{"bee", "ant", []*protocol.SessionInfo{idleIn("ant", "/w/a"), idleIn("bee", "/w/a"), idleIn("kit", home)},
			[]string{"ant", "bee", "kit", ""}, []string{"bee", "ant", "kit", ""}},
		{"owl", "kit", []*protocol.SessionInfo{idleIn("ant", "/w/a"), idleIn("kit", home), idleIn("owl", home)},
			[]string{"ant", "kit", "owl", ""}, []string{"ant", "owl", "kit", ""}},
	} {
		t.Run(c.row, func(t *testing.T) {
			m := noProjectModel(t)
			signal.Set(m.sessions.Sessions, c.sessions)
			m.setAgentView(func(p *prefs) { p.AgentSort, p.AgentGroup = agentSortName, agentGroupFolder })
			p := newShortcutsProbe(t, m)
			id, _ := m.newLaunch(newSession{Agent: "claude", NodeID: "local", Project: home})
			m.setScope(scopeKey{})
			for range 3 {
				p.Frame()
			}
			check := func(want []string) {
				t.Helper()
				want = slices.Clone(want)
				want[slices.Index(want, "")] = id
				if got := signal.Untrack(m.slotTabs); !slices.Equal(got, want) {
					t.Fatalf("the rows are %q, want %q", got, want)
				}
			}
			check(c.first)
			// Drop on the row's top edge rather than its middle (which joins its team,
			// especially when launchReveal clips the first row's top slightly).
			dragRow(t, p, sidebarRowAt(t, p, c.row), sidebarRowAt(t, p, c.above).Add(ggui.Pt(0, -20)))
			if got := slices.Contains(signal.Peek(m.sessions.RowOrder), id); got != (c.row == "owl") {
				t.Fatalf("the new session has a place: %v", got)
			}
			m.setAgentView(func(p *prefs) { p.AgentGroup = agentGroupNone })
			m.setScope(scopeKey{})
			p.Frame()
			check(c.want)
		})
	}
}

// An agent dropped on another project moves there, and gives a new session the
// user has not moved no place either.
func TestAgentMovedToProjectLeavesNewSessionUnplaced(t *testing.T) {
	ant, bee, cat := idleIn("ant", "/w/a"), idleIn("bee", "/w/a"), idleIn("cat", "/w/b")
	m, p, _, answers := moveRig(t, ant, bee, cat)
	m.setAgentView(func(p *prefs) { p.AgentSort, p.AgentGroup, p.AgentCompact = agentSortName, agentGroupFolder, true })
	id, _ := m.newLaunch(newSession{Agent: "claude", NodeID: "local", Project: "/w/b"})
	m.setScope(scopeKey{})
	for range 3 {
		p.Frame()
	}
	dragRow(t, p, sidebarRowAt(t, p, "bee"), sidebarRowAt(t, p, "ant").Add(ggui.Pt(0, -14)))
	dragRow(t, p, sidebarRowAt(t, p, "bee"), sidebarRowAt(t, p, "cat").Add(ggui.Pt(0, -20))) // on its middle it would join cat
	answers <- nil
	probeUntil(t, p, "the move", func() bool { s, _ := m.session("bee"); return s.GetProject() == "/w/b" })
	m.setAgentView(func(p *prefs) { p.AgentGroup = agentGroupNone })
	m.setScope(scopeKey{})
	p.Frame()
	if got, want := signal.Untrack(m.slotTabs), []string{"bee", "ant", "cat", id}; !slices.Equal(got, want) {
		t.Fatalf("the rows are %q, want %q", got, want)
	}
}

// A new session the user did place keeps its place as an agent is dragged:
// in its project's group, and in the one list while the groups show it in none.
func TestDraggedAgentsLeaveNewSessionWhereItWasPlaced(t *testing.T) {
	const ant, bee, cat = "ant000000", "bee000000", "cat000000"
	for _, c := range []struct {
		placedIn string // the grouping
		grouped  func(id string) []string
	}{
		{agentGroupFolder, func(id string) []string { return []string{bee, ant, id, cat} }},
		{agentGroupNone, func(id string) []string { return []string{bee, ant, cat, id} }},
	} {
		t.Run(c.placedIn, func(t *testing.T) {
			useEnglish(t)
			m := newShortcutsTestModel(t)
			sessions := slotSessions("ant", "bee", "cat")
			sessions[0].Project, sessions[1].Project, sessions[2].Project = "/w/a", "/w/a", "/w/b"
			signal.Set(m.sessions.Sessions, sessions)
			m.setAgentView(func(p *prefs) { p.AgentSort, p.AgentGroup = agentSortName, c.placedIn })
			p := newShortcutsProbe(t, m)
			id, _ := m.newLaunch(newSession{Agent: "claude", NodeID: "n1", Project: "/w/b"})
			check := func(when string, want ...string) {
				t.Helper()
				m.setScope(scopeKey{})
				p.Frame()
				if got := signal.Untrack(m.slotTabs); !slices.Equal(got, want) {
					t.Fatalf("%s the rows are %q, want %q", when, got, want)
				}
			}
			m.setScope(scopeKey{})
			fitProjectRows(t, p)
			dragRow(t, p, sidebarRowAt(t, p, "New session"), sidebarRowAt(t, p, "cat").Add(ggui.Pt(0, -14)))
			check("placed", ant, bee, id, cat)
			m.setAgentView(func(p *prefs) { p.AgentGroup = agentGroupFolder })
			m.setScope(scopeKey{})
			p.Frame()
			dragRow(t, p, sidebarRowAt(t, p, "bee"), sidebarRowAt(t, p, "ant").Add(ggui.Pt(0, -14)))
			check("with an agent dragged", c.grouped(id)...)
			m.setAgentView(func(p *prefs) { p.AgentGroup = agentGroupNone })
			check("in one list", bee, ant, id, cat)
		})
	}
}

// New sessions put in another order below the last group keep the places
// they have among the agents in one list, one without a place beside the next.
func TestNewSessionsReorderedBelowTheGroupsKeepTheirPlaces(t *testing.T) {
	const ant, bee, cat = "ant000000", "bee000000", "cat000000"
	for _, c := range []struct {
		name   string
		placed []string // "1" to "3" are the new sessions
		moved  []string // below the groups, once dragged
		want   []string // in one list
	}{
		{"one placed", []string{ant, "1", bee, cat}, []string{"2", "1", "3"}, []string{ant, "2", "1", bee, cat, "3"}},
		{"two placed", []string{ant, "1", bee, "2", cat}, []string{"2", "1", "3"}, []string{ant, "2", bee, "1", cat, "3"}},
		{"those not placed", []string{ant, "1", bee, cat}, []string{"1", "3", "2"}, []string{ant, "1", bee, cat, "3", "2"}},
		{"none placed", nil, []string{"2", "1", "3"}, []string{ant, bee, cat, "2", "1", "3"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			useEnglish(t)
			m := newShortcutsTestModel(t)
			sessions := slotSessions("ant", "bee", "cat")
			sessions[0].Project, sessions[1].Project, sessions[2].Project = "/w/a", "/w/a", "/w/b"
			signal.Set(m.sessions.Sessions, sessions)
			p := newShortcutsProbe(t, m)
			ids := map[string]string{}
			for _, n := range []string{"1", "2", "3"} {
				ids[n], _ = m.newLaunch(newSession{Agent: "claude", NodeID: "n1", Project: "/w/b"})
			}
			named := func(rows []string) []string {
				rows = slices.Clone(rows)
				for i, r := range rows {
					rows[i] = cmp.Or(ids[r], r)
				}
				return rows
			}
			m.setAgentView(func(p *prefs) {
				p.AgentSort, p.AgentGroup, p.AgentCompact, p.AgentOrder = agentSortManual, agentGroupFolder, true, []string{ant, bee, cat}
			})
			if c.placed != nil {
				m.keepRowOrder(named(c.placed))
			}
			check := func(when string, want []string) {
				t.Helper()
				m.setScope(scopeKey{})
				p.Frame()
				if got := signal.Untrack(m.slotTabs); !slices.Equal(got, named(want)) {
					t.Fatalf("%s the rows are %q, want %q", when, got, named(want))
				}
			}
			check("at first", []string{ant, bee, cat, "1", "2", "3"})
			var rows []ggui.Point
			for _, f := range p.FindAll(ggui.RoleButton) {
				if at := f.Center(); f.Label == "New session" && f.Rect.Origin.X < 200 && f.Rect.Size.W > 100 {
					rows = append(rows, at)
				}
			}
			slices.SortFunc(rows, func(a, b ggui.Point) int { return cmp.Compare(a.Y, b.Y) })
			rows = rows[len(rows)-3:]
			// The row that goes up one place.
			from := pick(c.moved[0] == "2", 1, 2)
			dragRow(t, p, rows[from], rows[from-1].Add(ggui.Pt(0, -14)))
			check("dragged", append([]string{ant, bee, cat}, c.moved...))
			m.setAgentView(func(p *prefs) { p.AgentGroup = agentGroupNone })
			check("in one list", c.want)
		})
	}
}

// With new sessions in no group below them, the last group's agents can be
// dropped a little under its last row, as when nothing is below.
func TestAgentsDropUnderTheLastGroupAboveNewSessions(t *testing.T) {
	home := setHome(t)
	for name, dir := range map[string]string{"in no project": home, "in the last project": "/w/b"} {
		t.Run(name, func(t *testing.T) {
			m := noProjectModel(t)
			signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{idleIn("ant", "/w/a"), idleIn("bee", dir), idleIn("cat", dir)})
			m.setAgentView(func(p *prefs) { p.AgentSort, p.AgentGroup, p.AgentCompact = agentSortName, agentGroupFolder, true })
			p := newShortcutsProbe(t, m)
			id, _ := m.newLaunch(newSession{Agent: "claude", NodeID: "local", Project: "/w/a"})
			m.setScope(scopeKey{})
			p.Frame()
			cat := sidebarRowAt(t, p, "cat")
			row := cat.Y - sidebarRowAt(t, p, "bee").Y
			dragRow(t, p, sidebarRowAt(t, p, "bee"), cat.Add(ggui.Pt(0, row/2+agentDragSlop/2)))
			m.setScope(scopeKey{})
			p.Frame()
			if got, want := signal.Untrack(m.slotTabs), []string{"ant", "cat", "bee", id}; !slices.Equal(got, want) {
				t.Fatalf("the rows are %q, want %q", got, want)
			}
		})
	}
}

// Chats in no project all folded away under a lead elsewhere are not between the
// last project and the new sessions, so its rows take the same drop.
func TestAgentsDropUnderTheLastGroupAboveFoldedChats(t *testing.T) {
	home := setHome(t)
	m := noProjectModel(t)
	kid := idleIn("kid", home)
	kid.ParentSessionId = "ant"
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{idleIn("ant", "/w/a"), idleIn("bee", "/w/b"), idleIn("cat", "/w/b"), kid})
	signal.Set(m.sessions.FoldedTeams, map[string]bool{"ant": true})
	m.setAgentView(func(p *prefs) { p.AgentSort, p.AgentGroup, p.AgentCompact = agentSortName, agentGroupFolder, true })
	p := newShortcutsProbe(t, m)
	m.newLaunch(newSession{Agent: "claude", NodeID: "local", Project: "/w/a"})
	m.setScope(scopeKey{})
	p.Frame()
	for _, f := range p.FindAll(ggui.RoleButton) {
		if f.Label == "kid" {
			t.Fatal("kid is not folded away")
		}
	}
	cat := sidebarRowAt(t, p, "cat")
	row := cat.Y - sidebarRowAt(t, p, "bee").Y
	dragRow(t, p, sidebarRowAt(t, p, "bee"), cat.Add(ggui.Pt(0, row/2+agentDragSlop/2)))
	m.setScope(scopeKey{})
	p.Frame()
	if bee, cat := sidebarRowAt(t, p, "bee").Y, sidebarRowAt(t, p, "cat").Y; bee <= cat {
		t.Fatalf("bee is at %v, not below cat at %v", bee, cat)
	}
}

// Dropped on a project with no agents, a new session is listed under that
// project's heading, where the tree has it, as an agent moved there is. One
// not dragged anywhere stays where it was.
func TestNewSessionDroppedOnEmptyProjectIsListedInIt(t *testing.T) {
	const ant, cat = "ant000000", "cat000000"
	useEnglish(t)
	m := newShortcutsTestModel(t)
	sessions := slotSessions("ant", "cat")
	sessions[0].Project, sessions[1].Project = "/w/a", "/w/c"
	signal.Set(m.sessions.Sessions, sessions)
	signal.Update(m.Prefs, func(p prefs) prefs {
		p.Projects = []keptProject{{fileRoot: fileRoot{Node: "n1", Path: "/w/b"}}}
		p.AgentSort, p.AgentGroup, p.AgentCompact = agentSortManual, agentGroupFolder, true
		return p
	})
	p := newShortcutsProbe(t, m)
	id, l := m.newLaunch(newSession{Agent: "claude", NodeID: "n1", Project: "/w/c"})
	other, _ := m.newLaunch(newSession{Agent: "claude", NodeID: "n1", Project: "/w/c"})
	m.setScope(scopeKey{})
	for range 3 {
		p.Frame()
	}
	groups := func() (keys []string, rows [][]string) {
		signal.Untrack(func() bool {
			st := newSidebarState(m)
			v := signal.Get(st.view)
			i := m.spaces().Space
			launches := m.spaceLaunches(i, v.Filter)
			list := m.withLaunchGroups(m.listAgents(st, i, v), launches)
			for _, g := range list.groups {
				keys = append(keys, g.Key)
			}
			rows, _ = m.groupedRows(list, launches)
			return true
		})
		return keys, rows
	}
	if keys, _ := groups(); len(keys) != 2 {
		t.Fatalf("at first the groups are %q", keys)
	}
	row, ok := p.Semantics().Find(ggui.RoleButton, "b")
	if !ok {
		t.Fatalf("no project b:\n%s", p.Semantics().String())
	}
	dragRow(t, p, sidebarRowAt(t, p, "New session"), row.Rect.Origin.Add(ggui.Pt(row.Rect.Size.W/2, row.Rect.Size.H/2)))
	m.setScope(scopeKey{})
	for range 3 {
		p.Frame()
	}
	if got := signal.Peek(l.Form).Project; got != "/w/b" {
		t.Fatalf("it is to start in %s", got)
	}
	keys, rows := groups()
	if len(keys) != 3 || len(rows) != 4 || !slices.Equal(rows[1], []string{id}) {
		t.Fatalf("the groups are %q with the rows %q, want %s in the second project", keys, rows, id)
	}
	if got, want := signal.Untrack(m.slotTabs), []string{ant, id, cat, other}; !slices.Equal(got, want) {
		t.Fatalf("the rows are %q, want %q", got, want)
	}
	if _, ok := p.Semantics().Find(ggui.RoleText, "b"); !ok { // the tree's is a button
		t.Fatalf("no heading b among the agents:\n%s", p.Semantics().String())
	}

	// Back to a project with agents, the empty one's heading goes.
	var placed ggui.Point // the upper of the two, the other being below the projects
	for _, f := range p.FindAll(ggui.RoleButton) {
		if c := f.Center(); f.Label == "New session" && f.Rect.Origin.X < 200 && f.Rect.Origin.Y > 100 && (placed.Y == 0 || c.Y < placed.Y) {
			placed = c
		}
	}
	dragRow(t, p, placed, sidebarRowAt(t, p, "cat"))
	m.setScope(scopeKey{})
	p.Frame()
	if keys, _ := groups(); len(keys) != 2 || signal.Peek(l.Form).Project != "/w/c" {
		t.Fatalf("moved on to %s, the groups are %q", signal.Peek(l.Form).Project, keys)
	}
}

// Dropped on a pane of another project's tabs, a new session has one tab
// still, so that closing it leaves none.
func TestNewSessionDraggedToPaneHasOneTab(t *testing.T) {
	for _, edge := range []dropEdge{dropCenter, dropRight} {
		m := newShortcutsTestModel(t)
		signal.Set(m.sessions.Sessions, slotSessions("ant"))
		newShortcutsProbe(t, m)
		m.showProjectTabs(scopeKey{Section: "elsewhere"})
		id, _ := m.newLaunch(newSession{NodeID: "n1", Project: "/w/other"})
		m.selectSession("ant000000")
		m.splitTab(id, m.layout.peekFocusGroup(), edge)
		if got := m.layoutsOfTab(keySpace(m.ws.layoutKey), id); !slices.Equal(got, []string{m.ws.layoutKey}) {
			t.Fatalf("its tab is in %q", got)
		}
		m.closeLaunch(id)
		if m.findLayoutOfTab(id) != "" {
			t.Fatal("closed, it has a tab still")
		}
	}
}

func FuzzPlaceRows(f *testing.F) {
	f.Add([]byte("ab"), []byte("AB"), []byte("aAbB"))
	f.Add([]byte("ba"), []byte("A"), []byte("cAab"))
	f.Fuzz(func(t *testing.T, agents, launches, order []byte) {
		ids := func(b []byte, upper bool) (out []string) {
			for _, c := range b {
				if id := string(rune(c)); (c < 'a') == upper && !slices.Contains(out, id) {
					out = append(out, id)
				}
			}
			return out
		}
		as, ls := ids(agents, false), ids(launches, true)
		rows := placeRows(as, ls, slices.Concat(ids(order, false), ids(order, true)))
		if got := slices.DeleteFunc(slices.Clone(rows), func(id string) bool { return slices.Contains(ls, id) }); !slices.Equal(got, as) {
			t.Fatalf("the agents went from %q to %q", as, got)
		}
		if len(rows) != len(as)+len(ls) {
			t.Fatalf("%q and %q became %q", as, ls, rows)
		}
		if again := placeRows(as, ls, rows); !slices.Equal(again, rows) {
			t.Fatalf("placed again %q became %q", rows, again)
		}
	})
}

// Moving a new session handles empty-folder SSH groups, clears stale
// source-node/project fields, preserves unplaced Cmd-slot order across
// multiple project groups, ignores drops while starting, works in Space
// windows, and prunes closed launches from RowOrder on lifecycle reset.
func TestNewSessionMoveEdgeCases(t *testing.T) {
	t.Run("empty folder ssh group clears project", func(t *testing.T) {
		useEnglish(t)
		m := newShortcutsTestModel(t)
		sshNode := &protocol.Node{Id: "ssh:box", Name: "box", Source: "ssh"}
		signal.Set(m.sessions.Nodes, []*protocol.Node{{Id: "n1", Source: "self"}, sshNode})
		s := &protocol.SessionInfo{Id: "ssh000000", Name: "ssh", NodeId: "ssh:box", Agent: "claude", Project: "", State: protocol.StateRunning}
		signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{s})
		id, l := m.newLaunch(newSession{Agent: "claude", NodeID: "ssh:box", Project: "/srv/a"})
		g := sessionGroup{Key: sectionID(m.projectsNow(), s), NodeID: "ssh:box", Project: "", Sessions: []*protocol.SessionInfo{s}}
		if !m.moveLaunch(id, g) {
			t.Fatal("moveLaunch returned false")
		}
		if got := signal.Peek(l.Form).Project; got != "" {
			t.Fatalf("Project = %q, want empty", got)
		}
	})

	t.Run("cross-node drop clears stale node and project fields", func(t *testing.T) {
		useEnglish(t)
		m := newShortcutsTestModel(t)
		signal.Set(m.sessions.Nodes, []*protocol.Node{
			{Id: "n1", Source: "self"},
			{Id: "ssh:box", Name: "box", Source: "ssh", Agents: []*protocol.AgentInfo{{Name: "claude"}, {Name: "codex"}}},
		})
		dest := &protocol.SessionInfo{Id: "dst000000", Name: "dst", NodeId: "ssh:box", Agent: "claude", Project: "/srv/dest", State: protocol.StateRunning}
		signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{dest})
		id, l := m.newLaunch(newSession{
			Agent:                "claude:local",
			NodeID:               "n1",
			Project:              "/w/src",
			ParentSessionID:      "parent000",
			Worktree:             true,
			Branch:               "feat/old",
			Base:                 "main",
			Start:                "deadbeef",
			OrchestratorPlanner:  "claude:plan",
			OrchestratorExecutor: "codex:exec",
			Prompt:               "keep me",
			Name:                 "keep name",
		})
		g := sessionGroup{Key: sectionID(m.projectsNow(), dest), NodeID: "ssh:box", Project: "/srv/dest", Sessions: []*protocol.SessionInfo{dest}}
		if !m.moveLaunch(id, g) {
			t.Fatal("moveLaunch returned false")
		}
		f := signal.Peek(l.Form)
		if f.NodeID != "ssh:box" || f.Project != "/srv/dest" {
			t.Fatalf("destination = (%q, %q), want (ssh:box, /srv/dest)", f.NodeID, f.Project)
		}
		if f.Agent != "claude" {
			t.Fatalf("Agent = %q, want claude", f.Agent)
		}
		if f.ParentSessionID != "" || f.Branch != "" || f.Base != "" || f.Start != "" || f.OrchestratorPlanner != "" || f.OrchestratorExecutor != "" {
			t.Fatalf("stale source fields survived move: %+v", f)
		}
		if f.Prompt != "keep me" || f.Name != "keep name" {
			t.Fatalf("prompt/name lost: %+v", f)
		}
	})

	t.Run("multiple project groups preserve unplaced launch slot order", func(t *testing.T) {
		useEnglish(t)
		m := newShortcutsTestModel(t)
		sessions := slotSessions("ant", "bee")
		sessions[0].Project, sessions[1].Project = "/w/a", "/w/b"
		signal.Set(m.sessions.Sessions, sessions)
		m.setAgentView(func(p *prefs) { p.AgentSort, p.AgentGroup = agentSortName, agentGroupFolder })
		p := newShortcutsProbe(t, m)
		l1, _ := m.newLaunch(newSession{Agent: "claude", NodeID: "n1", Project: "/w/a"})
		l2, _ := m.newLaunch(newSession{Agent: "claude", NodeID: "n1", Project: "/w/b"})
		m.setScope(scopeKey{})
		p.Frame()
		want := []string{"ant000000", "bee000000", l1, l2}
		if got := signal.Untrack(m.slotTabs); !slices.Equal(got, want) {
			t.Fatalf("slots = %q, want %q", got, want)
		}
	})

	t.Run("starting launch drop does not switch sort to manual", func(t *testing.T) {
		useEnglish(t)
		m := newShortcutsTestModel(t)
		sessions := slotSessions("ant", "cat")
		sessions[0].Project, sessions[1].Project = "/w/from", "/w/dest"
		signal.Set(m.sessions.Sessions, sessions)
		m.setAgentView(func(p *prefs) { p.AgentSort, p.AgentGroup = agentSortName, agentGroupFolder })
		p := newShortcutsProbe(t, m)
		id, l := m.newLaunch(newSession{Agent: "claude", NodeID: "n1", Project: "/w/from"})
		signal.Set(l.Starting, true)
		m.setScope(scopeKey{})
		for range 3 {
			p.Frame()
		}
		dragRow(t, p, sidebarRowAt(t, p, "New session"), sidebarRowAt(t, p, "cat"))
		if got := signal.Peek(m.Prefs).AgentSort; got != agentSortName {
			t.Fatalf("AgentSort = %q, want %q", got, agentSortName)
		}
		if got := signal.Peek(m.sessions.RowOrder); len(got) != 0 {
			t.Fatalf("RowOrder = %q, want empty", got)
		}
		if got := signal.Peek(l.Form).Project; got != "/w/from" {
			t.Fatalf("Project = %q, want /w/from", got)
		}
		if m.moveLaunch(id, sessionGroup{Key: "dest", NodeID: "n1", Project: "/w/dest"}) {
			t.Fatal("moveLaunch returned true while Starting")
		}
	})

	t.Run("space window project button accepts launch drop", func(t *testing.T) {
		m := newShortcutsTestModel(t)
		useEnglish(t)
		sessions := slotSessions("ant", "cat")
		sessions[0].Project, sessions[1].Project = "/w/from", "/w/dest"
		signal.Set(m.sessions.Sessions, sessions)
		signal.Set(m.Spaces, spaceList{Spaces: []space{{ID: "sp-work", Name: "work", Projects: []string{dirKey("n1", "/w/from"), dirKey("n1", "/w/dest")}}}})
		sw := m.openSpaceWindow("sp-work")
		if sw == nil {
			t.Fatal("openSpaceWindow returned nil")
		}
		p := ggui.ProbeBuilder(func() ggui.Widget { return spaceWindowRoot(m, sw) }, ggui.Sz(1100, 700))
		t.Cleanup(p.Close)
		p.Frame()
		l := m.openNewInKey(sw.peekLayoutKey(), 1, "n1", "/w/from")
		for range 3 {
			p.Frame()
		}
		destBtn, ok := p.Semantics().Find(ggui.RoleButton, "dest")
		if !ok {
			t.Fatalf("no project button dest in space window:\n%s", p.Semantics().String())
		}
		dragRow(t, p, sidebarRowAt(t, p, T("New session")), destBtn.Rect.Center())
		if got := signal.Peek(l.Form).Project; got != "/w/dest" {
			t.Fatalf("Project = %q, want /w/dest", got)
		}
	})

	t.Run("clearTransientLifecycle prunes closed launch from RowOrder", func(t *testing.T) {
		m := newShortcutsTestModel(t)
		live, _ := m.newLaunch(newSession{Agent: "claude", NodeID: "n1", Project: "/w/a"})
		gone, _ := m.newLaunch(newSession{Agent: "claude", NodeID: "n1", Project: "/w/a"})
		signal.Set(m.sessions.RowOrder, []string{"ant000000", live, gone})
		delete(m.sessions.launches, gone)
		m.sessions.clearTransientLifecycle()
		if got, want := signal.Peek(m.sessions.RowOrder), []string{"ant000000", live}; !slices.Equal(got, want) {
			t.Fatalf("RowOrder = %q, want %q", got, want)
		}
	})
}
