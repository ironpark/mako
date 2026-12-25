package gui

import (
	"cmp"
	"slices"
	"testing"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/i18n"
	"github.com/ironpark/mako/internal/app/gui/signal"
)

// A new session is listed under the agents, and takes the number after
// theirs, before anything is asked in it.
func TestNewSessionsAreListedUnderTheAgents(t *testing.T) {
	m := newShortcutsTestModel(t)
	signal.Set(m.sessions.Sessions, slotSessions("ant", "bee"))
	m.setAgentView(func(p *prefs) { p.AgentSort = agentSortName })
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
	m.showProjectTabs("elsewhere")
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
