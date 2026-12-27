package gui

import (
	"testing"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// The agents a session had mako spawn stand in its dock while they run,
// the one that asks the user marked so; a row opens its session.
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
			t.Fatalf("no row for %s:\n%s", name, page)
		}
	}
	for _, name := range []string{"gone", "stranger"} {
		if _, ok := p.Semantics().Find(ggui.RoleButton, name); ok {
			t.Fatalf("a row for %s, which is not on the team:\n%s", name, page)
		}
	}
	if _, ok := p.Semantics().Find(ggui.RoleText, T("Needs you")); !ok {
		t.Fatalf("the agent that waits on the user is not marked:\n%s", page)
	}
	row, _ := p.Semantics().Find(ggui.RoleButton, "probe")
	p.Click(row.Rect.Center())
	p.Frame()
	if got := signal.Peek(m.chatState("s").thread.peer); got != "k2" {
		t.Fatalf("the chat's thread is %q, want the row's agent k2", got)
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

func TestTeamRowsStackAndFold(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Update(m.Prefs, func(p prefs) prefs {
		p.Teams = []agentTeam{{Name: "crew", Members: []teamMember{{Name: "Builder", Agent: "claude"}}}}
		return p
	})
	sessions := []*protocol.SessionInfo{{Id: "s", Name: "Coordinator", Agent: "claude", State: protocol.StateRunning}}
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
		t.Fatalf("no rows:\n%s", p.Semantics().String())
	}
	main, ok := p.Semantics().Find(ggui.RoleText, "Coordinator")
	if !ok || main.Rect.Origin.Y+main.Rect.Size.H >= a.Rect.Origin.Y {
		t.Fatalf("main agent must appear above the team: %s", p.Semantics().String())
	}
	if a.Rect.Origin.Y+a.Rect.Size.H > b.Rect.Origin.Y || a.Rect.Origin.X != b.Rect.Origin.X || a.Rect.Size.W < 500 {
		t.Fatalf("rows at %v and %v, want stacked full-width rows", a.Rect, b.Rect)
	}
	if _, ok := p.Find(T("Add a team")); !ok {
		t.Fatalf("the team's row has no menu to add a team:\n%s", p.Semantics().String())
	}

	for _, label := range []string{T("Collapse team"), T("Expand team")} {
		toggle, ok := p.Semantics().Find(ggui.RoleButton, label)
		if !ok {
			t.Fatalf("missing %s: %s", label, p.Semantics().String())
		}
		p.Click(toggle.Rect.Center())
		p.Frame()
		if _, visible := p.Semantics().Find(ggui.RoleText, "Coordinator"); !visible {
			t.Fatalf("main agent missing after %s", label)
		}
		if _, shown := p.Semantics().Find(ggui.RoleButton, "agent a"); shown != (label == T("Expand team")) {
			t.Fatalf("wrong visibility after %s: %s", label, p.Semantics().String())
		}
	}
}

func TestTeamFillTracksWorkIndependentlyOfContext(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	now := time.Now()
	m.sessions.advanceMinute(now)
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{
		{Id: "s", Agent: "claude", State: protocol.StateRunning},
		{Id: "kid", Agent: "codex", ParentSessionId: "s", State: protocol.StateRunning, Status: protocol.AgentWorking,
			JobProgress: &protocol.JobProgress{Done: 1, Total: 2, At: protocol.Time(now)}},
	})
	signal.Set(m.usageState("kid").usage, &protocol.Usage{Context: 16000, Window: 100000})
	prev := rowFillPainted
	defer func() { rowFillPainted = prev }()
	var fill float64
	rowFillPainted = func(id string, share float64) {
		if id == "kid" {
			fill = share
		}
	}
	p := ggui.ProbeBuilder(func() ggui.Widget { return dockTeam(m, "s", m.chatState("s")) }, ggui.Sz(550, 200))
	defer p.Close()
	for range 3 {
		p.Advance(rowFillDuration + 50*time.Millisecond)
		p.Frame()
	}
	if _, ok := p.Semantics().Find(ggui.RoleText, Tf("Context %d%% · %s", 16, "16k")); !ok || fill != .5 {
		t.Fatalf("expected 16%% context and half-filled job, got %v: %s", fill, p.Semantics().String())
	}
}

// An agent that finished its turn has a full row, read or not, whatever it
// last told of its job; one that waits on the user or was asked nothing not.
func TestTeamRowIsFullOnceItsAgentIsDone(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	now := time.Now()
	part := &protocol.JobProgress{Done: 1, Total: 4, At: protocol.Time(now)}
	whole := &protocol.JobProgress{Done: 4, Total: 4, At: protocol.Time(now)}
	for _, tc := range []struct {
		name     string
		status   protocol.AgentStatus
		job      *protocol.JobProgress
		approval *protocol.Approval
		want     float64
	}{
		{"done, last step told", protocol.AgentDone, whole, nil, 1},
		{"done, last step not told", protocol.AgentDone, part, nil, 1},
		{"done, nothing told", protocol.AgentDone, nil, nil, 1},
		{"done, asks for approval", protocol.AgentDone, nil, &protocol.Approval{Tool: "Bash"}, 0},
		{"at work", protocol.AgentWorking, part, nil, .25},
		{"asked nothing", protocol.AgentIdle, nil, nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newModel(config.Default(), "")
			m.sessions.advanceMinute(now)
			signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{
				{Id: "s", Agent: "claude", State: protocol.StateRunning},
				{Id: "kid", Agent: "codex", ParentSessionId: "s", State: protocol.StateRunning, Status: tc.status, JobProgress: tc.job, Approval: tc.approval},
			})
			prev := rowFillPainted
			defer func() { rowFillPainted = prev }()
			fill := -1.0
			rowFillPainted = func(id string, share float64) {
				if id == "kid" {
					fill = share
				}
			}
			p := ggui.ProbeBuilder(func() ggui.Widget { return dockTeam(m, "s", m.chatState("s")) }, ggui.Sz(550, 200))
			defer p.Close()
			for range 3 {
				p.Advance(rowFillDuration + 50*time.Millisecond)
				p.Frame()
			}
			if fill != tc.want {
				t.Fatalf("the row is filled to %v, want %v", fill, tc.want)
			}
		})
	}
}
