package gui

import (
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/i18n"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestUIWidgetsOverflowTooltipOnProjectChip(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	i18n.Set("en")

	const shortName = "mako"
	const longName = "extremely-long-monorepo-workspace-name-exceeding-chip-width"

	p := ggui.NewProbe(
		ggui.Provide(ggui.ReducedMotionKey, true, widget.Box(widget.Column(
			projectChip(tabProject{Key: "short", Name: shortName, Look: lookOf(nil, "short")}, 0),
			projectChip(tabProject{Key: "long", Name: longName, Look: lookOf(nil, "long")}, 2),
		).Gap(16)).Pad(24)),
		ggui.Sz(420, 260),
	)
	defer p.Close()
	p.Settle(time.Second)

	countText := func(label string) int {
		n := 0
		for _, node := range p.Semantics().Nodes(ggui.RoleText) {
			if node.Name == label {
				n++
			}
		}
		return n
	}

	// Short project name fits inside projectChipMax: no redundant tooltip.
	shortNode, ok := p.Semantics().Find(ggui.RoleText, shortName)
	if !ok {
		t.Fatalf("short projectChip text missing:\n%s", p.Semantics().String())
	}
	p.Move(shortNode.Rect.Center())
	p.Advance(time.Second)
	p.Frame()
	if got := countText(shortName); got != 1 {
		t.Fatalf("untruncated projectChip opened redundant tooltip (count=%d)", got)
	}

	// Long project name truncates at projectChipMax: overflow tooltip shows full name.
	longNode, ok := p.Semantics().Find(ggui.RoleText, longName)
	if !ok {
		t.Fatalf("long projectChip text missing:\n%s", p.Semantics().String())
	}
	p.Move(longNode.Rect.Center())
	p.Advance(time.Second)
	p.Frame()
	if got := countText(longName); got < 2 {
		t.Fatalf("truncated projectChip did not open overflow tooltip (count=%d):\n%s", got, p.Semantics().String())
	}
}

func TestUIWidgetsShrinkableWorkspaceHeaderAndPanelHead(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	i18n.Set("en")

	m := newModel(config.Default(), "")
	sess := &protocol.SessionInfo{
		Id:      "s-narrow",
		Agent:   "claude",
		NodeId:  "local",
		Project: "/Users/dev/org/very-long-repository-name-that-must-shrink-gracefully/subdir",
		State:   protocol.StateRunning,
	}
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{sess})
	signal.Set(m.sessions.Nodes, []*protocol.Node{{Id: "local", Name: "workstation.local"}})
	signal.Set(m.layout.Selected, "s-narrow")

	// Narrow header: Session actions menu and Toggle details stay inside 360px bounds.
	const headerW = 360.0
	pHdr := ggui.ProbeBuilder(func() ggui.Widget {
		return ggui.Provide(ggui.ReducedMotionKey, true, workspaceHeader(m))
	}, ggui.Sz(headerW, 120))
	defer pHdr.Close()
	pHdr.Settle(time.Second)

	for _, name := range []string{"Session actions", "Toggle details"} {
		n, ok := pHdr.Semantics().Find(ggui.RoleMenu, name)
		if !ok {
			n, ok = pHdr.Semantics().Find(ggui.RoleButton, name)
		}
		if !ok {
			t.Fatalf("missing header control %q:\n%s", name, pHdr.Semantics().String())
		}
		if n.Rect.Size.W <= 0 || n.Rect.Origin.X+n.Rect.Size.W > headerW+0.5 {
			t.Fatalf("header control %q clipped outside %.0fpx viewport: rect=%v", name, headerW, n.Rect)
		}
	}

	// Narrow panelHead: long title shrinks with ellipsis so trailing action stays visible.
	const panelW = 240.0
	pHead := ggui.NewProbe(
		ggui.Provide(ggui.ReducedMotionKey, true, panelHead(
			"Messages for very-long-agent-session-title-that-would-otherwise-overflow",
			widget.EmptyBox(),
			ui.Button("All agents", func(ggui.UI) {}).Ghost().Pad(1, 6).Name("All agents"),
		)),
		ggui.Sz(panelW, 80),
	)
	defer pHead.Close()
	pHead.Settle(time.Second)

	allBtn, ok := pHead.Semantics().Find(ggui.RoleButton, "All agents")
	if !ok {
		t.Fatalf("panelHead action missing:\n%s", pHead.Semantics().String())
	}
	if allBtn.Rect.Origin.X+allBtn.Rect.Size.W > panelW+0.5 {
		t.Fatalf("panelHead action pushed outside %.0fpx bounds: rect=%v", panelW, allBtn.Rect)
	}

	// Narrow keyedPaneTabBar: Shrinkable tab strip lets New session and Popout stay visible.
	const barW = 320.0
	var ids []string
	var sessions []*protocol.SessionInfo
	for _, id := range []string{"s1", "s2", "s3", "s4", "s5"} {
		ids = append(ids, id)
		sessions = append(sessions, &protocol.SessionInfo{
			Id: id, Agent: "claude", Name: "Long Session Title " + id, State: protocol.StateRunning,
		})
	}
	signal.Set(m.sessions.Sessions, sessions)
	m.editLayout(func(r *layoutNode) int {
		g := r.groups()[0]
		g.Tabs = ids
		g.Active = ids[0]
		return g.ID
	})
	group := paneGroupForKey(m, m.ws.layoutKey, 1)
	pBar := ggui.ProbeBuilder(func() ggui.Widget {
		return ggui.Provide(ggui.ReducedMotionKey, true, keyedPaneTabBar(m, m.ws.layoutKey, 1, group, false, nil, m.layout.FocusGroup, nil))
	}, ggui.Sz(barW, 80))
	defer pBar.Close()
	pBar.Settle(time.Second)

	for _, label := range []string{"New session…", "Open pane in new window"} {
		btn, ok := pBar.Semantics().Find(ggui.RoleButton, label)
		if !ok {
			t.Fatalf("tab bar button %q missing:\n%s", label, pBar.Semantics().String())
		}
		if btn.Rect.Origin.X+btn.Rect.Size.W > barW+0.5 {
			t.Fatalf("tab bar button %q clipped outside %.0fpx bounds: rect=%v", label, barW, btn.Rect)
		}
	}
}

func TestUIWidgetsReactivityHelpers(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	i18n.Set("en")

	m := newModel(config.Default(), "")
	m.editLayout(func(r *layoutNode) int {
		g := r.groups()[0]
		g.Tabs = []string{"s1"}
		g.Active = "s1"
		return g.ID
	})

	foldRuns := 0
	groupRuns := 0
	p := ggui.ProbeBuilder(func() ggui.Widget {
		signal.Watch(m.layout.FoldedTabs, func(map[string]bool) { foldRuns++ })
		grp := paneGroupForKey(m, m.ws.layoutKey, 1)
		signal.Watch(grp, func(tabGroup) { groupRuns++ })
		return widget.EmptyBox()
	}, ggui.Sz(100, 100))
	defer p.Close()
	p.Frame()

	foldChanges := func() int { return foldRuns - 1 }
	groupChanges := func() int { return groupRuns - 1 }

	// ToggleKey / SetKeys on FoldedTabs: deletes keys cleanly and skips no-op clears.
	m.clearFold("1\x00missing")
	p.Frame()
	if foldChanges() != 0 {
		t.Fatalf("clearFold on absent key triggered %d notifications, want 0", foldChanges())
	}
	m.toggleFold("1\x00proj")
	p.Frame()
	if !signal.Peek(m.layout.FoldedTabs)["1\x00proj"] || len(signal.Peek(m.layout.FoldedTabs)) != 1 || foldChanges() != 1 {
		t.Fatalf("toggleFold on failed: map=%v changes=%d", signal.Peek(m.layout.FoldedTabs), foldChanges())
	}
	m.toggleFold("1\x00proj")
	p.Frame()
	if len(signal.Peek(m.layout.FoldedTabs)) != 0 || foldChanges() != 2 {
		t.Fatalf("toggleFold off failed: map=%v changes=%d", signal.Peek(m.layout.FoldedTabs), foldChanges())
	}
	m.toggleFold("1\x00proj")
	p.Frame()
	m.clearFold("1\x00proj")
	p.Frame()
	m.clearFold("1\x00proj")
	p.Frame()
	if len(signal.Peek(m.layout.FoldedTabs)) != 0 || foldChanges() != 4 {
		t.Fatalf("clearFold duplicate notification check failed: map=%v changes=%d", signal.Peek(m.layout.FoldedTabs), foldChanges())
	}

	// SetKeys on DetachedPanes and SpaceWindows does not mutate earlier snapshots.
	ref := paneRef{Key: m.ws.layoutKey, GroupID: 1}
	beforeDetached := signal.Peek(m.layout.DetachedPanes)
	m.popoutPane(ref)
	if beforeDetached[ref] {
		t.Fatal("popoutPane mutated previous DetachedPanes map snapshot")
	}
	if !signal.Peek(m.layout.DetachedPanes)[ref] {
		t.Fatal("DetachedPanes missing popped-out pane")
	}
	m.returnPane(ref)
	if len(signal.Peek(m.layout.DetachedPanes)) != 0 {
		t.Fatalf("returnPane left key in DetachedPanes: %v", signal.Peek(m.layout.DetachedPanes))
	}

	beforeSpaces := signal.Peek(m.layout.SpaceWindows)
	sw := m.openSpaceWindow(allSpaceID)
	if sw == nil || !signal.Peek(m.layout.SpaceWindows)[allSpaceID] {
		t.Fatalf("openSpaceWindow failed: sw=%v map=%v", sw, signal.Peek(m.layout.SpaceWindows))
	}
	if beforeSpaces[allSpaceID] {
		t.Fatal("openSpaceWindow mutated previous SpaceWindows snapshot")
	}
	m.closeSpaceWindow(allSpaceID)
	if len(signal.Peek(m.layout.SpaceWindows)) != 0 {
		t.Fatalf("closeSpaceWindow left key in SpaceWindows: %v", signal.Peek(m.layout.SpaceWindows))
	}

	// Distinct on paneGroupForKey suppresses notifications when wsRev bumps without group changes.
	m.bumpWorkspaceRev()
	p.Frame()
	m.bumpWorkspaceRev()
	p.Frame()
	if groupChanges() != 0 {
		t.Fatalf("unrelated wsRev bumps triggered %d paneGroupForKey updates, want 0", groupChanges())
	}
	m.editLayout(func(r *layoutNode) int {
		g := r.groups()[0]
		g.Tabs = []string{"s1", "s2"}
		return g.ID
	})
	p.Frame()
	if groupChanges() != 1 {
		t.Fatalf("real tab change triggered %d paneGroupForKey updates, want 1", groupChanges())
	}
}
