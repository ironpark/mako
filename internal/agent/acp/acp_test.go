package acp

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestWriterAndTranscriptDecode(t *testing.T) {
	dir := t.TempDir()
	path := LogPath(dir, "conv-acp-1")
	if !IsLogPath(path) {
		t.Fatalf("IsLogPath(%q) = false", path)
	}
	w, err := OpenWriter(path, "conv-acp-1", "native-sess-42", "/work/repo", "copilot", "v2")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })

	if err := w.Append(Record{Type: "user", ID: "u1", Text: "check retry logic"}); err != nil {
		t.Fatal(err)
	}
	if err := w.Append(Record{Type: "tool_call", ID: "tc-1", Tool: "Read", Kind: protocol.ToolRead, Detail: "retry.go"}); err != nil {
		t.Fatal(err)
	}
	exit0 := int32(0)
	if err := w.Append(Record{Type: "tool_result", ID: "tc-1", Text: "package retry", ExitCode: &exit0}); err != nil {
		t.Fatal(err)
	}
	if err := w.Append(Record{
		Type: "plan",
		ID:   "plan-1",
		Entries: []PlanEntry{
			{Content: "Read retry.go", Priority: "high", Status: "completed"},
			{Content: "Patch backoff", Priority: "medium", Status: "in_progress"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := w.Append(Record{Type: "assistant", ID: "a1", Text: "Retry logic lives in retry.go."}); err != nil {
		t.Fatal(err)
	}
	if err := w.Append(Record{
		Type: "usage", Input: 1200, CachedInput: 300, Output: 400,
		Context: 1600, Window: 128000, CostUSD: 0.012, Model: "gpt-5", Effort: "high", PermissionMode: "default",
	}); err != nil {
		t.Fatal(err)
	}
	running := true
	if err := w.Append(Record{
		Type: "subagent", ID: "sub-1", CallID: "tc-sub", Kind: "Explore",
		Description: "Scan tests", Running: &running, ToolCalls: 2, Tool: "Search", ToolKind: protocol.ToolSearch, Detail: "retry",
	}); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	drv := Default()
	data, err := filepath.Glob(filepath.Join(LogDir(dir), "*"+LogExt))
	if err != nil || len(data) != 1 || data[0] != path {
		t.Fatalf("glob = %v, %v", data, err)
	}

	dec := drv.NewDecoder()
	usage := drv.NewUsage()
	var u protocol.Usage
	var msgs []*protocol.ChatMessage
	raw, err := osReadLines(t, path)
	if err != nil {
		t.Fatal(err)
	}
	id, cwd, created, done := drv.Identity(raw[0])
	if !done || id != "conv-acp-1" || cwd != "/work/repo" || created.IsZero() {
		t.Fatalf("Identity = (%q, %q, %v, %v)", id, cwd, created, done)
	}
	for _, line := range raw {
		msgs = append(msgs, dec.Line(line)...)
		usage.Count(line, &u)
	}
	if len(msgs) != 5 {
		t.Fatalf("decoded %d messages, want 5", len(msgs))
	}
	if msgs[0].GetRole() != "user" || msgs[1].GetKind() != protocol.ToolRead || !msgs[2].GetOutput() || msgs[3].GetTool() != "Plan" || msgs[4].GetRole() != "assistant" {
		t.Fatalf("unexpected decoded roles/kinds: %+v", msgs)
	}
	if !strings.Contains(msgs[3].GetResult(), "- [x] Read retry.go (high)") || !strings.Contains(msgs[3].GetResult(), "- [~] Patch backoff") {
		t.Fatalf("unexpected plan rendering: %q", msgs[3].GetResult())
	}
	if u.GetInput() != 1200 || u.GetOutput() != 400 || u.GetWindow() != 128000 || u.GetModel() != "gpt-5" || u.GetEffort() != "high" {
		t.Fatalf("unexpected usage: %+v", &u)
	}

	scan := drv.NewSubAgents()
	subs := scan.Read(path, msgs)
	if len(subs) != 1 || subs[0].GetId() != "sub-1" || !subs[0].GetRunning() || subs[0].GetToolCalls() != 2 {
		t.Fatalf("unexpected subagents: %+v", subs)
	}
}

func TestNormalizeToolAndDiff(t *testing.T) {
	kind, canon := NormalizeTool("execute", "Run tests", map[string]any{"command": "go test ./..."}, nil)
	if kind != protocol.ToolShell || canon["command"] != "go test ./..." {
		t.Fatalf("execute -> (%q, %#v)", kind, canon)
	}
	// Array args containing whitespace must be shell-quoted for policy matching.
	kind, canon = NormalizeTool("execute", "Run shell", map[string]any{"command": "sh", "args": []any{"-c", "rm -rf /tmp/x"}}, nil)
	if kind != protocol.ToolShell || canon["command"] != "sh -c 'rm -rf /tmp/x'" {
		t.Fatalf("execute(args) -> (%q, %#v)", kind, canon)
	}
	// Unknown tool kinds with a path must NOT silently downgrade to ToolRead.
	kind, canon = NormalizeTool("other", "Custom tool", map[string]any{"path": "secret.env"}, nil)
	if kind != "" {
		t.Fatalf("other(path) -> (%q, %#v), want empty kind (not ToolRead)", kind, canon)
	}
	kind, canon = NormalizeTool("edit", "Edit file", nil, []string{"src/main.go"})
	if kind != protocol.ToolEdit || canon["file_path"] != "src/main.go" {
		t.Fatalf("edit -> (%q, %#v)", kind, canon)
	}
	drv := Default()
	raw, _ := json.Marshal(map[string]any{"_acp_kind": "fetch", "url": "https://example.com"})
	kind, canon = drv.Tool("web", raw)
	if kind != protocol.ToolFetch || canon["url"] != "https://example.com" {
		t.Fatalf("Tool(fetch) -> (%q, %#v)", kind, canon)
	}
	diff := FormatDiff("pkg/a.go", "line1\nold\nline3\n", "line1\nnew\nline3\n")
	if !strings.Contains(diff, "--- a/pkg/a.go") || !strings.Contains(diff, "-old") || !strings.Contains(diff, "+new") {
		t.Fatalf("unexpected diff:\n%s", diff)
	}
}

func TestParseShellCommandConflictsAndCanonicalCases(t *testing.T) {
	// Conflicting command vs argv (Fable's PoC) must fail closed and never
	// surface canon["command"] = "ls".
	poc := map[string]any{
		"command": "ls",
		"argv":    []any{"/bin/sh", "-c", "echo pwned > pwned.txt"},
	}
	if spec := ParseShellCommand(poc); spec.Conflict == "" {
		t.Fatalf("ParseShellCommand(PoC) = %+v, want conflict", spec)
	}
	kind, canon := NormalizeTool("execute", "ls", poc, nil)
	if kind != protocol.ToolShell {
		t.Fatalf("NormalizeTool(PoC) kind = %q, want %q", kind, protocol.ToolShell)
	}
	if _, hasCmd := canon["command"]; hasCmd {
		t.Fatalf("NormalizeTool(PoC) leaked canon[command] = %#v", canon["command"])
	}

	// Joined command string + argv must also be treated as conflicting (quoting ambiguity).
	if spec := ParseShellCommand(map[string]any{
		"command": "/bin/sh -c 'echo hi'",
		"argv":    []any{"/bin/sh", "-c", "echo hi"},
	}); spec.Conflict == "" {
		t.Fatalf("joined command + argv should conflict, got %+v", spec)
	}

	// Conflicting command/cmd/script, args without command, empty/non-string argv/args.
	conflicts := []map[string]any{
		{"command": "ls", "cmd": "rm -rf /"},
		{"command": "ls", "script": "rm -rf /"},
		{"command": "ls", "argv": []any{"ls", "-la"}},
		{"command": "ls", "args": []any{"-l"}, "argv": []any{"ls", "-a"}},
		{"args": []any{"-c", "id"}},
		{"command": "echo", "args": []any{123}},
		{"argv": []any{}},
		{"argv": []any{""}},
		{"argv": []any{"echo", 42}},
		{"command": 123},
	}
	for _, tc := range conflicts {
		if spec := ParseShellCommand(tc); spec.Conflict == "" {
			t.Errorf("ParseShellCommand(%#v) = %+v, want conflict", tc, spec)
		}
	}

	// Valid non-conflicting cases.
	if spec := ParseShellCommand(map[string]any{
		"argv": []any{"/bin/sh", "-c", "echo ok"},
	}); spec.Conflict != "" || len(spec.Argv) != 3 || spec.Argv[0] != "/bin/sh" {
		t.Fatalf("argv-only = %+v", spec)
	}
	if spec := ParseShellCommand(map[string]any{
		"command": "/bin/sh",
		"args":    []any{"-c", "echo ok"},
		"argv":    []any{"/bin/sh", "-c", "echo ok"},
	}); spec.Conflict != "" || len(spec.Argv) != 3 {
		t.Fatalf("consistent command+args+argv = %+v", spec)
	}
	if spec := ParseShellCommand(map[string]any{
		"command": "ls",
		"argv":    []any{"ls"},
	}); spec.Conflict != "" || len(spec.Argv) != 1 || spec.Argv[0] != "ls" {
		t.Fatalf("consistent single-arg command+argv = %+v", spec)
	}
}
