package gui

import (
	"errors"
	"net"
	"slices"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggwd"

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
	signal.Set(m.sessions.Conn, connState{OK: true, Self: &protocol.Node{Id: "n1", Revision: protocol.Revision}})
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

// pressUndoClose presses the shortcut, long enough after the last press.
func pressUndoClose(p *ggui.Probe) {
	p.Advance(keyRepeatDelay)
	p.Key("cmd+z")
}

func killAndWait(t *testing.T, m *model, p *ggui.Probe, ids ...string) {
	t.Helper()
	for _, id := range ids {
		m.kill(id)
		probeUntil(t, p, "the kill of "+id, func() bool {
			_, listed := m.session(id)
			return !listed && (len(m.sessions.closed) == 0 || m.sessions.closed[len(m.sessions.closed)-1].settled)
		})
	}
}

// The terminal of the first has the keyboard by the second press, and where the
// shortcut is Ctrl+Z it would keep it.
func TestUndoCloseBringsSessionsBackLatestFirst(t *testing.T) {
	m, p, fd := undoCloseRig(t, "s1", "s2")
	pressUndoClose(p) // nothing closed yet
	killAndWait(t, m, p, "s1", "s2")

	for i, want := range []string{"s2", "s1"} {
		p.Advance(keyRepeatDelay / 2)
		p.Key("cmd+z")
		probeUntil(t, p, want+" back", func() bool { return m.layout.peekActiveTab() == want })
		if _, ok := m.session(want); !ok || len(fd.resumed()) != i+1 {
			t.Fatalf("%s listed = %v, resumes = %v", want, ok, fd.resumed())
		}
	}
	pressUndoClose(p)
	p.Frame()
	if got := fd.resumed(); !slices.Equal(got, []string{"s2", "s1"}) || m.takesUndoClose() {
		t.Fatalf("resumes = %v, still binds = %v", got, m.takesUndoClose())
	}
}

// A key held down brings back one session, pressed again quickly another.
func TestUndoCloseIgnoresKeyRepeats(t *testing.T) {
	m, p, fd := undoCloseRig(t, "s1", "s2", "s3")
	killAndWait(t, m, p, "s1", "s2", "s3")
	pressUndoClose(p)
	p.Advance(400 * time.Millisecond)
	for range 5 {
		p.Key("cmd+z")
		p.Advance(40 * time.Millisecond)
	}
	time.Sleep(2 * keyRepeatGap)
	probeUntil(t, p, "s3 back", func() bool { return m.layout.peekActiveTab() == "s3" })
	if got := fd.resumed(); !slices.Equal(got, []string{"s3"}) {
		t.Fatalf("held down it resumed %v", got)
	}
	p.Advance(200 * time.Millisecond)
	p.Key("cmd+z")
	probeUntil(t, p, "s2 back", func() bool { return m.layout.peekActiveTab() == "s2" })

	ev := ggui.KeyEvent{Kind: ggui.KeyPress, Key: ggui.KeyZ, Mods: ggwd.MustChord("cmd+z").Held()}
	p.Key("a")
	if m.continuesUndoClose(ev) {
		t.Fatal("the shortcut is kept from the terminal after typing in it")
	}
}

func TestUndoCloseIsForWhatTheUserClosed(t *testing.T) {
	m, p, fd := undoCloseRig(t, "mine", "loser")
	m.killAll([]string{"loser"}, killCleanup, nil)
	m.killAll([]string{"mine"}, killAsked, nil)
	probeUntil(t, p, "the kills", func() bool { return len(m.sessions.peekList()) == 0 })
	fd.mu.Lock()
	reopenable := slices.Clone(fd.reopenable)
	fd.mu.Unlock()
	if len(m.sessions.closed) != 1 || !slices.Equal(reopenable, []string{"mine"}) {
		t.Fatalf("%d to bring back, reopenable %v", len(m.sessions.closed), reopenable)
	}
}

func TestUndoCloseIsNotOfferedByOlderNodes(t *testing.T) {
	m, p, fd := undoCloseRig(t, "s1")
	signal.Set(m.sessions.Conn, connState{OK: true, Self: &protocol.Node{Id: "n1", Revision: protocol.RevisionReopenSession - 1}})
	m.kill("s1")
	probeUntil(t, p, "the kill", func() bool { return len(m.sessions.peekList()) == 0 })
	fd.mu.Lock()
	defer fd.mu.Unlock()
	if m.takesUndoClose() || len(fd.reopenable) != 0 {
		t.Fatal("offered to bring back a session its node does not keep")
	}
}

func TestUndoCloseThatFailsCanBeAskedAgain(t *testing.T) {
	for _, tt := range []struct {
		name string
		err  error
		want []string // what is left to bring back, the next last
	}{
		{"cut off", net.ErrClosed, []string{"s1", "s2"}},
		{"did not start", errors.New("no such folder"), []string{"s2", "s1"}},
		{"no longer kept", &protocol.CodedError{Code: protocol.CodeNotKept, Message: "gone"}, []string{"s1"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m, p, fd := undoCloseRig(t, "s1", "s2")
			killAndWait(t, m, p, "s1", "s2")
			fd.mu.Lock()
			fd.resumeErr = func(string) error { return tt.err }
			fd.mu.Unlock()
			pressUndoClose(p)
			probeUntil(t, p, "the answer", func() bool {
				f, ok := foldOf(signal.Peek(m.sessions.Folds), "s2")
				return len(fd.resumed()) == 1 && (!ok || !f.open)
			})
			var left []string
			for _, c := range m.sessions.closed {
				left = append(left, c.info.GetId())
			}
			if !slices.Equal(left, tt.want) {
				t.Fatalf("left %v, want %v", left, tt.want)
			}
			fd.mu.Lock()
			fd.resumeErr = nil
			fd.mu.Unlock()
			next := tt.want[len(tt.want)-1]
			pressUndoClose(p)
			probeUntil(t, p, next+" back", func() bool { return m.layout.peekActiveTab() == next })
		})
	}
}

// Sessions closed on a daemon the window left are not asked of the next, and
// what the old one still answers changes nothing.
func TestUndoCloseEndsWithItsDaemon(t *testing.T) {
	m, p, fd := undoCloseRig(t, "s1", "s2")
	killAndWait(t, m, p, "s1")
	gate := make(chan struct{})
	fd.mu.Lock()
	fd.killGate = gate
	fd.mu.Unlock()
	m.kill("s2")
	pressUndoClose(p) // s2 is to come back once its kill is done
	m.reconnect(fd.sock)
	close(gate)
	if m.takesUndoClose() || len(signal.Peek(m.sessions.Folds)) != 0 {
		t.Fatal("kept what was closed on the daemon left")
	}
	settle := func() {
		for range 20 {
			p.Frame()
			time.Sleep(10 * time.Millisecond)
		}
	}
	settle()
	if got := fd.resumed(); len(got) != 0 {
		t.Fatalf("resumed %v on another daemon", got)
	}

	// Nor does one under way as the window leaves show up on the next.
	m.restoreClosed(&closedSession{info: &protocol.SessionInfo{Id: "s1", NodeId: "n1"}, settled: true})
	m.reconnect(fd.sock)
	settle()
	if _, listed := m.session("s1"); listed || m.takesUndoClose() {
		t.Fatal("the answer to a restore changed the next daemon's window")
	}
}

// A session asked back while its kill is on its way is resumed only after it.
func TestUndoCloseWaitsForTheKill(t *testing.T) {
	m, p, fd := undoCloseRig(t, "s1")
	gate := make(chan struct{})
	fd.mu.Lock()
	fd.killGate = gate
	fd.mu.Unlock()
	m.kill("s1")
	probeUntil(t, p, "the kill's request", func() bool {
		fd.mu.Lock()
		defer fd.mu.Unlock()
		return len(fd.kills) == 1
	})
	pressUndoClose(p)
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
	p.Key("cmd+a", "backspace")
	if signal.Peek(draft) != "" {
		t.Fatalf("draft not cleared: %q", signal.Peek(draft))
	}
	pressUndoClose(p)
	if len(m.sessions.closed) != 1 || signal.Peek(draft) == "" {
		t.Fatalf("the cleared text did not come back: draft %q, closed %d", signal.Peek(draft), len(m.sessions.closed))
	}
	for range 10 { // held down, it stops once the typing is undone
		p.Advance(40 * time.Millisecond)
		p.Key("cmd+z")
	}
	if len(m.sessions.closed) != 1 || signal.Peek(draft) != "" {
		t.Fatalf("typing not undone: draft %q, closed %d", signal.Peek(draft), len(m.sessions.closed))
	}
	pressUndoClose(p)
	if len(m.sessions.closed) != 0 {
		t.Fatal("⌘Z in an empty box did not bring the session back")
	}

	m.noteClosing(info)
	signal.Set(m.customActions.List, []*protocol.CustomActionInfo{{Id: "mine", Shortcut: "cmd+z"}})
	m.syncShortcuts()
	pressUndoClose(p)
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
	m.shortcutAction(reopenSessionAction)() // as a key sequence of the user's runs it
	if len(m.sessions.closed) != 1 {
		t.Fatal("a key sequence brought the session back over a web page")
	}
}

// A plugin's page, such as a canvas, undoes its own changes while it has the
// keyboard, and gives the shortcut back once it has not, or closes.
func TestUndoCloseLeavesAPluginsPageItsUndo(t *testing.T) {
	m, p, fd := undoCloseRig(t, "s1")
	wt := m.ensureBlockBrowserTab("plugin:canvas/web", "plugin:canvas/web", "", "http://localhost:4173")
	if wt == nil {
		t.Fatal("no page")
	}
	t.Cleanup(m.web.closeAll)
	focused := wt.Ctrl.Focused().(*ggui.StateValue[bool])
	bound := func() bool {
		p.Frame()
		return shortcutStateOf(m).registered[reopenSessionAction] != ""
	}

	killAndWait(t, m, p, "s1")
	if !bound() {
		t.Fatal("not bound with a session closed")
	}
	p.Post(func() { signal.Set(focused, true) })
	if p.Frame(); bound() {
		t.Fatal("bound while the page has the keyboard")
	}
	pressUndoClose(p)
	if p.Frame(); len(fd.resumed()) != 0 || len(m.sessions.closed) != 1 {
		t.Fatal("undo in the page brought the session back")
	}
	p.Post(func() { signal.Set(focused, false) })
	if p.Frame(); !bound() {
		t.Fatal("not bound again once the page lost the keyboard")
	}
	p.Post(func() { signal.Set(focused, true) })
	if p.Frame(); bound() {
		t.Fatal("bound while the page has the keyboard again")
	}
	p.Post(wt.close)
	if p.Frame(); !bound() {
		t.Fatal("not bound again once the page closed")
	}
	pressUndoClose(p)
	probeUntil(t, p, "s1 back", func() bool { return m.layout.peekActiveTab() == "s1" })
}

// What was removed last comes back first: a folder taken off the sidebar after
// a session was closed, and only then the session.
func TestUndoCloseBringsBackARemovedFolderBeforeASession(t *testing.T) {
	m, p, fd := undoCloseRig(t, "s1")
	killAndWait(t, m, p, "s1")
	kept := keptProject{fileRoot{Node: "n1", Path: "/w/web"}, "github.com/acme", "github.com/acme/web"}
	signal.Update(m.Prefs, func(p prefs) prefs { p.Projects = []keptProject{kept}; return p })
	m.removeSection(sessionGroup{Project: "/w/web", Roots: []fileRoot{kept.fileRoot}})
	if len(signal.Peek(m.Prefs).Projects) != 0 {
		t.Fatal("the folder was not removed")
	}

	pressUndoClose(p)
	if got := signal.Peek(m.Prefs).Projects; !slices.Equal(got, []keptProject{kept}) || len(fd.resumed()) != 0 {
		t.Fatalf("folders %v, resumes %v", got, fd.resumed())
	}
	pressUndoClose(p)
	probeUntil(t, p, "s1 back", func() bool { return m.layout.peekActiveTab() == "s1" })
}

// An owner's folders come back at the first press, though their sessions are
// still ending, and the sessions at the next.
func TestUndoCloseBringsBackAnOwnersFolders(t *testing.T) {
	m, p, fd := undoCloseRig(t, "s1")
	kept := keptProject{fileRoot: fileRoot{Node: "n1", Path: "/w/web"}}
	signal.Update(m.Prefs, func(p prefs) prefs { p.Projects = []keptProject{kept}; return p })
	info, _ := m.session("s1")
	m.removeOwner([]string{info.GetId()}, []sessionGroup{{Roots: []fileRoot{kept.fileRoot}}})
	pressUndoClose(p)
	probeUntil(t, p, "the kill", func() bool { return len(m.sessions.closed) == 1 && m.sessions.closed[0].settled })
	if got := signal.Peek(m.Prefs).Projects; !slices.Contains(got, kept) || len(fd.resumed()) != 0 {
		t.Fatalf("folders %v, resumes %v", got, fd.resumed())
	}
	pressUndoClose(p)
	probeUntil(t, p, "s1 back", func() bool { return m.layout.peekActiveTab() == "s1" })
}

// Projects, their folders and spaces come back as they were, with what else
// changed since left alone, and once between the notice and the shortcut.
func TestUndoCloseBringsBackProjectsAndSpaces(t *testing.T) {
	m, p, _ := undoCloseRig(t)
	root := func(dir string) projectRoot {
		return projectRoot{Locations: []fileRoot{{Node: "n1", Path: dir}}}
	}
	def := project{ID: "shop", Name: "Shop", Roots: []projectRoot{root("/w/api"), root("/w/web")}}
	signal.Set(m.Spaces, spaceList{
		Projects: []project{def},
		Spaces:   []space{{ID: "a", Name: "A", Projects: []string{"shop", "x"}}, {ID: "b", Name: "B"}},
	})
	section := func() sessionGroup { return projectGroup(m.projectsNow()[0], nil) }

	m.removeRoot(section(), 0)
	m.renameProject(section(), "Store")
	pressUndoClose(p)
	if got := m.projectsNow(); len(got) != 1 || got[0].Name != "Store" || !slices.Equal(got[0].locations(), def.locations()) {
		t.Fatalf("the folder came back as %+v", got)
	}

	m.removeSection(section())
	if len(m.projectsNow()) != 0 {
		t.Fatal("the project was not removed")
	}
	taken := project{ID: "other", Roots: []projectRoot{root("/w/web")}}
	signal.Update(m.Spaces, func(l spaceList) spaceList { l.Projects = []project{taken}; return l })
	pressUndoClose(p)
	if at := projectByID(m.projectsNow(), "shop"); at < 0 || !slices.Equal(m.projectsNow()[at].locations(), []fileRoot{{Node: "n1", Path: "/w/api"}}) {
		t.Fatalf("the project came back as %+v", m.projectsNow())
	}

	undo := m.deleteSpace(0)
	m.moveToSpace("b", "x")
	pressUndoClose(p)
	undo() // the notice's, after the shortcut
	got := signal.Peek(m.Spaces).Spaces
	if len(got) != 2 || got[0].ID != "a" || !slices.Equal(got[0].Projects, []string{"shop"}) || !slices.Equal(got[1].Projects, []string{"x"}) {
		t.Fatalf("the space came back as %+v", got)
	}
	if m.takesUndoClose() {
		t.Fatal("still something to bring back")
	}
}

func folderRoot(dir string) projectRoot {
	return projectRoot{Locations: []fileRoot{{Node: "n1", Path: dir}}}
}

// projectDirs are the folders of the project with id, nil when there is none.
func projectDirs(m *model, id string) []string {
	defs := m.projectsNow()
	at := projectByID(defs, id)
	if at < 0 {
		return nil
	}
	var out []string
	for _, l := range defs[at].locations() {
		out = append(out, l.Path)
	}
	return out
}

// An undo puts a folder back in one place only, whatever became of its
// project since, and leaves the project's other folders where they are.
func TestUndoOfAFolderWhoseProjectChanged(t *testing.T) {
	section := func(m *model, id string) sessionGroup {
		return projectGroup(m.projectsNow()[projectByID(m.projectsNow(), id)], nil)
	}
	implicit := sessionGroup{Key: "p", Project: "/a", NodeID: "n1", Roots: folderRoot("/a").Locations}
	for _, tt := range []struct {
		name string
		edit func(m *model)
		p, q []string
	}{
		{"taken out, then merged away", func(m *model) {
			m.removeRoot(section(m, "p"), 0)
			m.mergeProjects(section(m, "p"), section(m, "q"))
		}, []string{"/a"}, []string{"/c", "/b"}},
		{"taken out last", func(m *model) {
			m.removeRoot(section(m, "p"), 0)
			m.removeRoot(section(m, "p"), 0)
		}, []string{"/b"}, []string{"/c"}},
		{"ungrouped, and its ID used again", func(m *model) {
			m.ungroup(section(m, "p"))
			m.addFolder(implicit, "n1", "/d")
		}, []string{"/a", "/d", "/b"}, []string{"/c"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m, p, _ := undoCloseRig(t)
			signal.Set(m.Spaces, spaceList{Projects: []project{
				{ID: "p", Roots: []projectRoot{folderRoot("/a"), folderRoot("/b")}},
				{ID: "q", Roots: []projectRoot{folderRoot("/c")}},
			}})
			tt.edit(m)
			pressUndoClose(p)
			if got := projectDirs(m, "p"); !slices.Equal(got, tt.p) {
				t.Errorf("p holds %v, want %v", got, tt.p)
			}
			if got := projectDirs(m, "q"); !slices.Equal(got, tt.q) {
				t.Errorf("q holds %v, want %v", got, tt.q)
			}
		})
	}
}

// An owner's projects leave the sidebar with its folders, and come back so.
func TestUndoCloseBringsBackAnOwnersProjects(t *testing.T) {
	m, p, _ := undoCloseRig(t)
	def := project{ID: "shop", Name: "Shop", Roots: []projectRoot{folderRoot("/w/api"), folderRoot("/w/web")}}
	signal.Set(m.Spaces, spaceList{Projects: []project{def}})
	m.removeOwner(nil, []sessionGroup{projectGroup(def, nil)})
	if got := m.projectsNow(); len(got) != 0 {
		t.Fatalf("the owner still has %+v", got)
	}
	pressUndoClose(p)
	if got := projectDirs(m, "shop"); !slices.Equal(got, []string{"/w/api", "/w/web"}) || m.projectsNow()[0].Name != "Shop" {
		t.Fatalf("the project came back as %+v", m.projectsNow())
	}
}

// A removal whose folders are back already, as those of sessions that did not
// end are, takes no press of its own.
func TestUndoClosePassesOverWhatIsBack(t *testing.T) {
	m, p, _ := undoCloseRig(t, "s1")
	killAndWait(t, m, p, "s1")
	kept := keptProject{fileRoot: fileRoot{Node: "n1", Path: "/w/web"}}
	signal.Update(m.Prefs, func(p prefs) prefs { p.Projects = []keptProject{kept}; return p })
	m.removeOwner(nil, []sessionGroup{{Roots: []fileRoot{kept.fileRoot}}})
	signal.Update(m.Prefs, func(p prefs) prefs { p.Projects = []keptProject{kept}; return p })
	pressUndoClose(p)
	probeUntil(t, p, "s1 back", func() bool { return m.layout.peekActiveTab() == "s1" })
	if got := signal.Peek(m.Prefs).Projects; len(got) != 1 {
		t.Fatalf("folders %v", got)
	}
}

// Only a session that came back keeps the shortcut from the terminal, which
// has the keyboard by then.
func TestUndoCloseOfAFolderLeavesTheTerminalItsKey(t *testing.T) {
	// No terminal yet: off macOS one with the keyboard keeps Ctrl+Z.
	m, p, _ := undoCloseRig(t)
	ev := ggui.KeyEvent{Kind: ggui.KeyPress, Key: ggui.KeyZ, Mods: ggwd.MustChord("cmd+z").Held()}
	kept := keptProject{fileRoot: fileRoot{Node: "n1", Path: "/w/web"}}
	remove := func() {
		signal.Update(m.Prefs, func(p prefs) prefs { p.Projects = []keptProject{kept}; return p })
		m.removeSection(sessionGroup{Roots: []fileRoot{kept.fileRoot}})
	}
	remove()
	pressUndoClose(p)
	if got := signal.Peek(m.Prefs).Projects; !slices.Equal(got, []keptProject{kept}) {
		t.Fatalf("folders %v", got)
	}
	if m.continuesUndoClose(ev) {
		t.Fatal("a folder that came back keeps the shortcut from the terminal")
	}
	attachFakeShellSession(t, m, "s1", "")
	m.showTab("s1")
	p.Frame()
	remove()
	killAndWait(t, m, p, "s1")
	pressUndoClose(p)
	if !m.continuesUndoClose(ev) {
		t.Fatal("a session that came back does not")
	}
	p.Advance(keyRepeatDelay / 2)
	p.Key("cmd+z")
	probeUntil(t, p, "the folder back", func() bool { return len(m.sessions.closed) == 0 })
	if !m.continuesUndoClose(ev) {
		t.Fatal("the folder's turn after the session's ended it")
	}
}

// A clone brought back joins the root its repository has by then.
func TestUndoOfAProjectJoinsItsRepositorysRoot(t *testing.T) {
	m, p, _ := undoCloseRig(t)
	a, b := fileRoot{Node: "n1", Path: "/r"}, fileRoot{Node: "n2", Path: "/r"}
	clones := func(at ...fileRoot) []project {
		return []project{{ID: "p", Roots: []projectRoot{{Remote: "h/o/r", Locations: at}}}}
	}
	signal.Set(m.Spaces, spaceList{Projects: clones(a, b)})
	m.ungroup(projectGroup(m.projectsNow()[0], nil))
	signal.Update(m.Spaces, func(l spaceList) spaceList { l.Projects = clones(a); return l })
	pressUndoClose(p)
	if got := m.projectsNow(); len(got) != 1 || len(got[0].Roots) != 1 || !slices.Equal(got[0].locations(), []fileRoot{a, b}) {
		t.Fatalf("came back as %+v", got)
	}
	if pl := placeIn(m.projectsNow(), "n3", "/new", "/new", "h/o/r"); pl.At != 0 || !pl.Join {
		t.Fatalf("a new clone goes to %+v", pl)
	}
}

// An owner's sessions that end after the window went to another daemon leave
// that one's folders alone.
func TestRemovedOwnerLeavesTheNextDaemonsFolders(t *testing.T) {
	m, p, _ := undoCloseRig(t, "s1")
	kept := keptProject{fileRoot: fileRoot{Node: "n1", Path: "/w/web"}}
	keep := func() { signal.Update(m.Prefs, func(p prefs) prefs { p.Projects = []keptProject{kept}; return p }) }
	keep()
	m.removeOwner([]string{"s1"}, []sessionGroup{{Roots: []fileRoot{kept.fileRoot}}})
	m.link.hangUp()
	keep()
	// The answer to the kill comes while these are drawn.
	for range 30 {
		p.Frame()
		time.Sleep(10 * time.Millisecond)
	}
	if got := signal.Peek(m.Prefs).Projects; !slices.Equal(got, []keptProject{kept}) {
		t.Fatalf("folders %v", got)
	}
}

// Taking off what the sidebar does not keep leaves nothing to undo.
func TestRemovingNothingIsNotUndone(t *testing.T) {
	m, _, _ := undoCloseRig(t)
	g := sessionGroup{Roots: folderRoot("/w/web").Locations}
	m.removeSection(g)
	m.removeOwner(nil, []sessionGroup{g})
	if m.takesUndoClose() {
		t.Fatal("the shortcut is taken for nothing")
	}
}

// Undoing ungroup or removeRoot on a project with two separate roots of the
// same repository keeps them as separate roots with their IDs and labels.
func TestUndoKeepsSeparateRootsOfSameRepository(t *testing.T) {
	r1 := projectRoot{ID: "h/o/r", Label: "main", Remote: "h/o/r", Locations: []fileRoot{{Node: "n1", Path: "/r"}}}
	r2 := projectRoot{ID: "h/o/r#2", Label: "fork", Remote: "h/o/r", Locations: []fileRoot{{Node: "n1", Path: "/r2"}}}

	for _, op := range []string{"ungroup", "removeRoot"} {
		t.Run(op, func(t *testing.T) {
			m, p, _ := undoCloseRig(t)
			signal.Set(m.Spaces, spaceList{Projects: []project{{ID: "p", NoJoin: true, Roots: []projectRoot{r1, r2}}}})
			g := projectGroup(m.projectsNow()[0], nil)
			if op == "ungroup" {
				m.ungroup(g)
			} else {
				m.removeRoot(g, 1)
			}
			pressUndoClose(p)
			got := m.projectsNow()
			if len(got) != 1 || len(got[0].Roots) != 2 {
				t.Fatalf("roots fused or missing: %+v", got)
			}
			if got[0].Roots[0].ID != "h/o/r" || got[0].Roots[0].Label != "main" ||
				got[0].Roots[1].ID != "h/o/r#2" || got[0].Roots[1].Label != "fork" {
				t.Fatalf("unexpected roots after undo: %+v", got[0].Roots)
			}
		})
	}
}

// Deleting a chat takes it off the list without asking, and the notice's Undo
// brings back that chat, not the one closed last. One at work is asked about.
func TestDeleteChatCanBeUndone(t *testing.T) {
	m, p, _ := undoCloseRig(t, "s1", "s2", "s3")
	signal.Set(m.Prefs, func() prefs { v := signal.Peek(m.Prefs); v.ConfirmKill = true; return v }())
	listed := func(id string) bool { _, ok := m.session(id); return ok }
	m.deleteChat("", "s1")
	c := m.sessions.closed[len(m.sessions.closed)-1]
	m.deleteChat("", "s2")
	probeUntil(t, p, "the chats to go", func() bool { return !listed("s1") && !listed("s2") })
	if title := signal.Peek(m.overlays.Confirmation).Title; title != "" {
		t.Fatalf("asked %q", title)
	}
	m.undoClosed(c)
	probeUntil(t, p, "s1 back", func() bool { return listed("s1") })
	m.undoClosed(c)
	if listed("s2") || len(m.sessions.closed) != 1 {
		t.Fatalf("s2 listed %v, %d to bring back", listed("s2"), len(m.sessions.closed))
	}

	m.editSession("s3", func(s *protocol.SessionInfo) { s.Agent, s.Status = "claude", protocol.AgentWorking })
	m.deleteChat("", "s3")
	if title := signal.Peek(m.overlays.Confirmation).Title; title != T("Kill this session?") || !listed("s3") {
		t.Fatalf("one at work: asked %q, listed %v", title, listed("s3"))
	}
}
