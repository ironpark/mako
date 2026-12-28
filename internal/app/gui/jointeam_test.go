package gui

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

// teamRig is a window whose daemon puts agents in teams, refusing with what
// refuse returns, and moves them to other folders. led and moved hear of what it
// was asked.
type teamRig struct {
	*model
	p          *ggui.Probe
	led, moved chan string
	refuse     func(id, lead string) error
	from       chan *string  // who had to lead it for each change asked for
	gate       chan struct{} // holds back the answer to a move until closed, nil for not
}

func newTeamRig(t *testing.T, sessions ...*protocol.SessionInfo) *teamRig {
	t.Helper()
	useEnglish(t)
	rig := &teamRig{from: make(chan *string, 64), led: make(chan string, 64), moved: make(chan string, 64)}
	rig.model, _ = fakeDaemonModel(t, func(s *transport.Stream, env *protocol.Envelope) bool {
		switch env.Type() {
		case protocol.TypeSetSessionParent:
			req, _ := protocol.Body[*protocol.SetSessionParent](env)
			rig.from <- req.FromSessionId
			rig.led <- req.GetSessionId() + "<" + req.GetParentSessionId()
			if rig.refuse != nil {
				if err := rig.refuse(req.GetSessionId(), req.GetParentSessionId()); err != nil {
					return s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: err.Error()}) == nil
				}
			}
			return s.Send(protocol.TypeSessionInfo, env.GetId(), &protocol.SessionInfo{
				Id: req.GetSessionId(), NodeId: "local", ParentSessionId: req.GetParentSessionId(), Joined: req.GetParentSessionId() != "",
			}) == nil
		case protocol.TypeSwitchSessionAgent:
			req, _ := protocol.Body[*protocol.SwitchSessionAgent](env)
			rig.moved <- req.GetSessionId() + ">" + req.GetProject()
			if rig.gate != nil {
				<-rig.gate
			}
			return s.Send(protocol.TypeSwitchSessionAgentResult, env.GetId(), &protocol.SwitchSessionAgentResult{
				Session: &protocol.SessionInfo{Id: req.GetSessionId(), NodeId: "local", Agent: req.GetAgent(), Project: req.GetProject(), State: protocol.StateRunning, Status: protocol.AgentIdle},
			}) == nil
		}
		return false
	})
	signal.Set(rig.sessions.Conn, connState{Self: &protocol.Node{Id: "local", Name: "local", Source: "self", Revision: protocol.Revision}})
	signal.Set(rig.sessions.Sessions, sessions)
	rig.noteSubagentParents(sessions)
	rig.setAgentView(func(p *prefs) {
		p.AgentSort, p.AgentCompact, p.AgentGroup, p.AgentOrder = agentSortManual, true, agentGroupNone, sessionIDs(sessions)
	})
	return rig
}

// shows opens the window.
func (r *teamRig) shows(t *testing.T) {
	t.Helper()
	r.p = newShortcutsProbe(t, r.model)
	r.post = r.p.Post
	t.Cleanup(func() { r.post = nil })
	for range 3 {
		r.p.Frame()
	}
}

// until runs the window until ok.
func (r *teamRig) until(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); !ok(); r.p.Frame() {
		if time.Now().After(end) {
			t.Fatalf("%s: the list is %v, the teams %v", what, r.names(), r.teams())
		}
		time.Sleep(2 * time.Millisecond)
	}
	for range 3 {
		r.p.Frame()
	}
	r.p.Advance(2 * agentEaseTime)
	r.p.Frame()
}

// asks is what the daemon was asked for since, "" for nothing.
func (r *teamRig) asks() string {
	select {
	case q := <-r.led:
		return q
	case <-time.After(50 * time.Millisecond):
		return ""
	}
}

func (r *teamRig) listed() agentList {
	return signal.Untrack(func() agentList {
		return r.listAgents(newSidebarState(r.model), r.spacesNow().Space, signal.Get(newSidebarState(r.model).view))
	})
}

func (r *teamRig) names() []string { return r.listed().ids() }

// teams are who leads each agent.
func (r *teamRig) teams() map[string]string {
	leads := map[string]string{}
	for _, s := range r.sessions.peekList() {
		if s.GetParentSessionId() != "" {
			leads[s.GetId()] = s.GetParentSessionId()
		}
	}
	return leads
}

func (r *teamRig) ledBy(id, lead string) func() bool {
	return func() bool { return r.teams()[id] == lead }
}

func (r *teamRig) row(t *testing.T, name string) ggui.Point {
	t.Helper()
	return sidebarRowAt(t, r.p, name)
}

func (r *teamRig) want(t *testing.T, when string, rows ...string) {
	t.Helper()
	if got := r.names(); !slices.Equal(got, rows) {
		t.Fatalf("%s: the list is %v, want %v", when, got, rows)
	}
}

func under(s *protocol.SessionInfo, lead string) *protocol.SessionInfo {
	s.ParentSessionId = lead
	return s
}

func inFolder(ids ...string) []*protocol.SessionInfo {
	var out []*protocol.SessionInfo
	for _, id := range ids {
		out = append(out, idleIn(id, "/w/a"))
	}
	return out
}

// An agent dropped on the middle of another's row joins it, last of its team,
// whether that has one or not. Dropped by its edge, or between two leads, it is
// only put in order.
func TestAnAgentDroppedOnARowJoins(t *testing.T) {
	r := newTeamRig(t, inFolder("ant", "bee", "cat", "dog")...)
	r.shows(t)
	dragRow(t, r.p, r.row(t, "dog"), r.row(t, "bee"))
	r.until(t, "dog dropped on bee, which leads none", r.ledBy("dog", "bee"))
	r.want(t, "dog dropped on bee", "ant", "bee", "dog", "cat")
	dragRow(t, r.p, r.row(t, "cat"), r.row(t, "bee"))
	r.until(t, "cat dropped on bee, which leads dog", r.ledBy("cat", "bee"))
	r.want(t, "cat dropped on bee", "ant", "bee", "dog", "cat")
	if got, _ := r.session("cat"); !got.GetJoined() {
		t.Fatal("cat counts as spawned by bee")
	}

	r = newTeamRig(t, inFolder("ant", "bee", "cat", "dog")...)
	r.shows(t)
	height := r.row(t, "bee").Y - r.row(t, "ant").Y
	dragRow(t, r.p, r.row(t, "dog"), r.row(t, "bee").Add(ggui.Pt(0, height/2)))
	r.want(t, "dog dropped between bee and cat", "ant", "bee", "dog", "cat")
	dragRow(t, r.p, r.row(t, "cat"), r.row(t, "ant").Add(ggui.Pt(0, -height/2)))
	r.want(t, "cat dropped above ant", "cat", "ant", "bee", "dog")
	if q := r.asks(); q != "" {
		t.Fatalf("a drop beside the rows asked for %s", q)
	}
}

// An agent dropped among the rows of a team's card joins there, one of another
// lead's as well, and one of the card itself is only put in order.
func TestAnAgentDroppedInACardJoinsInPlace(t *testing.T) {
	list := inFolder("ant", "bee", "cat", "dog", "elk", "fox")
	under(list[1], "ant")
	under(list[2], "ant")
	under(list[5], "elk")
	r := newTeamRig(t, list...)
	r.shows(t)
	dragRow(t, r.p, r.row(t, "dog"), r.row(t, "cat").Add(ggui.Pt(0, -6)))
	r.until(t, "dog dropped over cat", r.ledBy("dog", "ant"))
	r.want(t, "dog dropped over cat", "ant", "bee", "dog", "cat", "elk", "fox")
	dragRow(t, r.p, r.row(t, "fox"), r.row(t, "bee").Add(ggui.Pt(0, -4)))
	r.until(t, "fox dropped over bee", r.ledBy("fox", "ant"))
	r.want(t, "fox dropped over bee", "ant", "fox", "bee", "dog", "cat", "elk")
	for r.asks() != "" {
	}
	dragRow(t, r.p, r.row(t, "cat"), r.row(t, "fox").Add(ggui.Pt(0, -6)))
	r.want(t, "cat dragged up its card", "ant", "cat", "fox", "bee", "dog", "elk")
	if q := r.asks(); q != "" {
		t.Fatalf("ordering a card asked for %s", q)
	}
}

// While an agent is dragged where it would join, the row or card is outlined,
// with a line where among its rows it would go, and nothing is while the drop
// only orders the rows, or could not join.
func TestATeamIsOutlinedWhileADropWouldJoinIt(t *testing.T) {
	list := inFolder("ant", "bee", "cat", "dog", "elk")
	under(list[1], "ant")
	under(list[2], "ant")
	r := newTeamRig(t, list...)
	drags := agentDrags{}
	r.p = ggui.ProbeBuilder(func() ggui.Widget {
		st := newSidebarState(r.model)
		l := r.listAgents(st, allSpace, signal.Get(st.view))
		return widget.Padding(agentRows(r.model, signal.Get(st.view), l, nil, nil, &rowReveal{}, &launchReveal{}, drags), 120, 0, 0, 0)
	}, ggui.Sz(190, 600))
	t.Cleanup(r.p.Close)
	r.p.Frame()
	shown := &teamDropRows{drag: drags.of("none:"), teams: [][]string{{"ant", "bee", "cat"}, {"dog"}, {"elk"}}, kids: map[string]*agentDrag{"ant": drags.of("none::ant")}}
	// over holds agent id at a point, and says what is outlined, and how far
	// down the list the line is, -1 for none.
	over := func(id string, at ggui.Point) (string, float64) {
		t.Helper()
		from := r.row(t, id)
		r.p.Press(from)
		for i := 1; i <= 8; i++ {
			r.p.Move(ggui.Pt(from.X, from.Y+(at.Y-from.Y)*float64(i)/8))
			r.p.Frame()
		}
		r.p.Advance(2 * agentEaseTime)
		r.p.Frame()
		lead, line := "", -1.0
		if card, _, ok := shown.outlined(); ok {
			lead = shown.drag.aim.lead
			if rows := map[string]float64{"ant": 3, "elk": 1}[lead]; card.Size.H < rows*r.p.FindAll(ggui.RoleButton)[0].Rect.Size.H {
				t.Errorf("the outline of %s is %v", lead, card)
			}
		}
		if y, ok := shown.landsAt(); ok {
			line = y
		}
		for _, d := range drags {
			// Over a team the row held is beside the names, and else over its list.
			if aside := d.aside.Value(ggui.FrameTime()); d.id != "" && (aside >= agentAside) != (lead != "" || line >= 0) {
				t.Errorf("%s is held %v aside with %q outlined, a line at %v", id, aside, lead, line)
			}
		}
		r.p.Type(ggui.Mods{}, ggui.KeyEscape)
		r.p.Release(at)
		r.p.Frame()
		r.p.Advance(2 * agentEaseTime)
		r.p.Frame()
		if shown.drag.aim != (teamAim{}) {
			t.Fatal("the outline stays after the drag")
		}
		return lead, line
	}
	bee, cat, elk := r.row(t, "bee"), r.row(t, "cat"), r.row(t, "elk")
	height := cat.Y - bee.Y
	if lead, line := over("dog", r.row(t, "ant")); lead != "ant" || line >= 0 {
		t.Errorf("over the lead: %q is outlined, a line at %v", lead, line)
	}
	lead, line := over("dog", cat.Add(ggui.Pt(0, -5)))
	above, between := over("dog", bee.Add(ggui.Pt(0, -5)))
	if lead != "ant" || above != "ant" || line-between < height-1 || line-between > height+1 {
		t.Errorf("over the card: %q and %q are outlined, lines at %v and %v", lead, above, line, between)
	}
	if lead, line := over("dog", elk); lead != "elk" || line >= 0 {
		t.Errorf("over a row alone: %q is outlined, a line at %v", lead, line)
	}
	for what, c := range map[string]struct {
		id string
		at ggui.Point
	}{
		"between two rows":       {"dog", elk.Add(ggui.Pt(0, height/2))},
		"in its own card":        {"cat", bee},
		"its own lead's row":     {"cat", r.row(t, "ant")},
		"on one of its own team": {"ant", bee},
	} {
		if lead, line := over(c.id, c.at); lead != "" || line >= 0 {
			t.Errorf("%s: %q is outlined, a line at %v", what, lead, line)
		}
	}
	if lead, line := over("cat", elk.Add(ggui.Pt(0, height/2))); lead != "" || line < 0 {
		t.Errorf("leaving: %q is outlined, a line at %v", lead, line)
	}
	if len(r.teams()) != 2 || r.asks() != "" {
		t.Fatalf("drags taken back changed the teams: %v", r.teams())
	}
}

// A folded team takes an agent on its lead's row, which counts it at once.
func TestAFoldedTeamTakesAnAgentIn(t *testing.T) {
	list := inFolder("ant", "bee", "cat", "dog")
	under(list[1], "ant")
	r := newTeamRig(t, list...)
	r.foldTeam("ant", true)
	r.shows(t)
	if _, ok := r.p.Semantics().Find(ggui.RoleText, "+1"); !ok {
		t.Fatalf("no +1 in\n%s", r.p.Semantics().String())
	}
	dragRow(t, r.p, r.row(t, "dog"), r.row(t, "ant"))
	r.until(t, "dog dropped on ant", r.ledBy("dog", "ant"))
	r.want(t, "dog dropped on ant", "ant", "bee", "dog", "cat")
	if got := r.listed().rows(); !slices.Equal(got, []string{"ant", "cat"}) {
		t.Fatalf("the rows are %v", got)
	}
	if _, ok := r.p.Semantics().Find(ggui.RoleText, "+2"); !ok {
		t.Fatalf("no +2 in\n%s", r.p.Semantics().String())
	}
}

// An agent dragged out of the card leaves the team, one its lead spawned too,
// and is where it was dropped.
func TestAnAgentDraggedOutOfItsCardLeaves(t *testing.T) {
	list := inFolder("ant", "bee", "cat", "dog", "elk")
	under(list[1], "ant")
	under(list[2], "ant")
	r := newTeamRig(t, list...)
	r.shows(t)
	height := r.row(t, "elk").Y - r.row(t, "dog").Y
	dragRow(t, r.p, r.row(t, "bee"), r.row(t, "dog").Add(ggui.Pt(0, height/2)))
	r.until(t, "bee dropped between dog and elk", r.ledBy("bee", ""))
	r.want(t, "bee dropped between dog and elk", "ant", "cat", "dog", "bee", "elk")
	dragRow(t, r.p, r.row(t, "cat"), r.row(t, "elk").Add(ggui.Pt(0, 30)))
	r.until(t, "cat dropped under elk", r.ledBy("cat", ""))
	r.want(t, "cat dropped under elk", "ant", "dog", "bee", "elk", "cat")
}

// An agent that joins or leaves brings its own team along, and is not to be put
// in it, at any depth.
func TestATeamGoesAlongAndMakesNoRing(t *testing.T) {
	list := inFolder("ant", "bee", "cat", "dog", "elk")
	under(list[2], "bee")
	under(list[3], "cat")
	r := newTeamRig(t, list...)
	r.shows(t)
	for _, to := range []string{"bee", "cat", "dog"} {
		if r.canJoinTeam("bee", to) {
			t.Fatalf("bee may join %s", to)
		}
	}
	if r.canJoinTeam("cat", "bee") || !r.canJoinTeam("dog", "bee") {
		t.Fatal("only one led by another may join bee")
	}
	dragRow(t, r.p, r.row(t, "bee"), r.row(t, "elk"))
	r.until(t, "bee dropped on elk", r.ledBy("bee", "elk"))
	r.want(t, "bee dropped on elk", "ant", "elk", "bee", "cat", "dog")
	if got := r.teams(); got["cat"] != "bee" || got["dog"] != "cat" {
		t.Fatalf("bee's team is %v", got)
	}
	dragRow(t, r.p, r.row(t, "cat"), r.row(t, "ant").Add(ggui.Pt(0, -14)))
	r.until(t, "cat dropped above ant", r.ledBy("cat", ""))
	r.want(t, "cat dropped above ant", "cat", "dog", "ant", "elk", "bee")
}

// Not offered: a shell, an agent of another node or of one whose daemon is
// older, and one an agent of another node leads.
func TestWhoCannotJoin(t *testing.T) {
	list := inFolder("ant", "bee", "cat", "dog")
	list[1].Agent = "shell"
	list[2].NodeId = "far"
	list[3].ParentSessionId, list[3].ParentNodeId = "cat", "far"
	r := newTeamRig(t, list...)
	signal.Set(r.sessions.Nodes, []*protocol.Node{{Id: "far", Revision: protocol.Revision}})
	for _, pair := range [][2]string{{"bee", "ant"}, {"ant", "bee"}, {"cat", "ant"}, {"ant", "cat"}, {"dog", "ant"}, {"ant", "ant"}, {"ant", "gone"}} {
		if r.canJoinTeam(pair[0], pair[1]) {
			t.Errorf("%s may join %s", pair[0], pair[1])
		}
	}
	if r.canLeaveTeam("dog") || r.canLeaveTeam("ant") {
		t.Error("one led from another node, or by none, may leave")
	}
	list = append(inFolder("ant", "bee"), idleIn("cat", "/w/a"), idleIn("dog", "/w/a"))
	list[2].NodeId, list[3].NodeId = "far", "far"
	signal.Set(r.sessions.Sessions, list)
	if !r.canJoinTeam("ant", "bee") || !r.canJoinTeam("cat", "dog") {
		t.Fatal("two of one node may not join")
	}
	signal.Set(r.sessions.Nodes, []*protocol.Node{{Id: "far", Revision: protocol.RevisionSessionParent - 1}})
	if r.canJoinTeam("cat", "dog") {
		t.Error("offered on an older node")
	}
}

// What the daemon refuses changes nothing.
func TestARefusedTeamChangesNothing(t *testing.T) {
	r := newTeamRig(t, inFolder("ant", "bee", "cat")...)
	r.refuse = func(string, string) error { return errors.New("no") }
	r.shows(t)
	dragRow(t, r.p, r.row(t, "cat"), r.row(t, "ant"))
	r.until(t, "the refusal", func() bool { _, ok := r.p.Find("Could not change the team"); return ok })
	r.want(t, "refused", "ant", "bee", "cat")
	if len(r.teams()) != 0 {
		t.Fatalf("the teams are %v", r.teams())
	}
}

// Undo takes back the team and the order, and where it was in another team puts
// it in that again.
func TestUndoOfATeam(t *testing.T) {
	list := inFolder("ant", "bee", "cat", "dog")
	under(list[1], "ant")
	r := newTeamRig(t, list...)
	r.shows(t)
	dragRow(t, r.p, r.row(t, "bee"), r.row(t, "dog"))
	r.until(t, "bee dropped on dog", r.ledBy("bee", "dog"))
	r.want(t, "bee dropped on dog", "ant", "cat", "dog", "bee")
	if _, ok := r.p.Find("Added bee to the team of dog"); !ok {
		t.Fatalf("no notice in\n%s", r.p.Semantics().String())
	}
	r.p.Tap("Undo")
	r.until(t, "undone", r.ledBy("bee", "ant"))
	r.want(t, "undone", "ant", "bee", "cat", "dog")
	if got := []string{r.asks(), r.asks(), r.asks()}; !slices.Equal(got, []string{"bee<dog", "bee<ant", ""}) {
		t.Fatalf("the daemon was asked for %v", got)
	}
}

// A change of a team asked for amid another waits for its answer, and an undo
// says whose team it takes the agent out of.
func TestTeamChangesOfAnAgentGoInTurn(t *testing.T) {
	r := newTeamRig(t, inFolder("ant", "bee", "cat", "dog")...)
	answer := make(chan struct{})
	r.refuse = func(string, string) error { <-answer; return nil }
	r.shows(t)
	r.setTeam("cat", "ant", func() {})
	r.setTeam("cat", "bee", func() {})
	r.setTeam("cat", "dog", func() {})
	for _, want := range []string{"cat<ant", "cat<bee", "cat<dog"} {
		if got := []string{r.asks(), r.asks()}; !slices.Equal(got, []string{want, ""}) {
			t.Fatalf("the daemon was asked for %v, want %s alone", got, want)
		}
		if from := <-r.from; from != nil {
			t.Fatalf("%s only from %q", want, *from)
		}
		answer <- struct{}{}
		r.until(t, want, r.ledBy("cat", want[4:]))
	}
	close(answer)
	if len(r.sessions.teamTurns) != 0 {
		t.Fatalf("turns are left: %v", r.sessions.teamTurns)
	}
	r.p.Tap("Undo") // of the first notice still shown, whose team it has left since
	r.until(t, "the undo asked", func() bool { return len(r.from) == 1 })
	if from := <-r.from; from == nil || *from != "ant" {
		t.Errorf("the undo is not of ant's team alone: %v", from)
	}
}

// Grouped by project, joining an agent of another project moves the agent
// there, once it is done, and stays if that is taken back. Leaving for another
// project's group moves it too.
func TestJoiningAcrossProjects(t *testing.T) {
	bee := idleIn("bee", "/w/b")
	bee.Status = protocol.AgentWorking
	r := newTeamRig(t, idleIn("ant", "/w/a"), idleIn("cat", "/w/a"), bee, idleIn("dog", "/w/b"))
	r.setAgentView(func(p *prefs) { p.AgentGroup = agentGroupFolder })
	r.shows(t)
	dragRow(t, r.p, r.row(t, "bee"), r.row(t, "ant"))
	r.until(t, "bee dropped on ant", r.ledBy("bee", "ant"))
	if mv := r.moveOf("bee"); mv == nil || mv.dir != "/w/a" || mv.state != moveWaiting {
		t.Fatalf("bee's move is %+v", mv)
	}
	r.cancelMove("bee")
	r.p.Frame()
	if r.moveOf("bee") != nil || r.teams()["bee"] != "ant" {
		t.Fatal("taking back the move took bee out of the team")
	}

	dragRow(t, r.p, r.row(t, "dog"), r.row(t, "ant"))
	r.until(t, "dog dropped on ant", func() bool { s, _ := r.session("dog"); return s.GetProject() == "/w/a" })
	if got := <-r.moved; got != "dog>/w/a" || r.teams()["dog"] != "ant" {
		t.Fatalf("dropped on ant, dog moved %s, led by %s", got, r.teams()["dog"])
	}
	r.want(t, "dog dropped on ant", "ant", "dog", "cat", "bee")
	dragRow(t, r.p, r.row(t, "dog"), r.row(t, "bee").Add(ggui.Pt(0, 14)))
	r.until(t, "dog dropped under bee", func() bool { s, _ := r.session("dog"); return s.GetProject() == "/w/b" })
	if r.teams()["dog"] != "" {
		t.Fatal("dog is in the team it was dragged out of")
	}
	r.want(t, "dog dropped under bee", "ant", "cat", "bee", "dog")

	r.joinTeam("dog", "ant") // as the menu does
	r.until(t, "dog put with ant", func() bool { s, _ := r.session("dog"); return s.GetProject() == "/w/a" && r.teams()["dog"] == "ant" })
	r.want(t, "dog put with ant", "ant", "dog", "cat", "bee")
}

// A poll begun before the daemon answered has the agent where it was, and is not
// believed.
func TestAnOldPollKeepsTheTeam(t *testing.T) {
	r := newTeamRig(t, inFolder("ant", "bee")...)
	before := time.Now()
	r.landTeam(&protocol.SessionInfo{Id: "bee", ParentSessionId: "ant", Joined: true}, r.whereabouts(), nil)
	poll := func(start time.Time) string {
		list := inFolder("ant", "bee")
		r.sessions.keepLeads(list, start)
		return list[1].GetParentSessionId()
	}
	if got := poll(before); got != "ant" {
		t.Fatalf("a poll begun before has bee led by %q", got)
	}
	if got := poll(time.Now().Add(time.Second)); got != "" {
		t.Fatalf("a poll begun after is overruled with %q", got)
	}
}

// Joining a lead in another space takes the agent there, and those of its team
// that were with it. Its project, the others in it, and those its team has
// elsewhere, two levels down as well, stay where they are.
func TestJoiningALeadInAnotherSpace(t *testing.T) {
	m := hubAndGame(t, "lead", "ant", "kid<ant", "far<kid", "farther<far", "mate")
	m.keepFor(t, "third", "far")
	m.keepFor(t, "game", "lead")
	wantListed(t, "before", m, 1, "ant", "kid", "mate")
	wantListed(t, "before", m, 3, "far", "farther")
	before := signal.Peek(m.Spaces).Spaces

	m.landTeam(&protocol.SessionInfo{Id: "ant", ParentSessionId: "lead", Joined: true}, m.whereabouts(), nil)
	wantListed(t, "joined", m, 1, "mate")
	wantListed(t, "joined", m, 2, "ant", "kid", "lead")
	wantListed(t, "joined", m, 3, "far", "farther")
	if g := groupIn(t, m, 1); g.KeptIn != "" || g.Elsewhere != 5 {
		t.Fatalf("the project went along: %+v", g)
	}

	after := signal.Peek(m.Spaces).Spaces
	m.landTeam(&protocol.SessionInfo{Id: "ant"}, m.whereabouts(), func(spaces []space) []space { return restoreSessions(spaces, before, after) })
	wantListed(t, "undone", m, 1, "ant", "kid", "mate")
	wantListed(t, "undone", m, 2, "lead")
	wantListed(t, "undone", m, 3, "far", "farther")

	m.landTeam(&protocol.SessionInfo{Id: "ant", ParentSessionId: "lead", Joined: true}, m.whereabouts(), nil)
	m.landTeam(&protocol.SessionInfo{Id: "ant"}, m.whereabouts(), nil)
	wantListed(t, "left", m, 1, "mate")
	wantListed(t, "left", m, 2, "ant", "kid", "lead")
	wantListed(t, "left", m, 3, "far", "farther")
	if m.subagentParentID("ant") != "" {
		t.Fatal("the window remembers the lead ant left")
	}
}

// The spaces put in another order while the daemon answers are the same spaces.
func TestJoiningWhileTheSpacesAreReordered(t *testing.T) {
	m := hubAndGame(t, "lead", "ant", "kid<ant", "mate")
	m.keepFor(t, "game", "lead")
	was := m.whereabouts()
	m.updateSpaces(func(spaces []space) []space {
		slices.Reverse(spaces)
		return spaces
	})
	n := len(signal.Peek(m.Spaces).Spaces)
	m.landTeam(&protocol.SessionInfo{Id: "ant", ParentSessionId: "lead", Joined: true}, was, nil)
	wantListed(t, "joined", m, n, "mate")
	wantListed(t, "joined", m, n-1, "ant", "kid", "lead")
}

// The lead's own space may be its project's, which keeps none of its sessions.
func TestJoiningALeadInItsProjectsSpace(t *testing.T) {
	m := hubAndGame(t, "lead", "ant", "kid<ant", "leaf<kid")
	m.keepFor(t, "game", "ant")
	m.landTeam(&protocol.SessionInfo{Id: "ant", ParentSessionId: "lead", Joined: true}, m.whereabouts(), nil)
	wantListed(t, "joined", m, 1, "ant", "kid", "lead", "leaf")
	wantListed(t, "joined", m, 2)
}

// However agents join and leave, none is lost or listed twice, none leads
// itself, only the one moved has another lead, and no other changes space.
func TestTeamsLoseNoAgentAsTheyChange(t *testing.T) {
	r := rand.New(rand.NewPCG(7, 107))
	for round := range 40 {
		n := 3 + r.IntN(6)
		var ids []string
		for i := range n {
			id := fmt.Sprintf("s%d", i)
			if i > 0 && r.IntN(2) == 0 {
				id += fmt.Sprintf("<s%d", r.IntN(i))
			}
			ids = append(ids, id)
		}
		m := hubAndGame(t, ids...)
		signal.Set(m.sessions.Conn, connState{Self: &protocol.Node{Id: "local", Source: "self", Revision: protocol.Revision}})
		all := sessionIDs(m.sessions.peekList())
		for _, id := range all {
			if r.IntN(3) == 0 {
				m.keepFor(t, []string{"hub", "game", "third"}[r.IntN(3)], id)
			}
		}
		for step := range 25 {
			id, lead := all[r.IntN(n)], all[r.IntN(n)]
			family := indexSessions(m.sessions.peekList())
			if r.IntN(3) == 0 {
				lead = ""
				if !m.canLeaveTeam(id) {
					continue
				}
			} else if !m.canJoinTeam(id, lead) {
				if s := family.byID[id]; id != lead && s.GetParentSessionId() != lead && !slices.Contains(family.ancestors(lead), id) {
					t.Fatalf("round %d: %s may not join %s", round, id, lead)
				}
				continue
			}
			was := m.whereabouts()
			leads := map[string]string{}
			for _, s := range m.sessions.peekList() {
				leads[s.GetId()] = s.GetParentSessionId()
			}
			m.landTeam(&protocol.SessionInfo{Id: id, ParentSessionId: lead, Joined: lead != ""}, was, nil)
			leads[id] = lead
			now := m.whereabouts()
			var listed []string
			for i := 1; i <= 3; i++ {
				listed = append(listed, listedIn(m, i)...)
				signal.Set(m.sessions.FoldedTeams, map[string]bool{all[r.IntN(n)]: true})
				l := signal.Untrack(func() agentList {
					return m.listAgents(newSidebarState(m), i, agentView{Group: agentGroups[r.IntN(len(agentGroups))], Sort: agentSorts[r.IntN(len(agentSorts))]})
				})
				got := slices.Sorted(slices.Values(l.ids()))
				if want := listedIn(m, i); !slices.Equal(got, want) {
					t.Fatalf("round %d.%d: space %d has rows of %v, want %v", round, step, i, got, want)
				}
			}
			slices.Sort(listed)
			if !slices.Equal(listed, all) {
				t.Fatalf("round %d.%d: %s in the team of %q lists %v", round, step, id, lead, listed)
			}
			after := indexSessions(m.sessions.peekList())
			own := after.family(id)
			for _, s := range m.sessions.peekList() {
				if s.GetParentSessionId() != leads[s.GetId()] || slices.Contains(after.ancestors(s.GetId()), s.GetId()) {
					t.Fatalf("round %d.%d: %s is led by %q, want %q", round, step, s.GetId(), s.GetParentSessionId(), leads[s.GetId()])
				}
				at := was.of(s)
				if slices.Contains(own, s) && at == was.of(family.byID[id]) && lead != "" {
					at = was.of(family.byID[lead])
				}
				if now.of(s) != at {
					t.Fatalf("round %d.%d: %s in the team of %q put %s in space %d, want %d", round, step, id, lead, s.GetId(), now.of(s), at)
				}
			}
		}
	}
}

// Without dragging: the row's menu, or the command palette, puts an agent in
// the team picked, last of it, and takes it out.
func TestTeamsFromTheMenu(t *testing.T) {
	list := inFolder("ant", "bee", "cat", "dog")
	under(list[1], "ant")
	r := newTeamRig(t, list...)
	r.shows(t)
	item := func(row, name string) bool {
		t.Helper()
		r.p.ClickButton(r.row(t, row), ggui.MouseButtonRight)
		r.p.Frame()
		r.p.Frame()
		_, ok := r.p.Find(name)
		if ok {
			r.p.Tap(name)
		} else {
			r.p.Type(ggui.Mods{}, ggui.KeyEscape)
		}
		for range 3 {
			r.p.Frame()
		}
		return ok
	}
	if item("dog", "Take out of team") {
		t.Fatal("dog, in no team, can be taken out of one")
	}
	if !item("dog", "Add to team…") {
		t.Fatalf("no entry for a team in\n%s", r.p.Semantics().String())
	}
	if got := r.pickers.teamPickIn("").leads; !slices.Equal(got, []string{"ant", "bee", "cat"}) {
		t.Fatalf("dog can join %v", got)
	}
	r.p.TypeText(ggui.Mods{}, ggui.KeyA, "an")
	r.p.Frame()
	r.p.Type(ggui.Mods{}, ggui.KeyEnter)
	r.until(t, "ant picked for dog", r.ledBy("dog", "ant"))
	r.want(t, "ant picked for dog", "ant", "bee", "dog", "cat")
	if !item("bee", "Take out of team") {
		t.Fatal("bee cannot be taken out")
	}
	r.until(t, "bee taken out", r.ledBy("bee", ""))
	if got := r.names(); !slices.Equal(slices.Sorted(slices.Values(got)), sessionIDs(list)) {
		t.Fatalf("the list is %v", got)
	}

	r.selectSession("cat")
	for _, c := range r.commands() {
		switch c.ID {
		case "Add to team…":
			if c.Disabled {
				t.Error("the palette has no team for cat")
			}
		case "Take out of team":
			if !c.Disabled {
				t.Error("the palette takes cat out of no team")
			}
		}
	}
}

// The row over the lead's reply box, which is in the user's order whatever the
// sidebar is sorted by, has one that joins last, and Undo gives the order back.
func TestAnAgentJoinsLastInItsLeadsRow(t *testing.T) {
	list := inFolder("ant", "bee", "cat", "dog")
	under(list[2], "ant")
	under(list[3], "ant")
	r := newTeamRig(t, list...)
	was := []string{"bee", "ant", "dog", "cat"}
	r.setAgentView(func(p *prefs) { p.AgentOrder, p.AgentSort = was, agentSortRecent })
	r.shows(t)
	row := func() []string { return signal.Untrack(func() []string { return sessionIDs(r.teamInOrder("ant")) }) }
	r.joinTeam("bee", "ant")
	r.until(t, "bee put with ant", r.ledBy("bee", "ant"))
	if got := row(); !slices.Equal(got, []string{"dog", "cat", "bee"}) {
		t.Fatalf("the row is %v", got)
	}
	if by := signal.Peek(r.Prefs).AgentSort; by != agentSortRecent {
		t.Fatalf("joining sorts the agents by %q", by)
	}
	r.p.Tap("Undo")
	r.until(t, "undone", r.ledBy("bee", ""))
	if got := signal.Peek(r.Prefs).AgentOrder; !slices.Equal(got, was) {
		t.Fatalf("undone, the order is %v", got)
	}
}

// Deleting a lead warns of the agents it spawned, which go with it, and not of
// those the user put in its team, which stay.
func TestDeletingALeadSparesThoseWhoJoined(t *testing.T) {
	list := inFolder("ant", "bee")
	under(list[1], "ant").Joined = true
	r := newTeamRig(t, list...)
	ant, _ := r.session("ant")
	if r.hasChildren(ant) {
		t.Error("bee is taken for one that goes with ant")
	}
	r.editSession("bee", func(s *protocol.SessionInfo) { s.Joined = false })
	if !r.hasChildren(ant) {
		t.Error("bee, which ant spawned, does not count")
	}
}

// Undo takes an agent that joined a team out of it where who led it before, a
// plugin or a lead deleted since, is no session to put it under again.
func TestUndoWithNoTeamToGoBackTo(t *testing.T) {
	for _, before := range []string{"plugin:ci", "gone"} {
		list := inFolder("ant", "bee")
		under(list[1], before)
		r := newTeamRig(t, list...)
		r.refuse = func(_, lead string) error {
			if lead == before {
				return errors.New("unknown session")
			}
			return nil
		}
		r.shows(t)
		r.joinTeam("bee", "ant")
		r.until(t, "bee put with ant", r.ledBy("bee", "ant"))
		r.p.Tap("Undo")
		r.until(t, "undone, once led by "+before, r.ledBy("bee", ""))
	}
}

// Not offered: a lead in a stricter sandbox, which the daemon would refuse, also
// where both are in one.
func TestAStricterLeadIsNotOffered(t *testing.T) {
	r := newTeamRig(t, inFolder("open", "ssh", "shut")...)
	agents := map[string]agentspec.Agent{}
	for id, mode := range map[string]string{"open": agentspec.SandboxOff, "ssh": agentspec.SandboxWorkspaceSSH, "shut": agentspec.SandboxWorkspace} {
		agents[id] = agentspec.Agent{Sandbox: mode}
		s, _ := r.session(id)
		s.Agent = id
	}
	r.cfg.Agents = agents
	order := []string{"shut", "ssh", "open"}
	for i, id := range order {
		for j, lead := range order {
			if got, want := r.canJoinTeam(id, lead), i < j; i != j && got != want {
				t.Errorf("%s may join %s: %v, want %v", id, lead, got, want)
			}
		}
	}
}
