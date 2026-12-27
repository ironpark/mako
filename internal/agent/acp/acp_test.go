package acp

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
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

// The daemon may stop at any byte of a record it writes. Only that record is
// lost: neither what is before it nor what the next daemon writes.
func TestWriterGoesOnAfterATornRecord(t *testing.T) {
	open := func(path string) *Writer {
		w, err := OpenWriter(path, "conv", "native", "/work", "copilot", "v2")
		if err != nil {
			t.Fatal(err)
		}
		return w
	}
	path := LogPath(t.TempDir(), "conv")
	w := open(path)
	size := func() int {
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		return int(fi.Size())
	}
	for _, text := range []string{"one", "two"} {
		if err := w.Append(Record{Type: "user", ID: text, Text: text}); err != nil {
			t.Fatal(err)
		}
	}
	_ = w.Close()
	whole, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	second := bytes.LastIndexByte(whole[:len(whole)-1], '\n') + 1
	for cut := second; cut <= len(whole); cut++ {
		if err := os.WriteFile(path, whole[:cut], 0o600); err != nil {
			t.Fatal(err)
		}
		w := open(path)
		if size() != cut {
			t.Fatalf("cut at %d: opening left %d bytes", cut, size())
		}
		for _, text := range []string{"three", "four"} {
			if err := w.Append(Record{Type: "user", ID: text, Text: text}); err != nil {
				t.Fatal(err)
			}
		}
		_ = w.Close()
		want := []string{"one", "two", "three", "four"}
		if cut < len(whole)-1 { // all but the newline is a record still
			want = []string{"one", "three", "four"}
		}
		lines, err := osReadLines(t, path)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		dec := Default().NewDecoder()
		for _, line := range lines {
			for _, m := range dec.Line(line) {
				got = append(got, m.GetText())
			}
		}
		if !slices.Equal(got, want) {
			t.Fatalf("cut at %d of %d: read back %q, want %q", cut, len(whole), got, want)
		}
	}
}

func TestNormalizeToolAndDiff(t *testing.T) {
	kind, canon := NormalizeTool("execute", "Run tests", map[string]any{"command": "go test ./..."}, nil)
	if kind != protocol.ToolShell || canon["command"] != "go test ./..." {
		t.Fatalf("execute -> (%q, %#v)", kind, canon)
	}
	// Array args containing whitespace must be shell-quoted for policy matching,
	// and redundant shell alias/arg keys must be removed while keeping env/cwd.
	kind, canon = NormalizeTool("execute", "Run shell", map[string]any{
		"command": "sh",
		"args":    []any{"-c", "rm -rf /tmp/x"},
		"cwd":     "/tmp",
		"env":     map[string]any{"FOO": "bar"},
	}, nil)
	if kind != protocol.ToolShell || canon["command"] != "sh -c 'rm -rf /tmp/x'" {
		t.Fatalf("execute(args) -> (%q, %#v)", kind, canon)
	}
	if _, hasArgs := canon["args"]; hasArgs {
		t.Fatalf("execute(args) retained redundant args key: %#v", canon)
	}
	if canon["cwd"] != "/tmp" {
		t.Fatalf("execute(args) lost cwd: %#v", canon)
	}
	if envMap, ok := canon["env"].(map[string]any); !ok || envMap["FOO"] != "bar" {
		t.Fatalf("execute(args) lost env: %#v", canon)
	}

	// Alias keys (argv, program/executable + args, cmd, script) must normalize to
	// a single "command" key without leaving redundant keys in either "execute"
	// or inferred ("other") tool kinds.
	aliasCases := []struct {
		name    string
		acpKind string
		input   map[string]any
		wantCmd string
	}{
		{
			name:    "execute argv",
			acpKind: "execute",
			input:   map[string]any{"argv": []any{"/bin/sh", "-c", "echo hi"}, "cwd": "/tmp"},
			wantCmd: "/bin/sh -c 'echo hi'",
		},
		{
			name:    "execute program+args",
			acpKind: "execute",
			input:   map[string]any{"program": "/bin/sh", "args": []any{"-c", "echo hi"}, "env": map[string]any{"FOO": "bar"}},
			wantCmd: "/bin/sh -c 'echo hi'",
		},
		{
			name:    "inferred executable+args",
			acpKind: "other",
			input:   map[string]any{"executable": "git", "args": []any{"status"}},
			wantCmd: "git status",
		},
		{
			name:    "inferred cmd",
			acpKind: "",
			input:   map[string]any{"cmd": "git status"},
			wantCmd: "git status",
		},
		{
			name:    "inferred script",
			acpKind: "other",
			input:   map[string]any{"script": "echo ok"},
			wantCmd: "echo ok",
		},
	}
	for _, tc := range aliasCases {
		gotKind, gotCanon := NormalizeTool(tc.acpKind, "", tc.input, nil)
		if gotKind != protocol.ToolShell || gotCanon["command"] != tc.wantCmd {
			t.Fatalf("%s: NormalizeTool = (%q, %#v), want (%q, command=%q)", tc.name, gotKind, gotCanon, protocol.ToolShell, tc.wantCmd)
		}
		for _, redundant := range []string{"args", "argv", "cmd", "script", "program", "executable"} {
			if _, exists := gotCanon[redundant]; exists {
				t.Fatalf("%s: NormalizeTool retained redundant key %q in %#v", tc.name, redundant, gotCanon)
			}
		}
		if reSpec := ParseShellCommand(gotCanon); reSpec.Conflict != "" || len(reSpec.Argv) != 0 || reSpec.Command != tc.wantCmd {
			t.Fatalf("%s: ParseShellCommand(canon) = %+v, want single command %q", tc.name, reSpec, tc.wantCmd)
		}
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

func FuzzParseShellCommand(f *testing.F) {
	seeds := []string{
		`{}`,
		`{"command":"ls"}`,
		`{"cmd":"git status"}`,
		`{"script":"echo hi"}`,
		`{"program":"/bin/sh","args":["-c","echo hi"]}`,
		`{"executable":"/usr/bin/env","args":["ls","-la"]}`,
		`{"argv":["/bin/sh","-c","echo 'a b'"]}`,
		`{"command":"/bin/sh","args":["-c","echo hi"],"argv":["/bin/sh","-c","echo hi"]}`,
		`{"command":"ls","argv":["ls"]}`,
		`{"command":"ls","argv":["/bin/sh","-c","rm -rf /"]}`,
		`{"command":"ls","cmd":"id"}`,
		`{"command":"ls","script":"id"}`,
		`{"command":"ls","program":"sh"}`,
		`{"command":"sh","args":[123]}`,
		`{"args":["-c","id"]}`,
		`{"argv":[]}`,
		`{"argv":[""]}`,
		`{"argv":["   "]}`,
		`{"argv":["sh",42]}`,
		`{"command":123}`,
		`{"command":"","argv":["ls"]}`,
		`{"command":"sh","args":[]}`,
		`{"command":"sh","args":[],"argv":["sh"]}`,
		`{"command":"sh","args":["-c","x"],"argv":["sh","-c","y"]}`,
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}
	toAnySlice := func(xs []string) []any {
		out := make([]any, len(xs))
		for i, s := range xs {
			out[i] = s
		}
		return out
	}

	f.Fuzz(func(t *testing.T, raw []byte) {
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil || m == nil {
			return
		}
		beforeJSON, _ := json.Marshal(m)

		// 1. Determinism & non-mutation.
		spec1 := ParseShellCommand(m)
		spec2 := ParseShellCommand(m)
		if spec1.Conflict != spec2.Conflict || spec1.Command != spec2.Command || !slices.Equal(spec1.Argv, spec2.Argv) {
			t.Fatalf("non-deterministic ParseShellCommand(%s): %+v vs %+v", raw, spec1, spec2)
		}
		afterJSON, _ := json.Marshal(m)
		if string(beforeJSON) != string(afterJSON) {
			t.Fatalf("ParseShellCommand mutated input map: %s -> %s", beforeJSON, afterJSON)
		}

		// 2. Output shape & mutual exclusivity invariants.
		if spec1.Conflict != "" {
			if spec1.Command != "" || len(spec1.Argv) != 0 {
				t.Fatalf("conflict spec leaked command/argv: %+v", spec1)
			}
			// Conflicting inputs must never surface canon["command"] from NormalizeTool.
			kind, canon := NormalizeTool("execute", "safe-title", m, nil)
			if kind != protocol.ToolShell {
				t.Fatalf("NormalizeTool(execute) kind = %q, want %q", kind, protocol.ToolShell)
			}
			if _, hasCmd := canon["command"]; hasCmd {
				t.Fatalf("NormalizeTool leaked canon[command]=%#v on conflict %q for %s", canon["command"], spec1.Conflict, raw)
			}
			return
		}
		if spec1.Command != "" && len(spec1.Argv) > 0 {
			t.Fatalf("spec populated both Command and Argv: %+v", spec1)
		}

		// 3. Verify no unrejected conflicts slipped through.
		var distinctPrimary string
		for _, k := range []string{"command", "cmd", "script", "program", "executable"} {
			v, exists := m[k]
			if !exists || v == nil {
				continue
			}
			s, ok := v.(string)
			if !ok {
				t.Fatalf("non-string %q accepted without conflict: %s -> %+v", k, raw, spec1)
			}
			s = strings.TrimSpace(s)
			if s == "" {
				continue
			}
			if distinctPrimary != "" && distinctPrimary != s {
				t.Fatalf("conflicting primary fields accepted: %s -> %+v", raw, spec1)
			}
			distinctPrimary = s
		}
		if v, exists := m["argv"]; exists && v != nil {
			argv, ok := stringSlice(v)
			if !ok || len(argv) == 0 || strings.TrimSpace(argv[0]) == "" {
				t.Fatalf("invalid argv accepted without conflict: %s -> %+v", raw, spec1)
			}
			if !slices.Equal(spec1.Argv, argv) {
				t.Fatalf("spec.Argv %q != input argv %q", spec1.Argv, argv)
			}
			if distinctPrimary != "" && distinctPrimary != argv[0] {
				t.Fatalf("primary %q != argv[0] %q accepted without conflict", distinctPrimary, argv[0])
			}
		}
		if v, exists := m["args"]; exists && v != nil {
			args, ok := stringSlice(v)
			if !ok {
				t.Fatalf("invalid args accepted without conflict: %s -> %+v", raw, spec1)
			}
			if len(spec1.Argv) == 0 || !slices.Equal(spec1.Argv[1:], args) {
				t.Fatalf("spec.Argv[1:] mismatch with args %q: %+v", args, spec1)
			}
		}

		// 4. Lossless round-trip invariants.
		if len(spec1.Argv) > 0 {
			if strings.TrimSpace(spec1.Argv[0]) == "" {
				t.Fatalf("empty argv[0] accepted: %+v", spec1)
			}
			rtArgv := ParseShellCommand(map[string]any{"argv": toAnySlice(spec1.Argv)})
			if rtArgv.Conflict != "" || rtArgv.Command != "" || !slices.Equal(rtArgv.Argv, spec1.Argv) {
				t.Fatalf("argv round-trip failed: %+v -> %+v", spec1, rtArgv)
			}
			if strings.TrimSpace(spec1.Argv[0]) == spec1.Argv[0] {
				rtCmdArgs := ParseShellCommand(map[string]any{
					"command": spec1.Argv[0],
					"args":    toAnySlice(spec1.Argv[1:]),
				})
				if rtCmdArgs.Conflict != "" || !slices.Equal(rtCmdArgs.Argv, spec1.Argv) {
					t.Fatalf("command+args round-trip failed: %+v -> %+v", spec1, rtCmdArgs)
				}
				rtAll := ParseShellCommand(map[string]any{
					"command": spec1.Argv[0],
					"args":    toAnySlice(spec1.Argv[1:]),
					"argv":    toAnySlice(spec1.Argv),
				})
				if rtAll.Conflict != "" || !slices.Equal(rtAll.Argv, spec1.Argv) {
					t.Fatalf("command+args+argv round-trip failed: %+v -> %+v", spec1, rtAll)
				}
			}
		} else if spec1.Command != "" {
			if strings.TrimSpace(spec1.Command) == "" {
				t.Fatalf("whitespace-only Command accepted: %+v", spec1)
			}
			rtCmd := ParseShellCommand(map[string]any{"command": spec1.Command})
			if rtCmd.Conflict != "" || len(rtCmd.Argv) != 0 || rtCmd.Command != spec1.Command {
				t.Fatalf("command round-trip failed: %+v -> %+v", spec1, rtCmd)
			}
		}

		// 5. NormalizeTool on non-conflicting ToolShell inputs strips redundant
		// shell alias/arg keys and parses cleanly without conflict or double-joining.
		for _, acpKind := range []string{"execute", "other"} {
			kind, canon := NormalizeTool(acpKind, "", m, nil)
			if kind != protocol.ToolShell {
				if acpKind == "execute" || spec1.Command != "" || len(spec1.Argv) > 0 {
					t.Fatalf("NormalizeTool(%q) kind = %q, want %q for %s", acpKind, kind, protocol.ToolShell, raw)
				}
				continue
			}
			for _, redundant := range []string{"args", "argv", "cmd", "script", "program", "executable"} {
				if _, exists := canon[redundant]; exists {
					t.Fatalf("NormalizeTool(%q) kept redundant key %q in canon=%#v for %s", acpKind, redundant, canon, raw)
				}
			}
			wantCmd := spec1.Command
			if len(spec1.Argv) > 0 {
				wantCmd = joinShellArgs(spec1.Argv)
			}
			if wantCmd != "" {
				if gotCmd, _ := canon["command"].(string); gotCmd != wantCmd {
					t.Fatalf("NormalizeTool(%q) canon[command] = %q, want %q for %s", acpKind, gotCmd, wantCmd, raw)
				}
			}
			reSpec := ParseShellCommand(canon)
			if reSpec.Conflict != "" || len(reSpec.Argv) != 0 {
				t.Fatalf("ParseShellCommand(NormalizeTool(%q)) = %+v (canon=%#v), want conflict-free single command", acpKind, reSpec, canon)
			}
			if reSpec.Command != strings.TrimSpace(wantCmd) {
				t.Fatalf("ParseShellCommand(NormalizeTool(%q)).Command = %q, want %q (canon=%#v)", acpKind, reSpec.Command, strings.TrimSpace(wantCmd), canon)
			}
		}
	})
}
