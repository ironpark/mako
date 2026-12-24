package gui

import (
	"slices"
	"testing"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func undoCloseRig(t *testing.T, ids ...string) (*model, *ggui.Probe, *fakeRaceDaemon) {
	t.Helper()
	fd := startFakeRaceDaemon(t)
	m := newShortcutsTestModel(t)
	p := newShortcutsProbe(t, m)
	m.post = p.Post
	m.link.setDaemon(fd.sock)
	m.link.setLinked(true)
	t.Cleanup(func() { m.link.hangUp() })
	for _, id := range ids {
		attachFakeShellSession(t, m, id, "")
		m.showTab(id)
	}
	p.Frame()
	return m, p, fd
}

func (fd *fakeRaceDaemon) resumed() []string {
	fd.mu.Lock()
	defer fd.mu.Unlock()
	return slices.Clone(fd.resumes)
}

func TestUndoCloseBringsSessionsBackLatestFirst(t *testing.T) {
	m, p, fd := undoCloseRig(t, "s1", "s2")
	p.Key("cmd+z") // nothing closed yet
	m.kill("s1")
	m.kill("s2")
	probeUntil(t, p, "the kills", func() bool { return len(m.sessions.peekList()) == 0 })

	for i, want := range []string{"s2", "s1"} {
		p.Key("cmd+z")
		probeUntil(t, p, want+" back", func() bool { return m.layout.peekActiveTab() == want })
		if _, ok := m.session(want); !ok || len(fd.resumed()) != i+1 {
			t.Fatalf("%s listed = %v, resumes = %v", want, ok, fd.resumed())
		}
	}
	p.Key("cmd+z")
	p.Frame()
	if got := fd.resumed(); !slices.Equal(got, []string{"s2", "s1"}) || m.takesUndoClose() {
		t.Fatalf("resumes = %v, still binds = %v", got, m.takesUndoClose())
	}
}

// A session asked back while its kill is on its way is resumed only after it.
func TestUndoCloseWaitsForTheKill(t *testing.T) {
	m, p, fd := undoCloseRig(t, "s1")
	gate := make(chan struct{})
	fd.killGate = gate
	m.kill("s1")
	probeUntil(t, p, "the kill's request", func() bool {
		fd.mu.Lock()
		defer fd.mu.Unlock()
		return len(fd.kills) == 1
	})
	p.Key("cmd+z")
	p.Frame()
	if got := fd.resumed(); len(got) != 0 {
		t.Fatalf("resumed %v during the kill", got)
	}
	close(gate)
	probeUntil(t, p, "s1 back", func() bool { return m.layout.peekActiveTab() == "s1" })
	if got := fd.resumed(); !slices.Equal(got, []string{"s1"}) {
		t.Fatalf("resumes = %v", got)
	}
}

func TestUndoCloseLeavesTypingAndWebPagesTheirUndo(t *testing.T) {
	m := newShortcutsTestModel(t)
	draft := ggui.State("")
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return m.bindKeymapTextField(ui.TextField(draft).Name("Box"), nil, nil)
	}, ggui.Sz(300, 60))
	defer p.Close()
	shortcuts(p, m)
	p.Frame()
	p.Click(ggui.Pt(100, 20))
	info := &protocol.SessionInfo{Id: "s1"}
	m.noteClosing(info)

	p.Type(ggui.Mods{}, ggui.KeyA)
	p.Text("hello")
	p.Frame()
	if signal.Peek(draft) == "" {
		t.Fatal("the box took no typing")
	}
	p.Key("cmd+z")
	p.Frame()
	if len(m.sessions.closed) != 1 || signal.Peek(draft) != "" {
		t.Fatalf("typing not undone: draft %q, closed %d", signal.Peek(draft), len(m.sessions.closed))
	}
	p.Key("cmd+z")
	p.Frame()
	if len(m.sessions.closed) != 0 {
		t.Fatal("⌘Z in an empty box did not bring the session back")
	}

	m.noteClosing(info)
	signal.Set(m.customActions.List, []*protocol.CustomActionInfo{{Id: "mine", Shortcut: "cmd+z"}})
	m.syncShortcuts()
	p.Key("cmd+z")
	p.Frame()
	if len(m.sessions.closed) != 1 {
		t.Fatal("⌘Z in an empty box brought the session back though an action of the user's has it")
	}

	if !m.takesUndoClose() {
		t.Fatal("not bound with a session closed")
	}
	m.showTab(webTabPrefix + "1")
	if m.takesUndoClose() {
		t.Fatal("bound over a web page")
	}
}
