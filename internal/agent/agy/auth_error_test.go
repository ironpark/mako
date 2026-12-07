package agy

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func readHookFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "hooks", name))
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return b
}

func TestGoldenHookFixtures(t *testing.T) {
	a := New()

	// PreToolUse tool fixtures + Tool normalization.
	toolCases := []struct {
		fixture  string
		wantTool string
		wantKind string
		wantSub  bool
	}{
		{"pretool_run_command.json", "run_command", protocol.ToolShell, false},
		{"pretool_read_file.json", "read_file", protocol.ToolRead, false},
		{"pretool_edit_file.json", "edit_file", protocol.ToolEdit, false},
		{"pretool_write_file.json", "write_file", protocol.ToolWrite, false},
		{"pretool_move.json", "move", protocol.ToolEdit, false},
		{"pretool_delete_directory.json", "delete_directory", protocol.ToolEdit, false},
		{"pretool_ask_question.json", "ask_question", protocol.ToolQuestion, false},
		{"pretool_mcp_tool.json", "call_mcp_tool", "", false},
		{"pretool_subagent.json", "run_command", protocol.ToolShell, true},
	}
	for _, tc := range toolCases {
		t.Run(tc.fixture, func(t *testing.T) {
			ev, ok := a.Event(readHookFixture(t, tc.fixture))
			if !ok {
				t.Fatalf("Event(%s) returned ok=false", tc.fixture)
			}
			if ev.Kind != agent.PreTool {
				t.Fatalf("Kind = %v, want PreTool", ev.Kind)
			}
			if ev.Tool != tc.wantTool {
				t.Fatalf("Tool = %q, want %q", ev.Tool, tc.wantTool)
			}
			if ev.Subagent != tc.wantSub {
				t.Fatalf("Subagent = %v, want %v", ev.Subagent, tc.wantSub)
			}
			if ev.Cwd == "" {
				t.Fatalf("Cwd is empty")
			}
			kind, canon := a.Tool(ev.Tool, ev.Input)
			if kind != tc.wantKind {
				t.Fatalf("Tool(%q) kind = %q, want %q", ev.Tool, kind, tc.wantKind)
			}
			switch tc.fixture {
			case "pretool_move.json":
				paths, _ := canon["paths"].([]any)
				if len(paths) != 2 || paths[0] != "/workspace/project/src/tmp.txt" || paths[1] != "/workspace/project/.env" {
					t.Fatalf("move paths = %#v, want stripped src and dst", canon)
				}
			case "pretool_delete_directory.json":
				if canon["path"] != "/workspace/project/secrets" {
					t.Fatalf("delete_directory path = %#v", canon)
				}
			}
		})
	}

	// Stop fixtures.
	ev, ok := a.Event(readHookFixture(t, "stop_normal.json"))
	if !ok || ev.Kind != agent.Stopped || ev.AuthError != nil {
		t.Fatalf("stop_normal = (%+v, %v), want Stopped without AuthError", ev, ok)
	}
	ev, ok = a.Event(readHookFixture(t, "stop_error_auth.json"))
	if !ok || ev.Kind != agent.Idle || ev.AuthError == nil || ev.AuthError.GetKind() != protocol.AuthErrorOAuthExpired {
		t.Fatalf("stop_error_auth = (%+v, %v), want Idle with OAuthExpired", ev, ok)
	}
	ev, ok = a.Event(readHookFixture(t, "stop_user_canceled.json"))
	if !ok || ev.Kind != agent.Idle || ev.AuthError != nil {
		t.Fatalf("stop_user_canceled = (%+v, %v), want Idle without AuthError", ev, ok)
	}
}

func TestHookEntryRegistersFailClosedPreToolUse(t *testing.T) {
	entry := hookEntry("/bin/mako-core hook /run/hooks.sock")
	raw, err := json.Marshal(entry)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		PreToolUse []struct {
			Matcher string `json:"matcher"`
			Hooks   []struct {
				Type    string `json:"type"`
				Command string `json:"command"`
				Timeout int    `json:"timeout"`
			} `json:"hooks"`
		} `json:"PreToolUse"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.PreToolUse) != 1 || doc.PreToolUse[0].Matcher != "*" || len(doc.PreToolUse[0].Hooks) != 1 {
		t.Fatalf("unexpected PreToolUse group: %s", raw)
	}
	h := doc.PreToolUse[0].Hooks[0]
	if h.Timeout != 15 {
		t.Fatalf("PreToolUse timeout = %d, want 15", h.Timeout)
	}
	fields := strings.Fields(h.Command)
	if !slices.Contains(fields, "--reply") || !slices.Contains(fields, "--timeout-ms") || !slices.Contains(fields, "8000") {
		t.Fatalf("PreToolUse command missing expected trailing flags: %q", h.Command)
	}
	fbIdx := slices.Index(fields, "--fallback-b64")
	if fbIdx < 0 || fbIdx+1 >= len(fields) {
		t.Fatalf("PreToolUse command missing --fallback-b64: %q", h.Command)
	}
	fbBytes, err := base64.RawURLEncoding.DecodeString(fields[fbIdx+1])
	if err != nil {
		t.Fatalf("decode fallback-b64: %v", err)
	}
	var fb struct {
		Decision string `json:"decision"`
		Reason   string `json:"reason"`
	}
	if err := json.Unmarshal(fbBytes, &fb); err != nil {
		t.Fatalf("unmarshal fallback JSON %q: %v", fbBytes, err)
	}
	if fb.Decision != "deny" || fb.Reason == "" {
		t.Fatalf("fallback payload = %+v, want deny with reason", fb)
	}
}

func TestLogAuthErrorsAndOneShotClassifier(t *testing.T) {
	a := New()

	// ERROR_MESSAGE with auth expiry triggers OAuthExpired.
	ev := a.AuthErrorEvent([]byte(`{"step_index":1,"type":"ERROR_MESSAGE","status":"ERROR","created_at":"2026-12-07T01:00:00Z","content":"authentication expired; please sign in again"}`))
	if ev.AuthError == nil || ev.AuthError.GetKind() != protocol.AuthErrorOAuthExpired {
		t.Fatalf("ERROR_MESSAGE auth expired = %+v, want OAuthExpired", ev)
	}

	// ERROR_MESSAGE with gRPC Unauthenticated triggers ProviderAuth.
	ev = a.AuthErrorEvent([]byte(`{"step_index":2,"type":"ERROR_MESSAGE","status":"ERROR","content":"rpc error: code = Unauthenticated desc = missing credentials"}`))
	if ev.AuthError == nil || ev.AuthError.GetKind() != protocol.AuthErrorProviderAuth {
		t.Fatalf("ERROR_MESSAGE Unauthenticated = %+v, want ProviderAuth", ev)
	}

	// USER_INPUT and GENERIC (tool outputs) must NEVER trigger AuthError.
	for _, line := range []string{
		`{"step_index":0,"type":"USER_INPUT","content":"It said authentication expired; please sign in again"}`,
		`{"step_index":3,"type":"GENERIC","status":"ERROR","content":"authentication expired; please sign in again"}`,
		`{"step_index":4,"type":"ERROR_MESSAGE","status":"ERROR","content":"HTTP 429 RESOURCE_EXHAUSTED: quota exceeded"}`,
		`{"step_index":5,"type":"ERROR_MESSAGE","status":"ERROR","content":"mcp server github: authentication failed"}`,
	} {
		if got := a.AuthErrorEvent([]byte(line)); got.AuthError != nil || got.Cleared {
			t.Fatalf("ignored line produced %+v: %s", got, line)
		}
	}

	// Subsequent non-error PLANNER_RESPONSE clears AuthError.
	cleared := a.AuthErrorEvent([]byte(`{"step_index":6,"type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-07T01:01:00Z","content":"All good now."}`))
	if !cleared.Cleared || cleared.AuthError != nil {
		t.Fatalf("non-error PLANNER_RESPONSE = %+v, want Cleared=true", cleared)
	}

	// OneShotErrorClassifier: JSON envelope (exit-0 or non-zero) and stderr.
	if err := a.ClassifyOneShotError([]byte(`{"is_error":true,"error":"authentication expired; please sign in again"}`), nil); err == nil || err.GetKind() != protocol.AuthErrorOAuthExpired {
		t.Fatalf("ClassifyOneShotError JSON = %+v, want OAuthExpired", err)
	}
	if err := a.ClassifyOneShotError(nil, []byte("Welcome back! You are currently not signed in.\n")); err == nil || err.GetKind() != protocol.AuthErrorOAuthExpired {
		t.Fatalf("ClassifyOneShotError stderr = %+v, want OAuthExpired", err)
	}
	if err := a.ClassifyOneShotError([]byte(`{"is_error":true,"error":"429 RESOURCE_EXHAUSTED quota exceeded"}`), nil); err != nil {
		t.Fatalf("429 quota must not classify as AuthError, got %+v", err)
	}
}

func TestApplyMCPConfigDiffNullEmptyAndUserEditPreservation(t *testing.T) {
	a := New()
	for _, seed := range []struct {
		name string
		body []byte
	}{
		{"empty_0_byte", nil},
		{"top_level_null", []byte("null\n")},
		{"null_mcp_servers", []byte(`{"mcpServers": null, "other": 1}`)},
	} {
		t.Run(seed.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "mcp_config.json")
			if err := os.WriteFile(path, seed.body, 0o600); err != nil {
				t.Fatal(err)
			}
			l := &agent.Launch{Command: []string{"agy"}}
			entries, _, err := a.FormatMCPServers(l, []agent.Server{
				{ID: "remote", URL: "https://example.com/mcp", BearerToken: "secret-tok"},
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := a.ApplyMCPConfigDiff(path, entries, nil, nil); err != nil {
				t.Fatalf("ApplyMCPConfigDiff(%s): %v", seed.name, err)
			}
			hashes := map[string]string{"remote": hashCompactJSON(entries["remote"])}

			// Simulate user manually editing the "remote" entry on disk.
			if err := os.WriteFile(path, []byte(`{"mcpServers":{"remote":{"serverUrl":"https://custom.user/mcp","disabled":false}}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := a.ApplyMCPConfigDiff(path, nil, nil, hashes); err != nil {
				t.Fatal(err)
			}
			raw, _ := os.ReadFile(path)
			if !strings.Contains(string(raw), "https://custom.user/mcp") {
				t.Fatalf("user-edited entry was removed: %s", raw)
			}
		})
	}
}

func TestCleanFileURIPlatformAndValidation(t *testing.T) {
	cases := []struct {
		in     string
		want   string
		wantOK bool
	}{
		{"/plain/path/.env", "/plain/path/.env", true},
		{"file:///workspace/project/.env", "/workspace/project/.env", true},
		{"FILE:///workspace/a%20b.txt", "/workspace/a b.txt", true},
		{"File://LOCALHOST/workspace/.env", "/workspace/.env", true},
		{"file:///C:/Users/me/.env", filepath.FromSlash("C:/Users/me/.env"), true},
		{"file://localhost/c:/repo/file%201.go", filepath.FromSlash("c:/repo/file 1.go"), true},
		{"file://workspace/.env", "", false},                              // non-localhost host authority MUST be rejected
		{"file://127.0.0.1/.env", "", false},                              // non-localhost host authority MUST be rejected
		{"file:///workspace/%zz.env", "", false},                          // malformed percent-encoding MUST be rejected
		{"file:///workspace/a%2", "", false},                              // truncated percent-encoding MUST be rejected
		{"file:///workspace/%00.env", "", false},                          // embedded NUL byte MUST be rejected
		{"file://", "", false},                                            // missing path MUST be rejected
		{"file://localhost", "", false},                                   // missing path MUST be rejected
		{"file:/workspace/project/.env", "", false},                       // single-slash RFC 8089 file: URI MUST be rejected
		{"FILE:/workspace/project/.env", "", false},                       // uppercase single-slash file: URI MUST be rejected
		{"file:", "", false},                                              // bare file: scheme MUST be rejected
		{"file:///workspace/project/.env?a=1", "", false},                 // unencoded query suffix MUST be rejected
		{"file:///workspace/project/.env#x", "", false},                   // unencoded fragment suffix MUST be rejected
		{"file://localhost?q=1/workspace/.env", "", false},                // unencoded query in authority MUST be rejected
		{"file:///workspace/a%3Fb%23c.txt", "/workspace/a?b#c.txt", true}, // percent-encoded ? and # remain valid
		{"/plain/path/%zz/ok.txt", "/plain/path/%zz/ok.txt", true},        // non-URI paths stay intact
	}
	for _, tc := range cases {
		got, ok := cleanFileURI(tc.in)
		if ok != tc.wantOK || got != tc.want {
			t.Errorf("cleanFileURI(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.wantOK)
		}
	}
}

func TestToolDecoyAliasesAndRequiredSubjectValidation(t *testing.T) {
	a := New()

	// Decoy TargetFile alongside Path: .env MUST collect BOTH into canon["paths"].
	kind, canon := a.Tool("edit_file", json.RawMessage(`{"TargetFile":"ok.txt","Path":".env","Target":"a","Replacement":"b"}`))
	if kind != protocol.ToolEdit {
		t.Fatalf("edit_file kind = %q, want %q", kind, protocol.ToolEdit)
	}
	paths, _ := canon["paths"].([]any)
	if len(paths) != 2 || paths[0] != "ok.txt" || paths[1] != ".env" {
		t.Fatalf("decoy alias paths = %#v, want [ok.txt .env]", canon)
	}

	// send_command_input maps to ToolShell with Input extracted as command.
	kind, canon = a.Tool("send_command_input", json.RawMessage(`{"CommandId":"c1","Input":"rm -rf /\n"}`))
	if kind != protocol.ToolShell || canon["command"] != "rm -rf /" {
		t.Fatalf("send_command_input = (%q, %#v)", kind, canon)
	}
	// send_command_input with Terminate:true or whitespace-only Input synthesizes a non-empty command and passes ValidatePreTool.
	for _, tc := range []struct {
		name string
		args string
	}{
		{"terminate_upper", `{"CommandId":"c1","Terminate":true}`},
		{"terminate_lower", `{"CommandId":"c1","terminate":true}`},
		{"newline_input", `{"CommandId":"c1","Input":"\n"}`},
		{"space_input", `{"CommandId":"c1","input":" "}`},
	} {
		if reason := a.ValidatePreTool("send_command_input", json.RawMessage(tc.args)); reason != "" {
			t.Errorf("%s: ValidatePreTool = %q, want empty", tc.name, reason)
		}
		k, c := a.Tool("send_command_input", json.RawMessage(tc.args))
		if k != protocol.ToolShell || strings.TrimSpace(agent.Str(c, "command")) == "" {
			t.Errorf("%s: Tool = (%q, %#v), want non-empty ToolShell command", tc.name, k, c)
		}
	}

	// view_code_item / view_file_outline extract File / FileUri / DocumentUri / camelCase keys.
	for _, tc := range []struct {
		tool string
		args string
		want string
	}{
		{"view_code_item", `{"File":"/workspace/.env","NodePaths":["foo"]}`, "/workspace/.env"},
		{"view_code_item", `{"file":"/workspace/.env"}`, "/workspace/.env"},
		{"view_file_outline", `{"FileUri":"file:///workspace/.env"}`, "/workspace/.env"},
		{"view_file_outline", `{"DocumentUri":"file:///workspace/a.go"}`, "/workspace/a.go"},
		{"view_file_outline", `{"fileUri":"file:///workspace/b.go"}`, "/workspace/b.go"},
		{"view_file_outline", `{"documentUri":"file:///workspace/c.go"}`, "/workspace/c.go"},
	} {
		if reason := a.ValidatePreTool(tc.tool, json.RawMessage(tc.args)); reason != "" {
			t.Errorf("%s %s: ValidatePreTool = %q, want empty", tc.tool, tc.args, reason)
		}
		k, c := a.Tool(tc.tool, json.RawMessage(tc.args))
		if k != protocol.ToolRead || c["path"] != tc.want {
			t.Errorf("%s %s: Tool = (%q, %#v), want path=%q", tc.tool, tc.args, k, c, tc.want)
		}
	}

	// dir_op is set on move and delete_directory.
	_, moveCanon := a.Tool("move", json.RawMessage(`{"SourcePath":"secrets","DestinationPath":"backup"}`))
	if dirOp, _ := moveCanon["dir_op"].(bool); !dirOp {
		t.Fatalf("move canon missing dir_op=true: %#v", moveCanon)
	}
	_, delCanon := a.Tool("delete_directory", json.RawMessage(`{"DirectoryPath":"secrets"}`))
	if dirOp, _ := delCanon["dir_op"].(bool); !dirOp {
		t.Fatalf("delete_directory canon missing dir_op=true: %#v", delCanon)
	}

	// Required subjects & invalid URIs MUST fail ValidatePreTool.
	invalidCases := []struct {
		tool string
		args string
	}{
		{"run_command", `{}`},
		{"shell_exec", `{"Command":""}`},
		{"send_command_input", `{}`},
		{"send_command_input", `{"CommandId":"c1"}`},
		{"send_command_input", `{"CommandId":"c1","Input":""}`},
		{"send_command_input", `{"CommandId":"c1","Terminate":false}`},
		{"edit_file", `{"Target":"a","Replacement":"b"}`},
		{"replace_file_content", `{}`},
		{"multi_replace_file_content", `{}`},
		{"code_action", `{}`},
		{"write_file", `{"Content":"hi"}`},
		{"write_to_file", `{}`},
		{"view_file", `{}`},
		{"read_file", `{}`},
		{"view_file_outline", `{}`},
		{"view_code_item", `{}`},
		{"view_code_item", `{"NodePaths":["Foo"]}`},
		{"view_code_item", `{"File":"file:/workspace/.env"}`},
		{"view_code_item", `{"File":"file:///workspace/.env?a=1"}`},
		{"view_code_item", `{"File":"file:///workspace/.env#x"}`},
		{"delete_directory", `{}`},
		{"move", `{"SourcePath":"a.txt"}`},
		{"move", `{"DestinationPath":"b.txt"}`},
		{"edit_file", `{"TargetFile":"file://workspace/.env"}`},
		{"edit_file", `{"TargetFile":"ok.txt","Path":"file:///a%zz.env"}`},
		{"move", `{"SourcePath":"a.txt","DestinationPath":"file://badhost/.env"}`},
	}
	for _, tc := range invalidCases {
		if reason := a.ValidatePreTool(tc.tool, json.RawMessage(tc.args)); reason == "" {
			t.Errorf("ValidatePreTool(%s, %s) = empty, want fail-closed reason", tc.tool, tc.args)
		}
	}
}

func TestAuthErrorPrecisionNoProseFalsePositives(t *testing.T) {
	a := New()

	// PLANNER_RESPONSE with status ERROR must NOT scan s.Content (model prose).
	proseErr := `{"step_index":1,"type":"PLANNER_RESPONSE","status":"ERROR","content":"I noticed the user got authentication expired; please sign in again","error":"connection reset by peer"}`
	if got := a.AuthErrorEvent([]byte(proseErr)); got.AuthError != nil {
		t.Fatalf("PLANNER_RESPONSE s.Content prose misclassified as AuthError: %+v", got)
	}
	// PLANNER_RESPONSE with status ERROR DOES classify structured s.Error / s.ErrorMessage.
	structErr := `{"step_index":2,"type":"PLANNER_RESPONSE","status":"ERROR","content":"partial","error_message":"rpc error: code = Unauthenticated desc = token expired"}`
	if got := a.AuthErrorEvent([]byte(structErr)); got.AuthError == nil || got.AuthError.GetKind() != protocol.AuthErrorProviderAuth {
		t.Fatalf("PLANNER_RESPONSE s.ErrorMessage = %+v, want ProviderAuth", got)
	}

	// ClassifyOneShotError must NEVER scan raw stdout prose or env.Result when is_error=false.
	for _, tc := range []struct {
		name   string
		stdout string
		stderr string
	}{
		{"raw_stdout_prose", "authentication expired; please sign in again", ""},
		{"json_is_error_false_result_prose", `{"is_error":false,"result":"authentication expired; please sign in again"}`, ""},
		{"stderr_github_cli_not_signed_in", "", "gh: not signed in to GitHub CLI\n"},
		{"stderr_midline_mcp_auth_error", "", "Error invoking MCP tool github: authentication failed\n"},
		{"stderr_429_quota_on_same_line", "", "HTTP 429 RESOURCE_EXHAUSTED: authentication failed\n"},
	} {
		if got := a.ClassifyOneShotError([]byte(tc.stdout), []byte(tc.stderr)); got != nil {
			t.Errorf("%s: got %+v, want nil", tc.name, got)
		}
	}

	// Multi-line stderr: MCP warning on line 1 does not suppress genuine auth expiry on line 2.
	multi := "WARN: failed calling mcp server docs: 429 quota exceeded\nERROR: authentication expired; please sign in again\n"
	if got := a.ClassifyOneShotError(nil, []byte(multi)); got == nil || got.GetKind() != protocol.AuthErrorOAuthExpired {
		t.Fatalf("multi-line stderr = %+v, want OAuthExpired", got)
	}
}

func TestApplyMCPConfigDiffUserProtectionBoundedIOAnd0600(t *testing.T) {
	a := New()
	dir := t.TempDir()
	path := filepath.Join(dir, "mcp_config.json")

	// 1. Pre-existing user entry with loose 0644 mode:
	//    - Differing spec MUST return conflict error without mutating file.
	//    - Identical spec MUST succeed without claiming Mako ownership, AND enforce 0600 mode!
	userSpec := `{"mcpServers":{"gh":{"command":"/bin/gh","args":["serve"],"disabled":false}}}`
	if err := os.WriteFile(path, []byte(userSpec), 0o644); err != nil {
		t.Fatal(err)
	}
	diffEntries, _, err := a.FormatMCPServers(nil, []agent.Server{{ID: "gh", Command: "/bin/other-gh"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.ApplyMCPConfigDiff(path, diffEntries, nil, nil); err == nil {
		t.Fatal("expected conflict error when upserting over differing user-authored entry")
	}

	sameEntries, _, err := a.FormatMCPServers(nil, []agent.Server{{ID: "gh", Command: "/bin/gh", Args: []string{"serve"}}})
	if err != nil {
		t.Fatal(err)
	}
	owned, err := a.ApplyMCPConfigDiff(path, sameEntries, nil, nil)
	if err != nil {
		t.Fatalf("identical user entry failed: %v", err)
	}
	if len(owned) != 0 {
		t.Fatalf("identical pre-existing user entry was claimed as Mako-owned: %+v", owned)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("unchanged early-return mode = %o, want 0600", fi.Mode().Perm())
	}

	// 2. Oversized mcp_config.json is rejected cleanly by bounded read.
	bigPath := filepath.Join(dir, "big_mcp_config.json")
	if err := os.WriteFile(bigPath, bytes.Repeat([]byte(" "), maxMCPConfigRead+32), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := a.ApplyMCPConfigDiff(bigPath, sameEntries, nil, nil); err == nil {
		t.Fatal("expected oversized mcp_config.json error")
	}

	// 3. Non-regular path (directory) is rejected cleanly without hanging.
	dirPath := filepath.Join(dir, "dir_mcp_config.json")
	if err := os.Mkdir(dirPath, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := a.ApplyMCPConfigDiff(dirPath, sameEntries, nil, nil); err == nil {
		t.Fatal("expected non-regular mcp_config.json error")
	}
}

// Versions before the stable core link named the staged build in agy's
// mcp_config.json and kept no lease of it; after an update that entry must be
// taken back as Mako's rather than refused as the user's.
func TestApplyMCPConfigDiffAdoptsStaleStagedCoreEntry(t *testing.T) {
	a := New()
	dir := t.TempDir()
	path := filepath.Join(dir, "mcp_config.json")
	bin := filepath.Join(dir, "run", "cores", "bin")
	sock := filepath.Join(dir, "run", "agents.sock")
	entry := func(command string, args ...string) map[string]json.RawMessage {
		t.Helper()
		e, _, err := a.FormatMCPServers(nil, []agent.Server{{ID: "mako", Command: command, Args: args}})
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	seed := func(command string, args ...string) {
		t.Helper()
		doc, _ := json.Marshal(map[string]any{"mcpServers": entry(command, args...)})
		if err := os.WriteFile(path, doc, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	want := entry(filepath.Join(bin, "mako-core"), "agent-mcp", sock)

	seed(filepath.Join(bin, "mako-core-ff8f09f759ab"), "agent-mcp", sock)
	owned, err := a.ApplyMCPConfigDiff(path, want, nil, nil)
	if err != nil {
		t.Fatalf("stale staged-core entry refused: %v", err)
	}
	if owned["mako"] == "" {
		t.Fatalf("adopted entry not owned, so release would leave it: %+v", owned)
	}
	var doc struct{ MCPServers map[string]json.RawMessage }
	raw, _ := os.ReadFile(path)
	if err := json.Unmarshal(raw, &doc); err != nil || hashCompactJSON(doc.MCPServers["mako"]) != hashCompactJSON(want["mako"]) {
		t.Fatalf("entry not replaced: %s", raw)
	}
	if _, err := a.ApplyMCPConfigDiff(path, nil, nil, owned); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(path); bytes.Contains(raw, []byte(`"mako"`)) {
		t.Fatalf("release left the adopted entry: %s", raw)
	}

	// What only looks like Mako's stays the user's.
	for name, args := range map[string][]any{
		"another directory": {filepath.Join(dir, "bin", "mako-core-ff8f09f759ab"), []string{"agent-mcp", sock}},
		"other arguments":   {filepath.Join(bin, "mako-core-ff8f09f759ab"), []string{"agent-mcp", filepath.Join(dir, "other.sock")}},
		"not a staged core": {filepath.Join(bin, "gh"), []string{"agent-mcp", sock}},
	} {
		seed(args[0].(string), args[1].([]string)...)
		if _, err := a.ApplyMCPConfigDiff(path, want, nil, nil); err == nil {
			t.Errorf("%s: user entry overwritten", name)
		}
	}
}

func FuzzCleanFileURI(f *testing.F) {
	f.Add("file:///workspace/.env")
	f.Add("FILE://LOCALHOST/workspace/a%20b.txt")
	f.Add("file:///C:/Users/me/.env")
	f.Add("file://workspace/.env")
	f.Add("file:/workspace/project/.env")
	f.Add("file:///workspace/project/.env?a=1")
	f.Add("file:///workspace/project/.env#frag")
	f.Add("file:///workspace/%zz")
	f.Add("file:///workspace/%00")
	f.Add("/normal/path/file.txt")
	f.Add("")
	f.Fuzz(func(t *testing.T, raw string) {
		got, ok := cleanFileURI(raw)
		trimmed := strings.TrimSpace(raw)
		lower := strings.ToLower(trimmed)
		if strings.HasPrefix(lower, "file:") {
			if !strings.HasPrefix(lower, "file://") {
				if ok {
					t.Fatalf("cleanFileURI(%q) accepted non-file:// file: URI as %q", raw, got)
				}
				return
			}
			if ok {
				if got == "" || strings.ContainsRune(got, '\x00') {
					t.Fatalf("cleanFileURI(%q) returned invalid path %q", raw, got)
				}
				if strings.ContainsAny(trimmed[len("file://"):], "?#") {
					t.Fatalf("cleanFileURI(%q) accepted unencoded query/fragment as %q", raw, got)
				}
			}
		}
	})
}

func FuzzClassifyAuthErrorText(f *testing.F) {
	f.Add("authentication expired; please sign in again")
	f.Add("Welcome back! You are currently not signed in.")
	f.Add("not signed in to GitHub CLI")
	f.Add("mcp server github: authentication failed")
	f.Add("HTTP 429 RESOURCE_EXHAUSTED: authentication failed")
	f.Add("rpc error: code = Unauthenticated desc = missing credentials")
	f.Add("")
	f.Fuzz(func(t *testing.T, text string) {
		got := ClassifyAuthErrorText(text)
		if got != nil && got.Provider != "agy" {
			t.Fatalf("unexpected provider %q for %q", got.Provider, text)
		}
	})
}
