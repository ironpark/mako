package gui

import (
	"slices"
	"testing"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A session started in a space that does not hold its folder is listed in
// that space, not in its folder's, also once the space has a project.
func TestASessionStaysInTheSpaceItWasStartedIn(t *testing.T) {
	m, opened := launchTestModel(t)
	home := dirKey("local", "/home/me")
	signal.Set(m.Spaces, spaceList{NoAll: true, Spaces: []space{{ID: "hub", Projects: []string{home}}, {ID: "game"}}})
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
	in := func(i int) (ids []string) {
		set := m.spacesNow()
		for _, g := range set.spaceGroups(i, groupProjects(m.sessions.peekList(), m.sessions.peekNodes(), signal.Peek(m.Prefs).Projects, set.Projects, set.Names)) {
			for _, s := range g.Sessions {
				ids = append(ids, s.GetId())
			}
		}
		return ids
	}
	check := func(when string, hub, game []string) {
		t.Helper()
		if got := in(1); !slices.Equal(got, hub) {
			t.Errorf("%s: hub lists %v, want %v", when, got, hub)
		}
		if got := in(2); !slices.Equal(got, game) {
			t.Errorf("%s: game lists %v, want %v", when, got, game)
		}
	}
	id := []string{"s-launch-1"}
	check("started", nil, id)
	m.moveToSpace("game", "repo:github.com/me/game")
	check("with a project added to the space", nil, id)
	if got := m.spacesNow().Space; got != 2 {
		t.Errorf("space %d shown, want 2", got)
	}
	s, _ := m.session(id[0])
	if got := m.externalSessionLayoutKey(s, m.sessions.peekList()); keySpace(got) != "game" {
		t.Errorf("its tab goes to %q", got)
	}
	// Dropped on its folder's project in the other space, it goes there.
	m.setSpace(1)
	m.moveSession(id[0], sessionGroup{Key: home, NodeID: "local", Project: "/home/me"})
	check("moved back to its folder's space", id, nil)
	if got := m.spacesNow().Spaces[1].Projects; !slices.Equal(got, []string{"repo:github.com/me/game"}) {
		t.Errorf("the space still keeps %v", got)
	}
}

// The agents a kept session starts are listed with it, those of others stay
// with their section, and moving the section takes a kept session along.
func TestAKeptSessionTakesItsSubagents(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	p := spaceSet{spaceList: spaceList{Spaces: []space{
		{ID: "hub", Projects: []string{"home"}},
		{ID: "game", Projects: []string{sessionKey("lead")}},
	}}}
	g := sessionGroup{Key: "home", Sessions: []*protocol.SessionInfo{
		{Id: "other"}, {Id: "lead"}, {Id: "sub", ParentSessionId: "lead"}, {Id: "deep", ParentSessionId: "sub"},
	}}
	ids := func(i int) (out []string) {
		for _, g := range p.spaceGroups(i, []sessionGroup{g}) {
			for _, s := range g.Sessions {
				out = append(out, s.GetId())
			}
		}
		return out
	}
	if got, want := ids(1), []string{"other"}; !slices.Equal(got, want) {
		t.Errorf("hub %v, want %v", got, want)
	}
	if got, want := ids(2), []string{"lead", "sub", "deep"}; !slices.Equal(got, want) {
		t.Errorf("game %v, want %v", got, want)
	}
	if got := ids(allSpace); len(got) != 4 {
		t.Errorf("every session: %v", got)
	}
	if len(g.Sessions) != 4 || g.Sessions[1].GetId() != "lead" {
		t.Error("filtering changed its input")
	}
	for _, sec := range sectionsOf([]sessionGroup{g}, p.spaceList) {
		if sec.Key != "home" {
			t.Errorf("the settings list %q as a project", sec.Key)
		}
	}
}

// A project moved to a new space takes the sessions listed with it along.
func TestANewSpaceTakesKeptSessions(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Set(m.Spaces, spaceList{Spaces: []space{{ID: "hub", Projects: []string{"home"}}, {ID: "game", Projects: []string{sessionKey("lead")}}}})
	m.newSpaceOf("new", nil, sessionGroup{Key: "home", Sessions: []*protocol.SessionInfo{{Id: "lead"}, {Id: "other"}}})
	sp := m.spacesNow().Spaces
	if got, want := sp[2].Projects, []string{"home", sessionKey("lead")}; !slices.Equal(got, want) || len(sp[1].Projects) != 0 {
		t.Fatalf("spaces %+v, want the new one to hold %v", sp, want)
	}
}
