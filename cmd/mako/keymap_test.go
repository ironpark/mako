package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/wire/keymap"
)

func TestKeymapCmdDefaultsWithoutConfigFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("MAKO_HOME", home)
	t.Setenv("MAKO_NO_AUTOSTART", "1")

	var out, errBuf bytes.Buffer
	if err := keymapCmd([]string{"--platform", "darwin", "--check"}, &out, &errBuf); err != nil {
		t.Fatalf("keymapCmd default --check: %v (stderr=%s)", err, errBuf.String())
	}
	text := out.String()
	for _, want := range []string{"MODE", "SEQUENCE", "DISPLAY", "ACTION", "new_session", "cmd+t", "⌘T"} {
		if !strings.Contains(text, want) {
			t.Errorf("default keymap output missing %q:\n%s", want, text)
		}
	}

	out.Reset()
	if err := keymapCmd([]string{"inspect", "--platform", "darwin", "--json"}, &out, &errBuf); err != nil {
		t.Fatalf("keymapCmd inspect --json: %v", err)
	}
	var rep keymapJSONReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("decode JSON: %v\n%s", err, out.String())
	}
	if strings.Contains(out.String(), `"modes": null`) {
		t.Fatalf("expected empty JSON array for modes, got null:\n%s", out.String())
	}
	if rep.Modes == nil || len(rep.Modes) != 0 {
		t.Fatalf("expected non-nil empty rep.Modes, got %#v", rep.Modes)
	}
	if rep.Platform != "darwin" || rep.ConfigLoaded || !rep.Clean || len(rep.Issues) != 0 {
		t.Fatalf("unexpected default JSON report: %+v", rep)
	}
	if rep.SequenceTimeoutMs != keymap.DefaultSequenceTimeoutMs {
		t.Errorf("SequenceTimeoutMs = %d, want %d", rep.SequenceTimeoutMs, keymap.DefaultSequenceTimeoutMs)
	}
	if len(rep.Bindings) < 20 {
		t.Errorf("expected built-in primary+secondary bindings, got %d", len(rep.Bindings))
	}

	// `mako keymap modes` when none are configured.
	out.Reset()
	if err := keymapCmd([]string{"modes"}, &out, &errBuf); err != nil {
		t.Fatalf("keymapCmd modes: %v", err)
	}
	if !strings.Contains(out.String(), "no modal key modes configured") {
		t.Errorf("unexpected modes output: %q", out.String())
	}

	// Top-level run() dispatches `keymap` without touching or autostarting a daemon.
	if err := run([]string{"keymap", "--platform", "darwin", "--check"}, filepath.Join(home, "no-such.sock"), false, "", "", false, "", false, false, nil); err != nil {
		t.Fatalf("run(keymap) unexpectedly required daemon or failed: %v", err)
	}
}

func TestKeymapCmdSequencesModesAndPlatformConflicts(t *testing.T) {
	home := t.TempDir()
	t.Setenv("MAKO_HOME", home)

	guiJSON := `{
  "sequence_timeout_ms": 900,
  "shortcuts": {
    "new_session": "ctrl+b>c"
  },
  "key_sequences": {
    "ctrl+b>%": "split_pane_right",
    "ctrl+b>r": "mode:resize",
    "ctrl+b>g": "mode:enter:goto"
  },
  "key_modes": {
    "resize": {
      "description": "Resize active pane",
      "exclusive": true,
      "one_shot": false,
      "bindings": {
        "h": "resize_pane_left",
        "l": "resize_pane_right",
        "=": "reset_pane_sizes",
        "q": "mode:exit"
      }
    },
    "goto": {
      "exclusive": true,
      "one_shot": true,
      "bindings": {
        "g>g": "focus_pane_up"
      }
    }
  }
}`
	cfgPath := filepath.Join(home, "gui.json")
	if err := os.WriteFile(cfgPath, []byte(guiJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. Clean on darwin (cmd+b is Meta+B, while sequences start with Ctrl+B).
	var out, errBuf bytes.Buffer
	if err := keymapCmd([]string{"list", "--platform", "darwin", "--check", "--json"}, &out, &errBuf); err != nil {
		t.Fatalf("keymap list darwin --check: %v", err)
	}
	var rep keymapJSONReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("unmarshal darwin report: %v", err)
	}
	if !rep.ConfigLoaded || !rep.Clean || rep.SequenceTimeoutMs != 900 {
		t.Fatalf("unexpected darwin report header: loaded=%v clean=%v timeout=%d issues=%v",
			rep.ConfigLoaded, rep.Clean, rep.SequenceTimeoutMs, rep.Issues)
	}
	if len(rep.Modes) != 2 {
		t.Fatalf("len(Modes) = %d, want 2", len(rep.Modes))
	}
	if !slices.ContainsFunc(rep.Bindings, func(b keymap.ResolvedBinding) bool {
		return b.Mode == "normal" && b.Sequence == "ctrl+b>c" && b.Action == "new_session" && b.Display == "⌃B › C"
	}) {
		t.Fatalf("missing ctrl+b>c -> new_session in bindings: %+v", rep.Bindings)
	}
	if !slices.ContainsFunc(rep.Bindings, func(b keymap.ResolvedBinding) bool {
		return b.Mode == "resize" && b.Sequence == "h" && b.Action == "resize_pane_left"
	}) {
		t.Fatalf("missing resize mode binding 'h' in bindings: %+v", rep.Bindings)
	}

	// 2. Filtering by --mode resize returns only resize bindings.
	out.Reset()
	if err := keymapCmd([]string{"--platform", "darwin", "--mode", "resize", "--json"}, &out, &errBuf); err != nil {
		t.Fatalf("keymap --mode resize: %v", err)
	}
	var resizeRep keymapJSONReport
	if err := json.Unmarshal(out.Bytes(), &resizeRep); err != nil {
		t.Fatal(err)
	}
	if len(resizeRep.Modes) != 1 || resizeRep.Modes[0].Name != "resize" || len(resizeRep.Bindings) != 4 {
		t.Fatalf("unexpected resize filtered report: %+v", resizeRep)
	}

	// 3. `mako keymap modes` text and JSON output.
	out.Reset()
	if err := keymapCmd([]string{"modes", "--platform", "darwin"}, &out, &errBuf); err != nil {
		t.Fatalf("keymap modes text: %v", err)
	}
	for _, want := range []string{"MODE", "EXCLUSIVE", "ONE-SHOT", "resize", "Resize active pane", "goto"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("modes table missing %q:\n%s", want, out.String())
		}
	}
	out.Reset()
	if err := keymapCmd([]string{"modes", "--json"}, &out, &errBuf); err != nil {
		t.Fatalf("keymap modes --json: %v", err)
	}
	var modesRep keymapModesJSONReport
	if err := json.Unmarshal(out.Bytes(), &modesRep); err != nil {
		t.Fatal(err)
	}
	if len(modesRep.Modes) != 2 {
		t.Fatalf("modes JSON len = %d, want 2", len(modesRep.Modes))
	}

	// 4. `mako keymap conflicts` on clean darwin config prints "no keymap conflicts" and exits 0.
	out.Reset()
	if err := keymapCmd([]string{"conflicts", "--platform", "darwin"}, &out, &errBuf); err != nil {
		t.Fatalf("clean conflicts returned error: %v", err)
	}
	if !strings.Contains(out.String(), "no keymap conflicts") {
		t.Errorf("clean conflicts text = %q", out.String())
	}

	// 5. On linux, default `toggle_sidebar` ("cmd+b" -> Ctrl+B) shadows `ctrl+b>...`!
	// Both `--check` and `conflicts` must flag `prefix_conflict` and return exit code 1.
	out.Reset()
	err := keymapCmd([]string{"--platform", "linux", "--check"}, &out, &errBuf)
	var exitErr *exitCodeError
	if !errors.As(err, &exitErr) || exitErr.code != 1 {
		t.Fatalf("keymap --platform linux --check error = %v, want exitCodeError{1}", err)
	}
	if !strings.Contains(out.String(), "CONFLICT:") || !strings.Contains(out.String(), "prefix_conflict") {
		t.Errorf("expected CONFLICT and prefix_conflict in linux output:\n%s", out.String())
	}

	out.Reset()
	err = keymapCmd([]string{"conflicts", "--platform", "linux", "--json"}, &out, &errBuf)
	if !errors.As(err, &exitErr) || exitErr.code != 1 {
		t.Fatalf("keymap conflicts --platform linux error = %v, want exitCodeError{1}", err)
	}
	var confRep keymapConflictsJSONReport
	if err := json.Unmarshal(out.Bytes(), &confRep); err != nil {
		t.Fatal(err)
	}
	if confRep.Clean || !slices.ContainsFunc(confRep.Issues, func(iss keymap.Issue) bool {
		return iss.Kind == keymap.IssuePrefixConflict && iss.Mode == "normal"
	}) {
		t.Fatalf("expected normal-mode prefix_conflict in JSON: %+v", confRep)
	}
}

func TestKeymapCmdDetectsAllConflictKindsAndErrors(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("MAKO_HOME", dir)

	badPath := filepath.Join(dir, "bad-gui.json")
	badJSON := `{
  "shortcuts": {
    "toggle_sidebar": "cmd+s",
    "close_tab": "ctrl+b>",
    "not_an_action": "cmd+shift+y"
  },
  "key_sequences": {
    "ctrl+x": "next_tab",
    "ctrl+x>n": "prev_tab",
    "ctrl+b>z": "mode:missing_mode"
  }
}`
	if err := os.WriteFile(badPath, []byte(badJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	var out, errBuf bytes.Buffer
	err := keymapCmd([]string{"conflicts", "--config", badPath, "--platform", "darwin", "--json"}, &out, &errBuf)
	var exitErr *exitCodeError
	if !errors.As(err, &exitErr) || exitErr.code != 1 {
		t.Fatalf("expected exitCodeError{1}, got %v", err)
	}
	var rep keymapConflictsJSONReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatal(err)
	}
	for _, want := range []keymap.IssueKind{
		keymap.IssueDuplicateConflict,
		keymap.IssuePrefixConflict,
		keymap.IssueInvalidSequence,
		keymap.IssueUnknownAction,
		keymap.IssueUndefinedMode,
	} {
		if !slices.ContainsFunc(rep.Issues, func(iss keymap.Issue) bool { return iss.Kind == want }) {
			t.Errorf("missing issue kind %q in %+v", want, rep.Issues)
		}
	}

	// Help flags return nil and print usage without writing to stderr.
	for _, helpArgs := range [][]string{{"--help"}, {"list", "-h"}, {"conflicts", "-h"}, {"modes", "--help"}} {
		out.Reset()
		errBuf.Reset()
		if err := keymapCmd(helpArgs, &out, &errBuf); err != nil {
			t.Fatalf("keymapCmd(%v): %v", helpArgs, err)
		}
		if !strings.Contains(out.String(), "mako keymap") {
			t.Errorf("help output for %v missing header: %q", helpArgs, out.String())
		}
		if errBuf.Len() != 0 {
			t.Errorf("unexpected stderr for %v: %q", helpArgs, errBuf.String())
		}
	}

	// `--config -h` treats "-h" as the --config file argument rather than printing help.
	for _, dashHArgs := range [][]string{
		{"--config", "-h"},
		{"conflicts", "--config", "-h"},
		{"modes", "--config", "-h"},
	} {
		out.Reset()
		errBuf.Reset()
		err := keymapCmd(dashHArgs, &out, &errBuf)
		if err == nil || strings.Contains(out.String(), "Usage:") {
			t.Fatalf("keymapCmd(%v) printed help instead of treating -h as config path: err=%v out=%q", dashHArgs, err, out.String())
		}
	}

	// Error cases: unknown subcommand, unknown mode, missing explicit --config, bad platform, extra positional arg.
	errCases := [][]string{
		{"bogus"},
		{"--mode", "no_such_mode"},
		{"--config", filepath.Join(dir, "missing.json")},
		{"--platform", "plan9"},
		{"list", "unexpected-arg"},
		{"conflicts", "unexpected-arg"},
		{"modes", "unexpected-arg"},
	}
	for _, args := range errCases {
		out.Reset()
		errBuf.Reset()
		if err := keymapCmd(args, &out, &errBuf); err == nil {
			t.Errorf("keymapCmd(%v) succeeded, want error", args)
		}
	}
}
