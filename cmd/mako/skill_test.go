package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/agent/skills"
)

func isolateSkillCLITestEnv(t *testing.T) (homeDir, binDir string) {
	t.Helper()
	homeDir = t.TempDir()
	makoHome := t.TempDir()
	binDir = t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("USERPROFILE", homeDir)
	t.Setenv("MAKO_HOME", makoHome)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(homeDir, ".claude"))
	t.Setenv("CODEX_HOME", filepath.Join(homeDir, ".codex"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(homeDir, ".config"))
	t.Setenv("PI_CODING_AGENT_DIR", filepath.Join(homeDir, ".pi", "agent"))
	t.Setenv("PATH", binDir)
	return homeDir, binDir
}

func writeFakeAgentExecutable(t *testing.T, dir, name string) string {
	t.Helper()
	file := name
	content := []byte("#!/bin/sh\nexit 0\n")
	if runtime.GOOS == "windows" {
		file = name + ".cmd"
		content = []byte("@echo off\r\n")
	}
	p := filepath.Join(dir, file)
	if err := os.WriteFile(p, content, 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestSkillCLISetupStatusRemoveTextAndJSON(t *testing.T) {
	homeDir, binDir := isolateSkillCLITestEnv(t)

	// Fake only claude on PATH and codex via existing config dir; opencode and pi remain undetected.
	writeFakeAgentExecutable(t, binDir, "claude")
	writeFakeAgentExecutable(t, binDir, "mako-core")
	codexDir := filepath.Join(homeDir, ".codex")
	if err := os.MkdirAll(codexDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(codexDir, "config.toml"), []byte("model = \"gpt-5\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	claudeDir := filepath.Join(homeDir, ".claude")
	if err := os.MkdirAll(claudeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(claudeDir, "settings.json"), []byte(`{"theme":"dark"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Initial `mako skill --json` reports detected vs missing without touching disk.
	var out, errBuf bytes.Buffer
	if err := skillCmd([]string{"--json"}, &out, &errBuf); err != nil {
		t.Fatalf("skill --json: %v", err)
	}
	var report skillReportJSON
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("unmarshal status json: %v\n%s", err, out.String())
	}
	if len(report.Agents) != 4 {
		t.Fatalf("len(Agents) = %d, want 4", len(report.Agents))
	}
	byAgent := map[string]skills.AgentIntegrationStatus{}
	for _, it := range report.Agents {
		byAgent[it.Agent] = it
	}
	if !byAgent["claude"].Detected || byAgent["claude"].Status != skills.StatusMissing {
		t.Fatalf("initial claude status = %+v", byAgent["claude"])
	}
	if !byAgent["codex"].Detected || byAgent["codex"].Status != skills.StatusMissing {
		t.Fatalf("initial codex status = %+v", byAgent["codex"])
	}
	if byAgent["opencode"].Detected || byAgent["pi"].Detected {
		t.Fatalf("expected opencode and pi undetected: opencode=%+v pi=%+v", byAgent["opencode"], byAgent["pi"])
	}

	// 2. `mako skill setup --json` installs detected agents (claude, codex) and skips undetected ones.
	out.Reset()
	if err := skillCmd([]string{"setup", "--json"}, &out, &errBuf); err != nil {
		t.Fatalf("skill setup --json: %v", err)
	}
	report = skillReportJSON{}
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("unmarshal setup json: %v", err)
	}
	byAgent = map[string]skills.AgentIntegrationStatus{}
	for _, it := range report.Agents {
		byAgent[it.Agent] = it
	}
	if byAgent["claude"].Action != "installed" || byAgent["claude"].Status != skills.StatusInstalled {
		t.Fatalf("setup claude = %+v", byAgent["claude"])
	}
	if byAgent["codex"].Action != "installed" || byAgent["codex"].SkillStatus != skills.StatusInstalled || byAgent["codex"].HookStatus != skills.StatusOutdated || byAgent["codex"].Status != skills.StatusOutdated {
		t.Fatalf("setup codex (untrusted config.toml) = %+v", byAgent["codex"])
	}
	if byAgent["opencode"].Action != "skipped" || byAgent["pi"].Action != "skipped" {
		t.Fatalf("expected opencode/pi skipped: opencode=%+v pi=%+v", byAgent["opencode"], byAgent["pi"])
	}

	// 3. `mako skill setup --all` installs remaining agents (opencode, pi) and prints text table.
	out.Reset()
	if err := skillCmd([]string{"setup", "--all"}, &out, &errBuf); err != nil {
		t.Fatalf("skill setup --all: %v", err)
	}
	if !strings.Contains(out.String(), "AGENT") || !strings.Contains(out.String(), "opencode") || !strings.Contains(out.String(), "installed") {
		t.Fatalf("unexpected setup --all output:\n%s", out.String())
	}

	// 4. Local edit marks agent `modified` in `mako skill status -agent pi`.
	piSkill := filepath.Join(homeDir, ".pi", "agent", "skills", "mako", "SKILL.md")
	if err := os.WriteFile(piSkill, []byte("custom user edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := skillCmd([]string{"status", "-agent", "pi"}, &out, &errBuf); err != nil {
		t.Fatalf("skill status -agent pi: %v", err)
	}
	if !strings.Contains(out.String(), "modified") || !strings.Contains(out.String(), "note [pi]:") {
		t.Fatalf("expected modified status and note:\n%s", out.String())
	}

	// 5. `mako skill remove --json` removes clean installs, preserves user settings and modified pi file.
	out.Reset()
	if err := skillCmd([]string{"remove", "--json"}, &out, &errBuf); err != nil {
		t.Fatalf("skill remove --json: %v", err)
	}
	report = skillReportJSON{}
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatalf("unmarshal remove json: %v", err)
	}
	byAgent = map[string]skills.AgentIntegrationStatus{}
	for _, it := range report.Agents {
		byAgent[it.Agent] = it
	}
	if byAgent["claude"].Status != skills.StatusMissing || byAgent["codex"].Status != skills.StatusMissing || byAgent["opencode"].Status != skills.StatusMissing {
		t.Fatalf("expected claude/codex/opencode missing after remove: %+v", byAgent)
	}
	// User theme key in settings.json and user config.toml remain intact.
	rawSettings, err := os.ReadFile(filepath.Join(claudeDir, "settings.json"))
	if err != nil {
		t.Fatalf("read preserved claude settings.json: %v", err)
	}
	if !strings.Contains(string(rawSettings), `"theme": "dark"`) || strings.Contains(string(rawSettings), "hooks") {
		t.Fatalf("unexpected claude settings.json after remove:\n%s", rawSettings)
	}
	rawCodexToml, err := os.ReadFile(filepath.Join(codexDir, "config.toml"))
	if err != nil || string(rawCodexToml) != "model = \"gpt-5\"\n" {
		t.Fatalf("codex config.toml altered: err=%v body=%q", err, rawCodexToml)
	}
	// Modified pi skill file was preserved without --force, then removed with `rm -agent pi --force`.
	if _, err := os.Stat(piSkill); err != nil {
		t.Fatalf("expected modified pi SKILL.md preserved without --force: %v", err)
	}
	out.Reset()
	if err := skillCmd([]string{"rm", "-agent", "pi", "--force", "--json"}, &out, &errBuf); err != nil {
		t.Fatalf("skill rm -agent pi --force: %v", err)
	}
	if _, err := os.Stat(piSkill); !os.IsNotExist(err) {
		t.Fatalf("expected pi SKILL.md removed with --force, stat err=%v", err)
	}
}

func TestSkillCLIHelpErrorsAndOfflineRunDispatch(t *testing.T) {
	isolateSkillCLITestEnv(t)

	for _, helpArgs := range [][]string{{"--help"}, {"status", "-h"}, {"setup", "-h"}, {"remove", "-h"}} {
		var out, errBuf bytes.Buffer
		if err := skillCmd(helpArgs, &out, &errBuf); err != nil {
			t.Fatalf("skillCmd(%v) error: %v", helpArgs, err)
		}
		if !strings.Contains(out.String(), "Usage:") {
			t.Fatalf("skillCmd(%v) missing Usage: %q", helpArgs, out.String())
		}
	}

	var out, errBuf bytes.Buffer
	if err := skillCmd([]string{"bogus"}, &out, &errBuf); err == nil {
		t.Fatal("expected error for unknown skill subcommand")
	}
	if err := skillCmd([]string{"setup", "-agent", "unknown-cli"}, &out, &errBuf); err == nil {
		t.Fatal("expected error for unsupported -agent value")
	}
	if err := skillCmd([]string{"status", "extra"}, &out, &errBuf); err == nil {
		t.Fatal("expected error for unexpected positional arg")
	}

	// Verify top-level run() dispatches `mako skill status --json` offline without dialing a daemon.
	origStdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	runErr := run([]string{"skill", "status", "--json"}, "/nonexistent/mako.sock", false, "", "", false, "", false, false, nil)
	_ = w.Close()
	os.Stdout = origStdout
	var captured bytes.Buffer
	_, _ = captured.ReadFrom(r)
	_ = r.Close()
	if runErr != nil {
		t.Fatalf("run(skill status --json) failed: %v", runErr)
	}
	if !strings.Contains(captured.String(), `"agents"`) {
		t.Fatalf("unexpected run(skill status --json) output:\n%s", captured.String())
	}
}
