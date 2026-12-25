package gui

import (
	"maps"
	"slices"
	"testing"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/i18n"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func slotSessions(names ...string) []*protocol.SessionInfo {
	var out []*protocol.SessionInfo
	for _, n := range names {
		out = append(out, &protocol.SessionInfo{Id: n + "000000", Name: n, NodeId: "n1", Project: "/w/app", State: protocol.StateRunning})
	}
	return out
}

func TestAgentShortcutsFollowTheSidebarList(t *testing.T) {
	m := newShortcutsTestModel(t)
	signal.Set(m.sessions.Sessions, slotSessions("cat", "ant", "bee"))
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
	press("cmd+2", "bee000000")
	press("cmd+1", "ant000000")
	press("cmd+3", "cat000000")

	// A pinned agent is listed first, so the numbers move with it.
	m.togglePin("cat000000")
	p.Frame()
	press("cmd+2", "ant000000")
	press("cmd+1", "cat000000")

	// Rebound, the old chord does nothing and the row shows the new one.
	if !m.setShortcut("go_to_agent_3", "cmd+shift+9") {
		t.Fatal("setShortcut failed")
	}
	p.Frame()
	press("cmd+3", "cat000000")
	press("cmd+shift+9", "bee000000")
	keys := agentSlotKeys(agentSlotLabels(signal.Peek(m.Prefs), nil), []string{"cat000000", "ant000000", "bee000000"})
	want := map[string]string{"cat000000": chordLabel("cmd+1"), "ant000000": chordLabel("cmd+2"), "bee000000": chordLabel("cmd+shift+9")}
	if !maps.Equal(keys, want) {
		t.Fatalf("the rows show %v, want %v", keys, want)
	}
}

// A number pressed again, with its agent showing, opens the page as far down
// the sidebar's menu, and once more goes back to the agent.
func TestAgentShortcutsPressedAgainOpenPages(t *testing.T) {
	m := newShortcutsTestModel(t)
	signal.Set(m.sessions.Sessions, slotSessions("ant", "bee", "cat"))
	m.setAgentView(func(p *prefs) { p.AgentSort = agentSortName })
	m.setPlugins([]*protocol.PluginInfo{sidebarPlugin("a", "Alpha")})
	p := newShortcutsProbe(t, m)

	const alpha = "plugin:a/main"
	press := func(chord, agent, page string) {
		t.Helper()
		p.Key(chord)
		p.Frame()
		if got := m.layout.peekActiveTab(); got != agent {
			t.Fatalf("%s went to agent %q, want %q", chord, got, agent)
		}
		if got := m.chrome.peekSidebarPage(); got != page {
			t.Fatalf("%s opened page %q, want %q", chord, got, page)
		}
	}
	press("cmd+1", "ant000000", "")
	press("cmd+1", "ant000000", sidebarPageInbox)
	press("cmd+1", "ant000000", "")
	press("cmd+2", "bee000000", "")
	press("cmd+2", "bee000000", alpha)
	press("cmd+1", "ant000000", "") // another agent's number leaves the page

	// The pages count in the order the user gave them.
	signal.Set(sidebarOrder(m), []string{alpha, sidebarPageInbox})
	p.Frame()
	press("cmd+1", "ant000000", alpha)

	// There is no third page: the agent stays.
	press("cmd+3", "cat000000", "")
	press("cmd+3", "cat000000", "")

	// With the settings over the agent, its number goes back to it first.
	signal.Set(m.settings.Page, "settings")
	p.Frame()
	press("cmd+3", "cat000000", "")
	if !m.settings.onWorkspace() {
		t.Fatal("cmd+3 left the settings open")
	}
}

// The user's own bindings come before the agents' defaults, and a row shows
// a shortcut only where pressing it goes to its agent.
func TestAgentShortcutsYieldToTheUsersBindings(t *testing.T) {
	m := newShortcutsTestModel(t)
	signal.Set(m.sessions.Sessions, slotSessions("ant", "bee", "cat", "dog"))
	m.setAgentView(func(p *prefs) {
		p.AgentSort = agentSortName
		p.KeySequences = map[string]string{"cmd+2": "toggle_sidebar", "cmd+4>a": "open_inbox"}
	})
	p := newShortcutsProbe(t, m)
	m.setCustomActions(&protocol.CustomActions{Actions: []*protocol.CustomActionInfo{
		{Id: "deploy", Title: "Deploy", Shortcut: "cmd+3"},
		{Id: "late", Title: "Late", Shortcut: "cmd+2"}, // the settings have it
	}})
	p.Frame()

	registered := shortcutStateFor(m, "").registered
	if got := registered["action:deploy"]; !sameShortcutChord(got, "cmd+3") {
		t.Errorf("action:deploy is on %q, want cmd+3", got)
	}
	for _, id := range []string{"action:late", "go_to_agent_2", "go_to_agent_3", "go_to_agent_4"} {
		if got, ok := registered[id]; ok {
			t.Errorf("%s is on %q, want it to yield", id, got)
		}
	}
	labels := signal.Peek(newSidebarState(m).slotLabels)
	if want := []string{chordLabel("cmd+1"), "", "", "", chordLabel("cmd+5")}; !slices.Equal(labels[:5], want) {
		t.Errorf("the slots show %q, want %q", labels[:5], want)
	}

	// Without the action, its chord goes to the agent again.
	m.setCustomActions(nil)
	p.Frame()
	p.Key("cmd+3")
	p.Frame()
	if got := m.layout.peekActiveTab(); got != "cat000000" {
		t.Errorf("cmd+3 went to %q, want cat000000", got)
	}
	if got := signal.Peek(newSidebarState(m).slotLabels)[2]; got != chordLabel("cmd+3") {
		t.Errorf("slot 3 shows %q", got)
	}
}

func TestAgentShortcutsInSpaceWindow(t *testing.T) {
	lang := i18n.Current()
	t.Cleanup(func() { i18n.Set(lang) }) // the window sets the system's
	m := newShortcutsTestModel(t)
	signal.Set(m.sessions.Sessions, slotSessions("bee", "ant"))
	m.setAgentView(func(p *prefs) { p.AgentSort = agentSortName })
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

	p.Key("cmd+2")
	p.Frame()
	if got := m.peekSpaceWindowActiveTab(sw); got != "bee000000" {
		t.Fatalf("cmd+2 went to %q", got)
	}
	if got := m.layout.peekActiveTab(); got != main {
		t.Fatalf("the main window moved to %q", got)
	}

	p.Key("cmd+1")
	p.Frame()
	for _, want := range []string{sidebarPageInbox, ""} {
		p.Key("cmd+1")
		p.Frame()
		if got := signal.Peek(sw.sidebarPage); got != want {
			t.Fatalf("cmd+1 again opened page %q, want %q", got, want)
		}
		if got := m.chrome.peekSidebarPage(); got != "" {
			t.Fatalf("the main window opened page %q", got)
		}
	}
}

func TestAgentShortcutsAreRecordedInSettings(t *testing.T) {
	m := newShortcutsTestModel(t)
	signal.Set(m.settings.Page, "settings")
	signal.Set(m.settings.Section, "shortcuts")
	// Wide enough for two columns, the agents' at the top of the second.
	p := ggui.ProbeBuilder(func() ggui.Widget { return window(m) }, ggui.Sz(1440, 900))
	p.Setup(func() { setup(m) })
	shortcuts(p, m)
	p.Frame()
	t.Cleanup(p.Close)
	p.Tap(Tf("Shortcut for %s", T("Go to agent 1")))
	if !m.isRecordingShortcut() {
		t.Fatal("clicking the shortcut did not start recording")
	}
	p.Key("cmd+shift+1")
	if got := m.shortcutChord("go_to_agent_1"); !sameShortcutChord(got, "cmd+shift+1") {
		t.Fatalf("go_to_agent_1 = %q, want cmd+shift+1", got)
	}
}
