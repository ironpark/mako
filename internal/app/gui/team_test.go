package gui

import (
	"testing"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// The agents a session had mako spawn stand in its dock while they run,
// the one that asks the user marked so; a capsule opens its session.
func TestATeamStandsInItsSessionsDock(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{
		{Id: "s", Agent: "claude", Project: "/tmp", State: protocol.StateRunning},
		{Id: "k1", Agent: "claude", Name: "review", State: protocol.StateRunning, Status: protocol.AgentWorking, ParentSessionId: "s"},
		{Id: "k2", Agent: "codex", Name: "probe", State: protocol.StateRunning, Status: protocol.AgentWaiting, ParentSessionId: "s"},
		{Id: "k3", Agent: "codex", Name: "gone", State: protocol.StateExited, ParentSessionId: "s"},
		{Id: "x", Agent: "codex", Name: "stranger", State: protocol.StateRunning},
	})
	p := ggui.ProbeBuilder(func() ggui.Widget { return dockTeam(m, "s", m.chatState("s")) }, ggui.Sz(800, 300))
	defer p.Close()
	p.Frame()
	page := p.Semantics().String()
	for _, name := range []string{"review", "probe"} {
		if _, ok := p.Semantics().Find(ggui.RoleButton, name); !ok {
			t.Fatalf("no capsule for %s:\n%s", name, page)
		}
	}
	for _, name := range []string{"gone", "stranger"} {
		if _, ok := p.Semantics().Find(ggui.RoleButton, name); ok {
			t.Fatalf("a capsule for %s, which is not on the team:\n%s", name, page)
		}
	}
	if _, ok := p.Semantics().Find(ggui.RoleText, T("Needs you")); !ok {
		t.Fatalf("the agent that waits on the user is not marked:\n%s", page)
	}
	capsule, _ := p.Semantics().Find(ggui.RoleButton, "probe")
	p.Click(capsule.Rect.Center())
	p.Frame()
	if got := signal.Peek(m.chatState("s").thread.peer); got != "k2" {
		t.Fatalf("the chat's thread is %q, want the capsule's agent k2", got)
	}
}

// The header counts the agents of a session's team that wait on the user,
// and its mark opens the thread of the first of them.
func TestTheHeaderCountsTheTeamThatWaitsOnTheUser(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{
		{Id: "s", Agent: "claude", State: protocol.StateRunning},
		{Id: "k1", Agent: "claude", State: protocol.StateRunning, Status: protocol.AgentWorking, ParentSessionId: "s"},
		{Id: "k2", Agent: "codex", State: protocol.StateRunning, Approval: &protocol.Approval{Tool: "Bash"}, ParentSessionId: "s"},
		{Id: "k3", Agent: "codex", State: protocol.StateRunning, Status: protocol.AgentWaiting, ParentSessionId: "s"},
	})
	p := ggui.ProbeBuilder(func() ggui.Widget { return teamAsks(m, "s") }, ggui.Sz(400, 60))
	defer p.Close()
	p.Frame()
	mark, ok := p.Semantics().Find(ggui.RoleButton, Tf("Needs you %d", 2))
	if !ok {
		t.Fatalf("no mark of the two that wait:\n%s", p.Semantics().String())
	}
	p.Click(mark.Rect.Center())
	p.Frame()
	if got := signal.Peek(m.chatState("s").thread.peer); got != "k2" {
		t.Fatalf("the mark opened the thread of %q, want k2", got)
	}
}

// A team stays one row however many it is, each capsule no narrower than
// it reads at, the rest a scroll away; the row's menu adds a team.
func TestATeamIsOneRowThatScrolls(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Update(m.Prefs, func(p prefs) prefs {
		p.Teams = []agentTeam{{Name: "crew", Members: []teamMember{{Name: "Builder", Agent: "claude"}}}}
		return p
	})
	sessions := []*protocol.SessionInfo{{Id: "s", Agent: "claude", State: protocol.StateRunning}}
	for _, name := range []string{"a", "b", "c", "d", "e", "f"} {
		sessions = append(sessions, &protocol.SessionInfo{Id: name, Agent: "codex", Name: "agent " + name, State: protocol.StateRunning, ParentSessionId: "s"})
	}
	signal.Set(m.sessions.Sessions, sessions)
	p := ggui.ProbeBuilder(func() ggui.Widget { return dockTeam(m, "s", m.chatState("s")) }, ggui.Sz(600, 300))
	defer p.Close()
	p.Frame()
	a, okA := p.Semantics().Find(ggui.RoleButton, "agent a")
	b, okB := p.Semantics().Find(ggui.RoleButton, "agent b")
	if !okA || !okB {
		t.Fatalf("no capsules:\n%s", p.Semantics().String())
	}
	if a.Rect.Origin.Y != b.Rect.Origin.Y || a.Rect.Size.W < 220 {
		t.Fatalf("capsules at %v and %v, want one row of capsules 220 wide or more", a.Rect, b.Rect)
	}
	if _, ok := p.Find(T("Add a team")); !ok {
		t.Fatalf("the team's row has no menu to add a team:\n%s", p.Semantics().String())
	}
}

// A capsule follows its agent as it changes: what it does, its name, and
// whether it waits on the user.
func TestACapsuleFollowsItsAgent(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	defer m.shutdown()
	team := func(name, status string) {
		signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{
			{Id: "s", Agent: "claude", State: protocol.StateRunning},
			{Id: "kid", Name: name, Agent: "codex", ParentSessionId: "s", State: protocol.StateRunning, Status: status},
		})
	}
	team("Worker", protocol.AgentIdle)
	p := ggui.ProbeBuilder(func() ggui.Widget { return dockTeam(m, "s", m.chatState("s")) }, ggui.Sz(550, 120))
	defer p.Close()
	p.Frame()
	if _, ok := p.Semantics().Find(ggui.RoleText, T("1 agent through mako")); !ok {
		t.Fatalf("one agent is not counted as one:\n%s", p.Semantics())
	}
	team("Worker", protocol.AgentWaiting)
	p.Frame()
	if _, ok := p.Semantics().Find(ggui.RoleText, T("Needs you")); !ok {
		t.Fatalf("the capsule missed its agent asking:\n%s", p.Semantics())
	}
	team("Reviewer", protocol.AgentWorking)
	p.Frame()
	if _, ok := p.Semantics().Find(ggui.RoleText, "Reviewer"); !ok {
		t.Fatalf("the capsule missed its agent's new name:\n%s", p.Semantics())
	}
}
