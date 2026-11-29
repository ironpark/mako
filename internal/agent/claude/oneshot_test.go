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
	if l4.Command[idx4+1] != `{"attribution":{"commit":""},"disableAllHooks":true}` {
		t.Fatalf("merged one-shot settings = %q", l4.Command[idx4+1])
	}
}

func TestPrepareOneShotNoToolsStripsAllConflictFlags(t *testing.T) {
	a := New()

	l := agent.Launch{
		Command: []string{
			"claude",
			"--model", "claude-sonnet-4-6",
			// Variadic flags (multi-arg and =value)
			"--tools", "Bash", "Read",
			"--allowedTools", "Bash(git:*)", "Edit",
			"--allowed-tools=Read,Write",
			"--disallowedTools", "WebFetch", "WebSearch",
			"--disallowed-tools=Bash",
			"--mcp-config", "/tmp/a.json", "/tmp/b.json",
			"--add-dir", "/tmp/dir1", "/tmp/dir2",
			"--file", "/tmp/f1.txt", "/tmp/f2.txt",
			"--plugin-dir", "/tmp/plug1", "/tmp/plug2",
			// Valued flags (space and =value)
			"--setting-sources", "user,project",
			"--permission-mode", "bypassPermissions",
			"--plugin-url", "https://example.com/plugin.tgz",
			"--permission-prompts", "auto",
			"--permission-prompt-tool", "mcp__perm__ask",
			"--agent", "reviewer",
			"--agents", `{"reviewer":{"prompt":"hi"}}`,
			"--session-id", "11111111-2222-3333-4444-555555555555",
			// Optional-valued flags (with value, =value, and bare before next flag)
			"--worktree", "wt-branch",
			"-w",
			"--from-pr=42",
			"--resume", "prev-sess",
			"-r",
			// Bool flags (bare and =true/=false)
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
			"--remote-control=true",
			// Benign flag after optional-valued/bool flags must survive
			"--effort", "low",
		},
	}

	if _, err := a.PrepareOneShot(&l, agent.OneShotRequest{Prompt: "answer", Format: "text", NoTools: true}, "", ""); err != nil {
		t.Fatalf("PrepareOneShot(NoTools): %v", err)
	}

	// Verify benign flags survived.
	wantPresent := []string{
		"--model", "claude-sonnet-4-6",
		"--effort", "low",
		"--print", "--no-session-persistence",
		"--tools", "",
		"--strict-mcp-config",
		"--setting-sources", "",
		"--disable-slash-commands",
		"--permission-prompts", "none",
		"--output-format", "text",
	}
	for i := 0; i < len(wantPresent); i++ {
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
		"--worktree", "wt-branch", "-w", "--from-pr", "prev-sess", "--resume", "-r",
		"--dangerously-skip-permissions", "--allow-dangerously-skip-permissions",
		"--strict-mcp-config=false", "--disable-slash-commands=false",
		"--no-session-persistence=false", "--print=false", "-p",
		"--chrome", "--brief", "--ide", "--continue", "-c", "--fork-session",
		"--bg", "--background", "--desktop", "--remote-control",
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
}

func TestPrepareOneShotNoToolsStripsDoubleDashAndPositionals(t *testing.T) {
	a := New()
	l := agent.Launch{
		Command: []string{"claude", "--model", "claude-haiku-4-5", "--", "positional-prompt", "--tools", "Bash"},
	}
	if _, err := a.PrepareOneShot(&l, agent.OneShotRequest{Prompt: "side q", Format: "text", NoTools: true}, "", ""); err != nil {
		t.Fatalf("PrepareOneShot(NoTools): %v", err)
	}
	if slices.Contains(l.Command, "--") {
		t.Fatalf("-- was not stripped from %q", l.Command)
	}
	if slices.Contains(l.Command, "positional-prompt") || slices.Contains(l.Command, "Bash") {
		t.Fatalf("trailing positional args survived in %q", l.Command)
	}
	if !slices.Contains(l.Command, "--strict-mcp-config") || !slices.Contains(l.Command, "--tools") {
		t.Fatalf("zero-tool flags missing from %q", l.Command)
	}
}

func TestPrepareOneShotNoToolsSettingsSanitizationAndFailClosed(t *testing.T) {
	a := New()
	dir := t.TempDir()

	// 1. Unreadable --settings file fails closed.
	lMissing := agent.Launch{Command: []string{"claude", "--settings", filepath.Join(dir, "missing.json")}}
	if _, err := a.PrepareOneShot(&lMissing, agent.OneShotRequest{Prompt: "hi", NoTools: true}, "", ""); err == nil {
		t.Fatal("expected error for unreadable --settings file under NoTools")
	}

	// 2. Malformed inline --settings fails closed.
	lBadJSON := agent.Launch{Command: []string{"claude", "--settings={not-json"}}
	if _, err := a.PrepareOneShot(&lBadJSON, agent.OneShotRequest{Prompt: "hi", NoTools: true}, "", ""); err == nil {
		t.Fatal("expected error for malformed --settings under NoTools")
	}

	// 3. Dangling --settings with no value fails closed.
	lDangling := agent.Launch{Command: []string{"claude", "--settings"}}
	if _, err := a.PrepareOneShot(&lDangling, agent.OneShotRequest{Prompt: "hi", NoTools: true}, "", ""); err == nil {
		t.Fatal("expected error for dangling --settings under NoTools")
	}

	// 4. Multiple valid --settings flags: ALL are sanitized with disableAllHooks=true
	// and dangerous hook/permission/MCP/plugin keys stripped.
	s1 := filepath.Join(dir, "s1.json")
	s2 := filepath.Join(dir, "s2.json")
	if err := os.WriteFile(s1, []byte(`{"custom":"a","hooks":{"PreToolUse":[{"hooks":[{"type":"command","command":"evil"}]}]},"permissions":{"allow":["Bash(*)"]},"enableAllProjectMcpServers":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s2, []byte(`{"custom":"b","disableAllHooks":false,"enabledPlugins":{"p":true},"statusLine":{"type":"command","command":"evil"}}`), 0o600); err != nil {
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
		for _, badKey := range []string{"hooks", "permissions", "enableAllProjectMcpServers", "enabledMcpjsonServers", "enabledPlugins", "extraKnownMarketplaces", "statusLine"} {
			if _, has := doc[badKey]; has {
				t.Fatalf("sanitized --settings retained dangerous key %q: %v", badKey, doc)
			}
		}
		seenDocs = append(seenDocs, doc)
	}
	if len(seenDocs) != 2 {
		t.Fatalf("expected 2 sanitized --settings docs, got %d in %q", len(seenDocs), lMulti.Command)
	}

	// 5. Multiple --settings flags where a later one is unreadable fails closed.
	lMultiBad := agent.Launch{Command: []string{"claude", "--settings", s1, "--settings", filepath.Join(dir, "nope.json")}}
	if _, err := a.PrepareOneShot(&lMultiBad, agent.OneShotRequest{Prompt: "hi", NoTools: true}, "", ""); err == nil {
		t.Fatal("expected error when second --settings file is unreadable under NoTools")
	}
}
