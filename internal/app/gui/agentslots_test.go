package gui

import (
	"maps"
	"testing"

	"github.com/ironpark/ggui"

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
	keys := agentSlotKeys(signal.Peek(m.Prefs), []string{"cat000000", "ant000000", "bee000000"})
	want := map[string]string{"cat000000": chordLabel("cmd+1"), "ant000000": chordLabel("cmd+2"), "bee000000": chordLabel("cmd+shift+9")}
	if !maps.Equal(keys, want) {
		t.Fatalf("the rows show %v, want %v", keys, want)
	}
}

func TestAgentShortcutsInSpaceWindow(t *testing.T) {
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
