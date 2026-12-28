package skills

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/agent/core"
	"github.com/ironpark/mako/internal/sys/makoenv"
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

func buildTrustedCodexToml(hookBin, hooksSock string) string {
	var b strings.Builder
	b.WriteString("model = \"gpt-5.4\"\n")
	for i, ev := range externalHookEventsForAgent("codex") {
		cmd := externalEventHookCommand(hookBin, hooksSock, "codex", ev)
		h := CodexExternalHookTrustedHash(ev, cmd, codexExternalHookTimeout(ev))
		fmt.Fprintf(&b, "\n[hooks.state.\"hooks.json:%s:0:%d\"]\ntrusted_hash = %q\n", codexEventKey(ev), i, h)
	}
	return b.String()
}

// Hooks are on in Codex unless turned off, by either name of the switch: the
// want of each is what codex features list says of it, of Codex 0.180.0.
func TestCodexHookSwitchIsReadAsCodexReadsIt(t *testing.T) {
	t.Parallel()
	const hookBin, sock = "/opt/mako/bin/mako", "/run/mako/hooks.sock"
	for features, want := range map[string]InstallStatus{
		"":                                StatusInstalled,
		"[features]\nweb = true":          StatusInstalled,
		"[features]\nhooks = true":        StatusInstalled,
		"[features]\nhooks = false":       StatusOutdated,
		"[features]\ncodex_hooks = true":  StatusInstalled,
		"[features]\ncodex_hooks = false": StatusOutdated,
		"[features]\ncodex_hooks = true\nhooks = false": StatusOutdated,
		"[features]\nhooks = true\ncodex_hooks = false": StatusInstalled,
	} {
		dir := t.TempDir()
		config := buildTrustedCodexToml(hookBin, sock) + "\n" + features + "\n"
		if err := os.WriteFile(filepath.Join(dir, "config.toml"), []byte(config), 0o600); err != nil {
			t.Fatal(err)
		}
		got, details := inspectCodexHookEnablement(dir, hookBin, sock)
		if got != want || (want == StatusOutdated) != (len(details) == 1 && strings.Contains(details[0], "[features] hooks = true")) {
			t.Errorf("%q: %s %q, want %s", features, got, details, want)
		}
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
	// Codex reports outdated hook status until config.toml trusts the hooks in
	// hooks.state.
	res, err := SetupExternal(env.opts())
	if err != nil {
		t.Fatalf("SetupExternal: %v", err)
	}
	for _, st := range res {
		switch st.Agent {
		case "claude":
			if st.Status != StatusInstalled || st.Action != "installed" {
				t.Errorf("claude: status=%q action=%q, want installed/installed", st.Status, st.Action)
			}
		case "codex":
			if st.SkillStatus != StatusInstalled || st.HookStatus != StatusOutdated || st.Status != StatusOutdated || st.Action != "installed" {
				t.Errorf("codex (untrusted config.toml): got %+v", st)
			}
			joined := strings.Join(st.Details, "; ")
			if strings.Contains(joined, "hooks = true") || !strings.Contains(joined, "not trusted") {
				t.Errorf("codex details = %v, want the trust it lacks alone", st.Details)
			}
		default:
			if st.Status != StatusMissing || st.Action != "skipped" {
				t.Errorf("%s: status=%q action=%q, want missing/skipped", st.Agent, st.Status, st.Action)
			}
		}
	}

	// Codex config.toml must remain untouched by SetupExternal.
	gotToml, err := os.ReadFile(codexToml)
	if err != nil || string(gotToml) != origToml {
		t.Fatalf("codex config.toml modified: %q (err=%v)", string(gotToml), err)
	}

	// Once the user approves hook trust in config.toml, Codex reports StatusInstalled.
	trustedToml := buildTrustedCodexToml(env.hookBin, env.hookSock)
	if err := os.WriteFile(codexToml, []byte(trustedToml), 0o644); err != nil {
		t.Fatal(err)
	}

	// SetupExternal with All=true installs opencode and pi too; claude/codex report unchanged + installed.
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
	if got, err := os.ReadFile(codexToml); err != nil || string(got) != trustedToml {
		t.Errorf("codex config.toml altered after remove: %q, %v", string(got), err)
	}
	if _, err := os.Stat(userPlugin); err != nil {
		t.Errorf("sibling OpenCode user plugin was deleted: %v", err)
	}
	if _, err := os.Stat(userExt); err != nil {
		t.Errorf("sibling Pi user extension was deleted: %v", err)
	}
}

func TestClaudeSettingsPreservesNonMakoKeysNonArrayHooksAndEmptyArrays(t *testing.T) {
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
    "enabled": true,
    "state": {
      "custom_meta": "keep-me"
    },
    "Notification": [],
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
	hooksObj, ok := doc["hooks"].(map[string]any)
	if !ok {
		t.Fatalf("missing hooks object: %v", doc["hooks"])
	}
	// Verify all Claude lifecycle events including StopFailure and SessionEnd are registered.
	for _, wantEv := range []string{"SessionStart", "UserPromptSubmit", "Stop", "StopFailure", "SessionEnd"} {
		if _, ok := hooksObj[wantEv]; !ok {
			t.Errorf("missing expected Claude external hook event %q", wantEv)
		}
	}
	// Non-array keys and untouched empty arrays under hooks must remain intact.
	if hooksObj["enabled"] != true {
		t.Errorf("hooks.enabled lost: %v", hooksObj["enabled"])
	}
	if notif, ok := hooksObj["Notification"].([]any); !ok || len(notif) != 0 {
		t.Errorf("untouched empty hooks.Notification lost: %#v", hooksObj["Notification"])
	}
	afterText := string(afterSetup)
	for _, keep := range []string{"echo pre-bash", "echo user-session-start", `"Grep"`, `"custom_meta"`} {
		if !strings.Contains(afterText, keep) {
			t.Errorf("settings.json lost %q:\n%s", keep, afterText)
		}
	}

	// Removing Mako leaves user keys, non-array keys, empty Notification array, PreToolUse, and user SessionStart hook intact.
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
	var docAfter map[string]any
	if err := json.Unmarshal(afterRemove, &docAfter); err != nil {
		t.Fatal(err)
	}
	hooksAfter, _ := docAfter["hooks"].(map[string]any)
	if hooksAfter["enabled"] != true {
		t.Errorf("hooks.enabled lost after remove: %v", hooksAfter["enabled"])
	}
	if notif, ok := hooksAfter["Notification"].([]any); !ok || len(notif) != 0 {
		t.Errorf("untouched empty hooks.Notification lost after remove: %#v", hooksAfter["Notification"])
	}
	for _, keep := range []string{"claude-opus-4-7", "echo pre-bash", "echo user-session-start", `"Grep"`, `"custom_meta"`} {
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

// P0 Finding 1: Tampered .mako-managed.json traversal keys and symlink escapes inside SkillDir.
func TestManifestPathTraversalAndSymlinkEscapesBlocked(t *testing.T) {
	env := newIsolatedExtEnv(t)
	claudeDir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", claudeDir)

	outsideDir := t.TempDir()
	victimPath := filepath.Join(outsideDir, "victim.txt")
	victimBody := []byte("important external file\n")
	if err := os.WriteFile(victimPath, victimBody, 0o600); err != nil {
		t.Fatal(err)
	}
	victimHash := sha256Hex(victimBody)

	// Also place a victim right above skills/mako (inside claudeDir).
	parentVictim := filepath.Join(claudeDir, "parent-victim.txt")
	if err := os.WriteFile(parentVictim, victimBody, 0o600); err != nil {
		t.Fatal(err)
	}

	opts := env.opts()
	opts.Agents = []string{"claude"}
	if _, err := SetupExternal(opts); err != nil {
		t.Fatal(err)
	}
	skillDir := filepath.Join(claudeDir, "skills", "mako")
	manifestPath := filepath.Join(skillDir, ManagedManifestFile)

	badKeys := []string{
		"../../parent-victim.txt",
		"../../../victim.txt",
		"..",
		".",
		"",
		"/etc/passwd",
		victimPath,
		`sub\..\..\parent-victim.txt`,
		ManagedManifestFile,
		"cli/" + ManagedManifestFile,
	}
	for _, badKey := range badKeys {
		tampered := fmt.Sprintf(`{"version":1,"agent":"claude","files":{%q:%q}}`, badKey, victimHash)
		if err := os.WriteFile(manifestPath, []byte(tampered), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := readManagedManifest(skillDir); err == nil {
			t.Fatalf("readManagedManifest accepted invalid key %q", badKey)
		}
		st, err := StatusExternal(opts)
		if err != nil {
			t.Fatalf("StatusExternal with bad key %q failed: %v", badKey, err)
		}
		if st[0].SkillStatus != StatusModified || !strings.Contains(strings.Join(st[0].Details, " "), ManagedManifestFile) {
			t.Fatalf("StatusExternal with bad key %q = %+v, want modified", badKey, st[0])
		}
		for _, force := range []bool{false, true} {
			callOpts := opts
			callOpts.Force = force
			if _, err := SetupExternal(callOpts); err == nil {
				t.Fatalf("SetupExternal(force=%v) accepted invalid manifest key %q", force, badKey)
			}
			if _, err := RemoveExternal(callOpts); err == nil {
				t.Fatalf("RemoveExternal(force=%v) accepted invalid manifest key %q", force, badKey)
			}
		}
		for _, vp := range []string{victimPath, parentVictim} {
			got, err := os.ReadFile(vp)
			if err != nil || !bytes.Equal(got, victimBody) {
				t.Fatalf("victim file %s altered after key %q: err=%v got=%q", vp, badKey, err, got)
			}
		}
	}

	// Restore clean manifest, then plant symlink escapes INSIDE SkillDir.
	if err := os.Remove(manifestPath); err != nil {
		t.Fatal(err)
	}
	forceOpts := opts
	forceOpts.Force = true
	if _, err := SetupExternal(forceOpts); err != nil {
		t.Fatal(err)
	}

	if runtime.GOOS != "windows" {
		// 1. Subdirectory symlink escape: skills/mako/cli -> outsideDir
		outsideCLIFile := filepath.Join(outsideDir, "projects-and-agents.md")
		if err := os.WriteFile(outsideCLIFile, victimBody, 0o600); err != nil {
			t.Fatal(err)
		}
		cliDir := filepath.Join(skillDir, "cli")
		if err := os.RemoveAll(cliDir); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideDir, cliDir); err != nil {
			t.Fatal(err)
		}
		// Tamper manifest hash to match victimBody so remove without os.Root would try to delete it!
		m, err := readManagedManifest(skillDir)
		if err != nil || m == nil {
			t.Fatalf("readManagedManifest: %v", err)
		}
		m.Files["cli/projects-and-agents.md"] = victimHash
		rawM, _ := json.Marshal(m)
		if err := os.WriteFile(manifestPath, rawM, 0o600); err != nil {
			t.Fatal(err)
		}

		for _, force := range []bool{false, true} {
			callOpts := opts
			callOpts.Force = force
			if _, err := RemoveExternal(callOpts); err == nil {
				t.Fatalf("RemoveExternal(force=%v) succeeded across subdir symlink escape", force)
			}
			if _, err := SetupExternal(callOpts); err == nil {
				t.Fatalf("SetupExternal(force=%v) succeeded across subdir symlink escape", force)
			}
			got, err := os.ReadFile(outsideCLIFile)
			if err != nil || !bytes.Equal(got, victimBody) {
				t.Fatalf("outside file %s altered across subdir symlink (force=%v): err=%v got=%q", outsideCLIFile, force, err, got)
			}
		}

		// Clean up subdir symlink and test direct file symlink: skills/mako/SKILL.md -> victimPath
		if err := os.Remove(cliDir); err != nil {
			t.Fatal(err)
		}
		if _, err := SetupExternal(forceOpts); err != nil {
			t.Fatal(err)
		}
		skillMD := filepath.Join(skillDir, "SKILL.md")
		if err := os.Remove(skillMD); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(victimPath, skillMD); err != nil {
			t.Fatal(err)
		}
		st, err := StatusExternal(opts)
		if err != nil {
			t.Fatal(err)
		}
		if st[0].SkillStatus != StatusModified {
			t.Fatalf("StatusExternal on symlinked SKILL.md = %+v, want modified", st[0])
		}
		if _, err := SetupExternal(opts); err == nil {
			t.Fatal("SetupExternal(force=false) should reject symlinked SKILL.md")
		}
		if _, err := RemoveExternal(opts); err == nil {
			t.Fatal("RemoveExternal(force=false) should reject symlinked SKILL.md")
		}
		// Force=true replaces/unlinks ONLY the symlink inside skillDir without altering victimPath.
		if _, err := SetupExternal(forceOpts); err != nil {
			t.Fatalf("SetupExternal(force=true) replacing symlink: %v", err)
		}
		if got, err := os.ReadFile(victimPath); err != nil || !bytes.Equal(got, victimBody) {
			t.Fatalf("victimPath altered after force setup: err=%v got=%q", err, got)
		}
	}
}

// P1 Finding 3: Second `mako skill setup` without --force must preserve an existing unmanaged user SKILL.md.
func TestDoubleSetupPreservesUnmanagedUserSkillMD(t *testing.T) {
	env := newIsolatedExtEnv(t)
	claudeDir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", claudeDir)

	skillDir := filepath.Join(claudeDir, "skills", "mako")
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	userSkillMD := filepath.Join(skillDir, "SKILL.md")
	userContent := "---\nname: mako\ndescription: Custom unmanaged user skill\n---\nMy private unmanaged skill\n"
	if err := os.WriteFile(userSkillMD, []byte(userContent), 0o644); err != nil {
		t.Fatal(err)
	}

	opts := env.opts()
	opts.Agents = []string{"claude"}

	for round := 1; round <= 3; round++ {
		if _, err := SetupExternal(opts); err != nil {
			t.Fatalf("SetupExternal round %d: %v", round, err)
		}
		got, err := os.ReadFile(userSkillMD)
		if err != nil || string(got) != userContent {
			t.Fatalf("round %d overwrote unmanaged user SKILL.md: err=%v got=%q", round, err, string(got))
		}
		// Managed sibling subfiles must still be installed.
		if _, err := os.Stat(filepath.Join(skillDir, "cli", "projects-and-agents.md")); err != nil {
			t.Fatalf("round %d missing managed subfile: %v", round, err)
		}
	}
}

// P1 Finding 4: `remove` retains .mako-managed.json with preserved hashes so subsequent setup/remove never destroys user edits keeping ManagedMarker.
func TestRemoveRetainsManifestForModifiedFilesKeepingMarker(t *testing.T) {
	env := newIsolatedExtEnv(t)
	openCodeRoot := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", openCodeRoot)

	opts := env.opts()
	opts.Agents = []string{"opencode"}
	if _, err := SetupExternal(opts); err != nil {
		t.Fatal(err)
	}

	skillDir := filepath.Join(openCodeRoot, "opencode", "skills", "mako")
	skillMD := filepath.Join(skillDir, "SKILL.md")
	pluginJS := filepath.Join(openCodeRoot, "opencode", "plugins", "mako-external.js")

	// User edits BOTH SKILL.md (keeping ManagedMarker!) and mako-external.js (keeping ExternalHookMarkerComment!).
	editedSkill := "---\nname: mako\ndescription: Locally edited\n---\nUser notes added\n" + ManagedMarker + "\n"
	if err := os.WriteFile(skillMD, []byte(editedSkill), 0o644); err != nil {
		t.Fatal(err)
	}
	editedPlugin := ExternalHookMarkerComment + "\n// User customized OpenCode hook\nexport const MakoExternalPlugin = async () => ({});\n"
	if err := os.WriteFile(pluginJS, []byte(editedPlugin), 0o644); err != nil {
		t.Fatal(err)
	}

	// First remove without --force removes unmodified subfiles, preserves edited files, and retains .mako-managed.json.
	rem1, err := RemoveExternal(opts)
	if err != nil {
		t.Fatalf("first RemoveExternal: %v", err)
	}
	if rem1[0].Status != StatusModified || rem1[0].Action != "removed" {
		t.Fatalf("first RemoveExternal = %+v, want modified/removed", rem1[0])
	}
	if _, err := os.Stat(filepath.Join(skillDir, "cli", "projects-and-agents.md")); !os.IsNotExist(err) {
		t.Fatalf("expected unmodified subfile removed, err=%v", err)
	}
	retained, err := readManagedManifest(skillDir)
	if err != nil || retained == nil {
		t.Fatalf("expected retained manifest, got (%+v, %v)", retained, err)
	}
	if len(retained.Files) != 1 || retained.Files["SKILL.md"] == "" || len(retained.HookFiles) != 1 {
		t.Fatalf("unexpected retained manifest entries: %+v", retained)
	}

	// Second remove without --force MUST NOT delete the edited files!
	rem2, err := RemoveExternal(opts)
	if err != nil {
		t.Fatalf("second RemoveExternal: %v", err)
	}
	if rem2[0].Status != StatusModified || rem2[0].Action != "unchanged" {
		t.Fatalf("second RemoveExternal = %+v, want modified/unchanged", rem2[0])
	}
	if got, _ := os.ReadFile(skillMD); string(got) != editedSkill {
		t.Fatalf("second RemoveExternal clobbered edited SKILL.md: %q", string(got))
	}
	if got, _ := os.ReadFile(pluginJS); string(got) != editedPlugin {
		t.Fatalf("second RemoveExternal clobbered edited pluginJS: %q", string(got))
	}

	// Subsequent setup without --force MUST NOT overwrite the edited files either!
	if _, err := SetupExternal(opts); err != nil {
		t.Fatalf("subsequent SetupExternal: %v", err)
	}
	if got, _ := os.ReadFile(skillMD); string(got) != editedSkill {
		t.Fatalf("subsequent SetupExternal overwrote edited SKILL.md: %q", string(got))
	}
	if got, _ := os.ReadFile(pluginJS); string(got) != editedPlugin {
		t.Fatalf("subsequent SetupExternal overwrote edited pluginJS: %q", string(got))
	}

	// Remove WITH --force deletes everything including .mako-managed.json.
	forceOpts := opts
	forceOpts.Force = true
	remForce, err := RemoveExternal(forceOpts)
	if err != nil {
		t.Fatalf("RemoveExternal(--force): %v", err)
	}
	if remForce[0].Status != StatusMissing {
		t.Fatalf("RemoveExternal(--force) = %+v, want missing", remForce[0])
	}
	if _, err := os.Stat(skillDir); !os.IsNotExist(err) {
		t.Fatalf("expected skillDir removed after --force, err=%v", err)
	}
}

// P1 Finding 5 & P2 Finding 11c: Symlinked parent dirs (skills/, plugins/, extensions/) and symlinked config files (settings.json, hooks.json) must never be unlinked or replaced with regular files.
func TestSymlinkedParentDirsAndConfigFilesPreserved(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink Stow/Chezmoi test on POSIX")
	}
	env := newIsolatedExtEnv(t)
	dotfiles := t.TempDir()

	// Stow-style targets in dotfiles repo.
	realClaudeSkills := filepath.Join(dotfiles, "claude-skills")
	realClaudeSettings := filepath.Join(dotfiles, "claude-settings.json")
	realOpenCodePlugins := filepath.Join(dotfiles, "opencode-plugins")
	realPiExtensions := filepath.Join(dotfiles, "pi-extensions")
	realCodexHooks := filepath.Join(dotfiles, "codex-hooks.json")

	for _, d := range []string{
		filepath.Join(realClaudeSkills, "other-user-skill"),
		realOpenCodePlugins,
		realPiExtensions,
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	otherSkill := filepath.Join(realClaudeSkills, "other-user-skill", "SKILL.md")
	if err := os.WriteFile(otherSkill, []byte("# User's own Stow skill\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(realClaudeSettings, []byte("{\"theme\":\"dark\"}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(realCodexHooks, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	claudeDir := filepath.Join(env.home, ".claude")
	codexDir := filepath.Join(env.home, ".codex")
	openCodeDir := filepath.Join(env.home, ".config", "opencode")
	piDir := filepath.Join(env.home, ".pi", "agent")
	for _, d := range []string{claudeDir, codexDir, openCodeDir, piDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}

	symlinks := map[string]string{
		filepath.Join(claudeDir, "skills"):        realClaudeSkills,
		filepath.Join(claudeDir, "settings.json"): realClaudeSettings,
		filepath.Join(codexDir, "hooks.json"):     realCodexHooks,
		filepath.Join(openCodeDir, "plugins"):     realOpenCodePlugins,
		filepath.Join(piDir, "extensions"):        realPiExtensions,
	}
	for linkPath, target := range symlinks {
		if err := os.Symlink(target, linkPath); err != nil {
			t.Fatal(err)
		}
	}

	allOpts := env.opts()
	allOpts.All = true
	if _, err := SetupExternal(allOpts); err != nil {
		t.Fatalf("SetupExternal: %v", err)
	}

	// Verify config symlinks were NOT replaced by regular files during atomic write!
	for linkPath := range symlinks {
		fi, err := os.Lstat(linkPath)
		if err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("after SetupExternal, %s is no longer a symlink (fi=%v, err=%v)", linkPath, fi, err)
		}
	}
	gotSettings, err := os.ReadFile(realClaudeSettings)
	if err != nil || !strings.Contains(string(gotSettings), `"SessionStart"`) || !strings.Contains(string(gotSettings), `"dark"`) {
		t.Fatalf("realClaudeSettings not updated through symlink: err=%v body=%s", err, gotSettings)
	}

	// RemoveExternal must NOT unlink any symlinked parent directory or symlinked hooks.json!
	if _, err := RemoveExternal(allOpts); err != nil {
		t.Fatalf("RemoveExternal: %v", err)
	}
	for linkPath := range symlinks {
		fi, err := os.Lstat(linkPath)
		if err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("after RemoveExternal, %s was unlinked or replaced (fi=%v, err=%v)", linkPath, fi, err)
		}
	}
	if _, err := os.Stat(otherSkill); err != nil {
		t.Fatalf("other user skill inside symlinked skills/ was affected: %v", err)
	}
}

// P1 Finding 10: Ownership unification between SyncToDir (daemon syncBuiltinSkills) and SetupExternal/StatusExternal/RemoveExternal.
func TestDaemonSyncBuiltinSkillsAndExternalCLIUnifiedOwnership(t *testing.T) {
	env := newIsolatedExtEnv(t)
	claudeDir := filepath.Join(env.home, ".claude")
	claudeSkills := filepath.Join(claudeDir, "skills")
	if err := os.MkdirAll(claudeDir, 0o755); err != nil {
		t.Fatal(err)
	}

	opts := env.opts()
	opts.Agents = []string{"claude"}

	// 1. Daemon's syncBuiltinSkills runs on isolate_home=false BEFORE user ever ran `mako skill setup`.
	if err := SyncToDir(claudeSkills); err != nil {
		t.Fatalf("SyncToDir: %v", err)
	}
	st, err := StatusExternal(opts)
	if err != nil {
		t.Fatalf("StatusExternal: %v", err)
	}
	// SkillStatus must be installed (NOT "missing .mako-managed.json manifest"!), while HookStatus is missing.
	if st[0].SkillStatus != StatusInstalled || st[0].HookStatus != StatusMissing {
		t.Fatalf("after daemon SyncToDir: got %+v, want skill=installed hook=missing", st[0])
	}
	if strings.Contains(strings.Join(st[0].Details, " "), ManagedManifestFile) {
		t.Fatalf("StatusExternal reported spurious missing manifest detail: %v", st[0].Details)
	}

	// 2. User runs SetupExternal, edits SKILL.md keeping ManagedMarker, and daemon runs SyncToDir again.
	if _, err := SetupExternal(opts); err != nil {
		t.Fatal(err)
	}
	skillMD := filepath.Join(claudeSkills, "mako", "SKILL.md")
	customWithMarker := "---\nname: mako\ndescription: Custom\n---\nKeep my edits across daemon restart\n" + ManagedMarker + "\n"
	if err := os.WriteFile(skillMD, []byte(customWithMarker), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := SyncToDir(claudeSkills); err != nil {
		t.Fatalf("SyncToDir after user edit: %v", err)
	}
	if got, _ := os.ReadFile(skillMD); string(got) != customWithMarker {
		t.Fatalf("SyncToDir clobbered locally edited SKILL.md that kept ManagedMarker: %q", string(got))
	}

	// 3. User runs `mako skill remove --force`, then daemon restarts and calls SyncToDir / EnsureAgentSkills:
	// opt-out must prevent resurrecting the removed skill!
	forceOpts := opts
	forceOpts.Force = true
	if _, err := RemoveExternal(forceOpts); err != nil {
		t.Fatal(err)
	}
	if err := SyncToDir(claudeSkills); err != nil {
		t.Fatal(err)
	}
	if err := EnsureAgentSkills("claude", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(claudeSkills, "mako")); !os.IsNotExist(err) {
		t.Fatalf("SyncToDir resurrected removed skill directory after RemoveExternal: err=%v", err)
	}
	stAfterRestart, err := StatusExternal(opts)
	if err != nil || stAfterRestart[0].Status != StatusMissing {
		t.Fatalf("StatusExternal after daemon sync = %+v, err=%v, want missing", stAfterRestart, err)
	}

	// 4. Re-running `mako skill setup` clears the opt-out and installs cleanly.
	reinstalled, err := SetupExternal(opts)
	if err != nil || reinstalled[0].Status != StatusInstalled {
		t.Fatalf("SetupExternal re-opt-in = %+v, err=%v", reinstalled, err)
	}
}

// P2 Finding 11b: Relative MAKO_HOME normalization and stable core.LinkStable hook binary path.
func TestRelativeMakoHomeAndStableCoreLink(t *testing.T) {
	work := t.TempDir()
	t.Chdir(work)

	home := t.TempDir()
	claudeDir := filepath.Join(home, ".claude")
	if err := os.MkdirAll(claudeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CLAUDE_CONFIG_DIR", claudeDir)
	t.Setenv("MAKO_HOME", filepath.Join(".", "rel-mako"))

	srcBinDir := t.TempDir()
	ext := ""
	if runtime.GOOS == "windows" {
		ext = ".exe"
	}
	srcCore := filepath.Join(srcBinDir, "mako-core"+ext)
	if err := os.WriteFile(srcCore, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MAKO_CORE_BIN", filepath.Join(".", "rel-core-unused")) // nonexistent relative env falls through to FindBinary

	opts := ExternalOptions{
		Agents: []string{"claude"},
		FindBinary: func(program string, _ ...string) (string, error) {
			if program == "mako-core" {
				return srcCore, nil
			}
			if program == "claude" {
				return "/usr/local/bin/claude", nil
			}
			return "", exec.ErrNotFound
		},
	}

	res, err := SetupExternal(opts)
	if err != nil {
		t.Fatalf("SetupExternal with relative MAKO_HOME: %v", err)
	}
	if res[0].Status != StatusInstalled {
		t.Fatalf("status = %+v, want installed", res[0])
	}

	rawSettings, err := os.ReadFile(filepath.Join(claudeDir, "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	absMakoHome, err := filepath.Abs(filepath.Join(".", "rel-mako"))
	if err != nil {
		t.Fatal(err)
	}
	// Long temporary paths can put Unix sockets outside MAKO_HOME.
	runDir, err := makoenv.RunDirPath(absMakoHome)
	if err != nil {
		t.Fatal(err)
	}
	wantStableBin := filepath.Join(runDir, "cores", "bin", core.StableName())
	wantSock := filepath.Join(runDir, "hooks.sock")
	text := string(rawSettings)
	if !strings.Contains(text, wantSock) {
		t.Fatalf("settings.json did not contain absolute hooks.sock %q:\n%s", wantSock, text)
	}
	if !strings.Contains(text, wantStableBin) {
		t.Fatalf("settings.json did not use stable core link %q:\n%s", wantStableBin, text)
	}

	// StatusExternal from a completely different working directory still resolves the same absolute paths!
	t.Chdir(t.TempDir())
	t.Setenv("MAKO_HOME", absMakoHome)
	st, err := StatusExternal(opts)
	if err != nil || st[0].Status != StatusInstalled {
		t.Fatalf("StatusExternal from different cwd = %+v, err=%v", st, err)
	}
}

func TestExternalShellHookNoOpsOutsideMako(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell guard test")
	}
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

func FuzzMergeJSONHooks(f *testing.F) {
	seeds := [][]byte{
		{},
		[]byte("{}"),
		[]byte("\xef\xbb\xbf{\"theme\":\"dark\"}"),
		[]byte(`{"hooks":null,"model":"sonnet"}`),
		[]byte(`{"hooks":{"enabled":true,"state":{"k":"v"},"PreToolUse":[],"SessionStart":[{"matcher":"startup","hooks":[{"type":"command","command":"echo hi"}]}]}}`),
		[]byte(`{"hooks":{"LegacyEvent":[{"hooks":[{"type":"command","command":"/bin/mako-core hook /tmp/hooks.sock LegacyEvent --agent claude --external"}]}]}}`),
		[]byte(`{"hooks":{"SessionStart":"not-an-array"}}`),
		[]byte(`[]`),
		[]byte(`"not-an-object"`),
		[]byte(`{malformed`),
	}
	for _, s := range seeds {
		f.Add(s, false)
		f.Add(s, true)
	}

	f.Fuzz(func(t *testing.T, seed []byte, isCodex bool) {
		agentName := "claude"
		if isCodex {
			agentName = "codex"
		}
		dir := t.TempDir()
		p := filepath.Join(dir, "hooks.json")
		if err := os.WriteFile(p, seed, 0o600); err != nil {
			t.Fatal(err)
		}

		origDoc, _, origParseErr := parseJSONObjectFile(p)
		_, upsertErr := upsertJSONHooksFile(p, agentName, "/bin/mako-core", "/tmp/hooks.sock", isCodex)
		if upsertErr != nil {
			if origParseErr == nil && origDoc != nil {
				// If top-level parsed cleanly, upsert may only fail when "hooks" is not an object
				// or a target event under "hooks" is neither null nor a JSON array.
				_, _ = inspectJSONHooksStatus(p, agentName, "/bin/mako-core", "/tmp/hooks.sock")
			}
			return
		}

		st, details := inspectJSONHooksStatus(p, agentName, "/bin/mako-core", "/tmp/hooks.sock")
		if st != StatusInstalled {
			t.Fatalf("after upsert, inspectJSONHooksStatus = %q (%v) for seed=%q", st, details, string(seed))
		}

		// Idempotent second upsert must report changed == false and stay StatusInstalled.
		changed2, err := upsertJSONHooksFile(p, agentName, "/bin/mako-core", "/tmp/hooks.sock", isCodex)
		if err != nil || changed2 {
			t.Fatalf("second upsert changed=%v err=%v", changed2, err)
		}

		// Verify top-level non-hooks keys and non-array / untouched empty-array hooks keys survived.
		mergedDoc, _, err := parseJSONObjectFile(p)
		if err != nil {
			t.Fatalf("parse merged doc: %v", err)
		}
		for k := range origDoc {
			if k == "hooks" {
				continue
			}
			if _, ok := mergedDoc[k]; !ok {
				t.Fatalf("top-level key %q lost during upsert", k)
			}
		}
		var origHooks, mergedHooks map[string]json.RawMessage
		if origDoc != nil && !isJSONNullOrEmpty(origDoc["hooks"]) && json.Unmarshal(origDoc["hooks"], &origHooks) == nil {
			_ = json.Unmarshal(mergedDoc["hooks"], &mergedHooks)
			targets := externalHookEventsForAgent(agentName)
			for hk, hv := range origHooks {
				if slices.Contains(targets, hk) {
					continue
				}
				if !isJSONArrayRaw(hv) {
					if _, ok := mergedHooks[hk]; !ok {
						t.Fatalf("non-array hooks.%s lost during upsert", hk)
					}
				} else {
					var arr []json.RawMessage
					if json.Unmarshal(hv, &arr) == nil && len(arr) == 0 {
						if _, ok := mergedHooks[hk]; !ok {
							t.Fatalf("untouched empty array hooks.%s lost during upsert", hk)
						}
					}
				}
			}
		}

		// Removing Mako hooks must transition status back to StatusMissing.
		removed, err := removeJSONHooksFromFile(p, agentName, isCodex)
		if err != nil || !removed {
			t.Fatalf("removeJSONHooksFromFile removed=%v err=%v", removed, err)
		}
		stAfter, _ := inspectJSONHooksStatus(p, agentName, "/bin/mako-core", "/tmp/hooks.sock")
		if stAfter != StatusMissing {
			t.Fatalf("after remove, status = %q, want missing", stAfter)
		}
	})
}

// Setup and remove delete what the manifest names; a manifest naming a file
// outside the skill is refused whole.
func TestManagedManifestNamesOnlyFilesOfTheSkill(t *testing.T) {
	t.Parallel()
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
