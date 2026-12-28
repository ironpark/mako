package gui

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
	shared "github.com/ironpark/mako/internal/wire/workspace"
)

// placed are the sessions each space lists, by section, as the sidebar has
// them: "section: ids" for each.
func placed(m *model, i int) []string {
	set := m.spacesNow()
	all := m.sectionsNow(set.spaceList, m.sessions.peekList())
	var out []string
	for _, g := range whereaboutsIn(set, all, m.sessions.rememberedParents()).groups(i, all) {
		out = append(out, g.Key+": "+strings.Join(sessionIDs(g.Sessions), " "))
	}
	return out
}

func listedIn(m *model, i int) (ids []string) {
	for _, row := range placed(m, i) {
		_, in, _ := strings.Cut(row, ": ")
		ids = append(ids, strings.Fields(in)...)
	}
	slices.Sort(ids)
	return ids
}

func wantListed(t *testing.T, when string, m *model, i int, want ...string) {
	t.Helper()
	if got := listedIn(m, i); !slices.Equal(got, want) {
		t.Errorf("%s: %s lists %v, want %v", when, m.spacesNow().spaceName(i), got, want)
	}
}

func keptKeys(ids ...string) []string {
	var out []string
	for _, id := range ids {
		out = append(out, shared.SessionKey("local", id))
	}
	return out
}

// hubAndGame has two spaces: hub, with the folder /home/me, and game, with
// nothing, and a session in /home/me for each of ids; "a<b" is a, which b
// spawned.
func hubAndGame(t *testing.T, ids ...string) *model {
	t.Helper()
	t.Setenv("MAKO_HOME", t.TempDir())
	useEnglish(t)
	m := newModel(config.Default(), "")
	signal.Set(m.Spaces, spaceList{NoAll: true, Spaces: []space{
		{ID: "hub", Name: "hub", Projects: []string{homeSection}}, {ID: "game", Name: "game"}, {ID: "third", Name: "third"},
	}})
	var list []*protocol.SessionInfo
	for _, id := range ids {
		id, parent, _ := strings.Cut(id, "<")
		list = append(list, &protocol.SessionInfo{Id: id, NodeId: "local", Agent: "claude", Project: "/home/me", State: protocol.StateRunning, ParentSessionId: parent})
	}
	signal.Set(m.sessions.Sessions, list)
	m.noteSubagentParents(list)
	m.setSpace(1)
	return m
}

var homeSection = dirKey("local", "/home/me")

func (m *model) keepFor(t *testing.T, space string, ids ...string) {
	t.Helper()
	for _, id := range ids {
		s, ok := m.session(id)
		if !ok {
			t.Fatalf("no session %s", id)
		}
		m.moveTo(space, nil, []*protocol.SessionInfo{s})
	}
}

// groupIn is the section space i lists sessions of /home/me in.
func groupIn(t *testing.T, m *model, i int) sessionGroup {
	t.Helper()
	set := m.spacesNow()
	all := m.sectionsNow(set.spaceList, m.sessions.peekList())
	groups := whereaboutsIn(set, all, nil).groups(i, all)
	at := slices.IndexFunc(groups, func(g sessionGroup) bool { return g.Key == homeSection })
	if at < 0 {
		t.Fatalf("space %d does not list the section", i)
	}
	return groups[at]
}

// A session started in a space that does not hold its folder is listed in
// that space, not in its folder's, also once the space has a project.
func TestASessionStaysInTheSpaceItWasStartedIn(t *testing.T) {
	m, opened := launchTestModel(t)
	signal.Set(m.Spaces, spaceList{NoAll: true, Spaces: []space{{ID: "hub", Projects: []string{homeSection}}, {ID: "game"}}})
	m.setSpace(2)
	p := ggui.ProbeBuilder(func() ggui.Widget { return widget.EmptyBox() }, ggui.Sz(100, 100))
	defer p.Close()
	m.post = p.Post

	m.openNewAt("local", "/home/me")
	tab := m.layout.peekActiveTab()
	p.Post(func() {
		m.startSession(tab, newSession{Agent: "claude", NodeID: "local", Project: "/home/me"}, outgoing{})
	})
	p.Frame()
	nextOpen(t, p, opened)
	probeUntil(t, p, "the session shown", func() bool { return m.sessions.peekLaunch(tab) == nil })
	const id = "s-launch-1"
	wantListed(t, "started", m, 1)
	wantListed(t, "started", m, 2, id)
	m.moveToSpace("game", "repo:github.com/me/game")
	wantListed(t, "with a project added to the space", m, 2, id)
	if got := m.spacesNow().Space; got != 2 {
		t.Errorf("space %d shown, want 2", got)
	}
	s, _ := m.session(id)
	if got := m.externalSessionLayoutKey(s, m.whereabouts()); keySpace(got) != "game" {
		t.Errorf("its tab goes to %q", got)
	}
	// Dropped on its folder's project in the other space, it goes there,
	// and its tab with it.
	m.setSpace(1)
	m.moveSession(id, sessionGroup{Key: homeSection, NodeID: "local", Project: "/home/me"})
	wantListed(t, "moved back", m, 1, id)
	wantListed(t, "moved back", m, 2)
	if got := m.spacesNow().Spaces[1]; len(got.Sessions) != 0 || !slices.Equal(got.Projects, []string{"repo:github.com/me/game"}) {
		t.Errorf("the space still keeps %+v", got)
	}
	if got := keySpace(m.findLayoutOfTab(id)); got != "hub" {
		t.Errorf("its tab is in %q, want hub", got)
	}
}

// A session is kept in the space it was asked for in, though its tab is
// closed and another space shown by the time it has started, and it does
// not take that space over.
func TestASessionKeepsTheSpaceItWasAskedForIn(t *testing.T) {
	for _, tabless := range []bool{false, true} {
		t.Run(fmt.Sprintf("tabless=%v", tabless), func(t *testing.T) {
			m, opened := launchTestModel(t)
			signal.Set(m.Spaces, spaceList{NoAll: true, Spaces: []space{{ID: "hub", Projects: []string{homeSection}}, {ID: "game"}}})
			m.setSpace(2)
			p := ggui.ProbeBuilder(func() ggui.Widget { return widget.EmptyBox() }, ggui.Sz(100, 100))
			defer p.Close()
			m.post = p.Post
			p.Post(func() {
				tab := ""
				if !tabless {
					m.openNewAt("local", "/home/me")
					tab = m.layout.peekActiveTab()
				}
				m.startSession(tab, newSession{Agent: "claude", NodeID: "local", Project: "/home/me"}, outgoing{})
				if tab != "" {
					m.closeLaunch(tab)
				}
				m.setSpace(1)
			})
			p.Frame()
			nextOpen(t, p, opened)
			probeUntil(t, p, "the session listed", func() bool { _, ok := m.session("s-launch-1"); return ok })
			wantListed(t, "started", m, 1)
			wantListed(t, "started", m, 2, "s-launch-1")
			if set := m.spacesNow(); set.Space != 1 || slices.Contains(m.layout.peekTabs(), "s-launch-1") {
				t.Errorf("space %d shown with tabs %v: the session took it over", set.Space, m.layout.peekTabs())
			}
			if got := keySpace(m.findLayoutOfTab("s-launch-1")); got != "game" {
				t.Errorf("its tab is in %q, want game", got)
			}
		})
	}
}

// Every contestant of a race is kept in the space it was started in, the
// first too, which takes the tab's place.
func TestARaceKeepsTheSpaceItWasStartedIn(t *testing.T) {
	m, _ := fakeDaemonModel(t, func(s *transport.Stream, env *protocol.Envelope) bool {
		if env.Type() != protocol.TypeOpenSession {
			return false
		}
		req, _ := protocol.Body[*protocol.OpenSession](env)
		return s.Send(protocol.TypeSessionInfo, env.GetId(), &protocol.SessionInfo{
			Id: "race-" + req.GetAgent(), NodeId: "local", Agent: req.GetAgent(), Project: req.GetProject(), State: protocol.StateRunning,
		}) == nil
	})
	signal.Set(m.Spaces, spaceList{NoAll: true, Spaces: []space{{ID: "hub", Projects: []string{homeSection}}, {ID: "game"}}})
	m.setSpace(2)
	p := ggui.ProbeBuilder(func() ggui.Widget { return widget.EmptyBox() }, ggui.Sz(100, 100))
	defer p.Close()
	m.post = p.Post
	p.Post(func() {
		m.startRace("", newSession{Agent: "claude", RaceTargets: []string{"claude", "codex"}, NodeID: "local", Project: "/home/me"}, outgoing{})
		m.setSpace(1)
	})
	p.Frame()
	probeUntil(t, p, "both started", func() bool { return len(m.sessions.peekList()) == 2 })
	wantListed(t, "raced", m, 1)
	wantListed(t, "raced", m, 2, "race-claude", "race-codex")
}

// What is made from a session, by a branch, rewind or fork, is listed where
// that is, and shown in the window it was asked for in.
func TestASessionMadeFromAnotherIsListedWithIt(t *testing.T) {
	made := &protocol.SessionInfo{Id: "made", NodeId: "local", Agent: "claude", Project: "/home/me", State: protocol.StateRunning}
	opens := map[string]func(m *model, o origin){
		"branch": func(m *model, o origin) { m.openBranchedSession(o, made, "", "") },
		"rewind": func(m *model, o origin) { m.openRewoundSession(o, made, "again") },
	}
	for name, open := range opens {
		t.Run(name, func(t *testing.T) {
			m := hubAndGame(t, "lead", "other")
			m.keepFor(t, "game", "lead")
			m.setSpace(2)
			m.selectSession("lead")
			open(m, m.originFrom("lead"))
			wantListed(t, "of a kept one", m, 2, "lead", "made")
			if m.layout.peekActiveTab() != "made" || m.spacesNow().Space != 2 {
				t.Errorf("%s shown in space %d", m.layout.peekActiveTab(), m.spacesNow().Space)
			}
		})
		t.Run(name+" in a Space window", func(t *testing.T) {
			m := hubAndGame(t, "lead", "other")
			m.keepFor(t, "game", "lead")
			m.selectSession("other")
			sw := m.openSpaceWindow("game")
			m.spaceWindowSelectSession(sw, "lead")
			open(m, m.originFrom("lead"))
			wantListed(t, "in its window", m, 2, "lead", "made")
			if got := m.spaceWindowActiveTab(sw); got != "made" {
				t.Errorf("the Space window shows %q", got)
			}
			if got := m.layout.peekActiveTab(); got != "other" {
				t.Errorf("the main window shows %q", got)
			}
		})
	}
}

// The agents a kept session starts are listed with it, those of others stay
// with their section.
func TestAKeptSessionTakesItsSubagents(t *testing.T) {
	m := hubAndGame(t, "other", "lead", "sub<lead", "deep<sub")
	m.keepFor(t, "game", "lead")
	wantListed(t, "kept", m, 1, "other")
	wantListed(t, "kept", m, 2, "deep", "lead", "sub")
	wantListed(t, "every session", m, allSpace, "deep", "lead", "other", "sub")
	if got, want := m.spacesNow().Spaces[1].Sessions, keptKeys("lead"); !slices.Equal(got, want) {
		t.Errorf("game keeps %q, want %q", got, want)
	}
	// A session of the same ID on another node is not the one kept.
	list := append(m.sessions.peekList(), &protocol.SessionInfo{Id: "far", NodeId: "remote", Project: "/r", ParentSessionId: "lead"})
	signal.Set(m.sessions.Sessions, list)
	wantListed(t, "a parent of the same ID elsewhere", m, 2, "deep", "lead", "sub")
	for _, sec := range sectionsOf(m.sectionsNow(m.spacesNow().spaceList, list), m.spacesNow().spaceList) {
		if strings.Contains(sec.Key, "lead") {
			t.Errorf("the settings list %q as a project", sec.Key)
		}
	}
}

// A subagent stays where it is once those between it and the kept one have
// ended, and still when nothing but the workspace remembers them.
func TestSubagentsOutliveTheKeptSession(t *testing.T) {
	m := hubAndGame(t, "lead", "sub<lead", "deep<sub")
	m.keepFor(t, "game", "lead")
	left := m.sessions.peekList()[2:]
	signal.Set(m.sessions.Sessions, left)
	now, live := time.Now(), map[string]bool{"local": true}
	poll := func(live map[string]bool) {
		m.noteSubagentParents(left)
		m.pruneSubagentParents(left, nil, nil)
		m.tidyKeptSessions(left, live, now)
	}
	poll(live)
	wantListed(t, "just ended", m, 2, "deep")
	if got := m.spacesNow().Spaces[1].Sessions; !slices.Equal(got, keptKeys("lead")) {
		t.Fatalf("let go of too early: %q", got)
	}
	now = now.Add(leftoverAfter)
	poll(live)
	if got := m.spacesNow().Spaces[1].Sessions; !slices.Equal(got, keptKeys("deep")) {
		t.Fatalf("game keeps %q, want deep in lead's place", got)
	}
	m.sessions.clearTransientLifecycle()
	wantListed(t, "after a restart", m, 2, "deep")
	left = nil
	signal.Set(m.sessions.Sessions, left)
	poll(live)
	now = now.Add(time.Hour)
	poll(nil)
	if got := m.spacesNow().Spaces[1].Sessions; len(got) != 1 {
		t.Fatal("let go of a session whose node is out of reach")
	}
	poll(live)
	now = now.Add(leftoverAfter)
	poll(live)
	if got := m.spacesNow().Spaces[1].Sessions; len(got) != 0 {
		t.Fatalf("still keeps %q", got)
	}
}

// A kept session that is gone is let go of only once each of those it
// spawned is listed, or gone for good too: whichever is missing meanwhile,
// ended in turn or on a node out of reach, all stay in its space.
func TestAKeptSessionWaitsForThoseItSpawned(t *testing.T) {
	type poll struct {
		at     time.Duration
		listed string // IDs
		live   string // nodes
		kept   string // IDs, after it
	}
	const s = time.Second
	for name, tc := range map[string]struct {
		sessions []string // "id@node<parent"
		polls    []poll
	}{
		"one between ends later": {[]string{"lead@a", "sub@a<lead", "deep@a<sub"}, []poll{
			{0, "sub deep", "a", "lead"},
			{20 * s, "deep", "a", "lead"},
			{31 * s, "deep", "a", "lead"},
			{51 * s, "deep", "a", "deep"},
			{90 * s, "deep", "a", "deep"},
		}},
		"one between comes back": {[]string{"lead@a", "sub@a<lead", "deep@a<sub"}, []poll{
			{0, "sub deep", "a", "lead"},
			{20 * s, "deep", "a", "lead"},
			{31 * s, "deep", "a", "lead"},
			{40 * s, "sub deep", "a", "sub"},
		}},
		"a child's node is out of reach": {[]string{"lead@a", "far@b<lead"}, []poll{
			{0, "", "a", "lead"},
			{31 * s, "", "a", "lead"},
			{3600 * s, "", "a", "lead"},
			{3601 * s, "far", "a b", "far"},
		}},
		"a grandchild's node is out of reach": {[]string{"lead@a", "sub@a<lead", "far@b<sub"}, []poll{
			{0, "", "a", "lead"},
			{3600 * s, "", "a", "lead"},
			{3601 * s, "far", "a b", "far"},
		}},
		"a child's node comes back without it": {[]string{"lead@a", "far@b<lead"}, []poll{
			{0, "", "a", "lead"},
			{60 * s, "", "a", "lead"},
			{61 * s, "", "a b", "lead"},
			{92 * s, "", "a b", ""},
		}},
	} {
		t.Run(name, func(t *testing.T) {
			m := hubAndGame(t)
			byID := map[string]*protocol.SessionInfo{}
			var all []*protocol.SessionInfo
			for _, spec := range tc.sessions {
				spec, parent, _ := strings.Cut(spec, "<")
				id, node, _ := strings.Cut(spec, "@")
				byID[id] = &protocol.SessionInfo{Id: id, NodeId: node, Agent: "claude", Project: "/w", State: protocol.StateRunning, ParentSessionId: parent}
				if parent != "" {
					byID[id].ParentNodeId = byID[parent].GetNodeId()
				}
				all = append(all, byID[id])
			}
			signal.Set(m.sessions.Sessions, all)
			start := time.Now()
			m.dropLeftoverTabs(all, map[string]bool{"a": true, "b": true}, start)
			m.keepFor(t, "game", "lead")
			for _, p := range tc.polls {
				var list []*protocol.SessionInfo
				for _, id := range strings.Fields(p.listed) {
					list = append(list, byID[id])
				}
				live := map[string]bool{}
				for _, node := range strings.Fields(p.live) {
					live[node] = true
				}
				signal.Set(m.sessions.Sessions, list)
				m.dropLeftoverTabs(list, live, start.Add(p.at))
				m.tidyKeptSessions(list, live, start.Add(p.at))
				var want []string
				for _, id := range strings.Fields(p.kept) {
					want = append(want, shared.KeyOf(byID[id]))
				}
				if got := m.spacesNow().Spaces[1].Sessions; !slices.Equal(got, want) {
					t.Fatalf("at %v game keeps %q, want %q", p.at, got, want)
				}
				ids := strings.Fields(p.listed)
				slices.Sort(ids)
				wantListed(t, fmt.Sprint("at ", p.at), m, 2, ids...)
			}
			// What is gone for good is not remembered either.
			signal.Set(m.sessions.Sessions, nil)
			for _, at := range []time.Duration{2 * time.Hour, 3 * time.Hour, 4 * time.Hour} {
				m.dropLeftoverTabs(nil, map[string]bool{"a": true, "b": true}, start.Add(at))
				m.tidyKeptSessions(nil, map[string]bool{"a": true, "b": true}, start.Add(at))
			}
			if n := len(m.sessions.subagentParents); n != 0 || len(m.spacesNow().Spaces[1].Sessions) != 0 {
				t.Errorf("%d parents remembered, game keeps %q", n, m.spacesNow().Spaces[1].Sessions)
			}
		})
	}
}

// A session killed here is kept as long as it can be brought back, and is
// kept again if another window let go of it.
func TestAKilledSessionComesBackToItsSpace(t *testing.T) {
	m, p, _ := undoCloseRig(t, "s1", "s2")
	s, _ := m.session("s1")
	home := sectionID(nil, s)
	signal.Set(m.Spaces, spaceList{NoAll: true, Spaces: []space{{ID: "hub", Projects: []string{home}}, {ID: "game"}}})
	m.keepFor(t, "game", "s1")
	keys := m.spacesNow().Spaces[1].Sessions
	if len(keys) != 1 {
		t.Fatalf("game keeps %q", keys)
	}
	killAndWait(t, m, p, "s1")
	now, live := time.Now(), map[string]bool{s.GetNodeId(): true}
	m.tidyKeptSessions(nil, live, now)
	m.tidyKeptSessions(nil, live, now.Add(time.Hour))
	if got := m.spacesNow().Spaces[1].Sessions; !slices.Equal(got, keys) {
		t.Fatalf("let go of while it can come back: %q", got)
	}
	m.updateSpace("game", func(sp *space) { sp.Sessions = nil })
	pressUndoClose(p)
	probeUntil(t, p, "s1 back", func() bool { return len(m.spacesNow().Spaces[1].Sessions) > 0 })
	if got := m.spacesNow().Spaces[1].Sessions; !slices.Equal(got, keys) {
		t.Fatalf("game keeps %q, want %q", got, keys)
	}
}

// A subagent dropped on its section's project leaves the kept session that
// spawned it, and goes back to it when dropped there.
func TestASubagentMovesApartFromItsParent(t *testing.T) {
	m := hubAndGame(t, "lead", "sub<lead", "deep<sub")
	m.keepFor(t, "game", "lead")
	m.moveSession("sub", groupIn(t, m, 1))
	wantListed(t, "sub dropped on the project", m, 1, "deep", "sub")
	wantListed(t, "sub dropped on the project", m, 2, "lead")
	m.setSpace(2)
	m.moveSession("sub", groupIn(t, m, 2))
	wantListed(t, "dropped back", m, 2, "deep", "lead", "sub")
	if got := m.spacesNow().Spaces; len(got[0].Sessions) != 0 || !slices.Equal(got[1].Sessions, keptKeys("lead")) {
		t.Errorf("hub keeps %q and game %q, want lead alone", got[0].Sessions, got[1].Sessions)
	}
}

// A project whose sessions are all in other spaces is not offered for
// removal, as they still run in it.
func TestAProjectWithSessionsElsewhereIsNotRemoved(t *testing.T) {
	m := hubAndGame(t, "lead")
	signal.Update(m.Prefs, func(p prefs) prefs {
		p.Projects = []keptProject{{fileRoot: fileRoot{Node: "local", Path: "/home/me"}}}
		return p
	})
	offers := func(g sessionGroup) bool {
		p := ggui.ProbeBuilder(func() ggui.Widget {
			return ui.ContextMenuFunc(widget.Text("project"), func() []ui.MenuEntry { return projectMenu(m, g, "me") })
		}, ggui.Sz(500, 600))
		defer p.Close()
		p.Frame()
		p.ClickButton(ggui.Pt(10, 10), ggui.MouseButtonRight)
		for range 3 {
			p.Frame()
		}
		if !strings.Contains(p.Semantics().String(), T("Rename project…")) {
			t.Fatalf("no menu opened:\n%s", p.Semantics())
		}
		return strings.Contains(p.Semantics().String(), T("Remove from sidebar"))
	}
	m.keepFor(t, "game", "lead")
	g := groupIn(t, m, 1)
	if len(g.Sessions) != 0 || g.Elsewhere != 1 {
		t.Fatalf("hub lists %v with %d elsewhere", sessionIDs(g.Sessions), g.Elsewhere)
	}
	if offers(g) {
		t.Error("offers to remove a project with a session in another space")
	}
	signal.Set(m.sessions.Sessions, nil)
	if !offers(groupIn(t, m, 1)) {
		t.Error("does not offer to remove a project with none")
	}
}

// A session is placed by the owners a project's folders are set to have,
// as its section is, though it says none itself.
func TestASessionIsPlacedByItsProjectsOwners(t *testing.T) {
	m := hubAndGame(t)
	def := project{ID: "p", Name: "P", Roots: []projectRoot{{ID: "r", Owner: "github.com/org", Locations: []fileRoot{{Node: "local", Path: "/w/p"}}}}}
	signal.Set(m.Spaces, spaceList{NoAll: true, Projects: []project{def}, Spaces: []space{{ID: "a"}, {ID: "b", Owners: []string{"github.com/ORG"}}}})
	s := &protocol.SessionInfo{Id: "s", NodeId: "local", Project: "/w/p/src", State: protocol.StateRunning}
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{s})
	wantListed(t, "by its owner", m, 2, "s")
	if got := m.whereabouts().of(s); got != 2 {
		t.Errorf("placed in space %d, listed in 2", got)
	}
	m.keepFor(t, "a", "s")
	wantListed(t, "kept in the default space", m, 1, "s")
	m.keepFor(t, "b", "s")
	if sp := m.spacesNow().Spaces; len(sp[0].Sessions)+len(sp[1].Sessions) != 0 {
		t.Errorf("kept in its own space: %+v", sp)
	}
}

// Moving a section a space only lists for the sessions kept there moves
// those alone.
func TestMovingALentSectionMovesItsSessionsAlone(t *testing.T) {
	m := hubAndGame(t, "lead", "sub<lead", "other")
	m.keepFor(t, "game", "lead")
	was := m.spacesNow().Spaces
	m.moveGroupsTo(2, "me", groupIn(t, m, 2))
	wantListed(t, "moved", m, 1, "other")
	wantListed(t, "moved", m, 2)
	wantListed(t, "moved", m, 3, "lead", "sub")
	if got := m.spacesNow().Spaces; !slices.Equal(got[0].Projects, was[0].Projects) || !slices.Equal(got[2].Sessions, keptKeys("lead")) {
		t.Errorf("spaces %+v", got)
	}
	m.newSpaceOf("new", nil, groupIn(t, m, 3))
	wantListed(t, "in a new space", m, 1, "other")
	wantListed(t, "in a new space", m, 4, "lead", "sub")
}

// A project that arrives where a session of it is kept takes the session
// in, so that the next move, from the settings too, takes both.
func TestAProjectTakesInTheSessionsKeptWhereItArrives(t *testing.T) {
	m := hubAndGame(t, "lead", "other")
	m.keepFor(t, "game", "lead")
	before := m.spacesNow().Spaces
	m.moveSections("game", "me", homeSection)
	undo := m.undoMove(before, []string{homeSection})
	wantListed(t, "arrived", m, 2, "lead", "other")
	if got := m.spacesNow().Spaces[1].Sessions; len(got) != 0 {
		t.Errorf("game still keeps %q", got)
	}
	m.moveSections("third", "me", homeSection)
	wantListed(t, "moved on", m, 3, "lead", "other")
	undo()
	wantListed(t, "undone", m, 1, "other")
	wantListed(t, "undone", m, 2, "lead")

	// Kept where its section came to be by other means, it goes along too.
	m.updateSpaces(func(spaces []space) []space { return placeSections(spaces, "game", homeSection) })
	m.moveSections("third", "me", homeSection)
	wantListed(t, "moved on after a sync", m, 3, "lead", "other")
}

// Undoing the move of a section leaves a session of it moved since where it
// went, and puts back one that was not.
func TestUndoLeavesASessionMovedSince(t *testing.T) {
	m := hubAndGame(t, "s", "stays", "other")
	m.keepFor(t, "game", "s", "stays")
	before := m.spacesNow().Spaces
	m.moveSections("game", "me", homeSection)
	undo := m.undoMove(before, []string{homeSection})
	m.keepFor(t, "third", "s")
	undo()
	wantListed(t, "undone", m, 1, "other")
	wantListed(t, "undone", m, 2, "stays")
	wantListed(t, "undone", m, 3, "s")
}

// The tabs of those a kept session spawned go with it to another space, and
// back with the undo.
func TestTabsMoveWithTheSessionThatSpawnedThem(t *testing.T) {
	m := hubAndGame(t, "lead", "sub<lead", "deep<sub", "other")
	for _, id := range []string{"lead", "sub", "deep", "other"} {
		m.selectSession(id)
	}
	want := func(when, space string) {
		t.Helper()
		for _, id := range []string{"lead", "sub", "deep"} {
			if got := spacesOfTab(m, id); !slices.Equal(got, []string{space}) {
				t.Errorf("%s: %s has tabs in %v, want %s alone", when, id, got, space)
			}
		}
		if got := spacesOfTab(m, "other"); !slices.Equal(got, []string{"hub"}) {
			t.Errorf("%s: other has tabs in %v", when, got)
		}
	}
	m.keepFor(t, "game", "lead")
	want("kept", "game")
	before := m.spacesNow().Spaces
	m.keepFor(t, "third", "lead")
	undo := m.undoMove(before, nil)
	want("moved on", "third")
	undo()
	want("undone", "game")
}

// spacesOfTab are the spaces of the layouts that have tab id, one for each.
func spacesOfTab(m *model, id string) (in []string) {
	for _, key := range append(keysOf(m.ws.layouts), m.ws.layoutKey) {
		if m.peekLayoutForKey(key).groupOf(id) != nil {
			in = append(in, keySpace(key))
		}
	}
	return in
}

// Undoing a change of the projects, or the deletion of a space, leaves the
// sessions kept since then where they are.
func TestUndoLeavesSessionsKeptSince(t *testing.T) {
	m := hubAndGame(t, "lead", "late")
	m.keepFor(t, "game", "lead")
	undo := m.deleteSpace(1)
	wantListed(t, "deleted", m, 1, "late", "lead")
	m.keepFor(t, "third", "late")
	undo()
	wantListed(t, "undone", m, 2, "lead")
	wantListed(t, "undone", m, 3, "late")

	m = hubAndGame(t, "lead", "late")
	m.keepFor(t, "game", "lead")
	p := ggui.ProbeBuilder(func() ggui.Widget { return widget.Box(m.toaster.Widget()).Size(600, 400) }, ggui.Sz(600, 400))
	defer p.Close()
	p.Frame()
	m.changeProjects("Changed", nil, func(l spaceList) spaceList {
		l.Projects = append(l.Projects, project{ID: "p", Name: "P", Roots: []projectRoot{{ID: "r", Locations: []fileRoot{{Node: "local", Path: "/else"}}}}})
		return l
	})
	m.keepFor(t, "game", "late")
	for range 5 {
		p.Frame()
	}
	btn, ok := p.Semantics().Find(ggui.RoleButton, T("Undo"))
	if !ok {
		t.Fatalf("no Undo:\n%s", p.Semantics())
	}
	p.Click(btn.Rect.Center())
	p.Frame()
	if len(m.projectsNow()) != 0 {
		t.Fatal("not undone")
	}
	wantListed(t, "projects undone", m, 2, "late", "lead")
}

// A poll that finds a session before it is kept opens its tab with its
// section's, on screen or not; kept, the session has the one tab.
func TestATabOpenedEarlyMovesWithItsSession(t *testing.T) {
	for _, shown := range []int{1, 3} {
		m := hubAndGame(t)
		m.setSpace(shown)
		m.showProjectTabs(scopeKey{Section: homeSection})
		live := map[string]bool{"local": true}
		m.adoptExternalSessions(nil, live)
		s := &protocol.SessionInfo{Id: "s", NodeId: "local", Agent: "claude", Project: "/home/me", State: protocol.StateRunning}
		signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{s})
		m.adoptExternalSessions([]*protocol.SessionInfo{s}, live)
		if got := keySpace(m.findLayoutOfTab("s")); got != "hub" {
			t.Fatalf("adopted in %q", got)
		}
		m.opened(origin{space: "game", shown: "game"}, s)
		m.showOpened(origin{space: "game", shown: "game"}, s)
		if in := spacesOfTab(m, "s"); !slices.Equal(in, []string{"game"}) {
			t.Errorf("with space %d shown, tabs in %v, want game alone", shown, in)
		}
	}
}

// A session started in a tab among another project's has the one tab once it
// has started, though a poll found it first and wherever its tab was: with
// its own project's, or in the pane it was asked for in, if that is in a
// window of its own.
func TestASessionStartedAmongAnotherProjectsTabsHasOneTab(t *testing.T) {
	for _, where := range []string{"main", "space", "pane"} {
		t.Run(where, func(t *testing.T) {
			m := hubAndGame(t)
			elsewhere := &protocol.SessionInfo{Id: "o", NodeId: "local", Agent: "claude", Project: "/home/other", State: protocol.StateRunning}
			s := &protocol.SessionInfo{Id: "s", NodeId: "local", Agent: "claude", Project: "/home/me", State: protocol.StateRunning}
			other := layoutKey("game", projectContext(sectionID(nil, elsewhere)))
			home := layoutKey("game", projectContext(homeSection))
			live := map[string]bool{"local": true}
			signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{elsewhere})
			m.keepFor(t, "game", "o")
			m.adoptExternalSessions(m.sessions.peekList(), live)
			m.setSpace(2)
			m.selectSession("o")
			tab, _ := m.newLaunch(newSession{Agent: "claude", NodeID: "local", Project: "/home/me"})
			if got := m.findLayoutOfTab(tab); got != other {
				m.closeTab(tab)
				m.showProjectTabs(scopeKey{Section: sectionID(nil, elsewhere)})
				m.showTab(tab)
			}
			if got := m.findLayoutOfTab(tab); got != other {
				t.Fatalf("the new session's tab is in %q", got)
			}
			o := m.originOf(tab)
			m.setSpace(1)
			m.showProjectTabs(scopeKey{Section: homeSection})
			var sw *spaceWindowState
			want := home
			switch where {
			case "space":
				sw = m.openSpaceWindow("game")
				m.spaceWindowSelectSession(sw, "o")
			case "pane":
				ref := paneRef{Key: other, GroupID: m.peekLayoutForKey(other).groupOf(tab).ID}
				signal.Set(m.layout.DetachedPanes, map[paneRef]bool{ref: true})
				want = other
			}

			list := []*protocol.SessionInfo{elsewhere, s}
			signal.Set(m.sessions.Sessions, list)
			m.adoptExternalSessions(list, live)
			if got := spacesOfTab(m, "s"); !slices.Equal(got, []string{"hub"}) {
				t.Fatalf("adopted in %v", got)
			}
			m.opened(o, s)
			m.showStarted(o, s)

			if in := spacesOfTab(m, "s"); !slices.Equal(in, []string{"game"}) || m.findLayoutOfTab("s") != want {
				t.Errorf("tabs in %v, one in %q, want one in %q", in, m.findLayoutOfTab("s"), want)
			}
			if m.findLayoutOfTab(tab) != "" || m.sessions.peekLaunch(tab) != nil {
				t.Error("the new session's tab is still there")
			}
			if m.findLayoutOfTab("o") != other {
				t.Errorf("the other project's tab went to %q", m.findLayoutOfTab("o"))
			}
			if got := m.spacesNow().Space; got != 1 {
				t.Errorf("the main window went to space %d", got)
			}
			if sw != nil && m.peekSpaceWindowActiveTab(sw) != "s" {
				t.Errorf("the Space window shows %q", m.peekSpaceWindowActiveTab(sw))
			}
			if where == "main" {
				m.setSpace(2)
				m.selectSession("s")
				if in := spacesOfTab(m, "s"); len(in) != 1 {
					t.Errorf("selected, it has tabs in %v", in)
				}
			}
		})
	}
}

func keysOf(layouts map[string]*layoutNode) (keys []string) {
	for key := range layouts {
		keys = append(keys, key)
	}
	return keys
}

// The main window's inbox goes to the space that lists the session, unless
// it shows every one, or that space has a window of its own.
func TestTheInboxGoesToTheSessionsSpace(t *testing.T) {
	m := hubAndGame(t, "lead", "other")
	m.keepFor(t, "game", "lead")
	m.selectSession("other")
	m.openInboxSession(nil, "lead", false)
	if set := m.spacesNow(); set.Space != 2 || m.layout.peekActiveTab() != "lead" {
		t.Errorf("space %d shows %q", set.Space, m.layout.peekActiveTab())
	}
	m.setSpace(1)
	m.selectSession("other")
	sw := m.openSpaceWindow("game")
	m.openInboxSession(nil, "lead", false)
	if set := m.spacesNow(); set.Space != 1 || m.spaceWindowActiveTab(sw) != "lead" {
		t.Errorf("space %d, its window shows %q", set.Space, m.spaceWindowActiveTab(sw))
	}
	signal.Update(m.Spaces, func(l spaceList) spaceList { l.NoAll = false; return l })
	m.setSpace(allSpace)
	m.openInboxSession(nil, "lead", false)
	if set := m.spacesNow(); set.Space != allSpace || m.layout.peekActiveTab() != "lead" {
		t.Errorf("of every session: space %d shows %q", set.Space, m.layout.peekActiveTab())
	}
}

// Whatever is moved where, what was moved is listed there, sessions moved
// alone leave the others that are not theirs where they were, every session
// is listed once, none is kept needlessly, and Undo puts all back.
func TestMovesBetweenSpacesHold(t *testing.T) {
	seed := uint64(time.Now().UnixNano())
	r := rand.New(rand.NewPCG(seed, 1))
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	for round := range 60 {
		sections := []string{dirKey("local", "/a"), dirKey("local", "/b")}
		var list []*protocol.SessionInfo
		for i := range 7 {
			s := &protocol.SessionInfo{Id: fmt.Sprint("s", i), NodeId: "local", Project: []string{"/a", "/b"}[r.IntN(2)], State: protocol.StateRunning}
			if i > 0 && r.IntN(2) == 0 {
				s.ParentSessionId = fmt.Sprint("s", r.IntN(i))
			}
			list = append(list, s)
		}
		signal.Set(m.sessions.Sessions, list)
		signal.Set(m.Spaces, spaceList{Spaces: []space{{ID: "x"}, {ID: "y"}, {ID: "z"}}})
		where := func() (out []int) {
			w := m.whereabouts()
			for _, s := range list {
				out = append(out, w.of(s))
			}
			return out
		}
		for step := range 12 {
			before, was := m.spacesNow().Spaces, where()
			to := r.IntN(3)
			fail := func(why string) {
				t.Fatalf("seed %d, round %d, step %d, to %d: %s\n%+v\n%v\n%+v\n%v", seed, round, step, to+1, why, before, was, m.spacesNow().Spaces, where())
			}
			if r.IntN(2) == 0 {
				sec := sections[r.IntN(2)]
				home := m.whereabouts().homes[sec]
				m.moveToSpace(before[to].ID, sec)
				for i, s := range list {
					if now := where()[i]; sectionID(nil, s) == sec && was[i] == home && now != to+1 {
						fail(s.GetId() + " did not go with its section")
					}
				}
			} else {
				i := r.IntN(len(list))
				m.moveTo(before[to].ID, nil, list[i:i+1])
				now := where()
				if now[i] != to+1 {
					fail(list[i].GetId() + " did not move")
				}
				for j, s := range list {
					if s.GetParentSessionId() == "" && j != i && now[j] != was[j] {
						fail(s.GetId() + " moved too")
					}
				}
			}
			w, seen := m.whereabouts(), map[string]bool{}
			for _, sp := range m.spacesNow().Spaces {
				for _, key := range sp.Sessions {
					if seen[key] {
						fail(key + " kept twice")
					}
					seen[key] = true
				}
			}
			for i := 1; i <= 3; i++ {
				for _, id := range listedIn(m, i) {
					s, _ := m.session(id)
					if w.of(s) != i {
						fail(id + " listed where it is not")
					}
				}
			}
			if n := len(listedIn(m, 1)) + len(listedIn(m, 2)) + len(listedIn(m, 3)); n != len(list) {
				fail(fmt.Sprint(n, " listed"))
			}
			if r.IntN(3) == 0 {
				m.undoMove(before, sections)()
				if !slices.Equal(where(), was) {
					fail("not undone")
				}
			}
		}
	}
}

// Undoing the close of a kept session while viewing another space switches to
// its space and puts its tab there, not in the space the window was showing.
func TestUndoCloseOfAKeptSessionOpensInItsSpace(t *testing.T) {
	m, p, _ := undoCloseRig(t, "s1", "s2")
	home := dirKey("n1", "/w/home")
	for _, id := range []string{"s1", "s2"} {
		if s, ok := m.session(id); ok {
			s.NodeId, s.Project = "n1", "/w/home"
		}
	}
	signal.Set(m.Spaces, spaceList{
		NoAll: true,
		Spaces: []space{
			{ID: "hub", Projects: []string{home}},
			{ID: "game", Sessions: []string{shared.SessionKey("n1", "s1")}},
		},
	})
	m.setSpace(2)
	m.selectSession("s1")
	killAndWait(t, m, p, "s1")

	m.setSpace(1)
	m.selectSession("s2")
	// Invoke reopen directly: off macOS, s2's focused terminal keeps Ctrl+Z.
	m.reopenClosedSession()
	probeUntil(t, p, "s1 restored", func() bool {
		_, ok := m.session("s1")
		return ok && m.layout.peekActiveTab() == "s1"
	})
	if got := m.spacesNow().Space; got != 2 {
		t.Fatalf("active space = %d, want 2 (game)", got)
	}
	if got := keySpace(m.ws.layoutKey); got != "game" {
		t.Fatalf("active layout key = %q, want game", m.ws.layoutKey)
	}
	if held := m.layoutsOfTab("hub", "s1"); len(held) != 0 {
		t.Fatalf("hub still holds s1 tab in %v", held)
	}
}

// A launch tab detached from the main window's current layout is replaced in
// place in its detached pane, deduplicating any early-poll-adopted tab.
func TestDetachedLaunchOnActiveMainLayoutReplacesInPlace(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	home, other := dirKey("local", "/home"), dirKey("local", "/other")
	signal.Set(m.Spaces, spaceList{
		NoAll: true,
		Spaces: []space{
			{ID: "hub", Projects: []string{home}},
			{ID: "game", Projects: []string{other}},
		},
	})
	m.setSpace(2)
	otherKey := layoutKey("game", projectContext(other))
	m.showLayout(otherKey)

	m.openNewAt("local", "/home")
	tab := m.layout.peekActiveTab()
	m.editLayoutForKey(otherKey, func(root *layoutNode) int {
		root.split(tab, root.groups()[0].ID, dropRight)
		return 0
	})
	detachedGroup := m.layout.peekTree().groupOf(tab)
	if detachedGroup == nil {
		t.Fatal("launch tab missing after split")
	}
	detachedRef := paneRef{Key: otherKey, GroupID: detachedGroup.ID}
	signal.Set(m.layout.DetachedPanes, map[paneRef]bool{detachedRef: true})
	o := m.originOf(tab)

	// Simulate early poll adoption before Open completes.
	info := &protocol.SessionInfo{Id: "s-det", NodeId: "local", Project: "/home", Agent: "claude", State: protocol.StateRunning}
	m.sessions.appendIfMissing(info)
	m.activateTabInKey(layoutKey("game", projectContext(home)), 0, "s-det")

	m.opened(o, info)
	m.showStarted(o, info)

	if g := m.peekLayoutForKey(otherKey).groupOf("s-det"); g == nil || g.ID != detachedGroup.ID {
		t.Fatalf("detached pane lost s-det: group=%v want %d", g, detachedGroup.ID)
	}
	if held := m.layoutsOfTab("game", "s-det"); !slices.Equal(held, []string{otherKey}) {
		t.Fatalf("game layouts holding s-det = %v, want [%s]", held, otherKey)
	}
}

// Undoing a space deletion moves fallback tabs of its kept sessions back out
// of the home space while leaving sessions moved elsewhere untouched.
func TestUndoDeleteSpaceReconcilesKeptSessionTabs(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	home := dirKey("local", "/home")
	s1 := &protocol.SessionInfo{Id: "s1", NodeId: "local", Project: "/home", State: protocol.StateRunning}
	s2 := &protocol.SessionInfo{Id: "s2", NodeId: "local", Project: "/home", State: protocol.StateRunning}
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{s1, s2})
	signal.Set(m.Spaces, spaceList{
		NoAll: true,
		Spaces: []space{
			{ID: "game", Sessions: []string{shared.KeyOf(s1), shared.KeyOf(s2)}},
			{ID: "hub", Projects: []string{home}},
			{ID: "third"},
		},
	})
	m.setSpace(1)
	m.selectSession("s1")

	undo := m.deleteSpace(0)
	// s1 falls back to hub and is opened there; s2 is explicitly moved to third.
	m.setSpace(1) // now hub
	m.selectSession("s1")
	m.moveTo("third", nil, []*protocol.SessionInfo{s2})
	m.setSpace(2) // third
	m.selectSession("s2")

	undo()
	if held := m.layoutsOfTab("hub", "s1"); len(held) != 0 {
		t.Fatalf("hub kept stale fallback tab for s1 in %v", held)
	}
	if held := m.layoutsOfTab("game", "s1"); len(held) != 1 {
		t.Fatalf("game missing s1 tab: %v", held)
	}
	if held := m.layoutsOfTab("third", "s2"); len(held) != 1 {
		t.Fatalf("third lost s2 tab: %v", held)
	}
	if held := m.layoutsOfTab("game", "s2"); len(held) != 0 {
		t.Fatalf("game unexpectedly took s2 tab: %v", held)
	}
}

// Whereabouts lookup, memoized spaceSections, and steady-state poll helpers
// preserve exact reactivity across session, space, and subagent-parent updates
// while avoiding per-lookup SessionKey/map allocations.
func TestWhereaboutsMemoizationAndSteadyStateAllocs(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	nodes := []*protocol.Node{{Id: "local", Name: "local", Source: "self"}}
	signal.Set(m.sessions.Nodes, nodes)

	// Build 54 sessions across 9 repositories and 3 spaces, including subagents.
	sessions := make([]*protocol.SessionInfo, 0, 54)
	for i := range 54 {
		owner := fmt.Sprintf("github.com/org%d", i%3)
		repo := fmt.Sprintf("/w/repo%d", i%9)
		remote := fmt.Sprintf("%s/repo%d", owner, i%9)
		s := &protocol.SessionInfo{
			Id:      fmt.Sprintf("s%02d", i),
			NodeId:  "local",
			Agent:   "claude",
			Project: repo,
			Repo:    repo,
			Owner:   owner,
			Remote:  remote,
			Title:   fmt.Sprintf("Task %d", i),
			State:   protocol.StateRunning,
		}
		if i%6 == 5 {
			s.ParentSessionId = fmt.Sprintf("s%02d", i-1)
		}
		sessions = append(sessions, s)
	}
	signal.Set(m.sessions.Sessions, sessions)
	signal.Set(m.Spaces, spaceList{
		Spaces: []space{
			{ID: "sp1", Name: "One", Owners: []string{"github.com/org0"}, Sessions: []string{shared.SessionKey("local", "s04")}},
			{ID: "sp2", Name: "Two", Owners: []string{"github.com/org1"}},
			{ID: "sp3", Name: "Three", Owners: []string{"github.com/org2"}},
		},
	})
	m.keepProjects(sessions)
	m.noteSubagentParents(sessions)
	live := map[string]bool{"local": true}
	now := time.Now()
	m.dropLeftoverTabs(sessions, live, now)
	m.adoptExternalSessions(sessions, live)
	m.syncTitles()

	// Verify memoized spaceSections matches fresh whereabouts calculation and
	// stays reactive to subagent parent updates.
	st := newSidebarState(m)
	for i := 0; i <= 3; i++ {
		got := signal.Untrack(func() []sessionGroup { return m.spaceSections(st, i) })
		set := m.spacesNow()
		all := m.sectionsNow(set.spaceList, sessions)
		want := whereaboutsIn(set, all, m.sessions.rememberedParents()).groups(i, all)
		if len(got) != len(want) {
			t.Fatalf("space %d: got %d groups, want %d", i, len(got), len(want))
		}
		for j := range got {
			if got[j].Key != want[j].Key || len(got[j].Sessions) != len(want[j].Sessions) || got[j].Elsewhere != want[j].Elsewhere || got[j].KeptIn != want[j].KeptIn {
				t.Fatalf("space %d group %d mismatch: got=%+v want=%+v", i, j, got[j], want[j])
			}
		}
	}

	// s05 is a subagent of kept session s04, so s05 must be listed in space 1.
	var wantSp1 []string
	for _, s := range sessions {
		if s.GetOwner() == "github.com/org0" || s.GetId() == "s04" || s.GetId() == "s05" {
			wantSp1 = append(wantSp1, s.GetId())
		}
	}
	slices.Sort(wantSp1)
	wantListed(t, "kept subagent", m, 1, wantSp1...)

	// Switching ShownSpace must NOT invalidate m.allSections or m.liveSpaceSections.
	beforeAll := signal.Untrack(func() []sessionGroup { return signal.Get(m.allSections) })
	beforeSp1 := signal.Untrack(func() []sessionGroup { return m.spaceSections(st, 1) })
	m.setSpace(2)
	afterAll := signal.Untrack(func() []sessionGroup { return signal.Get(m.allSections) })
	afterSp1 := signal.Untrack(func() []sessionGroup { return m.spaceSections(st, 1) })
	if len(beforeAll) == 0 || &beforeAll[0] != &afterAll[0] {
		t.Fatal("setSpace invalidated m.allSections")
	}
	if len(beforeSp1) == 0 || &beforeSp1[0] != &afterSp1[0] {
		t.Fatal("setSpace invalidated memoized spaceSections")
	}

	// Pinning a session must NOT invalidate m.allSections.
	signal.Update(m.Spaces, func(l spaceList) spaceList {
		l.Pinned = []string{"s00"}
		return l
	})
	afterPinAll := signal.Untrack(func() []sessionGroup { return signal.Get(m.allSections) })
	if &beforeAll[0] != &afterPinAll[0] {
		t.Fatal("pinning a session invalidated m.allSections")
	}

	// whereabouts.of must perform zero allocations (no SessionKey or seen-map allocs).
	w := m.whereabouts()
	if allocs := testing.AllocsPerRun(100, func() {
		for _, s := range sessions {
			_ = w.of(s)
		}
	}); allocs != 0 {
		t.Fatalf("whereabouts.of across 54 sessions allocated %v allocs/run, want 0", allocs)
	}

	// Steady-state keepProjects, adoptExternalSessions, dropLeftoverTabs, and
	// syncTitles must not allocate when inputs are unchanged.
	checkZeroAllocs := func(name string, fn func()) {
		t.Helper()
		fn() // warmup
		if allocs := testing.AllocsPerRun(50, fn); allocs != 0 {
			t.Fatalf("%s allocated %v allocs/run in steady state, want 0", name, allocs)
		}
	}
	checkZeroAllocs("keepProjects", func() { m.keepProjects(sessions) })
	checkZeroAllocs("adoptExternalSessions", func() { m.adoptExternalSessions(sessions, live) })
	checkZeroAllocs("dropLeftoverTabs", func() { m.dropLeftoverTabs(sessions, live, now) })
	checkZeroAllocs("syncTitles", func() { m.sessions.syncTitles(m.titleCache, now) })

	// Removing a kept parent while keeping a remembered child must stay reactive
	// when subagentParents changes (e.g. via noteSubagentParent / clearTransientLifecycle).
	subOnly := []*protocol.SessionInfo{{
		Id:      "s05",
		NodeId:  "local",
		Agent:   "claude",
		Project: "/w/repo5",
		Repo:    "/w/repo5",
		Owner:   "github.com/org2",
		Remote:  "github.com/org2/repo5",
		State:   protocol.StateRunning,
	}}
	signal.Set(m.sessions.Sessions, subOnly)
	// s05 is still remembered as child of kept s04 -> listed in space 1 (alongside space 1's kept projects).
	hasSession := func(groups []sessionGroup, id string) bool {
		return slices.ContainsFunc(groups, func(g sessionGroup) bool {
			return slices.ContainsFunc(g.Sessions, func(s *protocol.SessionInfo) bool { return s.GetId() == id })
		})
	}
	gotSp1 := signal.Untrack(func() []sessionGroup { return m.spaceSections(st, 1) })
	if !hasSession(gotSp1, "s05") {
		t.Fatalf("remembered subagent s05 missing from space 1: %+v", gotSp1)
	}
	// Clearing transient lifecycle drops subagentParents and must invalidate
	// memoized liveWhereabouts / liveSpaceSections immediately.
	m.sessions.clearTransientLifecycle()
	gotSp1After := signal.Untrack(func() []sessionGroup { return m.spaceSections(st, 1) })
	if hasSession(gotSp1After, "s05") {
		t.Fatalf("space 1 kept stale s05 after clearTransientLifecycle: %+v", gotSp1After)
	}
}
