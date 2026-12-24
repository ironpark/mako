package gui

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/acp"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// agentWithProfiles is the settings of a, then those of each of profiles.
func agentWithProfiles(m *model, a agentDraft, profiles []agentDraft) ggui.Widget {
	pg := newAgentPage(m)
	cards := []ggui.Widget{pg.agentCard(a, true)}
	for _, p := range profiles {
		cards = append(cards, pg.profileCard(p, true))
	}
	return widget.Column(cards...).Gap(12).Stretch()
}

func TestProfileServersRoundTrip(t *testing.T) {
	none, some := []string{}, []string{"a", "b"}
	agents := map[string]agentspec.Agent{"claude": {Profiles: []agentspec.Profile{
		{Name: "all", Description: "Reviews Go concurrency.\n취소 처리와 경쟁 상태를 확인합니다."}, {Name: "none", ContextServers: &none}, {Name: "some", ContextServers: &some},
	}}}
	got, err := applyAgents(draftAgents(agents))
	if err != nil {
		t.Fatal(err)
	}
	// Saving and reopening must preserve an explicitly empty selection.
	data, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	got = nil
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	ps := got["claude"].Profiles
	if len(ps) != 3 || ps[0].ContextServers != nil || ps[1].ContextServers == nil || len(*ps[1].ContextServers) != 0 ||
		ps[2].ContextServers == nil || !slices.Equal(*ps[2].ContextServers, some) {
		t.Fatalf("profiles %+v", ps)
	}
	if ps[0].Description != agents["claude"].Profiles[0].Description || ps[1].Description != "" {
		t.Fatalf("profile descriptions: %+v", ps)
	}
}

func TestProfileDescriptionEditor(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(&config.Config{Agents: map[string]agentspec.Agent{
		"claude": {Profiles: []agentspec.Profile{{Name: "reviewer", Description: "Reviews Go code."}}},
	}}, "")
	var profile agentDraft
	for _, r := range signal.Peek(m.settings.AgentDraft) {
		if r.Agent == "claude" && r.IsProfile {
			profile = r
		}
	}
	p := ggui.ProbeBuilder(func() ggui.Widget { return newAgentPage(m).profileCard(profile, true) }, ggui.Sz(800, 700))
	defer m.shutdown()
	defer p.Close()
	p.Setup(func() { setup(m) })
	p.Frame()
	field, ok := p.Find(Tf("%s description", "claude:reviewer"))
	if !ok {
		t.Fatal("no profile description editor")
	}
	p.Click(field.Center())
	p.Type(ggui.Mods{Meta: runtime.GOOS == "darwin", Ctrl: runtime.GOOS != "darwin"}, ggui.KeyA)
	p.Text("취소 처리 검토\n경쟁 상태도 확인합니다.")
	p.Frame()
	got, err := applyAgents(signal.Peek(m.settings.AgentDraft))
	if err != nil {
		t.Fatal(err)
	}
	if got["claude"].Profiles[0].Description != "취소 처리 검토\n경쟁 상태도 확인합니다." {
		t.Fatalf("edited description: %+v", got["claude"].Profiles[0])
	}
}

func TestSessionTitleUsesCustomName(t *testing.T) {
	s := &protocol.SessionInfo{Agent: "claude", Profile: "work", Name: "API 작업", AutoTitle: "Auto title"}
	if got := sessionTitle(s, "program title"); got != s.GetName() {
		t.Fatalf("custom title = %q", got)
	}
	s.Name = ""
	if got := sessionTitle(s, "program title"); got != "Auto title" {
		t.Fatalf("auto_title precedence = %q, want Auto title", got)
	}
	s.AutoTitle = ""
	if got := sessionTitle(s, "program title"); got != "program title" {
		t.Fatalf("cleared title = %q", got)
	}
	if got := sessionTitle(s, ""); got != "claude · work" {
		t.Fatalf("fallback title = %q", got)
	}
}

func TestAnAgentsSwitchSurvivesTheDraft(t *testing.T) {
	off, on := false, true
	in := map[string]agentspec.Agent{"codex": {Enabled: &off}, "agy": {Enabled: &on}}
	out, err := applyAgents(draftAgents(in))
	if err != nil {
		t.Fatal(err)
	}
	if e := out["codex"].Enabled; e == nil || *e {
		t.Fatalf("codex turned off came back %v", e)
	}
	if e := out["agy"].Enabled; e == nil || !*e {
		t.Fatalf("agy turned on came back %v", e)
	}
	if e := out["claude"].Enabled; e != nil {
		t.Fatalf("claude, never switched, came back set to %v; want it to follow whether it is installed", *e)
	}
}

// The agents page lists each agent on a line, the shell not among them,
// and a line tapped unfolds its settings, one at a time.
func TestTheAgentsListUnfoldsOneAgent(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	t.Setenv("PATH", "")
	cfg := config.Default()
	cfg.Agents = map[string]agentspec.Agent{"claude": {Profiles: []agentspec.Profile{{Name: "opus"}}}}
	m := newModel(cfg, "")
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return ggui.Provide(ggui.ReducedMotionKey, true, widget.Scroll(agentSettings(m)))
	}, ggui.Sz(760, 2400))
	defer p.Close()
	p.Frame()
	if _, ok := p.Semantics().Find(ggui.RoleButton, Tf("%s settings", "shell")); ok {
		t.Fatal("the shell is listed among the agents")
	}
	if _, ok := p.Find(Tf("%s permission", "claude")); ok {
		t.Fatal("an agent's settings show before it is opened")
	}
	click := func(name string) {
		b, ok := p.Semantics().Find(ggui.RoleButton, Tf("%s settings", name))
		if !ok {
			t.Fatalf("no line for %s:\n%s", name, p.Semantics().String())
		}
		// Expanding an editor can push the next agent below the viewport.
		for i := 0; i < 10 && b.Rect.Empty(); i++ {
			p.Scroll(ggui.Pt(380, 1200), ggui.Pt(0, -120))
			b, ok = p.Semantics().Find(ggui.RoleButton, Tf("%s settings", name))
			if !ok {
				t.Fatalf("lost %s while scrolling", name)
			}
		}
		if b.Rect.Empty() {
			t.Fatalf("%s settings stayed outside the viewport", name)
		}
		p.Click(b.Rect.Origin.Add(ggui.Pt(20, b.Rect.Size.H/2)))
		p.Frame()
	}
	click("claude")
	if _, ok := p.Semantics().Find(ggui.RoleTextField, Tf("%s command", "claude")); ok {
		t.Fatal("built-in agent should not expose fixed command input")
	}
	if _, ok := p.Find(Tf("%s permission", "claude")); !ok {
		t.Fatalf("claude's settings did not unfold:\n%s", p.Semantics().String())
	}
	click("claude:opus")
	if _, ok := p.Semantics().Find(ggui.RoleTextField, Tf("%s profile name", "claude")); !ok {
		t.Fatal("claude's profile did not unfold")
	}
	if _, ok := p.Find(Tf("%s permission", "claude")); ok {
		t.Fatal("claude stayed open with its profile opened")
	}
	click("codex")
	if _, ok := p.Find(Tf("%s permission", "claude")); ok {
		t.Fatal("claude is open with codex opened")
	}
	if _, ok := p.Find(Tf("%s permission", "codex")); !ok {
		t.Fatal("codex's settings did not unfold")
	}
	if _, ok := p.Semantics().Find(ggui.RoleTextField, Tf("%s command", "codex")); ok {
		t.Fatal("built-in codex should not expose fixed command input")
	}
}

func TestProfileEffortRoundTrip(t *testing.T) {
	in := map[string]agentspec.Agent{
		"claude": {
			Profiles: []agentspec.Profile{
				{Name: "deep", Model: "claude-opus-5-5", Effort: "xhigh"},
			},
		},
		"codex": {
			Profiles: []agentspec.Profile{
				{Name: "sol", Model: "gpt-6.2-sol", Effort: "ultra"},
			},
		},
	}
	got, err := applyAgents(draftAgents(in))
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	got = nil
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if cp := got["claude"].Profiles[0]; cp.Model != "claude-opus-5-5" || cp.Effort != "xhigh" {
		t.Fatalf("claude profile = %+v", cp)
	}
	if xp := got["codex"].Profiles[0]; xp.Model != "gpt-6.2-sol" || xp.Effort != "ultra" {
		t.Fatalf("codex profile = %+v", xp)
	}
}

func TestProfileCardLayoutWithoutCatalog(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(&config.Config{Agents: map[string]agentspec.Agent{
		"agy": {Profiles: []agentspec.Profile{{Name: "implementer", Model: "gemini-4-neon", Effort: "high"}}},
	}}, "")
	defer m.shutdown()
	var profile agentDraft
	for _, row := range signal.Peek(m.settings.AgentDraft) {
		if row.Agent == "agy" && row.IsProfile {
			profile = row
		}
	}
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return newAgentPage(m).profileCard(profile, true)
	}, ggui.Sz(662, 700))
	defer p.Close()
	p.Frame()
	rect := func(format string) ggui.Rect {
		t.Helper()
		name := Tf(format, "agy:implementer")
		n, ok := p.Find(name)
		if !ok {
			t.Fatalf("missing %q", name)
		}
		return n.Rect
	}
	// Without a catalog the model is a text field next to two selects.
	model := rect("%s model")
	for _, field := range []string{"%s effort", "%s permission"} {
		if r := rect(field); r.Origin.Y != model.Origin.Y || r.Size.H != model.Size.H {
			t.Errorf("%s misaligned: %+v vs model %+v", field, r, model)
		}
	}
	sandbox := rect("%s sandbox")
	meta := rect("%s allow meta prompts")
	servers := rect("%s chooses its MCP servers")
	advanced := rect("%s advanced options")
	if meta.Origin.X+meta.Size.W != servers.Origin.X+servers.Size.W {
		t.Errorf("switches misaligned: %+v vs %+v", meta, servers)
	}
	step := servers.Center().Y - meta.Center().Y
	// The tools row and the one for agents sit between sandbox and meta
	// prompts. Hidden optional sections should not reserve extra gaps before
	// the sandbox.
	agents := rect("%s allow agent spawning")
	if math.Abs(agents.Center().Y-sandbox.Center().Y-2*step) > 0.5 ||
		math.Abs(meta.Center().Y-agents.Center().Y-step) > 0.5 ||
		math.Abs(advanced.Center().Y-servers.Center().Y-step) > 0.5 ||
		sandbox.Center().Y-model.Center().Y > step {
		t.Errorf("uneven row spacing: model=%v sandbox=%v execution=%v servers=%v advanced=%v", model, sandbox, meta, servers, advanced)
	}
}

func TestProfileCardShowsDynamicModelsAndEfforts(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	for _, tc := range []struct {
		agent  string
		model  string
		effort string
	}{
		{"claude", "claude-opus-5-5", "high"},
		{"codex", "gpt-6.2-sol", "ultra"},
		{"agy", "gemini-4-neon-high", "xhigh"},
	} {
		t.Run(tc.agent, func(t *testing.T) {
			m := newModel(&config.Config{Agents: map[string]agentspec.Agent{
				tc.agent: {Profiles: []agentspec.Profile{{Name: "p", Model: tc.model, Effort: tc.effort}}},
			}}, "")
			signal.Set(m.settings.AgentCatalogs, map[string][]*protocol.AgentModel{
				tc.agent: {
					{Id: tc.model, Name: tc.model, Efforts: []string{"low", tc.effort}},
				},
			})
			var profile agentDraft
			for _, r := range signal.Peek(m.settings.AgentDraft) {
				if r.Agent == tc.agent && r.IsProfile {
					profile = r
				}
			}
			const cardW = 540
			p := ggui.ProbeBuilder(func() ggui.Widget { return newAgentPage(m).profileCard(profile, true) }, ggui.Sz(cardW, 700))
			defer p.Close()
			p.Frame()
			target := tc.agent + ":p"
			modelNode, ok := p.Find(Tf("%s model", target))
			if !ok {
				t.Fatalf("missing model selector for %s:\n%s", target, p.Semantics().String())
			}
			effortNode, ok := p.Find(Tf("%s effort", target))
			if !ok {
				t.Fatalf("missing effort selector for %s:\n%s", target, p.Semantics().String())
			}
			permNode, ok := p.Find(Tf("%s permission", target))
			if !ok {
				t.Fatalf("missing permission selector for %s:\n%s", target, p.Semantics().String())
			}
			// Verify Model, Effort, and Permission sit side-by-side in a single row cleanly inside the card without overflowing.
			mr, er, pr := modelNode.Rect, effortNode.Rect, permNode.Rect
			if mr.Size.W < 100 || er.Size.W < 100 || pr.Size.W < 100 {
				t.Fatalf("collapsed selector width: model=%+v effort=%+v permission=%+v", mr, er, pr)
			}
			if mr.Origin.X+mr.Size.W > er.Origin.X {
				t.Fatalf("model overlaps effort: model=%+v effort=%+v", mr, er)
			}
			if er.Origin.X+er.Size.W > pr.Origin.X {
				t.Fatalf("effort overlaps permission: effort=%+v permission=%+v", er, pr)
			}
			if pr.Origin.X+pr.Size.W > cardW {
				t.Fatalf("permission overflows card (%dpx): permission=%+v", cardW, pr)
			}
			if mr.Origin.Y != er.Origin.Y || er.Origin.Y != pr.Origin.Y {
				t.Fatalf("model, effort, and permission misaligned vertically: model=%+v effort=%+v permission=%+v", mr, er, pr)
			}
		})
	}
}

func TestHomeMigrateDialogRenders(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Set(m.settings.HomeMigrate.TargetIsolate, true)
	signal.Set(m.settings.HomeMigrate.Info, &protocol.AgentHomeInfo{
		Supported:     true,
		FromDir:       "/Users/me",
		ToDir:         "/Users/me/.mako/home",
		SavedSessions: 2,
		HasConfig:     true,
	})
	signal.Set(m.settings.HomeMigrate.Open, true)

	p := ggui.ProbeBuilder(func() ggui.Widget { return homeMigrateDialog(m) }, ggui.Sz(800, 600))
	defer p.Close()
	p.Frame()
	for _, want := range []string{
		T("Migrate & apply"),
		T("Switch without migrating"),
		T("Cancel"),
		T("Copy configuration and credentials"),
		Tf("Move Mako sessions (%d)", 2),
	} {
		if _, ok := p.Find(want); !ok {
			t.Fatalf("missing %q in homeMigrateDialog:\n%s", want, p.Semantics().String())
		}
	}
}

func TestYoloFlagsLiftAndRoundTrip(t *testing.T) {
	in := map[string]agentspec.Agent{
		"claude": {
			Args: []string{"--dangerously-skip-permissions", "--verbose"},
			Profiles: []agentspec.Profile{
				{Name: "p1", Args: []string{"--dangerously-skip-permissions"}},
			},
		},
		"codex": {
			Yolo: true,
			Profiles: []agentspec.Profile{
				{Name: "safe", Yolo: new(false)},
			},
		},
	}
	drafts := draftAgents(in)
	got, err := applyAgents(drafts)
	if err != nil {
		t.Fatal(err)
	}
	if !got["claude"].Yolo || !slices.Equal(got["claude"].Args, []string{"--verbose"}) {
		t.Fatalf("claude = %+v", got["claude"])
	}
	if cp := got["claude"].Profiles[0]; cp.Yolo == nil || !*cp.Yolo || len(cp.Args) != 0 {
		t.Fatalf("claude profile = %+v", cp)
	}
	if !got["codex"].Yolo {
		t.Fatalf("codex Yolo should be true")
	}
	if xp := got["codex"].Profiles[0]; xp.Yolo == nil || *xp.Yolo {
		t.Fatalf("codex safe profile = %+v", xp)
	}
}

func TestAgentEditorShowsUnifiedPermissionAndSeparatedCards(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(&config.Config{Agents: map[string]agentspec.Agent{
		"claude": {
			Model:      "claude-sonnet-4-6",
			Effort:     "medium",
			Permission: "acceptEdits",
			Profiles: []agentspec.Profile{
				{Name: "p1", Permission: agentspec.PermissionYOLO},
				{Name: "p2", Permission: "plan"},
			},
		},
	}}, "")
	signal.Set(m.settings.AgentCatalogs, map[string][]*protocol.AgentModel{
		"claude": {{Id: "claude-sonnet-4-6", Name: "Sonnet 4.6", Efforts: []string{"low", "medium", "high"}}},
	})
	var claudeDraft agentDraft
	var profiles []agentDraft
	for _, r := range signal.Peek(m.settings.AgentDraft) {
		if r.Agent == "claude" {
			if r.IsProfile {
				profiles = append(profiles, r)
			} else {
				claudeDraft = r
			}
		}
	}
	const width = 620
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return ggui.Provide(ggui.ReducedMotionKey, true, widget.Scroll(agentWithProfiles(m, claudeDraft, profiles)))
	}, ggui.Sz(width, 1800))
	defer p.Close()
	p.Frame()

	// Built-in agent has no Command input.
	if _, ok := p.Find(Tf("%s command", "claude")); ok {
		t.Fatal("built-in agent should not show command input")
	}

	// Base agent has Model, Effort, and Permission aligned on one horizontal row.
	mNode, ok := p.Find(Tf("%s model", "claude"))
	if !ok {
		t.Fatalf("missing model selector for claude:\n%s", p.Semantics().String())
	}
	eNode, ok := p.Find(Tf("%s effort", "claude"))
	if !ok {
		t.Fatalf("missing effort selector for claude:\n%s", p.Semantics().String())
	}
	permNode, ok := p.Find(Tf("%s permission", "claude"))
	if !ok {
		t.Fatalf("missing permission selector for claude:\n%s", p.Semantics().String())
	}
	if mNode.Rect.Origin.Y != eNode.Rect.Origin.Y || eNode.Rect.Origin.Y != permNode.Rect.Origin.Y {
		t.Fatalf("agent model/effort/permission misaligned: model=%+v effort=%+v perm=%+v", mNode.Rect, eNode.Rect, permNode.Rect)
	}

	// Separated profile cards render independently below the base agent card.
	p1Perm, ok := p.Find(Tf("%s permission", "claude:p1"))
	if !ok {
		t.Fatalf("missing permission selector for claude:p1:\n%s", p.Semantics().String())
	}
	p2Perm, ok := p.Find(Tf("%s permission", "claude:p2"))
	if !ok {
		t.Fatalf("missing permission selector for claude:p2:\n%s", p.Semantics().String())
	}
	if !(permNode.Rect.Origin.Y < p1Perm.Rect.Origin.Y && p1Perm.Rect.Origin.Y < p2Perm.Rect.Origin.Y) {
		t.Fatalf("expected base card then p1 card then p2 card vertically: base=%v p1=%v p2=%v", permNode.Rect.Origin.Y, p1Perm.Rect.Origin.Y, p2Perm.Rect.Origin.Y)
	}
	if _, ok := p.Find(Tf("Add %s profile", "claude")); !ok {
		t.Fatalf("missing Add profile button:\n%s", p.Semantics().String())
	}
}

func TestAdvancedOptionsCollapsedByDefaultAndFlagsOverwriteToggle(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(&config.Config{Agents: map[string]agentspec.Agent{
		"claude": {
			Args: []string{"--verbose"},
			Profiles: []agentspec.Profile{
				{Name: "clean", Args: []string{"--quiet"}},
			},
		},
	}}, "")
	var profile agentDraft
	for _, r := range signal.Peek(m.settings.AgentDraft) {
		if r.Agent == "claude" && r.IsProfile {
			profile = r
		}
	}
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return ggui.Provide(ggui.ReducedMotionKey, true, widget.Scroll(newAgentPage(m).profileCard(profile, true)))
	}, ggui.Sz(600, 1200))
	defer p.Close()
	p.Frame()

	target := "claude:clean"
	// Flags and Environment stay collapsed until Advanced is clicked.
	if _, ok := p.Find(Tf("%s flags", target)); ok {
		t.Fatal("flags input should be hidden while Advanced is collapsed")
	}
	if _, ok := p.Find(Tf("%s environment", target)); ok {
		t.Fatal("environment input should be hidden while Advanced is collapsed")
	}
	advBtn, ok := p.Find(Tf("%s advanced options", target))
	if !ok {
		t.Fatalf("missing advanced options toggle:\n%s", p.Semantics().String())
	}
	p.Click(advBtn.Center())
	p.Frame()

	if _, ok := p.Find(Tf("%s flags", target)); !ok {
		t.Fatalf("flags input missing after expanding Advanced:\n%s", p.Semantics().String())
	}
	if _, ok := p.Find(Tf("%s environment", target)); !ok {
		t.Fatalf("environment input missing after expanding Advanced:\n%s", p.Semantics().String())
	}
	overwriteBtn, ok := p.Find(T("Overwrite"))
	if !ok {
		t.Fatalf("missing Overwrite toggle option:\n%s", p.Semantics().String())
	}
	p.Click(overwriteBtn.Center())
	p.Frame()

	got, err := applyAgents(signal.Peek(m.settings.AgentDraft))
	if err != nil {
		t.Fatal(err)
	}
	if !got["claude"].Profiles[0].ReplaceArgs {
		t.Fatalf("expected ReplaceArgs=true after clicking Overwrite, got %+v", got["claude"].Profiles[0])
	}
}

func TestPermissionAndReplaceArgsRoundTrip(t *testing.T) {
	in := map[string]agentspec.Agent{
		"claude": {
			Model:      "claude-sonnet-4-6",
			Effort:     "medium",
			Permission: "acceptEdits",
			Args:       []string{"--verbose"},
			Profiles: []agentspec.Profile{
				{Name: "yolo", Permission: agentspec.PermissionYOLO, Args: []string{"--strict"}, ReplaceArgs: true},
				{Name: "plan", Permission: "plan"},
				{Name: "normal", Permission: agentspec.PermissionDefault},
				{Name: "inherit"},
			},
		},
		"codex": {
			Model:      "gpt-5.4",
			Effort:     "high",
			Permission: "readOnly",
			Profiles: []agentspec.Profile{
				{Name: "auto", Permission: "auto", ReplaceArgs: true},
			},
		},
	}
	draft1 := draftAgents(in)
	got, err := applyAgents(draft1)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	got = nil
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	draft2 := draftAgents(got)
	if !sameAgents(draft1, draft2) {
		t.Fatalf("draft did not round-trip cleanly:\ndraft1=%+v\ndraft2=%+v", draft1, draft2)
	}

	cl := got["claude"]
	if cl.Model != "claude-sonnet-4-6" || cl.Effort != "medium" || cl.Permission != "acceptEdits" || cl.Yolo {
		t.Fatalf("claude = %+v", cl)
	}
	if p := cl.Profiles[0]; p.Permission != agentspec.PermissionYOLO || p.Yolo == nil || !*p.Yolo || !p.ReplaceArgs {
		t.Fatalf("claude:yolo = %+v", p)
	}
	if p := cl.Profiles[1]; p.Permission != "plan" || p.Yolo == nil || *p.Yolo || p.ReplaceArgs {
		t.Fatalf("claude:plan = %+v", p)
	}
	if p := cl.Profiles[2]; p.Permission != agentspec.PermissionDefault || p.Yolo == nil || *p.Yolo {
		t.Fatalf("claude:normal = %+v", p)
	}
	if p := cl.Profiles[3]; p.Permission != "" || p.Yolo != nil {
		t.Fatalf("claude:inherit = %+v", p)
	}
	cx := got["codex"]
	if cx.Model != "gpt-5.4" || cx.Effort != "high" || cx.Permission != "readOnly" || !cx.Profiles[0].ReplaceArgs || cx.Profiles[0].Permission != "auto" {
		t.Fatalf("codex = %+v", cx)
	}
}

func TestBuiltinMCPToggleAndProfileServersIncludeMako(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	ids := m.mcpServerIDs()
	if !slices.Contains(ids, "mako") {
		t.Fatalf("mcpServerIDs() = %v, want built-in mako included", ids)
	}
	p := ggui.ProbeBuilder(func() ggui.Widget { return builtinMCPCard(m) }, ggui.Sz(700, 200))
	defer p.Close()
	p.Frame()
	sw, ok := p.Find(T("Built-in Mako MCP"))
	if !ok {
		t.Fatalf("missing Built-in Mako MCP switch:\n%s", p.Semantics().String())
	}
	if !signal.Peek(m.ext.MCPServers)["mako"].On() {
		t.Fatal("expected built-in mako MCP enabled by default")
	}
	p.Click(sw.Center())
	p.Frame()
	srv, ok := m.cfg.ContextServers["mako"]
	if !ok || srv.On() {
		t.Fatalf("expected context_servers.mako disabled after toggle, got %+v (ok=%v)", srv, ok)
	}
	p.Click(sw.Center())
	p.Frame()
	if !m.cfg.ContextServers["mako"].On() {
		t.Fatalf("expected context_servers.mako re-enabled after second toggle, got %+v", m.cfg.ContextServers["mako"])
	}
}

func TestBuiltinMCPModeSettingsAndAgentOverrideRoundTrip(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")

	// Verify the Built-in Mako MCP mode select renders and persists changes.
	p := ggui.ProbeBuilder(func() ggui.Widget { return builtinMCPCard(m) }, ggui.Sz(700, 260))
	defer p.Close()
	p.Frame()
	if _, ok := p.Find(T("Built-in Mako MCP mode")); !ok {
		t.Fatalf("missing Built-in Mako MCP mode select:\n%s", p.Semantics().String())
	}

	m.setAgentMCPMode(agentspec.MCPModeCode)
	if got := signal.Peek(m.settings.AgentMCPMode); got != agentspec.MCPModeCode {
		t.Fatalf("settings.AgentMCPMode = %q, want %q", got, agentspec.MCPModeCode)
	}
	if m.cfg.AgentMCPMode != agentspec.MCPModeCode {
		t.Fatalf("m.cfg.AgentMCPMode = %q, want %q", m.cfg.AgentMCPMode, agentspec.MCPModeCode)
	}
	loaded, err := config.Load()
	if err != nil {
		t.Fatalf("config.Load: %v", err)
	}
	if loaded.AgentMCPMode != agentspec.MCPModeCode {
		t.Fatalf("reloaded AgentMCPMode = %q, want %q", loaded.AgentMCPMode, agentspec.MCPModeCode)
	}

	// Verify agent/profile MCPMode round-trips through draftAgents -> applyAgents.
	in := map[string]agentspec.Agent{
		"claude": {
			MCPMode: agentspec.MCPModeHybrid,
			Profiles: []agentspec.Profile{
				{Name: "fast", MCPMode: agentspec.MCPModeCode},
			},
		},
	}
	got, err := applyAgents(draftAgents(in))
	if err != nil {
		t.Fatalf("applyAgents: %v", err)
	}
	if got["claude"].MCPMode != agentspec.MCPModeHybrid {
		t.Fatalf("claude.MCPMode = %q, want %q", got["claude"].MCPMode, agentspec.MCPModeHybrid)
	}
	if got["claude"].Profiles[0].MCPMode != agentspec.MCPModeCode {
		t.Fatalf("claude:fast.MCPMode = %q, want %q", got["claude"].Profiles[0].MCPMode, agentspec.MCPModeCode)
	}
}

func TestProfileExecutionSwitchesRoundTripAndToggle(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	off := false
	in := map[string]agentspec.Agent{
		"claude": {
			AllowAgent:      &off,
			AllowMetaPrompt: &off,
			Profiles: []agentspec.Profile{
				{Name: "inherits"},
				{Name: "allowed", AllowAgent: new(true), AllowMetaPrompt: new(true)},
				{Name: "restricted", AllowAgent: &off, AllowMetaPrompt: &off},
			},
		},
	}
	got, err := applyAgents(draftAgents(in))
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	got = nil
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if got["claude"].AgentAllowed() || got["claude"].MetaPromptAllowed() {
		t.Fatalf("agent-level switches lost in round-trip: %+v", got["claude"])
	}
	ps := got["claude"].Profiles
	claude := got["claude"]
	if len(ps) != 3 || ps[0].AllowAgent != nil || ps[0].AllowMetaPrompt != nil ||
		!ps[1].EffectiveAgentAllowed(claude) || !ps[1].EffectiveMetaPromptAllowed(claude) ||
		ps[2].AllowAgent == nil || *ps[2].AllowAgent || ps[2].AllowMetaPrompt == nil || *ps[2].AllowMetaPrompt {
		t.Fatalf("round-trip profiles = %+v", ps)
	}

	m := newModel(&config.Config{Agents: map[string]agentspec.Agent{
		"claude": {Profiles: []agentspec.Profile{{Name: "reviewer"}}},
	}}, "")
	var agentRow, profile agentDraft
	for _, r := range signal.Peek(m.settings.AgentDraft) {
		if r.Agent == "claude" && !r.IsProfile {
			agentRow = r
		}
		if r.Agent == "claude" && r.IsProfile {
			profile = r
		}
	}
	p := ggui.ProbeBuilder(func() ggui.Widget { return widget.Scroll(agentWithProfiles(m, agentRow, []agentDraft{profile})) }, ggui.Sz(700, 1900))
	defer p.Close()
	p.Frame()

	for _, label := range []string{
		Tf("%s allow agent spawning", "claude"),
		Tf("%s allow meta prompts", "claude"),
	} {
		sw, ok := p.Find(label)
		if !ok {
			t.Fatalf("missing switch %q:\n%s", label, p.Semantics().String())
		}
		p.Click(sw.Center())
		p.Frame()
	}

	after, err := applyAgents(signal.Peek(m.settings.AgentDraft))
	if err != nil {
		t.Fatal(err)
	}
	if after["claude"].AgentAllowed() || after["claude"].MetaPromptAllowed() {
		t.Fatalf("expected agent-level switches off after toggling, got %+v", after["claude"])
	}
	rp := after["claude"].Profiles[0]
	if rp.AllowAgent != nil || rp.AllowMetaPrompt != nil ||
		rp.EffectiveAgentAllowed(after["claude"]) || rp.EffectiveMetaPromptAllowed(after["claude"]) {
		t.Fatalf("expected the profile to inherit both switches off, got %+v", rp)
	}

	// The profile's own choice wins over the agent's, and going back to
	// inheriting, which now reads as off, clears it.
	for _, step := range []struct {
		option string
		want   *bool
	}{{T("On"), new(true)}, {T("Off"), new(false)}, {Tf("As %s · %s", "claude", T("Off")), nil}} {
		pickSelect(t, p, Tf("%s allow agent spawning", "claude:reviewer"), step.option)
		pickSelect(t, p, Tf("%s allow meta prompts", "claude:reviewer"), step.option)
		after, err := applyAgents(signal.Peek(m.settings.AgentDraft))
		if err != nil {
			t.Fatal(err)
		}
		rp := after["claude"].Profiles[0]
		if !reflect.DeepEqual(rp.AllowAgent, step.want) || !reflect.DeepEqual(rp.AllowMetaPrompt, step.want) {
			t.Fatalf("after choosing %q: allow_agent=%v allow_meta_prompt=%v", step.option, rp.AllowAgent, rp.AllowMetaPrompt)
		}
	}
}

// pickSelect opens the select called name and chooses option.
func pickSelect(t *testing.T, p *ggui.Probe, name, option string) {
	t.Helper()
	sel, ok := p.Semantics().Find(ggui.RoleSelect, name)
	if !ok {
		t.Fatalf("missing select %q:\n%s", name, p.Semantics().String())
	}
	p.Click(sel.Rect.Center())
	p.Settle(time.Second)
	opt, ok := p.Semantics().Find(ggui.RoleOption, option)
	if !ok {
		t.Fatalf("select %q has no option %q:\n%s", name, option, p.Semantics().String())
	}
	p.Click(opt.Rect.Center())
	p.Settle(time.Second)
}

func TestClaudeCommitSignatureSettings(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	off, on := false, true
	in := map[string]agentspec.Agent{
		"claude": {
			Claude: agentspec.ClaudeSettings{CommitSignature: new(true), AgentsMDFallback: &off, AutoMemory: &off},
			Profiles: []agentspec.Profile{
				{Name: "inherits"},
				{Name: "sig-on", Claude: agentspec.ClaudeSettings{CommitSignature: new(true), AgentsMDFallback: &on, AutoMemory: &on}},
				{Name: "force-off", Claude: agentspec.ClaudeSettings{CommitSignature: &off, AgentsMDFallback: &off, AutoMemory: &off}},
			},
		},
	}
	got, err := applyAgents(draftAgents(in))
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	got = nil
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if !got["claude"].Claude.CommitSignatureEnabled() || got["claude"].Claude.AgentsMDFallbackEnabled() || got["claude"].Claude.AutoMemoryEnabled() {
		t.Fatalf("agent ClaudeSettings lost in round-trip: %+v", got["claude"].Claude)
	}
	ps := got["claude"].Profiles
	if len(ps) != 3 ||
		ps[0].Claude.CommitSignature != nil || ps[0].Claude.AgentsMDFallback != nil || ps[0].Claude.AutoMemory != nil ||
		ps[1].Claude.CommitSignature == nil || !*ps[1].Claude.CommitSignature || ps[1].Claude.AgentsMDFallback == nil || !*ps[1].Claude.AgentsMDFallback || ps[1].Claude.AutoMemory == nil || !*ps[1].Claude.AutoMemory ||
		ps[2].Claude.CommitSignature == nil || *ps[2].Claude.CommitSignature || ps[2].Claude.AgentsMDFallback == nil || *ps[2].Claude.AgentsMDFallback || ps[2].Claude.AutoMemory == nil || *ps[2].Claude.AutoMemory {
		t.Fatalf("profile ClaudeSettings round-trip = %+v", ps)
	}

	// Default is off for commit signature and unset (on for agent, inherit for profile)
	// for AGENTS.md fallback and auto memory.
	m := newModel(&config.Config{Agents: map[string]agentspec.Agent{
		"claude": {Profiles: []agentspec.Profile{{Name: "work"}}},
		"codex":  {Profiles: []agentspec.Profile{{Name: "fast"}}},
	}}, "")
	var claudeRow, claudeProfile, codexRow, codexProfile agentDraft
	for _, r := range signal.Peek(m.settings.AgentDraft) {
		switch {
		case r.Agent == "claude" && !r.IsProfile:
			claudeRow = r
		case r.Agent == "claude" && r.IsProfile:
			claudeProfile = r
		case r.Agent == "codex" && !r.IsProfile:
			codexRow = r
		case r.Agent == "codex" && r.IsProfile:
			codexProfile = r
		}
	}
	if claudeRow.ClaudeCommitSignature != "" || claudeProfile.ClaudeCommitSignature != "" {
		t.Fatalf("expected commit signature unset (default/inherit): agent=%q profile=%q", claudeRow.ClaudeCommitSignature, claudeProfile.ClaudeCommitSignature)
	}
	if claudeRow.ClaudeAgentsMDFallback != "" || claudeProfile.ClaudeAgentsMDFallback != "" {
		t.Fatalf("expected AGENTS.md fallback unset (default/inherit): agent=%q profile=%q", claudeRow.ClaudeAgentsMDFallback, claudeProfile.ClaudeAgentsMDFallback)
	}
	if claudeRow.ClaudeAutoMemory != "" || claudeProfile.ClaudeAutoMemory != "" {
		t.Fatalf("expected auto memory unset (default/inherit): agent=%q profile=%q", claudeRow.ClaudeAutoMemory, claudeProfile.ClaudeAutoMemory)
	}

	p := ggui.ProbeBuilder(func() ggui.Widget { return widget.Scroll(agentWithProfiles(m, claudeRow, []agentDraft{claudeProfile})) }, ggui.Sz(700, 1800))
	defer p.Close()
	p.Frame()

	for _, label := range []string{
		Tf("%s commit signature", "claude"),
		Tf("%s AGENTS.md fallback", "claude"),
		Tf("%s auto memory", "claude"),
	} {
		sw, ok := p.Find(label)
		if !ok {
			t.Fatalf("missing switch %q:\n%s", label, p.Semantics().String())
		}
		p.Click(sw.Center())
		p.Frame()
	}
	// A profile's render as Select controls, to inherit or not.
	for _, label := range []string{
		Tf("%s commit signature", "claude:work"),
		Tf("%s AGENTS.md fallback", "claude:work"),
		Tf("%s auto memory", "claude:work"),
	} {
		if _, ok := p.Find(label); !ok {
			t.Fatalf("missing profile selector %q:\n%s", label, p.Semantics().String())
		}
	}

	after, err := applyAgents(signal.Peek(m.settings.AgentDraft))
	if err != nil {
		t.Fatal(err)
	}
	if !after["claude"].Claude.CommitSignatureEnabled() {
		t.Fatalf("expected commit signature enabled after toggling, got %+v", after["claude"])
	}
	if work := after["claude"].Profiles[0]; work.Claude.CommitSignature != nil || !work.EffectiveCommitSignature(after["claude"]) {
		t.Fatalf("expected profile to inherit the enabled commit signature, got %+v", work)
	}
	if after["claude"].Claude.AgentsMDFallbackEnabled() {
		t.Fatalf("expected agent AGENTS.md fallback disabled after toggling, got %+v", after["claude"])
	}
	if after["claude"].Claude.AutoMemoryEnabled() {
		t.Fatalf("expected agent auto memory disabled after toggling, got %+v", after["claude"])
	}
	// Profile still inherits disabled options from agent.
	if after["claude"].Profiles[0].Claude.AgentsMDFallback != nil || after["claude"].Profiles[0].EffectiveAgentsMDFallback(after["claude"]) {
		t.Fatalf("expected profile to inherit disabled AGENTS.md fallback, got %+v", after["claude"].Profiles[0])
	}
	if after["claude"].Profiles[0].Claude.AutoMemory != nil || after["claude"].Profiles[0].EffectiveAutoMemory(after["claude"]) {
		t.Fatalf("expected profile to inherit disabled auto memory, got %+v", after["claude"].Profiles[0])
	}

	// Non-claude agents do not show Claude switches.
	pCodex := ggui.ProbeBuilder(func() ggui.Widget { return widget.Scroll(agentWithProfiles(m, codexRow, []agentDraft{codexProfile})) }, ggui.Sz(700, 1800))
	defer pCodex.Close()
	pCodex.Frame()
	if _, ok := pCodex.Find(Tf("%s commit signature", "codex")); ok {
		t.Fatal("codex agent should not show Claude commit signature switch")
	}
	if _, ok := pCodex.Find(Tf("%s AGENTS.md fallback", "codex")); ok {
		t.Fatal("codex agent should not show Claude AGENTS.md fallback switch")
	}
	if _, ok := pCodex.Find(Tf("%s auto memory", "codex")); ok {
		t.Fatal("codex agent should not show Claude auto memory switch")
	}
	if _, ok := pCodex.Find(Tf("%s commit signature", "codex:fast")); ok {
		t.Fatal("codex profile should not show Claude commit signature switch")
	}
}

func TestFastModeAgentAndProfileSettings(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	on, off := true, false
	in := map[string]agentspec.Agent{
		"claude": {
			Fast: &on,
			Profiles: []agentspec.Profile{
				{Name: "inherit"},
				{Name: "off", Fast: &off},
				{Name: "on", Fast: &on},
			},
		},
		"codex": {
			Fast: &off,
			Profiles: []agentspec.Profile{
				{Name: "fast", Fast: &on},
			},
		},
	}
	got, err := applyAgents(draftAgents(in))
	if err != nil {
		t.Fatal(err)
	}
	if got["claude"].Fast == nil || !*got["claude"].Fast {
		t.Fatalf("claude agent Fast = %v, want true", got["claude"].Fast)
	}
	cp := got["claude"].Profiles
	if len(cp) != 3 || cp[0].Fast != nil || cp[1].Fast == nil || *cp[1].Fast || cp[2].Fast == nil || !*cp[2].Fast {
		t.Fatalf("claude profiles Fast round-trip = %+v", cp)
	}
	if got["codex"].Fast == nil || *got["codex"].Fast {
		t.Fatalf("codex agent Fast = %v, want false", got["codex"].Fast)
	}
	if xp := got["codex"].Profiles; len(xp) != 1 || xp[0].Fast == nil || !*xp[0].Fast {
		t.Fatalf("codex profiles Fast round-trip = %+v", xp)
	}

	// Both claude and codex render fast mode selectors on agent and profile cards; agy does not.
	m := newModel(&config.Config{Agents: map[string]agentspec.Agent{
		"claude": {Profiles: []agentspec.Profile{{Name: "work"}}},
		"codex":  {Profiles: []agentspec.Profile{{Name: "turbo"}}},
		"agy":    {Profiles: []agentspec.Profile{{Name: "p"}}},
	}}, "")
	findRow := func(agentName string, isProfile bool) agentDraft {
		for _, r := range signal.Peek(m.settings.AgentDraft) {
			if r.Agent == agentName && r.IsProfile == isProfile {
				return r
			}
		}
		t.Fatalf("missing row agent=%s profile=%v", agentName, isProfile)
		return agentDraft{}
	}
	for _, tc := range []struct {
		agent, profile string
		want           bool
	}{
		{"claude", "work", true},
		{"codex", "turbo", true},
		{"agy", "p", false},
	} {
		row := findRow(tc.agent, false)
		prof := findRow(tc.agent, true)
		p := ggui.ProbeBuilder(func() ggui.Widget { return widget.Scroll(agentWithProfiles(m, row, []agentDraft{prof})) }, ggui.Sz(700, 1800))
		p.Frame()
		_, hasAgent := p.Find(Tf("%s fast mode", tc.agent))
		_, hasProf := p.Find(Tf("%s fast mode", tc.agent+":"+tc.profile))
		p.Close()
		if hasAgent != tc.want || hasProf != tc.want {
			t.Errorf("%s: fast mode selector agent=%v profile=%v, want %v", tc.agent, hasAgent, hasProf, tc.want)
		}
	}
}

// Saving Settings > Agents keeps the sandbox of agents and profiles, next
// to their fast mode, and the cards choose it.
func TestAgentSandboxSettings(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	on, off := true, false
	in := map[string]agentspec.Agent{
		"claude": {Sandbox: agentspec.SandboxWorkspace, Fast: &on, Profiles: []agentspec.Profile{
			{Name: "inherits"},
			{Name: "open", Sandbox: agentspec.SandboxOff, Fast: &off},
		}},
		"codex": {Sandbox: agentspec.SandboxOff, Profiles: []agentspec.Profile{{Name: "boxed", Sandbox: agentspec.SandboxWorkspace}}},
	}
	got, err := applyAgents(draftAgents(in))
	if err != nil {
		t.Fatal(err)
	}
	claude, codex := got["claude"], got["codex"]
	if claude.Sandbox != agentspec.SandboxWorkspace || claude.Profiles[0].Sandbox != "" || claude.Profiles[1].Sandbox != agentspec.SandboxOff {
		t.Fatalf("claude sandbox round-trip = %+v", claude)
	}
	if codex.Sandbox != "" || codex.Profiles[0].Sandbox != agentspec.SandboxWorkspace {
		t.Fatalf("codex sandbox round-trip = %+v", codex)
	}
	if claude.Fast == nil || !*claude.Fast || claude.Profiles[0].Fast != nil || claude.Profiles[1].Fast == nil || *claude.Profiles[1].Fast {
		t.Fatalf("claude fast mode round-trip beside the sandbox = %+v", claude)
	}

	m := newModel(&config.Config{Agents: map[string]agentspec.Agent{
		"claude": {Fast: &on, Profiles: []agentspec.Profile{{Name: "work"}}},
	}}, "")
	var row, profile agentDraft
	for _, r := range signal.Peek(m.settings.AgentDraft) {
		if r.Agent == "claude" {
			if r.IsProfile {
				profile = r
			} else {
				row = r
			}
		}
	}
	p := ggui.ProbeBuilder(func() ggui.Widget { return widget.Scroll(agentWithProfiles(m, row, []agentDraft{profile})) }, ggui.Sz(700, 2000))
	defer p.Close()
	p.Frame()
	for label, choice := range map[string]string{
		Tf("%s sandbox", "claude"):      T("Workspace"),
		Tf("%s sandbox", "claude:work"): T("Off"),
	} {
		sel, ok := p.Semantics().Find(ggui.RoleSelect, label)
		if !ok {
			t.Fatalf("missing select %q:\n%s", label, p.Semantics().String())
		}
		p.PerformAction(sel.ID, ggui.SemanticsAction{Kind: ggui.ActionSelect, Text: choice})
	}
	after, err := applyAgents(signal.Peek(m.settings.AgentDraft))
	if err != nil {
		t.Fatal(err)
	}
	if after["claude"].Sandbox != agentspec.SandboxWorkspace || after["claude"].Profiles[0].Sandbox != agentspec.SandboxOff {
		t.Fatalf("after choosing, claude = %+v", after["claude"])
	}
	if f := after["claude"].Fast; f == nil || !*f {
		t.Fatalf("choosing the sandbox lost fast mode: %+v", after["claude"])
	}
}

func TestACPAgentSettingsRoundTripAndUI(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	in := map[string]agentspec.Agent{
		"copilot": {
			Protocol: agentspec.ProtocolACP,
			Command:  []string{"copilot", "--acp"},
			Sandbox:  agentspec.SandboxWorkspace,
			ACP: &agentspec.ACPSettings{
				Version:       agentspec.ACPVersion2,
				AllowFS:       true,
				AllowTerminal: true,
				AuthMethod:    "oauth",
			},
		},
		"plain-acp": {
			Protocol: agentspec.ProtocolACP,
			Command:  []string{"my-acp"},
		},
	}
	draft1 := draftAgents(in)
	got, err := applyAgents(draft1)
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	got = nil
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	draft2 := draftAgents(got)
	if !sameAgents(draft1, draft2) {
		t.Fatalf("ACP draft did not round-trip:\n1=%+v\n2=%+v", draft1, draft2)
	}
	cp := got["copilot"]
	if !cp.IsACP() || cp.ACP == nil || cp.ACP.Version != agentspec.ACPVersion2 || !cp.ACP.AllowFS || !cp.ACP.AllowTerminal || cp.ACP.AuthMethod != "oauth" {
		t.Fatalf("copilot round-trip = %+v", cp)
	}
	if pa := got["plain-acp"]; !pa.IsACP() || pa.ACP != nil {
		t.Fatalf("plain-acp should omit empty acp settings, got %+v", pa)
	}

	// Render a custom agent editor, switch Protocol to ACP, and toggle allow_fs.
	m := newModel(&config.Config{Agents: map[string]agentspec.Agent{
		"my-acp": {Command: []string{"my-acp", "--stdio"}},
	}}, "")
	var row agentDraft
	for _, r := range signal.Peek(m.settings.AgentDraft) {
		if r.Agent == "my-acp" && !r.IsProfile {
			row = r
		}
	}
	p := ggui.ProbeBuilder(func() ggui.Widget { return widget.Scroll(agentWithProfiles(m, row, nil)) }, ggui.Sz(700, 1800))
	defer p.Close()
	p.Frame()

	// Before switching to ACP, ACP-specific toggles are hidden.
	if _, ok := p.Find(Tf("%s acp allow fs", "my-acp")); ok {
		t.Fatal("ACP options should be hidden for PTY agents")
	}
	protoSel, ok := p.Semantics().Find(ggui.RoleSelect, Tf("%s protocol", "my-acp"))
	if !ok {
		t.Fatalf("missing protocol selector:\n%s", p.Semantics().String())
	}
	p.PerformAction(protoSel.ID, ggui.SemanticsAction{Kind: ggui.ActionSelect, Text: T("ACP (Agent Client Protocol)")})
	p.Frame()

	fsSw, ok := p.Find(Tf("%s acp allow fs", "my-acp"))
	if !ok {
		t.Fatalf("missing allow_fs switch after selecting ACP:\n%s", p.Semantics().String())
	}
	// Custom ACP agents must expose startup Model, Effort, and Permission controls.
	for _, want := range []string{
		Tf("%s model", "my-acp"),
		Tf("%s effort", "my-acp"),
		Tf("%s permission", "my-acp"),
	} {
		if _, ok := p.Find(want); !ok {
			t.Fatalf("missing startup control %q for custom ACP agent:\n%s", want, p.Semantics().String())
		}
	}
	p.Click(fsSw.Center())
	p.Frame()

	after, err := applyAgents(signal.Peek(m.settings.AgentDraft))
	if err != nil {
		t.Fatal(err)
	}
	if !after["my-acp"].IsACP() || after["my-acp"].ACP == nil || !after["my-acp"].ACP.AllowFS || after["my-acp"].ACP.AllowTerminal {
		t.Fatalf("after toggling ACP in UI, got %+v", after["my-acp"])
	}
}

func TestLocalAgentCatalogSkipsSubprocessesInTests(t *testing.T) {
	// Without a hook, dynamic ModelCatalog drivers (codex, agy) must not spawn
	// external CLIs during unit tests; static Models drivers (claude) still return
	// their in-memory list.
	prev := setLocalAgentCatalogHook(nil)
	t.Cleanup(func() { setLocalAgentCatalogHook(prev) })

	for _, name := range []string{"codex", "agy"} {
		got, err := localAgentCatalog(t.Context(), name, false, nil, true)
		if err != nil {
			t.Fatalf("localAgentCatalog(%q) err = %v, want nil", name, err)
		}
		if len(got) != 0 {
			t.Fatalf("localAgentCatalog(%q) = %v, want empty without hook in tests", name, got)
		}
	}
	got, err := localAgentCatalog(t.Context(), "claude", false, nil, false)
	if err != nil {
		t.Fatalf("localAgentCatalog(claude) err = %v, want nil", err)
	}
	if len(got) == 0 {
		t.Fatal("localAgentCatalog(claude) returned empty, want static in-memory models")
	}

	// An explicit hook overrides the test guard for tests exercising catalog UI.
	want := []*protocol.AgentModel{{Id: "stub-model", Name: "Stub"}}
	prevHook := setLocalAgentCatalogHook(func(_ context.Context, agentName string, _ bool, _ map[string]agentspec.Agent, _ bool) ([]*protocol.AgentModel, error) {
		if agentName != "codex" {
			t.Fatalf("hook agentName = %q, want codex", agentName)
		}
		return want, nil
	})
	t.Cleanup(func() { setLocalAgentCatalogHook(prevHook) })
	hooked, err := localAgentCatalog(t.Context(), "codex", false, nil, true)
	if err != nil || len(hooked) != 1 || hooked[0].GetId() != "stub-model" {
		t.Fatalf("hooked localAgentCatalog = %v, %v; want %v", hooked, err, want)
	}
}

func TestEnsureAgentCatalogTriggersForACPAgents(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	requested := make(chan string, 4)
	prevHook := setLocalAgentCatalogHook(func(_ context.Context, agentName string, _ bool, _ map[string]agentspec.Agent, _ bool) ([]*protocol.AgentModel, error) {
		requested <- agentName
		return []*protocol.AgentModel{
			{Id: "acp-model-1", Name: "ACP Model 1", Efforts: []string{"low", "high"}},
		}, nil
	})
	t.Cleanup(func() { setLocalAgentCatalogHook(prevHook) })

	m := newModel(&config.Config{
		Agents: map[string]agentspec.Agent{
			"copilot": {
				Protocol: agentspec.ProtocolACP,
				Command:  []string{"copilot", "--acp"},
			},
		},
	}, "")
	var base agentDraft
	for _, r := range signal.Peek(m.settings.AgentDraft) {
		if r.Agent == "copilot" && !r.IsProfile {
			base = r
		}
	}
	p := ggui.ProbeBuilder(func() ggui.Widget { return agentWithProfiles(m, base, nil) }, ggui.Sz(800, 700))
	defer m.shutdown()
	defer p.Close()
	p.Setup(func() { setup(m) })
	p.Frame()

	select {
	case got := <-requested:
		if got != "copilot" {
			t.Fatalf("requested catalog for %q, want copilot", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ensureAgentCatalog to request ACP agent catalog")
	}
	if _, ok := p.Find(Tf("Refresh %s models", "copilot")); !ok {
		t.Fatal("expected Refresh models button for ACP agent")
	}
	// ACP agents (nil driver) without discovered efforts must not receive fake
	// hardcoded effort tiers.
	if got := effortChoices(nil, "", nil); len(got) != 0 {
		t.Fatalf("effortChoices(nil, \"\", nil) = %v, want nil", got)
	}
}

func TestSetOmpProtocolWrapperCommand(t *testing.T) {
	origBuiltin := slices.Clone(agentspec.Builtin["omp"])
	d := agentDraft{Agent: "omp", Command: "env FOO=1 omp --allow-home"}
	if err := d.setOmpProtocol(agentspec.ProtocolACP); err != nil {
		t.Fatal(err)
	}
	if d.Command != "env FOO=1 omp acp --allow-home" || d.Protocol != agentspec.ProtocolACP {
		t.Fatalf("after ProtocolACP: command=%q protocol=%q", d.Command, d.Protocol)
	}
	if err := d.setOmpProtocol(agentspec.ProtocolOMPRPC); err != nil {
		t.Fatal(err)
	}
	if d.Command != "env FOO=1 omp --allow-home" || d.Protocol != agentspec.ProtocolOMPRPC {
		t.Fatalf("after ProtocolOMPRPC: command=%q protocol=%q", d.Command, d.Protocol)
	}

	empty := agentDraft{Agent: "omp"}
	if err := empty.setOmpProtocol(agentspec.ProtocolACP); err != nil {
		t.Fatal(err)
	}
	if empty.Command != "omp acp" {
		t.Fatalf("empty command -> ProtocolACP = %q, want %q", empty.Command, "omp acp")
	}
	if !slices.Equal(agentspec.Builtin["omp"], origBuiltin) {
		t.Fatalf("Builtin[omp] mutated: %q", agentspec.Builtin["omp"])
	}

	// Endpoint-only omp must keep empty command on ProtocolACP and restore
	// Builtin["omp"] when switched back to PTY or omp-rpc.
	remote := agentDraft{
		Agent:        "omp",
		Protocol:     agentspec.ProtocolACP,
		ACPTransport: agentspec.ACPTransportHTTP,
		ACPEndpoint:  "http://127.0.0.1:8080/acp",
	}
	if err := remote.setOmpProtocol(agentspec.ProtocolACP); err != nil {
		t.Fatal(err)
	}
	if remote.Command != "" {
		t.Fatalf("endpoint-only omp injected command %q on ProtocolACP", remote.Command)
	}
	if err := remote.setOmpProtocol(agentspec.ProtocolPTY); err != nil {
		t.Fatal(err)
	}
	if remote.Command != "omp" {
		t.Fatalf("switching endpoint-only omp back to PTY: command=%q, want %q", remote.Command, "omp")
	}
}

func TestRedactEndpointForDisplay(t *testing.T) {
	cases := []struct {
		in      string
		want    string
		noLeaks []string
	}{
		{
			in:      "http://user:secretpass@127.0.0.1:8080/acp?token=supersecret#fragsecret",
			want:    "http://127.0.0.1:8080/acp",
			noLeaks: []string{"user", "secretpass", "supersecret", "fragsecret"},
		},
		{
			in:      "wss://apikey@agent.example.com/v1/acp?key=tok123#anchor",
			want:    "wss://agent.example.com/v1/acp",
			noLeaks: []string{"apikey", "tok123", "anchor"},
		},
		{
			in:      "http://alice:hunter2@[::1",
			want:    "http://[::1",
			noLeaks: []string{"alice", "hunter2"},
		},
		{
			in:      "alice:hunter2@127.0.0.1:8080/acp?token=xyz#hash",
			want:    "127.0.0.1:8080/acp",
			noLeaks: []string{"alice", "hunter2", "xyz", "hash"},
		},
		{
			in:      "http://user:pw@host:badport/acp?api_key=abc#sec",
			want:    "http://host:badport/acp",
			noLeaks: []string{"user", "pw", "abc", "sec"},
		},
		{
			in:   "/var/run/mako-acp.sock",
			want: "/var/run/mako-acp.sock",
		},
		{
			in:      "unix:///var/run/mako-acp.sock?x=1#y",
			want:    "unix:///var/run/mako-acp.sock",
			noLeaks: []string{"x=1", "#y"},
		},
	}
	for _, tc := range cases {
		got := redactEndpointForDisplay(tc.in)
		if got != tc.want {
			t.Errorf("redactEndpointForDisplay(%q) = %q, want %q", tc.in, got, tc.want)
		}
		for _, secret := range tc.noLeaks {
			if strings.Contains(got, secret) {
				t.Errorf("redactEndpointForDisplay(%q) = %q leaked %q", tc.in, got, secret)
			}
		}
	}
}

func TestEndpointOnlyACPRoundTripSaveSandboxAndSecrets(t *testing.T) {
	home := t.TempDir()
	t.Setenv("MAKO_HOME", home)
	t.Setenv("PATH", "")

	// 1) Custom & built-in endpoint-only ACP + http/ws dynamic port with command.
	initCfg := &config.Config{
		Name: "test-host",
		Agents: map[string]agentspec.Agent{
			"claude": {
				Protocol: agentspec.ProtocolACP,
				Model:    "m1",
				ACP: &agentspec.ACPSettings{
					Transport: agentspec.ACPTransportHTTP,
					Endpoint:  "http://127.0.0.1:8080/acp",
				},
			},
			"remote-custom": {
				Protocol: agentspec.ProtocolACP,
				Sandbox:  agentspec.SandboxWorkspace, // pre-existing sandbox violation
				ACP: &agentspec.ACPSettings{
					Transport: agentspec.ACPTransportUnix,
					Endpoint:  "/tmp/remote.sock",
				},
				Profiles: []agentspec.Profile{
					{Name: "p1", Sandbox: agentspec.SandboxWorkspace}, // pre-existing profile sandbox violation
				},
			},
			"secret-pre": {
				Protocol: agentspec.ProtocolACP,
				Env:      map[string]string{"API_KEY": "keychain://mako/key"},
				ACP: &agentspec.ACPSettings{
					Transport: agentspec.ACPTransportHTTP,
					Endpoint:  "http://127.0.0.1:8081/acp",
				},
			},
		},
	}
	raw, err := json.MarshalIndent(initCfg, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	m := newModel(initCfg, "")
	defer m.shutdown()

	// Pre-existing untouched violations on remote-custom and secret-pre must NOT
	// block editing and saving claude's model (and claude must stay Command: nil).
	rows := slices.Clone(signal.Peek(m.settings.AgentDraft))
	for i := range rows {
		if !rows[i].IsProfile && rows[i].Agent == "claude" {
			rows[i].Model = "m2"
		}
	}
	signal.Set(m.settings.AgentDraft, rows)
	m.saveHostMerged()
	if note := signal.Peek(m.settings.HostNote); !strings.Contains(note, T("Saved.")) {
		t.Fatalf("expected save to succeed with pre-existing untouched violations, got note=%q", note)
	}
	savedClaude := m.cfg.Agents["claude"]
	if len(savedClaude.Command) != 0 || !savedClaude.IsRemoteACP() || savedClaude.Model != "m2" {
		t.Fatalf("saved claude lost endpoint-only invariants: %+v (ACP=%+v)", savedClaude, savedClaude.ACP)
	}

	// Clearing sandbox on remote-custom (base + profile) must save cleanly.
	rows = slices.Clone(signal.Peek(m.settings.AgentDraft))
	for i := range rows {
		if rows[i].Agent == "remote-custom" {
			rows[i].Sandbox = ""
		}
	}
	signal.Set(m.settings.AgentDraft, rows)
	m.saveHostMerged()
	if note := signal.Peek(m.settings.HostNote); !strings.Contains(note, T("Saved.")) {
		t.Fatalf("clearing sandbox on endpoint-only custom agent failed: %q", note)
	}
	rc := m.cfg.Agents["remote-custom"]
	if !rc.IsRemoteACP() || !rc.Confinable("") || !rc.Confinable("p1") {
		t.Fatalf("remote-custom after clearing sandbox = %+v", rc)
	}

	// Newly adding sandbox on endpoint-only agent base must be hard-blocked.
	rows = slices.Clone(signal.Peek(m.settings.AgentDraft))
	for i := range rows {
		if !rows[i].IsProfile && rows[i].Agent == "remote-custom" {
			rows[i].Sandbox = agentspec.SandboxWorkspace
		}
	}
	signal.Set(m.settings.AgentDraft, rows)
	m.saveHostMerged()
	if note := signal.Peek(m.settings.HostNote); !strings.Contains(note, "sandbox") {
		t.Fatalf("expected newly introduced base sandbox violation to be blocked, got %q", note)
	}

	// Newly adding sandbox on endpoint-only agent profile must be hard-blocked.
	rows = slices.Clone(signal.Peek(m.settings.AgentDraft))
	for i := range rows {
		if rows[i].Agent == "remote-custom" {
			if rows[i].IsProfile {
				rows[i].Sandbox = agentspec.SandboxWorkspaceSSH
			} else {
				rows[i].Sandbox = ""
			}
		}
	}
	signal.Set(m.settings.AgentDraft, rows)
	m.saveHostMerged()
	if note := signal.Peek(m.settings.HostNote); !strings.Contains(note, "sandbox") {
		t.Fatalf("expected newly introduced profile sandbox violation to be blocked, got %q", note)
	}

	// Newly adding a secret: env ref on endpoint-only agent (base or profile) must be hard-blocked.
	rows = slices.Clone(signal.Peek(m.settings.AgentDraft))
	for i := range rows {
		if rows[i].Agent == "remote-custom" {
			rows[i].Sandbox = ""
			if !rows[i].IsProfile {
				rows[i].Env = "TOKEN=op://vault/item/token"
			}
		}
	}
	signal.Set(m.settings.AgentDraft, rows)
	m.saveHostMerged()
	if note := signal.Peek(m.settings.HostNote); !strings.Contains(note, "secret references") {
		t.Fatalf("expected newly introduced base secret ref on endpoint-only agent to be blocked, got %q", note)
	}

	// Profile-level secret ref on endpoint-only agent must also be hard-blocked.
	rows = slices.Clone(signal.Peek(m.settings.AgentDraft))
	for i := range rows {
		if rows[i].Agent == "remote-custom" {
			if rows[i].IsProfile {
				rows[i].Env = "PROF_TOK=keychain://mako/prof-tok"
			} else {
				rows[i].Env = ""
			}
		}
	}
	signal.Set(m.settings.AgentDraft, rows)
	m.saveHostMerged()
	if note := signal.Peek(m.settings.HostNote); !strings.Contains(note, "secret references") {
		t.Fatalf("expected newly introduced profile secret ref on endpoint-only agent to be blocked, got %q", note)
	}

	// Adding a custom HTTP/WS ACP agent with Command and empty Endpoint (dynamic
	// port discovery) must be ALLOWED; Unix with empty Endpoint must be REJECTED.
	if _, err := applyAgents([]agentDraft{
		{Agent: "dyn-http", Command: "my-acp --http", Protocol: agentspec.ProtocolACP, ACPTransport: agentspec.ACPTransportHTTP},
		{Agent: "dyn-ws", Command: "my-acp --ws", Protocol: agentspec.ProtocolACP, ACPTransport: agentspec.ACPTransportWS},
	}); err != nil {
		t.Fatalf("expected http/ws + command + empty endpoint to be valid, got %v", err)
	}
	if _, err := applyAgents([]agentDraft{
		{Agent: "bad-unix", Command: "my-acp", Protocol: agentspec.ProtocolACP, ACPTransport: agentspec.ACPTransportUnix},
	}); err == nil {
		t.Fatal("expected unix + empty endpoint to be rejected")
	}
	if _, err := applyAgents([]agentDraft{
		{Agent: "bad-http-nocmd", Protocol: agentspec.ProtocolACP, ACPTransport: agentspec.ACPTransportHTTP},
	}); err == nil {
		t.Fatal("expected http + empty command + empty endpoint to be rejected")
	}
}

func TestEndpointOnlyACPReadyCardBannerAndBuiltinUI(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	t.Setenv("PATH", "")

	cfg := &config.Config{
		Name: "host",
		Agents: map[string]agentspec.Agent{
			"claude": {
				Protocol: agentspec.ProtocolACP,
				ACP: &agentspec.ACPSettings{
					Transport: agentspec.ACPTransportHTTP,
					Endpoint:  "http://user:topsecret@127.0.0.1:8080/acp?token=leakedtok#leakedfrag",
				},
			},
			"remote": {
				Protocol: agentspec.ProtocolACP,
				Sandbox:  agentspec.SandboxWorkspace,
				ACP: &agentspec.ACPSettings{
					Transport: agentspec.ACPTransportWS,
					Endpoint:  "wss://agent.example.com/acp",
				},
				Profiles: []agentspec.Profile{{Name: "boxed", Sandbox: agentspec.SandboxWorkspace}},
			},
		},
	}
	m := newModel(cfg, "")
	defer m.shutdown()

	// Both endpoint-only agents must be treated as installed/ready even with PATH="".
	for _, r := range signal.Peek(m.settings.AgentDraft) {
		if !r.IsProfile && (r.Agent == "claude" || r.Agent == "remote") {
			if !draftInstalled(r) || !agentReady(r) {
				t.Fatalf("%s: draftInstalled=%v agentReady=%v, want true", r.Agent, draftInstalled(r), agentReady(r))
			}
		}
	}

	// Render full Settings > Agents wide view and verify Ready card, summary,
	// banner locality, sandbox warnings, and zero credential leaks.
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return ggui.Provide(ggui.ReducedMotionKey, true, widget.Scroll(agentSettings(m)))
	}, ggui.Sz(1200, 2200))
	defer p.Close()
	p.Frame()

	tree := p.Semantics().String()
	// Verify claude and remote appear BEFORE "Not installed" with Offer checked.
	notInstalledIdx := strings.Index(tree, `text "Not installed"`)
	claudeIdx := strings.Index(tree, `button "claude settings"`)
	remoteIdx := strings.Index(tree, `button "remote settings"`)
	if notInstalledIdx < 0 || claudeIdx < 0 || remoteIdx < 0 || claudeIdx > notInstalledIdx || remoteIdx > notInstalledIdx {
		t.Fatalf("endpoint-only agents must appear in Ready card before Not installed:\n%s", tree)
	}
	if !strings.Contains(tree, `switch "Offer claude" checked`) || !strings.Contains(tree, `switch "Offer remote" checked`) {
		t.Fatalf("endpoint-only agents should default Offer switch to checked:\n%s", tree)
	}

	// Click claude to display its detail view and verify endpoint status banner
	// and zero credential leaks.
	claudeBtn, ok := p.Semantics().Find(ggui.RoleButton, Tf("%s settings", "claude"))
	if !ok {
		t.Fatalf("missing claude settings button:\n%s", tree)
	}
	p.Click(claudeBtn.Rect.Origin.Add(ggui.Pt(20, claudeBtn.Rect.Size.H/2)))
	p.Frame()

	tree = p.Semantics().String()
	for _, line := range strings.Split(tree, "\n") {
		if strings.Contains(line, `textfield "claude acp endpoint"`) {
			continue // editable input holds raw value; display text must never leak credentials/query/fragment
		}
		for _, secret := range []string{"topsecret", "leakedtok", "leakedfrag"} {
			if strings.Contains(line, secret) {
				t.Fatalf("UI display semantics line leaked %q: %s", secret, line)
			}
		}
	}
	if !strings.Contains(tree, "ACP · HTTP · http://127.0.0.1:8080/acp") {
		t.Fatalf("missing redacted endpoint summary/banner for claude:\n%s", tree)
	}
	if !strings.Contains(tree, T("Local endpoint")) {
		t.Fatalf("missing Local endpoint badge for loopback claude:\n%s", tree)
	}
	if !strings.Contains(tree, T("Reached via endpoint (no local binary required)")) {
		t.Fatalf("missing endpoint status banner text:\n%s", tree)
	}

	// Switch to built-in PTY codex and verify Protocol selector is accessible,
	// switching to ACP -> HTTP exposes endpoint + clear command, and switching
	// back to PTY restores Builtin["codex"].
	var codexRow agentDraft
	for _, r := range signal.Peek(m.settings.AgentDraft) {
		if !r.IsProfile && r.Agent == "codex" {
			codexRow = r
		}
	}
	pCodex := ggui.ProbeBuilder(func() ggui.Widget {
		return widget.Scroll(agentWithProfiles(m, codexRow, nil))
	}, ggui.Sz(700, 1800))
	defer pCodex.Close()
	pCodex.Frame()

	protoSel, ok := pCodex.Semantics().Find(ggui.RoleSelect, Tf("%s protocol", "codex"))
	if !ok {
		t.Fatalf("built-in codex missing protocol selector:\n%s", pCodex.Semantics().String())
	}
	pCodex.PerformAction(protoSel.ID, ggui.SemanticsAction{Kind: ggui.ActionSelect, Text: T("ACP (Agent Client Protocol)")})
	pCodex.Frame()

	trSel, ok := pCodex.Semantics().Find(ggui.RoleSelect, Tf("%s acp transport", "codex"))
	if !ok {
		t.Fatalf("built-in codex missing acp transport selector:\n%s", pCodex.Semantics().String())
	}
	pCodex.PerformAction(trSel.ID, ggui.SemanticsAction{Kind: ggui.ActionSelect, Text: "HTTP"})
	pCodex.Frame()

	if _, ok := pCodex.Find(Tf("%s acp endpoint", "codex")); !ok {
		t.Fatalf("built-in codex missing acp endpoint input:\n%s", pCodex.Semantics().String())
	}
	clearBtn, ok := pCodex.Find(Tf("%s clear command", "codex"))
	if !ok {
		t.Fatalf("built-in codex missing clear command button:\n%s", pCodex.Semantics().String())
	}
	pCodex.Click(clearBtn.Center())
	pCodex.Frame()

	for _, r := range signal.Peek(m.settings.AgentDraft) {
		if !r.IsProfile && r.Agent == "codex" && r.Command != "" {
			t.Fatalf("expected codex command cleared, got %q", r.Command)
		}
	}

	// Switch back to PTY -> Builtin["codex"] restored automatically.
	protoSel, _ = pCodex.Semantics().Find(ggui.RoleSelect, Tf("%s protocol", "codex"))
	pCodex.PerformAction(protoSel.ID, ggui.SemanticsAction{Kind: ggui.ActionSelect, Text: T("Terminal (PTY)")})
	pCodex.Frame()

	for _, r := range signal.Peek(m.settings.AgentDraft) {
		if !r.IsProfile && r.Agent == "codex" && r.Command != "codex" {
			t.Fatalf("expected codex command restored to %q on PTY switch, got %q", "codex", r.Command)
		}
	}

	// Verify Remote endpoint badge and base + profile sandbox warning banner on "remote".
	var remoteRow, remoteProf agentDraft
	for _, r := range signal.Peek(m.settings.AgentDraft) {
		if r.Agent == "remote" {
			if r.IsProfile {
				remoteProf = r
			} else {
				remoteRow = r
			}
		}
	}
	pRemote := ggui.ProbeBuilder(func() ggui.Widget {
		return widget.Scroll(agentWithProfiles(m, remoteRow, []agentDraft{remoteProf}))
	}, ggui.Sz(700, 2200))
	defer pRemote.Close()
	pRemote.Frame()

	remoteTree := pRemote.Semantics().String()
	if !strings.Contains(remoteTree, T("Remote endpoint")) {
		t.Fatalf("missing Remote endpoint badge:\n%s", remoteTree)
	}
	warnText := T("A sandbox cannot confine an endpoint-only ACP agent because Mako does not start a local process for it. Choose Off or add a local command.")
	if strings.Count(remoteTree, warnText) < 2 {
		t.Fatalf("expected sandbox warning on BOTH base agent and profile, found %d occurrences:\n%s", strings.Count(remoteTree, warnText), remoteTree)
	}
}

func TestGUIACPCatalogRepointNeverShowsStaleModels(t *testing.T) {
	home := t.TempDir()
	t.Setenv("MAKO_HOME", home)
	prevHook := setLocalAgentCatalogHook(nil)
	t.Cleanup(func() { setLocalAgentCatalogHook(prevHook) })

	epA := "http://127.0.0.1:8101/acp"
	epB := "http://127.0.0.1:8102/acp"
	epC := "http://127.0.0.1:8103/acp"

	agentAt := func(ep string) agentspec.Agent {
		return agentspec.Agent{
			Protocol: agentspec.ProtocolACP,
			ACP:      &agentspec.ACPSettings{Transport: agentspec.ACPTransportHTTP, Endpoint: ep},
		}
	}
	keyFor := func(a agentspec.Agent, isolate bool) string {
		launch, err := agentspec.ResolveWith("remote", "", nil, nil, agentspec.ResolveOptions{}, map[string]agentspec.Agent{"remote": a})
		if err != nil {
			t.Fatalf("ResolveWith: %v", err)
		}
		return acp.CatalogCacheKey(acp.CatalogKeyInput{
			Command:     launch.Command,
			ACP:         launch.ACP,
			Sandbox:     launch.Sandbox,
			Env:         launch.Env,
			IsolateHome: isolate,
		})
	}

	// 1) Save Endpoint A's models into acp-catalog.json under the daemon's key.
	cfgA := &config.Config{Name: "host", Agents: map[string]agentspec.Agent{"remote": agentAt(epA)}}
	rawA, err := json.MarshalIndent(cfgA, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.json"), rawA, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := acp.SaveCatalog(home, "remote", keyFor(agentAt(epA), false), []agent.ModelInfo{
		{ID: "model-A", Name: "Model A", Efforts: []string{"low", "high"}},
	}); err != nil {
		t.Fatalf("SaveCatalog(A): %v", err)
	}

	// Unlinked production localAgentCatalog (with MAKO_HOME set) must load model-A.
	gotA, err := localAgentCatalog(t.Context(), "remote", false, cfgA.Agents, false)
	if err != nil || len(gotA) != 1 || gotA[0].GetId() != "model-A" {
		t.Fatalf("localAgentCatalog(A) = (%v, %v), want [model-A]", gotA, err)
	}
	// Unlinked refresh=true must return a clear daemon-connection error.
	if _, err := localAgentCatalog(t.Context(), "remote", false, cfgA.Agents, true); err == nil {
		t.Fatal("expected unlinked ACP refresh=true to return an error")
	}

	// 2) Seed in-memory AgentCatalogs with model-A, then test unsaved draft
	// repointing (Carbon Q4): switching endpoint in draft hides model-A
	// immediately and Refresh does not probe old endpoint A.
	m := newModel(cfgA, "")
	defer m.shutdown()
	signal.Set(m.settings.AgentCatalogs, map[string][]*protocol.AgentModel{
		"remote": {{Id: "model-A", Name: "Model A", Efforts: []string{"low", "high"}}},
	})
	var remoteRow agentDraft
	for _, r := range signal.Peek(m.settings.AgentDraft) {
		if !r.IsProfile && r.Agent == "remote" {
			remoteRow = r
		}
	}
	p := ggui.ProbeBuilder(func() ggui.Widget { return widget.Scroll(agentWithProfiles(m, remoteRow, nil)) }, ggui.Sz(700, 1800))
	defer p.Close()
	p.Frame()

	// Saved endpoint A shows model dropdown (RoleSelect).
	if _, ok := p.Semantics().Find(ggui.RoleSelect, Tf("%s model", "remote")); !ok {
		t.Fatalf("expected model dropdown for saved endpoint A:\n%s", p.Semantics().String())
	}
	// Repoint draft to endpoint B (unsaved) -> dropdown must disappear immediately
	// (free-text TextField), hiding model-A!
	rows := slices.Clone(signal.Peek(m.settings.AgentDraft))
	for i := range rows {
		if !rows[i].IsProfile && rows[i].Agent == "remote" {
			rows[i].ACPEndpoint = epB
		}
	}
	signal.Set(m.settings.AgentDraft, rows)
	p.Frame()
	if _, ok := p.Semantics().Find(ggui.RoleSelect, Tf("%s model", "remote")); ok {
		t.Fatalf("unsaved repointing still showed old endpoint A model dropdown:\n%s", p.Semantics().String())
	}
	if _, ok := p.Semantics().Find(ggui.RoleTextField, Tf("%s model", "remote")); !ok {
		t.Fatalf("expected free-text model field while repointed unsaved:\n%s", p.Semantics().String())
	}
	// Clicking Refresh while unsaved must NOT invoke catalog loading for old endpoint A.
	refreshCalls := 0
	prev := setLocalAgentCatalogHook(func(context.Context, string, bool, map[string]agentspec.Agent, bool) ([]*protocol.AgentModel, error) {
		refreshCalls++
		return nil, nil
	})
	refreshBtn, ok := p.Find(Tf("Refresh %s models", "remote"))
	if !ok {
		t.Fatalf("missing refresh button:\n%s", p.Semantics().String())
	}
	p.Click(refreshBtn.Center())
	p.Frame()
	setLocalAgentCatalogHook(prev)
	if refreshCalls != 0 {
		t.Fatalf("Refresh probed old endpoint A while draft was unsaved (%d calls)", refreshCalls)
	}

	// 3) Save endpoint B via commitSaved (saveHostMerged): in-memory AgentCatalogs
	// and disk loadLocalACPCatalog must NEVER return model-A!
	m.saveHostMerged()
	if got := signal.Peek(m.settings.AgentCatalogs)["remote"]; len(got) != 0 {
		t.Fatalf("after saving endpoint B, AgentCatalogs still held stale models: %v", got)
	}
	if got, err := localAgentCatalog(t.Context(), "remote", false, m.cfg.Agents, false); err != nil || len(got) != 0 {
		t.Fatalf("after saving endpoint B, localAgentCatalog returned stale models: (%v, %v)", got, err)
	}

	// Save endpoint B's models under keyFor(B) -> must return ONLY model-B.
	if err := acp.SaveCatalog(home, "remote", keyFor(agentAt(epB), false), []agent.ModelInfo{
		{ID: "model-B", Name: "Model B", Efforts: []string{"medium"}},
	}); err != nil {
		t.Fatalf("SaveCatalog(B): %v", err)
	}
	gotB, err := localAgentCatalog(t.Context(), "remote", false, m.cfg.Agents, false)
	if err != nil || len(gotB) != 1 || gotB[0].GetId() != "model-B" {
		t.Fatalf("localAgentCatalog(B) = (%v, %v), want [model-B]", gotB, err)
	}

	// 4) External disk change -> rebaseFromDisk() (rebaseOnto) must invalidate AgentCatalogs.
	signal.Set(m.settings.AgentCatalogs, map[string][]*protocol.AgentModel{
		"remote": {{Id: "model-B", Name: "Model B"}},
	})
	cfgC := &config.Config{Name: "host", Agents: map[string]agentspec.Agent{"remote": agentAt(epC)}}
	rawC, err := json.MarshalIndent(cfgC, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "config.json"), rawC, 0o600); err != nil {
		t.Fatal(err)
	}
	m.rebaseFromDisk()
	if got := signal.Peek(m.settings.AgentCatalogs)["remote"]; len(got) != 0 {
		t.Fatalf("after rebaseFromDisk to endpoint C, stale models remained: %v", got)
	}

	// 5) revertHostFromDisk (readBase) must also invalidate AgentCatalogs when disk changed.
	signal.Set(m.settings.AgentCatalogs, map[string][]*protocol.AgentModel{
		"remote": {{Id: "model-C", Name: "Model C"}},
	})
	if err := os.WriteFile(filepath.Join(home, "config.json"), rawA, 0o600); err != nil {
		t.Fatal(err)
	}
	m.revertHostFromDisk()
	if got := signal.Peek(m.settings.AgentCatalogs)["remote"]; len(got) != 0 {
		t.Fatalf("after revertHostFromDisk (readBase) back to endpoint A, stale models remained: %v", got)
	}

	// 6) persistIsolateHome double toggle (false -> true -> false): must invalidate
	// BOTH times using dedicated snapshot while leaving formBase untouched!
	signal.Set(m.settings.AgentCatalogs, map[string][]*protocol.AgentModel{
		"remote": {{Id: "model-default-home", Name: "Default Home"}},
	})
	m.persistIsolateHome(true)
	if got := signal.Peek(m.settings.AgentCatalogs)["remote"]; len(got) != 0 {
		t.Fatalf("persistIsolateHome(true) did not clear AgentCatalogs: %v", got)
	}
	if m.settings.base().IsolateHome {
		t.Fatal("persistIsolateHome mutated formBase.Config.IsolateHome")
	}
	signal.Set(m.settings.AgentCatalogs, map[string][]*protocol.AgentModel{
		"remote": {{Id: "model-isolated-home", Name: "Isolated Home"}},
	})
	m.persistIsolateHome(false)
	if got := signal.Peek(m.settings.AgentCatalogs)["remote"]; len(got) != 0 {
		t.Fatalf("second toggle persistIsolateHome(false) did not clear AgentCatalogs: %v", got)
	}

	// 7) Async catalogGen race guard: an in-flight response for endpoint A
	// returning AFTER saving endpoint B must be dropped.
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	prevAsync := setLocalAgentCatalogHook(func(context.Context, string, bool, map[string]agentspec.Agent, bool) ([]*protocol.AgentModel, error) {
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		return []*protocol.AgentModel{{Id: "stale-inflight-A", Name: "Stale A"}}, nil
	})
	t.Cleanup(func() { setLocalAgentCatalogHook(prevAsync) })

	pAsync := ggui.ProbeBuilder(func() ggui.Widget { return widget.EmptyBox() }, ggui.Sz(200, 200))
	defer pAsync.Close()
	pAsync.Setup(func() { setup(m) })
	pAsync.Frame()

	m.loadAgentCatalog("remote", false)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for async catalog fetch to start")
	}

	// Repoint and save to endpoint B while fetch A is in-flight!
	rows = slices.Clone(signal.Peek(m.settings.AgentDraft))
	for i := range rows {
		if !rows[i].IsProfile && rows[i].Agent == "remote" {
			rows[i].ACPEndpoint = epB
		}
	}
	signal.Set(m.settings.AgentDraft, rows)
	m.saveHostMerged()

	// Unblock stale fetch A and pump UI frames.
	close(release)
	time.Sleep(50 * time.Millisecond)
	pAsync.Frame()

	if got := signal.Peek(m.settings.AgentCatalogs)["remote"]; len(got) != 0 {
		t.Fatalf("stale in-flight async response polluted AgentCatalogs after repoint save: %v", got)
	}
}

func TestAgentSyncConflictBannerShownForOfferedAndNotInstalledAgents(t *testing.T) {
	useEnglish(t)
	t.Setenv("MAKO_HOME", t.TempDir())
	off := false
	m := newModel(&config.Config{
		Agents: map[string]agentspec.Agent{
			"offered-bot": {Command: []string{"echo"}},
			"disabled-bot": {
				Enabled:  &off,
				Protocol: agentspec.ProtocolACP,
				ACP:      &agentspec.ACPSettings{Transport: agentspec.ACPTransportHTTP},
			},
		},
	}, "")
	defer m.shutdown()

	for _, tc := range []struct {
		name string
		want string
	}{
		{"offered-bot", "Peer uses pty while this node uses acp; keeping local configuration."},
		{"disabled-bot", "Peer configured this agent as endpoint-only ACP (http), which needs a local endpoint on this node; keeping local configuration."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var draft agentDraft
			for _, r := range signal.Peek(m.settings.AgentDraft) {
				if r.Agent == tc.name && !r.IsProfile {
					draft = r
				}
			}
			p := ggui.ProbeBuilder(func() ggui.Widget {
				return agentWithProfiles(m, draft, nil)
			}, ggui.Sz(800, 700))
			defer p.Close()
			p.Setup(func() {
				setup(m)
				conn := signal.Peek(m.sessions.Conn)
				conn.Self = &protocol.Node{
					Id: "self",
					Agents: []*protocol.AgentInfo{
						{Name: "offered-bot", SyncConflict: "Peer uses pty while this node uses acp; keeping local configuration."},
					},
					AgentSyncConflicts: map[string]string{
						"disabled-bot": "Peer configured this agent as endpoint-only ACP (http), which needs a local endpoint on this node; keeping local configuration.",
					},
				}
				signal.Set(m.sessions.Conn, conn)
			})
			p.Frame()
			shown := p.Semantics().String()
			if !strings.Contains(shown, "Sync conflict — local configuration kept") {
				t.Fatalf("missing sync conflict banner title for %s:\n%s", tc.name, shown)
			}
			if !strings.Contains(shown, tc.want) {
				t.Fatalf("missing sync conflict banner detail %q for %s:\n%s", tc.want, tc.name, shown)
			}
		})
	}
}

func TestAddACPPresetsInSettings(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	t.Setenv("PATH", "")

	cfg := config.Default()
	cfg.Agents = map[string]agentspec.Agent{}
	m := newModel(cfg, "")
	defer m.shutdown()

	p := ggui.ProbeBuilder(func() ggui.Widget {
		return ggui.Provide(ggui.ReducedMotionKey, true, widget.Scroll(agentSettings(m)))
	}, ggui.Sz(1080, 2600))
	defer p.Close()
	p.Frame()

	btn, ok := p.Semantics().Find(ggui.RoleButton, Tf("Add %s preset", "copilot"))
	if !ok {
		t.Fatalf("missing Add copilot preset button:\n%s", p.Semantics().String())
	}
	p.Click(btn.Rect.Center())
	p.Frame()

	// Once added, the preset button disappears and is replaced by Already added.
	if _, stillThere := p.Semantics().Find(ggui.RoleButton, Tf("Add %s preset", "copilot")); stillThere {
		t.Fatal("Add copilot preset button still active after adding preset")
	}
	if _, dupErr := m.addACPPreset("copilot"); dupErr == nil {
		t.Fatal("duplicate addACPPreset(copilot) should fail")
	}

	got, err := applyAgents(signal.Peek(m.settings.AgentDraft))
	if err != nil {
		t.Fatalf("applyAgents: %v", err)
	}
	ag, ok := got["copilot"]
	if !ok {
		t.Fatalf("copilot missing from applied agents: %+v", got)
	}
	if !ag.IsACP() || !slices.Equal(ag.Command, []string{"copilot", "--acp"}) {
		t.Fatalf("unexpected copilot preset spec: %+v", ag)
	}
	wantSandbox := ""
	if runtime.GOOS == "darwin" {
		wantSandbox = agentspec.SandboxWorkspace
	}
	if ag.Sandbox != wantSandbox {
		t.Fatalf("copilot sandbox = %q, want %q", ag.Sandbox, wantSandbox)
	}
}

func TestAgentProfileCompactSettingsLayoutAndTooltips(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	useEnglish(t)

	m := newModel(&config.Config{Agents: map[string]agentspec.Agent{
		"claude": {Profiles: []agentspec.Profile{{Name: "reviewer"}}},
	}}, "")
	var agentRow, profileRow agentDraft
	for _, r := range signal.Peek(m.settings.AgentDraft) {
		if r.Agent == "claude" && !r.IsProfile {
			agentRow = r
		}
		if r.Agent == "claude" && r.IsProfile {
			profileRow = r
		}
	}

	t.Run("protocol and sandbox show descriptions only on hover", func(t *testing.T) {
		p := ggui.ProbeBuilder(func() ggui.Widget {
			return widget.Column(
				acpProtocolSection(m, agentRow.ID, agentRow.Agent, ggui.TextStyle{}),
				sandboxSection(m, agentRow.ID, agentRow.Agent, false),
			).Gap(10).Stretch()
		}, ggui.Sz(680, 260))
		defer p.Close()
		p.Frame()

		protoDesc := T("How Mako talks to this agent: interactive terminal (PTY) or structured Agent Client Protocol (ACP) over stdio or an HTTP, WebSocket, or Unix endpoint.")
		sandboxDesc := T("Run sessions in an OS sandbox that lets them write to their project but not to Mako's settings, git hooks, or agent settings, which would run code outside it. The agent keeps its own settings and sign-in for sandboxed sessions. With the SSH agent, sessions can also sign in to SSH hosts and push to git remotes over SSH, where what they run is outside the sandbox. A session keeps the sandbox it started in. macOS only: elsewhere, sandboxed sessions do not start.")
		if _, shown := p.Semantics().Find(ggui.RoleText, protoDesc); shown {
			t.Fatal("protocol description should be hidden until hover")
		}
		if _, shown := p.Semantics().Find(ggui.RoleText, sandboxDesc); shown {
			t.Fatal("sandbox description should be hidden until hover")
		}

		protoLbl, ok := p.Semantics().Find(ggui.RoleText, T("Protocol"))
		if !ok {
			t.Fatalf("missing Protocol label:\n%s", p.Semantics().String())
		}
		p.Move(protoLbl.Rect.Center())
		p.Frame()
		p.Advance(time.Second)
		p.Frame()
		if _, shown := p.Semantics().Find(ggui.RoleText, protoDesc); !shown {
			t.Fatalf("hovering Protocol label did not show tooltip:\n%s", p.Semantics().String())
		}

		sandboxLbl, ok := p.Semantics().Find(ggui.RoleText, T("Workspace sandbox"))
		if !ok {
			t.Fatalf("missing Workspace sandbox label:\n%s", p.Semantics().String())
		}
		p.Move(sandboxLbl.Rect.Center())
		p.Frame()
		p.Advance(time.Second)
		p.Frame()
		if _, shown := p.Semantics().Find(ggui.RoleText, sandboxDesc); !shown {
			t.Fatalf("hovering Workspace sandbox label did not show tooltip:\n%s", p.Semantics().String())
		}
	})

	t.Run("mako tools uses toggle group with hover tooltip", func(t *testing.T) {
		p := ggui.ProbeBuilder(func() ggui.Widget {
			return widget.Column(
				mcpModeSection(m, agentRow.ID, agentRow.Agent, false),
				mcpModeSection(m, profileRow.ID, "claude:reviewer", true),
			).Gap(10).Stretch()
		}, ggui.Sz(680, 220))
		defer p.Close()
		p.Frame()

		if _, isSelect := p.Semantics().Find(ggui.RoleSelect, Tf("%s MCP mode", "claude")); isSelect {
			t.Fatal("Mako tools must use ToggleGroup, not Select")
		}
		makoLbl, ok := p.Semantics().Find(ggui.RoleText, T("Mako tools"))
		if !ok {
			t.Fatalf("missing Mako tools label:\n%s", p.Semantics().String())
		}
		makoHint := T("Choose how Mako provides its built-in MCP tools to this agent's sessions. Global follows the global setting; Tools exposes discrete MCP tools; Hybrid exposes both tools and Code Mode; Code exposes only Code Mode (search_mako_api + run_mako_script).")
		if _, shown := p.Semantics().Find(ggui.RoleText, makoHint); shown {
			t.Fatal("Mako tools description should be hidden until hover")
		}
		p.Move(makoLbl.Rect.Center())
		p.Frame()
		p.Advance(time.Second)
		p.Frame()
		if _, shown := p.Semantics().Find(ggui.RoleText, makoHint); !shown {
			t.Fatalf("hovering Mako tools label did not show tooltip:\n%s", p.Semantics().String())
		}

		codeBtn, ok := p.Semantics().Find(ggui.RoleRadio, T("Code"))
		if !ok {
			t.Fatalf("missing Code radio toggle:\n%s", p.Semantics().String())
		}
		p.Click(codeBtn.Rect.Center())
		p.Frame()
		if got := m.agentRow(agentRow.ID).MCPMode; got != agentspec.MCPModeCode {
			t.Fatalf("agent MCPMode after clicking Code = %q, want %q", got, agentspec.MCPModeCode)
		}

		if _, ok := p.Semantics().Find(ggui.RoleRadio, Tf("As %s · %s", "claude", T("Code"))); !ok {
			t.Fatalf("profile Mako tools missing the radio that follows the agent toggle:\n%s", p.Semantics().String())
		}
	})

	t.Run("execution switches share a single horizontal row", func(t *testing.T) {
		p := ggui.ProbeBuilder(func() ggui.Widget {
			return executionSwitches(m, agentRow.ID, agentRow.Agent, false)
		}, ggui.Sz(680, 120))
		defer p.Close()
		p.Frame()

		agentSw, ok := p.Find(Tf("%s allow agent spawning", "claude"))
		if !ok {
			t.Fatalf("missing agent execution switch:\n%s", p.Semantics().String())
		}
		metaSw, ok := p.Find(Tf("%s allow meta prompts", "claude"))
		if !ok {
			t.Fatalf("missing meta prompt execution switch:\n%s", p.Semantics().String())
		}
		if dy := agentSw.Center().Y - metaSw.Center().Y; dy < -2 || dy > 2 {
			t.Fatalf("execution switches are not on one row: agentY=%.1f metaY=%.1f", agentSw.Center().Y, metaSw.Center().Y)
		}
		if agentSw.Center().X >= metaSw.Center().X {
			t.Fatalf("expected agent switch left of meta switch: agentX=%.1f metaX=%.1f", agentSw.Center().X, metaSw.Center().X)
		}
		agentDesc := T("Let AI models discover and spawn this agent's default configuration via MCP.")
		agentLbl, ok := p.Semantics().Find(ggui.RoleText, T("Agents / Models"))
		if !ok {
			t.Fatalf("missing Agents / Models label:\n%s", p.Semantics().String())
		}
		p.Move(agentLbl.Rect.Center())
		p.Frame()
		p.Advance(time.Second)
		p.Frame()
		if _, shown := p.Semantics().Find(ggui.RoleText, agentDesc); !shown {
			t.Fatalf("hovering Agents / Models label did not show tooltip:\n%s", p.Semantics().String())
		}
	})
}

// A profile says which of its settings are its own and how it goes in the
// others, and following its agent in everything gives up its own but for
// its name and description.
func TestProfileSaysWhatItInherits(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(&config.Config{Agents: map[string]agentspec.Agent{"claude": {
		Sandbox: agentspec.SandboxWorkspace,
		Profiles: []agentspec.Profile{{Name: "fast", Description: "Small edits.", Permission: "plan",
			Env: map[string]string{"A": "b"}, ContextServers: &[]string{"mako"}, AllowAgent: new(false)}},
	}}}, "")
	defer m.shutdown()
	i := slices.IndexFunc(signal.Peek(m.settings.AgentDraft), func(r agentDraft) bool { return r.target() == "claude:fast" })
	profile := signal.Peek(m.settings.AgentDraft)[i]
	p := ggui.ProbeBuilder(func() ggui.Widget {
		return widget.Scroll(newAgentPage(m).profileCard(profile, true))
	}, ggui.Sz(800, 1600))
	defer p.Close()
	p.Frame()

	shown := p.Semantics().String()
	for _, want := range []string{
		Tf("Set here: %s. The rest follows %s.", strings.Join([]string{T("Permission"), T("Agents / Models"), T("MCP servers"), T("Environment")}, ", "), "claude"),
		Tf("As %s · %s", "claude", T("Workspace")),
	} {
		if !strings.Contains(shown, want) {
			t.Fatalf("missing %q:\n%s", want, shown)
		}
	}
	p.Tap(Tf("Follow %s in everything", "claude"))
	p.Frame()
	if shown := p.Semantics().String(); !strings.Contains(shown, Tf("Follows %s in everything.", "claude")) {
		t.Fatalf("it does not say it follows claude:\n%s", shown)
	}
	after, err := applyAgents(signal.Peek(m.settings.AgentDraft))
	if err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(after["claude"].Profiles[0])
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"name":"fast","description":"Small edits."}`; string(got) != want {
		t.Fatalf("after following claude: %s", got)
	}
}
