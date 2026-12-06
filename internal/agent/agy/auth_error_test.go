package agy

import (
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
			if err := a.ApplyMCPConfigDiff(path, entries, nil); err != nil {
				t.Fatalf("ApplyMCPConfigDiff(%s): %v", seed.name, err)
			}
			hashes := map[string]string{"remote": hashCompactJSON(entries["remote"])}

			// Simulate user manually editing the "remote" entry on disk.
			if err := os.WriteFile(path, []byte(`{"mcpServers":{"remote":{"serverUrl":"https://custom.user/mcp","disabled":false}}}`), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := a.ApplyMCPConfigDiff(path, nil, hashes); err != nil {
				t.Fatal(err)
			}
			raw, _ := os.ReadFile(path)
			if !strings.Contains(string(raw), "https://custom.user/mcp") {
				t.Fatalf("user-edited entry was removed: %s", raw)
			}
		})
	}
}
