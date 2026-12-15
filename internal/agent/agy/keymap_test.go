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

	if got := a.ModeKeyFor(kc0); string(got) != "\x1b[Z" {
		t.Fatalf("default ModeKeyFor = %q, want \\x1b[Z", got)
	}
	if got := a.InterruptFor(kc0); string(got) != "\x1b" {
		t.Fatalf("default InterruptFor = %q, want \\x1b", got)
	}
	if got := a.ApproveSubagentKeysFor(kc0); string(got) != "\x0b" {
		t.Fatalf("default ApproveSubagentKeysFor = %q, want \\x0b (Ctrl+K)", got)
	}

	// Custom keybindings.json with [] unbinds and chord remaps.
	env := writeAgyKeybindings(t, `{
  "cycle_mode": [],
  "cancel": ["Ctrl+G"],
  "expand_tool_output": ["Ctrl+X t"],
  "artifact_review": [],
  "approve_subagent": ["alt+a"]
}`)
	kc := agent.KeymapContext{Env: env}

	if got := a.ModeKeyFor(kc); got != nil {
		t.Fatalf("[]-unbound ModeKeyFor = %q, want nil", got)
	}
	if cmd := a.ModeFallbackCommand("plan", kc); cmd != "/plan" {
		t.Fatalf("ModeFallbackCommand(plan) = %q, want /plan", cmd)
	}
	if got := a.InterruptFor(kc); string(got) != "\x07" {
		t.Fatalf("remapped InterruptFor = %q, want \\x07 (Ctrl+G)", got)
	}
	if got := a.ApproveSubagentKeysFor(kc); string(got) != "\x1ba" {
		t.Fatalf("remapped ApproveSubagentKeysFor = %q, want \\x1ba (Alt+A)", got)
	}

	btwScreen := "╭────────────────────╮\n│ /btw quick check   │\n│ Done.              │\n│ Esc to dismiss     │\n╰────────────────────╯\n────────────────────\n> \n────────────────────\n? for shortcuts   Gemini 4 Neon · high"
	if got := a.SideQuestionDismissFor(btwScreen, kc); string(got) != "\x07" {
		t.Fatalf("SideQuestionDismissFor = %q, want \\x07 (Ctrl+G)", got)
	}
	if got := a.RecallFor(btwScreen, kc); string(got) != "\x07" {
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
