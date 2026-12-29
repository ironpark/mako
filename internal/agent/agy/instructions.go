package agy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/ironpark/mako/internal/agent"
)

// InstructionDelivery reports that agy delivers session instructions natively
// through its SessionStart hook's injectSteps systemMessage reply.
func (*Agent) InstructionDelivery() agent.InstructionDelivery {
	return agent.DeliverySessionHook
}

// InstructionDeliveryDetail describes agy's native SessionStart hook delivery.
func (*Agent) InstructionDeliveryDetail() string {
	return "SessionStart hook"
}

// WaitGuidance returns agy's native wake-up wait guidance.
func (*Agent) WaitGuidance(tools agent.WaitGuidanceTools) string {
	return fmt.Sprintf("Incoming Mako messages, child status notes, and %s notifications reach you automatically: with your next model call while you work, or as a new prompt once your turn has ended. NEVER poll %s in a loop: after spawning or messaging a teammate, continue other work or end your turn and you will be woken up when replies arrive. Use %s (non-blocking) for a notification when an agent's turn ends or prints specific terminal text, or %s to inspect your own delivered/uncertain message history read-only.", tools.Watch, tools.ReadMessage, tools.Watch, tools.ReadHistory)
}

// WithInstructions reports whether non-empty composed instructions should be
// delivered via the SessionStart hook. Because agy injects instructions when
// the SessionStart hook fires, l is left untouched.
func (*Agent) WithInstructions(_ *agent.Launch, text, _ string) bool {
	return strings.TrimSpace(text) != ""
}

// SessionStartReply formats composed session instructions as an agy
// SessionStart hook JSON reply injecting a marked systemMessage step.
// Returns nil when text is empty.
func (*Agent) SessionStartReply(text string) []byte {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	type sysMsg struct {
		SystemMessage string `json:"systemMessage"`
	}
	type injectStep struct {
		SystemMessage sysMsg `json:"systemMessage"`
	}
	reply := struct {
		InjectSteps []injectStep `json:"injectSteps"`
	}{
		InjectSteps: []injectStep{{
			SystemMessage: sysMsg{
				SystemMessage: agent.InstructionMarker + "\n" + text,
			},
		}},
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(reply); err != nil {
		return nil
	}
	return buf.Bytes()
}

// isMakoInstructions reports whether a SYSTEM_MESSAGE transcript step carries
// Mako's SessionStart-injected instructions rather than a user-facing Stop hook
// continuation message.
func isMakoInstructions(content string) bool {
	if !strings.Contains(content, agent.InstructionMarker) {
		return false
	}
	if reason := stopReason(content); reason != "" && !strings.HasPrefix(reason, agent.InstructionMarker) {
		return false
	}
	return true
}
