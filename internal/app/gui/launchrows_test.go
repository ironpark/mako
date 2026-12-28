package gui

import (
	"cmp"
	"fmt"
	"maps"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/i18n"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A new session is listed under the agents, and takes the number after
// theirs, before anything is asked in it.
func TestNewSessionsAreListedUnderTheAgents(t *testing.T) {
	m := newShortcutsTestModel(t)
	signal.Set(m.sessions.Sessions, slotSessions("ant", "bee"))
	m.setAgentView(func(p *prefs) { p.AgentSort, p.AgentGroup = agentSortName, agentGroupNone })
	p := newShortcutsProbe(t, m)

	press := func(chord, want string) {
		t.Helper()
		p.Key(chord)
		p.Frame()
		if got := m.layout.peekActiveTab(); got != want {
			t.Fatalf("%s went to %q, want %q", chord, got, want)
		}
	}
	// One among the project's tabs, and one opened from another project's.
	press("cmd+1", "ant000000")
	m.openNew("n1", "/w/app")
	first := m.layout.peekActiveTab()
	m.showProjectTabs(scopeKey{Section: "elsewhere"})
	m.newLaunch(newSession{NodeID: "n1", Project: "/w/other"})
	second := m.layout.peekActiveTab()
	m.setScope(scopeKey{})
	p.Frame()
	if got, want := signal.Untrack(m.slotTabs), []string{"ant000000", "bee000000", first, second}; !slices.Equal(got, want) {
		t.Fatalf("the numbers go to %q, want %q", got, want)
	}
	press("cmd+3", first)
	m.setScope(scopeKey{}) // the tab shown may have picked its project
	p.Frame()
	press("cmd+4", second)
	press("cmd+2", "bee000000")
	press("cmd+3", first)
	m.setScope(scopeKey{})
	p.Frame()

	// The status filter leaves them out, having none.
	m.setAgentView(func(p *prefs) { p.AgentFilter = "working" })
	if got := signal.Untrack(m.slotTabs); len(got) != 0 {
		t.Fatalf("filtered, the numbers go to %q", got)
	}
	m.setAgentView(func(p *prefs) { p.AgentFilter = "" })

	// Closed, even among tabs not shown, it is gone with its number.
	m.closeLaunch(second)
	p.Frame()
	if m.findLayoutOfTab(second) != "" || m.sessions.peekLaunch(second) != nil {
		t.Fatal("a new session closed from another project's tabs stayed")
	}
	press("cmd+4", first)

	// Started, the session takes its place.
	started := slotSessions("cow")[0]
	m.sessions.appendIfMissing(started)
	m.showStarted(m.originOf(first), started)
	p.Frame()
	if got, want := signal.Untrack(m.slotTabs), []string{"ant000000", "bee000000", "cow000000"}; !slices.Equal(got, want) {
		t.Fatalf("started, the numbers go to %q, want %q", got, want)
	}
}

// With the agents grouped by project, a new session is below the
// projects, after the chats in no project, wherever it is to start.
func TestNewSessionIsListedBelowTheProjects(t *testing.T) {
	home := setHome(t)
	in := func(id, dir string) *protocol.SessionInfo {
		return &protocol.SessionInfo{Id: id, Name: id, NodeId: "local", Agent: "claude", Project: dir, State: protocol.StateRunning, Status: protocol.AgentIdle}
	}
	// Not called as their projects, whose rows are buttons too.
	app, web, pinned, loose := in("ant", "/w/app"), in("bee", "/w/web"), in("pinned", "/w/app"), in("loose", home)
	for _, c := range []struct {
		name     string
		sessions []*protocol.SessionInfo
		dir      string
		want     []string // "" is the new session
	}{
		{"in no project", []*protocol.SessionInfo{app, web, pinned, loose}, home, []string{"pinned", "ant", "bee", "loose", ""}},
		{"in the first project", []*protocol.SessionInfo{app, web, pinned, loose}, "/w/app", []string{"pinned", "ant", "bee", "loose", ""}},
		{"with no chat in no project", []*protocol.SessionInfo{app, web, pinned}, home, []string{"pinned", "ant", "bee", ""}},
		{"with projects alone", []*protocol.SessionInfo{app, web}, home, []string{"ant", "bee", ""}},
		{"beside one project", []*protocol.SessionInfo{app}, home, []string{"ant", ""}},
		{"in the only project", []*protocol.SessionInfo{app}, "/w/app", []string{"ant", ""}},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := noProjectModel(t)
			signal.Set(m.sessions.Sessions, c.sessions)
			m.setAgentView(func(p *prefs) { p.AgentSort, p.AgentGroup = agentSortName, agentGroupFolder })
			p := newShortcutsProbe(t, m)
			signal.Update(m.Spaces, func(l spaceList) spaceList { l.Pinned = []string{"pinned"}; return l })
			id, _ := m.newLaunch(newSession{Agent: "claude", NodeID: "local", Project: c.dir})
			m.setScope(scopeKey{})
			p.Frame()
			want := slices.Clone(c.want)
			want[slices.Index(want, "")] = id
			if got := signal.Untrack(m.slotTabs); !slices.Equal(got, want) {
				t.Fatalf("the rows are %q, want %q", got, want)
			}
			// Drawn in that order too.
			var last float64
			for _, row := range want {
				name := row
				if row == id {
					name = "New session"
				}
				at := sidebarRowAt(t, p, name)
				if at.Y <= last {
					t.Fatalf("%q is drawn at %v, not below the row before it", name, at.Y)
				}
				last = at.Y
			}
		})
	}
}

// Grouped by anything else with headings, a new session is below the last
// group too.
func TestNewSessionIsListedBelowTheLastGroup(t *testing.T) {
	for _, by := range []string{agentGroupMachine, agentGroupAgent, agentGroupStatus} {
		t.Run(by, func(t *testing.T) {
			useEnglish(t)
			m := newShortcutsTestModel(t)
			signal.Set(m.sessions.Nodes, []*protocol.Node{{Id: "n1", Name: "mac", Source: "self"}, {Id: "n2", Name: "box"}})
			signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{
				{Id: "ant", Name: "ant", NodeId: "n1", Agent: "claude", Project: "/w/app", State: protocol.StateRunning, Status: protocol.AgentWorking},
				{Id: "bee", Name: "bee", NodeId: "n2", Agent: "codex", Project: "/w/app", State: protocol.StateRunning, Status: protocol.AgentIdle},
			})
			m.setAgentView(func(p *prefs) { p.AgentSort, p.AgentGroup = agentSortName, by })
			p := newShortcutsProbe(t, m)
			id, _ := m.newLaunch(newSession{Agent: "claude", NodeID: "n1", Project: "/w/app"})
			m.setScope(scopeKey{})
			p.Frame()
			if got := signal.Untrack(m.slotTabs); len(got) != 3 || got[2] != id {
				t.Fatalf("the rows are %q, want %q last of three", got, id)
			}
			if row, last := sidebarRowAt(t, p, "New session"), sidebarRowAt(t, p, "bee"); row.Y <= last.Y {
				t.Fatalf("it is drawn at %v, not below the last agent at %v", row.Y, last.Y)
			}
		})
	}
}

// One line sets what is in no project apart from the last project: over the
// chats, with none between them and the new sessions, or else over those.
func TestOneLineIsBelowTheProjects(t *testing.T) {
	useEnglish(t)
	home := setHome(t)
	m := noProjectModel(t)
	m.setAgentView(func(p *prefs) { p.AgentSort, p.AgentGroup, p.AgentCompact = agentSortName, agentGroupFolder, true })
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{idleIn("ant", "/w/a"), idleIn("bee", "/w/a"), idleIn("kit", home)})
	p := newShortcutsProbe(t, m)
	m.newLaunch(newSession{Agent: "claude", NodeID: "local", Project: "/w/a"})
	m.setScope(scopeKey{})
	p.Frame()
	gap := func(above, below string) float64 {
		t.Helper()
		return math.Round(sidebarRowAt(t, p, below).Y - sidebarRowAt(t, p, above).Y)
	}
	rows, line := gap("ant", "bee"), gap("bee", "kit")
	if line < rows+10 {
		t.Fatalf("the chats in no project are %v under the last project, its own rows %v apart", line, rows)
	}
	if got := gap("kit", "New session"); got != rows {
		t.Fatalf("the new session is %v under the chats in no project, want %v", got, rows)
	}
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{idleIn("ant", "/w/a"), idleIn("bee", "/w/a"), idleIn("cat", "/w/b")})
	p.Frame()
	if got := gap("cat", "New session"); got != line {
		t.Fatalf("with no such chats the new session is %v under the last project, want %v", got, line)
	}
}

// A new session opened below the end of a long list is scrolled to, once: the
// user can scroll away from it.
func TestNewSessionIsScrolledToAsItOpens(t *testing.T) {
	useEnglish(t)
	home := setHome(t)
	m := noProjectModel(t)
	var sessions []*protocol.SessionInfo
	for i := range 40 {
		sessions = append(sessions, idleIn(fmt.Sprintf("agent%02d", i), pick(i%2 == 0, "/w/a", home)))
	}
	signal.Set(m.sessions.Sessions, sessions)
	m.setAgentView(func(p *prefs) { p.AgentSort, p.AgentGroup = agentSortName, agentGroupFolder })
	p := newShortcutsProbe(t, m)
	settle := func() {
		for range 60 {
			p.Advance(16 * time.Millisecond)
			p.Frame()
		}
	}
	settle()
	scroll := m.chrome.agentScrolls[m.spacesNow().Space]
	if scroll.Offset() != 0 || scroll.MaxOffset() < 200 {
		t.Fatalf("at first scrolled by %v of %v", scroll.Offset(), scroll.MaxOffset())
	}
	for range 2 {
		m.newLaunch(newSession{Agent: "claude", NodeID: "local", Project: home})
		settle()
		if got, end := scroll.Offset(), scroll.MaxOffset(); got < end-20 {
			t.Fatalf("scrolled by %v of %v", got, end)
		}
		scroll.JumpTo(0)
		settle()
		signal.Update(m.sessions.Sessions, func(s []*protocol.SessionInfo) []*protocol.SessionInfo { return s[1:] })
		settle()
		if got := scroll.Offset(); got != 0 {
			t.Fatalf("scrolled back to it, by %v", got)
		}
	}
}

// It scrolls to it once: not as the user comes back to its tab or its space, and
// never the project tree above, though that reaches as far down as the row.
func TestOnlyTheAgentsScrollToANewSessionAndOnce(t *testing.T) {
	useEnglish(t)
	home := setHome(t)
	m := noProjectModel(t)
	var sessions []*protocol.SessionInfo
	for i := range 60 {
		sessions = append(sessions, idleIn(fmt.Sprintf("agent%02d", i), fmt.Sprintf("/w/proj%02d", i)))
	}
	signal.Set(m.sessions.Sessions, sessions)
	m.setAgentView(func(p *prefs) { p.AgentSort, p.AgentGroup, p.AgentCompact = agentSortName, agentGroupNone, true })
	m.newSpace("Other")
	m.setSpace(allSpace)
	p := newShortcutsProbe(t, m)
	settle := func() {
		for range 60 {
			p.Advance(16 * time.Millisecond)
			p.Frame()
		}
	}
	settle()
	tree := func() float64 { return sidebarRowAt(t, p, "proj00").Y }
	scroll := func() *widget.ScrollController { return m.chrome.agentScrolls[m.spacesNow().Space] }
	top := tree()
	var opened []string
	for range 3 {
		id, _ := m.newLaunch(newSession{Agent: "claude", NodeID: "local", Project: home})
		opened = append(opened, id)
		settle()
		if got, end := scroll().Offset(), scroll().MaxOffset(); got < end-20 {
			t.Fatalf("scrolled by %v of %v", got, end)
		}
		if got := tree(); got != top {
			t.Fatalf("the tree went from %v to %v", top, got)
		}
	}
	scroll().JumpTo(0)
	settle()
	m.selectSession(opened[0])
	settle()
	if got := scroll().Offset(); got != 0 {
		t.Fatalf("back at its tab, scrolled by %v", got)
	}
	m.moveSpace(1)
	settle()
	m.moveSpace(-1)
	settle()
	if got := scroll().Offset(); got > 1 {
		t.Fatalf("back in its space, scrolled by %v", got)
	}
}

// With no agent yet the new session is the list, and its row goes to it.
func TestNewSessionRowWithNoAgents(t *testing.T) {
	m := newShortcutsTestModel(t)
	m.ws.layoutKey = layoutKey(allSpaceID, "")
	m.openNew("n1", "/w/app")
	first := m.layout.peekActiveTab()
	m.openNew("n1", "/w/app")
	for _, compact := range []bool{false, true} {
		m.setAgentView(func(p *prefs) { p.AgentCompact = compact })
		p := ggui.ProbeBuilder(func() ggui.Widget { return agentsPanel(m, newSidebarState(m), m.spaces().Space) }, ggui.Sz(320, 500))
		p.Frame()
		if _, ok := p.Find(T("No agents here.")); ok {
			t.Error("the list says it is empty")
		}
		var rows []ggui.Found
		for _, b := range p.FindAll(ggui.RoleButton) {
			if b.Label == T("New session") {
				rows = append(rows, b)
			}
		}
		slices.SortFunc(rows, func(a, b ggui.Found) int { return cmp.Compare(a.Rect.Origin.Y, b.Rect.Origin.Y) })
		if len(rows) < 3 { // the heading's button and two rows
			t.Fatalf("the new sessions have no rows:\n%s", p.Semantics().String())
		}
		row := rows[1]
		p.Click(row.Rect.Origin.Add(ggui.Pt(row.Rect.Size.W/2, row.Rect.Size.H/2)))
		p.Frame()
		if got := m.layout.peekActiveTab(); got != first {
			t.Errorf("the first row went to %q, want %q", got, first)
		}
		p.Close()
		m.newLaunch(newSession{})
	}
}

func TestNewSessionShortcutInSpaceWindow(t *testing.T) {
	lang := i18n.Current()
	t.Cleanup(func() { i18n.Set(lang) }) // the window sets the system's
	m := newShortcutsTestModel(t)
	signal.Set(m.sessions.Sessions, slotSessions("ant"))
	signal.Set(m.Spaces, spaceList{Spaces: []space{{ID: "sp-num", Name: "Numbers", Projects: []string{dirKey("n1", "/w/app")}}}})
	sw := m.openSpaceWindow("sp-num")
	if sw == nil {
		t.Fatal("openSpaceWindow returned nil")
	}
	p := ggui.ProbeBuilder(func() ggui.Widget {
		m.bindWindowShortcuts(ggui.CurrentHost(), sw.spaceID, sw, func() (string, string) {
			return sw.peekLayoutKey(), m.peekSpaceWindowActiveTab(sw)
		})
		return spaceWindowRoot(m, sw)
	}, ggui.Sz(960, 640))
	t.Cleanup(p.Close)
	p.Frame()
	main := m.layout.peekActiveTab()
	m.spaceWindowSelectSession(sw, "ant000000") // the new session goes among its project's tabs
	m.openNewInKey(sw.peekLayoutKey(), signal.Peek(sw.focusGroup), "n1", "/w/app")
	p.Frame()
	for _, step := range []struct {
		chord  string
		launch bool
	}{{"cmd+1", false}, {"cmd+2", true}} {
		p.Key(step.chord)
		p.Frame()
		if got := m.peekSpaceWindowActiveTab(sw); isLaunchTab(got) != step.launch {
			t.Fatalf("%s went to %q", step.chord, got)
		}
	}
	if got := m.layout.peekActiveTab(); got != main {
		t.Fatalf("the main window moved to %q", got)
	}
}

// A project's row counts the new sessions that are to start in it with its
// own, each as the agent picked, and no more once it is closed or moved.
func TestProjectsCountNewSessions(t *testing.T) {
	useEnglish(t)
	m := newShortcutsTestModel(t)
	signal.Update(m.Prefs, func(p prefs) prefs {
		p.Projects = []keptProject{{fileRoot: fileRoot{Node: "n1", Path: "/w/b"}}, {fileRoot: fileRoot{Node: "n1", Path: "/w/c"}}}
		return p
	})
	p := newShortcutsProbe(t, m)
	b, c := fileRoot{Node: "n1", Path: "/w/b"}, fileRoot{Node: "n1", Path: "/w/c"}
	want := func(when string, want map[fileRoot][]string) {
		t.Helper()
		p.Frame()
		got := map[fileRoot][]string{}
		signal.Untrack(func() bool {
			i := m.spaces().Space
			sections := m.spaceSections(newSidebarState(m), i)
			in := m.launchTargets(m.spaces().spaceID(i), m.ws.layoutKey, sections)
			for _, g := range sections {
				for _, l := range in[g.Key] {
					if !startsIn(g, l.Dir) {
						t.Errorf("%s: %v is counted in %s", when, l, g.Key)
					}
					got[l.Dir] = append(got[l.Dir], l.Agent)
				}
			}
			return true
		})
		if !maps.EqualFunc(got, want, slices.Equal) {
			t.Fatalf("%s: counted %v, want %v", when, got, want)
		}
	}
	want("at first", nil)
	id, l := m.newLaunch(newSession{Agent: "claude:work", NodeID: "n1", Project: "/w/b"})
	m.newLaunch(newSession{Agent: "codex", NodeID: "n1", Project: "/w/b"})
	want("opened", map[fileRoot][]string{b: {"claude", "codex"}})
	l.setProject("/w/c")
	want("moved", map[fileRoot][]string{b: {"codex"}, c: {"claude"}})
	m.closeLaunch(id)
	want("closed", map[fileRoot][]string{b: {"codex"}})
}
