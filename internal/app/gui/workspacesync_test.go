package gui

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
	shared "github.com/ironpark/mako/internal/wire/workspace"
	"github.com/ironpark/mako/pkg/crdt"
)

// fakeDaemon keeps a workspace as a daemon does: it stamps what a window
// gives with its own clock and merges it, and answers with the workspace
// after; pull merges another's, as its peers' states come. With hold, its
// answers wait for release, as on their way.
type fakeDaemon struct {
	fail  bool // answers every Workspace with an error, as a daemon gone
	st    *protocol.WorkspaceState
	clock *crdt.Clock
	phys  int64
	given []*protocol.Workspace // what windows gave it, as they gave it
	hold  bool
	held  []func()
	home  string        // the configuration directory of its node's windows
	files []*fileWriter // that write the windows' workspace.json, there for the next one
}

// nodeHomes are the configuration directories windowOn made for the nodes
// of fake daemons, as against one a test set itself.
var nodeHomes = map[string]bool{}

func newFakeDaemon(node string, anchored bool) *fakeDaemon {
	return &fakeDaemon{st: &protocol.WorkspaceState{}, clock: crdt.NewClock(node, anchored), phys: time.Now().UnixMilli()}
}

func (d *fakeDaemon) give(ws *protocol.Workspace, done func(*protocol.Workspace, error)) {
	if d.fail {
		done(nil, errors.New("the daemon is gone"))
		return
	}
	d.given = append(d.given, proto.CloneOf(ws))
	d.phys++
	switch {
	case ws.GetState() != nil:
		delta := proto.CloneOf(ws.GetState())
		shared.Heal(d.st, d.clock, d.phys)
		shared.Stamp(delta, d.clock, d.phys)
		shared.Merge(d.st, delta, d.clock, d.phys)
	case len(ws.GetDoc()) > 0:
		if st, err := shared.FromLegacy(ws.GetDoc(), d.phys); err == nil {
			shared.Merge(d.st, st, d.clock, d.phys)
			if shared.Anchored(d.st, d.clock.NodeID()) {
				d.clock.Anchor()
			}
		}
	}
	answer := d.get()
	if d.hold {
		d.held = append(d.held, func() { done(answer, nil) })
		return
	}
	done(answer, nil)
}

// get is the workspace it holds, as a front-end asking is answered.
func (d *fakeDaemon) get() *protocol.Workspace {
	return &protocol.Workspace{State: proto.CloneOf(d.st)}
}

// pull merges o's workspace in, as a peer's state brings it.
func (d *fakeDaemon) pull(o *fakeDaemon) {
	d.phys++
	shared.Merge(d.st, proto.CloneOf(o.st), d.clock, d.phys)
	d.clock.Anchor()
}

// release sends the answers held.
func (d *fakeDaemon) release() {
	held := d.held
	d.hold, d.held = false, nil
	for _, f := range held {
		f()
	}
}

// edit has the daemon take doc whole as another window's edit, given
// through a window of its own.
func (d *fakeDaemon) edit(t *testing.T, doc workspaceDoc) {
	t.Helper()
	before, _ := json.Marshal(workspaceDoc{})
	if view := shared.View(d.st); len(d.st.GetSpaces())+len(d.st.GetLayouts())+len(d.st.GetProjects()) > 0 {
		before = view
	}
	after, _ := json.Marshal(doc)
	delta, err := shared.Diff(d.st, before, after)
	if err != nil {
		t.Fatal(err)
	}
	d.give(&protocol.Workspace{State: delta}, func(*protocol.Workspace, error) {})
}

// lastDelta is the last edit a window gave d.
func (d *fakeDaemon) lastDelta(t *testing.T) *protocol.WorkspaceState {
	t.Helper()
	if len(d.given) == 0 {
		t.Fatal("nothing given")
	}
	return d.given[len(d.given)-1].GetState()
}

// inheritedMakoHome is the configuration directory the test process was
// started with, as from a shell inside a mako session.
var inheritedMakoHome = os.Getenv("MAKO_HOME")

// windowOn is a window whose daemon is d, set up, and prep run on the
// model before it is.
func windowOn(t *testing.T, d *fakeDaemon, prep ...func(*model)) (*model, *ggui.Probe) {
	t.Helper()
	// A test that set its own configuration directory keeps it, its
	// windows those of one node. Otherwise each daemon's node has its own,
	// which its windows find as they start again: windows on two nodes
	// never share a workspace.json. Never the one this process started
	// with, which is the user's own.
	if home := os.Getenv("MAKO_HOME"); home == "" || home == inheritedMakoHome || !filepath.IsAbs(home) || nodeHomes[home] {
		if d.home == "" {
			d.home = t.TempDir()
			nodeHomes[d.home] = true
		}
		t.Setenv("MAKO_HOME", d.home)
	}
	for _, w := range d.files {
		w.wait()
	}
	m := newModel(config.Default(), "")
	d.files = append(d.files, &m.ws.writer)
	m.post = func(func()) {} // no daemon but d: what the link would answer is dropped
	m.ws.give = d.give
	for _, f := range prep {
		f(m)
	}
	p := ggui.ProbeBuilder(func() ggui.Widget { return widget.EmptyBox() }, ggui.Sz(100, 100))
	p.Setup(func() { setupWorkspace(m) })
	t.Cleanup(func() { p.Close(); m.shutdown() })
	p.Frame()
	m.takeWorkspace(d.get())
	p.Frame()
	return m, p
}

// stateOf is a state holding doc, as another node made it.
func stateOf(t *testing.T, doc workspaceDoc) *protocol.WorkspaceState {
	t.Helper()
	body, _ := json.Marshal(workspaceFile{Version: time.Now().UnixNano(), NodeID: "b", Doc: doc})
	st, err := shared.FromLegacy(body, time.Now().UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// spaceNames are the names of the spaces a window shows, in order.
func spaceNames(m *model) []string {
	var out []string
	for _, sp := range signal.Peek(m.Spaces).Spaces {
		out = append(out, sp.Name)
	}
	return out
}

// Two windows on two nodes edit different things while apart; once the
// nodes meet, both show both's edits.
func TestWindowsApartComeTogether(t *testing.T) {
	da, db := newFakeDaemon("a", true), newFakeDaemon("b", true)
	wa, pa := windowOn(t, da)
	wb, pb := windowOn(t, db)
	signal.Update(wa.Spaces, func(l spaceList) spaceList {
		l.Spaces = append(l.Spaces, space{ID: "sa", Name: "A's"})
		l.Names = map[string]string{"free:x": "X"}
		return l
	})
	pa.Frame()
	wa.saveWorkspace()
	signal.Update(wb.Spaces, func(l spaceList) spaceList {
		l.Projects = append(l.Projects, project{ID: "pb", Name: "B's", Roots: []projectRoot{{Locations: []fileRoot{{Node: "b", Path: "/src/pb"}}}}})
		l.Pinned = []string{"t1"}
		return l
	})
	pb.Frame()
	wb.saveWorkspace()

	da.pull(db)
	db.pull(da)
	wa.takeWorkspace(da.get())
	wb.takeWorkspace(db.get())
	la, lb := signal.Peek(wa.Spaces), signal.Peek(wb.Spaces)
	if !reflect.DeepEqual(la, lb) {
		t.Fatalf("the windows differ:\n%+v\n%+v", la, lb)
	}
	if !slices.Equal(spaceNames(wa), []string{"A's"}) || len(la.Projects) != 1 || la.Projects[0].Name != "B's" ||
		!slices.Equal(la.Pinned, []string{"t1"}) || la.Names["free:x"] != "X" {
		t.Fatalf("the windows show %+v", la)
	}
}

// A tab moved in one window while a space is added in the other: both
// stay, the panes in each.
func TestATabMovedWhileASpaceIsAdded(t *testing.T) {
	da, db := newFakeDaemon("a", true), newFakeDaemon("b", true)
	wa, pa := windowOn(t, da)
	for _, id := range []string{"s1", "s2", "s3"} {
		wa.showTab(id)
	}
	pa.Frame()
	wa.saveWorkspace()
	db.pull(da)
	wb, pb := windowOn(t, db)
	if tabs := wb.layout.peekTabs(); !slices.Equal(tabs, []string{"s1", "s2", "s3"}) {
		t.Fatalf("b shows %v", tabs)
	}

	wa.moveTab("s3", wa.layout.peekTree().groups()[0].ID, 0)
	pa.Frame()
	wa.saveWorkspace()
	wb.newSpace("work")
	pb.Frame()
	wb.saveWorkspace()

	da.pull(db)
	db.pull(da)
	wa.takeWorkspace(da.get())
	wb.takeWorkspace(db.get())
	pa.Frame()
	pb.Frame()
	for _, m := range []*model{wa, wb} {
		if got := spaceNames(m); !slices.Equal(got, []string{"work"}) {
			t.Errorf("spaces %v", got)
		}
	}
	if tabs := wa.layout.peekTabs(); !slices.Equal(tabs, []string{"s3", "s1", "s2"}) {
		t.Errorf("a shows %v", tabs)
	}
	if tabs := wb.ws.layouts[layoutKey(allSpaceID, "")].groups()[0].Tabs; !slices.Equal(tabs, []string{"s3", "s1", "s2"}) {
		t.Errorf("b keeps %v for every session", tabs)
	}
}

// An edit of the window's not yet given when the daemon's workspace
// changes is given first, and the answer, holding both, taken up: it is
// neither undone by the daemon's, nor given as an undoing of it.
func TestAnEditNotYetGivenSurvivesTheDaemons(t *testing.T) {
	da, db := newFakeDaemon("a", true), newFakeDaemon("b", true)
	wa, pa := windowOn(t, da)
	wa.newSpace("x")
	pa.Frame()
	wa.saveWorkspace()
	db.pull(da)
	wb, pb := windowOn(t, db)
	id := signal.Peek(wb.Spaces).Spaces[0].ID
	wb.updateSpace(id, func(sp *space) { sp.Name = "B's" })
	pb.Frame()
	wb.saveWorkspace()
	da.pull(db)

	wa.newSpace("mine") // in the pause before it is given
	pa.Frame()
	wa.takeWorkspace(da.get())
	pa.Frame()
	if got := spaceNames(wa); !slices.Equal(got, []string{"B's", "mine"}) {
		t.Fatalf("a shows %v", got)
	}
	delta := da.lastDelta(t)
	if len(delta.GetSpaces()) != 1 || delta.GetSpaces()[id] != nil {
		t.Fatalf("a gave %v", delta)
	}

	// An edit on its way: a state from before its answer is left; the
	// answer is taken up.
	old := da.get()
	da.hold = true
	wa.newSpace("more")
	pa.Frame()
	wa.saveWorkspace()
	wa.takeWorkspace(old)
	pa.Frame()
	if got := spaceNames(wa); !slices.Equal(got, []string{"B's", "mine", "more"}) {
		t.Fatalf("a state from before the answer undid the edit: %v", got)
	}
	da.release()
	pa.Frame()
	if got := spaceNames(wa); !slices.Equal(got, []string{"B's", "mine", "more"}) {
		t.Fatalf("after the answer a shows %v", got)
	}
}

// A move rewrites the moved space's rank alone.
func TestAMoveGivesOneRank(t *testing.T) {
	d := newFakeDaemon("a", true)
	m, p := windowOn(t, d)
	for _, name := range []string{"a", "b", "c"} {
		m.newSpace(name)
	}
	p.Frame()
	m.saveWorkspace()
	moved := signal.Peek(m.Spaces).Spaces[2].ID
	signal.Update(m.Spaces, func(l spaceList) spaceList {
		l.Spaces = append([]space{l.Spaces[2]}, l.Spaces[:2]...)
		return l
	})
	p.Frame()
	m.saveWorkspace()
	want := &protocol.WorkspaceState{Spaces: map[string]*protocol.SpaceEntry{moved: {}}}
	got := proto.CloneOf(d.lastDelta(t))
	if got.GetSpaces()[moved].GetRank() == nil {
		t.Fatalf("gave %v", got)
	}
	got.Spaces[moved].Rank = nil
	if !proto.Equal(got, want) {
		t.Fatalf("gave %v besides the rank", got)
	}
	if names := spaceNames(m); !slices.Equal(names, []string{"c", "a", "b"}) {
		t.Fatalf("spaces %v", names)
	}
}

// A clone joining its project's root is one location added.
func TestAJoinedCloneGivesOneLocation(t *testing.T) {
	d := newFakeDaemon("a", true)
	m, p := windowOn(t, d)
	signal.Update(m.Spaces, func(l spaceList) spaceList { l.Projects = []project{product()}; return l })
	p.Frame()
	m.saveWorkspace()
	m.joinClones([]*protocol.SessionInfo{{Id: "c", NodeId: "box", Project: "/srv/server/cmd", Repo: "/srv/server", Remote: "github.com/acme/server"}})
	p.Frame()
	m.saveWorkspace()
	delta := d.lastDelta(t)
	roots := delta.GetProjects()[product().ID].GetRoots()
	if len(delta.GetProjects()) != 1 || len(roots) != 1 {
		t.Fatalf("gave %v", delta)
	}
	for _, r := range roots {
		locs := r.GetLocations()
		e := locs[shared.LocationKey("box", "/srv/server")]
		if len(locs) != 1 || e.GetAddedAt() == nil || r.GetLabel() != nil || r.GetCreatedAt() != nil {
			t.Fatalf("gave %v", delta)
		}
	}
}

// A window first run after the workspace became a CRDT gives its daemon
// what it kept before, whole, once: nothing of it is lost.
func TestAnOldWorkspaceIsTakenIn(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	old := workspaceFile{
		Version: time.Now().Add(-time.Hour).UnixNano(),
		NodeID:  "old",
		Doc: workspaceDoc{
			spaceList: spaceList{
				Spaces:         []space{{ID: "w", Name: "Work", Color: "blue", Owners: []string{"github.com/acme"}, Projects: []string{product().ID}}, {ID: "h", Name: "Home"}},
				NoAll:          true,
				Default:        "h",
				Projects:       []project{product()},
				Names:          map[string]string{"free:x": "X"},
				Looks:          map[string]projectLook{product().ID: {Icon: "star", Color: "red"}},
				PinnedProjects: []scopeKey{{Section: product().ID}},
				Pinned:         []string{"s2", "s1"},
			},
			Layouts: map[string]*layoutNode{
				"w":                       {ID: 1, Group: &tabGroup{ID: 1, Tabs: []string{"s1"}, Active: "s1"}},
				layoutKey(allSpaceID, ""): {ID: 1, Group: &tabGroup{ID: 1, Tabs: []string{"s2", "s1"}, Active: "s1"}},
			},
			TabNodes: map[string]string{"s1": "mac", "s2": "mac"},
		},
		Contexts: map[string]string{"w": ""},
	}
	body, _ := json.Marshal(old)
	path, _ := configFile("workspace.json")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	d := newFakeDaemon("me", false)
	m, p := windowOn(t, d)
	if len(d.given) == 0 || len(d.given[0].GetDoc()) == 0 {
		t.Fatalf("the old workspace was not given: %v", d.given)
	}
	l := signal.Peek(m.Spaces)
	want := old.Doc.spaceList
	// Roots now carry their IDs in the daemon's workspace.
	for i := range l.Projects {
		for j := range l.Projects[i].Roots {
			l.Projects[i].Roots[j].ID = ""
		}
	}
	if !reflect.DeepEqual(l, want) {
		t.Fatalf("the window shows\n%+v\nnot\n%+v", l, want)
	}
	// Without the space of every session, the first space shows.
	if tabs := m.layout.peekTabs(); !slices.Equal(tabs, []string{"s1"}) {
		t.Fatalf("tabs %v", tabs)
	}
	if got := m.ws.layouts[layoutKey(allSpaceID, "")]; got == nil || !slices.Equal(got.groups()[0].Tabs, []string{"s2", "s1"}) {
		t.Fatalf("every session's panes %v", got)
	}
	// Once: the file no longer says it is from before, and the window's
	// next edit is a delta.
	m.writeWorkspace()
	m.ws.writer.wait()
	var f workspaceFile
	written, _ := os.ReadFile(path)
	if json.Unmarshal(written, &f) != nil || f.Version != 0 || f.Contexts["w"] != "" {
		t.Fatalf("written %s", written)
	}
	m.showTab("s3")
	p.Frame()
	m.saveWorkspace()
	if d.lastDelta(t) == nil {
		t.Fatal("the next edit was not a delta")
	}
}

// A daemon that holds nothing, as one whose workspace was lost, is given
// the window's whole, counted, so that the other nodes' wins over it.
func TestALostWorkspaceIsGivenBack(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	d := newFakeDaemon("me", true)
	m, p := windowOn(t, d)
	m.newSpace("kept")
	p.Frame()
	m.saveWorkspace()
	m.writeWorkspace()
	m.ws.writer.wait()

	lost := newFakeDaemon("me", true)
	again, _ := windowOn(t, lost)
	if got := spaceNames(again); !slices.Equal(got, []string{"kept"}) {
		t.Fatalf("the window shows %v", got)
	}
	if got := len(lost.st.GetSpaces()); got != 1 {
		t.Fatalf("the daemon holds %d spaces", got)
	}
}

// A node that does not share its workspace says so in its configuration,
// and its window still gives its daemon its edits and takes its daemon's.
func TestAWindowNotFollowingStillHasItsDaemon(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	d := newFakeDaemon("me", true)
	m, p := windowOn(t, d)
	m.setWorkspaceSync(false)
	m.persist.sync() // written off the UI goroutine
	cfg, err := config.Load()
	if err != nil || cfg.Workspace.Sync == nil || *cfg.Workspace.Sync || signal.Peek(m.settings.WorkspaceSync) {
		t.Fatalf("config %+v, %v", cfg.Workspace, err)
	}
	m.newSpace("mine")
	p.Frame()
	m.saveWorkspace()
	if len(d.st.GetSpaces()) != 1 {
		t.Fatal("the edit did not reach the daemon")
	}
	d.edit(t, workspaceDoc{Spaces: append(signal.Peek(m.Spaces).Spaces, space{ID: "other", Name: "other"})})
	m.takeWorkspace(d.get())
	if got := spaceNames(m); !slices.Equal(got, []string{"mine", "other"}) {
		t.Fatalf("the window shows %v", got)
	}
}

// A state the poll asked for before the answer to an edit, and brings
// after it, does not undo the edit.
func TestALateStateUndoesNothing(t *testing.T) {
	d := newFakeDaemon("a", true)
	m, p := windowOn(t, d)
	before := d.get()
	m.newSpace("mine")
	p.Frame()
	m.saveWorkspace()
	m.takeWorkspace(before)
	if got := spaceNames(m); !slices.Equal(got, []string{"mine"}) {
		t.Fatalf("a late state undid the edit: %v", got)
	}
}

// An edit the daemon did not take is written down with the document it is
// of, and given by the window started again.
func TestAnEditNotGivenOutlivesTheWindow(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	d := newFakeDaemon("a", true)
	m, p := windowOn(t, d)
	m.newSpace("given")
	p.Frame()
	m.saveWorkspace()
	d.fail = true
	m.newSpace("missed")
	p.Frame()
	m.saveWorkspace()
	m.ws.writer.wait()

	d.fail = false
	again, _ := windowOn(t, d)
	if got := spaceNames(again); !slices.Equal(got, []string{"given", "missed"}) {
		t.Fatalf("the window started again shows %v", got)
	}
	if got := len(d.st.GetSpaces()); got != 2 {
		t.Fatalf("the daemon holds %d spaces", got)
	}
}

// The last edit, made in the pause before it would be given, is written
// down as the window closes, and given at its next start.
func TestTheLastEditOutlivesTheWindow(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	d := newFakeDaemon("a", true)
	m, p := windowOn(t, d)
	m.newSpace("given")
	p.Frame()
	m.saveWorkspace()
	m.newSpace("late")
	p.Frame()
	m.shutdown()

	again, _ := windowOn(t, d)
	if got := spaceNames(again); !slices.Equal(got, []string{"given", "late"}) {
		t.Fatalf("the window started again shows %v", got)
	}
}

// A window pointed at another daemon brings its workspace to none: it
// takes up the new daemon's, an answer of the one it left is dropped,
// and a daemon that holds nothing is given the window's.
func TestAWindowLeavesItsDaemonsWorkspace(t *testing.T) {
	da, db := newFakeDaemon("a", true), newFakeDaemon("b", true)
	db.edit(t, workspaceDoc{Spaces: []space{{ID: "b", Name: "B's"}}})
	m, p := windowOn(t, da)
	m.newSpace("A's")
	p.Frame()
	m.saveWorkspace()
	da.hold = true
	m.newSpace("on its way")
	p.Frame()
	m.saveWorkspace()

	m.setLink("")
	m.ws.give = db.give
	da.release() // the answer of the daemon left
	m.takeWorkspace(db.get())
	p.Frame()
	if got := spaceNames(m); !slices.Equal(got, []string{"B's"}) {
		t.Fatalf("on the new daemon the window shows %v", got)
	}
	m.newSpace("mine")
	p.Frame()
	m.saveWorkspace()
	if spaces := db.lastDelta(t).GetSpaces(); len(spaces) != 1 {
		t.Fatalf("the new daemon was given %v", spaces)
	}

	dc := newFakeDaemon("c", true)
	m.setLink("")
	m.ws.give = dc.give
	m.takeWorkspace(dc.get())
	if got := len(dc.st.GetSpaces()); got != 2 {
		t.Fatalf("a daemon holding nothing was given %d spaces", got)
	}
}

// A new-session launch tab stays open and active across local workspace saves
// (including when a prior tab edit flushes right after opening it) and across
// remote workspace syncs in both the current and background layouts.
func TestLaunchTabSurvivesWorkspaceSaveAndSync(t *testing.T) {
	da, db := newFakeDaemon("a", true), newFakeDaemon("b", true)
	m, p := windowOn(t, da)
	m.showTab("s1")
	m.showTab("s2")
	p.Frame()
	m.saveWorkspace()

	// 1. Opening a launch tab while a non-first tab ("s2") is active must not
	// send a spurious active-tab flip or drop the launch tab on saveWorkspace.
	givenBefore := len(da.given)
	l := m.openNew("n", "/work/a")
	signal.Update(l.Form, func(f newSession) newSession { f.Prompt = "keep me"; return f })
	launchID := m.layout.peekActiveTab()
	if !isLaunchTab(launchID) {
		t.Fatalf("expected launch tab selected, got %q", launchID)
	}
	p.Frame()
	m.saveWorkspace()
	if len(da.given) != givenBefore {
		t.Fatalf("opening a launch tab sent a spurious workspace edit (%d -> %d)", givenBefore, len(da.given))
	}
	if got := m.layout.peekActiveTab(); got != launchID || m.sessions.launches[launchID] != l {
		t.Fatalf("launch tab lost after idle save: selected=%q tabs=%v", got, m.layout.peekTabs())
	}

	// 2. A pending layout edit (switching/opening "s3") followed immediately by
	// opening a launch tab and flushing saveWorkspace (daemon reply -> showDoc)
	// must keep the launch tab open and active.
	m.closeLaunch(launchID)
	m.showTab("s3")
	l2 := m.openNew("n", "/work/b")
	signal.Update(l2.Form, func(f newSession) newSession { f.Prompt = "draft"; return f })
	launchID2 := m.layout.peekActiveTab()
	p.Frame()
	m.saveWorkspace()
	if got := m.layout.peekActiveTab(); got != launchID2 || !slices.Contains(m.layout.peekTabs(), launchID2) {
		t.Fatalf("launch tab lost when prior edit flushed: selected=%q tabs=%v", got, m.layout.peekTabs())
	}
	if m.sessions.launches[launchID2] != l2 || signal.Peek(l2.Form).Prompt != "draft" {
		t.Fatalf("launch state lost after saveWorkspace: %+v", m.sessions.launches[launchID2])
	}

	// 3. A remote peer syncing a new tab into the same layout (and adding a
	// space) must preserve both the active launch tab and a background layout's
	// launch tab.
	otherKey := layoutKey(allSpaceID, projectContext("other"))
	bgLaunch := m.openNewInKey(otherKey, 1, "n", "/work/bg")
	bgTabs := m.ws.layouts[otherKey].groups()[0].Tabs
	if len(bgTabs) != 1 || !isLaunchTab(bgTabs[0]) {
		t.Fatalf("expected background launch tab, got %v", bgTabs)
	}
	bgID := bgTabs[0]

	db.pull(da)
	db.edit(t, workspaceDoc{
		Spaces: []space{{ID: "sp-remote", Name: "Remote"}},
		Layouts: map[string]*layoutNode{
			layoutKey(allSpaceID, ""): {ID: 1, Group: &tabGroup{ID: 1, Tabs: []string{"s1", "s2", "s3", "s4"}, Active: "s4"}},
		},
	})
	da.pull(db)
	m.takeWorkspace(da.get())
	p.Frame()
	if got := m.layout.peekActiveTab(); got != launchID2 {
		t.Fatalf("remote sync stole selection from launch tab: got %q, want %q (tabs=%v)", got, launchID2, m.layout.peekTabs())
	}
	if tabs := m.layout.peekTabs(); !slices.Contains(tabs, "s4") || !slices.Contains(tabs, launchID2) {
		t.Fatalf("tabs after remote sync = %v, want both s4 and %q", tabs, launchID2)
	}
	if m.sessions.launches[launchID2] != l2 || signal.Peek(l2.Form).Prompt != "draft" {
		t.Fatal("launch state lost on remote sync")
	}
	if got := m.ws.layouts[otherKey]; got == nil || !slices.Contains(got.groups()[0].Tabs, bgID) || m.sessions.launches[bgID] != bgLaunch {
		t.Fatalf("background launch tab lost on remote sync: layout=%v", got)
	}
}

// Remote syncs that add tabs or switch active tabs on another node must add
// the synced tabs without stealing this window's focused tab (in either the
// current layout or background layouts), and must not echo an edit back.
func TestRemoteSyncTabAddPreservesFocusedTab(t *testing.T) {
	da, db := newFakeDaemon("a", true), newFakeDaemon("b", true)
	wa, pa := windowOn(t, da)
	wa.showTab("s1")
	wa.showTab("s2")
	wa.showTab("s1") // user on node A is actively focused on s1
	pa.Frame()
	wa.saveWorkspace()

	// Also set up a background project layout where user on node A viewed bg1.
	bgKey := layoutKey(allSpaceID, projectContext("bg"))
	wa.ws.layouts[bgKey] = &layoutNode{ID: 1, Group: &tabGroup{ID: 1, Tabs: []string{"bg1", "bg2"}, Active: "bg1"}}
	wa.saveWorkspace()

	db.pull(da)
	// Node B adds s3 (making s3 active on B) and switches/adds bg3 in bgKey.
	db.edit(t, workspaceDoc{
		Layouts: map[string]*layoutNode{
			layoutKey(allSpaceID, ""): {ID: 1, Group: &tabGroup{ID: 1, Tabs: []string{"s1", "s2", "s3"}, Active: "s3"}},
			bgKey:                     {ID: 1, Group: &tabGroup{ID: 1, Tabs: []string{"bg1", "bg2", "bg3"}, Active: "bg3"}},
		},
	})
	da.pull(db)

	givenBefore := len(da.given)
	wa.takeWorkspace(da.get())
	pa.Frame()

	// Node A receives s3 but stays focused on s1.
	if tabs := wa.layout.peekTabs(); !slices.Equal(tabs, []string{"s1", "s2", "s3"}) {
		t.Fatalf("tabs after remote add = %v, want [s1 s2 s3]", tabs)
	}
	if got := wa.layout.peekActiveTab(); got != "s1" {
		t.Fatalf("remote tab add stole focus: Selected = %q, want s1", got)
	}
	// Background layout receives bg3 while keeping bg1 active.
	bg := wa.ws.layouts[bgKey]
	if bg == nil || !slices.Equal(bg.groups()[0].Tabs, []string{"bg1", "bg2", "bg3"}) || bg.groups()[0].Active != "bg1" {
		t.Fatalf("background layout after remote add = %+v, want tabs [bg1 bg2 bg3] active bg1", bg)
	}
	// Preserving local focus must not echo a workspace edit back to the daemon.
	wa.saveWorkspace()
	if len(da.given) != givenBefore {
		t.Fatalf("preserving local focus sent spurious edit (%d -> %d)", givenBefore, len(da.given))
	}

	// Remote peer merely switching active tab (no tabs added) also leaves node A's focus intact.
	db.edit(t, workspaceDoc{
		Layouts: map[string]*layoutNode{
			layoutKey(allSpaceID, ""): {ID: 1, Group: &tabGroup{ID: 1, Tabs: []string{"s1", "s2", "s3"}, Active: "s2"}},
			bgKey:                     {ID: 1, Group: &tabGroup{ID: 1, Tabs: []string{"bg1", "bg2", "bg3"}, Active: "bg2"}},
		},
	})
	da.pull(db)
	wa.takeWorkspace(da.get())
	pa.Frame()
	if got := wa.layout.peekActiveTab(); got != "s1" {
		t.Fatalf("remote active switch stole focus: Selected = %q, want s1", got)
	}
	wa.saveWorkspace()
	if len(da.given) != givenBefore {
		t.Fatalf("ignoring remote active switch sent spurious edit (%d -> %d)", givenBefore, len(da.given))
	}
}

func TestRemoteTabSwitchAfterCLIFocusPreservesLocalFocus(t *testing.T) {
	da, db := newFakeDaemon("a", true), newFakeDaemon("b", true)
	wa, pa := windowOn(t, da)
	key := layoutKey(allSpaceID, "")

	wa.showTab("s1")
	wa.showTab("s2")
	wa.showTab("s3")
	pane1 := wa.layout.peekFocusGroup()
	wa.splitTab("s2", pane1, dropRight)
	pane2 := wa.layout.peekFocusGroup()
	wa.moveTab("s3", pane2, 1)
	wa.moveTab("s2", pane2, 0) // pane2 has [s2, s3] with Active == s2
	pa.Frame()
	wa.saveWorkspace()

	// Simulate CLI `mako layout focus <pane2>` writing Focused == pane2 into the CRDT.
	db.pull(da)
	cliTree := wa.layout.peekTree().clone()
	cliTree.Focused = pane2
	cliTree.group(pane2).Active = "s2"
	db.edit(t, workspaceDoc{
		Layouts: map[string]*layoutNode{key: cliTree},
	})
	da.pull(db)
	wa.takeWorkspace(da.get())
	pa.Frame()
	if wa.layout.peekFocusGroup() != pane2 {
		t.Fatalf("expected initial CLI focus %d to be adopted, got %d", pane2, wa.layout.peekFocusGroup())
	}

	// User on GUI #1 clicks back to pane 1 (local focus stays on pane 1 without rewriting Focused == pane2 in doc).
	wa.focusGroup(pane1)
	pa.Frame()
	if wa.layout.peekFocusGroup() != pane1 || wa.layout.peekActiveTab() != "s1" {
		t.Fatalf("expected GUI #1 focused on pane %d (s1), got focus=%d active=%q", pane1, wa.layout.peekFocusGroup(), wa.layout.peekActiveTab())
	}

	// GUI #2 switches active tab in pane 2 from s2 to s3 (and adds s4) while Focused == pane2 remains in the doc.
	remoteTree := cliTree.clone()
	remoteTree.group(pane2).Tabs = []string{"s2", "s3", "s4"}
	remoteTree.group(pane2).Active = "s3"
	db.edit(t, workspaceDoc{
		Layouts: map[string]*layoutNode{key: remoteTree},
	})
	da.pull(db)

	givenBefore := len(da.given)
	wa.takeWorkspace(da.get())
	pa.Frame()

	// GUI #1 must stay focused on pane 1 and keep pane 2's local active tab s2 via preserveActiveTabs.
	if wa.layout.peekFocusGroup() != pane1 {
		t.Fatalf("remote tab switch in pane %d hijacked GUI #1 focus to %d, want %d", pane2, wa.layout.peekFocusGroup(), pane1)
	}
	if wa.layout.peekActiveTab() != "s1" {
		t.Fatalf("GUI #1 Selected = %q, want s1", wa.layout.peekActiveTab())
	}
	if gotActive := wa.layout.peekTree().group(pane2).Active; gotActive != "s2" {
		t.Fatalf("preserveActiveTabs overwritten on pane %d: Active = %q, want s2", pane2, gotActive)
	}
	wa.saveWorkspace()
	if len(da.given) != givenBefore {
		t.Fatalf("preserving local focus sent spurious edit (%d -> %d)", givenBefore, len(da.given))
	}
}

// A remote sync that only changes Active on the current layout (taking the
// early-return path in showDoc) while removing a tab from a background layout
// must still release the closed background tab's terminal via forgetClosedTabs.
func TestTabsLeavingHiddenLayoutsOnActiveOnlySync(t *testing.T) {
	da, db := newFakeDaemon("a", true), newFakeDaemon("b", true)
	wa, pa := windowOn(t, da)
	wa.showTab("s1")
	wa.showTab("s2")
	wa.showTab("s1")

	bgKey := layoutKey(allSpaceID, projectContext("bg"))
	wa.ws.layouts[bgKey] = &layoutNode{ID: 1, Group: &tabGroup{ID: 1, Tabs: []string{"bg1", "bg2"}, Active: "bg1"}}
	pa.Frame()
	wa.saveWorkspace()

	conns := map[string]*termConn{}
	for _, id := range []string{"s1", "bg1", "bg2"} {
		link := newFakeLink()
		conn, err := newTermConn(id, link, 80, 24, func() {})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close(); close(link.in) })
		conns[id], wa.sessions.conns[id] = conn, conn
	}
	closed := func(id string) bool {
		return conns[id].Closed()
	}

	db.pull(da)
	// Remote changes only Active on the shown layout (s1 -> s2) while removing
	// bg2 from the background layout.
	db.edit(t, workspaceDoc{
		Layouts: map[string]*layoutNode{
			layoutKey(allSpaceID, ""): {ID: 1, Group: &tabGroup{ID: 1, Tabs: []string{"s1", "s2"}, Active: "s2"}},
			bgKey:                     {ID: 1, Group: &tabGroup{ID: 1, Tabs: []string{"bg1"}, Active: "bg1"}},
		},
	})
	da.pull(db)
	wa.takeWorkspace(da.get())
	pa.Frame()

	if got := wa.layout.peekActiveTab(); got != "s1" {
		t.Fatalf("Selected = %q, want s1", got)
	}
	if wa.sessions.conns["bg2"] != nil || !closed("bg2") {
		t.Fatal("closed background tab bg2 leaked its terminal connection on active-only sync")
	}
	if wa.sessions.conns["bg1"] == nil || wa.sessions.conns["s1"] == nil {
		t.Fatal("still-open tabs lost their terminal connections")
	}

	// Remote leaves the shown layout completely unchanged (first early-return
	// path) while removing the remaining background layout entirely.
	db.edit(t, workspaceDoc{
		Layouts: map[string]*layoutNode{
			layoutKey(allSpaceID, ""): {ID: 1, Group: &tabGroup{ID: 1, Tabs: []string{"s1", "s2"}, Active: "s1"}},
		},
	})
	da.pull(db)
	wa.takeWorkspace(da.get())
	pa.Frame()

	if wa.sessions.conns["bg1"] != nil || !closed("bg1") {
		t.Fatal("closed background tab bg1 leaked its terminal connection when background layout was removed")
	}
	if wa.sessions.conns["s1"] == nil {
		t.Fatal("shown tab s1 lost its terminal connection")
	}
}

// When a remote sync removes the currently active subagent tab, focus returns
// to its parent tab via parentOf fallback instead of jumping to an unrelated
// remote active tab.
func TestRemoteSyncTabAddSubagentRemovalReturnsToParent(t *testing.T) {
	da, db := newFakeDaemon("a", true), newFakeDaemon("b", true)
	wa, pa := windowOn(t, da)
	wa.showTab("lead")
	wa.showTab("other")
	wa.showTab("sub")
	wa.sessions.subagentParents["sub"] = subagentParent{parentID: "lead"}
	pa.Frame()
	wa.saveWorkspace()

	db.pull(da)
	// Remote peer removes sub, adds remote1, and marks remote1 active.
	db.edit(t, workspaceDoc{
		Layouts: map[string]*layoutNode{
			layoutKey(allSpaceID, ""): {ID: 1, Group: &tabGroup{ID: 1, Tabs: []string{"lead", "other", "remote1"}, Active: "remote1"}},
		},
	})
	da.pull(db)
	wa.takeWorkspace(da.get())
	pa.Frame()

	if got := wa.layout.peekActiveTab(); got != "lead" {
		t.Fatalf("Selected = %q after subagent removed remotely, want parent tab lead", got)
	}
	if tabs := wa.layout.peekTabs(); !slices.Equal(tabs, []string{"lead", "other", "remote1"}) {
		t.Fatalf("Tabs = %v, want [lead other remote1]", tabs)
	}

	// Verify multi-level ancestor fallback and cycle safety directly.
	prev := &layoutNode{ID: 1, Group: &tabGroup{ID: 1, Tabs: []string{"root", "mid", "leaf", "other"}, Active: "leaf"}}
	dst := &layoutNode{ID: 1, Group: &tabGroup{ID: 1, Tabs: []string{"root", "other"}, Active: "other"}}
	parents := map[string]string{"leaf": "mid", "mid": "root"}
	if focus := preserveActiveTabs(dst, prev, 1, func(id string) string { return parents[id] }); focus != 1 {
		t.Fatalf("focus = %d, want 1", focus)
	}
	if dst.Group.Active != "root" {
		t.Fatalf("multi-level fallback Active = %q, want root", dst.Group.Active)
	}

	cyclic := &layoutNode{ID: 1, Group: &tabGroup{ID: 1, Tabs: []string{"other"}, Active: "other"}}
	cycleMap := map[string]string{"leaf": "mid", "mid": "leaf"}
	preserveActiveTabs(cyclic, prev, 1, func(id string) string { return cycleMap[id] })
	if cyclic.Group.Active != "other" {
		t.Fatalf("cyclic parentOf changed Active to %q, want other", cyclic.Group.Active)
	}
}

// An open secondary Space window preserves its active tab and updates its
// focusGroup when a remote sync merges or restructures panes in its layout.
func TestRemoteSyncTabAddSecondarySpaceWindowPreservesFocus(t *testing.T) {
	da, db := newFakeDaemon("a", true), newFakeDaemon("b", true)
	wa, pa := windowOn(t, da)
	signal.Update(wa.Spaces, func(l spaceList) spaceList {
		l.Spaces = []space{{ID: "work", Name: "Work"}}
		return l
	})
	wa.showTab("main1")

	workKey := layoutKey("work", "")
	wa.ws.layouts[workKey] = &layoutNode{
		ID:    10,
		Ratio: 0.5,
		First: &layoutNode{ID: 11, Group: &tabGroup{ID: 1, Tabs: []string{"w1"}, Active: "w1"}},
		Second: &layoutNode{ID: 12, Group: &tabGroup{
			ID:     2,
			Tabs:   []string{"w2", "w3"},
			Active: "w2",
		}},
	}
	sw := wa.openSpaceWindow("work")
	if sw == nil {
		t.Fatal("openSpaceWindow(work) returned nil")
	}
	signal.Set(sw.focusGroup, 2)
	pa.Frame()
	wa.saveWorkspace()

	db.pull(da)
	// 1. Remote merges panes 1 and 2 into a single pane 1 and adds w4 as active.
	db.edit(t, workspaceDoc{
		spaceList: signal.Peek(wa.Spaces),
		Layouts: map[string]*layoutNode{
			layoutKey(allSpaceID, ""): {ID: 1, Group: &tabGroup{ID: 1, Tabs: []string{"main1"}, Active: "main1"}},
			workKey:                   {ID: 1, Group: &tabGroup{ID: 1, Tabs: []string{"w1", "w2", "w3", "w4"}, Active: "w4"}},
		},
	})
	da.pull(db)
	wa.takeWorkspace(da.get())
	pa.Frame()

	if got := signal.Peek(sw.focusGroup); got != 1 {
		t.Fatalf("sw.focusGroup = %d after pane merge, want 1", got)
	}
	workLayout := wa.ws.layouts[workKey]
	if workLayout == nil || workLayout.group(1) == nil {
		t.Fatalf("missing merged work layout: %+v", workLayout)
	}
	if got := workLayout.group(1).Active; got != "w2" {
		t.Fatalf("merged secondary window active tab = %q, want w2", got)
	}

	// 2. Remote restructures the layout into new panes 4 and 5, moving w2 into
	// pane 5 while activating w5 there.
	db.edit(t, workspaceDoc{
		spaceList: signal.Peek(wa.Spaces),
		Layouts: map[string]*layoutNode{
			layoutKey(allSpaceID, ""): {ID: 1, Group: &tabGroup{ID: 1, Tabs: []string{"main1"}, Active: "main1"}},
			workKey: {
				ID:     20,
				Ratio:  0.5,
				First:  &layoutNode{ID: 21, Group: &tabGroup{ID: 4, Tabs: []string{"w1", "w3", "w4"}, Active: "w1"}},
				Second: &layoutNode{ID: 22, Group: &tabGroup{ID: 5, Tabs: []string{"w2", "w5"}, Active: "w5"}},
			},
		},
	})
	da.pull(db)
	wa.takeWorkspace(da.get())
	pa.Frame()

	if got := signal.Peek(sw.focusGroup); got != 5 {
		t.Fatalf("sw.focusGroup = %d after pane restructure, want 5", got)
	}
	if got := wa.ws.layouts[workKey].group(5).Active; got != "w2" {
		t.Fatalf("restructured secondary window active tab = %q, want w2", got)
	}
}

// A project ungrouped and brought back shows in one space, the one its section
// was moved to last, though the daemon kept the others' listings of it.
func TestAProjectBroughtBackIsInOneSpace(t *testing.T) {
	const id = "repo:h/o/r"
	undo := func(m *model, i int) {
		c := m.sessions.closed[i]
		m.sessions.closed = slices.Delete(m.sessions.closed, i, i+1)
		c.restore()
	}
	ungroup := func(m *model) { m.ungroup(projectGroup(m.projectsNow()[0], nil)) }
	for name, steps := range map[string][]func(m *model){
		"section moved while ungrouped": {
			ungroup,
			func(m *model) { m.moveToSpace("B", id) },
			func(m *model) { undo(m, 0) },
		},
		"its old space brought back first": {
			func(m *model) { m.deleteSpace(0) },
			func(m *model) { m.moveToSpace("B", id) },
			ungroup,
			func(m *model) { undo(m, 0) },
			func(m *model) { undo(m, 0) },
		},
	} {
		t.Run(name, func(t *testing.T) {
			d := newFakeDaemon("a", true)
			m, p := windowOn(t, d)
			settle := func() { p.Frame(); m.saveWorkspace(); p.Frame() }
			signal.Set(m.Spaces, spaceList{
				Projects: []project{{ID: id, Roots: []projectRoot{folderRoot("/r")}}},
				Spaces:   []space{{ID: "A", Name: "A", Projects: []string{id}}, {ID: "B", Name: "B"}},
			})
			settle()
			for _, step := range steps {
				step(m)
				settle()
			}
			var doc workspaceDoc
			if err := json.Unmarshal(shared.View(d.st), &doc); err != nil {
				t.Fatal(err)
			}
			for where, l := range map[string]spaceList{"window": signal.Peek(m.Spaces), "daemon": doc.spaceList} {
				got := map[string][]string{}
				for _, sp := range l.Spaces {
					got[sp.ID] = sp.Projects
				}
				if want := map[string][]string{"A": nil, "B": {id}}; len(l.Projects) != 1 || !reflect.DeepEqual(got, want) {
					t.Errorf("the %s has %d projects and spaces %v, want %v", where, len(l.Projects), got, want)
				}
			}
		})
	}
}

// What an undo puts back is what the daemon has after too: a section or
// folder that went elsewhere since does not come back with it from what the
// daemon kept of the deleted.
func TestAnUndoneRemovalStaysAsUndoneAtTheDaemon(t *testing.T) {
	folder := func(dir string) projectRoot {
		return projectRoot{Locations: []fileRoot{{Node: "a", Path: dir}}}
	}
	section := func(m *model, id string) sessionGroup {
		return projectGroup(m.projectsNow()[projectByID(m.projectsNow(), id)], nil)
	}
	undo := func(m *model) {
		last := m.sessions.closed[len(m.sessions.closed)-1]
		m.sessions.closed = m.sessions.closed[:len(m.sessions.closed)-1]
		last.restore()
	}
	for _, tt := range []struct {
		name         string
		remove, edit func(m *model)
		projects     map[string][]string
		spaces       map[string][]string
	}{
		{
			"space", func(m *model) { m.deleteSpace(0) }, func(m *model) { m.moveToSpace("B", "x") },
			map[string][]string{"shop": {"/api", "/web"}, "other": {"/c"}}, map[string][]string{"A": {"y"}, "B": {"x"}},
		},
		{
			"project", func(m *model) { m.ungroup(section(m, "shop")) }, func(m *model) { m.addFolder(section(m, "other"), "a", "/web") },
			map[string][]string{"shop": {"/api"}, "other": {"/c", "/web"}}, map[string][]string{"A": {"x", "y"}, "B": nil},
		},
		{
			"project's ID used again", func(m *model) { m.ungroup(section(m, "shop")) }, func(m *model) {
				m.addFolder(sessionGroup{Key: "shop", NodeID: "a", Project: "/api", Roots: folder("/api").Locations}, "a", "/d")
				m.addFolder(section(m, "other"), "a", "/web")
			},
			map[string][]string{"shop": {"/api", "/d"}, "other": {"/c", "/web"}}, map[string][]string{"A": {"x", "y"}, "B": nil},
		},
		{
			"folder of a project merged away", func(m *model) { m.removeRoot(section(m, "shop"), 0) }, func(m *model) {
				m.mergeProjects(section(m, "shop"), section(m, "other"))
			},
			map[string][]string{"shop": {"/api"}, "other": {"/c", "/web"}}, map[string][]string{"A": {"x", "y"}, "B": nil},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := newFakeDaemon("a", true)
			m, p := windowOn(t, d)
			settle := func() { p.Frame(); m.saveWorkspace(); p.Frame() }
			signal.Set(m.Spaces, spaceList{
				Projects: []project{{ID: "shop", Roots: []projectRoot{folder("/api"), folder("/web")}}, {ID: "other", Roots: []projectRoot{folder("/c")}}},
				Spaces:   []space{{ID: "A", Name: "A", Projects: []string{"x", "y"}}, {ID: "B", Name: "B"}},
			})
			settle()
			tt.remove(m)
			settle()
			tt.edit(m)
			settle()
			undo(m)
			settle()

			var doc workspaceDoc
			if err := json.Unmarshal(shared.View(d.st), &doc); err != nil {
				t.Fatal(err)
			}
			for where, l := range map[string]spaceList{"window": signal.Peek(m.Spaces), "daemon": doc.spaceList} {
				projects, spaces := map[string][]string{}, map[string][]string{}
				for _, p := range l.Projects {
					projects[p.ID] = nil
					for _, at := range p.locations() {
						projects[p.ID] = append(projects[p.ID], at.Path)
					}
				}
				for _, sp := range l.Spaces {
					spaces[sp.ID] = sp.Projects
				}
				if !reflect.DeepEqual(projects, tt.projects) || !reflect.DeepEqual(spaces, tt.spaces) {
					t.Errorf("the %s has projects %v and spaces %v, want %v and %v", where, projects, spaces, tt.projects, tt.spaces)
				}
			}
		})
	}
}

// A file tab another window closes takes its document with it, as closing it
// here does, unless that would lose edits: those wait for the file to be
// opened again.
func TestSyncForgetsClosedFiles(t *testing.T) {
	da, db := newFakeDaemon("a", true), newFakeDaemon("b", true)
	wa, pa := windowOn(t, da)
	wa.showTab("s1")

	clean, edited := docTabID("a", "/p/clean"), docTabID("a", "/p/edited")
	for _, path := range []string{"/p/clean", "/p/edited"} {
		wa.ensureDoc(fileItem{Node: "a", Path: path, Name: baseName(path)}, fileRoot{Node: "a", Path: "/p"})
	}
	bgKey := layoutKey(allSpaceID, projectContext("bg"))
	wa.ws.layouts[bgKey] = &layoutNode{ID: 1, Group: &tabGroup{ID: 1, Tabs: []string{clean, edited}, Active: clean}}
	pa.Frame()
	wa.saveWorkspace()
	wa.updateDoc(edited, func(d *docInfo) { d.Dirty = true })

	db.pull(da)
	db.edit(t, workspaceDoc{
		Layouts: map[string]*layoutNode{
			layoutKey(allSpaceID, ""): {ID: 1, Group: &tabGroup{ID: 1, Tabs: []string{"s1"}, Active: "s1"}},
			bgKey:                     {ID: 1, Group: &tabGroup{ID: 1}},
		},
	})
	da.pull(db)
	wa.takeWorkspace(da.get())
	pa.Frame()

	if _, ok := wa.doc(clean); ok || wa.layout.docModel(clean) != nil {
		t.Error("the closed file's document is still held")
	}
	if _, ok := wa.doc(edited); !ok || wa.layout.docModel(edited) == nil {
		t.Error("the closed file's unsaved edits were dropped")
	}
}

// A stale loadDoc callback from a document forgotten by a sync must not
// overwrite a reopened instance of the same file (or clear its edits).
func TestStaleLoadDocDoesNotOverwriteReopenedFile(t *testing.T) {
	firstGate := make(chan struct{})
	secondGate := make(chan struct{})
	firstStarted := make(chan struct{})
	var calls int
	var mu sync.Mutex
	m, _ := fakeDaemonModel(t, func(s *transport.Stream, env *protocol.Envelope) bool {
		if env.Type() != protocol.TypeReadFile {
			return false
		}
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			close(firstStarted)
			<-firstGate
			return s.Send(protocol.TypeFile, env.GetId(), &protocol.File{Path: "/p/a.go", Data: []byte("old")}) == nil
		}
		<-secondGate
		return s.Send(protocol.TypeFile, env.GetId(), &protocol.File{Path: "/p/a.go", Data: []byte("fresh")}) == nil
	})
	p := newShortcutsProbe(t, m)
	m.post = p.Post
	p.Frame()

	it := fileItem{Node: "", Path: "/p/a.go", Name: "a.go"}
	root := fileRoot{Node: "", Path: "/p"}
	id := m.ensureDoc(it, root)
	<-firstStarted

	// Sync forgets the still-loading document, then the user reopens it.
	m.forgetClosedTabs()
	if _, ok := m.doc(id); ok {
		t.Fatal("loading doc was not forgotten")
	}
	m.ensureDoc(it, root)
	close(secondGate)
	probeUntil(t, p, "second load", func() bool {
		d, ok := m.doc(id)
		return ok && !d.Loading
	})
	doc2 := m.layout.docModel(id)
	signal.Set(doc2.text, "user edit")
	m.docEdited(id, "user edit")
	if d, _ := m.doc(id); !d.Dirty {
		t.Fatal("reopened doc not marked dirty")
	}

	// Now let the stale first fetch complete; it must be ignored.
	close(firstGate)
	for range 20 {
		p.Frame()
		time.Sleep(5 * time.Millisecond)
	}
	if got := signal.Peek(doc2.text); got != "user edit" {
		t.Fatalf("stale loadDoc overwrote text: got %q, want %q", got, "user edit")
	}
	if d, _ := m.doc(id); !d.Dirty {
		t.Fatal("stale loadDoc cleared Dirty flag")
	}
}

// A file tab open in a Space window that a sync closes and a later sync brings
// back reloads its document instead of leaving the Space window blank.
func TestSyncRestoresClosedFileInSpaceWindow(t *testing.T) {
	da, db := newFakeDaemon("a", true), newFakeDaemon("b", true)
	wa, pa := windowOn(t, da)
	wa.showTab("s1")

	signal.Update(wa.Spaces, func(l spaceList) spaceList {
		l.Spaces = []space{{ID: "sp1", Name: "One"}, {ID: "sp2", Name: "Two"}}
		return l
	})
	sp2Key := layoutKey("sp2", "")
	sw := wa.openSpaceWindow("sp2")
	if sw == nil {
		t.Fatal("failed to open Space window")
	}
	fileID := docTabID("a", "/p/note.md")
	wa.ensureDoc(fileItem{Node: "a", Path: "/p/note.md", Name: "note.md"}, fileRoot{Node: "a", Path: "/p"})
	wa.ws.layouts[sp2Key] = &layoutNode{ID: 1, Group: &tabGroup{ID: 1, Tabs: []string{fileID}, Active: fileID}}
	pa.Frame()
	wa.saveWorkspace()

	// Sync 1 closes the file tab in sp2; document is forgotten.
	db.pull(da)
	db.edit(t, workspaceDoc{
		spaceList: signal.Peek(wa.Spaces),
		Layouts: map[string]*layoutNode{
			wa.ws.layoutKey: {ID: 1, Group: &tabGroup{ID: 1, Tabs: []string{"s1"}, Active: "s1"}},
			sp2Key:          {ID: 1, Group: &tabGroup{ID: 1}},
		},
	})
	da.pull(db)
	wa.takeWorkspace(da.get())
	pa.Frame()
	if _, ok := wa.doc(fileID); ok {
		t.Fatal("closed Space-window file document was not forgotten")
	}

	// Sync 2 restores the file tab in sp2; Space window must reload its doc.
	db.edit(t, workspaceDoc{
		spaceList: signal.Peek(wa.Spaces),
		Layouts: map[string]*layoutNode{
			wa.ws.layoutKey: {ID: 1, Group: &tabGroup{ID: 1, Tabs: []string{"s1"}, Active: "s1"}},
			sp2Key:          {ID: 1, Group: &tabGroup{ID: 1, Tabs: []string{fileID}, Active: fileID}},
		},
	})
	da.pull(db)
	wa.takeWorkspace(da.get())
	pa.Frame()
	if _, ok := wa.doc(fileID); !ok || wa.layout.docModel(fileID) == nil {
		t.Fatal("restored Space-window file tab did not reload its document")
	}
}

// An edit lost on its way to a daemon that is otherwise well is given again
// after the next poll, with no other edit made: a daemon watched tells of
// its own changes alone.
func TestALostEditIsGivenAgainAtTheNextPoll(t *testing.T) {
	var mu sync.Mutex
	d, lost := newFakeDaemon("local", true), 0
	m, run := answeredModel(t, func(a asked) {
		mu.Lock()
		defer mu.Unlock()
		switch a.Type() {
		case protocol.TypeWorkspace:
			if lost == 0 {
				lost++
				a.hangUp()
				return
			}
			d.give(a.GetWorkspace_(), func(ws *protocol.Workspace, _ error) { a.reply(protocol.TypeWorkspace, ws) })
		case protocol.TypeGetWorkspace:
			a.reply(protocol.TypeWorkspace, d.get())
		case protocol.TypeListNodes:
			a.reply(protocol.TypeNodes, &protocol.Nodes{})
		case protocol.TypeListSess:
			a.reply(protocol.TypeSessions, &protocol.Sessions{})
		default:
			a.reply(protocol.TypeError, &protocol.Error{Message: "not asked of this daemon"})
		}
	})
	p := ggui.ProbeBuilder(func() ggui.Widget { return widget.EmptyBox() }, ggui.Sz(100, 100))
	defer p.Close()
	p.Setup(func() { setupWorkspace(m) })
	p.Frame()
	m.takeWorkspace(d.get())
	m.link.watching.Store(true)
	m.link.wsStale.Store(false)

	signal.Update(m.Spaces, func(l spaceList) spaceList {
		l.Spaces = append(l.Spaces, space{ID: "x", Name: "X"})
		return l
	})
	p.Frame() // which has it given once changes pause
	is := func(cond func() bool) bool {
		mu.Lock()
		defer mu.Unlock()
		return cond()
	}
	run("the edit's loss", func() bool { return is(func() bool { return lost == 1 }) && !m.ws.giving })
	pollDone := make(chan struct{})
	go func() {
		defer close(pollDone)
		m.poll(t.Context())
	}()
	t.Cleanup(func() { <-pollDone })
	run("the edit, given again", func() bool { return is(func() bool { return len(d.given) > 0 }) && !m.ws.giving })
	mu.Lock()
	defer mu.Unlock()
	if view := string(shared.View(d.st)); !strings.Contains(view, `"X"`) {
		t.Fatalf("the daemon has %s, without the space added", view)
	}
}
