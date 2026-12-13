package gui

import (
	"testing"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// The agents a session had mako spawn stand in its dock while they run,
// the one that asks the user marked so; a capsule opens its session.
func TestATeamStandsInItsSessionsDock(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	m.sessions.Sessions.Set([]*protocol.SessionInfo{
		{Id: "s", Agent: "claude", Project: "/tmp", State: protocol.StateRunning},
		{Id: "k1", Agent: "claude", Name: "review", State: protocol.StateRunning, Status: protocol.AgentWorking, ParentSessionId: "s"},
		{Id: "k2", Agent: "codex", Name: "probe", State: protocol.StateRunning, Status: protocol.AgentWaiting, ParentSessionId: "s"},
		{Id: "k3", Agent: "codex", Name: "gone", State: protocol.StateExited, ParentSessionId: "s"},
		{Id: "x", Agent: "codex", Name: "stranger", State: protocol.StateRunning},
	})
	p := ggui.ProbeBuilder(func() ggui.Widget { return dockTeam(m, "s") }, ggui.Sz(800, 300))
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
	if got := m.layout.activeTab(); got != "k2" {
		t.Fatalf("the window shows %q, want the capsule's session k2", got)
	}
}

// The header counts the agents of a session's team that wait on the user,
// and its mark opens the first of them.
func TestTheHeaderCountsTheTeamThatWaitsOnTheUser(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	m.sessions.Sessions.Set([]*protocol.SessionInfo{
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
	if got := m.layout.activeTab(); got != "k2" {
		t.Fatalf("the mark opened %q, want k2", got)
	}
}
