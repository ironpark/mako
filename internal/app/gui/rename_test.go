package gui

import (
	"fmt"
	"runtime"
	"slices"
	"testing"
	"time"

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

// renameTo names session s1 in its row. It does not press the shortcut, which
// on Linux and Windows is the focused terminal's.
func renameTo(t *testing.T, m *model, p *ggui.Probe, name string) {
	t.Helper()
	m.askRename("s1")
	p.Frame()
	p.Frame()
	if !renameFieldShown(p) {
		t.Fatalf("no field to type %q in", name)
	}
	p.Text(name)
	p.Type(ggui.Mods{}, ggui.KeyEnter)
}

func renamesAnswered(t *testing.T, m *model, p *ggui.Probe) {
	t.Helper()
	probeUntil(t, p, "the renames' answers", func() bool { return len(m.sessions.namings) == 0 })
	p.Frame()
}

func renameRefusalShown(p *ggui.Probe) bool {
	_, ok := p.Semantics().Find(ggui.RoleText, T("Could not rename session"))
	return ok
}

func (fd *fakeRaceDaemon) renamed() []string {
	fd.mu.Lock()
	defer fd.mu.Unlock()
	return slices.Clone(fd.renames)
}

// holdRefusals has the daemon refuse no rename until the gate is closed.
func (fd *fakeRaceDaemon) holdRefusals() (gate chan struct{}) {
	gate = make(chan struct{})
	fd.mu.Lock()
	defer fd.mu.Unlock()
	fd.refusalGate = gate
	return gate
}

func TestRenameInTheRowReachesTheDaemon(t *testing.T) {
	m, p, fd := undoCloseRig(t, "s1")
	for _, tt := range []struct{ typed, want string }{{"hive", "hive"}, {"refused", "hive"}, {" ", ""}} {
		renameTo(t, m, p, tt.typed)
		renamesAnswered(t, m, p)
		if got := nameOf(m, "s1"); got != tt.want {
			t.Fatalf("typed %q: named %q, want %q", tt.typed, got, tt.want)
		}
		if tt.typed == "refused" && !renameRefusalShown(p) {
			t.Fatal("the refusal is not told")
		}
	}
	if got, want := fd.renamed(), []string{"hive", ""}; !slices.Equal(got, want) { // each sent once
		t.Fatalf("the daemon was told %q, want %q", got, want)
	}
}

// A focused terminal keeps Ctrl+R, its shell's search, so off macOS the
// shortcut is not the window's there.
func TestRenameShortcutInATerminal(t *testing.T) {
	_, p, _ := undoCloseRig(t, "s1")
	pressRename(p)
	if got, want := renameFieldShown(p), runtime.GOOS == "darwin"; got != want {
		t.Fatalf("the field is shown: %v, want %v", got, want)
	}
}

// The last rename decides the name, whichever is answered last, and if it is
// refused the name is the last one the daemon had.
func TestRenamesAnsweredOutOfOrder(t *testing.T) {
	for _, tt := range []struct {
		name, first, last, want string
		told                    bool
	}{
		{"refused after a newer one is accepted", "refused", "hive", "hive", false},
		{"both refused", "refused", "refused too", "", true},
		{"refused after one accepted", "hive", "refused", "hive", true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m, p, fd := undoCloseRig(t, "s1")
			gate := fd.holdRefusals()
			renameTo(t, m, p, tt.first)
			renameTo(t, m, p, tt.last)
			if got := nameOf(m, "s1"); got != tt.last {
				t.Fatalf("named %q before the answers, want %q", got, tt.last)
			}
			if tt.want != "" {
				probeUntil(t, p, "the accepted name", func() bool { return slices.Equal(fd.renamed(), []string{tt.want}) })
			}
			close(gate)
			renamesAnswered(t, m, p)
			if got := nameOf(m, "s1"); got != tt.want {
				t.Fatalf("named %q, want %q", got, tt.want)
			}
			if got := renameRefusalShown(p); got != tt.told {
				t.Fatalf("refusal told: %v, want %v", got, tt.told)
			}
		})
	}
}

// A renaming ends with the daemon it was begun on: neither what is typed nor
// a late answer reaches the next.
func TestRenameEndsWithItsDaemon(t *testing.T) {
	m, p, fd := undoCloseRig(t, "s1")
	gate := fd.holdRefusals()
	renameTo(t, m, p, "refused")
	m.askRename("s1")
	p.Frame()
	p.Frame()
	p.Text("hive")
	m.reconnect(fd.sock)
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s1", NodeId: "n1", Name: "theirs"}})
	close(gate)
	for range 20 {
		p.Frame()
		time.Sleep(10 * time.Millisecond)
	}
	if renameFieldShown(p) || signal.Peek(m.overlays.Renaming) != (renameAsk{}) {
		t.Fatal("still renaming on the next daemon")
	}
	if got := fd.renamed(); len(got) != 0 {
		t.Fatalf("the next daemon was told %q", got)
	}
	if got := nameOf(m, "s1"); got != "theirs" || renameRefusalShown(p) {
		t.Fatalf("the last daemon's answer named it %q, told: %v", got, renameRefusalShown(p))
	}
}

// A row that goes away ends its renaming, which does not come back with it.
func TestRenameEndsWithItsRow(t *testing.T) {
	for name, tt := range map[string]struct{ hide, show func(*model) }{
		"session gone": {
			func(m *model) { signal.Set(m.sessions.Sessions, slotSessions("ant")) },
			func(m *model) { signal.Set(m.sessions.Sessions, slotSessions("ant", "bee")) },
		},
		"filtered out": {
			func(m *model) { m.setAgentView(func(p *prefs) { p.AgentFilter = agentFilters[1] }) },
			func(m *model) { m.setAgentView(func(p *prefs) { p.AgentFilter = "" }) },
		},
		"sidebar closed": {
			func(m *model) { signal.Set(m.chrome.SidebarOpen, false) },
			func(m *model) { signal.Set(m.chrome.SidebarOpen, true) },
		},
	} {
		t.Run(name, func(t *testing.T) {
			m, p := renameRig(t)
			pressRename(p)
			if !renameFieldShown(p) {
				t.Fatal("no field")
			}
			tt.hide(m)
			p.Frame()
			if got := signal.Peek(m.overlays.Renaming); got != (renameAsk{}) {
				t.Fatalf("still renaming %+v", got)
			}
			tt.show(m)
			p.Frame()
			p.Frame()
			if renameFieldShown(p) || renameDialogShown(p) {
				t.Fatal("the renaming came back")
			}
		})
	}
}

// Rows added above keep the row being renamed in sight; scrolling away from
// it does not jump back.
func TestRenamedRowStaysInSight(t *testing.T) {
	m, p := renameRig(t)
	m.setAgentView(func(v *prefs) { v.AgentSort = agentSortName })
	p.Frame()
	pressRename(p)
	inSight := func() bool {
		n, ok := p.Semantics().Find(ggui.RoleTextField, T("Session name"))
		return ok && n.Rect.Size.H >= 10
	}
	names := []string{"ant", "bee"}
	for i := range 40 {
		names = append(names, fmt.Sprintf("aaa%02d", i), fmt.Sprintf("zzz%02d", i))
	}
	signal.Set(m.sessions.Sessions, slotSessions(names...))
	p.Frame()
	p.Frame()
	if !inSight() {
		t.Fatal("pushed out of sight")
	}
	p.ScrollPixels(sidebarRowAt(t, p, "ant"), ggui.Pt(0, 2000), ggui.Mods{})
	p.ScrollPixels(ggui.Pt(100, 300), ggui.Pt(0, -2000), ggui.Mods{})
	for range 5 {
		p.Frame()
	}
	if signal.Peek(m.overlays.Renaming).ID == "" {
		t.Fatal("scrolling ended the renaming")
	}
	if inSight() {
		t.Fatal("scrolled back to the row")
	}
}

// Where an action has the keys, no menu says that they rename.
func TestRenameHintLeavesKeysToActions(t *testing.T) {
	m := newShortcutsTestModel(t)
	hint := func() string {
		for _, c := range m.commands() {
			if c.ID == "Rename session…" {
				return c.Shortcut
			}
		}
		t.Fatal("no command")
		return ""
	}
	if got := hint(); chordLabel(got) != chordLabel("cmd+r") {
		t.Fatalf("hint %q, want cmd+r", got)
	}
	signal.Set(m.customActions.List, []*protocol.CustomActionInfo{{Id: "mine", Shortcut: "cmd+r"}})
	if got := hint(); got != "" {
		t.Fatalf("hint %q for an action's keys", got)
	}
}

// The dialog, too, does not send a name left as it was.
func TestRenameDialogLeftAloneSendsNothing(t *testing.T) {
	m, p, fd := undoCloseRig(t, "s1")
	signal.Set(m.chrome.SidebarOpen, false)
	p.Frame()
	m.askRename("s1")
	p.Frame()
	p.Frame()
	if !renameDialogShown(p) {
		t.Fatal("no dialog")
	}
	p.Type(ggui.Mods{}, ggui.KeyEnter)
	p.Frame()
	if len(m.sessions.namings) != 0 || len(fd.renamed()) != 0 || signal.Peek(m.overlays.Renaming).ID != "" {
		t.Fatal("sent an unchanged name, or left the dialog open")
	}
}

// A refusal is told in the window the session was renamed in, or in the main
// one if that has closed.
func TestRenameRefusalIsToldInItsWindow(t *testing.T) {
	for _, closed := range []bool{false, true} {
		t.Run(fmt.Sprintf("closed=%v", closed), func(t *testing.T) {
			lang := i18n.Current()
			t.Cleanup(func() { i18n.Set(lang) }) // the window sets the system's
			m, main, fd := undoCloseRig(t)
			gate := fd.holdRefusals()
			signal.Set(m.sessions.Sessions, slotSessions("ant", "bee"))
			signal.Set(m.Spaces, spaceList{Spaces: []space{{ID: "sp-told", Name: "Told", Projects: []string{dirKey("n1", "/w/app")}}}})
			sw := m.openSpaceWindow("sp-told")
			if sw == nil {
				t.Fatal("openSpaceWindow returned nil")
			}
			p := ggui.ProbeBuilder(func() ggui.Widget { return spaceWindowRoot(m, sw) }, ggui.Sz(960, 640))
			t.Cleanup(p.Close)
			p.Frame()
			was := nameOf(m, "bee000000")
			m.askRenameIn(sw.spaceID, "bee000000")
			p.Frame()
			p.Frame()
			if !renameFieldShown(p) {
				t.Fatal("no field")
			}
			p.Text("refused")
			p.Type(ggui.Mods{}, ggui.KeyEnter)
			if closed {
				p.Close()
				delete(m.layout.spaceWindows, sw.spaceID)
			}
			close(gate)
			renamesAnswered(t, m, main)
			if got := nameOf(m, "bee000000"); got != was {
				t.Fatalf("named %q, want %q", got, was)
			}
			told := false
			if !closed {
				p.Frame()
				told = renameRefusalShown(p)
			}
			if told == closed || renameRefusalShown(main) != closed {
				t.Fatalf("told in the Space window: %v, in the main one: %v", told, renameRefusalShown(main))
			}
		})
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
