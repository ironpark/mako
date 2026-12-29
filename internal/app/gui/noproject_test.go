package gui

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
	shared "github.com/ironpark/mako/internal/wire/workspace"
)

// A chat in the home folder is in no project, and one in a project can be
// taken out of it: it then works in the home folder.
func TestChatWithoutProject(t *testing.T) {
	useEnglish(t)
	home := setHome(t)
	asked := make(chan *protocol.SwitchSessionAgent, 4)
	m, _ := fakeDaemonModel(t, func(s *transport.Stream, env *protocol.Envelope) bool {
		if env.Type() != protocol.TypeSwitchSessionAgent {
			return false
		}
		req, _ := protocol.Body[*protocol.SwitchSessionAgent](env)
		asked <- req
		return s.Send(protocol.TypeSwitchSessionAgentResult, env.GetId(), &protocol.SwitchSessionAgentResult{
			Session: &protocol.SessionInfo{Id: req.GetSessionId(), NodeId: "local", Agent: "claude", Project: req.GetProject(), State: protocol.StateRunning},
		}) == nil
	})
	session := func(id, agent, project string) *protocol.SessionInfo {
		return &protocol.SessionInfo{Id: id, NodeId: "local", Agent: agent, Project: project, State: protocol.StateRunning, Status: protocol.AgentIdle}
	}
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{
		session("in", "claude", "/w/app"), session("out", "claude", home), session("shell", "shell", "/w/app"),
	})
	p := newShortcutsProbe(t, m)
	m.post = p.Post
	t.Cleanup(func() { m.post = nil })

	names := func() (out []string) {
		for _, g := range m.sectionsNow(m.spacesNow().spaceList, m.sessions.peekList()) {
			out = append(out, groupName(g))
		}
		slices.Sort(out)
		return out
	}
	if got := names(); !slices.Equal(got, []string{"No project", "app"}) {
		t.Fatalf("sections %q", got)
	}
	for _, id := range []string{"out", "shell"} {
		if _, ok := m.leavesProject(id); ok {
			t.Errorf("%s can be taken out of a project", id)
		}
	}
	g, ok := m.leavesProject("in")
	if !ok {
		t.Fatal("a chat cannot be taken out of its project")
	}
	m.moveSession("in", g)
	select {
	case req := <-asked:
		if req.GetSessionId() != "in" || req.GetProject() != home {
			t.Fatalf("asked to move %+v", req)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("nothing was moved")
	}
}

// setHome gives the test a home folder of its own.
func setHome(t *testing.T) string {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	return home
}

// noProjectModel is a window on node "local" that knows node "far" and the SSH
// host box, whose sessions start in /srv.
func noProjectModel(t *testing.T) *model {
	t.Helper()
	useEnglish(t)
	m, _ := fakeDaemonModel(t, func(s *transport.Stream, env *protocol.Envelope) bool {
		if env.Type() != protocol.TypeSwitchSessionAgent {
			return false
		}
		req, _ := protocol.Body[*protocol.SwitchSessionAgent](env)
		return s.Send(protocol.TypeSwitchSessionAgentResult, env.GetId(), &protocol.SwitchSessionAgentResult{
			Session: &protocol.SessionInfo{Id: req.GetSessionId(), NodeId: "local", Agent: "claude", Project: req.GetProject(), State: protocol.StateRunning},
		}) == nil
	})
	signal.Set(m.sessions.Nodes, []*protocol.Node{
		{Id: "local", Name: "mac", Source: "self", Revision: protocol.Revision}, {Id: "far", Name: "box", Revision: protocol.Revision},
	})
	signal.Set(m.settings.SSHHosts, []config.SSHHost{{ID: "box", Host: "box.local", DefaultDir: "/srv"}})
	return m
}

// The chats in no project keep that name beside a project whose folder is
// called as the home folder is, and only those of this machine's home folder
// that is no repository are.
func TestNoProjectSection(t *testing.T) {
	home := setHome(t)
	base := filepath.Base(home)
	in := func(id, node, dir string) *protocol.SessionInfo {
		return &protocol.SessionInfo{Id: id, NodeId: node, Agent: "claude", Project: dir, State: protocol.StateRunning}
	}
	repo := in("a", "local", home)
	repo.Repo = home
	clone := in("a", "local", home)
	clone.Repo, clone.Remote = home, "github.com/me/dotfiles"
	link := filepath.Join(t.TempDir(), "home")
	if err := os.Symlink(home, link); err != nil {
		t.Skip(err)
	}
	for _, tt := range []struct {
		name     string
		home     string
		sessions []*protocol.SessionInfo
		projects []project
		want     []string
	}{
		{"beside its namesake", home, []*protocol.SessionInfo{in("a", "local", home), in("b", "local", "/w/"+base)}, nil, []string{"No project", base}},
		{"of another machine", home, []*protocol.SessionInfo{in("a", "far", home)}, nil, []string{base}},
		{"by a link", link, []*protocol.SessionInfo{in("a", "local", home)}, nil, []string{"No project"}},
		{"a repository", home, []*protocol.SessionInfo{repo}, nil, []string{base}},
		{"a clone", home, []*protocol.SessionInfo{clone}, nil, []string{base}},
		{"in a project", home, []*protocol.SessionInfo{in("a", "local", home)},
			[]project{{ID: "p", Name: "Mine", Roots: []projectRoot{{Locations: []fileRoot{{Node: "local", Path: home}}}}}}, []string{"Mine"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := noProjectModel(t)
			t.Setenv("HOME", tt.home)
			t.Setenv("USERPROFILE", tt.home)
			signal.Set(m.sessions.Sessions, tt.sessions)
			signal.Set(m.Spaces, spaceList{Projects: tt.projects})
			groups := m.spaceSections(newSidebarState(m), 0)
			tree := treeRows{m: m, labels: projectLabels(groups, m.sessions.peekNodes())}
			var got []string
			for _, g := range groups {
				got = append(got, tree.name(g))
			}
			slices.Sort(got)
			slices.Sort(tt.want)
			if !slices.Equal(got, tt.want) {
				t.Fatalf("sections %q, want %q", got, tt.want)
			}
			if place, want := m.sessionPlace(tt.sessions[0]), slices.Contains(tt.want, "No project"); (place == "No project") != want {
				t.Fatalf("the session's place is %q", place)
			}
		})
	}
}

// Taking a chat out of its project is offered only where it would then be in
// none.
func TestTakeOutOfProjectIsOffered(t *testing.T) {
	for name, tt := range map[string]struct {
		setUp func(t *testing.T, m *model, home string)
		want  bool
	}{
		"in a project": {func(*testing.T, *model, string) {}, true},
		"home is a repository": {func(t *testing.T, _ *model, home string) {
			if err := os.Mkdir(filepath.Join(home, ".git"), 0o755); err != nil {
				t.Fatal(err)
			}
		}, false},
		"home is in a project": {func(_ *testing.T, m *model, home string) {
			signal.Set(m.Spaces, spaceList{Projects: []project{{ID: "p", Roots: []projectRoot{{Locations: []fileRoot{{Node: "local", Path: home}}}}}}})
		}, false},
		"older daemon": {func(_ *testing.T, m *model, _ string) {
			old := &protocol.Node{Id: "local", Source: "self", Revision: protocol.RevisionMoveSession - 1}
			signal.Set(m.sessions.Nodes, []*protocol.Node{old})
			signal.Set(m.sessions.Conn, connState{OK: true, Self: old})
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			home := setHome(t)
			m := noProjectModel(t)
			signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "a", NodeId: "local", Agent: "claude", Project: "/w/app", State: protocol.StateRunning, Status: protocol.AgentIdle}})
			tt.setUp(t, m, home)
			if _, ok := m.leavesProject("a"); ok != tt.want {
				t.Fatalf("offered %v, want %v", ok, tt.want)
			}
		})
	}
}

// What a new session's folder is called, and what picking the home folder
// asks for: an SSH host with a default folder starts in that for "".
func TestLaunchFolderNames(t *testing.T) {
	home := setHome(t)
	m := noProjectModel(t)
	ssh := config.SSHHost{ID: "box"}.NodeID()
	for _, tt := range []struct{ node, dir, want string }{
		{"local", home, "No project"}, {"local", "", "No project"}, {"local", "/w/app", "app"}, {"local", "/", "/"},
		{"far", "", "Home folder"}, {"far", home, filepath.Base(home)}, {ssh, "", "srv"}, {ssh, "~", "Home folder"},
	} {
		if got := m.launchFolder(tt.node, tt.dir); got != tt.want {
			t.Errorf("%s:%s is called %q, want %q", tt.node, tt.dir, got, tt.want)
		}
	}
	for node, want := range map[string]string{"local": home, "far": "", ssh: "~"} {
		if got, _ := m.homeFolder(node); got != want {
			t.Errorf("the home folder of %s is asked for as %q, want %q", node, got, want)
		}
	}
}

// Taken out of its project from the view of all spaces, a chat stays in the
// space it is in.
func TestTakenOutOfProjectKeepsItsSpace(t *testing.T) {
	home := setHome(t)
	m := noProjectModel(t)
	app := &protocol.SessionInfo{Id: "a", NodeId: "local", Agent: "claude", Project: "/w/app", State: protocol.StateRunning, Status: protocol.AgentIdle}
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{app})
	p := newShortcutsProbe(t, m)
	m.post = p.Post
	signal.Set(m.Spaces, spaceList{Spaces: []space{{ID: "one"}, {ID: "two", Projects: []string{sectionID(nil, app)}}}})
	s, _ := m.session("a")
	if at := m.whereabouts().of(s); at != 2 {
		t.Fatalf("it starts in space %d", at)
	}
	g, ok := m.leavesProject("a")
	if !ok {
		t.Fatal("it cannot be taken out")
	}
	m.moveSession("a", g)
	probeUntil(t, p, "the move", func() bool { s, _ := m.session("a"); return s.GetProject() == home })
	s, _ = m.session("a")
	if at := m.whereabouts().of(s); at != 2 {
		t.Fatalf("it is in space %d", at)
	}
}

// Home inside an ancestor git repository or symlinked into an explicit project
// does not qualify as "No project", a name once given to the home folder is not
// shown for its chats, and home launch selection matches by identity rather than display name.
func TestNoProjectEdgeCases(t *testing.T) {
	t.Run("ancestor git repo", func(t *testing.T) {
		root := t.TempDir()
		if err := os.Mkdir(filepath.Join(root, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
		home := filepath.Join(root, "me")
		if err := os.Mkdir(home, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		m := noProjectModel(t)
		if _, ok := m.noProject("local"); ok {
			t.Fatal("home inside an ancestor git repo qualified as No project")
		}
	})

	t.Run("symlink home in explicit project", func(t *testing.T) {
		base := t.TempDir()
		realHome := filepath.Join(base, "real")
		linkHome := filepath.Join(base, "link")
		if err := os.Mkdir(realHome, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(realHome, linkHome); err != nil {
			t.Skip("symlinks unavailable:", err)
		}
		resolvedPaths.Delete(filepath.Clean(linkHome))
		t.Setenv("HOME", linkHome)
		t.Setenv("USERPROFILE", linkHome)
		m := noProjectModel(t)
		canon, _ := filepath.EvalSymlinks(realHome)
		signal.Set(m.Spaces, spaceList{Projects: []project{{
			ID:    "explicit",
			Roots: []projectRoot{{Locations: []fileRoot{{Node: "local", Path: canon}}}},
		}}})
		if _, ok := m.noProject("local"); ok {
			t.Fatal("symlinked home pointing to explicit project qualified as No project")
		}
	})

	t.Run("home launch identity and old name", func(t *testing.T) {
		home := setHome(t)
		m := noProjectModel(t)
		ssh := config.SSHHost{ID: "box"}.NodeID()
		if m.isHomeLaunchFolder("local", "/w/No project") {
			t.Fatal("folder literally named No project matched home")
		}
		if m.isHomeLaunchFolder(ssh, "/w/Home folder") {
			t.Fatal("folder literally named Home folder matched SSH home")
		}
		if !m.isHomeLaunchFolder(ssh, "~/") {
			t.Fatal("~/ did not match SSH home")
		}
		s := &protocol.SessionInfo{Id: "a", NodeId: "local", Agent: "claude", Project: home}
		key := sectionID(m.projectsNow(), s)
		signal.Set(m.Spaces, spaceList{Names: map[string]string{key: "Personal"}})
		if got := m.sessionPlace(s); got != "No project" {
			t.Fatalf("sessionPlace = %q, want No project", got)
		}
	})
}

// Chats started in no project are listed in their space with neither a project
// in the tree nor a heading or a name among the agents, though the home folder
// was named once, and showing one shows the whole space.
func TestChatsInNoProjectHaveNoHeading(t *testing.T) {
	home := setHome(t)
	m := noProjectModel(t)
	in := func(id, dir string) *protocol.SessionInfo {
		return &protocol.SessionInfo{Id: id, Name: id, NodeId: "local", Agent: "claude", Project: dir, State: protocol.StateRunning, Status: protocol.AgentIdle}
	}
	app, pinned, loose, other := in("app", "/w/app"), in("pinned", "/w/app"), in("loose", home), in("other", home)
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{app, pinned, loose, other})
	homeKey, appKey := sectionID(nil, loose), sectionID(nil, app)
	signal.Set(m.Spaces, spaceList{
		Spaces: []space{{ID: "hub", Projects: []string{homeKey}}, {ID: "games", Projects: []string{appKey}, Sessions: []string{shared.SessionKey("local", "loose")}}},
		Names:  map[string]string{homeKey: "Experimental"},
		Pinned: []string{"pinned"},
	})
	m.setSpace(2)
	st := newSidebarState(m)
	if tree := projectsOf(m.spaceSections(st, 2)); len(tree) != 1 || tree[0].Key != appKey {
		t.Fatalf("the project tree lists %+v", tree)
	}
	if tree := projectsOf(m.spaceSections(st, 1)); len(tree) != 0 {
		t.Fatalf("the project tree of a space without projects lists %+v", tree)
	}

	l := m.listAgents(st, 2, agentView{Group: agentGroupFolder, Sort: agentSortName})
	if got := l.ids(); !slices.Equal(got, []string{"pinned", "app", "loose"}) {
		t.Fatalf("agents listed as %q", got)
	}
	if l.loose(l.groups[0]) || l.loose(l.groups[1]) || !l.loose(l.groups[2]) {
		t.Fatalf("groups without a heading are not those in no project: %+v", l.groups)
	}
	if where := l.where["loose"]; where != "" {
		t.Fatalf("its row says it is in %q", where)
	}

	signal.Update(m.Prefs, func(p prefs) prefs { p.AgentGroup = agentGroupFolder; return p })
	for name, draw := range map[string]func() ggui.Widget{
		"agents":   func() ggui.Widget { return agentsPanel(m, st, 2) },
		"projects": func() ggui.Widget { return projectsPanel(m, st, 2) },
	} {
		p := ggui.ProbeBuilder(draw, ggui.Sz(320, 700))
		p.Frame()
		drawn := p.Semantics().String()
		p.Close()
		if !strings.Contains(drawn, "app") {
			t.Errorf("the %s lack the project:\n%s", name, drawn)
		}
		for _, not := range []string{"Experimental", "No project", filepath.Base(home)} {
			if strings.Contains(drawn, not) {
				t.Errorf("the %s say %q:\n%s", name, not, drawn)
			}
		}
	}

	m.setScope(scopeKey{Section: appKey})
	m.syncScopeToTab("loose", true)
	if got := m.chrome.peekScope().scopeKey; got != (scopeKey{}) {
		t.Fatalf("showing it scopes the space to %+v", got)
	}
}

// The home folder added to the sidebar by hand is a project like any other,
// until it is removed; the folders inside it stay their own, in their spaces.
func TestHomeFolderAddedIsAProject(t *testing.T) {
	home := setHome(t)
	m := noProjectModel(t)
	in := func(id, dir string) *protocol.SessionInfo {
		return &protocol.SessionInfo{Id: id, Name: id, NodeId: "local", Agent: "claude", Project: dir, State: protocol.StateRunning, Status: protocol.AgentIdle}
	}
	chat, note, app := in("chat", home), in("note", filepath.Join(home, "notes")), in("app", "/w/app")
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{chat, note, app})
	m.keepProjects(m.sessions.peekList()) // as the sidebar keeps the folders of sessions
	homeKey, notesKey := sectionID(nil, chat), sectionID(nil, note)
	signal.Set(m.Spaces, spaceList{
		Spaces: []space{{ID: "hub"}, {ID: "life", Projects: []string{notesKey}}},
		Names:  map[string]string{notesKey: "My notes"},
	})
	m.setSpace(1)
	st := newSidebarState(m)
	listed := func(space int) map[string][]string {
		out := map[string][]string{}
		for _, g := range projectsOf(m.spaceSections(st, space)) {
			ids := []string{}
			for _, s := range g.Sessions {
				ids = append(ids, s.GetId())
			}
			out[groupName(g)] = ids
		}
		return out
	}
	if _, ok := m.leavesProject("app"); !ok {
		t.Fatal("a chat cannot be taken out of its project before")
	}

	m.keepProjectFolder("local", home, "")
	m.keepProjects(m.sessions.peekList())
	if got := listed(1); !slices.Equal(got[filepath.Base(home)], []string{"chat"}) {
		t.Errorf("the space it was added in lists %v", got)
	} else if _, ok := got["My notes"]; ok {
		t.Errorf("the folder inside it moved to its space: %v", got)
	}
	if got, want := listed(2), map[string][]string{"My notes": {"note"}}; !maps.EqualFunc(got, want, slices.Equal) {
		t.Errorf("the space of the folder inside it lists %v, want %v", got, want)
	}
	// The daemon scopes agents by the projects defined, whose folders hold
	// those inside them.
	if defs := m.projectsNow(); len(defs) != 0 {
		t.Errorf("it defined projects: %+v", defs)
	}
	if got := m.sessionPlace(chat); got != filepath.Base(home) {
		t.Errorf("its chat's place is %q", got)
	}
	if got := m.chrome.peekScope().Section; got != homeKey {
		t.Errorf("the scope is %q, want it", got)
	}
	if _, ok := m.leavesProject("app"); ok {
		t.Error("a chat can be taken out into it as into no project")
	}

	m.forgetProject(fileRoot{Node: "local", Path: home})
	if got := m.sessionPlace(chat); got != "No project" {
		t.Errorf("once it is removed, its chat's place is %q", got)
	}
}

// Chats in no project are one group, whichever path of the home folder each
// was recorded with.
func TestChatsInNoProjectAreOneGroupThroughALink(t *testing.T) {
	useEnglish(t)
	home := setHome(t)
	link := filepath.Join(t.TempDir(), "home")
	if err := os.Symlink(home, link); err != nil {
		t.Skip(err)
	}
	resolvedPaths.Delete(filepath.Clean(link))
	t.Setenv("HOME", link)
	t.Setenv("USERPROFILE", link)
	switched := make(chan *protocol.SwitchSessionAgent, 4)
	m, _ := fakeDaemonModel(t, func(s *transport.Stream, env *protocol.Envelope) bool {
		if env.Type() != protocol.TypeSwitchSessionAgent {
			return false
		}
		req, _ := protocol.Body[*protocol.SwitchSessionAgent](env)
		switched <- req
		return s.Send(protocol.TypeSwitchSessionAgentResult, env.GetId(), &protocol.SwitchSessionAgentResult{
			Session: &protocol.SessionInfo{Id: req.GetSessionId(), NodeId: "local", Agent: "claude", Project: req.GetProject(), State: protocol.StateRunning},
		}) == nil
	})
	signal.Set(m.sessions.Nodes, []*protocol.Node{
		{Id: "local", Name: "mac", Source: "self", Revision: protocol.Revision},
	})
	in := func(id, dir string) *protocol.SessionInfo {
		return &protocol.SessionInfo{Id: id, Name: id, NodeId: "local", Agent: "claude", Project: dir, State: protocol.StateRunning, Status: protocol.AgentIdle}
	}
	sLink, sReal, app := in("a", link), in("b", home), in("app", "/w/app")
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{sLink, sReal, app})
	m.setAgentView(func(p *prefs) { p.AgentGroup, p.AgentSort = agentGroupFolder, agentSortName })
	l := m.listAgents(newSidebarState(m), 0, agentView{Group: agentGroupFolder, Sort: agentSortName})
	if len(l.groups) != 2 || l.loose(l.groups[0]) || !l.loose(l.groups[1]) || len(l.groups[1].IDs) != 2 {
		t.Fatalf("grouped as %+v", l.groups)
	}

	// Reordering a chat recorded under the resolved home path within the
	// combined loose group must not trigger a project move.
	p := newShortcutsProbe(t, m)
	m.post = p.Post
	p.Frame()
	rowB, ok := p.FindSemantics(ggui.RoleButton, "b")
	if !ok {
		t.Fatalf("no row b:\n%s", p.Semantics())
	}
	rowA, ok := p.FindSemantics(ggui.RoleButton, "a")
	if !ok {
		t.Fatalf("no row a:\n%s", p.Semantics())
	}
	from := rowB.Rect.Center()
	to := rowA.Rect.Center()
	p.Press(from)
	p.Frame()
	p.Move(to)
	p.Frame()
	p.Release(to)
	p.Frame()
	select {
	case req := <-switched:
		t.Fatalf("reordering within linked-home loose group triggered SwitchSessionAgent: %+v", req)
	default:
	}
	if m.moveOf("b") != nil {
		t.Fatalf("reordering within linked-home loose group started move: %+v", m.moveOf("b"))
	}

	// Adding the resolved home path twice stores a single canonical Added
	// marker, so removing it once returns chats to No project.
	m.keepProjectFolder("local", home, "")
	m.keepProjectFolder("local", home, "")
	addedCount := 0
	for _, k := range signal.Peek(m.Prefs).Projects {
		if k.Added && isHome(k.Path) {
			addedCount++
		}
	}
	if addedCount != 1 {
		t.Fatalf("expected 1 Added home marker, got %d: %+v", addedCount, signal.Peek(m.Prefs).Projects)
	}
	restore := m.forgetProjects([]fileRoot{{Node: "local", Path: filepath.Clean(link)}})
	if restore == nil {
		t.Fatal("forgetProjects returned nil restore")
	}
	if homeAdded("local", signal.Peek(m.Prefs).Projects) {
		t.Fatal("home still marked Added after removing canonical entry")
	}

	// Starting a chat in home before Undo re-keeps the folder without Added;
	// Undo must merge Added back onto that entry.
	m.keepProjects([]*protocol.SessionInfo{sLink})
	if !restore() {
		t.Fatal("restore returned false when Added needed merging")
	}
	if !homeAdded("local", signal.Peek(m.Prefs).Projects) {
		t.Fatal("Undo did not restore Added onto re-kept home folder")
	}
}

// A notification names the project of the chat it is about, and has its text
// alone for a chat in none.
func TestNotificationNamesOnlyAProject(t *testing.T) {
	home := setHome(t)
	m := noProjectModel(t)
	signal.Update(m.Prefs, func(p prefs) prefs { p.Notify = true; return p })
	host := &recordingHost{}
	m.host = host

	chat := func(dir string) *protocol.SessionInfo {
		return &protocol.SessionInfo{Id: "chat", NodeId: "local", Agent: "claude", Project: dir, State: protocol.StateRunning, Status: protocol.AgentDone}
	}
	check := func(t *testing.T, tell func(), want string) {
		t.Helper()
		host.notices = nil
		tell()
		if len(host.notices) != 1 || host.notices[0].Body != want {
			t.Errorf("notifications %+v, want one that says %q", host.notices, want)
		}
	}
	for _, tt := range []struct {
		name, dir string
		homeAdded bool
		project   string
	}{
		{name: "in a project", dir: "/w/app", project: "app"},
		{name: "in none", dir: home},
		{name: "home folder added", dir: home, homeAdded: true, project: filepath.Base(home)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			signal.Update(m.Prefs, func(p prefs) prefs {
				p.Projects = nil
				if tt.homeAdded {
					p.Projects = []keptProject{{Node: "local", Path: home, Added: true}}
				}
				return p
			})
			with := func(text string) string {
				if tt.project == "" {
					return text
				}
				return tt.project + " · " + text
			}
			s := chat(tt.dir)
			check(t, func() { m.announce(s) }, with("Finished its turn"))

			posted := func(body string) func() {
				now := chat(tt.dir)
				now.Notice = &protocol.Notice{Seq: 1, Title: "Build", Body: body}
				return func() { m.noteProgram(s, now) }
			}
			check(t, posted("All green"), with("All green"))
			check(t, posted(""), tt.project)
			check(t, posted(" \n"), tt.project)
		})
	}
}
