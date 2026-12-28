package gui

import (
	"path/filepath"
	"slices"
	"testing"
	"time"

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

// Moved while the sidebar folds the team away, or sorts by name, the agents
// are in the row's order there once they show and it sorts by the user's
// order, also after the settings are read again.
func TestTheRowsOrderOutlastsAFoldAndARestart(t *testing.T) {
	for _, by := range []string{agentSortManual, agentSortName} {
		t.Run(by, func(t *testing.T) {
			m, p := newTeamProbe(t, 900, "ant", "bee", "cat")
			m.sortAgentsBy(by)
			m.foldTeam("lead000000", true)
			p.Frame()
			dragRow(t, p, capsuleAt(t, p, "cat").Center(), capsuleAt(t, p, "ant").Center())
			checkCapsules(t, p, "folded", "cat", "ant", "bee")
			m.foldTeam("lead000000", false)
			if err := savePrefs(signal.Peek(m.Prefs)); err != nil {
				t.Fatal(err)
			}
			again := newModel(config.Default(), "")
			t.Cleanup(again.shutdown)
			signal.Set(again.Prefs, loadPrefs())
			setTeam(again, "ant", "bee", "cat")
			for _, m := range []*model{m, again} {
				m.sortAgentsBy(agentSortManual)
				listed := signal.Untrack(func() []string {
					st := newSidebarState(m)
					return m.listAgents(st, m.spaces().Space, signal.Get(st.view)).ids()
				})
				if want := sessionIDs(slotSessions("lead", "cat", "ant", "bee")); !slices.Equal(listed, want) {
					t.Fatalf("the sidebar has %v, want %v", listed, want)
				}
			}
		})
	}
}

// liftCapsule picks the capsule from up and holds it at to.
func liftCapsule(p *ggui.Probe, from, to ggui.Point) {
	p.Press(from)
	for i := 1; i <= 4; i++ {
		p.Move(ggui.Pt(from.X+(to.X-from.X)*float64(i)/4, from.Y+(to.Y-from.Y)*float64(i)/4))
		p.Frame()
	}
}

func settleCapsules(p *ggui.Probe) {
	p.Frame()
	p.Advance(2 * agentEaseTime)
	p.Frame()
}

// A capsule goes to the place it is let go at, though no frame showed it
// there.
func TestACapsuleDropsWhereItIsLetGo(t *testing.T) {
	_, p := newTeamProbe(t, 900, "ant", "bee", "cat")
	ant, bee, cat := capsuleAt(t, p, "ant").Center(), capsuleAt(t, p, "bee").Center(), capsuleAt(t, p, "cat").Center()
	liftCapsule(p, ant, ant.Add(ggui.Pt(40, 0)))
	p.Release(bee)
	settleCapsules(p)
	checkCapsules(t, p, "ant let go over bee", "bee", "ant", "cat")
	liftCapsule(p, cat, bee)
	p.Release(cat)
	settleCapsules(p)
	checkCapsules(t, p, "cat let go where it was", "bee", "ant", "cat")
}

// A capsule held as its agent goes away is not held once the agent is back,
// whether others were in the row meanwhile or none.
func TestACapsuleBackInTheRowIsNotHeld(t *testing.T) {
	for name, meanwhile := range map[string][]string{"others stay": {"bee", "cat"}, "none stays": nil} {
		t.Run(name, func(t *testing.T) {
			m, p := newTeamProbe(t, 900, "ant", "bee", "cat")
			cat := capsuleAt(t, p, "cat").Center()
			liftCapsule(p, capsuleAt(t, p, "ant").Center(), cat)
			setTeam(m, meanwhile...)
			p.Frame()
			setTeam(m, "ant", "bee", "cat")
			p.Frame()
			p.Move(cat.Add(ggui.Pt(-4, 0)))
			settleCapsules(p)
			checkCapsules(t, p, "ant back", "ant", "bee", "cat")
			p.Release(cat)
			settleCapsules(p)
			checkCapsules(t, p, "let go", "ant", "bee", "cat")
			if got := signal.Peek(m.Prefs).AgentOrder; len(got) != 0 {
				t.Fatalf("the drag kept the order %v", got)
			}
			dragRow(t, p, capsuleAt(t, p, "ant").Center(), cat)
			checkCapsules(t, p, "dragged again", "bee", "cat", "ant")
		})
	}
}

// Another order moves the capsules there are: none reads its agent's usage
// again, as one new to the team does.
func TestANewOrderKeepsTheCapsules(t *testing.T) {
	m, p := newTeamProbe(t, 900)
	m.post = func(func()) {} // the answers are not waited for
	m.link = newDaemonLink(filepath.Join(t.TempDir(), "none.sock"), "")
	setTeam(m, "ant", "bee", "cat")
	p.Frame()
	asked := func() (ids []string) {
		for _, id := range sessionIDs(slotSessions("ant", "bee", "cat", "dog")) {
			if u := m.usageState(id); u.loading {
				ids, u.loading = append(ids, id), false
			}
		}
		return ids
	}
	if got := asked(); len(got) != 3 {
		t.Fatalf("at first the usage of %v was read", got)
	}
	dragRow(t, p, capsuleAt(t, p, "ant").Center(), capsuleAt(t, p, "cat").Center())
	checkCapsules(t, p, "ant to the end", "bee", "cat", "ant")
	if got := asked(); len(got) != 0 {
		t.Fatalf("the new order read the usage of %v again", got)
	}
	setTeam(m, "ant", "bee", "cat", "dog")
	p.Frame()
	checkCapsules(t, p, "with dog", "bee", "cat", "ant", "dog")
	if got := asked(); !slices.Contains(got, "dog000000") {
		t.Fatalf("dog's usage was not read, only that of %v", got)
	}
}

// Let go far outside a row wider than its place, a capsule goes to the place
// it was drawn at, and shows there.
func TestACapsuleLetGoFarOutsideStaysInView(t *testing.T) {
	m, p := newTeamProbe(t, 600, "ant", "bee", "cat", "dog", "elk")
	ant := capsuleAt(t, p, "ant").Center()
	liftCapsule(p, ant, ant.Add(ggui.Pt(20, 0)))
	p.Release(ggui.Pt(5000, ant.Y))
	settleCapsules(p)
	got := slices.DeleteFunc(slices.Clone(signal.Peek(m.Prefs).AgentOrder), func(id string) bool { return id == "lead000000" })
	if want := sessionIDs(slotSessions("bee", "cat", "ant", "dog", "elk")); !slices.Equal(got, want) {
		t.Fatalf("ant went to %v, want %v", got, want)
	}
	if ant := capsuleAt(t, p, "ant"); ant.Origin.X < -1 || ant.Origin.X+ant.Size.W > 601 {
		t.Fatalf("ant is out of view at %v", ant)
	}
}

// A screen reader is told a capsule's new name once its agent is renamed.
func TestARenamedCapsuleTellsItsName(t *testing.T) {
	m, p := newTeamProbe(t, 900, "ant", "bee")
	at := capsuleAt(t, p, "ant")
	all := slotSessions("lead", "ant", "bee")
	for _, s := range all[1:] {
		s.ParentSessionId = "lead000000"
	}
	all[1].Name = "wasp"
	signal.Set(m.sessions.Sessions, all)
	p.Frame()
	if got := capsuleAt(t, p, "wasp"); got != at {
		t.Fatalf("wasp is at %v, want %v", got, at)
	}
	if _, ok := p.Semantics().Find(ggui.RoleButton, "ant"); ok {
		t.Fatal("the capsule still tells its old name")
	}
}

// A plain wheel moves a row wider than its place, and leaves one that fits.
func TestAPlainWheelMovesTheRow(t *testing.T) {
	_, p := newTeamProbe(t, 600, "ant", "bee", "cat", "dog", "elk")
	over := capsuleAt(t, p, "bee").Center()
	x := func() float64 { return capsuleAt(t, p, "bee").Origin.X }
	start := x()
	turn := func(by float64) {
		p.Scroll(over, ggui.Pt(0, by))
		settleCapsules(p)
	}
	turn(-3)
	moved := x()
	if moved >= start {
		t.Fatalf("a wheel down left bee at %v", moved)
	}
	turn(3)
	if got := x(); got != start {
		t.Fatalf("a wheel back up left bee at %v, want %v", got, start)
	}
	p.ScrollWith(over, ggui.Pt(0, -3), ggui.Mods{Shift: true})
	settleCapsules(p)
	if got := x(); got != moved {
		t.Fatalf("with Shift bee went to %v, want %v as without", got, moved)
	}
}

// In a window, whose platform says how far a notch scrolls, a wheel moves the
// row that far. A swipe up or down on a trackpad is not the row's.
func TestAWheelInAWindowMovesTheRow(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	t.Cleanup(m.shutdown)
	m.setAgentView(func(p *prefs) { p.AgentSort = agentSortName })
	setTeam(m, "ant", "bee", "cat", "dog", "elk")
	p := ggui.NewWindowProbe(func() ggui.Widget { return dockTeam(m, "lead000000", m.chatState("lead000000")) }, ggui.Sz(600, 300))
	t.Cleanup(p.Close)
	settle := func() {
		for range 40 {
			p.Step(16 * time.Millisecond)
		}
	}
	settle()
	bee := func() ggui.Rect {
		t.Helper()
		f, ok := p.Find("bee")
		if !ok {
			t.Fatal("no capsule bee")
		}
		return f.Rect
	}
	start, over := bee().Origin.X, bee().Center()
	p.Wheel(over, ggui.Pt(0, -1), 53)
	settle()
	if got := bee().Origin.X; got != start-53 {
		t.Fatalf("a notch of 53 took bee from %v to %v", start, got)
	}
	p.Trackpad(over, ggui.Pt(0, -30))
	settle()
	if got := bee().Origin.X; got != start-53 {
		t.Fatalf("a swipe up took bee to %v", got)
	}
}
