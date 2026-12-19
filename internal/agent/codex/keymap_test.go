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

	if got := agent.ModeKeyFor(a, kc0); string(got) != "\x1b[Z" {
		t.Fatalf("default ModeKeyFor = %q, want \\x1b[Z", got)
	}
	if q, err := agent.SubmitKeys(a, agent.SubmitQueue, kc0); err != nil || string(q) != "\t" {
		t.Fatalf("default SubmitQueue = (%q, %v), want \\t", q, err)
	}
	if s, err := agent.SubmitKeys(a, agent.SubmitSteer, kc0); err != nil || string(s) != "\r" {
		t.Fatalf("default SubmitSteer = (%q, %v), want \\r", s, err)
	}
	if got := agent.InterruptFor(a, kc0); string(got) != "\x1b" {
		t.Fatalf("default InterruptFor = %q, want \\x1b", got)
	}

	// Real Codex 0.174.0 [tui.keymap.{global,chat,composer,pager}] schema:
	// user config customizes shortcuts, project .codex/config.toml overrides
	// composer.queue/composer.submit and unbinds chat.next_permission_mode & chat.prompt_stack_back.
	userTOML := `
[tui.keymap.chat]
next_permission_mode = "Alt+M"
interrupt_turn = "Ctrl+G"

[tui.keymap.global]
open_transcript = "Ctrl+O"
open_agents = "Ctrl+B"
focus_pane_left = "Ctrl+H"

[tui.keymap.pager]
close_transcript = "x"

[tui.keymap.composer]
queue = "Ctrl+Q"
`
	projectTOML := `
[tui.keymap.chat]
next_permission_mode = "none"
prompt_stack_back = []

[tui.keymap.composer]
queue = "Ctrl+X Enter"
submit = ["Ctrl+S"]
`
	env, proj := setupCodexKeymapEnv(t, userTOML, projectTOML)
	kc := agent.KeymapContext{Env: env, Project: proj}

	if got := agent.ModeKeyFor(a, kc); got != nil {
		t.Fatalf("project-unbound ModeKeyFor = %q, want nil", got)
	}
	if cmd := a.ModeFallbackCommand("plan", kc); cmd != "/plan" {
		t.Fatalf("ModeFallbackCommand(plan) = %q, want /plan", cmd)
	}
	if q, err := agent.SubmitKeys(a, agent.SubmitQueue, kc); err != nil || string(q) != "\x18\r" {
		t.Fatalf("project-overridden SubmitQueue = (%q, %v), want \\x18\\r", q, err)
	}
	if s, err := agent.SubmitKeys(a, agent.SubmitSteer, kc); err != nil || string(s) != "\x13" {
		t.Fatalf("project-overridden SubmitSteer = (%q, %v), want \\x13", s, err)
	}
	if got := agent.InterruptFor(a, kc); string(got) != "\x07" {
		t.Fatalf("user-overridden InterruptFor = %q, want \\x07 (Ctrl+G)", got)
	}

	// RecallFor uses remapped focus_pane_left (Ctrl+H = 0x08), pager.close_transcript ("x"), and chat.interrupt_turn (Ctrl+G).
	subScreen := "  >_ OpenAI Codex\n\n› Viewing sub-agent — direct input is disabled\n\n  ← for agents"
	if got := agent.RecallFor(a, subScreen, kc); string(got) != "\x08" {
		t.Fatalf("RecallFor(sub_agent) = %q, want \\x08 (Ctrl+H)", got)
	}
	trScreen := "  ↑/↓ to scroll   pgup/pgdn to page   home/end to jump\n  q to quit   esc to edit prev"
	if got := agent.RecallFor(a, trScreen, kc); string(got) != "x" {
		t.Fatalf("RecallFor(transcript) = %q, want 'x'", got)
	}
	sideScreen := "╭─────────────────────╮\n│ Side conversation   │\n│ Answer here         │\n│ Esc to close        │\n╰─────────────────────╯"
	if got := agent.SideQuestionDismissFor(a, sideScreen, kc); string(got) != "\x07" {
		t.Fatalf("SideQuestionDismissFor = %q, want \\x07 (Ctrl+G)", got)
	}

	// TUIActions omits unbound rewind, exposes remapped Ctrl+O open_transcript and Ctrl+B open_agents + /agents fallback.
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
	if bg := acts[agent.TUIActionBackgroundTasks]; !slices.Equal(bg.Keys, []string{"Ctrl+b"}) || bg.Command != "/agents" {
		t.Fatalf("background_tasks TUIAction = %+v, want keys=[Ctrl+b] command=/agents", bg)
	}

	// Direct-SSH Remote=true and ambient-isolated Recall() ignore local TOML files.
	remoteKC := agent.KeymapContext{Env: env, Project: proj, Remote: true}
	if got := agent.InterruptFor(a, remoteKC); string(got) != "\x1b" {
		t.Fatalf("Remote InterruptFor = %q, want default \\x1b", got)
	}
	if got := agent.ModeKeyFor(a, remoteKC); string(got) != "\x1b[Z" {
		t.Fatalf("Remote ModeKeyFor = %q, want default \\x1b[Z", got)
	}
	if got := a.Recall(sideScreen); string(got) != "\x1b" {
		t.Fatalf("ambient-isolated Recall(sideScreen) = %q, want default \\x1b", got)
	}
}

func TestCodexKeymapContextIsolationAndInvalidValuePreservation(t *testing.T) {
	a := New()
	// Setting Escape/close/cancel in pager, transcript, or approval contexts must NEVER
	// clobber chat.interrupt_turn; invalid arrays ["bad_key"] and boolean true must
	// preserve built-in defaults instead of unbinding.
	userTOML := `
[tui.keymap.pager]
close_transcript = "Escape"
close = "q"

[tui.keymap.transcript]
transcript_exit = "Escape"
close = "q"

[tui.keymap.approval]
cancel = "Escape"
decline = "n"

[tui.keymap.chat]
next_permission_mode = ["not_a_real_key"]
"shift+tab" = true

[tui.keymap.composer]
queue = ["bogus_chord"]
`
	env, proj := setupCodexKeymapEnv(t, userTOML, "")
	kc := agent.KeymapContext{Env: env, Project: proj}

	if got := agent.InterruptFor(a, kc); string(got) != "\x1b" {
		t.Fatalf("InterruptFor after pager/approval Escape bindings = %q, want untouched \\x1b", got)
	}
	if got := agent.ModeKeyFor(a, kc); string(got) != "\x1b[Z" {
		t.Fatalf("ModeKeyFor after invalid array and bool true = %q, want preserved \\x1b[Z", got)
	}
	if q, err := agent.SubmitKeys(a, agent.SubmitQueue, kc); err != nil || string(q) != "\t" {
		t.Fatalf("SubmitQueue after invalid array = (%q, %v), want preserved \\t", q, err)
	}
	trScreen := "  ↑/↓ to scroll   pgup/pgdn to page   home/end to jump\n  q to quit   esc to edit prev"
	if got := agent.RecallFor(a, trScreen, kc); string(got) != "\x1b" {
		t.Fatalf("RecallFor(transcript) with pager.close_transcript=Escape = %q, want \\x1b", got)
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
			"--sandbox read-only footer maps to default collaboration mode",
			"• Ready\n\n› \n\n  [read-only] · GPT-6-Luna medium",
			"default",
		},
		{
			"--full-auto / danger-full-access footer maps to default collaboration mode",
			"• Ready\n\n› \n\n  full access · auto-edit · GPT-6-Luna medium",
			"default",
		},
		{
			"plan mode under --sandbox read-only reports plan",
			"• Planning\n\n› \n\n  ⏸ plan mode on · [read-only] · GPT-6-Luna medium",
			"plan",
		},
		{
			"assistant reply and single-line draft mentioning plan mode do not false-positive",
			"• Assistant: plan mode on and [plan] and mode: plan are explained here\n\n› please turn off plan mode on this repo\n\n  [read-only] · GPT-6-Luna medium\n  ? for shortcuts",
			"default",
		},
		{
			"multi-paragraph borderless draft mentioning plan mode does not false-positive",
			"• Ready\n\n› first paragraph of draft\n\nplan mode on in second paragraph\n\n  GPT-6-Luna medium · ~/repo\n  ? for shortcuts",
			"default",
		},
		{
			"framed composer draft mentioning plan mode does not false-positive",
			"• Ready\n────────────────────────────────────────\n› plan mode on inside composer\n────────────────────────────────────────\n  full access · GPT-6-Luna medium",
			"default",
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

func FuzzCodexKeymap(f *testing.F) {
	seeds := [][]byte{
		[]byte(""),
		[]byte("[tui.keymap.chat]\ninterrupt_turn = \"Ctrl+G\"\nnext_permission_mode = \"Alt+M\"\n"),
		[]byte("[tui.keymap.pager]\nclose_transcript = \"Escape\"\nclose = \"q\"\n"),
		[]byte("[tui.keymap.composer]\nqueue = [\"Ctrl+X Enter\", \"bad\"]\nsubmit = false\n"),
		[]byte("[tui.keymap]\n\"shift+tab\" = true\n\"escape\" = \"none\"\n"),
	}
	for _, s := range seeds {
		f.Add(s)
	}
	var kc agent.KeymapContext
	f.Fuzz(func(t *testing.T, data []byte) {
		raw, ok := parseCodexKeymapTOML(data)
		if !ok {
			return
		}
		km := defaultCodexKeymapValue().clone()
		km.applyKeymapTable(raw)
		for _, act := range []string{
			codexActInterrupt,
			codexActCycleMode,
			codexActQueue,
			codexActSteer,
			codexActRewind,
			codexActToggleTranscript,
			codexActTranscriptExit,
			codexActBackgroundTasks,
			codexActSubagentPrev,
		} {
			_, _, _ = km.encodeActionSteps(kc, act, true)
		}
	})
}
