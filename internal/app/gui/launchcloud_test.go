package gui

import (
	"slices"
	"testing"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/agentcli"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// cloudModel is a window on a node that offers claude and codex, and Claude
// Code's cloud sessions when cloud says so.
func cloudModel(t *testing.T, cloud bool) (*model, *launchState, *ggui.Probe) {
	t.Helper()
	t.Setenv("MAKO_HOME", t.TempDir())
	useEnglish(t)
	m := newModel(config.Default(), "")
	self := &protocol.Node{Id: "studio", Name: "MacStudio", Source: "self", Agents: []*protocol.AgentInfo{{Name: "claude"}, {Name: "codex"}}}
	if cloud {
		self.Agents = append(self.Agents, &protocol.AgentInfo{Name: agentcli.CloudAgent})
	}
	signal.Set(m.sessions.Conn, connState{OK: true, Self: self})
	signal.Set(m.sessions.Nodes, []*protocol.Node{self})
	id, l := m.newLaunch(newSession{Agent: "codex", NodeID: "studio", Project: "/w/app", Worktree: true, Prompt: "Fix it"})
	p := ggui.ProbeBuilder(func() ggui.Widget { return launchBox(m, id, l) }, ggui.Sz(900, 600))
	t.Cleanup(p.Close)
	p.Frame()
	return m, l, p
}

func press(t *testing.T, p *ggui.Probe, role ggui.Role, name string) {
	t.Helper()
	n, ok := p.Semantics().Find(role, name)
	if !ok {
		t.Fatalf("no %q:\n%s", name, p.Semantics().String())
	}
	p.Click(n.Rect.Origin.Add(ggui.Pt(n.Rect.Size.W/2, n.Rect.Size.H/2)))
	p.Frame()
}

func TestNewSessionRunsInTheCloudAndBack(t *testing.T) {
	m, l, p := cloudModel(t, true)
	press(t, p, ggui.RoleMenu, T("Environment"))
	press(t, p, ggui.RoleMenuItem, T("Claude Code cloud"))
	f := signal.Peek(l.Form)
	if f.Agent != agentcli.CloudAgent || f.Worktree || f.Prompt != "Fix it" || f.Project != "/w/app" {
		t.Fatalf("in the cloud: %+v", f)
	}
	if _, ok := p.Semantics().Find(ggui.RoleButton, T("Work in a new worktree")); ok {
		t.Error("a cloud session offers a worktree of the folder's")
	}

	// The next new session is not in the cloud for this one having been.
	m.sessions.noteLastAgent(f.Agent)
	if got := m.defaultSessionAgent("studio"); isCloudTarget(got) {
		t.Errorf("new sessions default to %q", got)
	}

	press(t, p, ggui.RoleMenu, T("Environment"))
	press(t, p, ggui.RoleMenuItem, Tf("%s (Local)", "MacStudio"))
	if f := signal.Peek(l.Form); isCloudTarget(f.Agent) || f.NodeID != "studio" {
		t.Fatalf("back on the node: %+v", f)
	}
}

func TestCloudIsOfferedWhereTheNodeHasIt(t *testing.T) {
	_, _, p := cloudModel(t, false)
	press(t, p, ggui.RoleMenu, T("Environment"))
	if _, ok := p.Semantics().Find(ggui.RoleMenuItem, T("Claude Code cloud")); ok {
		t.Error("offered by a node without it")
	}
	if got := sessionAgentTargets([]string{"claude", agentcli.CloudAgent, "codex"}); !slices.Equal(got, []string{"claude", "codex"}) {
		t.Errorf("agents to pick %q", got)
	}
}

func TestCloudSessionTakesNoFiles(t *testing.T) {
	m, l, _ := cloudModel(t, true)
	l.setCloud(agentcli.CloudAgent, "")
	l.attach([]string{"/tmp/a.png"})
	for _, id := range m.sessions.launchIDs() {
		m.submitLaunch(id)
	}
	if signal.Peek(l.Err) == "" || signal.Peek(l.Starting) {
		t.Errorf("started with a file it can't read: %q", signal.Peek(l.Err))
	}
}
