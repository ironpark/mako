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

	if got := agent.ModeKeyFor(a, legacyKC); string(got) != "\x1b[Z" {
		t.Fatalf("default ModeKeyFor = %q, want \\x1b[Z", got)
	}
	if got := agent.InterruptFor(a, legacyKC); string(got) != "\x1b" {
		t.Fatalf("default InterruptFor = %q, want \\x1b", got)
	}

	// Queue defaults to multi-chord Ctrl+X Enter (\x18\r).
	queueBytes, err := agent.SubmitKeys(a, agent.SubmitQueue, legacyKC)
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
	steerLegacy, err := agent.SubmitKeys(a, agent.SubmitSteer, collapsedLegacyKC)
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
	steerKitty, err := agent.SubmitKeys(a, agent.SubmitSteer, kittyKC)
	if err != nil || string(steerKitty) != "\x1b[13;5u" {
		t.Fatalf("kitty SubmitSteer = (%q, %v), want \\x1b[13;5u", steerKitty, err)
	}
}

func TestClaudeKeymapOverridesNullUnbindsAndTUIActions(t *testing.T) {
	// Uses real Claude Code 2.1.337 action names & contexts:
	// - task:background in Task context
	// - chat:openMessageSelector & chat:killAgents in Chat context
	// - app:toggleTranscript & app:interrupt in Global context
	// - confirm:no in Confirmation context
	env := writeClaudeKeybindings(t, `{
  "bindings": [
    {
      "context": "Chat",
      "bindings": {
        "shift+tab": null,
        "escape": null,
        "escape escape": null,
        "ctrl+x enter": null,
        "Alt+O": null,
        "ctrl+k q": "chat:queueSubmit",
        "ctrl+k s": "chat:sendNow",
        "ctrl+x k": "chat:killAgents"
      }
    },
    {
      "context": "Task",
      "bindings": {
        "ctrl+b": null,
        "alt+b": "task:background"
      }
    },
    {
      "context": "Global",
      "bindings": {
        "ctrl+o": null,
        "ctrl+t": "app:toggleTranscript",
        "ctrl+b": "app:interrupt"
      }
    },
    {
      "context": "Confirmation",
      "bindings": {
        "escape": null,
        "ctrl+g": "confirm:no"
      }
    }
  ]
}`)
	a := New()
	kc := agent.KeymapContext{Env: env}

	// Unbound shift+tab returns nil and exposes /plan fallback command.
	if got := agent.ModeKeyFor(a, kc); got != nil {
		t.Fatalf("unbound ModeKeyFor = %q, want nil", got)
	}
	if cmd := a.ModeFallbackCommand("plan", kc); cmd != "/plan" {
		t.Fatalf("ModeFallbackCommand(plan) = %q, want /plan", cmd)
	}
	if cmd := a.ModeFallbackCommand("acceptEdits", kc); cmd != "" {
		t.Fatalf("ModeFallbackCommand(acceptEdits) = %q, want empty", cmd)
	}

	// Title-Case "Alt+O": null must unbind default "alt+o" (chat:fastMode) without injecting Shift.
	km := loadClaudeKeymap(kc)
	if cands := km.candidates([]string{"chat", "global"}, "chat:fastMode"); len(cands) != 0 {
		t.Fatalf("expected Title-Case Alt+O: null to unbind chat:fastMode, got %v", cands)
	}
	if killCands := km.candidates([]string{"chat"}, "chat:killAgents"); len(killCands) == 0 || !slices.Equal(killCands[0], []string{"Ctrl+x", "k"}) {
		t.Fatalf("chat:killAgents primary candidate = %v, want [Ctrl+x k] first", killCands)
	}

	// Unbound chat:cancel (escape) falls back to customized app:interrupt (ctrl+b = 0x02).
	if got := agent.InterruptFor(a, kc); !bytes.Equal(got, []byte{0x02}) {
		t.Fatalf("InterruptFor fallback = %q, want \\x02 (Ctrl+B)", got)
	}

	// Custom multi-chord queue (Ctrl+K q) and steer (Ctrl+K s).
	qBytes, err := agent.SubmitKeys(a, agent.SubmitQueue, kc)
	if err != nil || string(qBytes) != "\x0bq" {
		t.Fatalf("custom SubmitQueue = (%q, %v), want \\x0bq", qBytes, err)
	}
	sBytes, err := agent.SubmitKeys(a, agent.SubmitSteer, kc)
	if err != nil || string(sBytes) != "\x0bs" {
		t.Fatalf("custom SubmitSteer = (%q, %v), want \\x0bs", sBytes, err)
	}

	// RecallFor and SideQuestionDismissFor honor custom transcript and confirmation bindings.
	transcriptScreen := "✻ Crunched for 36s · done 9:39 PM\n\n" + ruleLine + "\n  Showing detailed transcript · ctrl+o to toggle"
	if got := agent.RecallFor(a, transcriptScreen, kc); string(got) != "\x14" {
		t.Fatalf("RecallFor(transcript) = %q, want \\x14 (Ctrl+T)", got)
	}
	btwScreen := "  /btw quick check\n  All good.\n  c to copy · Esc to close"
	if got := agent.RecallFor(a, btwScreen, kc); string(got) != "\x07" {
		t.Fatalf("RecallFor(btw) = %q, want \\x07 (Ctrl+G)", got)
	}
	if got := agent.SideQuestionDismissFor(a, btwScreen, kc); string(got) != "\x07" {
		t.Fatalf("SideQuestionDismissFor(btw) = %q, want \\x07 (Ctrl+G)", got)
	}

	// TUIActions falls back to /rewind command when "escape escape" is unbound,
	// and reflects remapped Ctrl+T and Task-context Alt+B (task:background).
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

	// Direct-SSH Remote=true and Env=nil must ignore user keybindings and return defaults.
	remoteKC := agent.KeymapContext{Env: env, Remote: true}
	if got := agent.InterruptFor(a, remoteKC); string(got) != "\x1b" {
		t.Fatalf("Remote InterruptFor = %q, want default \\x1b", got)
	}
	if got := a.Recall(btwScreen); string(got) != "\x1b" {
		t.Fatalf("ambient-isolated Recall(btw) = %q, want default \\x1b", got)
	}

	// Unbinding both chat:cancel and app:interrupt returns nil so no stray ESC is sent,
	// while HasOverlayView remains true independent of keybinding unbinds.
	envAllUnbound := writeClaudeKeybindings(t, `{
  "bindings": [
    {"context": "chat", "bindings": {"escape": null, "ctrl+x enter": null, "ctrl+enter": null, "ctrl+x ctrl+s": null}},
    {"context": "global", "bindings": {"ctrl+c": null}},
    {"context": "confirmation", "bindings": {"escape": null}}
  ]
}`)
	kcUnbound := agent.KeymapContext{Env: envAllUnbound}
	if got := agent.InterruptFor(a, kcUnbound); got != nil {
		t.Fatalf("InterruptFor when both unbound = %q, want nil", got)
	}
	if !a.HasOverlayView(btwScreen) {
		t.Fatal("HasOverlayView(btwScreen) = false when overlay keys unbound, want true")
	}
	if _, err := agent.SubmitKeys(a, agent.SubmitQueue, kcUnbound); err == nil {
		t.Fatal("expected error when chat:queueSubmit is unbound")
	}
	if _, err := agent.SubmitKeys(a, agent.SubmitSteer, kcUnbound); err == nil {
		t.Fatal("expected error when chat:sendNow is unbound")
	}
}

func TestClaudeKeymapContextPrecedenceAndCollapsedEnterGuard(t *testing.T) {
	a := New()
	// 1. Customizing Chat chat:cancel must NOT override Confirmation's default Escape
	// during RecallFor/SideQuestionDismissFor; and unbinding ctrl+o in Chat must
	// suppress Global's default ctrl+o for TUIActions.
	env := writeClaudeKeybindings(t, `{
  "bindings": [
    {
      "context": "Chat",
      "bindings": {
        "ctrl+g": "chat:cancel",
        "ctrl+o": null,
        "ctrl+enter": "chat:cycleMode"
      }
    }
  ]
}`)
	collapsedKC := agent.KeymapContext{
		Env: env,
		Encode: func(names []string) ([]byte, error) {
			if slices.Equal(names, []string{"Ctrl+Enter"}) {
				return []byte("\r"), nil
			}
			return agent.LegacyEncodeTokens(names)
		},
	}

	btwScreen := "  /btw quick check\n  All good.\n  c to copy · Esc to close"
	if got := agent.RecallFor(a, btwScreen, collapsedKC); string(got) != "\x1b" {
		t.Fatalf("RecallFor(btw) with custom Chat chat:cancel = %q, want Confirmation default \\x1b", got)
	}

	// Sub-context Chat "ctrl+o": null suppresses Global's default ctrl+o in Chat TUIActions.
	for _, act := range a.TUIActions(collapsedKC) {
		if act.ID == agent.TUIActionToggleTranscript {
			t.Fatalf("expected Chat ctrl+o: null to suppress Global toggle_transcript, got %+v", act)
		}
	}

	// Collapsed Ctrl+Enter (\r) on chat:cycleMode must be skipped instead of returning \r,
	// falling back to default Shift+Tab (\x1b[Z).
	if got := agent.ModeKeyFor(a, collapsedKC); string(got) != "\x1b[Z" {
		t.Fatalf("ModeKeyFor with collapsed Ctrl+Enter = %q, want fallback \\x1b[Z", got)
	}
}

func FuzzClaudeKeymap(f *testing.F) {
	seeds := [][]byte{
		[]byte(`{}`),
		[]byte(`{"bindings":[{"context":"Chat","bindings":{"escape":null,"ctrl+g":"chat:cancel","Alt+O":null}}]}`),
		[]byte(`{"bindings":[{"context":"Task","bindings":{"ctrl+b":null,"alt+b":"task:background"}}]}`),
		[]byte(`{"bindings":[{"context":"Global","bindings":{"ctrl+o":123,"shift+tab":["bad"],"escape escape":"chat:openMessageSelector"}}]}`),
		[]byte("\xef\xbb\xbf{\"bindings\":[]}"),
	}
	for _, s := range seeds {
		f.Add(s)
	}
	a := New()
	var kc agent.KeymapContext
	btwScreen := "  /btw quick check\n  All good.\n  c to copy · Esc to close"
	f.Fuzz(func(t *testing.T, data []byte) {
		km, ok := parseClaudeKeymapBytes(data)
		if !ok || km == nil {
			t.Fatalf("parseClaudeKeymapBytes returned (%v, %v), expected non-nil default fallback", km, ok)
		}
		_ = km.candidates([]string{"chat", "global"}, "chat:cycleMode")
		_ = km.candidates([]string{"task", "chat", "global"}, "task:background")
		_ = km.candidates([]string{"confirmation", "chat", "global"}, "confirm:no", "chat:cancel")
		_ = a.Recall(btwScreen)
		_ = kc
	})
}
