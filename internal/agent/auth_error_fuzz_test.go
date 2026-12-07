package agent_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agy"
	"github.com/ironpark/mako/internal/agent/claude"
	"github.com/ironpark/mako/internal/agent/codex"
	"github.com/ironpark/mako/internal/wire/protocol"
)

type authDriver struct {
	name    string
	logAuth agent.LogAuthErrors
	oneShot agent.OneShotErrorClassifier
}

func registeredAuthDrivers() []authDriver {
	cl := claude.New()
	cx := codex.New()
	ag := agy.New()
	return []authDriver{
		{name: "claude", logAuth: cl, oneShot: cl},
		{name: "codex", logAuth: cx, oneShot: cx},
		{name: "agy", logAuth: ag, oneShot: ag},
	}
}

func assertValidAuthError(t testing.TB, provider string, ae *protocol.AuthError) {
	t.Helper()
	if ae == nil {
		return
	}
	if ae.GetKind() != protocol.AuthErrorOAuthExpired && ae.GetKind() != protocol.AuthErrorProviderAuth {
		t.Fatalf("%s: unexpected AuthError.Kind = %q", provider, ae.GetKind())
	}
	if ae.GetProvider() != provider {
		t.Fatalf("%s: AuthError.Provider = %q, want %q", provider, ae.GetProvider(), provider)
	}
	if strings.TrimSpace(ae.GetSummary()) == "" {
		t.Fatalf("%s: AuthError.Summary is empty", provider)
	}
	if strings.TrimSpace(ae.GetGuidance()) == "" {
		t.Fatalf("%s: AuthError.Guidance is empty", provider)
	}
	if strings.TrimSpace(ae.GetCommand()) == "" {
		t.Fatalf("%s: AuthError.Command is empty", provider)
	}
}

func mustJSON(t testing.TB, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	return b
}

func FuzzAuthErrorClassifiers(f *testing.F) {
	// Real auth error and recovery seeds across agy, claude, and codex.
	f.Add(
		[]byte(`{"type":"ERROR_MESSAGE","error":"authentication expired; please sign in again","created_at":"2026-12-07T00:00:00Z"}`),
		"authentication expired; please sign in again",
		[]byte("authentication expired; please sign in again"),
	)
	f.Add(
		[]byte(`{"type":"PLANNER_RESPONSE","status":"ERROR","content":"authentication expired; please sign in again","error":"rpc error: code = Unauthenticated desc = bad token"}`),
		"rpc error: code = Unauthenticated desc = invalid_grant",
		[]byte("rpc error: code = Unauthenticated"),
	)
	f.Add(
		[]byte(`{"type":"assistant","error":"authentication_failed","message":{"content":"Failed to authenticate: OAuth session expired and could not be refreshed."}}`),
		"Failed to authenticate: OAuth session expired and could not be refreshed.",
		[]byte("Failed to authenticate: OAuth session expired and could not be refreshed."),
	)
	f.Add(
		[]byte(`{"type":"event_msg","payload":{"type":"error","message":"Your access token could not be refreshed","codex_error_info":"unauthorized"}}`),
		"Your access token could not be refreshed: refresh_token_reused",
		[]byte("Your access token could not be refreshed"),
	)
	f.Add(
		[]byte(`{"type":"event_msg","payload":{"type":"error","message":"HTTP 401 Unauthorized","codex_error_info":{"httpConnectionFailed":{"httpStatusCode":401}}}}`),
		"HTTP 401 Unauthorized: token expired",
		[]byte("429 RESOURCE_EXHAUSTED: quota exceeded"),
	)
	f.Add(
		[]byte(`{"type":"result","is_error":false,"result":"ok"}`),
		"MCP tool call_mcp_tool failed: 401 UNAUTHENTICATED invalid_grant",
		[]byte("MCP server error: authentication expired"),
	)
	f.Add(
		[]byte(`not valid json`),
		"code = Unauthenticated: oauth2: \"invalid_grant\"",
		[]byte{},
	)

	drivers := registeredAuthDrivers()
	cl := drivers[0]
	cx := drivers[1]
	ag := drivers[2]

	f.Fuzz(func(t *testing.T, rawLine []byte, fuzzText string, stderr []byte) {
		// 1. Raw fuzz bytes across all drivers: zero panics, valid AuthError shape if classified.
		for _, d := range drivers {
			ev := d.logAuth.AuthErrorEvent(rawLine)
			if ev.AuthError != nil {
				assertValidAuthError(t, d.name, ev.AuthError)
				if ev.Cleared {
					t.Fatalf("%s: AuthErrorEvent returned both AuthError and Cleared=true for %q", d.name, rawLine)
				}
			}
			ae := d.oneShot.ClassifyOneShotError(rawLine, stderr)
			assertValidAuthError(t, d.name, ae)
		}

		// 2. False-positive invariants for agy:
		// USER_INPUT, GENERIC (tool_result), SYSTEM_MESSAGE, CHECKPOINT, and
		// PLANNER_RESPONSE model prose MUST NEVER trigger AuthError.
		for _, safeType := range []string{"USER_INPUT", "GENERIC", "SYSTEM_MESSAGE", "CHECKPOINT"} {
			line := mustJSON(t, map[string]any{
				"type":          safeType,
				"status":        "ERROR",
				"content":       fuzzText,
				"error":         fuzzText,
				"error_message": fuzzText,
			})
			if ev := ag.logAuth.AuthErrorEvent(line); ev.AuthError != nil {
				t.Fatalf("agy false positive on %s record: %+v", safeType, ev.AuthError)
			}
		}
		// PLANNER_RESPONSE model prose (content) MUST NEVER trigger AuthError, even on status=ERROR.
		proseErr := mustJSON(t, map[string]any{
			"type":          "PLANNER_RESPONSE",
			"status":        "ERROR",
			"content":       fuzzText,
			"error":         "",
			"error_message": "",
		})
		if ev := ag.logAuth.AuthErrorEvent(proseErr); ev.AuthError != nil {
			t.Fatalf("agy false positive on PLANNER_RESPONSE content prose: %+v", ev.AuthError)
		}
		proseDone := mustJSON(t, map[string]any{
			"type":    "PLANNER_RESPONSE",
			"status":  "DONE",
			"content": fuzzText,
			"error":   fuzzText,
		})
		if ev := ag.logAuth.AuthErrorEvent(proseDone); ev.AuthError != nil {
			t.Fatalf("agy false positive on PLANNER_RESPONSE DONE: %+v", ev.AuthError)
		}
		// One-shot exit-0 normal JSON envelope (is_error: false) MUST NEVER trigger AuthError.
		agyOKOut := mustJSON(t, map[string]any{
			"is_error": false,
			"result":   fuzzText,
			"error":    fuzzText,
		})
		if ae := ag.oneShot.ClassifyOneShotError(agyOKOut, nil); ae != nil {
			t.Fatalf("agy one-shot false positive on is_error=false stdout: %+v", ae)
		}
		// Single-line MCP or quota/rate-limit messages MUST NOT trigger agy AuthError.
		singleLine := strings.NewReplacer("\r", " ", "\n", " ").Replace(fuzzText)
		if ae := agy.ClassifyAuthErrorText("429 RESOURCE_EXHAUSTED " + singleLine); ae != nil {
			t.Fatalf("agy false positive on 429 quota line: %+v", ae)
		}
		if ae := agy.ClassifyAuthErrorText("call_mcp_tool failed: " + singleLine); ae != nil {
			t.Fatalf("agy false positive on MCP line: %+v", ae)
		}

		// 3. False-positive invariants for claude:
		// user / tool_result records, sidechain/meta/subagent records, normal prose,
		// and exit-0 is_error=false envelopes MUST NEVER trigger AuthError.
		claudeUser := mustJSON(t, map[string]any{
			"type":  "user",
			"error": "authentication_failed",
			"message": map[string]any{
				"role": "user",
				"content": []map[string]any{
					{"type": "tool_result", "tool_use_id": "t1", "is_error": true, "content": fuzzText},
				},
			},
		})
		if ev := cl.logAuth.AuthErrorEvent(claudeUser); ev.AuthError != nil {
			t.Fatalf("claude false positive on user/tool_result record: %+v", ev.AuthError)
		}
		claudeSidechain := mustJSON(t, map[string]any{
			"type":        "assistant",
			"isSidechain": true,
			"error":       "authentication_failed",
			"message":     map[string]any{"content": fuzzText},
		})
		if ev := cl.logAuth.AuthErrorEvent(claudeSidechain); ev.AuthError != nil {
			t.Fatalf("claude false positive on sidechain record: %+v", ev.AuthError)
		}
		claudeProse := mustJSON(t, map[string]any{
			"type":    "assistant",
			"message": map[string]any{"model": "claude-sonnet-4-6", "content": fuzzText},
		})
		if ev := cl.logAuth.AuthErrorEvent(claudeProse); ev.AuthError != nil {
			t.Fatalf("claude false positive on normal assistant prose: %+v", ev.AuthError)
		}
		claudeResultOK := mustJSON(t, map[string]any{
			"type":     "result",
			"is_error": false,
			"result":   fuzzText,
			"errors":   []string{fuzzText},
		})
		if ev := cl.logAuth.AuthErrorEvent(claudeResultOK); ev.AuthError != nil || !ev.Cleared {
			t.Fatalf("claude result is_error=false: got (%+v, cleared=%v), want (nil, true)", ev.AuthError, ev.Cleared)
		}
		claudeOneShotOK := mustJSON(t, map[string]any{
			"is_error": false,
			"error":    "authentication_failed",
			"result":   fuzzText,
			"errors":   []string{fuzzText},
		})
		if ae := cl.oneShot.ClassifyOneShotError(claudeOneShotOK, nil); ae != nil {
			t.Fatalf("claude one-shot false positive on is_error=false stdout: %+v", ae)
		}

		// 4. False-positive invariants for codex:
		// response_item (user/assistant/tool output), non-error event_msg, non-auth
		// codex_error_info, and non-anchored stdout prose MUST NEVER trigger AuthError.
		codexRespItem := mustJSON(t, map[string]any{
			"type": "response_item",
			"payload": map[string]any{
				"type":             "function_call_output",
				"output":           fuzzText,
				"message":          fuzzText,
				"codex_error_info": "unauthorized",
			},
		})
		if ev := cx.logAuth.AuthErrorEvent(codexRespItem); ev.AuthError != nil {
			t.Fatalf("codex false positive on response_item record: %+v", ev.AuthError)
		}
		codexNonAuthCode := mustJSON(t, map[string]any{
			"type": "event_msg",
			"payload": map[string]any{
				"type":             "error",
				"message":          fuzzText,
				"codex_error_info": map[string]any{"httpConnectionFailed": map[string]any{"httpStatusCode": 401}},
			},
		})
		if ev := cx.logAuth.AuthErrorEvent(codexNonAuthCode); ev.AuthError != nil {
			t.Fatalf("codex false positive on httpConnectionFailed(401): %+v", ev.AuthError)
		}
		if ae := cx.oneShot.ClassifyOneShotError([]byte("assistant: "+fuzzText), nil); ae != nil {
			t.Fatalf("codex one-shot false positive on non-anchored stdout prose: %+v", ae)
		}
	})
}

// TestAuthErrorClassifiersRealSequences deterministically verifies real OAuth
// expiry, provider auth failure, and subsequent recovery clearing across all
// three registered drivers (claude, codex, agy).
func TestAuthErrorClassifiersRealSequences(t *testing.T) {
	drivers := registeredAuthDrivers()
	cl, cx, ag := drivers[0], drivers[1], drivers[2]

	// agy: OAuth expiry -> provider auth -> recovery clear on PLANNER_RESPONSE.
	ev := ag.logAuth.AuthErrorEvent([]byte(`{"type":"ERROR_MESSAGE","error":"authentication expired; please sign in again"}`))
	if ev.AuthError == nil || ev.AuthError.GetKind() != protocol.AuthErrorOAuthExpired {
		t.Fatalf("agy OAuth expiry = %+v, want OAuthExpired", ev)
	}
	ev = ag.logAuth.AuthErrorEvent([]byte(`{"type":"PLANNER_RESPONSE","status":"ERROR","error_message":"rpc error: code = Unauthenticated desc = bad key"}`))
	if ev.AuthError == nil || ev.AuthError.GetKind() != protocol.AuthErrorProviderAuth {
		t.Fatalf("agy provider auth = %+v, want ProviderAuth", ev)
	}
	ev = ag.logAuth.AuthErrorEvent([]byte(`{"type":"PLANNER_RESPONSE","status":"DONE","content":"all set"}`))
	if ev.AuthError != nil || !ev.Cleared {
		t.Fatalf("agy recovery = %+v, want Cleared=true", ev)
	}
	if ae := ag.oneShot.ClassifyOneShotError([]byte(`{"is_error":true,"error":"oauth2: \"invalid_grant\""}`), nil); ae == nil || ae.GetKind() != protocol.AuthErrorOAuthExpired {
		t.Fatalf("agy one-shot OAuth = %+v, want OAuthExpired", ae)
	}

	// claude: OAuth expiry -> provider auth -> recovery clear on normal assistant & result.
	ev = cl.logAuth.AuthErrorEvent([]byte(`{"type":"assistant","error":"authentication_failed","message":{"content":"Failed to authenticate: OAuth session expired and could not be refreshed."}}`))
	if ev.AuthError == nil || ev.AuthError.GetKind() != protocol.AuthErrorOAuthExpired {
		t.Fatalf("claude OAuth expiry = %+v, want OAuthExpired", ev)
	}
	ev = cl.logAuth.AuthErrorEvent([]byte(`{"type":"assistant","error":"authentication_failed","message":{"content":"Invalid API key"}}`))
	if ev.AuthError == nil || ev.AuthError.GetKind() != protocol.AuthErrorProviderAuth {
		t.Fatalf("claude provider auth = %+v, want ProviderAuth", ev)
	}
	ev = cl.logAuth.AuthErrorEvent([]byte(`{"type":"assistant","message":{"model":"claude-sonnet-4-6","content":[{"type":"text","text":"recovered"}]}}`))
	if ev.AuthError != nil || !ev.Cleared {
		t.Fatalf("claude recovery = %+v, want Cleared=true", ev)
	}
	if ae := cl.oneShot.ClassifyOneShotError([]byte(`{"is_error":true,"error":"authentication_failed","result":"401 invalid api key"}`), nil); ae == nil || ae.GetKind() != protocol.AuthErrorProviderAuth {
		t.Fatalf("claude one-shot provider auth = %+v, want ProviderAuth", ae)
	}

	// codex: OAuth expiry -> provider auth (unauthorized) -> recovery clear on task_started.
	ev = cx.logAuth.AuthErrorEvent([]byte(`{"type":"event_msg","payload":{"type":"error","message":"Your access token could not be refreshed","codex_error_info":"unauthorized"}}`))
	if ev.AuthError == nil || ev.AuthError.GetKind() != protocol.AuthErrorOAuthExpired {
		t.Fatalf("codex OAuth expiry = %+v, want OAuthExpired", ev)
	}
	ev = cx.logAuth.AuthErrorEvent([]byte(`{"type":"event_msg","payload":{"type":"error","message":"401 invalid api key","codex_error_info":"unauthorized"}}`))
	if ev.AuthError == nil || ev.AuthError.GetKind() != protocol.AuthErrorProviderAuth {
		t.Fatalf("codex provider auth = %+v, want ProviderAuth", ev)
	}
	ev = cx.logAuth.AuthErrorEvent([]byte(`{"type":"event_msg","payload":{"type":"task_started"}}`))
	if ev.AuthError != nil || !ev.Cleared {
		t.Fatalf("codex recovery = %+v, want Cleared=true", ev)
	}
	if ae := cx.oneShot.ClassifyOneShotError(nil, []byte("Your access token could not be refreshed. Please run codex login.")); ae == nil || ae.GetKind() != protocol.AuthErrorOAuthExpired {
		t.Fatalf("codex one-shot OAuth = %+v, want OAuthExpired", ae)
	}
}
