package agy

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ironpark/mako/internal/agent"
)

func writeAgyKeybindings(t *testing.T, body string) map[string]string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	dir := filepath.Join(home, ".gemini", "antigravity-cli")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if body != "" {
		if err := os.WriteFile(filepath.Join(dir, "keybindings.json"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return map[string]string{"HOME": home}
}

func TestAgyKeymapOverridesEmptyArrayUnbindsAndTUIActions(t *testing.T) {
	a := New()
	env0 := writeAgyKeybindings(t, "")
	kc0 := agent.KeymapContext{Env: env0}

	if got := agent.ModeKeyFor(a, kc0); string(got) != "\x1b[Z" {
		t.Fatalf("default ModeKeyFor = %q, want \\x1b[Z", got)
	}
	if got := agent.InterruptFor(a, kc0); string(got) != "\x1b" {
		t.Fatalf("default InterruptFor = %q, want \\x1b", got)
	}

	// Custom keybindings.json with [] unbinds, chord remaps, non-CLI namespace isolation,
	// and invalid chord array preservation.
	env := writeAgyKeybindings(t, `{
  "cli.cycle_mode": [],
  "cli.escape": ["Ctrl+G"],
  "confirm.no": ["Escape"],
  "swarm.cancel": ["q"],
  "expand_tool_output": ["Ctrl+X t"],
  "view.review_artifact": []
}`)
	kc := agent.KeymapContext{Env: env}

	if got := agent.ModeKeyFor(a, kc); got != nil {
		t.Fatalf("[]-unbound ModeKeyFor = %q, want nil", got)
	}
	if cmd := a.ModeFallbackCommand("plan", kc); cmd != "/plan" {
		t.Fatalf("ModeFallbackCommand(plan) = %q, want /plan", cmd)
	}
	if got := agent.InterruptFor(a, kc); string(got) != "\x07" {
		t.Fatalf("remapped InterruptFor = %q, want \\x07 (Ctrl+G)", got)
	}

	btwScreen := "╭────────────────────╮\n│ /btw quick check   │\n│ Done.              │\n│ Esc to dismiss     │\n╰────────────────────╯\n────────────────────\n> \n────────────────────\n? for shortcuts   Gemini 4 Neon · high"
	if got := agent.SideQuestionDismissFor(a, btwScreen, kc); string(got) != "\x07" {
		t.Fatalf("SideQuestionDismissFor = %q, want \\x07 (Ctrl+G)", got)
	}
	if got := agent.RecallFor(a, btwScreen, kc); string(got) != "\x07" {
		t.Fatalf("RecallFor = %q, want \\x07 (Ctrl+G)", got)
	}

	acts := map[string]agent.TUIAction{}
	for _, act := range a.TUIActions(kc) {
		acts[act.ID] = act
	}
	if tr := acts[agent.TUIActionToggleTranscript]; !slices.Equal(tr.Keys, []string{"Ctrl+x", "t"}) {
		t.Fatalf("toggle_transcript TUIAction = %+v, want [Ctrl+x t]", tr)
	}
	if ar := acts[agent.TUIActionArtifactReview]; len(ar.Keys) != 0 || ar.Command != "/artifact" {
		t.Fatalf("artifact_review TUIAction when []-unbound = %+v, want keys=[] command=/artifact", ar)
	}

	// Direct-SSH Remote=true and Env=nil return built-in defaults.
	remoteKC := agent.KeymapContext{Env: env, Remote: true}
	if got := agent.InterruptFor(a, remoteKC); string(got) != "\x1b" {
		t.Fatalf("Remote InterruptFor = %q, want default \\x1b", got)
	}
	if got := a.Recall(btwScreen); string(got) != "\x1b" {
		t.Fatalf("ambient-isolated Recall = %q, want default \\x1b", got)
	}

	// Non-empty array of invalid keys ["bad_key"] preserves default instead of unbinding,
	// and confirm.no=["Escape"] does not clobber cli.escape=["Escape"].
	envInvalid := writeAgyKeybindings(t, `{
  "cli.cycle_mode": ["not_a_key"],
  "confirm.no": ["Escape"]
}`)
	kcInvalid := agent.KeymapContext{Env: envInvalid}
	if got := agent.ModeKeyFor(a, kcInvalid); string(got) != "\x1b[Z" {
		t.Fatalf("ModeKeyFor after invalid array = %q, want preserved \\x1b[Z", got)
	}
	if got := agent.InterruptFor(a, kcInvalid); string(got) != "\x1b" {
		t.Fatalf("InterruptFor after confirm.no=[Escape] = %q, want untouched \\x1b", got)
	}
}

func TestAgyCommandsIncludesKeybindingsAndIsolatesHome(t *testing.T) {
	ambientHome := t.TempDir()
	t.Setenv("HOME", ambientHome)
	ambientSkill := filepath.Join(ambientHome, ".gemini", "config", "skills", "leaked-ambient", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(ambientSkill), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ambientSkill, []byte("---\nname: leaked-ambient\ndescription: must not leak\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	isolatedHome := t.TempDir()
	isoSkill := filepath.Join(isolatedHome, ".gemini", "config", "skills", "custom-skill", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(isoSkill), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(isoSkill, []byte("---\nname: custom-skill\ndescription: isolated skill\n---\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	project := t.TempDir()
	cmds := New().Commands(project, map[string]string{"HOME": isolatedHome})
	byName := map[string]agent.Command{}
	for _, c := range cmds {
		byName[c.Name] = c
	}

	if kb, ok := byName["keybindings"]; !ok || kb.Description == "" {
		t.Fatalf("agy Commands missing /keybindings builtin: %+v", byName)
	}
	if _, ok := byName["artifact"]; !ok {
		t.Fatalf("agy Commands missing /artifact builtin: %+v", byName)
	}
	if _, ok := byName["custom-skill"]; !ok {
		t.Fatalf("agy Commands missing isolated user skill: %+v", byName)
	}
	if _, leaked := byName["leaked-ambient"]; leaked {
		t.Fatal("agy Commands leaked skill from ambient HOME instead of explicit env map")
	}
}

func FuzzAgyKeymap(f *testing.F) {
	seeds := [][]byte{
		[]byte(`{}`),
		[]byte(`{"cli.cycle_mode":[],"cli.escape":["Ctrl+G"],"confirm.no":["Escape"]}`),
		[]byte(`{"view.review_artifact":null,"expand_tool_output":["bad_key"]}`),
		[]byte(`{"cli.cancel":"Escape q"}`),
	}
	for _, s := range seeds {
		f.Add(s)
	}
	var kc agent.KeymapContext
	f.Fuzz(func(t *testing.T, data []byte) {
		km, ok := parseAgyKeymapBytes(data)
		if !ok || km == nil {
			t.Fatalf("parseAgyKeymapBytes returned (%v, %v), want non-nil", km, ok)
		}
		for _, act := range []string{agyActCycleMode, agyActCancel, agyActExpandToolOutput, agyActArtifactReview} {
			_, _, _ = km.encodeActionSteps(kc, act)
		}
	})
}
