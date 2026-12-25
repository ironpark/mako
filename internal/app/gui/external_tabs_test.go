package gui

import (
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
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
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{s1})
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
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{s1, s2})
	m.adoptExternalSessions([]*protocol.SessionInfo{s1, s2}, live)

	if got := m.layout.peekTabs(); !slices.Equal(got, []string{"s1", "s2"}) {
		t.Fatalf("Tabs = %v, want [s1 s2]", got)
	}
	if got := m.layout.peekActiveTab(); got != "s1" {
		t.Fatalf("Selected = %q, want s1 (must not steal focus)", got)
	}
	if got := m.layout.tabNodes["s2"]; got != "n1" {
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
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{sA, sB})
	m.adoptExternalSessions([]*protocol.SessionInfo{sA, sB}, live)

	// Current project pane was empty, so sA becomes active.
	if got := m.layout.peekTabs(); !slices.Equal(got, []string{"sA"}) {
		t.Fatalf("current project Tabs = %v, want [sA]", got)
	}
	if got := m.layout.peekActiveTab(); got != "sA" {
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
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{s1})
	m.ws.layoutKey = layoutKey(allSpaceID, projectContext(sectionID(m.projectsNow(), s1)))
	m.showTab("s1")

	live := map[string]bool{"n1": true}
	m.adoptExternalSessions([]*protocol.SessionInfo{s1}, live)

	// User explicitly detaches s1.
	m.closeTab("s1")
	if got := m.layout.peekTabs(); len(got) != 0 {
		t.Fatalf("Tabs after closeTab = %v, want empty", got)
	}

	// Next poll includes detached s1, a subagent, a stopped session, and an exited session.
	sub := &protocol.SessionInfo{Id: "sub1", NodeId: "n1", Agent: "agy", Project: proj, ParentSessionId: "s1", State: protocol.StateRunning}
	stopped := &protocol.SessionInfo{Id: "stop1", NodeId: "n1", Agent: "agy", Project: proj, State: protocol.StateStopped}
	exited := &protocol.SessionInfo{Id: "exit1", NodeId: "n1", Agent: "agy", Project: proj, State: protocol.StateExited}
	all := []*protocol.SessionInfo{s1, sub, stopped, exited}
	signal.Set(m.sessions.Sessions, all)
	m.adoptExternalSessions(all, live)

	if got := m.layout.peekTabs(); len(got) != 0 {
		t.Fatalf("unexpectedly adopted detached/subagent/inactive sessions: %v", got)
	}

	// Explicitly reopening s1 clears its detached marker.
	m.showTab("s1")
	if _, stillDetached := m.layout.detachedTabs["s1"]; stillDetached {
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

	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{kept, oldDetached, startedWhileClosed})
	m.showTab("kept")

	// First poll after GUI launch (sessionsPolled == false, wsAdopted == false).
	m.adoptExternalSessions([]*protocol.SessionInfo{kept, oldDetached, startedWhileClosed}, map[string]bool{"n1": true})

	if got := m.layout.peekTabs(); !slices.Equal(got, []string{"kept", "cli-while-closed"}) {
		t.Fatalf("startup Tabs = %v, want [kept cli-while-closed]", got)
	}
	if got := m.layout.peekActiveTab(); got != "kept" {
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
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{oldSess, newSess})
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
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{s1})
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
	signal.Set(m.Spaces, spaceList{
		Spaces: []space{
			{ID: "sp-work", Name: "Work", Projects: []string{secWork}},
			{ID: "sp-home", Name: "Home", Projects: []string{secHome}},
		},
		Default: "sp-work",
	})
	signal.Update(m.Prefs, func(p prefs) prefs { p.ShownSpace = "sp-work"; return p })
	m.ws.layoutKey = layoutKey("sp-work", projectContext(secWork))

	live := map[string]bool{"n1": true}
	m.adoptExternalSessions(nil, live)

	sHome := &protocol.SessionInfo{Id: "s-home", NodeId: "n1", Agent: "agy", Project: "/home/notes", State: protocol.StateRunning}
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{sHome})
	m.adoptExternalSessions([]*protocol.SessionInfo{sHome}, live)

	homeKey := layoutKey("sp-home", projectContext(secHome))
	root := m.ws.layouts[homeKey]
	if root == nil || !slices.Equal(root.groups()[0].Tabs, []string{"s-home"}) {
		t.Fatalf("expected s-home in %q, got %+v", homeKey, root)
	}

	// Switching daemons via leaveWorkspace clears adoption state cleanly.
	m.markDetachedTab("s-home", "n1")
	m.leaveWorkspace()
	if m.layout.sessionsPolled || m.layout.wsAdopted || len(m.layout.seenSessions) != 0 || len(m.layout.seenNodes) != 0 || len(m.layout.detachedTabs) != 0 {
		t.Fatalf("leaveWorkspace did not reset adoption state: polled=%v wsAdopted=%v seen=%d nodes=%d detached=%d",
			m.layout.sessionsPolled, m.layout.wsAdopted, len(m.layout.seenSessions), len(m.layout.seenNodes), len(m.layout.detachedTabs))
	}
}

func TestReplaceTabDeduplicates(t *testing.T) {
	t.Run("duplicate_after_old_same_group", func(t *testing.T) {
		t.Setenv("MAKO_HOME", t.TempDir())
		m := newModel(config.Default(), "")
		signal.Set(m.layout.Layout, &layoutNode{
			ID: 1,
			Group: &tabGroup{
				ID:     1,
				Tabs:   []string{"s0", launchPrefix + "1", "s1"},
				Active: launchPrefix + "1",
			},
		})
		m.replaceTab(launchPrefix+"1", "s1")
		if got := m.layout.peekTabs(); !slices.Equal(got, []string{"s0", "s1"}) {
			t.Fatalf("Tabs = %v, want [s0 s1]", got)
		}
		if got := m.layout.peekActiveTab(); got != "s1" {
			t.Fatalf("Selected = %q, want s1", got)
		}
	})

	t.Run("duplicate_before_old_same_group", func(t *testing.T) {
		t.Setenv("MAKO_HOME", t.TempDir())
		m := newModel(config.Default(), "")
		signal.Set(m.layout.Layout, &layoutNode{
			ID: 1,
			Group: &tabGroup{
				ID:     1,
				Tabs:   []string{"s1", "s0", launchPrefix + "1"},
				Active: launchPrefix + "1",
			},
		})
		m.replaceTab(launchPrefix+"1", "s1")
		if got := m.layout.peekTabs(); !slices.Equal(got, []string{"s0", "s1"}) {
			t.Fatalf("Tabs = %v, want [s0 s1]", got)
		}
		if got := m.layout.peekActiveTab(); got != "s1" {
			t.Fatalf("Selected = %q, want s1", got)
		}
	})

	t.Run("duplicate_in_other_group_prunes_empty_pane", func(t *testing.T) {
		t.Setenv("MAKO_HOME", t.TempDir())
		m := newModel(config.Default(), "")
		signal.Set(m.layout.Layout, &layoutNode{
			ID:    1,
			Ratio: 0.5,
			First: &layoutNode{
				ID:    2,
				Group: &tabGroup{ID: 1, Tabs: []string{"s0", launchPrefix + "1"}, Active: launchPrefix + "1"},
			},
			Second: &layoutNode{
				ID:    3,
				Group: &tabGroup{ID: 2, Tabs: []string{"s1"}, Active: "s1"},
			},
		})
		m.replaceTab(launchPrefix+"1", "s1")
		groups := m.layout.peekTree().groups()
		if len(groups) != 1 {
			t.Fatalf("groups count = %d, want 1 after pruning empty pane", len(groups))
		}
		if got := groups[0].Tabs; !slices.Equal(got, []string{"s0", "s1"}) {
			t.Fatalf("Tabs = %v, want [s0 s1]", got)
		}
		if got := m.layout.peekActiveTab(); got != "s1" {
			t.Fatalf("Selected = %q, want s1", got)
		}
	})

	t.Run("duplicate_in_other_group_keeps_sibling_tabs", func(t *testing.T) {
		t.Setenv("MAKO_HOME", t.TempDir())
		m := newModel(config.Default(), "")
		signal.Set(m.layout.Layout, &layoutNode{
			ID:    1,
			Ratio: 0.5,
			First: &layoutNode{
				ID:    2,
				Group: &tabGroup{ID: 1, Tabs: []string{launchPrefix + "1"}, Active: launchPrefix + "1"},
			},
			Second: &layoutNode{
				ID:    3,
				Group: &tabGroup{ID: 2, Tabs: []string{"s0", "s1"}, Active: "s1"},
			},
		})
		m.replaceTab(launchPrefix+"1", "s1")
		groups := m.layout.peekTree().groups()
		if len(groups) != 2 {
			t.Fatalf("groups count = %d, want 2", len(groups))
		}
		if got := groups[0].Tabs; !slices.Equal(got, []string{"s1"}) {
			t.Fatalf("group 0 Tabs = %v, want [s1]", got)
		}
		if got := groups[1].Tabs; !slices.Equal(got, []string{"s0"}) {
			t.Fatalf("group 1 Tabs = %v, want [s0]", got)
		}
		if got := groups[1].Active; got != "s0" {
			t.Fatalf("group 1 Active = %q, want s0", got)
		}
		if got := m.layout.peekActiveTab(); got != "s1" {
			t.Fatalf("Selected = %q, want s1", got)
		}
	})
}

func TestShowStartedDeduplicatesAfterAdoptExternal(t *testing.T) {
	t.Run("main_layout_adopted_after_launch", func(t *testing.T) {
		t.Setenv("MAKO_HOME", t.TempDir())
		m := newModel(config.Default(), "")
		proj := "/work/app"
		s0 := &protocol.SessionInfo{Id: "s0", NodeId: "n1", Agent: "agy", Project: proj, State: protocol.StateRunning}
		sNew := &protocol.SessionInfo{Id: "s-new", NodeId: "n1", Agent: "agy", Project: proj, State: protocol.StateRunning}
		key := layoutKey(allSpaceID, projectContext(sectionID(m.projectsNow(), s0)))
		m.ws.layoutKey = key
		signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{s0})

		launchTab := launchPrefix + "1"
		m.launchOf(launchTab)
		m.editLayout(func(root *layoutNode) int {
			g := root.groups()[0]
			g.Tabs = []string{"s0", launchTab}
			g.Active = launchTab
			return g.ID
		})

		live := map[string]bool{"n1": true}
		m.adoptExternalSessions([]*protocol.SessionInfo{s0}, live)

		// Race: Watch/poll adopts s-new before c.Open's showStarted callback runs.
		signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{s0, sNew})
		m.adoptExternalSessions([]*protocol.SessionInfo{s0, sNew}, live)
		if got := m.layout.peekTabs(); !slices.Equal(got, []string{"s0", launchTab, "s-new"}) {
			t.Fatalf("precondition Tabs = %v, want [s0 %s s-new]", got, launchTab)
		}

		m.showStarted(m.originOf(launchTab), sNew)

		if got := m.layout.peekTabs(); !slices.Equal(got, []string{"s0", "s-new"}) {
			t.Fatalf("Tabs = %v, want [s0 s-new]", got)
		}
		if got := m.layout.peekActiveTab(); got != "s-new" {
			t.Fatalf("Selected = %q, want s-new", got)
		}
		if _, exists := m.sessions.launches[launchTab]; exists {
			t.Fatalf("launch state for %q was not cleaned up", launchTab)
		}
	})

	t.Run("main_layout_duplicate_before_launch", func(t *testing.T) {
		t.Setenv("MAKO_HOME", t.TempDir())
		m := newModel(config.Default(), "")
		proj := "/work/app"
		s0 := &protocol.SessionInfo{Id: "s0", NodeId: "n1", Agent: "agy", Project: proj, State: protocol.StateRunning}
		sNew := &protocol.SessionInfo{Id: "s-new", NodeId: "n1", Agent: "agy", Project: proj, State: protocol.StateRunning}
		key := layoutKey(allSpaceID, projectContext(sectionID(m.projectsNow(), sNew)))
		m.ws.layoutKey = key
		signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{s0, sNew})

		launchTab := launchPrefix + "1"
		m.launchOf(launchTab)
		m.editLayout(func(root *layoutNode) int {
			g := root.groups()[0]
			g.Tabs = []string{"s-new", "s0", launchTab}
			g.Active = launchTab
			return g.ID
		})

		m.showStarted(m.originOf(launchTab), sNew)

		if got := m.layout.peekTabs(); !slices.Equal(got, []string{"s0", "s-new"}) {
			t.Fatalf("Tabs = %v, want [s0 s-new]", got)
		}
		if got := m.layout.peekActiveTab(); got != "s-new" {
			t.Fatalf("Selected = %q, want s-new", got)
		}
	})

	t.Run("otherKey_layout_duplicate_after_and_before_launch", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			layout   *layoutNode
			wantTabs []string
		}{
			{
				name: "adopted_after_launch",
				layout: &layoutNode{
					ID:    1,
					Group: &tabGroup{ID: 1, Tabs: []string{"s0", launchPrefix + "1"}, Active: launchPrefix + "1"},
				},
				wantTabs: []string{"s0", "s-new"},
			},
			{
				name: "duplicate_before_launch",
				layout: &layoutNode{
					ID:    1,
					Group: &tabGroup{ID: 1, Tabs: []string{"s-new", "s0", launchPrefix + "1"}, Active: launchPrefix + "1"},
				},
				wantTabs: []string{"s0", "s-new"},
			},
			{
				name: "duplicate_in_split_pane",
				layout: &layoutNode{
					ID:    1,
					Ratio: 0.5,
					First: &layoutNode{
						ID:    2,
						Group: &tabGroup{ID: 1, Tabs: []string{"s0", launchPrefix + "1"}, Active: launchPrefix + "1"},
					},
					Second: &layoutNode{
						ID:    3,
						Group: &tabGroup{ID: 2, Tabs: []string{"s-new"}, Active: "s-new"},
					},
				},
				wantTabs: []string{"s0", "s-new"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv("MAKO_HOME", t.TempDir())
				m := newModel(config.Default(), "")
				projMain, projOther := "/work/main", "/work/other"
				sMain := &protocol.SessionInfo{Id: "s-main", NodeId: "n1", Agent: "agy", Project: projMain, State: protocol.StateRunning}
				s0 := &protocol.SessionInfo{Id: "s0", NodeId: "n1", Agent: "agy", Project: projOther, State: protocol.StateRunning}
				sNew := &protocol.SessionInfo{Id: "s-new", NodeId: "n1", Agent: "agy", Project: projOther, State: protocol.StateRunning}

				mainKey := layoutKey(allSpaceID, projectContext(sectionID(m.projectsNow(), sMain)))
				otherKey := layoutKey(allSpaceID, projectContext(sectionID(m.projectsNow(), s0)))
				m.ws.layoutKey = mainKey
				signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{sMain, s0})
				m.showTab("s-main")

				launchTab := launchPrefix + "1"
				m.launchOf(launchTab)
				m.ws.layouts[otherKey] = tc.layout

				live := map[string]bool{"n1": true}
				m.adoptExternalSessions([]*protocol.SessionInfo{sMain, s0}, live)

				// Simulate adoption racing before showStarted when s-new is not yet in otherKey.
				signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{sMain, s0, sNew})
				m.adoptExternalSessions([]*protocol.SessionInfo{sMain, s0, sNew}, live)

				m.showStarted(m.originOf(launchTab), sNew)

				root := m.ws.layouts[otherKey]
				if root == nil {
					t.Fatalf("otherKey layout %q missing", otherKey)
				}
				if got := len(root.groups()); got != 1 {
					t.Fatalf("otherKey groups = %d, want 1", got)
				}
				if got := root.groups()[0].Tabs; !slices.Equal(got, tc.wantTabs) {
					t.Fatalf("otherKey Tabs = %v, want %v", got, tc.wantTabs)
				}
				if got := root.groups()[0].Active; got != "s-new" {
					t.Fatalf("otherKey Active = %q, want s-new", got)
				}
				if got := m.layout.peekTabs(); !slices.Equal(got, []string{"s-main"}) {
					t.Fatalf("main Tabs changed unexpectedly: %v", got)
				}
				if _, exists := m.sessions.launches[launchTab]; exists {
					t.Fatalf("launch state for %q was not cleaned up", launchTab)
				}
			})
		}
	})

	t.Run("main_layout_different_target_key_no_duplicate", func(t *testing.T) {
		t.Setenv("MAKO_HOME", t.TempDir())
		m := newModel(config.Default(), "")
		projA, projB := "/work/alpha", "/work/beta"
		sA := &protocol.SessionInfo{Id: "sA", NodeId: "n1", Agent: "agy", Project: projA, State: protocol.StateRunning}
		sB := &protocol.SessionInfo{Id: "sB", NodeId: "n1", Agent: "agy", Project: projB, State: protocol.StateRunning}

		keyA := layoutKey(allSpaceID, projectContext(sectionID(m.projectsNow(), sA)))
		keyB := layoutKey(allSpaceID, projectContext(sectionID(m.projectsNow(), sB)))
		m.ws.layoutKey = keyA
		signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{sA})

		launchTab := launchPrefix + "1"
		m.launchOf(launchTab)
		m.editLayout(func(root *layoutNode) int {
			g := root.groups()[0]
			g.Tabs = []string{"sA", launchTab}
			g.Active = launchTab
			return g.ID
		})

		live := map[string]bool{"n1": true}
		m.adoptExternalSessions([]*protocol.SessionInfo{sA}, live)

		// Race: adoptExternalSessions places sB into background layout keyB before showStarted runs.
		signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{sA, sB})
		m.adoptExternalSessions([]*protocol.SessionInfo{sA, sB}, live)

		m.showStarted(m.originOf(launchTab), sB)

		if m.ws.layoutKey != keyB {
			t.Fatalf("layoutKey = %q, want %q", m.ws.layoutKey, keyB)
		}
		if got := m.layout.peekTabs(); !slices.Equal(got, []string{"sB"}) {
			t.Fatalf("target Tabs = %v, want [sB]", got)
		}
		if got := m.layout.peekActiveTab(); got != "sB" {
			t.Fatalf("Selected = %q, want sB", got)
		}
		if rootA := m.ws.layouts[keyA]; rootA == nil || !slices.Equal(rootA.groups()[0].Tabs, []string{"sA"}) {
			t.Fatalf("original layout Tabs = %+v, want [sA] with launch tab closed", rootA)
		}
	})
}
