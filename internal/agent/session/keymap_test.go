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
	"github.com/ironpark/mako/internal/wire/protocol"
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
	// Remap queueSubmit to Ctrl+X Q, sendNow to Ctrl+X S, cancel to Escape q (multi-chord),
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
        "escape q": "chat:cancel",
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

	// 1. Multi-chord Escape-prefixed InterruptSteps ("escape q") writes with chordEscapeGap.
	steps := s.InterruptSteps()
	if len(steps) != 2 || !bytes.Equal(steps[0], []byte{0x1b}) || !bytes.Equal(steps[1], []byte("q")) {
		t.Fatalf("InterruptSteps() = %q, want [[\\x1b] [q]]", steps)
	}
	t0 := time.Now()
	if err := s.SendInterrupt(); err != nil {
		t.Fatalf("SendInterrupt: %v", err)
	}
	elapsed := time.Since(t0)
	if elapsed < chordEscapeGap-15*time.Millisecond {
		t.Fatalf("SendInterrupt elapsed = %v, expected >= %v for Escape-prefixed multi-chord gap", elapsed, chordEscapeGap)
	}
	want0 := "\x1bq"
	got := waitSessionFileBytes(t, outFile, len(want0))
	if string(got) != want0 {
		t.Fatalf("after SendInterrupt: got %q, want %q", got, want0)
	}

	// 2. While working, SubmitQueue and SubmitSteer emit remapped mid-turn keys,
	// while RunTUIAction refuses to run (preventing key-bound Esc Esc from aborting a turn).
	s.SetStatus(protocol.AgentWorking)

	if err := s.RunTUIAction(agent.TUIActionToggleTranscript); err == nil {
		t.Fatal("expected RunTUIAction to fail while agent is working")
	}
	if err := s.RunTUIAction(agent.TUIActionRewind); err == nil {
		t.Fatal("expected RunTUIAction(rewind) to fail while agent is working")
	}

	if err := s.SubmitWithMode("queued msg", agent.SubmitQueue); err != nil {
		t.Fatalf("SubmitWithMode(Queue while working): %v", err)
	}
	want1 := want0 + "\x1b[200~queued msg\x1b[201~\x18q"
	got = waitSessionFileBytes(t, outFile, len(want1))
	if string(got) != want1 {
		t.Fatalf("after SubmitQueue: got %q, want %q", got, want1)
	}

	if err := s.SubmitWithMode("steered msg", agent.SubmitSteer); err != nil {
		t.Fatalf("SubmitWithMode(Steer while working): %v", err)
	}
	want2 := want1 + "\x1b[200~steered msg\x1b[201~\x18s"
	got = waitSessionFileBytes(t, outFile, len(want2))
	if string(got) != want2 {
		t.Fatalf("after SubmitSteer: got %q, want %q", got, want2)
	}

	// 3. Once the turn ends and the session is idle, SubmitWithMode(SubmitQueue)
	// MUST fall back to normal Enter (\r) so Tab / Ctrl+X Enter never strands text!
	s.SetStatus(protocol.AgentIdle)
	if err := s.SubmitWithMode("idle fallback msg", agent.SubmitQueue); err != nil {
		t.Fatalf("SubmitWithMode(Queue while idle): %v", err)
	}
	wantIdle := want2 + "\x1b[200~idle fallback msg\x1b[201~\r"
	got = waitSessionFileBytes(t, outFile, len(wantIdle))
	if string(got) != wantIdle {
		t.Fatalf("after idle SubmitQueue fallback: got %q, want %q", got, wantIdle)
	}

	// 4. While idle, RunTUIAction(toggle_transcript) writes remapped Ctrl+T (0x14),
	// and RunTUIAction(rewind) falls back to pasting /rewind + Enter.
	if err := s.RunTUIAction(agent.TUIActionToggleTranscript); err != nil {
		t.Fatalf("RunTUIAction(toggle_transcript): %v", err)
	}
	want3 := wantIdle + "\x14"
	got = waitSessionFileBytes(t, outFile, len(want3))
	if string(got) != want3 {
		t.Fatalf("after RunTUIAction(toggle_transcript): got %q, want %q", got, want3)
	}

	if err := s.RunTUIAction(agent.TUIActionRewind); err != nil {
		t.Fatalf("RunTUIAction(rewind): %v", err)
	}
	want4 := want3 + "\x1b[200~/rewind\x1b[201~\r"
	got = waitSessionFileBytes(t, outFile, len(want4))
	if string(got) != want4 {
		t.Fatalf("after RunTUIAction(rewind): got %q, want %q", got, want4)
	}
}

func TestSessionDirectSSHKeymapIsolationAndUnsentDraftSlashGuard(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	claudeDir := filepath.Join(home, ".claude")
	if err := os.MkdirAll(claudeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Host HOME has custom keybindings (Ctrl+G interrupt, unbound rewind Esc Esc).
	if err := os.WriteFile(filepath.Join(claudeDir, "keybindings.json"), []byte(`{
  "bindings": [
    {"context": "chat", "bindings": {"escape": null, "ctrl+g": "chat:cancel", "escape escape": null}}
  ]
}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Direct-SSH (Remote: true) session MUST use built-in defaults (\x1b), never local host keybindings.json.
	remoteSess, err := Start(Spec{
		ID:      "claude-remote-ssh",
		Agent:   "claude",
		Remote:  true,
		Project: "/remote/repo",
		Env:     map[string]string{"HOME": home, "CLAUDE_CONFIG_DIR": claudeDir},
		Command: []string{"sh", "-c", "sleep 5"},
	})
	if err != nil {
		t.Fatalf("Start(remote): %v", err)
	}
	defer remoteSess.Close()

	if !remoteSess.KeymapContext().Remote {
		t.Fatal("expected KeymapContext().Remote == true on direct-SSH session")
	}
	if got := remoteSess.InterruptBytes(); !bytes.Equal(got, []byte{0x1b}) {
		t.Fatalf("direct-SSH InterruptBytes() = %q, want default \\x1b (not local Ctrl+G)", got)
	}

	// 2. Local session with unsent draft in Claude's composer MUST refuse slash-command fallback (/rewind).
	draftSess, err := Start(Spec{
		ID:      "claude-unsent-draft",
		Agent:   "claude",
		Project: t.TempDir(),
		Env:     map[string]string{"HOME": home, "CLAUDE_CONFIG_DIR": claudeDir},
		Command: []string{"sh", "-c", "stty raw -echo; printf '\x1b[2J\x1b[H⏺ Ready.\r\n────────────────────\r\n❯ half typed user draft\r\n────────────────────\r\n  ? for shortcuts\r\n'; sleep 5"},
	})
	if err != nil {
		t.Fatalf("Start(draftSess): %v", err)
	}
	defer draftSess.Close()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		scr, _, ok := draftSess.ScreenState()
		if ok && strings.Contains(scr, "half typed user draft") {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	draftSess.SetStatus(protocol.AgentIdle)
	if err := draftSess.RunTUIAction(agent.TUIActionRewind); err == nil {
		t.Fatal("expected slash-fallback RunTUIAction(rewind) to fail when composer holds unsent user draft")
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

		if err := s.Configure(nil, "acceptEdits", "", ""); err == nil {
			t.Fatal("expected Configure(acceptEdits) to fail when shift+tab is unbound")
		}
		if raw, _ := os.ReadFile(outFile); len(raw) != 0 {
			t.Fatalf("unbound Configure(acceptEdits) wrote unexpected PTY bytes: %q", raw)
		}

		if err := s.Configure(nil, "plan", "", ""); err != nil {
			t.Fatalf("Configure(plan) fallback failed: %v", err)
		}
		raw, _ := os.ReadFile(outFile)
		if !strings.Contains(string(raw), "/plan") || strings.Contains(string(raw), "\x1b[Z") {
			t.Fatalf("Configure(plan) PTY bytes = %q, want /plan without \\x1b[Z", raw)
		}
	})

	t.Run("codex_pure_tui_cycles_modes_with_real_0_174_project_keymap_and_readonly_sandbox", func(t *testing.T) {
		home := t.TempDir()
		codexHome := filepath.Join(home, ".codex")
		project := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("CODEX_HOME", codexHome)
		if err := os.MkdirAll(filepath.Join(project, ".codex"), 0o755); err != nil {
			t.Fatal(err)
		}
		// Remap Codex 0.174.0 tui.keymap.chat.next_permission_mode to Ctrl+P (0x10).
		if err := os.WriteFile(filepath.Join(project, ".codex", "config.toml"), []byte("[tui.keymap.chat]\nnext_permission_mode = \"Ctrl+P\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		// Script draws Codex TUI under [read-only] sandbox, toggling between plan and default on Ctrl+P (0x10).
		script := `stty raw -echo
mode="default"
printf '\x1b[2J\x1b[H• Ready\r\n\r\n› Ask Codex to do anything\r\n\r\n  [read-only] · GPT-6-Luna medium · ~/repo\r\n  ? for shortcuts\r\n'
while :; do
  hex=$(dd bs=1 count=1 2>/dev/null | od -An -tx1 | tr -d ' \n')
  [ -z "$hex" ] && exit 0
  if [ "$hex" = "10" ]; then
    if [ "$mode" = "default" ]; then
      mode="plan"
      printf '\x1b[2J\x1b[H• Planning\r\n────────────────────────────────────────\r\n› \r\n────────────────────────────────────────\r\n  ⏸ plan mode on · [read-only] · GPT-6-Luna medium\r\n'
    else
      mode="default"
      printf '\x1b[2J\x1b[H• Ready\r\n────────────────────────────────────────\r\n› \r\n────────────────────────────────────────\r\n  [read-only] · GPT-6-Luna medium\r\n'
    fi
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

		if err := s.Configure(nil, "plan", "", ""); err != nil {
			t.Fatalf("pure-TUI Codex Configure(plan) failed: %v", err)
		}
		// Toggling back to "default" under [read-only] sandbox must succeed cleanly without looping 4x!
		if err := s.Configure(nil, "default", "", ""); err != nil {
			t.Fatalf("pure-TUI Codex Configure(default) under [read-only] failed: %v", err)
		}
	})
}
