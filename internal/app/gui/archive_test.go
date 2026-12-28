package gui

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// overAgents is a point over the sidebar's agents.
var overAgents = ggui.Pt(150, 700)

// Two fingers up over the agents open the archive, and down over it or Escape
// put it away. Other scrolls do not, nor does one up while the search is out.
func TestSwipingUpOpensTheArchive(t *testing.T) {
	up := []ggui.Point{{Y: -20}, {Y: -30}, {Y: -40}}
	for name, c := range map[string]struct {
		at    ggui.Point
		steps []ggui.Point
		open  bool
	}{
		"up":             {overAgents, up, true},
		"short":          {overAgents, []ggui.Point{{Y: -10}, {Y: -20}}, false},
		"and back":       {overAgents, []ggui.Point{{Y: -40}, {Y: -40}, {Y: 60}}, false},
		"down":           {overAgents, []ggui.Point{{Y: 40}, {Y: 60}}, false},
		"across":         {overAgents, []ggui.Point{{X: 40, Y: -6}, {X: 60, Y: -20}, {X: 60, Y: -40}}, false},
		"over the pages": {ggui.Pt(150, 90), up, false},
	} {
		t.Run(name, func(t *testing.T) {
			m, w := searchProbe(t, 2, map[string]*chatLog{"a": {}})
			gesture(w, c.at, c.steps...)
			if got := signal.Peek(m.chatArchive.open); got != c.open {
				t.Fatalf("open %v", got)
			}
			if _, ok := w.Find(T("Close archive")); ok != c.open {
				t.Fatalf("shown %v", ok)
			}
			if signal.Peek(m.chatSearch.open) {
				t.Fatal("the search opened")
			}
			if !c.open {
				return
			}
			gesture(w, overAgents, ggui.Pt(0, 30), ggui.Pt(0, 60))
			if signal.Peek(m.chatArchive.open) {
				t.Fatal("two fingers down leave it open")
			}
			m.openArchive()
			w.Run(16*time.Millisecond, 40)
			w.Key("escape")
			w.Run(16*time.Millisecond, 40)
			if _, ok := w.Find(T("Close archive")); ok || signal.Peek(m.chatArchive.open) {
				t.Fatal("Escape leaves it open")
			}
		})
	}
	t.Run("the search takes its place", func(t *testing.T) {
		m, w := searchProbe(t, 2, nil)
		m.openArchive()
		w.Run(16*time.Millisecond, 40)
		m.openChatSearch()
		w.Run(16*time.Millisecond, 40)
		if signal.Peek(m.chatArchive.open) {
			t.Fatal("both are open")
		}
		gesture(w, overAgents, up...)
		if signal.Peek(m.chatArchive.open) || !signal.Peek(m.chatSearch.open) {
			t.Fatal("pulled up under the search")
		}
	})
}

// A long list of agents scrolls to its end before the archive is pulled up.
func TestTheArchiveIsPulledFromTheEndOfTheAgents(t *testing.T) {
	logs := map[string]*chatLog{}
	for _, id := range strings.Split("abcdefghijklmnopqrstuvwxyz", "") {
		logs[id] = &chatLog{}
	}
	m, w := searchProbe(t, 2, logs)
	scroll := m.chrome.agentScrolls[m.spacesNow().Space]
	if scroll.MaxOffset() < 200 {
		t.Fatalf("the agents scroll by %v only", scroll.MaxOffset())
	}
	up := []ggui.Point{{Y: -40}, {Y: -60}}
	gesture(w, overAgents, up...)
	if signal.Peek(m.chatArchive.open) || scroll.Offset() == 0 {
		t.Fatalf("open %v, scrolled by %v", signal.Peek(m.chatArchive.open), scroll.Offset())
	}
	scroll.JumpTo(scroll.MaxOffset())
	w.Run(16*time.Millisecond, 5)
	gesture(w, overAgents, up...)
	if !signal.Peek(m.chatArchive.open) {
		t.Fatal("not pulled up at the end")
	}
}

// The archive is as tall as what is in it, up to its share of the sidebar, and
// scrolls from there on. Two fingers down over the agents above it close it.
func TestTheArchiveFitsWhatIsInIt(t *testing.T) {
	logs := map[string]*chatLog{}
	ids := strings.Split("abcdefghijklmnopqrstuvwxyz", "")
	for _, id := range ids {
		logs[id] = &chatLog{}
	}
	m, w := searchProbe(t, 2, logs)
	top := func() float64 {
		t.Helper()
		w.Run(16*time.Millisecond, 40)
		n, ok := w.Find(T("Close archive"))
		if !ok {
			t.Fatal("the archive does not show")
		}
		return n.Rect.Origin.Y
	}
	m.openArchive()
	empty := top()
	m.setArchived(true, ids[:3], nil)
	three := top()
	m.setArchived(true, ids[:4], nil)
	four := top()
	m.setArchived(true, ids[:25], nil)
	most := top()
	m.setArchived(true, ids, nil)
	if row := three - four; empty <= three || row < 20 || row > 40 || most >= four || top() != most {
		t.Errorf("its heading is at %v empty, %v with 3 chats, %v with 4, %v with 25, %v with all", empty, three, four, most, top())
	}
	if m.chatArchive.scroll.MaxOffset() <= 0 {
		t.Error("a full archive does not scroll")
	}
	m.setArchived(false, ids, nil)
	if got := top(); got != empty {
		t.Errorf("emptied, its heading is at %v, not %v", got, empty)
	}
	m.setArchived(true, ids[2:], nil)
	m.setArchived(false, ids[4:], nil)
	at := ggui.Pt(150, top()-40)
	gesture(w, at, ggui.Pt(0, 30), ggui.Pt(0, 60))
	if signal.Peek(m.chatArchive.open) {
		t.Error("two fingers down over the agents leave it open")
	}
}

// A click on an archived chat offers to delete it, as any other.
func TestAnArchivedChatIsDeletedFromItsRow(t *testing.T) {
	m, w := searchProbe(t, 2, map[string]*chatLog{"a": {}, "b": {}})
	m.toggleArchived("a")
	m.openArchive()
	w.Run(16*time.Millisecond, 40)
	row, ok := w.Find("Chat a")
	if !ok {
		t.Fatal("the archive does not list it")
	}
	w.Click(row.Rect.Center())
	w.Run(16*time.Millisecond, 20)
	for _, item := range []string{"Move out of archive", "Rename…", "Delete chat"} {
		if _, ok := w.Find(T(item)); !ok {
			t.Errorf("its menu lacks %q", item)
		}
	}
	del, _ := w.Find(T("Delete chat"))
	w.Click(del.Rect.Center())
	w.Run(16*time.Millisecond, 5)
	if m.sessions.killing["a"] == nil && signal.Peek(m.overlays.Confirmation).Action != T("Delete chat") {
		t.Fatal("nothing is deleted, nor asked")
	}
}

// chatsArchived are the chats the archive lists, by space.
func chatsArchived(m *model) map[int][]string {
	out := map[int][]string{}
	for _, sp := range signal.Untrack(m.archivedSpaces) {
		for _, r := range sp.Rows {
			if r.Chat != nil {
				out[sp.Space] = append(out[sp.Space], r.Chat.GetId())
			}
		}
	}
	return out
}

// wantSidebar fails unless the sidebar's sections of space i, as it shows
// them, list want. listedIn tells only where chats are, archived or not.
func wantSidebar(t *testing.T, when string, m *model, i int, want ...string) {
	t.Helper()
	var got []string
	for _, g := range signal.Untrack(func() []sessionGroup { return m.spaceSections(newSidebarState(m), i) }) {
		got = append(got, sessionIDs(g.Sessions)...)
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("%s: %s lists %v, want %v", when, m.spacesNow().spaceName(i), got, want)
	}
}

// An archived chat leaves the sidebar and its tab closes, with the session
// left running; it is archived in its own space, and comes back there.
func TestArchivingAChat(t *testing.T) {
	m := hubAndGame(t, "one", "two", "three")
	m.keepFor(t, "game", "two")
	m.showTab("one")
	m.toggleArchived("one")
	m.toggleArchived("two")
	wantSidebar(t, "archived", m, 1, "three")
	wantSidebar(t, "archived", m, 2)
	if m.layout.hasTab("one") {
		t.Error("its tab is still open")
	}
	if _, ok := m.session("one"); !ok || m.sessions.killing["one"] != nil {
		t.Error("its session ended")
	}
	if got := chatsArchived(m); !slices.Equal(got[1], []string{"one"}) || !slices.Equal(got[2], []string{"two"}) {
		t.Errorf("the archive has %v", got)
	}
	if m.showsAgentRow("", "one") {
		t.Error("it would be renamed in a row that is not there")
	}
	m.unarchiveChat("one")
	wantSidebar(t, "taken out", m, 1, "one", "three")
	if m.layout.peekActiveTab() != "one" {
		t.Errorf("shows %q", m.layout.peekActiveTab())
	}
}

// Undo, or the undo shortcut, takes a chat just archived out again, once.
func TestUndoArchiving(t *testing.T) {
	m := hubAndGame(t, "one")
	m.showTab("one")
	m.toggleArchived("one")
	m.reopenClosedSession()
	wantSidebar(t, "undone", m, 1, "one")
	if m.archived("one") || m.layout.peekActiveTab() != "one" {
		t.Errorf("archived %v, shows %q", m.archived("one"), m.layout.peekActiveTab())
	}
}

// Picking a project does not open a chat of it that is archived.
func TestPickingAProjectLeavesArchivedChats(t *testing.T) {
	m := hubAndGame(t, "one")
	key := groupIn(t, m, 1).Key
	m.toggleArchived("one")
	m.setScope(scopeKey{Section: key})
	if got := m.layout.peekActiveTab(); got == "one" {
		t.Fatal("it opened the archived chat")
	}
}

// A project archived leaves the sidebar with its chats and comes back with
// them; a chat started in it, or taken out alone, shows it again.
func TestArchivingAProject(t *testing.T) {
	in := func(id, dir string) *protocol.SessionInfo {
		return &protocol.SessionInfo{Id: id, Name: id, NodeId: "local", Agent: "claude", Project: dir, State: protocol.StateRunning}
	}
	m := noProjectModel(t)
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{in("a1", "/w/a"), in("a2", "/w/a"), in("b", "/w/b"), in("s1", "/w/s1"), in("s2", "/w/s2")})
	m.keepProjects(m.sessions.peekList())
	root := func(path string) projectRoot {
		return projectRoot{ID: path, Locations: []fileRoot{{Node: "local", Path: path}}}
	}
	signal.Set(m.Spaces, spaceList{Projects: []project{{ID: "p", Name: "P", Roots: []projectRoot{root("/w/s1"), root("/w/s2")}}}})
	st := newSidebarState(m)
	group := func(path string) (sessionGroup, bool) {
		key := sessionScope(m.projectsNow(), in("", path)).Section
		groups := signal.Untrack(func() []sessionGroup { return m.spaceSections(st, 0) })
		i := slices.IndexFunc(groups, func(g sessionGroup) bool { return g.Key == key })
		if i < 0 {
			return sessionGroup{}, false
		}
		return groups[i], true
	}
	archive := func(g sessionGroup, k scopeKey) {
		var ids []string
		for _, s := range g.Sessions {
			if k.holds(sessionScope(m.projectsNow(), s)) {
				ids = append(ids, s.GetId())
			}
		}
		m.archive("it", ids, []scopeKey{k})
	}

	a, _ := group("/w/a")
	k := scopeKey{Section: a.Key}
	archive(a, k)
	if _, ok := group("/w/a"); ok {
		t.Fatal("the project still shows")
	}
	if _, ok := group("/w/b"); !ok {
		t.Fatal("another project left too")
	}
	rows := signal.Untrack(m.archivedSpaces)[0].Rows
	if len(rows) != 3 || rows[0].Key != k || rows[0].Chat != nil || !rows[1].Under || !rows[2].Under {
		t.Fatalf("the archive has %+v", rows)
	}

	was := m.sessions.peekList()
	signal.Set(m.sessions.Sessions, append(slices.Clone(was), in("new", "/w/a")))
	if g, ok := group("/w/a"); !ok || !slices.Equal(sessionIDs(g.Sessions), []string{"new"}) || g.Elsewhere != 2 {
		t.Fatalf("with a new chat in it, shows %v: %+v", ok, g)
	}
	signal.Set(m.sessions.Sessions, was)

	m.unarchiveChat("a1")
	if g, ok := group("/w/a"); !ok || !slices.Equal(sessionIDs(g.Sessions), []string{"a1"}) {
		t.Fatalf("with a chat taken out, shows %v: %+v", ok, g)
	}
	if got := chatsArchived(m)[0]; !slices.Equal(got, []string{"a2"}) {
		t.Fatalf("the archive still has %q", got)
	}

	p, _ := group("/w/s1")
	archive(p, scopeKey{Section: "p", Root: rootKey(p.Def.Roots[0])})
	p, _ = group("/w/s1")
	drawn := func() string {
		w := ggui.ProbeBuilder(func() ggui.Widget { return projectsPanel(m, st, 0) }, ggui.Sz(320, 700))
		defer w.Close()
		w.Frame()
		return w.Semantics().String()
	}
	if got := drawn(); strings.Contains(got, "s1") || !strings.Contains(got, "s2") {
		t.Fatalf("the sidebar has the folder archived, or lacks the other:\n%s", got)
	}
	m.togglePinScope(scopeKey{Section: "p", Root: rootKey(p.Def.Roots[0])})
	if got := drawn(); strings.Contains(got, "s1") {
		t.Fatalf("the folder shows among the pins:\n%s", got)
	}
	if got := signal.Untrack(func() []int { return m.shownRoots(p, "") }); !slices.Equal(got, []int{1}) {
		t.Fatalf("shows the folders %v", got)
	}
	if got := sessionIDs(p.Sessions); !slices.Equal(got, []string{"s2"}) {
		t.Fatalf("lists %q", got)
	}
}

// A daemon that would drop the archive is not given one.
func TestAnOlderDaemonArchivesNothing(t *testing.T) {
	m := hubAndGame(t, "one")
	conn := func(rev int64) {
		signal.Set(m.sessions.Conn, connState{OK: true, Self: &protocol.Node{Id: "local", Revision: rev}})
	}
	conn(protocol.RevisionArchive - 1)
	m.toggleArchived("one")
	if m.archived("one") {
		t.Fatal("archived with a daemon that drops it")
	}
	conn(protocol.RevisionArchive)
	m.toggleArchived("one")
	if !m.archived("one") {
		t.Fatal("not archived with one that keeps it")
	}
}

// A folder archived, one the sidebar groups itself or one of a project's,
// is still archived once the daemon has it, in that window and the next.
func TestArchivedFoldersComeBackFromTheDaemon(t *testing.T) {
	d := newFakeDaemon("a", true)
	m, p := windowOn(t, d)
	sessions := []*protocol.SessionInfo{
		{Id: "a", NodeId: "local", Agent: "claude", Project: "/w/a", State: protocol.StateRunning},
		{Id: "s1", NodeId: "local", Agent: "claude", Project: "/w/s1", State: protocol.StateRunning},
	}
	root := func(path string) projectRoot { return projectRoot{Locations: []fileRoot{{Node: "local", Path: path}}} }
	signal.Set(m.Spaces, spaceList{Projects: []project{{ID: "p", Name: "P", Roots: []projectRoot{root("/w/s1"), root("/w/s2")}}}})
	signal.Set(m.sessions.Sessions, sessions)
	want := []scopeKey{{Section: dirKey("local", "/w/a")}, {Section: "p", Root: rootKey(root("/w/s1"))}}
	m.archive("a", []string{"a"}, want[:1])
	m.archive("s1", []string{"s1"}, want[1:])
	p.Frame()
	m.saveWorkspace()
	p.Frame()

	next, _ := windowOn(t, d)
	signal.Set(next.sessions.Sessions, sessions)
	for name, w := range map[string]*model{"window": m, "next window": next} {
		if got := signal.Peek(w.Spaces).ArchivedProjects; !slices.Equal(got, want) {
			t.Errorf("the %s has archived %q, want %q", name, got, want)
		}
		wantSidebar(t, name, w, 0)
		var rows []scopeKey
		for _, sp := range signal.Untrack(w.archivedSpaces) {
			for _, r := range sp.Rows {
				if r.Chat == nil {
					rows = append(rows, r.Key)
				}
			}
		}
		if len(rows) != 2 || !slices.Contains(rows, want[0]) || !slices.Contains(rows, want[1]) {
			t.Errorf("the archive of the %s lists the folders %q", name, rows)
		}
	}
}

// A chat taken out of the archive opens in its own space, and the project it
// is in comes back only where the project is.
func TestTakingAChatOutGoesToItsSpace(t *testing.T) {
	m := hubAndGame(t, "one", "two")
	m.keepFor(t, "game", "two")
	home := scopeKey{Section: homeSection}
	m.archive("it", []string{"one"}, []scopeKey{home})
	m.toggleArchived("two")
	m.unarchiveChat("two")
	if got := m.spacesNow().Space; got != 2 {
		t.Errorf("shows space %d", got)
	}
	if m.layout.peekActiveTab() != "two" {
		t.Errorf("shows %q", m.layout.peekActiveTab())
	}
	if !slices.Contains(signal.Peek(m.Spaces).ArchivedProjects, home) {
		t.Error("the project came back in its own space")
	}
	m.setSpace(1)
	m.toggleArchived("two")
	m.reopenClosedSession()
	if m.archived("two") {
		t.Error("not undone")
	}
	m.unarchiveChat("one")
	if m.spacesNow().Space != 1 || len(signal.Peek(m.Spaces).ArchivedProjects) != 0 {
		t.Errorf("shows space %d, with %v archived", m.spacesNow().Space, signal.Peek(m.Spaces).ArchivedProjects)
	}
}

// Undoing after the chat is gone opens no tab for it.
func TestUndoArchivingAChatSinceGone(t *testing.T) {
	m := hubAndGame(t, "one")
	m.showTab("one")
	m.toggleArchived("one")
	signal.Set(m.sessions.Sessions, nil)
	m.reopenClosedSession()
	if m.layout.hasTab("one") {
		t.Error("a tab for no session")
	}
}

// Files attached and not sent stay with a chat archived, and only then.
func TestAnArchivedChatKeepsItsFiles(t *testing.T) {
	m := hubAndGame(t, "one", "two")
	for _, id := range []string{"one", "two"} {
		m.showTab(id)
		signal.Set(m.sessions.ensureChat(id).attached, []string{"/tmp/" + id + ".png"})
	}
	m.toggleArchived("one")
	m.closeTab("two")
	m.forgetClosedTabs()
	if got := m.sessions.attachedFiles(); !slices.Equal(got, []string{"/tmp/one.png"}) {
		t.Fatalf("keeps %q", got)
	}
	m.setArchived(false, []string{"one"}, nil)
	m.setSpace(2) // whose tabs are others, before the chat has one again
	m.setSpace(1)
	m.showTab("one")
	if got := signal.Peek(m.sessions.ensureChat("one").attached); !slices.Equal(got, []string{"/tmp/one.png"}) {
		t.Errorf("back with %q", got)
	}
	signal.Set(m.sessions.Sessions, nil)
	m.closeTab("one")
	m.forgetClosedTabs()
	if got := m.sessions.attachedFiles(); len(got) != 0 {
		t.Errorf("keeps %q of a chat deleted", got)
	}
}

// twoFolders is a window with a project "p" of the folders /w/a and /w/b, and
// a chat in each.
func twoFolders(t *testing.T) (m *model, a, b scopeKey) {
	m = noProjectModel(t)
	var roots []projectRoot
	var list []*protocol.SessionInfo
	for _, id := range []string{"a", "b"} {
		roots = append(roots, projectRoot{ID: id, Locations: []fileRoot{{Node: "local", Path: "/w/" + id}}})
		list = append(list, &protocol.SessionInfo{Id: id, Name: id, NodeId: "local", Agent: "claude", Project: "/w/" + id, State: protocol.StateRunning})
	}
	signal.Set(m.sessions.Sessions, list)
	signal.Set(m.Spaces, spaceList{Projects: []project{{ID: "p", Name: "P", Roots: roots}}})
	return m, scopeKey{Section: "p", Root: rootKey(roots[0])}, scopeKey{Section: "p", Root: rootKey(roots[1])}
}

// Archiving the folder picked shows the agents of the rest of its project,
// whose tabs are the ones to show from then on.
func TestArchivingTheFolderPicked(t *testing.T) {
	m, a, b := twoFolders(t)
	m.setScope(a)
	sw := m.openSpaceWindow(allSpaceID)
	m.spaceWindowSetScope(sw, a)
	m.archive("a", []string{"a"}, []scopeKey{a})
	st := newSidebarState(m)
	l := signal.Untrack(func() agentList { return m.listAgents(st, 0, agentView{Group: agentGroupFolder, Sort: agentSortName}) })
	if got := l.ids(); !slices.Equal(got, []string{"b"}) || l.scope != (scopeKey{Section: "p"}) {
		t.Errorf("lists %q of %+v", got, l.scope)
	}
	space := m.spacesNow().spaceID(0)
	if got := m.folderShown(space, scopeKey{Section: "p"}); got != b {
		t.Errorf("shows the tabs of %+v", got)
	}
	if node, dir := m.groupLocation(*l.section); node != "local" || dir != "/w/b" {
		t.Errorf("a new chat starts in %q on %q", dir, node)
	}
	if got := signal.Untrack(func() agentList { return m.spaceWindowAgents(st, sw, 0) }); got.scope != (scopeKey{Section: "p"}) || !slices.Equal(got.ids(), []string{"b"}) {
		t.Errorf("a Space window lists %q of %+v", got.ids(), got.scope)
	}
	if got := signal.Untrack(func() fileRoot { return m.filesRootIn(sw) }); got.Path != "/w/b" {
		t.Errorf("a Space window shows the files of %q", got.Path)
	}
	if f := signal.Peek(m.openNew("", "").Form); f.NodeID != "local" || f.Project != "/w/b" {
		t.Errorf("openNew starts a chat in %q on %q", f.Project, f.NodeID)
	}
}

// A folder another window archives is let go of here too, and a file of it
// still open does not have it picked again.
func TestAFolderPickedIsArchivedInAnotherWindow(t *testing.T) {
	d := newFakeDaemon("a", true)
	here, p := windowOn(t, d)
	there, q := windowOn(t, d)
	_, a, _ := twoFolders(t)
	from, _, _ := twoFolders(t)
	for _, m := range []*model{here, there} {
		signal.Set(m.sessions.Sessions, from.sessions.peekList())
	}
	signal.Set(here.Spaces, signal.Peek(from.Spaces))
	here.saveWorkspace()
	p.Frame()
	there.takeWorkspace(d.get())
	q.Frame()
	there.setScope(a)
	sw := there.openSpaceWindow(allSpaceID)
	there.spaceWindowSetScope(sw, a)
	here.archive("a", []string{"a"}, []scopeKey{a})
	here.saveWorkspace()
	p.Frame()
	there.takeWorkspace(d.get())
	whole := scopeKey{Section: "p"}
	if got := there.chrome.peekScope().scopeKey; got != whole {
		t.Errorf("picked is %+v", got)
	}
	if got := signal.Peek(sw.scope); got != whole {
		t.Errorf("picked in the Space window is %+v", got)
	}
	unsent, _ := there.newLaunch(newSession{Agent: "claude", NodeID: "local", Project: "/w/a"})
	there.syncScopeToTab(unsent, true)
	there.syncSpaceWindowScope(sw, unsent)
	if got := there.chrome.peekScope().scopeKey; got != whole || signal.Peek(sw.scope) != whole {
		t.Errorf("with a tab of the folder, picked are %+v and %+v", got, signal.Peek(sw.scope))
	}
	if f := signal.Peek(there.openNew("", "").Form); f.Project != "/w/b" {
		t.Errorf("a new chat starts in %q", f.Project)
	}
}

// A folder archived before its project is in the archive by itself once the
// project is back.
func TestAFolderArchivedOutlastsItsProject(t *testing.T) {
	m, a, _ := twoFolders(t)
	m.archive("a", []string{"a"}, []scopeKey{a})
	m.archive("P", []string{"b"}, []scopeKey{{Section: "p"}})
	keys := func() (out []scopeKey) {
		for _, sp := range signal.Untrack(m.archivedSpaces) {
			for _, r := range sp.Rows {
				if r.Chat == nil {
					out = append(out, r.Key)
				}
			}
		}
		return out
	}
	if got := keys(); !slices.Equal(got, []scopeKey{{Section: "p"}}) {
		t.Fatalf("the archive has %+v", got)
	}
	m.setArchived(false, []string{"b"}, nil)
	if got := keys(); !slices.Equal(got, []scopeKey{a}) {
		t.Fatalf("with a chat in the project, the archive has %+v", got)
	}
}

// A chat archived in one window keeps the files attached to it in another,
// whose tab of it closes as the archive comes in.
func TestAnotherWindowsFilesStayWithAnArchivedChat(t *testing.T) {
	d := newFakeDaemon("a", true)
	here, p := windowOn(t, d)
	there, q := windowOn(t, d)
	for _, m := range []*model{here, there} {
		signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "one", NodeId: "local", Agent: "claude", Project: "/w/a", State: protocol.StateRunning}})
	}
	here.showTab("one")
	here.saveWorkspace()
	p.Frame()
	there.takeWorkspace(d.get())
	q.Frame()
	if !slices.Contains(there.allTabs(), "one") {
		t.Fatal("the other window has no tab of it")
	}
	signal.Set(there.sessions.ensureChat("one").attached, []string{"/tmp/one.png"})
	here.toggleArchived("one")
	here.saveWorkspace()
	p.Frame()
	there.takeWorkspace(d.get())
	q.Frame()
	if slices.Contains(there.allTabs(), "one") || !there.archived("one") {
		t.Fatal("the other window did not take the archive")
	}
	if got := there.sessions.attachedFiles(); !slices.Equal(got, []string{"/tmp/one.png"}) {
		t.Errorf("the other window keeps %q", got)
	}
}

// With one folder of a project archived and the other known by its repository
// alone, a new chat still has somewhere to start.
func TestNewChatBesideAnArchivedFolderInNoPlace(t *testing.T) {
	m := noProjectModel(t)
	at := fileRoot{Node: "local", Path: "/w/a"}
	p := project{ID: "p", Name: "P", Roots: []projectRoot{{ID: "a", Locations: []fileRoot{at}}, {ID: "b", Remote: "github.com/me/b"}}}
	signal.Set(m.Spaces, spaceList{Projects: []project{p}, ArchivedProjects: []scopeKey{{Section: "p", Root: rootKey(p.Roots[0])}}})
	g := projectGroup(p, nil)
	if got := signal.Untrack(func() []int { return m.shownRoots(g, "") }); !slices.Equal(got, []int{1}) {
		t.Fatalf("shows the folders %v", got)
	}
	if node, dir := m.groupLocation(g); node != at.Node || dir != at.Path {
		t.Errorf("a new chat starts in %q on %q", dir, node)
	}
}

// Nor does picking it in a Space window.
func TestPickingAProjectInASpaceWindowLeavesArchivedChats(t *testing.T) {
	m := hubAndGame(t, "one", "two")
	m.toggleArchived("one")
	sw := m.openSpaceWindow("hub")
	m.spaceWindowActivateScopedSession(sw, scopeKey{Section: homeSection})
	if got := m.peekSpaceWindowActiveTab(sw); got != "two" {
		t.Errorf("shows %q", got)
	}
}

// Of a project of several folders, picking it shows one with a chat that is
// not archived.
func TestPickingAProjectPassesOverAFolderOfArchivedChats(t *testing.T) {
	m, _, _ := twoFolders(t)
	m.toggleArchived("a")
	m.setScope(scopeKey{Section: "p"})
	if got := m.layout.peekActiveTab(); got != "b" {
		t.Errorf("shows %q", got)
	}
}

// The shortcut archives the chat a Space window or a detached pane shows.
func TestArchiveShortcutInASecondaryWindow(t *testing.T) {
	m := hubAndGame(t, "one", "two")
	sw := m.openSpaceWindow("hub")
	m.spaceWindowSelectSession(sw, "one")
	key := sw.peekLayoutKey()
	press := func(owner string, sw *spaceWindowState) {
		t.Helper()
		w := ggui.ProbeBuilder(func() ggui.Widget {
			m.bindWindowShortcuts(ggui.CurrentHost(), owner, sw, func() (string, string) {
				return key, m.peekLayoutForKey(key).groups()[0].Active
			})
			return widget.EmptyBox()
		}, ggui.Sz(960, 640))
		defer w.Close()
		w.Frame()
		w.Key("cmd+shift+e")
		w.Frame()
	}
	press(sw.spaceID, sw)
	if !m.archived("one") || m.archived("two") {
		t.Fatalf("a Space window archived %v", signal.Peek(m.Spaces).Archived)
	}
	m.spaceWindowSelectSession(sw, "two")
	press(paneWindowOwner(paneRef{Key: key, GroupID: m.peekLayoutForKey(key).groups()[0].ID}), nil)
	if !m.archived("two") {
		t.Fatalf("a detached pane archived %v", signal.Peek(m.Spaces).Archived)
	}
}

// Undoing brings back every tab that archiving closed, where it was, in the
// layouts not shown too, and none of a chat gone since.
func TestUndoArchivingBringsBackItsTabs(t *testing.T) {
	m := hubAndGame(t, "one", "two", "three", "gone")
	for _, id := range []string{"one", "gone", "two", "three"} {
		m.selectSession(id)
	}
	here, other := m.ws.layoutKey, layoutKey("third", projectContext(homeSection))
	m.activateTabInKey(other, 1, "three")
	m.activateTabInKey(other, 1, "one")
	tabs := func(key string) []string { return m.peekLayoutForKey(key).groups()[0].Tabs }
	want, wantOther := []string{"one", "two", "three"}, slices.Clone(tabs(other))
	if len(tabs(here)) != 4 || len(wantOther) != 2 {
		t.Fatalf("open at first: %v and %v", tabs(here), wantOther)
	}
	m.archive("it", []string{"one", "two", "gone"}, nil)
	if got := append(slices.Clone(tabs(here)), tabs(other)...); !slices.Equal(got, []string{"three", "three"}) {
		t.Fatalf("archived, open are %v", got)
	}
	signal.Set(m.sessions.Sessions, slices.DeleteFunc(slices.Clone(m.sessions.peekList()), func(s *protocol.SessionInfo) bool { return s.GetId() == "gone" }))
	m.reopenClosedSession()
	if got := tabs(here); !slices.Equal(got, want) || m.layout.peekActiveTab() != "three" {
		t.Errorf("undone, open are %v, want %v, and %q shows", got, want, m.layout.peekActiveTab())
	}
	if g := m.peekLayoutForKey(other).groups()[0]; !slices.Equal(g.Tabs, wantOther) || g.Active != "one" {
		t.Errorf("in the other space %v, want %v, and %q shows", g.Tabs, wantOther, g.Active)
	}
}

// With the project picked archived, its folder is not where a new chat starts,
// and the chats not sent yet of the others are listed with their agents.
func TestArchivingTheProjectPicked(t *testing.T) {
	m := noProjectModel(t)
	in := func(id, dir string) *protocol.SessionInfo {
		return &protocol.SessionInfo{Id: id, NodeId: "local", Agent: "claude", Project: dir, State: protocol.StateRunning}
	}
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{in("a", "/w/a"), in("b", "/w/b")})
	a, b := scopeKey{Section: dirKey("local", "/w/a")}, scopeKey{Section: dirKey("local", "/w/b")}
	m.setScope(b)
	unsent, _ := m.newLaunch(newSession{Agent: "claude", NodeID: "local", Project: "/w/b"})
	m.setScope(a)
	launches := func() []string { return signal.Untrack(func() []string { return m.spaceLaunches(0, "") }) }
	if _, dir, _ := m.scopeLocation(); dir != "/w/a" || len(launches()) != 0 {
		t.Fatalf("picked, a new chat starts in %q, and %v are listed", dir, launches())
	}
	sw := m.openSpaceWindow(allSpaceID)
	m.spaceWindowSetScope(sw, a)
	m.archive("a", []string{"a"}, []scopeKey{a})
	if _, dir, ok := m.scopeLocation(); ok {
		t.Errorf("a new chat starts in %q", dir)
	}
	if got := launches(); !slices.Equal(got, []string{unsent}) {
		t.Errorf("the new sessions listed are %v", got)
	}
	if got := signal.Untrack(func() []string { return m.spaceWindowLaunches(sw) }); !slices.Equal(got, []string{unsent}) {
		t.Errorf("a Space window lists the new sessions %v", got)
	}
	if f := signal.Peek(m.openNew("", "").Form); f.Project == "/w/a" {
		t.Error("openNew starts a chat in the project archived")
	}
}

// Adding a folder that is archived, by itself or in a project, shows it again.
func TestAddingAnArchivedFolder(t *testing.T) {
	m, _, _ := twoFolders(t)
	st := newSidebarState(m)
	shown := func(key string) []int {
		groups := signal.Untrack(func() []sessionGroup { return m.spaceSections(st, 0) })
		i := slices.IndexFunc(groups, func(g sessionGroup) bool { return g.Key == key })
		if i < 0 {
			return nil
		}
		if groups[i].Def == nil {
			return []int{0}
		}
		return signal.Untrack(func() []int { return m.shownRoots(groups[i], "") })
	}
	alone := dirKey("local", "/w/c")
	m.keepProjectFolder("local", "/w/c", "")
	m.archive("c", nil, []scopeKey{{Section: alone}})
	m.archive("P", []string{"a", "b"}, []scopeKey{{Section: "p"}, {Section: "p", Root: rootKey(m.projectsNow()[0].Roots[0])}})
	if shown(alone) != nil || shown("p") != nil {
		t.Fatal("still there once archived")
	}
	m.keepProjectFolder("local", "/w/c", "")
	m.keepProjectFolder("local", "/w/a", "")
	if shown(alone) == nil {
		t.Error("the folder does not show")
	}
	if got := shown("p"); !slices.Equal(got, []int{0, 1}) {
		t.Errorf("of its project show the folders %v", got)
	}
}

// A project once archived, back for a chat started in it since, does not have
// the one it is merged into archived.
func TestMergingAProjectOnceArchived(t *testing.T) {
	m := noProjectModel(t)
	in := func(id, dir string) *protocol.SessionInfo {
		return &protocol.SessionInfo{Id: id, NodeId: "local", Agent: "claude", Project: dir, State: protocol.StateRunning}
	}
	def := func(id, path string) project {
		return project{ID: id, Name: id, Roots: []projectRoot{{ID: path, Locations: []fileRoot{{Node: "local", Path: path}}}}}
	}
	signal.Set(m.Spaces, spaceList{Projects: []project{def("A", "/w/a"), def("B", "/w/b")}})
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{in("a", "/w/a"), in("b", "/w/b"), in("new", "/w/a")})
	m.archive("A", []string{"a"}, []scopeKey{{Section: "A"}})
	sections := func() []sessionGroup {
		return signal.Untrack(func() []sessionGroup { return m.spaceSections(newSidebarState(m), 0) })
	}
	groups := sections()
	if len(groups) != 2 || groups[0].Key != "A" {
		t.Fatalf("at first %d projects show", len(groups))
	}
	m.mergeProjects(groups[0], groups[1])
	m.toggleArchived("new")
	m.toggleArchived("b")
	if len(sections()) != 1 {
		t.Errorf("B left with its chats: archived are %q", signal.Peek(m.Spaces).ArchivedProjects)
	}
}

// A folder archived stays so as its repository, which keys it, gets known, and
// as it leaves its project.
func TestAnArchivedFolderFollowsItsKey(t *testing.T) {
	m, a, _ := twoFolders(t)
	m.archive("a", []string{"a"}, []scopeKey{a})
	st := newSidebarState(m)
	sections := func() []sessionGroup {
		return signal.Untrack(func() []sessionGroup { return m.spaceSections(st, 0) })
	}
	shown := func() []int { return signal.Untrack(func() []int { return m.shownRoots(sections()[0], "") }) }
	if got := shown(); !slices.Equal(got, []int{1}) {
		t.Fatalf("archived, the folders %v show", got)
	}
	list := slices.Clone(m.sessions.peekList())
	list[0] = &protocol.SessionInfo{Id: "a", NodeId: "local", Agent: "claude", Project: "/w/a", Remote: "github.com/me/a", State: protocol.StateRunning}
	signal.Set(m.sessions.Sessions, list)
	m.joinClones(list)
	if got := rootKey(m.projectsNow()[0].Roots[0]); got == a.Root {
		t.Fatalf("its key is still %q", got)
	}
	if got := shown(); !slices.Equal(got, []int{1}) {
		t.Errorf("its repository known, the folders %v show", got)
	}
	m.removeRoot(sections()[0], 0)
	if got := sections(); len(got) != 1 || got[0].Key != "p" {
		t.Errorf("out of its project it shows: %d sections", len(got))
	}
}

// An archived chat resumed while no window was open gets no tab as one starts.
func TestAWindowStartedOpensNoArchivedChat(t *testing.T) {
	d := newFakeDaemon("a", true)
	m, p := windowOn(t, d)
	chat := func(id string, started time.Time) *protocol.SessionInfo {
		return &protocol.SessionInfo{Id: id, NodeId: "local", Agent: "claude", Project: "/w/a", State: protocol.StateRunning, StartedAt: protocol.Time(started)}
	}
	before := time.UnixMilli(d.phys).Add(-time.Hour)
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{chat("put away", before), chat("closed", before)})
	m.selectSession("put away")
	m.selectSession("closed")
	m.saveWorkspace()
	p.Frame()
	m.toggleArchived("put away")
	m.closeTab("closed")
	m.saveWorkspace()
	p.Frame()

	next, q := windowOn(t, d)
	since := time.UnixMilli(d.phys).Add(time.Minute)
	sessions := []*protocol.SessionInfo{chat("put away", since), chat("closed", since)}
	signal.Set(next.sessions.Sessions, sessions)
	next.takeWorkspace(d.get())
	q.Frame()
	next.adoptExternalSessions(sessions, map[string]bool{"local": true})
	if got := next.allTabs(); !next.archived("put away") || !slices.Equal(got, []string{"closed"}) {
		t.Errorf("opened %v", got)
	}
}

// A project taken out leaves a folder of it archived before in the archive, but
// not one that a chat had brought back by the time the project went.
func TestTakingAProjectOutLeavesItsFolderArchived(t *testing.T) {
	for _, back := range []bool{false, true} {
		m, a, _ := twoFolders(t)
		m.archive("a", []string{"a"}, []scopeKey{a})
		ids, want := []string{"b"}, []string{"a"}
		if back {
			m.setArchived(false, []string{"a"}, nil)
			ids, want = []string{"a", "b"}, nil
		}
		m.archive("P", ids, []scopeKey{{Section: "p"}})
		rows := signal.Untrack(m.archivedSpaces)[0].Rows
		if len(rows) != 3 || rows[0].Chat != nil {
			t.Fatalf("the archive has %+v", rows)
		}
		m.setArchived(false, rows[0].Chats, []scopeKey{rows[0].Key})
		if got := signal.Peek(m.Spaces).Archived; !slices.Equal(got, want) {
			t.Errorf("brought back %v: still archived are %v, want %v", back, got, want)
		}
	}
}

// Out of the archive and in a tab again, a chat closes as any does.
func TestAChatOutOfTheArchiveCloses(t *testing.T) {
	for _, byAnother := range []bool{false, true} {
		m := hubAndGame(t, "one", "two")
		m.showTab("one")
		m.showTab("two")
		signal.Set(m.sessions.ensureChat("one").attached, []string{"/tmp/one.png"})
		m.toggleArchived("one")
		m.unarchiveChat("one")
		if got := m.sessions.attachedFiles(); len(got) != 1 || !slices.Contains(m.allTabs(), "one") {
			t.Fatalf("back with %q", got)
		}
		if byAnother {
			m.forgetClosedTabs() // as a layout comes in
			m.editLayout(func(root *layoutNode) int { root.remove("one"); return 0 })
			m.forgetClosedTabs()
		} else {
			m.closeTab("one")
		}
		if got := m.sessions.attachedFiles(); len(got) != 0 {
			t.Errorf("closed by another window %v, it keeps %q", byAnother, got)
		}
	}
}

// A project archived earlier shows for a chat started in it since. Picked, it
// stays so while that chat is not known, as at a start or with its node away,
// whatever else is archived then, and with a new session's tab shown too.
func TestAPickStaysWhileItsChatsAreNotKnown(t *testing.T) {
	m, a, _ := twoFolders(t)
	k := scopeKey{Section: dirKey("local", "/w/c")}
	m.keepProjectFolder("local", "/w/c", "")
	c := &protocol.SessionInfo{Id: "c", NodeId: "local", Agent: "claude", Project: "/w/c", State: protocol.StateRunning}
	known := append(slices.Clone(m.sessions.peekList()), c)
	m.archive("c", nil, []scopeKey{k})
	signal.Set(m.sessions.Sessions, known)
	m.setScope(k)
	sw := m.openSpaceWindow(allSpaceID)
	m.spaceWindowSetScope(sw, k)
	check := func(when string, want scopeKey) {
		t.Helper()
		if got := m.chrome.peekScope().scopeKey; got != want {
			t.Errorf("%s, picked is %+v", when, got)
		}
		if got := signal.Peek(sw.scope); got != want {
			t.Errorf("%s, picked in the Space window is %+v", when, got)
		}
		if got := m.chrome.lastScopes[allSpaceID]; got != want {
			t.Errorf("%s, written down is %+v", when, got)
		}
	}
	signal.Set(m.sessions.Sessions, nil)
	check("with no chat known", k)
	unsent, _ := m.newLaunch(newSession{Agent: "claude", NodeID: "local", Project: "/w/c"})
	m.syncScopeToTab(unsent, true)
	m.syncSpaceWindowScope(sw, unsent)
	check("with a tab of it", k)
	m.archive("a", nil, []scopeKey{a})
	check("with another folder archived", k)
	signal.Set(m.sessions.Sessions, known)
	check("known again", k)
	m.archive("c", []string{"c"}, []scopeKey{k})
	check("archived again", scopeKey{})
}

// So it is as the window starts: its chats come after its workspace.
func TestAPickStaysAsTheWindowStarts(t *testing.T) {
	d := newFakeDaemon("a", true)
	m, p := windowOn(t, d)
	k := scopeKey{Section: dirKey("local", "/w/c")}
	m.keepProjectFolder("local", "/w/c", "")
	kept := signal.Peek(m.Prefs).Projects
	c := []*protocol.SessionInfo{{Id: "c", NodeId: "local", Agent: "claude", Project: "/w/c", State: protocol.StateRunning}}
	m.archive("c", nil, []scopeKey{k})
	signal.Set(m.sessions.Sessions, c)
	m.setScope(k)
	p.Frame()
	m.saveWorkspace()
	m.ws.writer.wait() // for the next window to read
	p.Frame()

	next, q := windowOn(t, d, func(m *model) {
		signal.Update(m.Prefs, func(p prefs) prefs { p.Projects = kept; return p })
	})
	signal.Set(next.sessions.Sessions, []*protocol.SessionInfo{})
	q.Frame()
	signal.Set(next.sessions.Sessions, c)
	q.Frame()
	if got := next.chrome.peekScope().scopeKey; got != k {
		t.Errorf("picked is %+v, want %+v", got, k)
	}
}

// A chat archived that the daemon, having deleted it meanwhile, leaves out of
// the archive leaves the window's too.
func TestAnArchivedChatTheDaemonLeavesOut(t *testing.T) {
	d := newFakeDaemon("a", true)
	m, p := windowOn(t, d)
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "one", NodeId: "local", Agent: "claude", Project: "/w/a", State: protocol.StateRunning}})
	m.togglePinScope(scopeKey{Section: dirKey("local", "/w/a")})
	p.Frame()
	m.saveWorkspace()
	p.Frame()
	m.ws.give = func(ws *protocol.Workspace, done func(*protocol.Workspace, error)) {
		delete(ws.GetState().GetArchivedSessions(), "one")
		d.give(ws, done)
	}
	m.toggleArchived("one")
	m.saveWorkspace()
	p.Frame()
	if m.archived("one") {
		t.Error("the window still has it archived")
	}
}

// Undoing has a project and a folder archived before, and back only for a chat,
// archived as they were, but not one whose project was taken out since.
func TestUndoArchivingBringsBackWhatWasArchived(t *testing.T) {
	for _, takenOut := range []bool{false, true} {
		m, a, _ := twoFolders(t)
		p, c := scopeKey{Section: "p"}, scopeKey{Section: "c"}
		was := []scopeKey{a, p, c}
		m.setArchived(true, nil, was)
		m.archive("P", []string{"a", "b"}, []scopeKey{p})
		if got := signal.Peek(m.Spaces).ArchivedProjects; !slices.Equal(got, []scopeKey{c, p}) {
			t.Fatalf("archived are %+v", got)
		}
		want := was
		if takenOut {
			m.setArchived(false, nil, []scopeKey{p})
			want = []scopeKey{c}
		}
		m.reopenClosedSession()
		if got := signal.Peek(m.Spaces); !slices.Equal(got.ArchivedProjects, want) || len(got.Archived) != 0 {
			t.Errorf("undone, taken out %v, archived are %+v and %v, want %+v", takenOut, got.ArchivedProjects, got.Archived, want)
		}
	}
}

// With some of the chats taken out by hand, undoing brings back the others, and
// no tab closed since.
func TestUndoArchivingLeavesTabsClosedSince(t *testing.T) {
	m := hubAndGame(t, "one", "two", "three")
	for _, id := range []string{"one", "two", "three"} {
		m.selectSession(id)
	}
	m.selectSession("one")
	m.archive("it", []string{"one", "two"}, nil)
	m.unarchiveChat("one")
	m.closeTab("one")
	m.reopenClosedSession()
	if got, want := m.layout.peekTabs(), []string{"two", "three"}; !slices.Equal(got, want) {
		t.Errorf("open are %v, want %v", got, want)
	}
	if got := signal.Peek(m.Spaces).Archived; len(got) != 0 {
		t.Errorf("still archived are %v", got)
	}
}

// An archived folder taken out of its project, by itself or as the project is
// ungrouped, is archived in it again once that is undone.
func TestUndoTakingOutAnArchivedFolder(t *testing.T) {
	for name, takeOut := range map[string]func(*model, sessionGroup){
		"taken out": func(m *model, g sessionGroup) { m.removeRoot(g, 0) },
		"ungrouped": (*model).ungroup,
	} {
		m, a, b := twoFolders(t)
		m.archive("a", []string{"a"}, []scopeKey{a})
		takeOut(m, projectGroup(m.projectsNow()[0], nil))
		if got, want := signal.Peek(m.Spaces).ArchivedProjects, []scopeKey{{Section: dirKey("local", "/w/a")}}; !slices.Equal(got, want) {
			t.Fatalf("%s, archived are %+v, want %+v", name, got, want)
		}
		m.reopenClosedSession()
		if got := signal.Peek(m.Spaces).ArchivedProjects; !slices.Equal(got, []scopeKey{a}) {
			t.Errorf("%s and undone, archived are %+v, want %+v", name, got, a)
		}
		g := projectGroup(m.projectsNow()[0], nil)
		if got := signal.Untrack(func() []int { return m.shownRoots(g, "") }); len(got) != 1 || rootKey(g.Def.Roots[got[0]]) != b.Root {
			t.Errorf("%s and undone, the folders shown are %v", name, got)
		}
	}
}

// The notice of archiving, and with it its Undo, is over the window it was
// done in: the main one, a Space window or a detached pane.
func TestArchivingSaysSoInItsWindow(t *testing.T) {
	m := hubAndGame(t, "one", "two", "three")
	m.toaster = newToaster()
	sw := m.openSpaceWindow("hub")
	sw.toaster = newToaster()
	ref := paneRef{Key: sw.peekLayoutKey(), GroupID: 1}
	pw := &paneWindow{toaster: newToaster()}
	m.layout.paneWindows[ref] = pw
	// focused is a window with the keyboard, never run.
	focused := func() *ggui.Window {
		app := ggui.New(ggui.Config{}, func() ggui.Widget { return widget.EmptyBox() })
		t.Cleanup(app.Close)
		return app.MainWindow()
	}
	shown := func() []int { return []int{m.toaster.Len(), sw.toaster.Len(), pw.toaster.Len()} }
	for _, c := range []struct {
		id   string
		sw   *ggui.Window
		pw   *ggui.Window
		want []int
	}{
		{"one", nil, nil, []int{1, 0, 0}},
		{"two", focused(), nil, []int{1, 1, 0}},
		{"three", nil, focused(), []int{1, 1, 1}},
	} {
		sw.win, pw.win = c.sw, c.pw
		m.toggleArchived(c.id)
		if got := shown(); !slices.Equal(got, c.want) {
			t.Errorf("%s archived, the main, Space and pane windows have %v notices, want %v", c.id, got, c.want)
		}
	}
	sw.win, pw.win = nil, nil
}

// Archiving the last chat of a detached pane closes its window, so the notice
// is over the main one.
func TestArchivingTheLastOfAPaneWindowSaysSoInTheMainWindow(t *testing.T) {
	m := hubAndGame(t, "one")
	m.toaster = newToaster()
	ref := paneRef{Key: m.ws.layoutKey, GroupID: 99} // gone from the layout
	pw := &paneWindow{toaster: newToaster()}
	app := ggui.New(ggui.Config{}, func() ggui.Widget { return widget.EmptyBox() })
	t.Cleanup(app.Close)
	pw.win = app.MainWindow()
	m.layout.paneWindows[ref] = pw
	m.toggleArchived("one")
	pw.win = nil
	if m.toaster.Len() != 1 || pw.toaster.Len() != 0 {
		t.Fatalf("the main window has %d notices and the closing one %d", m.toaster.Len(), pw.toaster.Len())
	}
}

// Archiving groups the sessions once, however many spaces have a pick, and
// taking out of the archive, or finding nothing to, not at all.
func TestArchivingGroupsTheSessionsOnce(t *testing.T) {
	m := noProjectModel(t)
	l := spaceList{Archived: []string{"s0"}}
	picks := map[string]scopeKey{}
	for i := range 8 {
		id := fmt.Sprintf("space%d", i)
		l.Spaces = append(l.Spaces, space{ID: id, Name: id})
		picks[id] = scopeKey{Section: dirKey("local", "/w/p1")}
	}
	signal.Set(m.Spaces, l)
	var sessions []*protocol.SessionInfo
	for i := range 200 {
		sessions = append(sessions, &protocol.SessionInfo{Id: fmt.Sprintf("s%d", i), NodeId: "local", Agent: "claude", Project: fmt.Sprintf("/w/p%d", i%40), State: protocol.StateRunning})
	}
	signal.Set(m.sessions.Sessions, sessions)
	allocs := func(picked map[string]scopeKey, before spaceList) float64 {
		signal.Set(m.chrome.scopes, maps.Clone(picked))
		m.chrome.lastScopes = maps.Clone(picked)
		return testing.AllocsPerRun(5, func() { m.leaveArchived(before) })
	}
	none := spaceList{Spaces: l.Spaces}
	one := allocs(map[string]scopeKey{"space0": picks["space0"]}, none)
	if all := allocs(picks, none); one == 0 || all > 2*one {
		t.Errorf("%v allocations with a pick in one space, %v with one in each of 8", one, all)
	}
	if same := allocs(picks, l); same > one/10 {
		t.Errorf("%v allocations with nothing archived since, %v with a chat", same, one)
	}
}
