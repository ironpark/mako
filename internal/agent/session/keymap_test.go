//go:build unix

package session

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent"
)

func waitSessionFileBytes(t *testing.T, path string, minBytes int) []byte {
	t.Helper()
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		data, err := os.ReadFile(path)
		if err == nil && len(data) >= minBytes {
			return data
		}
		time.Sleep(15 * time.Millisecond)
	}
	data, _ := os.ReadFile(path)
	t.Fatalf("timed out waiting for %d bytes in %s (got %d: %q)", minBytes, path, len(data), data)
	return nil
}

func TestSessionSubmitWithModeInterruptAndTUIActionsRespectCustomKeymaps(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	claudeDir := filepath.Join(home, ".claude")
	if err := os.MkdirAll(claudeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Remap queueSubmit to Ctrl+X Q, sendNow to Ctrl+X S, cancel to Ctrl+G,
	// toggleTranscript to Ctrl+T, and unbind "escape escape" so rewind falls back to /rewind.
	if err := os.WriteFile(filepath.Join(claudeDir, "keybindings.json"), []byte(`{
  "bindings": [
    {
      "context": "chat",
      "bindings": {
        "ctrl+x enter": null,
        "ctrl+x q": "chat:queueSubmit",
        "ctrl+enter": null,
        "ctrl+x ctrl+s": null,
        "ctrl+x s": "chat:sendNow",
        "escape": null,
        "ctrl+g": "chat:cancel",
        "escape escape": null
      }
    },
    {
      "context": "global",
      "bindings": {
        "ctrl+o": null,
        "ctrl+t": "app:toggleTranscript"
      }
    }
  ]
}`), 0o600); err != nil {
		t.Fatal(err)
	}

	outFile := filepath.Join(t.TempDir(), "pty-in.bin")
	readyFile := filepath.Join(t.TempDir(), "pty.ready")
	s, err := Start(Spec{
		ID:      "claude-keymap-pty",
		Agent:   "claude",
		Project: t.TempDir(),
		Env: map[string]string{
			"HOME":              home,
			"CLAUDE_CONFIG_DIR": claudeDir,
		},
		Command: []string{"sh", "-c", "stty raw -echo; printf '\x1b[?2004h'; : > " + readyFile + "; cat > " + outFile},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer s.Close()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(readyFile); err == nil && s.BracketedPaste() {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// Verify Controls.TuiActions advertises rewind (/rewind fallback), toggle_transcript, and background_tasks.
	tuiActions := s.Info().GetControls().GetTuiActions()
	for _, want := range []string{agent.TUIActionRewind, agent.TUIActionToggleTranscript, agent.TUIActionBackgroundTasks} {
		if !slices.Contains(tuiActions, want) {
			t.Fatalf("Controls.TuiActions = %v, missing %q", tuiActions, want)
		}
	}

	// 1. InterruptBytes resolves Ctrl+G (0x07).
	if got := s.InterruptBytes(); !bytes.Equal(got, []byte{0x07}) {
		t.Fatalf("InterruptBytes() = %q, want \\x07", got)
	}

	// 2. SubmitQueue pastes text and appends multi-chord Ctrl+X Q (\x18q).
	if err := s.SubmitWithMode("queued msg", agent.SubmitQueue); err != nil {
		t.Fatalf("SubmitWithMode(Queue): %v", err)
	}
	want1 := "\x1b[200~queued msg\x1b[201~\x18q"
	got := waitSessionFileBytes(t, outFile, len(want1))
	if string(got) != want1 {
		t.Fatalf("after SubmitQueue: got %q, want %q", got, want1)
	}

	// 3. SubmitSteer pastes text and appends multi-chord Ctrl+X S (\x18s).
	if err := s.SubmitWithMode("steered msg", agent.SubmitSteer); err != nil {
		t.Fatalf("SubmitWithMode(Steer): %v", err)
	}
	want2 := want1 + "\x1b[200~steered msg\x1b[201~\x18s"
	got = waitSessionFileBytes(t, outFile, len(want2))
	if string(got) != want2 {
		t.Fatalf("after SubmitSteer: got %q, want %q", got, want2)
	}

	// 4. RunTUIAction(toggle_transcript) writes remapped Ctrl+T (0x14).
	if err := s.RunTUIAction(agent.TUIActionToggleTranscript); err != nil {
		t.Fatalf("RunTUIAction(toggle_transcript): %v", err)
	}
	want3 := want2 + "\x14"
	got = waitSessionFileBytes(t, outFile, len(want3))
	if string(got) != want3 {
		t.Fatalf("after RunTUIAction(toggle_transcript): got %q, want %q", got, want3)
	}

	// 5. RunTUIAction(rewind) falls back to pasting /rewind + Enter when Esc Esc is unbound.
	if err := s.RunTUIAction(agent.TUIActionRewind); err != nil {
		t.Fatalf("RunTUIAction(rewind): %v", err)
	}
	want4 := want3 + "\x1b[200~/rewind\x1b[201~\r"
	got = waitSessionFileBytes(t, outFile, len(want4))
	if string(got) != want4 {
		t.Fatalf("after RunTUIAction(rewind): got %q, want %q", got, want4)
	}
}

func TestSessionConfigureModeFallbackAndCodexTUIModeCycling(t *testing.T) {
	t.Run("claude_unbound_mode_key_falls_back_to_slash_plan_and_rejects_other_modes", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		claudeDir := filepath.Join(home, ".claude")
		if err := os.MkdirAll(claudeDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(claudeDir, "keybindings.json"), []byte(`{
  "bindings": [{"context": "chat", "bindings": {"shift+tab": null}}]
}`), 0o600); err != nil {
			t.Fatal(err)
		}

		outFile := filepath.Join(t.TempDir(), "claude-mode.in")
		// Script draws Claude's default prompt box, waits for "/plan", then redraws plan mode footer.
		script := `stty raw -echo
printf '\x1b[?2004h\x1b[2J\x1b[H⏺ Ready.\r\n────────────────────\r\n❯ \r\n────────────────────\r\n  ? for shortcuts\r\n'
buf=""
while :; do
  ch=$(dd bs=1 count=1 2>/dev/null)
  [ -z "$ch" ] && exit 0
  printf '%s' "$ch" >> ` + outFile + `
  buf="$buf$ch"
  case "$buf" in
    *"/plan"*)
      printf '\x1b[2J\x1b[H⏺ Planning.\r\n────────────────────\r\n❯ \r\n────────────────────\r\n  ⏸ plan mode on\r\n'
      buf=""
      ;;
  esac
done`
		s, err := Start(Spec{
			ID:      "claude-plan-fallback",
			Agent:   "claude",
			Project: t.TempDir(),
			Env:     map[string]string{"HOME": home, "CLAUDE_CONFIG_DIR": claudeDir},
			Command: []string{"sh", "-c", script},
		})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer s.Close()

		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			scr, _, ok := s.ScreenState()
			if ok && strings.Contains(scr, "? for shortcuts") {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}

		// Non-fallback mode ("acceptEdits") fails cleanly without writing raw \x1b[Z.
		if err := s.Configure("acceptEdits", "", ""); err == nil {
			t.Fatal("expected Configure(acceptEdits) to fail when shift+tab is unbound")
		}
		if raw, _ := os.ReadFile(outFile); len(raw) != 0 {
			t.Fatalf("unbound Configure(acceptEdits) wrote unexpected PTY bytes: %q", raw)
		}

		// Target "plan" succeeds via /plan fallback!
		if err := s.Configure("plan", "", ""); err != nil {
			t.Fatalf("Configure(plan) fallback failed: %v", err)
		}
		raw, _ := os.ReadFile(outFile)
		if !strings.Contains(string(raw), "/plan") || strings.Contains(string(raw), "\x1b[Z") {
			t.Fatalf("Configure(plan) PTY bytes = %q, want /plan without \\x1b[Z", raw)
		}
	})

	t.Run("codex_pure_tui_cycles_modes_with_custom_project_keymap", func(t *testing.T) {
		home := t.TempDir()
		codexHome := filepath.Join(home, ".codex")
		project := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("CODEX_HOME", codexHome)
		if err := os.MkdirAll(filepath.Join(project, ".codex"), 0o755); err != nil {
			t.Fatal(err)
		}
		// Remap Codex TUI cycle_mode to Ctrl+P (0x10).
		if err := os.WriteFile(filepath.Join(project, ".codex", "config.toml"), []byte("[tui.keymap]\ncycle_mode = \"Ctrl+P\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		// Script draws Codex TUI default prompt, then switches to plan mode when Ctrl+P (0x10) arrives.
		script := `stty raw -echo
printf '\x1b[2J\x1b[H• Ready\r\n\r\n› Ask Codex to do anything\r\n\r\n  GPT-6-Luna medium · ~/repo\r\n  ? for shortcuts\r\n'
while :; do
  hex=$(dd bs=1 count=1 2>/dev/null | od -An -tx1 | tr -d ' \n')
  [ -z "$hex" ] && exit 0
  if [ "$hex" = "10" ]; then
    printf '\x1b[2J\x1b[H• Planning\r\n────────────────────────────────────────\r\n› \r\n────────────────────────────────────────\r\n  ⏸ plan mode on · GPT-6-Luna medium\r\n'
  fi
done`
		s, err := Start(Spec{
			ID:      "codex-tui-modes",
			Agent:   "codex",
			Project: project,
			Env:     map[string]string{"HOME": home, "CODEX_HOME": codexHome},
			Command: []string{"sh", "-c", script},
		})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer s.Close()

		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			scr, _, ok := s.ScreenState()
			if ok && strings.Contains(scr, "? for shortcuts") {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}

		if err := s.Configure("plan", "", ""); err != nil {
			t.Fatalf("pure-TUI Codex Configure(plan) failed: %v", err)
		}
	})
}
