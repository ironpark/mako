package gui

import (
	"slices"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/ironpark/mako/internal/config"
	"github.com/ironpark/mako/internal/protocol"
)

func TestAdoptExternalSessionsLiveDiscoveryPreservesFocus(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	proj := "/work/app"
	s1 := &protocol.SessionInfo{
		Id:        "s1",
		NodeId:    "n1",
		Agent:     "agy",
		Project:   proj,
		State:     protocol.StateRunning,
		StartedAt: timestamppb.New(time.Unix(1000, 0)),
	}
	m.Sessions.Set([]*protocol.SessionInfo{s1})
	key := layoutKey(allSpaceID, projectContext(sectionID(m.projectsNow(), s1)))
	m.ws.layoutKey = key
	m.showTab("s1")

	live := map[string]bool{"n1": true}
	m.adoptExternalSessions([]*protocol.SessionInfo{s1}, live)

	// A new top-level session starts externally (e.g. `mako run`) in the same project.
	s2 := &protocol.SessionInfo{
		Id:        "s2",
		NodeId:    "n1",
		Agent:     "agy",
		Project:   proj,
		State:     protocol.StateRunning,
		StartedAt: timestamppb.New(time.Unix(2000, 0)),
	}
	m.Sessions.Set([]*protocol.SessionInfo{s1, s2})
	m.adoptExternalSessions([]*protocol.SessionInfo{s1, s2}, live)

	if got := ggui.Peek(m.Tabs); !slices.Equal(got, []string{"s1", "s2"}) {
		t.Fatalf("Tabs = %v, want [s1 s2]", got)
	}
	if got := ggui.Peek(m.Selected); got != "s1" {
		t.Fatalf("Selected = %q, want s1 (must not steal focus)", got)
	}
	if got := m.tabNodes["s2"]; got != "n1" {
		t.Fatalf("tabNodes[s2] = %q, want n1", got)
	}
}

func TestAdoptExternalSessionsActivatesEmptyPaneAndBackgroundProject(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	projA, projB := "/work/alpha", "/work/beta"
	secA := sectionID(m.projectsNow(), &protocol.SessionInfo{NodeId: "n1", Project: projA})
	secB := sectionID(m.projectsNow(), &protocol.SessionInfo{NodeId: "n1", Project: projB})
	keyA := layoutKey(allSpaceID, projectContext(secA))
	keyB := layoutKey(allSpaceID, projectContext(secB))
	m.ws.layoutKey = keyA

	live := map[string]bool{"n1": true}
	// Initial empty poll establishes node n1 as seen.
	m.adoptExternalSessions(nil, live)

	sA := &protocol.SessionInfo{Id: "sA", NodeId: "n1", Agent: "claude", Project: projA, State: protocol.StateRunning}
	sB := &protocol.SessionInfo{Id: "sB", NodeId: "n1", Agent: "claude", Project: projB, State: protocol.StateStarting}
	m.Sessions.Set([]*protocol.SessionInfo{sA, sB})
	m.adoptExternalSessions([]*protocol.SessionInfo{sA, sB}, live)

	// Current project pane was empty, so sA becomes active.
	if got := ggui.Peek(m.Tabs); !slices.Equal(got, []string{"sA"}) {
		t.Fatalf("current project Tabs = %v, want [sA]", got)
	}
	if got := ggui.Peek(m.Selected); got != "sA" {
		t.Fatalf("current project Selected = %q, want sA", got)
	}
	// Other project gets sB in its background layout without changing current layout.
	rootB := m.ws.layouts[keyB]
	if rootB == nil {
		t.Fatalf("background layout %q was not created", keyB)
	}
	if got := rootB.groups()[0].Tabs; !slices.Equal(got, []string{"sB"}) {
		t.Fatalf("background layout Tabs = %v, want [sB]", got)
	}
	if got := rootB.groups()[0].Active; got != "sB" {
		t.Fatalf("background layout Active = %q, want sB", got)
	}
	if m.ws.layoutKey != keyA {
		t.Fatalf("active layoutKey changed to %q, want %q", m.ws.layoutKey, keyA)
	}
}

func TestAdoptExternalSessionsRespectsDetachSubagentsAndInactiveStates(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	proj := "/work/app"
	s1 := &protocol.SessionInfo{Id: "s1", NodeId: "n1", Agent: "agy", Project: proj, State: protocol.StateRunning}
	m.Sessions.Set([]*protocol.SessionInfo{s1})
	m.ws.layoutKey = layoutKey(allSpaceID, projectContext(sectionID(m.projectsNow(), s1)))
	m.showTab("s1")

	live := map[string]bool{"n1": true}
	m.adoptExternalSessions([]*protocol.SessionInfo{s1}, live)

	// User explicitly detaches s1.
	m.closeTab("s1")
	if got := ggui.Peek(m.Tabs); len(got) != 0 {
		t.Fatalf("Tabs after closeTab = %v, want empty", got)
	}

	// Next poll includes detached s1, a subagent, a stopped session, and an exited session.
	sub := &protocol.SessionInfo{Id: "sub1", NodeId: "n1", Agent: "agy", Project: proj, ParentSessionId: "s1", State: protocol.StateRunning}
	stopped := &protocol.SessionInfo{Id: "stop1", NodeId: "n1", Agent: "agy", Project: proj, State: protocol.StateStopped}
	exited := &protocol.SessionInfo{Id: "exit1", NodeId: "n1", Agent: "agy", Project: proj, State: protocol.StateExited}
	all := []*protocol.SessionInfo{s1, sub, stopped, exited}
	m.Sessions.Set(all)
	m.adoptExternalSessions(all, live)

	if got := ggui.Peek(m.Tabs); len(got) != 0 {
		t.Fatalf("unexpectedly adopted detached/subagent/inactive sessions: %v", got)
	}

	// Explicitly reopening s1 clears its detached marker.
	m.showTab("s1")
	if _, stillDetached := m.detachedTabs["s1"]; stillDetached {
		t.Fatal("showTab did not clear detachedTabs marker")
	}
}

func TestAdoptExternalSessionsStartupUsesLayoutClock(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	proj := "/work/app"
	sec := sectionID(m.projectsNow(), &protocol.SessionInfo{NodeId: "n1", Project: proj})
	key := layoutKey(allSpaceID, projectContext(sec))
	m.ws.layoutKey = key

	layoutEditedAt := time.Unix(5000, 0)
	m.ws.state = &protocol.WorkspaceState{
		Layouts: map[string]*protocol.LayoutEntry{
			key: {
				Doc:   []byte(`{"ID":1,"Group":{"ID":1,"Tabs":["kept"],"Active":"kept"}}`),
				Clock: &protocol.HLC{WallTime: layoutEditedAt.UnixMilli(), NodeId: "n1"},
			},
		},
	}

	kept := &protocol.SessionInfo{
		Id:        "kept",
		NodeId:    "n1",
		Agent:     "agy",
		Project:   proj,
		State:     protocol.StateRunning,
		StartedAt: timestamppb.New(time.Unix(4000, 0)),
	}
	oldDetached := &protocol.SessionInfo{
		Id:        "old-detached",
		NodeId:    "n1",
		Agent:     "agy",
		Project:   proj,
		State:     protocol.StateRunning,
		StartedAt: timestamppb.New(time.Unix(4500, 0)), // started before layout was edited
	}
	startedWhileClosed := &protocol.SessionInfo{
		Id:        "cli-while-closed",
		NodeId:    "n1",
		Agent:     "agy",
		Project:   proj,
		State:     protocol.StateRunning,
		StartedAt: timestamppb.New(time.Unix(6000, 0)), // started after layout was edited
	}

	m.Sessions.Set([]*protocol.SessionInfo{kept, oldDetached, startedWhileClosed})
	m.showTab("kept")

	// First poll after GUI launch (sessionsPolled == false, wsAdopted == false).
	m.adoptExternalSessions([]*protocol.SessionInfo{kept, oldDetached, startedWhileClosed}, map[string]bool{"n1": true})

	if got := ggui.Peek(m.Tabs); !slices.Equal(got, []string{"kept", "cli-while-closed"}) {
		t.Fatalf("startup Tabs = %v, want [kept cli-while-closed]", got)
	}
	if got := ggui.Peek(m.Selected); got != "kept" {
		t.Fatalf("startup Selected = %q, want kept", got)
	}
}

func TestAdoptExternalSessionsReconnectOfflineNodeDoesNotReopenOldDetached(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	proj := "/work/remote"
	sec := sectionID(m.projectsNow(), &protocol.SessionInfo{NodeId: "n2", Project: proj})
	key := layoutKey(allSpaceID, projectContext(sec))
	m.ws.layoutKey = layoutKey(allSpaceID, "")

	// Remote project had a layout tombstone from when the user detached its tabs.
	tombstoneAt := time.Unix(5000, 0)
	m.ws.state = &protocol.WorkspaceState{
		Layouts: map[string]*protocol.LayoutEntry{
			key: {
				Deleted: true,
				Clock:   &protocol.HLC{WallTime: tombstoneAt.UnixMilli(), NodeId: "n1"},
			},
		},
	}

	// Poll 1: only n1 is live; n2 is offline.
	m.adoptExternalSessions(nil, map[string]bool{"n1": true})

	// Poll 2: n2 reconnects with an old detached session and a brand-new session.
	oldSess := &protocol.SessionInfo{
		Id:        "remote-old",
		NodeId:    "n2",
		Agent:     "claude",
		Project:   proj,
		State:     protocol.StateRunning,
		StartedAt: timestamppb.New(time.Unix(4000, 0)),
	}
	newSess := &protocol.SessionInfo{
		Id:        "remote-new",
		NodeId:    "n2",
		Agent:     "claude",
		Project:   proj,
		State:     protocol.StateRunning,
		StartedAt: timestamppb.New(time.Unix(6000, 0)),
	}
	m.Sessions.Set([]*protocol.SessionInfo{oldSess, newSess})
	m.adoptExternalSessions([]*protocol.SessionInfo{oldSess, newSess}, map[string]bool{"n1": true, "n2": true})

	root := m.ws.layouts[key]
	if root == nil {
		t.Fatalf("expected layout %q for remote-new", key)
	}
	if got := root.groups()[0].Tabs; !slices.Equal(got, []string{"remote-new"}) {
		t.Fatalf("remote project Tabs = %v, want [remote-new]", got)
	}
}

func TestAdoptExternalSessionsDoesNotDuplicateAcrossLayouts(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	proj := "/work/app"
	s1 := &protocol.SessionInfo{Id: "s1", NodeId: "n1", Agent: "agy", Project: proj, State: protocol.StateRunning}
	m.ws.layoutKey = layoutKey(allSpaceID, "")
	// Session s1 already exists in a background layout (e.g. synced via takeWorkspace).
	otherKey := layoutKey("sp-work", projectContext(sectionID(m.projectsNow(), s1)))
	m.ws.layouts[otherKey] = &layoutNode{ID: 1, Group: &tabGroup{ID: 1, Tabs: []string{"s1"}, Active: "s1"}}

	live := map[string]bool{"n1": true}
	m.adoptExternalSessions(nil, live)
	m.Sessions.Set([]*protocol.SessionInfo{s1})
	m.adoptExternalSessions([]*protocol.SessionInfo{s1}, live)

	allKey := layoutKey(allSpaceID, projectContext(sectionID(m.projectsNow(), s1)))
	if m.ws.layouts[allKey] != nil {
		t.Fatalf("duplicated session s1 into %q even though it was already in %q", allKey, otherKey)
	}
}

func TestAdoptExternalSessionsRoutesNamedSpacesAndResetsOnLeaveWorkspace(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	secWork := sectionID(m.projectsNow(), &protocol.SessionInfo{NodeId: "n1", Project: "/work/svc"})
	secHome := sectionID(m.projectsNow(), &protocol.SessionInfo{NodeId: "n1", Project: "/home/notes"})
	m.Spaces.Set(spaceList{
		Spaces: []space{
			{ID: "sp-work", Name: "Work", Projects: []string{secWork}},
			{ID: "sp-home", Name: "Home", Projects: []string{secHome}},
		},
		Default: "sp-work",
	})
	m.Prefs.Update(func(p prefs) prefs { p.ShownSpace = "sp-work"; return p })
	m.ws.layoutKey = layoutKey("sp-work", projectContext(secWork))

	live := map[string]bool{"n1": true}
	m.adoptExternalSessions(nil, live)

	sHome := &protocol.SessionInfo{Id: "s-home", NodeId: "n1", Agent: "agy", Project: "/home/notes", State: protocol.StateRunning}
	m.Sessions.Set([]*protocol.SessionInfo{sHome})
	m.adoptExternalSessions([]*protocol.SessionInfo{sHome}, live)

	homeKey := layoutKey("sp-home", projectContext(secHome))
	root := m.ws.layouts[homeKey]
	if root == nil || !slices.Equal(root.groups()[0].Tabs, []string{"s-home"}) {
		t.Fatalf("expected s-home in %q, got %+v", homeKey, root)
	}

	// Switching daemons via leaveWorkspace clears adoption state cleanly.
	m.markDetachedTab("s-home", "n1")
	m.leaveWorkspace()
	if m.sessionsPolled || m.wsAdopted || len(m.seenSessions) != 0 || len(m.seenNodes) != 0 || len(m.detachedTabs) != 0 {
		t.Fatalf("leaveWorkspace did not reset adoption state: polled=%v wsAdopted=%v seen=%d nodes=%d detached=%d",
			m.sessionsPolled, m.wsAdopted, len(m.seenSessions), len(m.seenNodes), len(m.detachedTabs))
	}
}
