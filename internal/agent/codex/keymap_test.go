package codex

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ironpark/mako/internal/agent"
)

func setupCodexKeymapEnv(t *testing.T, userTOML, projectTOML string) (map[string]string, string) {
	t.Helper()
	home := t.TempDir()
	codexHome := filepath.Join(home, ".codex")
	project := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CODEX_HOME", codexHome)
	if err := os.MkdirAll(codexHome, 0o755); err != nil {
		t.Fatal(err)
	}
	if userTOML != "" {
		if err := os.WriteFile(filepath.Join(codexHome, "config.toml"), []byte(userTOML), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if projectTOML != "" {
		projCodex := filepath.Join(project, ".codex")
		if err := os.MkdirAll(projCodex, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(projCodex, "config.toml"), []byte(projectTOML), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	env := map[string]string{
		"HOME":       home,
		"CODEX_HOME": codexHome,
	}
	return env, project
}

func TestCodexKeymapDefaultsUserAndProjectOverrides(t *testing.T) {
	a := New()
	env0, proj0 := setupCodexKeymapEnv(t, "", "")
	kc0 := agent.KeymapContext{Env: env0, Project: proj0}

	if got := a.ModeKeyFor(kc0); string(got) != "\x1b[Z" {
		t.Fatalf("default ModeKeyFor = %q, want \\x1b[Z", got)
	}
	if q, err := a.SubmitKeys(agent.SubmitQueue, kc0); err != nil || string(q) != "\t" {
		t.Fatalf("default SubmitQueue = (%q, %v), want \\t", q, err)
	}
	if s, err := a.SubmitKeys(agent.SubmitSteer, kc0); err != nil || string(s) != "\r" {
		t.Fatalf("default SubmitSteer = (%q, %v), want \\r", s, err)
	}
	if got := a.InterruptFor(kc0); string(got) != "\x1b" {
		t.Fatalf("default InterruptFor = %q, want \\x1b", got)
	}

	// User config sets shortcuts, project .codex/config.toml overrides queue/steer
	// and unbinds cycle_mode.
	userTOML := `
[tui.keymap]
cycle_mode = "Alt+M"
queue = "Ctrl+Q"
interrupt = "Ctrl+G"
subagent_prev = "Ctrl+H"

[tui.keymap.transcript]
toggle_transcript = "Ctrl+O"
transcript_exit = "x"
`
	projectTOML := `
[tui.keymap]
cycle_mode = "none"

[tui.keymap.composer]
"ctrl+x enter" = "queue"
steer = ["Ctrl+S"]
rewind = []
`
	env, proj := setupCodexKeymapEnv(t, userTOML, projectTOML)
	kc := agent.KeymapContext{Env: env, Project: proj}

	if got := a.ModeKeyFor(kc); got != nil {
		t.Fatalf("project-unbound ModeKeyFor = %q, want nil", got)
	}
	if cmd := a.ModeFallbackCommand("plan", kc); cmd != "/plan" {
		t.Fatalf("ModeFallbackCommand(plan) = %q, want /plan", cmd)
	}
	if q, err := a.SubmitKeys(agent.SubmitQueue, kc); err != nil || string(q) != "\x18\r" {
		t.Fatalf("project-overridden SubmitQueue = (%q, %v), want \\x18\\r", q, err)
	}
	if s, err := a.SubmitKeys(agent.SubmitSteer, kc); err != nil || string(s) != "\x13" {
		t.Fatalf("project-overridden SubmitSteer = (%q, %v), want \\x13", s, err)
	}
	if got := a.InterruptFor(kc); string(got) != "\x07" {
		t.Fatalf("user-overridden InterruptFor = %q, want \\x07 (Ctrl+G)", got)
	}

	// RecallFor uses remapped subagent_prev (Ctrl+H = 0x08), transcript_exit ("x"), and interrupt (Ctrl+G).
	subScreen := "  >_ OpenAI Codex\n\n› Viewing sub-agent — direct input is disabled\n\n  ← for agents"
	if got := a.RecallFor(subScreen, kc); string(got) != "\x08" {
		t.Fatalf("RecallFor(sub_agent) = %q, want \\x08 (Ctrl+H)", got)
	}
	trScreen := "  ↑/↓ to scroll   pgup/pgdn to page   home/end to jump\n  q to quit   esc to edit prev"
	if got := a.RecallFor(trScreen, kc); string(got) != "x" {
		t.Fatalf("RecallFor(transcript) = %q, want 'x'", got)
	}
	sideScreen := "╭─────────────────────╮\n│ Side conversation   │\n│ Answer here         │\n│ Esc to close        │\n╰─────────────────────╯"
	if got := a.SideQuestionDismissFor(sideScreen, kc); string(got) != "\x07" {
		t.Fatalf("SideQuestionDismissFor = %q, want \\x07 (Ctrl+G)", got)
	}

	// TUIActions omits unbound rewind, exposes remapped Ctrl+O transcript and /agents background command.
	acts := map[string]agent.TUIAction{}
	for _, act := range a.TUIActions(kc) {
		acts[act.ID] = act
	}
	if _, hasRewind := acts[agent.TUIActionRewind]; hasRewind {
		t.Fatalf("expected unbound rewind to be omitted from Codex TUIActions: %+v", acts)
	}
	if tr := acts[agent.TUIActionToggleTranscript]; !slices.Equal(tr.Keys, []string{"Ctrl+o"}) {
		t.Fatalf("toggle_transcript TUIAction = %+v, want [Ctrl+o]", tr)
	}
	if bg := acts[agent.TUIActionBackgroundTasks]; bg.Command != "/agents" {
		t.Fatalf("background_tasks TUIAction = %+v, want command=/agents", bg)
	}
}

func TestCodexTUIModesAndScreenMode(t *testing.T) {
	a := New()
	if !slices.Equal(a.Modes(), []string{"default", "plan"}) {
		t.Fatalf("Modes() = %v, want [default plan]", a.Modes())
	}

	cases := []struct {
		name, screen, want string
	}{
		{
			"default prompt",
			"• Done\n\n› Ask Codex to do anything\n\n  GPT-6-Luna medium · ~/repo\n  ? for shortcuts",
			"default",
		},
		{
			"plan mode footer",
			"• Planning\n\n› Ask Codex to do anything\n\n  ⏸ plan mode on · GPT-6-Luna medium · ~/repo",
			"plan",
		},
		{
			"plan badge",
			"• Planning\n\n› \n\n  ? for shortcuts   plan · GPT-6-Luna high",
			"plan",
		},
		{
			"read-only footer",
			"• Ready\n\n› \n\n  [read-only] · GPT-6-Luna medium",
			"readOnly",
		},
		{
			"subagent view suppresses mode",
			"• Working\n\n› Viewing sub-agent — direct input is disabled\n\n  plan · GPT-6-Luna",
			"",
		},
		{
			"question dialog suppresses mode",
			codexQuestion,
			"",
		},
	}
	for _, tc := range cases {
		if got := a.ScreenMode(tc.screen); got != tc.want {
			t.Errorf("%s: ScreenMode = %q, want %q", tc.name, got, tc.want)
		}
	}
}
