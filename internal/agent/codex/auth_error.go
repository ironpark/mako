package codex

import (
	"bytes"
	"encoding/json"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/codex/appserver"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// AuthErrorEvent implements agent.LogAuthErrors for Codex rollout JSONL logs.
// Only `event_msg` control records are inspected; `response_item` conversation
// content (user prompts, assistant replies, tool calls/outputs) never triggers.
func (*Agent) AuthErrorEvent(line []byte) agent.LogAuthEvent {
	if !bytes.Contains(line, []byte(`"event_msg"`)) {
		return agent.LogAuthEvent{}
	}
	var r struct {
		Type      string    `json:"type"`
		Timestamp time.Time `json:"timestamp"`
		Payload   struct {
			Type               string          `json:"type"`
			Message            string          `json:"message"`
			CodexErrorInfo     json.RawMessage `json:"codex_error_info"`
			CodexErrorInfoAlt  json.RawMessage `json:"codexErrorInfo"`
			AdditionalDetails  string          `json:"additional_details"`
			AdditionalDetails2 string          `json:"additionalDetails"`
		} `json:"payload"`
	}
	if json.Unmarshal(line, &r) != nil || r.Type != "event_msg" {
		return agent.LogAuthEvent{}
	}
	switch r.Payload.Type {
	case "error":
		info := r.Payload.CodexErrorInfo
		if len(bytes.TrimSpace(info)) == 0 {
			info = r.Payload.CodexErrorInfoAlt
		}
		details := r.Payload.AdditionalDetails
		if details == "" {
			details = r.Payload.AdditionalDetails2
		}
		if authErr := appserver.ClassifyTurnError(appserver.TurnError{
			Message:           r.Payload.Message,
			CodexErrorInfo:    info,
			AdditionalDetails: details,
		}); authErr != nil {
			return agent.LogAuthEvent{AuthError: authErr, At: r.Timestamp}
		}
	case "task_started", "task_complete":
		return agent.LogAuthEvent{Cleared: true, At: r.Timestamp}
	}
	return agent.LogAuthEvent{}
}

// ClassifyOneShotError implements agent.OneShotErrorClassifier.
func (*Agent) ClassifyOneShotError(stdout, stderr []byte) *protocol.AuthError {
	return appserver.ClassifyOneShotError(stdout, stderr)
}
