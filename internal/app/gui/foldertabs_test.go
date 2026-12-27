package gui

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func folderSessions() []*protocol.SessionInfo {
	return []*protocol.SessionInfo{
		{Id: "api1", NodeId: "mac", Project: "/w/server", Repo: "/w/server", Remote: "github.com/acme/server"},
		{Id: "api2", NodeId: "mac", Project: "/w/server", Repo: "/w/server", Remote: "github.com/acme/server"},
		{Id: "ui1", NodeId: "mac", Project: "/w/web"},
	}
}

// A project of several folders shows the tabs of one at a time, as projects of
// one do: that of the session or folder picked, and the project picked as a
// whole keeps the one shown.
func TestEachFolderKeepsItsTabs(t *testing.T) {
	m, p := workspaceModel(t)
	signal.Set(m.Spaces, spaceList{Projects: []project{product()}})
	signal.Set(m.sessions.Sessions, folderSessions())
	p.Frame()
	for _, id := range []string{"api1", "ui1", "api2"} {
		m.selectSession(id)
	}
	shows := func(when string, want ...string) {
		t.Helper()
		if got := m.layout.peekTabs(); !slices.Equal(got, want) {
			t.Fatalf("%s, the tabs are %v, want %v", when, got, want)
		}
	}
	shows("a session of the server picked", "api1", "api2")
	id := product().ID
	m.setScope(scopeKey{Section: id, Root: rootKey(product().Roots[1])})
	shows("the web folder picked", "ui1")
	m.setScope(scopeKey{Section: id})
	shows("the project picked", "ui1")
	m.selectSession("api1")
	shows("back at the server", "api1", "api2")

	sw := m.openSpaceWindow(allSpaceID)
	m.spaceWindowSelectSession(sw, "ui1")
	if got := m.peekLayoutForKey(sw.peekLayoutKey()).groups()[0].Tabs; !slices.Equal(got, []string{"ui1"}) {
		t.Fatalf("the space's window shows %v", got)
	}
}

// The tabs a project of several folders kept together go to their folders',
// in the panes they were in, once their sessions are known; and the daemon
// has that as an edit, so that they are not brought back together.
func TestTabsKeptTogetherGoToTheirFolders(t *testing.T) {
	d := newFakeDaemon("me", true)
	m, p := windowOn(t, d)
	whole := layoutKey(allSpaceID, projectContext(product().ID))
	d.edit(t, workspaceDoc{
		spaceList: spaceList{Projects: []project{product()}},
		Layouts: map[string]*layoutNode{whole: {ID: 3, Ratio: .5,
			First:  &layoutNode{ID: 1, Group: &tabGroup{ID: 1, Tabs: []string{"api1", "ui1", "gone"}, Active: "ui1"}},
			Second: &layoutNode{ID: 2, Group: &tabGroup{ID: 2, Tabs: []string{"api2"}, Active: "api2"}},
		}},
	})
	m.takeWorkspace(d.get())
	p.Frame()
	if got := m.allTabs(); len(got) != 4 {
		t.Fatalf("before the sessions are known: %v", got)
	}
	signal.Set(m.sessions.Sessions, folderSessions())
	p.Frame()
	m.saveWorkspace()
	want := map[string][][]string{
		layoutKey(allSpaceID, scopeKey{product().ID, rootKey(product().Roots[0])}.context()): {{"api1"}, {"api2"}},
		layoutKey(allSpaceID, scopeKey{product().ID, rootKey(product().Roots[1])}.context()): {{"ui1"}},
		whole: {{"gone"}},
	}
	check := func(when string) {
		t.Helper()
		got := map[string][][]string{}
		for key, root := range m.workspaceDocNow().Layouts {
			for _, g := range root.groups() {
				got[key] = append(got[key], g.Tabs)
			}
		}
		if !maps.EqualFunc(got, want, func(a, b [][]string) bool { return slices.EqualFunc(a, b, slices.Equal) }) {
			t.Fatalf("%s: %q", when, got)
		}
	}
	check("the sessions known")
	m.takeWorkspace(d.get())
	check("the daemon's answer taken")

	other, q := windowOn(t, d)
	signal.Set(other.sessions.Sessions, folderSessions())
	other.takeWorkspace(d.get())
	q.Frame()
	m = other
	check("in another window")
}

// The repository of a folder becoming known keys it anew; its tabs stay its.
func TestAFoldersTabsFollowItsRepository(t *testing.T) {
	m, p := workspaceModel(t)
	def := product()
	signal.Set(m.Spaces, spaceList{Projects: []project{def}})
	signal.Set(m.sessions.Sessions, folderSessions())
	p.Frame()
	m.selectSession("ui1")
	m.setScope(scopeKey{Section: def.ID, Root: rootKey(def.Roots[1])})
	now := folderSessions()
	now[2].Repo, now[2].Remote = "/w/web", "github.com/acme/web"
	signal.Set(m.sessions.Sessions, now)
	m.joinClones(now)
	p.Frame()
	if got := m.projectsNow()[0].Roots[1].Remote; got != "github.com/acme/web" {
		t.Fatalf("the folder's repository is %q", got)
	}
	if got := m.layout.peekTabs(); !slices.Equal(got, []string{"ui1"}) {
		t.Fatalf("the tabs are %v", got)
	}
	if got, want := m.scopeIn(0), (scopeKey{def.ID, "github.com/acme/web"}); got != want || m.ws.contexts[allSpaceID] != want.context() {
		t.Fatalf("picked %+v, showing %q", got, m.ws.contexts[allSpaceID])
	}
}

// A pane's session is named in the header without what the pane says itself.
func TestTheHeaderDoesNotRepeatThePane(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	s := &protocol.SessionInfo{Id: "s1", NodeId: "mac", Agent: "claude", Project: "/w/deep/in/server"}
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{s})
	signal.Set(m.sessions.Titles, map[string]string{"s1": "Fix the build"})
	m.showTab("s1")
	p := ggui.ProbeBuilder(func() ggui.Widget { return widget.Column(workspaceHeader(m)).Stretch() }, ggui.Sz(1000, 60))
	defer p.Close()
	p.Frame()
	page := p.Semantics().String()
	if !strings.Contains(page, "Fix the build") {
		t.Fatalf("the header does not name the session:\n%s", page)
	}
	for _, twice := range []string{"claude", "/server"} {
		if strings.Contains(page, twice) {
			t.Fatalf("the header says %q:\n%s", twice, page)
		}
	}
}

// Whatever becomes of projects, by merging them, taking folders out,
// ungrouping them and undoing it, no tab is lost or open twice, and each is
// among those of where its session is.
func FuzzTabsFollowTheirFolders(f *testing.F) {
	f.Add([]byte{0, 1, 0, 1, 2, 1, 3, 0})
	f.Add([]byte{0, 0, 1, 0, 0, 2, 2, 0, 0, 1, 0, 0})
	f.Add([]byte{0, 3, 2, 4, 0, 0, 0, 1, 2, 4, 0, 0, 3, 1, 0})
	f.Fuzz(func(t *testing.T, ops []byte) {
		ops = ops[:min(len(ops), 60)]
		m, p := workspaceModel(t)
		var sessions []*protocol.SessionInfo
		for i := range 5 {
			for j := range 2 {
				s := &protocol.SessionInfo{Id: fmt.Sprintf("s%d%d", i, j), NodeId: "mac", Project: fmt.Sprintf("/w/%d", i)}
				if i%2 == 0 {
					s.Repo, s.Remote = s.GetProject(), fmt.Sprintf("github.com/acme/%d", i)
				}
				sessions = append(sessions, s)
			}
		}
		signal.Set(m.sessions.Sessions, sessions)
		p.Frame()
		for _, s := range sessions {
			m.selectSession(s.GetId())
		}
		var past [][]project // to go back to
		for len(ops) >= 3 {
			op, a, b := ops[0], int(ops[1]), int(ops[2])
			ops = ops[3:]
			groups := m.sectionsNow(signal.Peek(m.Spaces), sessions)
			g, o := groups[a%len(groups)], groups[b%len(groups)]
			before := m.projectsNow()
			switch op % 5 {
			case 0:
				if g.Key != o.Key {
					m.mergeProjects(g, o)
				}
			case 1:
				if g.Def != nil {
					m.removeRoot(g, b%len(g.Def.Roots))
				}
			case 2:
				m.ungroup(g)
			case 3: // as Undo does
				if len(past) > 0 {
					was := past[len(past)-1]
					signal.Update(m.Spaces, func(l spaceList) spaceList { l.Projects = was; return l })
					m.moveContexts(before, nil)
				}
			case 4:
				m.selectSession(sessions[a%len(sessions)].GetId())
			}
			past = append(past, before)
			p.Frame()

			open := map[string]string{}
			for _, key := range m.contextKeys() {
				for _, g := range m.peekLayoutForKey(key).groups() {
					for _, id := range g.Tabs {
						if open[id] != "" {
							t.Fatalf("after %d, %s is in %q and %q", op%5, id, open[id], key)
						}
						open[id] = key
					}
				}
			}
			for _, s := range sessions {
				if want := layoutKey(allSpaceID, sessionScope(m.projectsNow(), s).context()); open[s.GetId()] != want {
					t.Fatalf("after %d, %s is in %q, want %q", op%5, s.GetId(), open[s.GetId()], want)
				}
			}
			if m.ws.layoutKey != m.shownKey() {
				t.Fatalf("after %d, the window shows %q for %q", op%5, m.ws.layoutKey, m.shownKey())
			}
		}
	})
}
