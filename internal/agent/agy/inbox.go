package agy

import (
	"encoding/json"
	"strings"

	"github.com/ironpark/mako/internal/agent"
)

// agy takes a message as the reply to two of its hooks. What PreInvocation
// injects, before each call of the model, it logs as a prompt, a USER_INPUT
// step, and the model reads it in that very call. The reason a Stop hook has
// the turn go on for is logged as a SYSTEM_MESSAGE step. Both are logged at
// once, before the model's own next step.

// stopReasonMark heads a Stop hook's reason in agy's log.
const stopReasonMark = "Stop hook blocked termination:"

// TakesMessage implements agent.TurnInbox.
func (*Agent) TakesMessage(input []byte) (agent.HookSlot, bool) {
	var in hookInput
	if json.Unmarshal(input, &in) != nil {
		return agent.HookSlot{}, false
	}
	switch in.eventName() {
	case "PreInvocation":
		return agent.HookSlot{Step: max(in.InitialNumSteps, 0)}, true
	case "Stop":
		// Of the reasons a turn ends for, only this one is the model's own
		// doing: the rest are errors, limits and the user.
		return agent.HookSlot{Ending: true}, in.terminationReason() == "NO_TOOL_CALL" && !in.ContinuationActive
	}
	return agent.HookSlot{}, false
}

// MessageReply implements agent.TurnInbox. The message goes in as the user's
// rather than the system's: it is what typing it at the prompt would make it.
func (*Agent) MessageReply(slot agent.HookSlot, text string) []byte {
	var reply any
	if slot.Ending {
		reply = struct {
			Decision string `json:"decision"`
			Reason   string `json:"reason"`
		}{"continue", text}
	} else {
		type step struct {
			UserMessage string `json:"userMessage"`
		}
		reply = struct {
			InjectSteps []step `json:"injectSteps"`
		}{[]step{{text}}}
	}
	out, _ := json.Marshal(reply)
	return append(out, '\n')
}

// takenHead is how much of a message is looked for in the log: the heading
// mako gives each names it for good, and agy may cut what is long.
const takenHead = 256

// MessageTaken implements agent.TurnInbox.
func (*Agent) MessageTaken(line []byte, slot agent.HookSlot, text string) agent.TakenState {
	var s step
	if json.Unmarshal(line, &s) != nil || s.Index < slot.Step {
		return agent.TakenUnknown
	}
	if s.Type == "PLANNER_RESPONSE" {
		// The model answered without it. The answer a Stop hook ran for may
		// only now be written, and says nothing.
		if slot.Ending {
			return agent.TakenUnknown
		}
		return agent.NotTaken
	}
	want := strings.Join(strings.Fields(text), " ")
	if len(want) > takenHead {
		want = strings.ToValidUTF8(want[:takenHead], "")
	}
	if want != "" && strings.Contains(strings.Join(strings.Fields(s.Content), " "), want) {
		return agent.Taken
	}
	if slot.Ending && s.Type == "USER_INPUT" {
		return agent.NotTaken // another turn began
	}
	return agent.TakenUnknown
}

// stopReason is the message of mako's a SYSTEM_MESSAGE step holds as the
// reason a Stop hook had the turn go on for, "" for any other.
func stopReason(content string) string {
	_, reason, ok := strings.Cut(content, stopReasonMark)
	if !ok {
		return ""
	}
	reason = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(reason), "</SYSTEM_MESSAGE>"))
	if !isMakoMessage(reason) {
		return ""
	}
	return reason
}
