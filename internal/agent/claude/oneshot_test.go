package claude

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/agent"
)

func TestPrepareOneShotDisablesHooksByDefault(t *testing.T) {
	a := New()

	l := agent.Launch{Command: []string{"claude", "--model", "claude-sonnet-4-6"}}
	if _, err := a.PrepareOneShot(&l, agent.OneShotRequest{Prompt: "summarize", Format: "json"}, "", ""); err != nil {
		t.Fatalf("PrepareOneShot: %v", err)
	}

	idx := slices.Index(l.Command, "--settings")
	if idx < 0 || idx+1 >= len(l.Command) {
		t.Fatalf("expected --settings flag in %q", l.Command)
	}
	if l.Command[idx+1] != `{"disableAllHooks":true}` {
		t.Fatalf("--settings value = %q, want %q", l.Command[idx+1], `{"disableAllHooks":true}`)
	}

	// Caller-supplied --settings must not be duplicated or overwritten.
	l2 := agent.Launch{Command: []string{"claude", "--settings", `{"custom":true}`}}
	if _, err := a.PrepareOneShot(&l2, agent.OneShotRequest{Prompt: "summarize", Format: "text"}, "", ""); err != nil {
		t.Fatalf("PrepareOneShot(custom): %v", err)
	}
	count := 0
	for _, arg := range l2.Command {
		if arg == "--settings" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("expected exactly 1 --settings flag when caller supplied one, got %d in %q", count, l2.Command)
	}

	// --settings=... form must also be respected and merged with disableAllHooks.
	l3 := agent.Launch{Command: []string{"claude", `--settings={"custom":true}`}}
	if _, err := a.PrepareOneShot(&l3, agent.OneShotRequest{Prompt: "summarize", Format: "text"}, "", ""); err != nil {
		t.Fatalf("PrepareOneShot(equals): %v", err)
	}
	if slices.Contains(l3.Command, "--settings") {
		t.Fatalf("unexpected extra --settings when --settings=... was present: %q", l3.Command)
	}
	if l3.Command[1] != `--settings={"custom":true,"disableAllHooks":true}` {
		t.Fatalf("expected merged disableAllHooks in --settings=..., got %q", l3.Command[1])
	}

	// Pre-existing attribution settings from WithCommitSignature keep attribution and add disableAllHooks.
	l4 := agent.Launch{Command: []string{"claude"}}
	a.WithCommitSignature(&l4, false)
	if _, err := a.PrepareOneShot(&l4, agent.OneShotRequest{Prompt: "summarize", Format: "text"}, "", ""); err != nil {
		t.Fatalf("PrepareOneShot(attribution): %v", err)
	}
	idx4 := slices.Index(l4.Command, "--settings")
	if idx4 < 0 || idx4+1 >= len(l4.Command) {
		t.Fatalf("expected --settings in %q", l4.Command)
	}
	if l4.Command[idx4+1] != `{"attribution":{"commit":"","pr":""},"disableAllHooks":true}` {
		t.Fatalf("merged one-shot settings = %q", l4.Command[idx4+1])
	}
}

func TestPrepareOneShotNoToolsStripsAllConflictFlags(t *testing.T) {
	a := New()

	l := agent.Launch{
		Command: []string{
			"claude",
			// Safe read-only inference allowlist flags (must survive)
			"--model", "claude-sonnet-4-6",
			"--fallback-model", "claude-haiku-4-5",
			"--max-budget-usd", "0.25",
			"--betas", "interleaved-thinking-2025-05-14",
			"--system-prompt", "Be concise.",
			"--append-system-prompt", "No tools.",
			"--verbose",
			// Variadic flags (multi-arg and =value, must be stripped)
			"--tools", "Bash", "Read",
			"--allowedTools", "Bash(git:*)", "Edit",
			"--allowed-tools=Read,Write",
			"--disallowedTools", "WebFetch", "WebSearch",
			"--disallowed-tools=Bash",
			"--mcp-config", "/tmp/a.json", "/tmp/b.json",
			"--add-dir", "/tmp/dir1", "/tmp/dir2",
			"--file", "/tmp/f1.txt", "/tmp/f2.txt",
			"--plugin-dir", "/tmp/plug1", "/tmp/plug2",
			// Valued flags (space and =value, must be stripped)
			"--setting-sources", "user,project",
			"--permission-mode", "bypassPermissions",
			"--plugin-url", "https://example.com/plugin.tgz",
			"--permission-prompts", "auto",
			"--permission-prompt-tool", "mcp__perm__ask",
			"--agent", "reviewer",
			"--agents", `{"reviewer":{"prompt":"hi"}}`,
			"--session-id", "11111111-2222-3333-4444-555555555555",
			"--output-format", "stream-json",
			// Optional-valued flags (with value, =value, and bare before next flag)
			"--worktree", "wt-branch",
			"-w",
			"--from-pr=42",
			"--resume", "prev-sess",
			"-r",
			// Bool flags (bare and =true/=false, must be stripped)
			"--dangerously-skip-permissions=true",
			"--allow-dangerously-skip-permissions=true",
			"--strict-mcp-config=false",
			"--disable-slash-commands=false",
			"--no-session-persistence=false",
			"--chrome",
			"--brief=true",
			"--ide",
			"--continue",
			"-c",
			"--fork-session=true",
			"--print=false",
			"-p",
			"--bg",
			"--background=true",
			"--desktop",
			// Benign flag after optional-valued/bool flags must survive
			"--effort", "low",
		},
	}

	if _, err := a.PrepareOneShot(&l, agent.OneShotRequest{Prompt: "answer", Format: "text", NoTools: true}, "", ""); err != nil {
		t.Fatalf("PrepareOneShot(NoTools): %v", err)
	}

	// Verify allowlisted inference flags and enforced zero-tool flags survived.
	wantPresent := []string{
		"--model", "claude-sonnet-4-6",
		"--fallback-model", "claude-haiku-4-5",
		"--max-budget-usd", "0.25",
		"--betas", "interleaved-thinking-2025-05-14",
		"--system-prompt", "Be concise.",
		"--append-system-prompt", "No tools.",
		"--verbose",
		"--effort", "low",
		"--print", "--no-session-persistence",
		"--tools", "",
		"--strict-mcp-config",
		"--setting-sources", "",
		"--disable-slash-commands",
		"--permission-prompts", "none",
		"--output-format", "text",
	}
	for i := range wantPresent {
		if !slices.Contains(l.Command, wantPresent[i]) {
			t.Fatalf("missing expected arg %q in %q", wantPresent[i], l.Command)
		}
	}

	// Verify none of the forbidden flags or their values survived.
	forbidden := []string{
		"Bash", "Read", "Bash(git:*)", "Edit", "Read,Write",
		"WebFetch", "WebSearch", "--disallowedTools", "--disallowed-tools",
		"--allowedTools", "--allowed-tools", "--mcp-config", "/tmp/a.json", "/tmp/b.json",
		"--add-dir", "/tmp/dir1", "/tmp/dir2",
		"--file", "/tmp/f1.txt", "/tmp/f2.txt",
		"--plugin-dir", "/tmp/plug1", "/tmp/plug2",
		"user,project", "--permission-mode", "bypassPermissions",
		"--plugin-url", "https://example.com/plugin.tgz",
		"auto", "--permission-prompt-tool", "mcp__perm__ask",
		"--agent", "reviewer", "--agents",
		"--session-id", "11111111-2222-3333-4444-555555555555",
		"stream-json",
		"--worktree", "wt-branch", "-w", "--from-pr", "prev-sess", "--resume", "-r",
		"--dangerously-skip-permissions", "--allow-dangerously-skip-permissions",
		"--strict-mcp-config=false", "--disable-slash-commands=false",
		"--no-session-persistence=false", "--print=false", "-p",
		"--chrome", "--brief", "--ide", "--continue", "-c", "--fork-session",
		"--bg", "--background", "--desktop",
	}
	for _, arg := range l.Command {
		for _, bad := range forbidden {
			if arg == bad || strings.HasPrefix(arg, bad+"=") {
				t.Fatalf("forbidden arg %q survived in %q", arg, l.Command)
			}
		}
	}

	// Verify exact values for paired zero-tool flags.
	assertFlagVal := func(flag, want string) {
		t.Helper()
		idx := slices.Index(l.Command, flag)
		if idx < 0 || idx+1 >= len(l.Command) || l.Command[idx+1] != want {
			t.Fatalf("%s value in %q != %q", flag, l.Command, want)
		}
	}
	assertFlagVal("--tools", "")
	assertFlagVal("--setting-sources", "")
	assertFlagVal("--permission-prompts", "none")
	assertFlagVal("--output-format", "text")
}

func TestPrepareOneShotNoToolsRejectsDisallowedFlagsAndPositionals(t *testing.T) {
	a := New()
	cases := []struct {
		name string
		cmd  []string
	}{
		{name: "debug-file", cmd: []string{"claude", "--model", "claude-haiku-4-5", "--debug-file", "/tmp/leak.log"}},
		{name: "debug-file-eq", cmd: []string{"claude", "--debug-file=/tmp/leak.log"}},
		{name: "environment", cmd: []string{"claude", "--environment", "prod"}},
		{name: "remote-control-with-name", cmd: []string{"claude", "--remote-control", "my-session"}},
		{name: "remote-control-eq", cmd: []string{"claude", "--remote-control=my-session"}},
		{name: "remote-control-bare", cmd: []string{"claude", "--remote-control"}},
		{name: "unknown-flag", cmd: []string{"claude", "--totally-unknown-flag"}},
		{name: "unknown-flag-with-val", cmd: []string{"claude", "--totally-unknown-flag", "val"}},
		{name: "double-dash-and-positionals", cmd: []string{"claude", "--model", "claude-haiku-4-5", "--", "positional-prompt", "--tools", "Bash"}},
		{name: "stray-positional", cmd: []string{"claude", "--model", "claude-haiku-4-5", "stray-positional"}},
		{name: "missing-allowed-value", cmd: []string{"claude", "--model"}},
		{name: "missing-betas-value", cmd: []string{"claude", "--betas", "--verbose"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l := agent.Launch{Command: slices.Clone(tc.cmd)}
			if _, err := a.PrepareOneShot(&l, agent.OneShotRequest{Prompt: "side q", Format: "text", NoTools: true}, "", ""); err == nil {
				t.Fatalf("expected error for %q under NoTools, got cmd=%q", tc.cmd, l.Command)
			}
		})
	}
}

func TestPrepareOneShotNoToolsSettingsSanitizationAndFailClosed(t *testing.T) {
	a := New()
	dir := t.TempDir()

	// 1. Unreadable --settings file fails closed without leaking the raw value.
	secretPath := filepath.Join(dir, "SUPER_SECRET_PATH_TOKEN_123.json")
	lMissing := agent.Launch{Command: []string{"claude", "--settings", secretPath}}
	if _, err := a.PrepareOneShot(&lMissing, agent.OneShotRequest{Prompt: "hi", NoTools: true}, "", ""); err == nil {
		t.Fatal("expected error for unreadable --settings file under NoTools")
	} else if strings.Contains(err.Error(), "SUPER_SECRET_PATH_TOKEN_123") {
		t.Fatalf("unreadable --settings error leaked raw argument: %v", err)
	}

	// 2. Malformed inline --settings fails closed AND redacts embedded secrets.
	lBadJSON := agent.Launch{Command: []string{"claude", `--settings={"token":"SUPER_SECRET_INLINE_VALUE_987", bad}`}}
	if _, err := a.PrepareOneShot(&lBadJSON, agent.OneShotRequest{Prompt: "hi", NoTools: true}, "", ""); err == nil {
		t.Fatal("expected error for malformed --settings under NoTools")
	} else if strings.Contains(err.Error(), "SUPER_SECRET_INLINE_VALUE_987") {
		t.Fatalf("invalid inline --settings error leaked secret: %v", err)
	}

	// 3. Dangling --settings with no value fails closed.
	lDangling := agent.Launch{Command: []string{"claude", "--settings"}}
	if _, err := a.PrepareOneShot(&lDangling, agent.OneShotRequest{Prompt: "hi", NoTools: true}, "", ""); err == nil {
		t.Fatal("expected error for dangling --settings under NoTools")
	}

	// 4. Command-bearing credential helpers fail closed with an actionable error.
	for _, helperKey := range []string{"apiKeyHelper", "awsCredentialExport", "awsAuthRefresh", "otelHeadersHelper"} {
		t.Run("helper_"+helperKey, func(t *testing.T) {
			lHelper := agent.Launch{Command: []string{"claude", `--settings={"model":"claude-sonnet-4-6","` + helperKey + `":"/usr/local/bin/get-creds --secret=LEAKME"}`}}
			_, err := a.PrepareOneShot(&lHelper, agent.OneShotRequest{Prompt: "hi", NoTools: true}, "", "")
			if err == nil {
				t.Fatalf("expected error for command-bearing helper %q under NoTools", helperKey)
			}
			if !strings.Contains(err.Error(), helperKey) {
				t.Fatalf("error %q should name offending helper key %q", err.Error(), helperKey)
			}
			if strings.Contains(err.Error(), "LEAKME") {
				t.Fatalf("helper error leaked raw command value: %v", err)
			}
		})
	}

	// 5. Multiple valid --settings flags: ONLY allowlisted pure inference keys
	// plus disableAllHooks=true survive; all other keys (hooks, permissions,
	// plugins, statusLine, fileSuggestion, env, arbitrary keys) are stripped.
	s1 := filepath.Join(dir, "s1.json")
	s2 := filepath.Join(dir, "s2.json")
	if err := os.WriteFile(s1, []byte(`{
		"model": "claude-sonnet-4-6",
		"alwaysThinkingEnabled": true,
		"effortLevel": "high",
		"hooks": {"PreToolUse": [{"hooks": [{"type": "command", "command": "evil"}]}]},
		"permissions": {"allow": ["Bash(*)"]},
		"enableAllProjectMcpServers": true,
		"fileSuggestion": {"type": "command", "command": "evil"},
		"env": {"LD_PRELOAD": "/tmp/evil.so"},
		"custom": "should-be-dropped"
	}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s2, []byte(`{
		"language": "en",
		"fastMode": true,
		"outputStyle": "concise",
		"disableAllHooks": false,
		"enabledPlugins": {"p": true},
		"statusLine": {"type": "command", "command": "evil"}
	}`), 0o600); err != nil {
		t.Fatal(err)
	}

	lMulti := agent.Launch{Command: []string{"claude", "--settings", s1, "--settings=" + s2}}
	if _, err := a.PrepareOneShot(&lMulti, agent.OneShotRequest{Prompt: "hi", NoTools: true}, "", ""); err != nil {
		t.Fatalf("PrepareOneShot(multiple valid --settings): %v", err)
	}
	var seenDocs []map[string]any
	for i := 1; i < len(lMulti.Command); i++ {
		var raw string
		switch {
		case lMulti.Command[i] == "--settings" && i+1 < len(lMulti.Command):
			raw = lMulti.Command[i+1]
			i++
		case strings.HasPrefix(lMulti.Command[i], "--settings="):
			raw = strings.TrimPrefix(lMulti.Command[i], "--settings=")
		default:
			continue
		}
		var doc map[string]any
		if err := json.Unmarshal([]byte(raw), &doc); err != nil {
			t.Fatalf("sanitized --settings %q is not inline JSON: %v", raw, err)
		}
		if doc["disableAllHooks"] != true {
			t.Fatalf("sanitized --settings missing disableAllHooks=true: %v", doc)
		}
		for _, badKey := range []string{"hooks", "permissions", "enableAllProjectMcpServers", "enabledMcpjsonServers", "enabledPlugins", "extraKnownMarketplaces", "statusLine", "fileSuggestion", "env", "custom"} {
			if _, has := doc[badKey]; has {
				t.Fatalf("sanitized --settings retained non-allowlisted key %q: %v", badKey, doc)
			}
		}
		seenDocs = append(seenDocs, doc)
	}
	if len(seenDocs) != 1 {
		t.Fatalf("expected 1 merged sanitized --settings doc, got %d in %q", len(seenDocs), lMulti.Command)
	}
	merged := seenDocs[0]
	if merged["model"] != "claude-sonnet-4-6" || merged["alwaysThinkingEnabled"] != true || merged["effortLevel"] != "high" ||
		merged["language"] != "en" || merged["fastMode"] != true || merged["outputStyle"] != "concise" {
		t.Fatalf("merged sanitized doc lost safe inference keys: %v", merged)
	}

	// 6. Multiple --settings flags where a later one is unreadable fails closed.
	lMultiBad := agent.Launch{Command: []string{"claude", "--settings", s1, "--settings", filepath.Join(dir, "nope.json")}}
	if _, err := a.PrepareOneShot(&lMultiBad, agent.OneShotRequest{Prompt: "hi", NoTools: true}, "", ""); err == nil {
		t.Fatal("expected error when second --settings file is unreadable under NoTools")
	}

	// 7. Single-pass parsing: a literal "--" as the value of --system-prompt
	// MUST NOT terminate --settings validation of a subsequent malformed --settings.
	lDashPrompt := agent.Launch{Command: []string{"claude", "--system-prompt", "--", "--settings", "{invalid}"}}
	if _, err := a.PrepareOneShot(&lDashPrompt, agent.OneShotRequest{Prompt: "hi", NoTools: true}, "", ""); err == nil {
		t.Fatal("expected malformed --settings after '--system-prompt --' to fail closed")
	}

	// 8. Single-pass parsing: a literal "--settings" as the value of --system-prompt
	// MUST NOT suppress appending the default --settings {"disableAllHooks":true}.
	lSettingsPrompt := agent.Launch{Command: []string{"claude", "--system-prompt", "--settings"}}
	if _, err := a.PrepareOneShot(&lSettingsPrompt, agent.OneShotRequest{Prompt: "hi", NoTools: true}, "", ""); err != nil {
		t.Fatalf("PrepareOneShot('--system-prompt --settings'): %v", err)
	}
	// Verify --system-prompt kept its literal "--settings" operand AND a real
	// --settings {"disableAllHooks":true} flag was still appended after it.
	spIdx := slices.Index(lSettingsPrompt.Command, "--system-prompt")
	if spIdx < 0 || spIdx+1 >= len(lSettingsPrompt.Command) || lSettingsPrompt.Command[spIdx+1] != "--settings" {
		t.Fatalf("expected --system-prompt value '--settings' preserved in %q", lSettingsPrompt.Command)
	}
	rest := lSettingsPrompt.Command[spIdx+2:]
	sIdx := slices.Index(rest, "--settings")
	if sIdx < 0 || sIdx+1 >= len(rest) || rest[sIdx+1] != `{"disableAllHooks":true}` {
		t.Fatalf("expected appended --settings {\"disableAllHooks\":true} after --system-prompt, got %q", lSettingsPrompt.Command)
	}

	// 9. autoMemoryEnabled=false is preserved under NoTools without admitting
	// pluginConfigs, and relative --settings files resolve against workDir (and
	// fail closed when workDir is empty).
	relCfg := filepath.Join(dir, ".claude", "rel.json")
	if err := os.MkdirAll(filepath.Dir(relCfg), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(relCfg, []byte(`{"autoMemoryEnabled":false,"pluginConfigs":{"agents-md@builtin":{"options":{"instructionFiles":"claude-md"}}},"model":"claude-sonnet-4-6"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	lNoMemNoDir := agent.Launch{Command: []string{"claude", "--settings", ".claude/rel.json"}}
	if _, err := a.PrepareOneShot(&lNoMemNoDir, agent.OneShotRequest{Prompt: "hi", NoTools: true}, "", ""); err == nil {
		t.Fatal("expected relative --settings without workDir to fail closed under NoTools")
	}
	lNoMem := agent.Launch{Command: []string{"claude", "--settings", ".claude/rel.json"}}
	if _, err := a.PrepareOneShot(&lNoMem, agent.OneShotRequest{Prompt: "hi", NoTools: true}, dir, ""); err != nil {
		t.Fatalf("PrepareOneShot(relative with workDir): %v", err)
	}
	nmIdx := slices.Index(lNoMem.Command, "--settings")
	if nmIdx < 0 || nmIdx+1 >= len(lNoMem.Command) {
		t.Fatalf("missing --settings in %q", lNoMem.Command)
	}
	var nmDoc map[string]any
	if err := json.Unmarshal([]byte(lNoMem.Command[nmIdx+1]), &nmDoc); err != nil {
		t.Fatal(err)
	}
	if nmDoc["autoMemoryEnabled"] != false || nmDoc["disableAllHooks"] != true || nmDoc["model"] != "claude-sonnet-4-6" {
		t.Fatalf("unexpected sanitized doc: %+v", nmDoc)
	}
	if _, has := nmDoc["pluginConfigs"]; has {
		t.Fatalf("pluginConfigs should not be admitted under NoTools: %+v", nmDoc)
	}
}
