package agy

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const (
	// LoginCommand is the host CLI command to re-authenticate agy.
	LoginCommand = "agy"

	loginExpiredSummary  = "Antigravity login expired on the host"
	loginExpiredGuidance = "Run `agy` on the host machine running this session to sign in again, with the same OS user and Antigravity configuration. This is separate from Mako node access. After signing in, review the conversation and resend your prompt if needed; Mako has not retried it."

	providerAuthSummary  = "Antigravity provider authentication failed on the host"
	providerAuthGuidance = "Check this session's Antigravity credentials and configuration on the host machine, or run `agy` with the same OS user and configuration to sign in again. This is separate from Mako node access. After fixing it, review the conversation and resend your prompt if needed; Mako has not retried it."
)

var (
	agyQuotaOrRateLimitRe = regexp.MustCompile(`(?i)\b(?:429|resource_exhausted|quota\s+exceeded|rate\s+limit|too\s+many\s+requests)\b`)
	agyMCPPrefixRe        = regexp.MustCompile(`(?i)^\s*(?:mcp(?:\s+server|\s+tool|_tool)?[:\s-]|call_mcp_tool\b)`)

	agyOAuthExpiredRe = regexp.MustCompile(`(?i)(?:authentication\s+expired(?:\s*;\s*please\s+sign\s+in\s+again)?|not\s+signed\s+in\b|currently\s+not\s+signed\s+in|please\s+sign\s+in\s+again|oauth2:\s*"?invalid_grant"?|\binvalid_grant\b|keyringauth:\s*failed\s+to\s+load\s+stored\s+token|code\s+assist\s+auth\s+provider\s+is\s+not\s+initialized)`)
	agyProviderAuthRe = regexp.MustCompile(`(?i)(?:rpc\s+error:\s*code\s*=\s*unauthenticated\b|\b(?:code|status)\s*=\s*unauthenticated\b|\bunauthenticated\s*:|\bauthentication\s+(?:failed|required)\b)`)
)

func agyAuthError(kind string) *protocol.AuthError {
	if kind == protocol.AuthErrorOAuthExpired {
		return &protocol.AuthError{
			Kind:     protocol.AuthErrorOAuthExpired,
			Provider: "agy",
			Summary:  loginExpiredSummary,
			Guidance: loginExpiredGuidance,
			Command:  LoginCommand,
		}
	}
	return &protocol.AuthError{
		Kind:     protocol.AuthErrorProviderAuth,
		Provider: "agy",
		Summary:  providerAuthSummary,
		Guidance: providerAuthGuidance,
		Command:  LoginCommand,
	}
}

// ClassifyAuthErrorText classifies a top-level agy error string into a
// structured AuthError when it reflects host login expiry or provider
// unauthenticated failures. Quota/rate-limit (429 / RESOURCE_EXHAUSTED) and
// MCP server errors are explicitly excluded.
func ClassifyAuthErrorText(text string) *protocol.AuthError {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return nil
	}
	if agyQuotaOrRateLimitRe.MatchString(trimmed) || agyMCPPrefixRe.MatchString(trimmed) {
		return nil
	}
	if agyOAuthExpiredRe.MatchString(trimmed) {
		return agyAuthError(protocol.AuthErrorOAuthExpired)
	}
	if agyProviderAuthRe.MatchString(trimmed) {
		return agyAuthError(protocol.AuthErrorProviderAuth)
	}
	return nil
}

// AuthErrorEvent implements agent.LogAuthErrors for agy's transcript_full.jsonl.
// Only top-level model/executor error steps (ERROR_MESSAGE, or PLANNER_RESPONSE
// with status ERROR) produce an AuthError; USER_INPUT, GENERIC (tool outputs),
// SYSTEM_MESSAGE, and CHECKPOINT steps are ignored. A subsequent non-error
// PLANNER_RESPONSE reports Cleared: true so resolved auth errors clear.
func (*Agent) AuthErrorEvent(line []byte) agent.LogAuthEvent {
	if !bytes.Contains(line, []byte(`"ERROR_MESSAGE"`)) && !bytes.Contains(line, []byte(`"PLANNER_RESPONSE"`)) {
		return agent.LogAuthEvent{}
	}
	var s struct {
		Type         string            `json:"type"`
		Status       string            `json:"status"`
		Content      string            `json:"content"`
		Error        string            `json:"error"`
		ErrorMessage string            `json:"error_message"`
		Created      time.Time         `json:"created_at"`
		ToolCalls    []json.RawMessage `json:"tool_calls"`
	}
	if json.Unmarshal(line, &s) != nil {
		return agent.LogAuthEvent{}
	}
	switch s.Type {
	case "ERROR_MESSAGE":
		for _, cand := range []string{s.Error, s.ErrorMessage, s.Content} {
			if authErr := ClassifyAuthErrorText(cand); authErr != nil {
				return agent.LogAuthEvent{AuthError: authErr, At: s.Created}
			}
		}
		return agent.LogAuthEvent{}
	case "PLANNER_RESPONSE":
		if s.Status == "ERROR" {
			for _, cand := range []string{s.Error, s.ErrorMessage, s.Content} {
				if authErr := ClassifyAuthErrorText(cand); authErr != nil {
					return agent.LogAuthEvent{AuthError: authErr, At: s.Created}
				}
			}
			return agent.LogAuthEvent{}
		}
		if strings.TrimSpace(s.Content) != "" || len(s.ToolCalls) > 0 {
			return agent.LogAuthEvent{Cleared: true, At: s.Created}
		}
	}
	return agent.LogAuthEvent{}
}

// ClassifyOneShotError implements agent.OneShotErrorClassifier.
func (*Agent) ClassifyOneShotError(stdout, stderr []byte) *protocol.AuthError {
	return ClassifyOneShotError(stdout, stderr)
}

// ClassifyOneShotError inspects stdout/stderr from a failed (or exit-0
// is_error=true) `agy --print` invocation and returns a fixed AuthError when
// agy reported an authentication or sign-in failure.
func ClassifyOneShotError(stdout, stderr []byte) *protocol.AuthError {
	var env struct {
		IsError  bool            `json:"is_error"`
		Error    string          `json:"error"`
		Result   json.RawMessage `json:"result"`
		Response json.RawMessage `json:"response"`
	}
	if json.Unmarshal(bytes.TrimSpace(stdout), &env) == nil {
		if env.IsError || strings.TrimSpace(env.Error) != "" {
			if authErr := ClassifyAuthErrorText(env.Error); authErr != nil {
				return authErr
			}
			for _, raw := range []json.RawMessage{env.Result, env.Response} {
				var s string
				if json.Unmarshal(raw, &s) == nil {
					if authErr := ClassifyAuthErrorText(s); authErr != nil {
						return authErr
					}
				}
			}
			if authErr := ClassifyAuthErrorText(string(stderr)); authErr != nil {
				return authErr
			}
			return nil
		}
	}
	if authErr := ClassifyAuthErrorText(string(stderr)); authErr != nil {
		return authErr
	}
	return ClassifyAuthErrorText(string(stdout))
}
