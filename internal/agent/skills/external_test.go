package skills

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

type isolatedExtEnv struct {
	home     string
	makoHome string
	hookBin  string
	hookSock string
	binaries map[string]string
}

func newIsolatedExtEnv(t *testing.T) *isolatedExtEnv {
	t.Helper()
	home := t.TempDir()
	makoHome := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("MAKO_HOME", makoHome)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("PI_CODING_AGENT_DIR", "")

	hookBin := filepath.Join(makoHome, "bin", "mako-core")
	if runtime.GOOS == "windows" {
		hookBin += ".exe"
	}
	if err := os.MkdirAll(filepath.Dir(hookBin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(hookBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MAKO_CORE_BIN", hookBin)

	return &isolatedExtEnv{
		home:     home,
		makoHome: makoHome,
		hookBin:  hookBin,
		hookSock: filepath.Join(makoHome, "run", "hooks.sock"),
		binaries: map[string]string{},
	}
}

func (e *isolatedExtEnv) opts() ExternalOptions {
	return ExternalOptions{
		HookBinary: e.hookBin,
		HooksSock:  e.hookSock,
		FindBinary: func(program string, _ ...string) (string, error) {
			if p, ok := e.binaries[program]; ok && p != "" {
				return p, nil
			}
			return "", exec.ErrNotFound
		},
	}
}

func TestExternalSkillDetectionSetupStatusAndRemove(t *testing.T) {
	env := newIsolatedExtEnv(t)
	// Detect claude via fake binary and codex via existing config directory;
	// leave opencode and pi undetected initially.
	env.binaries["claude"] = filepath.Join(env.home, ".local", "bin", "claude")
	codexDir := filepath.Join(env.home, ".codex")
	if err := os.MkdirAll(codexDir, 0o755); err != nil {
		t.Fatal(err)
	}
	codexToml := filepath.Join(codexDir, "config.toml")
	origToml := "model = \"gpt-5.4\"\n"
	if err := os.WriteFile(codexToml, []byte(origToml), 0o644); err != nil {
		t.Fatal(err)
	}

	// Initial status: all 4 missing, only claude and codex detected.
	statuses, err := StatusExternal(env.opts())
	if err != nil {
		t.Fatalf("StatusExternal: %v", err)
	}
	if len(statuses) != 4 {
		t.Fatalf("len(statuses) = %d, want 4", len(statuses))
	}
	wantDetected := map[string]bool{"claude": true, "codex": true, "opencode": false, "pi": false}
	for _, st := range statuses {
		if st.Detected != wantDetected[st.Agent] {
			t.Errorf("%s: Detected = %v, want %v", st.Agent, st.Detected, wantDetected[st.Agent])
		}
		if st.Status != StatusMissing {
			t.Errorf("%s: initial Status = %q, want missing", st.Agent, st.Status)
		}
	}

	// Default SetupExternal installs only detected agents (claude, codex).
	res, err := SetupExternal(env.opts())
	if err != nil {
		t.Fatalf("SetupExternal: %v", err)
	}
	for _, st := range res {
		if wantDetected[st.Agent] {
			if st.Status != StatusInstalled || st.Action != "installed" {
				t.Errorf("%s: status=%q action=%q, want installed/installed", st.Agent, st.Status, st.Action)
			}
		} else {
			if st.Status != StatusMissing || st.Action != "skipped" {
				t.Errorf("%s: status=%q action=%q, want missing/skipped", st.Agent, st.Status, st.Action)
			}
		}
	}

	// Codex config.toml must remain untouched.
	gotToml, err := os.ReadFile(codexToml)
	if err != nil || string(gotToml) != origToml {
		t.Fatalf("codex config.toml modified: %q (err=%v)", string(gotToml), err)
	}

	// SetupExternal with All=true installs opencode and pi too; claude/codex report unchanged.
	allOpts := env.opts()
	allOpts.All = true
	res, err = SetupExternal(allOpts)
	if err != nil {
		t.Fatalf("SetupExternal(--all): %v", err)
	}
	for _, st := range res {
		if st.Status != StatusInstalled {
			t.Errorf("%s: status=%q after --all, want installed (details=%v)", st.Agent, st.Status, st.Details)
		}
		wantAction := "installed"
		if wantDetected[st.Agent] {
			wantAction = "unchanged"
		}
		if st.Action != wantAction {
			t.Errorf("%s: action=%q, want %q", st.Agent, st.Action, wantAction)
		}
		// Manifest must exist inside each agent's skills/mako directory.
		if _, err := os.Stat(filepath.Join(st.SkillDir, ManagedManifestFile)); err != nil {
			t.Errorf("%s: missing %s: %v", st.Agent, ManagedManifestFile, err)
		}
	}

	// Verify OpenCode plugin and Pi extension files exist and preserve sibling user files.
	userPlugin := filepath.Join(env.home, ".config", "opencode", "plugins", "user-plugin.js")
	if err := os.WriteFile(userPlugin, []byte("// user plugin\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	userExt := filepath.Join(env.home, ".pi", "agent", "extensions", "user-ext.ts")
	if err := os.WriteFile(userExt, []byte("// user ext\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// RemoveExternal cleans up all Mako-managed skills & hooks while keeping user files.
	removed, err := RemoveExternal(env.opts())
	if err != nil {
		t.Fatalf("RemoveExternal: %v", err)
	}
	for _, st := range removed {
		if st.Status != StatusMissing || st.Action != "removed" {
			t.Errorf("%s after RemoveExternal: status=%q action=%q, want missing/removed", st.Agent, st.Status, st.Action)
		}
		if _, err := os.Stat(st.SkillDir); !os.IsNotExist(err) {
			t.Errorf("%s skill dir still exists: %v", st.Agent, err)
		}
	}
	if _, err := os.Stat(filepath.Join(codexDir, "hooks.json")); !os.IsNotExist(err) {
		t.Errorf("empty codex hooks.json should be removed, stat err=%v", err)
	}
	if got, err := os.ReadFile(codexToml); err != nil || string(got) != origToml {
		t.Errorf("codex config.toml altered after remove: %q, %v", string(got), err)
	}
	if _, err := os.Stat(userPlugin); err != nil {
		t.Errorf("sibling OpenCode user plugin was deleted: %v", err)
	}
	if _, err := os.Stat(userExt); err != nil {
		t.Errorf("sibling Pi user extension was deleted: %v", err)
	}
}

func TestClaudeSettingsPreservesNonMakoKeysAndUserHooks(t *testing.T) {
	env := newIsolatedExtEnv(t)
	claudeDir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", claudeDir)

	settingsPath := filepath.Join(claudeDir, "settings.json")
	seed := `{
  "model": "claude-opus-4-7",
  "permissions": {
    "allow": ["Read", "Grep"]
  },
  "hooks": {
    "PreToolUse": [
      {
        "matcher": "Bash",
        "hooks": [
          {"type": "command", "command": "echo pre-bash"}
        ]
      }
    ],
    "SessionStart": [
      {
        "matcher": "startup",
        "hooks": [
          {"type": "command", "command": "echo user-session-start"}
        ]
      }
    ]
  }
}
`
	if err := os.WriteFile(settingsPath, []byte(seed), 0o644); err != nil {
		t.Fatal(err)
	}

	opts := env.opts()
	opts.Agents = []string{"claude"}
	res, err := SetupExternal(opts)
	if err != nil {
		t.Fatalf("SetupExternal(claude): %v", err)
	}
	if len(res) != 1 || res[0].Status != StatusInstalled {
		t.Fatalf("unexpected setup result: %+v", res)
	}

	afterSetup, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(afterSetup, &doc); err != nil {
		t.Fatalf("unmarshal settings.json: %v", err)
	}
	if doc["model"] != "claude-opus-4-7" {
		t.Fatalf("model clobbered: %v", doc["model"])
	}
	afterText := string(afterSetup)
	for _, keep := range []string{"echo pre-bash", "echo user-session-start", `"Grep"`} {
		if !strings.Contains(afterText, keep) {
			t.Errorf("settings.json lost %q:\n%s", keep, afterText)
		}
	}

	// Removing Mako leaves user keys, PreToolUse, and user SessionStart hook intact.
	removed, err := RemoveExternal(opts)
	if err != nil {
		t.Fatalf("RemoveExternal(claude): %v", err)
	}
	if len(removed) != 1 || removed[0].Status != StatusMissing {
		t.Fatalf("unexpected remove result: %+v", removed)
	}
	afterRemove, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	removeText := string(afterRemove)
	if strings.Contains(removeText, "--external") {
		t.Fatalf("Mako external hook remained after remove:\n%s", removeText)
	}
	for _, keep := range []string{"claude-opus-4-7", "echo pre-bash", "echo user-session-start", `"Grep"`} {
		if !strings.Contains(removeText, keep) {
			t.Errorf("settings.json after remove lost %q:\n%s", keep, removeText)
		}
	}
}

func TestOutdatedAndModifiedStatusTransitions(t *testing.T) {
	env := newIsolatedExtEnv(t)
	piDir := t.TempDir()
	t.Setenv("PI_CODING_AGENT_DIR", piDir)

	opts := env.opts()
	opts.Agents = []string{"pi"}
	if _, err := SetupExternal(opts); err != nil {
		t.Fatal(err)
	}

	// 1. Changing Mako's skill override marks installed copy as "outdated".
	if err := SaveOverride("mako", []byte("---\nname: mako\ndescription: Updated override\n---\nUpdated skill body\n")); err != nil {
		t.Fatal(err)
	}
	st, err := StatusExternal(opts)
	if err != nil {
		t.Fatal(err)
	}
	if st[0].SkillStatus != StatusOutdated || st[0].Status != StatusOutdated {
		t.Fatalf("after SaveOverride: got %+v, want outdated", st[0])
	}

	// Re-running SetupExternal updates it cleanly back to "installed".
	if res, err := SetupExternal(opts); err != nil || res[0].Status != StatusInstalled || res[0].Action != "updated" {
		t.Fatalf("SetupExternal update: res=%+v err=%v", res, err)
	}

	// 2. Changing HookSock marks hook as "outdated" and updates cleanly.
	optsNewSock := opts
	optsNewSock.HooksSock = filepath.Join(env.makoHome, "run-v2", "hooks.sock")
	st, err = StatusExternal(optsNewSock)
	if err != nil {
		t.Fatal(err)
	}
	if st[0].HookStatus != StatusOutdated || st[0].Status != StatusOutdated {
		t.Fatalf("after HooksSock change: got %+v, want outdated", st[0])
	}
	if res, err := SetupExternal(optsNewSock); err != nil || res[0].Status != StatusInstalled {
		t.Fatalf("SetupExternal hook update: res=%+v err=%v", res, err)
	}

	// 3. Locally modifying SKILL.md marks status as "modified" and preserves user edits on setup/remove without Force.
	skillFile := filepath.Join(piDir, "skills", "mako", "SKILL.md")
	userEdit := "---\nname: mako\ndescription: My hand edit\n---\nHand-edited locally\n"
	if err := os.WriteFile(skillFile, []byte(userEdit), 0o644); err != nil {
		t.Fatal(err)
	}
	st, err = StatusExternal(optsNewSock)
	if err != nil {
		t.Fatal(err)
	}
	if st[0].SkillStatus != StatusModified || st[0].Status != StatusModified {
		t.Fatalf("after local edit: got %+v, want modified", st[0])
	}

	// Setup without Force preserves user edit.
	if _, err := SetupExternal(optsNewSock); err != nil {
		t.Fatal(err)
	}
	gotBytes, _ := os.ReadFile(skillFile)
	if string(gotBytes) != userEdit {
		t.Fatalf("SetupExternal without Force overwrote local edit: %q", string(gotBytes))
	}

	// Setup WITH Force restores managed content to "installed".
	forceOpts := optsNewSock
	forceOpts.Force = true
	res, err := SetupExternal(forceOpts)
	if err != nil {
		t.Fatal(err)
	}
	if res[0].Status != StatusInstalled {
		t.Fatalf("SetupExternal with Force: got %+v, want installed", res[0])
	}
}

func TestExternalShellHookNoOpsOutsideMako(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell guard test")
	}
	// Even if mako-core does not exist on disk and makod is off, running the
	// generated hook command outside a Mako session must exit 0 with empty output.
	cmdStr := externalEventHookCommand("/nonexistent/mako-core", "/nonexistent/hooks.sock", "claude", "SessionStart")
	cmd := exec.Command("sh", "-c", cmdStr)
	cmd.Stdin = strings.NewReader(`{"hook_event_name":"SessionStart","session_id":"s1"}`)
	var cleanEnv []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "MAKO_SESSION=") || strings.HasPrefix(kv, "AGENT_MAKO_SESSION=") {
			continue
		}
		cleanEnv = append(cleanEnv, kv)
	}
	cmd.Env = cleanEnv
	out, err := cmd.CombinedOutput()
	if err != nil || len(out) != 0 {
		t.Fatalf("standalone hook command failed: err=%v out=%q cmd=%q", err, string(out), cmdStr)
	}
}

// Setup and remove delete what the manifest names; a manifest naming a file
// outside the skill is refused whole.
func TestManagedManifestNamesOnlyFilesOfTheSkill(t *testing.T) {
	for rel, ok := range map[string]bool{
		"SKILL.md": true, "references/api.md": true,
		"../../outside": false, "/etc/passwd": false, "a/../../b": false,
	} {
		dir := t.TempDir()
		body, err := json.Marshal(ManagedManifest{Version: 1, Files: map[string]string{rel: "hash"}})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ManagedManifestFile), body, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := readManagedManifest(dir); (err == nil) != ok {
			t.Errorf("manifest naming %q: err = %v, want accepted = %v", rel, err, ok)
		}
	}
}
