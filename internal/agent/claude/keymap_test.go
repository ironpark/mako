package claude

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ironpark/mako/internal/agent"
)

func writeClaudeKeybindings(t *testing.T, body string) map[string]string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfgDir := filepath.Join(home, ".claude")
	t.Setenv("CLAUDE_CONFIG_DIR", cfgDir)
	if err := os.MkdirAll(cfgDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if body != "" {
		if err := os.WriteFile(filepath.Join(cfgDir, "keybindings.json"), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return map[string]string{
		"HOME":              home,
		"CLAUDE_CONFIG_DIR": cfgDir,
	}
}

func TestClaudeKeymapDefaultsAndTerminalModeFallback(t *testing.T) {
	env := writeClaudeKeybindings(t, "")
	a := New()
	legacyKC := agent.KeymapContext{Env: env}

	if got := a.ModeKeyFor(legacyKC); string(got) != "\x1b[Z" {
		t.Fatalf("default ModeKeyFor = %q, want \\x1b[Z", got)
	}
	if got := a.InterruptFor(legacyKC); string(got) != "\x1b" {
		t.Fatalf("default InterruptFor = %q, want \\x1b", got)
	}

	// Queue defaults to multi-chord Ctrl+X Enter (\x18\r).
	queueBytes, err := a.SubmitKeys(agent.SubmitQueue, legacyKC)
	if err != nil || string(queueBytes) != "\x18\r" {
		t.Fatalf("default SubmitQueue = (%q, %v), want \\x18\\r", queueBytes, err)
	}

	// In legacy terminal mode (even when gostty collapses Ctrl+Enter to plain \r),
	// SubmitSteer skips collapsed modified-Enter and picks Ctrl+X Ctrl+S (\x18\x13).
	collapsedLegacyKC := agent.KeymapContext{
		Env: env,
		Encode: func(names []string) ([]byte, error) {
			if slices.Equal(names, []string{"Ctrl+Enter"}) {
				return []byte("\r"), nil
			}
			return agent.LegacyEncodeTokens(names)
		},
	}
	steerLegacy, err := a.SubmitKeys(agent.SubmitSteer, collapsedLegacyKC)
	if err != nil || string(steerLegacy) != "\x18\x13" {
		t.Fatalf("legacy SubmitSteer = (%q, %v), want \\x18\\x13", steerLegacy, err)
	}

	// In Kitty keyboard mode, SubmitSteer uses primary Ctrl+Enter (\x1b[13;5u).
	kittyKC := agent.KeymapContext{
		Env: env,
		Encode: func(names []string) ([]byte, error) {
			if slices.Equal(names, []string{"Ctrl+Enter"}) {
				return []byte("\x1b[13;5u"), nil
			}
			return agent.LegacyEncodeTokens(names)
		},
	}
	steerKitty, err := a.SubmitKeys(agent.SubmitSteer, kittyKC)
	if err != nil || string(steerKitty) != "\x1b[13;5u" {
		t.Fatalf("kitty SubmitSteer = (%q, %v), want \\x1b[13;5u", steerKitty, err)
	}
}

func TestClaudeKeymapOverridesNullUnbindsAndTUIActions(t *testing.T) {
	env := writeClaudeKeybindings(t, `{
  "bindings": [
    {
      "context": "chat",
      "bindings": {
        "shift+tab": null,
        "escape": null,
        "escape escape": null,
        "ctrl+x enter": null,
        "ctrl+k q": "chat:queueSubmit",
        "ctrl+k s": "chat:sendNow"
      }
    },
    {
      "context": "global",
      "bindings": {
        "ctrl+o": null,
        "ctrl+t": "app:toggleTranscript",
        "ctrl+b": "app:interrupt",
        "alt+b": "app:background"
      }
    },
    {
      "context": "confirmation",
      "bindings": {
        "escape": null,
        "ctrl+g": "confirmation:cancel"
      }
    }
  ]
}`)
	a := New()
	kc := agent.KeymapContext{Env: env}

	// Unbound shift+tab returns nil and exposes /plan fallback command.
	if got := a.ModeKeyFor(kc); got != nil {
		t.Fatalf("unbound ModeKeyFor = %q, want nil", got)
	}
	if cmd := a.ModeFallbackCommand("plan", kc); cmd != "/plan" {
		t.Fatalf("ModeFallbackCommand(plan) = %q, want /plan", cmd)
	}
	if cmd := a.ModeFallbackCommand("acceptEdits", kc); cmd != "" {
		t.Fatalf("ModeFallbackCommand(acceptEdits) = %q, want empty", cmd)
	}

	// Unbound chat:cancel (escape) falls back to customized app:interrupt (ctrl+b = 0x02).
	if got := a.InterruptFor(kc); !bytes.Equal(got, []byte{0x02}) {
		t.Fatalf("InterruptFor fallback = %q, want \\x02 (Ctrl+B)", got)
	}

	// Custom multi-chord queue (Ctrl+K q) and steer (Ctrl+K s).
	qBytes, err := a.SubmitKeys(agent.SubmitQueue, kc)
	if err != nil || string(qBytes) != "\x0bq" {
		t.Fatalf("custom SubmitQueue = (%q, %v), want \\x0bq", qBytes, err)
	}
	sBytes, err := a.SubmitKeys(agent.SubmitSteer, kc)
	if err != nil || string(sBytes) != "\x0bs" {
		t.Fatalf("custom SubmitSteer = (%q, %v), want \\x0bs", sBytes, err)
	}

	// RecallFor and SideQuestionDismissFor honor custom transcript and confirmation bindings.
	transcriptScreen := "✻ Crunched for 36s · done 9:39 PM\n\n" + ruleLine + "\n  Showing detailed transcript · ctrl+o to toggle"
	if got := a.RecallFor(transcriptScreen, kc); string(got) != "\x14" {
		t.Fatalf("RecallFor(transcript) = %q, want \\x14 (Ctrl+T)", got)
	}
	btwScreen := "  /btw quick check\n  All good.\n  c to copy · Esc to close"
	if got := a.RecallFor(btwScreen, kc); string(got) != "\x07" {
		t.Fatalf("RecallFor(btw) = %q, want \\x07 (Ctrl+G)", got)
	}
	if got := a.SideQuestionDismissFor(btwScreen, kc); string(got) != "\x07" {
		t.Fatalf("SideQuestionDismissFor(btw) = %q, want \\x07 (Ctrl+G)", got)
	}

	// TUIActions falls back to /rewind command when "escape escape" is unbound,
	// and reflects remapped Ctrl+T and Alt+B.
	actions := map[string]agent.TUIAction{}
	for _, act := range a.TUIActions(kc) {
		actions[act.ID] = act
	}
	if rw := actions[agent.TUIActionRewind]; len(rw.Keys) != 0 || rw.Command != "/rewind" {
		t.Fatalf("rewind TUIAction = %+v, want keys=[] command=/rewind", rw)
	}
	if tr := actions[agent.TUIActionToggleTranscript]; !slices.Equal(tr.Keys, []string{"Ctrl+t"}) {
		t.Fatalf("toggle_transcript TUIAction = %+v, want [Ctrl+t]", tr)
	}
	if bg := actions[agent.TUIActionBackgroundTasks]; !slices.Equal(bg.Keys, []string{"Alt+b"}) {
		t.Fatalf("background_tasks TUIAction = %+v, want [Alt+b]", bg)
	}

	// Unbinding both chat:cancel and app:interrupt returns nil so no stray ESC is sent.
	envAllUnbound := writeClaudeKeybindings(t, `{
  "bindings": [
    {"context": "chat", "bindings": {"escape": null, "ctrl+x enter": null, "ctrl+enter": null, "ctrl+x ctrl+s": null}},
    {"context": "global", "bindings": {"ctrl+c": null}}
  ]
}`)
	kcUnbound := agent.KeymapContext{Env: envAllUnbound}
	if got := a.InterruptFor(kcUnbound); got != nil {
		t.Fatalf("InterruptFor when both unbound = %q, want nil", got)
	}
	if _, err := a.SubmitKeys(agent.SubmitQueue, kcUnbound); err == nil {
		t.Fatal("expected error when chat:queueSubmit is unbound")
	}
	if _, err := a.SubmitKeys(agent.SubmitSteer, kcUnbound); err == nil {
		t.Fatal("expected error when chat:sendNow is unbound")
	}
}
