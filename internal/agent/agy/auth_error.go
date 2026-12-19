package agy

import (
	"bytes"
	"encoding/json"
	"strings"
	"time"

	"github.com/ironpark/ggrep/regexp"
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
	agyMCPMentionRe       = regexp.MustCompile(`(?i)(?:\bmcp\b|\bcall_mcp_tool\b)`)

	agyOAuthExpiredRe = regexp.MustCompile(`(?i)(?:authentication\s+expired(?:\s*;\s*please\s+sign\s+in\s+again)?|not\s+signed\s+in(?:\s+to\s+(?:antigravity|agy|google|code\s+assist)\b|\s*(?:$|[.!;,]))|please\s+sign\s+in\s+again|oauth2:\s*"?invalid_grant"?|\binvalid_grant\b|keyringauth:\s*failed\s+to\s+load\s+stored\s+token|code\s+assist\s+auth\s+provider\s+is\s+not\s+initialized)`)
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

// ClassifyAuthErrorText classifies a top-level agy error string line-by-line
// into a structured AuthError when it reflects host login expiry or provider
// unauthenticated failures. Lines mentioning quota/rate-limits (429 /
// RESOURCE_EXHAUSTED) or MCP servers/tools are explicitly excluded.
func ClassifyAuthErrorText(text string) *protocol.AuthError {
	var providerMatch *protocol.AuthError
	for line := range strings.Lines(text) {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if agyQuotaOrRateLimitRe.MatchString(trimmed) || agyMCPMentionRe.MatchString(trimmed) {
			continue
		}
		if agyOAuthExpiredRe.MatchString(trimmed) {
			return agyAuthError(protocol.AuthErrorOAuthExpired)
		}
		if providerMatch == nil && agyProviderAuthRe.MatchString(trimmed) {
			providerMatch = agyAuthError(protocol.AuthErrorProviderAuth)
		}
	}
	return providerMatch
}

// AuthErrorEvent implements agent.LogAuthErrors for agy's transcript_full.jsonl.
// Only structured error fields (ERROR_MESSAGE, or PLANNER_RESPONSE s.Error /
// s.ErrorMessage when status == ERROR) produce an AuthError; model prose
// (PLANNER_RESPONSE s.Content), USER_INPUT, GENERIC (tool outputs),
// SYSTEM_MESSAGE, and CHECKPOINT steps are never scanned. A subsequent
// non-error PLANNER_RESPONSE reports Cleared: true so resolved auth errors clear.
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
			// Never scan s.Content (model prose); classify only structured error fields.
			for _, cand := range []string{s.Error, s.ErrorMessage} {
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
// agy reported an authentication or sign-in failure. Raw stdout prose and
// JSON envelopes with is_error=false are never classified as auth errors.
func ClassifyOneShotError(stdout, stderr []byte) *protocol.AuthError {
	trimmedOut := bytes.TrimSpace(stdout)
	if len(trimmedOut) > 0 && trimmedOut[0] == '{' {
		var env struct {
			IsError bool   `json:"is_error"`
			Error   string `json:"error"`
		}
		if json.Unmarshal(trimmedOut, &env) == nil {
			if !env.IsError {
				return nil
			}
			if authErr := ClassifyAuthErrorText(env.Error); authErr != nil {
				return authErr
			}
			return ClassifyAuthErrorText(string(stderr))
		}
	}
	return ClassifyAuthErrorText(string(stderr))
}
