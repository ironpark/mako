package gui

import (
	"testing"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/i18n"
	"github.com/ironpark/mako/internal/app/gui/signal"
)

func renameFieldShown(p *ggui.Probe) bool {
	_, ok := p.Semantics().Find(ggui.RoleTextField, T("Session name"))
	return ok
}

func TestRenameShortcutNamesTheSelectedSession(t *testing.T) {
	m := newShortcutsTestModel(t)
	signal.Set(m.sessions.Sessions, slotSessions("ant", "bee"))
	p := newShortcutsProbe(t, m)

	m.showTab(seedDocTab(m, "/tmp/notes.md", "# Notes\n", false))
	p.Frame()
	p.Key("cmd+r")
	p.Frame()
	if renameFieldShown(p) {
		t.Fatal("cmd+r on a document asked for a session's name")
	}

	m.selectSession("bee000000")
	p.Frame()
	p.Key("cmd+r")
	p.Frame()
	if got := m.overlays.renameTarget(); !renameFieldShown(p) || got != "bee000000" {
		t.Fatalf("dialog shown = %v, over %q; want it over bee", renameFieldShown(p), got)
	}

	// Pressed again it keeps what has been typed.
	p.Text("hive")
	typed := signal.Peek(m.overlays.RenameText)
	if typed == "bee" {
		t.Fatal("the dialog did not take the keyboard")
	}
	p.Key("cmd+r")
	p.Frame()
	if got := signal.Peek(m.overlays.RenameText); got != typed {
		t.Fatalf("cmd+r in the dialog turned %q into %q", typed, got)
	}
}

func TestRenameShortcutAsksInItsOwnWindow(t *testing.T) {
	lang := i18n.Current()
	t.Cleanup(func() { i18n.Set(lang) }) // the window sets the system's
	m := newShortcutsTestModel(t)
	signal.Set(m.sessions.Sessions, slotSessions("ant", "bee"))
	main := newShortcutsProbe(t, m)
	signal.Set(m.Spaces, spaceList{Spaces: []space{{ID: "sp-name", Name: "Names", Projects: []string{dirKey("n1", "/w/app")}}}})
	m.selectSession("ant000000")

	ref := paneRef{Key: m.ws.layoutKey, GroupID: m.layout.peekFocusGroup()}
	m.popoutPane(ref)
	pane := ggui.ProbeBuilder(func() ggui.Widget {
		m.bindWindowShortcuts(ggui.CurrentHost(), paneWindowOwner(ref), nil, func() (string, string) {
			return ref.Key, m.peekLayoutForKey(ref.Key).group(ref.GroupID).Active
		})
		return detachedPaneRoot(m, ref, func() { m.dockPane(ref) })
	}, ggui.Sz(800, 500))
	t.Cleanup(pane.Close)

	sw := m.openSpaceWindow("sp-name")
	if sw == nil {
		t.Fatal("openSpaceWindow returned nil")
	}
	spaceWin := ggui.ProbeBuilder(func() ggui.Widget {
		m.bindWindowShortcuts(ggui.CurrentHost(), sw.spaceID, sw, func() (string, string) {
			return sw.peekLayoutKey(), m.peekSpaceWindowActiveTab(sw)
		})
		return spaceWindowRoot(m, sw)
	}, ggui.Sz(960, 640))
	t.Cleanup(spaceWin.Close)
	m.spaceWindowSelectSession(sw, "bee000000")

	for _, tt := range []struct {
		name, want string
		in, other  *ggui.Probe
		close      func()
	}{
		{"pane", "ant000000", pane, spaceWin, func() { m.dockPane(ref) }},
		{"space", "bee000000", spaceWin, pane, func() { m.closeSpaceWindowDialogs(sw.spaceID) }},
	} {
		tt.in.Frame()
		tt.in.Key("cmd+r")
		for _, p := range []*ggui.Probe{tt.in, tt.other, main} {
			p.Frame()
			if got := renameFieldShown(p); got != (p == tt.in) {
				t.Fatalf("%s: shown in its window = %v, in this one = %v", tt.name, p == tt.in, got)
			}
		}
		if got := m.overlays.renameTarget(); got != tt.want {
			t.Fatalf("%s: over %q, want %q", tt.name, got, tt.want)
		}
		tt.close()
		if signal.Peek(m.overlays.RenameOpen) {
			t.Fatalf("%s: the dialog outlived its window", tt.name)
		}
	}
}
