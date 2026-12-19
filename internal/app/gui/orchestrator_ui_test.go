package gui

import (
	"runtime"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func agyTestCatalog() []*protocol.AgentModel {
	return []*protocol.AgentModel{
		{Id: "gemini-4-neon", Name: "Gemini Neon", Efforts: []string{"low", "medium", "high", "xhigh"}},
		{Id: "gemini-4-carbon", Name: "Gemini Carbon", Efforts: []string{"low", "medium", "high"}},
		{Id: "gemini-helium", Name: "Gemini Helium", Efforts: []string{"low", "medium", "high", "xhigh"}},
		{Id: "gemini-4-hydrogen", Name: "Gemini Hydrogen", Efforts: []string{"low", "medium", "high", "xhigh"}},
		{Id: "gemini-pro-orchestrator-neon", Name: "Orchestrator"},
		{Id: "claude-opus-5-5", Name: "Claude Opus 5.5", Efforts: []string{"low", "medium", "high"}},
		{Id: "claude-sonnet-5-5", Name: "Claude Sonnet 5.5", Efforts: []string{"low", "medium", "high"}},
	}
}

func TestOrchestratorRoleSpecParsingAndFormatting(t *testing.T) {
	useEnglish(t)
	cat := agyTestCatalog()
	planners := orchestratorCandidates(cat, true)
	executors := orchestratorCandidates(cat, false)

	// Matches settings.json labels that include generation number ("Gemini 4 Carbon (Medium)").
	base, eff := splitOrchestratorRoleSpec("Gemini 4 Carbon (Medium)", planners)
	if base != "gemini-4-carbon" || eff != "medium" {
		t.Fatalf("split(Gemini 4 Carbon (Medium)) = (%q, %q), want (gemini-4-carbon, medium)", base, eff)
	}
	// Matches variant IDs directly.
	base, eff = splitOrchestratorRoleSpec("gemini-4-neon-xhigh", executors)
	if base != "gemini-4-neon" || eff != "xhigh" {
		t.Fatalf("split(gemini-4-neon-xhigh) = (%q, %q), want (gemini-4-neon, xhigh)", base, eff)
	}
	// Joins back to canonical variant ID, defaulting effort to high when omitted.
	if got := joinOrchestratorRoleSpec("gemini-4-carbon", "", planners); got != "gemini-4-carbon-high" {
		t.Fatalf("join(carbon, '') = %q, want gemini-4-carbon-high", got)
	}
	if got := orchestratorChipSummary("Gemini 4 Carbon (Medium)", "Gemini 4 Neon (High)", cat); got != "Carbon · Neon" {
		t.Fatalf("chip summary = %q, want %q", got, "Carbon · Neon")
	}
}

func TestAgyOrchestratorSettingsRoundTripAndUI(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	useEnglish(t)

	in := map[string]agentspec.Agent{
		"agy": {
			Model: "gemini-pro-orchestrator-neon",
			Agy: agentspec.AgySettings{
				OrchestratorPlanner:  "gemini-4-carbon-medium",
				OrchestratorExecutor: "gemini-4-neon-high",
			},
			Profiles: []agentspec.Profile{
				{
					Name: "deep",
					Agy: agentspec.AgySettings{
						OrchestratorPlanner:  "claude-opus-5-5-high",
						OrchestratorExecutor: "claude-sonnet-5-5-medium",
					},
				},
			},
		},
	}
	got, err := applyAgents(draftAgents(in))
	if err != nil {
		t.Fatalf("applyAgents: %v", err)
	}
	if got["agy"].Agy.OrchestratorPlanner != "gemini-4-carbon-medium" || got["agy"].Agy.OrchestratorExecutor != "gemini-4-neon-high" {
		t.Fatalf("agent AgySettings round-trip = %+v", got["agy"].Agy)
	}
	if got["agy"].Profiles[0].Agy.OrchestratorPlanner != "claude-opus-5-5-high" || got["agy"].Profiles[0].Agy.OrchestratorExecutor != "claude-sonnet-5-5-medium" {
		t.Fatalf("profile AgySettings round-trip = %+v", got["agy"].Profiles[0].Agy)
	}

	m := newModel(&config.Config{Agents: in}, "")
	signal.Set(m.settings.AgentCatalogs, map[string][]*protocol.AgentModel{"agy": agyTestCatalog()})
	var agyRow agentDraft
	for _, r := range signal.Peek(m.settings.AgentDraft) {
		if r.Agent == "agy" && !r.IsProfile {
			agyRow = r
			break
		}
	}

	p := ggui.ProbeBuilder(func() ggui.Widget {
		return modelEffortPermissionRow(m, agyRow, "agy", ggui.TextStyle{}, false)
	}, ggui.Sz(680, 260))
	defer p.Close()
	p.Frame()

	// Standalone Effort select must be hidden while Orchestrator is active;
	// Planner and Executor model + effort selects must be visible.
	if _, hasStandaloneEffort := p.Semantics().Find(ggui.RoleSelect, Tf("%s effort", "agy")); hasStandaloneEffort {
		t.Fatalf("standalone Effort select should be hidden for Orchestrator:\n%s", p.Semantics().String())
	}
	for _, name := range []string{
		Tf("%s orchestrator %s model", "agy", "planner"),
		Tf("%s orchestrator %s effort", "agy", "planner"),
		Tf("%s orchestrator %s model", "agy", "executor"),
		Tf("%s orchestrator %s effort", "agy", "executor"),
	} {
		if _, ok := p.Semantics().Find(ggui.RoleSelect, name); !ok {
			t.Fatalf("missing Orchestrator selector %q:\n%s", name, p.Semantics().String())
		}
	}
}

func TestAgyOrchestratorLaunchAndComposerPopovers(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	useEnglish(t)
	cat := agyTestCatalog()

	t.Run("launch bar shows Planner/Executor popover and updates form", func(t *testing.T) {
		m := newModel(config.Default(), "")
		self := &protocol.Node{
			Id:       "local",
			Revision: protocol.Revision,
			Agents: []*protocol.AgentInfo{{
				Name:                 "agy",
				Model:                "gemini-pro-orchestrator-neon",
				OrchestratorPlanner:  "Gemini 4 Carbon (Medium)",
				OrchestratorExecutor: "Gemini 4 Neon (High)",
			}},
		}
		signal.Set(m.sessions.Conn, connState{OK: true, Self: self})
		signal.Set(m.sessions.Nodes, []*protocol.Node{self})
		signal.Set(m.settings.AgentCatalogs, map[string][]*protocol.AgentModel{"agy": cat})

		l := m.launchOf("l1")
		signal.Update(l.Form, func(f newSession) newSession {
			f.Agent = "agy"
			f.NodeID = "local"
			return f
		})
		target := ggui.Const(launchModelTarget{nodeID: "local", agent: "agy", mode: launchModeNative})
		caps := ggui.Const(launchCapsFor(signal.Peek(m.sessions.Conn), signal.Peek(m.sessions.Nodes), m.cfg, "local", "agy"))
		comparing := ggui.Const(false)

		p := ggui.ProbeBuilder(func() ggui.Widget {
			return widget.Column(
				widget.Spacer(),
				widget.Row(
					launchEffortPicker(m, l, target, caps, comparing),
					launchOrchestratorPicker(m, l, target, caps, comparing),
				).Gap(6),
			).Stretch()
		}, ggui.Sz(700, 460))
		defer p.Close()
		p.Frame()

		if _, hasEffort := p.Semantics().Find(ggui.RoleButton, T("Effort")); hasEffort {
			t.Fatalf("standalone Effort chip should be hidden for Orchestrator:\n%s", p.Semantics().String())
		}
		orchBtn, ok := p.Semantics().Find(ggui.RoleButton, T("Orchestrator roles"))
		if !ok {
			t.Fatalf("missing Orchestrator roles chip:\n%s", p.Semantics().String())
		}
		p.Click(orchBtn.Rect.Center())
		p.Frame()

		// Advance Planner model from Carbon -> Claude Opus 5.5.
		nextPlanner, ok := p.Semantics().Find(ggui.RoleButton, Tf("Next %s model", "Planner"))
		if !ok {
			t.Fatalf("missing Next Planner button:\n%s", p.Semantics().String())
		}
		p.Click(nextPlanner.Rect.Center())
		p.Frame()
		f := signal.Peek(l.Form)
		if f.OrchestratorPlanner != "claude-opus-5-5-medium" || f.OrchestratorExecutor != "gemini-4-neon-high" {
			t.Fatalf("after Next Planner, form = (%q, %q), want (claude-opus-5-5-medium, gemini-4-neon-high)", f.OrchestratorPlanner, f.OrchestratorExecutor)
		}

		// Click Executor effort tick "Low".
		lowExec, ok := p.Semantics().Find(ggui.RoleButton, Tf("%s %s", "Executor", "Low"))
		if !ok {
			t.Fatalf("missing Executor Low tick button:\n%s", p.Semantics().String())
		}
		p.Click(lowExec.Rect.Center())
		p.Frame()
		f = signal.Peek(l.Form)
		if f.OrchestratorExecutor != "gemini-4-neon-low" {
			t.Fatalf("after Executor Low tick, Executor = %q, want gemini-4-neon-low", f.OrchestratorExecutor)
		}
	})

	t.Run("composer bar sends ConfigureAgent with planner and executor", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("unix socket fake daemon test runs on unix")
		}
		sess := &protocol.SessionInfo{
			Id:      "s",
			Agent:   "agy",
			Project: "/tmp",
			State:   protocol.StateRunning,
			Controls: &protocol.AgentControls{
				Modes:        []string{"auto", "acceptEdits", "plan"},
				Models:       []string{"gemini-4-neon", "gemini-4-carbon", "gemini-pro-orchestrator-neon"},
				Efforts:      []string{"low", "medium", "high", "xhigh"},
				ModelCatalog: cat,
			},
		}
		sock, gotReqs := startFakeConfigureDaemon(t, sess)
		m := newModel(config.Default(), "")
		m.link.setDaemon(sock)
		m.link.setLinked(true)
		signal.Set(m.sessions.Attached, []string{"s"})
		signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{sess})
		state := m.chatState("s")
		signal.Set(state.result, chatResult{
			Loaded: true,
			Chat: &protocol.Chat{
				Supported: true,
				Usage: &protocol.Usage{
					Model:                "gemini-pro-orchestrator-neon",
					OrchestratorPlanner:  "gemini-4-carbon-medium",
					OrchestratorExecutor: "gemini-4-neon-high",
					PermissionMode:       "auto",
				},
			},
		})

		p := ggui.ProbeBuilder(func() ggui.Widget {
			return widget.Column(widget.Spacer(), composer(m, "s", state)).Stretch()
		}, ggui.Sz(900, 480))
		defer p.Close()
		m.post = p.Post
		p.Frame()

		if _, hasEffort := p.Semantics().Find(ggui.RoleButton, T("Effort")); hasEffort {
			t.Fatalf("standalone Effort chip should be hidden for Orchestrator:\n%s", p.Semantics().String())
		}
		orchBtn, ok := p.Semantics().Find(ggui.RoleButton, T("Orchestrator roles"))
		if !ok {
			t.Fatalf("missing Orchestrator roles chip:\n%s", p.Semantics().String())
		}
		p.Click(orchBtn.Rect.Center())
		p.Frame()

		nextExec, ok := p.Semantics().Find(ggui.RoleButton, Tf("Next %s model", "Executor"))
		if !ok {
			t.Fatalf("missing Next Executor button:\n%s", p.Semantics().String())
		}
		p.Click(nextExec.Rect.Center())
		if !p.WaitFor(func() bool { return len(gotReqs()) >= 1 }, 3*time.Second) {
			t.Fatal("timed out waiting for Orchestrator ConfigureAgent RPC")
		}
		req := gotReqs()[0]
		if req.GetModel() != "gemini-pro-orchestrator-neon" ||
			req.GetOrchestratorPlanner() != "gemini-4-carbon-medium" ||
			req.GetOrchestratorExecutor() != "gemini-helium-high" {
			t.Fatalf("ConfigureAgent req = %+v, want orch model + carbon-medium + helium-high", req)
		}
	})
}
