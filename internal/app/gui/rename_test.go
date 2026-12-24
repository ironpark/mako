package gui

import (
	"fmt"
	"slices"
	"testing"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/i18n"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func renameFieldShown(p *ggui.Probe) bool {
	_, ok := p.Semantics().Find(ggui.RoleTextField, T("Session name"))
	return ok
}

func renameDialogShown(p *ggui.Probe) bool {
	_, ok := p.Semantics().Find(ggui.RoleDialog, "")
	return ok
}

// renameRig is the main window with its sidebar, on session bee of two.
func renameRig(t *testing.T) (*model, *ggui.Probe) {
	t.Helper()
	m := newShortcutsTestModel(t)
	signal.Set(m.sessions.Sessions, slotSessions("ant", "bee"))
	p := newShortcutsProbe(t, m)
	m.post = p.Post
	m.selectSession("bee000000")
	p.Frame()
	return m, p
}

func pressRename(p *ggui.Probe) {
	p.Key("cmd+r")
	p.Frame()
	p.Frame()
}

func nameOf(m *model, id string) string {
	s, _ := m.session(id)
	return s.GetName()
}

func TestRenameShortcutEditsTheRow(t *testing.T) {
	for _, tt := range []struct {
		name  string
		leave func(*model, *ggui.Probe)
		want  string
	}{
		{"enter", func(_ *model, p *ggui.Probe) { p.Type(ggui.Mods{}, ggui.KeyEnter) }, "hive"},
		{"escape", func(_ *model, p *ggui.Probe) { p.Key("escape") }, "bee"},
		{"another row", func(_ *model, p *ggui.Probe) { p.Tap("ant") }, "hive"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m, p := renameRig(t)
			pressRename(p)
			if !renameFieldShown(p) || renameDialogShown(p) {
				t.Fatalf("field = %v, dialog = %v; want the field in the row alone", renameFieldShown(p), renameDialogShown(p))
			}
			p.Text("hi") // over the old name, all of it selected
			// The list is built again as agents work, and the shortcut may be
			// pressed again: neither loses what is typed.
			signal.Set(m.sessions.Sessions, slotSessions("bee", "cat", "ant"))
			pressRename(p)
			p.Text("ve")
			if got := signal.Peek(m.overlays.RenameText); got != "hive" {
				t.Fatalf("typed %q, want hive", got)
			}
			tt.leave(m, p)
			// Before the daemon answers.
			if got := nameOf(m, "bee000000"); got != tt.want {
				t.Fatalf("named %q, want %q", got, tt.want)
			}
			p.Frame()
			if renameFieldShown(p) {
				t.Fatal("the row is still edited")
			}
		})
	}
}

// Left as it is, an automatic title is not made the session's name.
func TestRenameLeftAloneKeepsAutomaticTitles(t *testing.T) {
	m, p := renameRig(t)
	m.editSession("bee000000", func(s *protocol.SessionInfo) { s.Name, s.AutoTitle = "", "Fix the hive" })
	p.Frame()
	pressRename(p)
	if got := signal.Peek(m.overlays.RenameText); got != "Fix the hive" {
		t.Fatalf("the field starts with %q, want the title shown", got)
	}
	p.Type(ggui.Mods{}, ggui.KeyEnter)
	if got := nameOf(m, "bee000000"); got != "" {
		t.Fatalf("named %q", got)
	}
}

func TestRenameInTheRowReachesTheDaemon(t *testing.T) {
	m, p, fd := undoCloseRig(t, "s1")
	for _, tt := range []struct{ typed, want string }{{"hive", "hive"}, {"refused", "hive"}, {" ", ""}} {
		// Not by the shortcut, which on Linux and Windows is the terminal's here.
		m.askRename("s1")
		p.Frame()
		p.Frame()
		p.Text(tt.typed)
		p.Type(ggui.Mods{}, ggui.KeyEnter)
		probeUntil(t, p, tt.typed+" answered", func() bool {
			fd.mu.Lock()
			defer fd.mu.Unlock()
			return nameOf(m, "s1") == tt.want && (tt.typed == "refused" || len(fd.renames) > 0 && fd.renames[len(fd.renames)-1] == tt.want)
		})
	}
	fd.mu.Lock()
	defer fd.mu.Unlock()
	if want := []string{"hive", ""}; !slices.Equal(fd.renames, want) { // each sent once
		t.Fatalf("the daemon was told %q, want %q", fd.renames, want)
	}
}

// An answer that comes after the session was renamed again is about a name it
// no longer has.
func TestRenameAnsweredLateKeepsTheNewerName(t *testing.T) {
	m, p, fd := undoCloseRig(t, "s1")
	gate := make(chan struct{})
	fd.mu.Lock()
	fd.refusalGate = gate
	fd.mu.Unlock()
	rename := func(name string) {
		m.askRename("s1")
		p.Frame()
		p.Frame()
		p.Text(name)
		p.Type(ggui.Mods{}, ggui.KeyEnter)
	}
	rename("refused")
	rename("hive")
	probeUntil(t, p, "the newer name", func() bool {
		fd.mu.Lock()
		defer fd.mu.Unlock()
		return slices.Equal(fd.renames, []string{"hive"})
	})
	close(gate)
	probeUntil(t, p, "the refusal", func() bool {
		_, ok := p.Semantics().Find(ggui.RoleText, T("Could not rename session"))
		return ok
	})
	if got := nameOf(m, "s1"); got != "hive" {
		t.Fatalf("named %q, want hive", got)
	}
}

// The row being renamed is not picked up, by its text or by its icon.
func TestRenamedRowStaysPut(t *testing.T) {
	for _, from := range []string{"text", "icon"} {
		t.Run(from, func(t *testing.T) {
			m, p := renameRig(t)
			pressRename(p)
			field, ok := p.Semantics().Find(ggui.RoleTextField, T("Session name"))
			if !ok {
				t.Fatal("no field")
			}
			at := field.Rect.Center()
			if from == "icon" {
				at.X = field.Rect.Origin.X - 20
			}
			order := signal.Peek(m.Prefs).AgentOrder
			dragRow(t, p, at, sidebarRowAt(t, p, "ant").Add(ggui.Pt(0, -14)))
			if got := signal.Peek(m.Prefs); got.AgentSort == agentSortManual || !slices.Equal(got.AgentOrder, order) {
				t.Fatalf("moved: sorted by %s, %v", got.AgentSort, got.AgentOrder)
			}
		})
	}
}

func TestRenameScrollsToTheRow(t *testing.T) {
	m, p := renameRig(t)
	var names []string
	for i := range 40 {
		names = append(names, fmt.Sprintf("agent%02d", i))
	}
	signal.Set(m.sessions.Sessions, slotSessions(names...))
	m.setAgentView(func(v *prefs) { v.AgentSort = agentSortName })
	p.Frame()
	for _, id := range []string{"agent39000000", "agent00000000"} {
		m.selectSession(id)
		p.Frame()
		pressRename(p)
		p.Frame()
		n, ok := p.Semantics().Find(ggui.RoleTextField, T("Session name"))
		if !ok || n.Rect.Size.H < 10 {
			t.Fatalf("%s: the field is out of sight: %v", id, n.Rect)
		}
		p.Text("x")
		if got := signal.Peek(m.overlays.RenameText); got != "x" {
			t.Fatalf("%s: typed %q, want x", id, got)
		}
		p.Key("escape")
		p.Frame()
	}
}

// Where the window lists no such agent there is no row to edit.
func TestRenameWithoutARowAsksInADialog(t *testing.T) {
	for name, hide := range map[string]func(*model){
		"sidebar closed": func(m *model) { signal.Set(m.chrome.SidebarOpen, false) },
		"filtered out":   func(m *model) { m.setAgentView(func(p *prefs) { p.AgentFilter = agentFilters[1] }) },
	} {
		t.Run(name, func(t *testing.T) {
			m, p := renameRig(t)
			hide(m)
			p.Frame()
			pressRename(p)
			if !renameDialogShown(p) {
				t.Fatal("no dialog")
			}
			p.Text("hive")
			typed := signal.Peek(m.overlays.RenameText)
			pressRename(p)
			if got := signal.Peek(m.overlays.RenameText); got != typed || got == "bee" {
				t.Fatalf("pressed again, %q became %q", typed, got)
			}
		})
	}
}

func TestRenameShortcutLeavesOtherTabsAlone(t *testing.T) {
	m, p := renameRig(t)
	m.showTab(seedDocTab(m, "/tmp/notes.md", "# Notes\n", false))
	p.Frame()
	pressRename(p)
	if renameFieldShown(p) {
		t.Fatal("cmd+r on a document asked for a session's name")
	}
}

func TestRenameShortcutStaysInItsOwnWindow(t *testing.T) {
	lang := i18n.Current()
	t.Cleanup(func() { i18n.Set(lang) }) // the window sets the system's
	m, main := renameRig(t)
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
		dialog     bool // a pane's window has no agents list
		close      func()
	}{
		{"pane", "ant000000", pane, spaceWin, true, func() { m.dockPane(ref) }},
		{"space", "bee000000", spaceWin, pane, false, func() { m.closeSpaceWindowDialogs(sw.spaceID) }},
	} {
		tt.in.Frame()
		pressRename(tt.in)
		for _, p := range []*ggui.Probe{tt.in, tt.other, main} {
			p.Frame()
			if got := renameFieldShown(p); got != (p == tt.in) {
				t.Fatalf("%s: shown in its window = %v, in this one = %v", tt.name, p == tt.in, got)
			}
		}
		if got := signal.Peek(m.overlays.Renaming).ID; got != tt.want || renameDialogShown(tt.in) != tt.dialog {
			t.Fatalf("%s: over %q, dialog = %v; want %q, %v", tt.name, got, renameDialogShown(tt.in), tt.want, tt.dialog)
		}
		tt.close()
		if signal.Peek(m.overlays.Renaming).ID != "" {
			t.Fatalf("%s: the renaming outlived its window", tt.name)
		}
	}
}
