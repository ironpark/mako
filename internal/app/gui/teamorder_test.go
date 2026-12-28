package gui

import (
	"slices"
	"testing"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
)

// newTeamProbe is lead's row of the agents names, width wide.
func newTeamProbe(t *testing.T, width float64, names ...string) (*model, *ggui.Probe) {
	t.Helper()
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	t.Cleanup(m.shutdown)
	m.setAgentView(func(p *prefs) { p.AgentSort = agentSortName })
	setTeam(m, names...)
	p := ggui.ProbeBuilder(func() ggui.Widget { return dockTeam(m, "lead000000", m.chatState("lead000000")) }, ggui.Sz(width, 300))
	t.Cleanup(p.Close)
	p.Frame()
	return m, p
}

func setTeam(m *model, names ...string) {
	all := slotSessions(append([]string{"lead"}, names...)...)
	for _, s := range all[1:] {
		s.ParentSessionId = "lead000000"
	}
	signal.Set(m.sessions.Sessions, all)
}

func capsuleAt(t *testing.T, p *ggui.Probe, name string) ggui.Rect {
	t.Helper()
	n, ok := p.Semantics().Find(ggui.RoleButton, name)
	if !ok {
		t.Fatalf("no capsule %s:\n%s", name, p.Semantics())
	}
	return n.Rect
}

// checkCapsules checks that the row has names from its left.
func checkCapsules(t *testing.T, p *ggui.Probe, when string, names ...string) {
	t.Helper()
	got := slices.Clone(names)
	slices.SortFunc(got, func(a, b string) int {
		return int(capsuleAt(t, p, a).Origin.X - capsuleAt(t, p, b).Origin.X)
	})
	if !slices.Equal(got, names) {
		t.Fatalf("%s: the row is %v, want %v", when, got, names)
	}
}

// A capsule dragged along the row goes where it is dropped and stays there,
// without a change to how the sidebar sorts, and opens no thread.
func TestCapsulesDragIntoOrder(t *testing.T) {
	m, p := newTeamProbe(t, 900, "ant", "bee", "cat")
	at := func(name string) ggui.Point { return capsuleAt(t, p, name).Center() }
	checkCapsules(t, p, "at first", "ant", "bee", "cat")

	dragRow(t, p, at("ant"), at("cat").Add(ggui.Pt(0, 60)))
	checkCapsules(t, p, "ant to the end", "bee", "cat", "ant")
	dragRow(t, p, at("ant"), at("cat"))
	checkCapsules(t, p, "ant one back", "bee", "ant", "cat")
	dragRow(t, p, at("cat"), at("cat").Add(ggui.Pt(-60, 0)))
	checkCapsules(t, p, "cat short of the next place", "bee", "ant", "cat")

	if got := signal.Peek(m.Prefs); got.AgentSort != agentSortName {
		t.Fatalf("the sidebar is sorted by %s now", got.AgentSort)
	}
	if got := signal.Peek(m.chatState("lead000000").thread.peer); got != "" {
		t.Fatalf("a drag opened the thread of %s", got)
	}
	// The order outlasts the agents' list coming anew, one more on the team.
	setTeam(m, "ant", "dog", "bee", "cat")
	p.Frame()
	checkCapsules(t, p, "with dog", "bee", "ant", "cat", "dog")
	p.Click(at("bee"))
	p.Frame()
	if got := signal.Peek(m.chatState("lead000000").thread.peer); got != "bee000000" {
		t.Fatalf("a click opened the thread of %q", got)
	}
}

// Sorted by the user's order, the sidebar's follows the row's.
func TestCapsulesShareTheUsersOrder(t *testing.T) {
	m, p := newTeamProbe(t, 900, "ant", "bee", "cat")
	m.sortAgentsBy(agentSortManual)
	p.Frame()
	dragRow(t, p, capsuleAt(t, p, "cat").Center(), capsuleAt(t, p, "ant").Center())
	checkCapsules(t, p, "cat to the front", "cat", "ant", "bee")
	want := []string{"lead000000", "cat000000", "ant000000", "bee000000"}
	if got := m.tabOrder(); !slices.Equal(got, want) {
		t.Fatalf("the agents are in order %v, want %v", got, want)
	}
	m.arrangeAgents([]string{"lead000000", "bee000000", "cat000000", "ant000000"})
	p.Frame()
	p.Advance(2 * agentEaseTime)
	p.Frame()
	checkCapsules(t, p, "ordered in the sidebar", "bee", "cat", "ant")
}

// Escape puts a capsule back, and one whose agent exits ends its drag.
func TestACapsulesDragIsCalledOff(t *testing.T) {
	m, p := newTeamProbe(t, 900, "ant", "bee", "cat")
	lift := func() {
		from, to := capsuleAt(t, p, "ant").Center(), capsuleAt(t, p, "cat").Center()
		p.Press(from)
		for i := 1; i <= 4; i++ {
			p.Move(ggui.Pt(from.X+(to.X-from.X)*float64(i)/4, from.Y))
			p.Frame()
		}
	}
	settle := func() {
		p.Frame()
		p.Advance(2 * agentEaseTime)
		p.Frame()
	}
	lift()
	p.Advance(2 * agentEaseTime)
	p.Frame()
	if bee := capsuleAt(t, p, "bee"); bee.Origin.X > 1 {
		t.Fatalf("bee did not make way: at %v", bee)
	}
	p.Key("escape")
	settle()
	p.Release(ggui.Pt(0, 200))
	settle()
	checkCapsules(t, p, "after Escape", "ant", "bee", "cat")

	lift()
	setTeam(m, "bee", "cat")
	p.Frame()
	p.Release(capsuleAt(t, p, "cat").Center())
	settle()
	checkCapsules(t, p, "ant gone", "bee", "cat")
	if got := signal.Peek(m.Prefs).AgentOrder; len(got) != 0 {
		t.Fatalf("a drag called off kept the order %v", got)
	}
}

// Held at the end of a row wider than its place, a capsule scrolls it on, to
// the last place.
func TestACapsuleDraggedToTheEdgeScrollsTheRow(t *testing.T) {
	m, p := newTeamProbe(t, 600, "ant", "bee", "cat", "dog", "elk")
	from := capsuleAt(t, p, "ant").Center()
	p.Press(from)
	for x := from.X; x < 590; x += 40 {
		p.Move(ggui.Pt(x, from.Y))
		p.Frame()
	}
	for range 200 {
		p.Move(ggui.Pt(595, from.Y))
		p.Advance(agentEaseTime / 10)
		p.Frame()
	}
	p.Release(ggui.Pt(595, from.Y))
	p.Frame()
	want := sessionIDs(slotSessions("bee", "cat", "dog", "elk", "ant"))
	got := slices.DeleteFunc(slices.Clone(signal.Peek(m.Prefs).AgentOrder), func(id string) bool { return id == "lead000000" })
	if !slices.Equal(got, want) {
		t.Fatalf("ant went to %v, want %v", got, want)
	}
}

// The keys move the capsule in focus, which keeps it and stays in view.
func TestACapsuleKeepsMovingByKeyboard(t *testing.T) {
	_, p := newTeamProbe(t, 500, "ant", "bee", "cat")
	for range 20 {
		p.Key("tab")
		p.Frame()
		if n, ok := p.Semantics().Focused(); ok && n.Name == "ant" {
			break
		}
	}
	for _, step := range []struct {
		chord string
		want  []string
	}{
		{"alt+down", []string{"bee", "ant", "cat"}},
		{"alt+down", []string{"bee", "cat", "ant"}},
		{"alt+down", []string{"bee", "cat", "ant"}},
		{"alt+up", []string{"bee", "ant", "cat"}},
	} {
		p.Key(step.chord)
		p.Frame()
		p.Advance(2 * agentEaseTime)
		p.Frame()
		checkCapsules(t, p, step.chord, step.want...)
		if ant := capsuleAt(t, p, "ant"); ant.Origin.X < -1 || ant.Origin.X+ant.Size.W > 501 {
			t.Fatalf("%s: ant is out of view at %v", step.chord, ant)
		}
	}
}
