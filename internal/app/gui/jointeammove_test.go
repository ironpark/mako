package gui

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/protocol"
	shared "github.com/ironpark/mako/internal/wire/workspace"
)

// spacedTeamRig is a teamRig of ant in /w/a, bee in /w/b and cat in /w/c, a
// space for each of the folders and one more, and the spaces that keep them.
func spacedTeamRig(t *testing.T, group string, working []string, kept map[string]string) *teamRig {
	t.Helper()
	list := []*protocol.SessionInfo{idleIn("ant", "/w/a"), idleIn("bee", "/w/b"), idleIn("cat", "/w/c")}
	for _, s := range list {
		if slices.Contains(working, s.GetId()) {
			s.Status = protocol.AgentWorking
		}
	}
	r := newTeamRig(t, list...)
	r.setAgentView(func(p *prefs) { p.AgentGroup = group })
	spaces := []space{
		{ID: "a", Projects: []string{dirKey("local", "/w/a")}},
		{ID: "b", Projects: []string{dirKey("local", "/w/b")}},
		{ID: "c", Projects: []string{dirKey("local", "/w/c")}},
		{ID: "d"},
	}
	for id, in := range kept {
		i := spaceIndex(spaces, in)
		spaces[i].Sessions = append(spaces[i].Sessions, shared.SessionKey("local", id))
	}
	r.shows(t)
	signal.Set(r.Spaces, spaceList{Spaces: spaces})
	r.p.Frame()
	return r
}

func (r *teamRig) wantTogether(t *testing.T, when, id, lead string, at int) {
	t.Helper()
	var in [5][]string
	for i := 1; i < len(in); i++ {
		for _, g := range signal.Untrack(func() []sessionGroup { return r.spaceSections(newSidebarState(r.model), i) }) {
			in[i] = append(in[i], sessionIDs(g.Sessions)...)
		}
	}
	if !slices.Contains(in[at], id) || !slices.Contains(in[at], lead) {
		t.Fatalf("%s: %s and %s are not both listed in space %d: %q", when, id, lead, at, in[1:])
	}
}

// settle has every agent done, and the moves waiting for that made.
func (r *teamRig) settle(t *testing.T) {
	t.Helper()
	for _, s := range r.sessions.peekList() {
		r.editSession(s.GetId(), func(s *protocol.SessionInfo) { s.Status = protocol.AgentIdle })
	}
	now := time.Now().Add(time.Hour)
	r.checkMoves(now)
	r.checkMoves(now.Add(time.Minute))
	r.until(t, "the moves", func() bool {
		for _, mv := range signal.Peek(r.sessions.Moves) {
			if mv.state != moveSettled {
				return false
			}
		}
		return true
	})
}

// Grouped by project, an agent that joins a lead kept apart from its project
// ends in the lead's space, not in the project's.
func TestJoiningALeadKeptApartFromItsProject(t *testing.T) {
	r := spacedTeamRig(t, agentGroupFolder, []string{"ant"}, map[string]string{"bee": "d"})
	r.setSpace(allSpace)
	r.joinTeam("ant", "bee")
	r.until(t, "joined", func() bool { return r.teams()["ant"] == "bee" && r.moveOf("ant") != nil })
	r.wantTogether(t, "waiting", "ant", "bee", 4)
	r.settle(t)
	r.wantTogether(t, "moved", "ant", "bee", 4)
}

// A lead that waits to move is listed where it goes, and an agent that joins
// it there stays with it.
func TestJoiningALeadThatWaitsToMove(t *testing.T) {
	for _, group := range []string{agentGroupNone, agentGroupFolder} {
		t.Run(group, func(t *testing.T) {
			r := spacedTeamRig(t, group, []string{"ant", "bee"}, nil)
			r.setSpace(3)
			r.moveSession("bee", sessionGroup{Key: dirKey("local", "/w/c"), NodeID: "local", Project: "/w/c"})
			r.wantTogether(t, "bee waits", "cat", "bee", 3)
			r.joinTeam("cat", "bee")
			r.until(t, "joined", r.ledBy("cat", "bee"))
			r.wantTogether(t, "waiting", "cat", "bee", 3)
			r.settle(t)
			r.wantTogether(t, "moved", "cat", "bee", 3)
		})
	}
}

// An agent that waits to move goes to the space of the lead it joins meanwhile,
// and with the team undone to where it was to go.
func TestJoiningWhileWaitingToMove(t *testing.T) {
	r := spacedTeamRig(t, agentGroupNone, []string{"ant"}, map[string]string{"bee": "a"})
	r.setSpace(allSpace)
	r.moveSession("ant", sessionGroup{Key: dirKey("local", "/w/c"), NodeID: "local", Project: "/w/c"})
	r.wantTogether(t, "ant waits", "ant", "cat", 3)
	r.joinTeam("ant", "bee")
	r.until(t, "joined", r.ledBy("ant", "bee"))
	r.wantTogether(t, "waiting", "ant", "bee", 1)
	r.p.Tap("Undo")
	r.until(t, "undone", r.ledBy("ant", ""))
	r.wantTogether(t, "undone", "ant", "cat", 3)
	r.joinTeam("ant", "bee")
	r.until(t, "joined", r.ledBy("ant", "bee"))
	r.settle(t)
	r.wantTogether(t, "moved", "ant", "bee", 1)
}

// Undoing a team takes back the move it asked for, and says so if the turn was
// stopped for that: the agent does not go on by itself.
func TestUndoOfATeamWhoseMoveStoppedATurn(t *testing.T) {
	r := spacedTeamRig(t, agentGroupFolder, []string{"ant"}, nil)
	r.setSpace(allSpace)
	r.joinTeam("ant", "bee")
	r.until(t, "joined", func() bool { return r.teams()["ant"] == "bee" && r.moveOf("ant") != nil })
	mv := r.moveOf("ant")
	mv.turnStop = turnStop{stopping: true, stop: new(int)}
	r.setMove("ant", mv)
	r.p.Tap("Undo")
	r.until(t, "undone", r.ledBy("ant", ""))
	if r.moveOf("ant") != nil {
		t.Fatal("ant still moves")
	}
	if got := r.p.Semantics().String(); !strings.Contains(got, "Its turn was stopped") {
		t.Fatalf("no word of the stopped turn in\n%s", got)
	}
}

// The tint of a lead's row, that it can be deleted, follows the agents deleted
// with it: those it started, and those they did, but none the user put in a team
// of theirs, nor what such a one started.
func TestALeadsTintFollowsOnlyThoseThatGoWithIt(t *testing.T) {
	for name, c := range map[string]struct {
		atWork string
		joined []string
		want   bool
	}{
		"one it started":                {"kid", nil, false},
		"one that joined":               {"kid", []string{"kid"}, true},
		"one below one it started":      {"grandkid", nil, false},
		"one that joined below":         {"grandkid", []string{"grandkid"}, true},
		"one below one that joined":     {"grandkid", []string{"kid"}, true},
		"one it started beside another": {"mate", []string{"kid"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			list := inFolder("lead", "kid", "grandkid", "mate")
			under(list[1], "lead")
			under(list[2], "kid")
			under(list[3], "lead")
			for _, s := range list {
				s.AgentWork = &protocol.AgentWork{CanClose: true}
				s.Joined = slices.Contains(c.joined, s.GetId())
			}
			r := newTeamRig(t, list...)
			tinted := func() bool { return rowShareOf(r.model, "lead", false).Stage == rowMerged }
			if !tinted() {
				t.Fatal("with all of them done the lead's row has no tint")
			}
			r.editSession(c.atWork, func(s *protocol.SessionInfo) { s.Status = protocol.AgentWorking })
			if got := tinted(); got != c.want {
				t.Errorf("with %s at work the lead's row is tinted: %v, want %v", c.atWork, got, c.want)
			}
		})
	}
}

// An agent kept in a space only with its lead is listed there no more once it
// is known to have left the team.
func TestAnAgentOutOfItsTeamLeavesItsLeadsSpace(t *testing.T) {
	lead, member := idleIn("lead", "/w/a"), under(idleIn("member", "/w/b"), "lead")
	r := newTeamRig(t, lead, member)
	signal.Set(r.Spaces, spaceList{Spaces: []space{{ID: "first"}, {ID: "kept", Sessions: []string{shared.KeyOf(lead)}}}})
	r.sessions.noteSubagentParent(member)
	r.editSession("member", func(s *protocol.SessionInfo) { s.ParentSessionId = "" })
	left, _ := r.session("member")
	if got := r.whereabouts().of(left); got != 2 {
		t.Fatalf("remembered under its lead the agent is in space %d, want 2", got)
	}
	r.sessions.noteSubagentParent(left)
	if got := r.whereabouts().of(left); got != 1 {
		t.Errorf("out of the team the agent is in space %d, want 1", got)
	}
}
