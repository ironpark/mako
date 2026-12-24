package gui

import (
	"slices"
	"testing"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
)

// dragRow drags the sidebar's row of agent id to a point, in steps.
func dragRow(t *testing.T, p *ggui.Probe, from, to ggui.Point) {
	t.Helper()
	p.Press(from)
	for i := 1; i <= 10; i++ {
		p.Move(ggui.Pt(from.X+(to.X-from.X)*float64(i)/10, from.Y+(to.Y-from.Y)*float64(i)/10))
		p.Frame()
	}
	p.Release(to)
	p.Frame()
	p.Advance(2 * agentEaseTime) // the rows settle
	p.Frame()
}

// sidebarRowAt is the middle of the row named name in the sidebar, which
// is left of the tabs.
func sidebarRowAt(t *testing.T, p *ggui.Probe, name string) ggui.Point {
	t.Helper()
	for _, f := range p.FindAll(ggui.RoleButton) {
		if f.Label == name && f.Rect.Origin.X < 200 && f.Rect.Origin.Y > 100 {
			return f.Center()
		}
	}
	t.Fatalf("no sidebar row %s:\n%s", name, p.Semantics().String())
	return ggui.Point{}
}

// An agent dragged in the sidebar keeps its place whatever is active, and
// the tabs and the numbers follow; one new takes no other's number.
func TestAgentsDragIntoOrderWithTheirTabs(t *testing.T) {
	const ant, bee, cat, dog = "ant000000", "bee000000", "cat000000", "dog000000"
	m := newShortcutsTestModel(t)
	signal.Set(m.sessions.Sessions, slotSessions("ant", "bee", "cat"))
	m.setAgentView(func(p *prefs) { p.AgentSort = agentSortName })
	p := newShortcutsProbe(t, m)
	for _, id := range []string{ant, bee, cat} {
		m.selectSession(id)
		p.Frame()
	}
	tabs := func() []string { return m.layout.peekTabs() }

	dragRow(t, p, sidebarRowAt(t, p, "cat"), sidebarRowAt(t, p, "ant").Add(ggui.Pt(0, -14)))
	if got := signal.Peek(m.Prefs); got.AgentSort != agentSortManual || !slices.Equal(got.AgentOrder, []string{cat, ant, bee}) {
		t.Fatalf("sorted by %s: %v", got.AgentSort, got.AgentOrder)
	}
	if got := tabs(); !slices.Equal(got, []string{cat, ant, bee}) {
		t.Fatalf("tabs %v", got)
	}
	for i, want := range []string{cat, ant, bee} {
		p.Key([]string{"cmd+1", "cmd+2", "cmd+3"}[i])
		p.Frame()
		if got := m.layout.peekActiveTab(); got != want {
			t.Fatalf("cmd+%d went to %s, want %s", i+1, got, want)
		}
	}

	// Downward, and a tab reopened returns to its place.
	dragRow(t, p, sidebarRowAt(t, p, "cat"), sidebarRowAt(t, p, "bee").Add(ggui.Pt(0, 14)))
	if got := tabs(); !slices.Equal(got, []string{ant, bee, cat}) {
		t.Fatalf("tabs after dragging down %v", got)
	}
	m.editLayout(func(root *layoutNode) int { root.remove(ant); return 0 })
	m.selectSession(ant)
	if got := tabs(); !slices.Equal(got, []string{ant, bee, cat}) {
		t.Fatalf("tabs after reopening %v", got)
	}

	// One closed, then brought back after another drag, has its place still.
	signal.Set(m.sessions.Sessions, slotSessions("ant", "cat"))
	m.arrangeAgents([]string{ant, cat})
	signal.Set(m.sessions.Sessions, slotSessions("dog", "ant", "bee", "cat"))
	p.Frame()
	p.Key("cmd+4")
	p.Frame()
	if got := tabs(); !slices.Equal(got, []string{ant, bee, cat, dog}) || m.layout.peekActiveTab() != dog {
		t.Fatalf("a new agent: tabs %v, cmd+4 went to %s", got, m.layout.peekActiveTab())
	}
}

// A row dragged out of the sidebar still splits a pane, and changes no
// order.
func TestAgentDraggedToPaneKeepsOrder(t *testing.T) {
	m := newShortcutsTestModel(t)
	signal.Set(m.sessions.Sessions, slotSessions("ant", "bee"))
	m.setAgentView(func(p *prefs) { p.AgentSort = agentSortName })
	p := newShortcutsProbe(t, m)
	m.selectSession("bee000000")
	m.selectSession("ant000000")
	for range 3 {
		p.Frame()
	}
	var pane ggui.Point
	for _, f := range p.FindAll(ggui.RoleButton) {
		if f.Label == "bee" && f.Rect.Origin.X > 200 {
			pane = ggui.Pt(f.Rect.Origin.X+20, 400)
		}
	}
	dragRow(t, p, sidebarRowAt(t, p, "bee"), pane)
	if got := len(m.layout.peekTree().groups()); got != 2 {
		t.Fatalf("%d panes after dropping a row on a pane's edge", got)
	}
	if got := signal.Peek(m.Prefs); got.AgentSort != agentSortName || len(got.AgentOrder) != 0 {
		t.Fatalf("dropping on a pane sorted by %s: %v", got.AgentSort, got.AgentOrder)
	}
	if signal.Peek(m.layout.Dragging) {
		t.Fatal("the drag did not end")
	}
}
