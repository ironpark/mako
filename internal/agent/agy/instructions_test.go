package agy

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/agent"
)

func TestAgyInstructionDeliveryAndWithInstructions(t *testing.T) {
	a := New()
	if got := a.InstructionDelivery(); got != agent.DeliverySessionHook {
		t.Fatalf("InstructionDelivery() = %v, want %v", got, agent.DeliverySessionHook)
	}
	if got := agent.InstructionDeliveryOf(a); got != agent.DeliverySessionHook {
		t.Fatalf("InstructionDeliveryOf(agy) = %v, want %v", got, agent.DeliverySessionHook)
	}
	if got := agent.InstructionDeliveryDetailOf(a); got != "SessionStart hook" {
		t.Fatalf("InstructionDeliveryDetailOf(agy) = %q, want %q", got, "SessionStart hook")
	}
	wg := agent.WaitGuidanceOf(a, agent.WaitGuidanceTools{Watch: "watch_agent", ReadMessage: "read_messages", ReadHistory: "read_messages(include_history=true)"})
	if !strings.Contains(wg, "with your next model call") || !strings.Contains(wg, "read_messages(include_history=true)") {
		t.Fatalf("WaitGuidanceOf(agy) = %q", wg)
	}

	l := agent.Launch{Command: []string{"agy", "--model", "gemini"}}
	if a.WithInstructions(&l, "", "") {
		t.Fatal("WithInstructions(empty) = true, want false")
	}
	if a.WithInstructions(&l, "  \n\t ", "") {
		t.Fatal("WithInstructions(whitespace) = true, want false")
	}
	if !a.WithInstructions(&l, "Use TeX math.", "") {
		t.Fatal("WithInstructions(non-empty) = false, want true")
	}
	// SessionHook delivery must not mutate l.Command.
	if len(l.Command) != 3 || l.Command[0] != "agy" || l.Command[1] != "--model" || l.Command[2] != "gemini" {
		t.Fatalf("WithInstructions mutated command: %q", l.Command)
	}
}

func TestAgySessionStartHookUsesInjectFlag(t *testing.T) {
	entry := hookEntry("/bin/mako-core hook /run/hooks.sock")
	raw, err := json.Marshal(entry)
	if err != nil {
		t.Fatal(err)
	}
	var parsed map[string][]map[string]any
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatal(err)
	}
	handlers := parsed["SessionStart"]
	if len(handlers) != 1 {
		t.Fatalf("SessionStart handlers = %v", handlers)
	}
	want := "/bin/mako-core hook /run/hooks.sock SessionStart --agent agy --inject"
	if got := handlers[0]["command"]; got != want {
		t.Fatalf("SessionStart command = %q, want %q", got, want)
	}
}

func TestAgySessionStartReply(t *testing.T) {
	a := New()
	if got := a.SessionStartReply(""); got != nil {
		t.Fatalf("SessionStartReply(empty) = %q, want nil", got)
	}
	if got := a.SessionStartReply(" \n "); got != nil {
		t.Fatalf("SessionStartReply(whitespace) = %q, want nil", got)
	}

	reply := a.SessionStartReply("Write math as $x^2$.")
	// Verify literal marker (not HTML-escaped \u003c) and exact protojson structure.
	if !strings.Contains(string(reply), agent.InstructionMarker) {
		t.Fatalf("reply missing literal marker: %s", reply)
	}
	var parsed struct {
		InjectSteps []struct {
			SystemMessage struct {
				SystemMessage string `json:"systemMessage"`
			} `json:"systemMessage"`
		} `json:"injectSteps"`
	}
	if err := json.Unmarshal(reply, &parsed); err != nil {
		t.Fatalf("invalid JSON %q: %v", reply, err)
	}
	if len(parsed.InjectSteps) != 1 {
		t.Fatalf("injectSteps = %+v", parsed.InjectSteps)
	}
	wantText := agent.InstructionMarker + "\nWrite math as $x^2$."
	if got := parsed.InjectSteps[0].SystemMessage.SystemMessage; got != wantText {
		t.Fatalf("systemMessage = %q, want %q", got, wantText)
	}
}

func TestAgyLogFiltersInjectedInstructionsWithoutBreakingOtherMessages(t *testing.T) {
	a := New()
	dec := a.NewDecoder()

	// Real agy 1.6.5 wrapped SessionStart SYSTEM_MESSAGE record.
	wrappedContent := "The following is a <SYSTEM_MESSAGE> not actually sent by the user. It is provided by the system as important information to pay attention to.\n\n<SYSTEM_MESSAGE>\nThe following system message was injected by a SessionStart hook:\n" + agent.InstructionMarker + "\nWrite math as TeX.\n</SYSTEM_MESSAGE>"
	wrappedLine, _ := json.Marshal(map[string]any{
		"step_index": 1,
		"source":     "SYSTEM_SDK",
		"type":       "SYSTEM_MESSAGE",
		"status":     "DONE",
		"content":    wrappedContent,
	})
	if msgs := dec.Line(wrappedLine); len(msgs) != 0 {
		t.Fatalf("wrapped SessionStart instructions leaked into chat: %+v", msgs)
	}

	// Unwrapped SYSTEM_MESSAGE starting with marker is also hidden.
	rawLine, _ := json.Marshal(map[string]any{
		"step_index": 1,
		"source":     "SYSTEM",
		"type":       "SYSTEM_MESSAGE",
		"status":     "DONE",
		"content":    agent.InstructionMarker + "\nDirect marker.",
	})
	if msgs := dec.Line(rawLine); len(msgs) != 0 {
		t.Fatalf("raw marked instructions leaked into chat: %+v", msgs)
	}

	// Genuine Stop hook Mako continuation message MUST still render — even if
	// its prose mentions the marker string!
	makoText := "[Mako message from peer]\nPlease filter " + agent.InstructionMarker + " in logs."
	stopLine, _ := json.Marshal(map[string]any{
		"step_index": 3,
		"source":     "SYSTEM",
		"type":       "SYSTEM_MESSAGE",
		"status":     "DONE",
		"content":    "<SYSTEM_MESSAGE>\nStop hook blocked termination: " + makoText + "\n</SYSTEM_MESSAGE>",
	})
	msgs := dec.Line(stopLine)
	if len(msgs) != 1 || msgs[0].GetRole() != "user" || msgs[0].GetText() != makoText {
		t.Fatalf("Stop hook message = %+v, want user message %q", msgs, makoText)
	}

	// TurnStateScanner: Mako instruction SYSTEM_MESSAGE does not reopen a completed turn,
	// whereas a regular reactive wakeup SYSTEM_MESSAGE still does.
	const (
		user1     = `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","content":"<USER_REQUEST>\nHi\n</USER_REQUEST>"}`
		replyDone = `{"step_index":2,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","content":"Hello"}`
		wakeup    = `{"step_index":3,"source":"SYSTEM","type":"SYSTEM_MESSAGE","status":"DONE","content":"[Message] background task finished"}`
	)
	st := scanTurnState(user1, string(wrappedLine), replyDone)
	if !st.Complete {
		t.Fatalf("expected completed turn after SessionStart instructions + reply, got %+v", st)
	}
	stAfter := scanTurnState(user1, replyDone, string(wrappedLine))
	if !stAfter.Complete {
		t.Fatalf("expected Mako instruction SYSTEM_MESSAGE not to reopen turn, got %+v", stAfter)
	}
	stWakeup := scanTurnState(user1, replyDone, wakeup)
	if stWakeup.Complete {
		t.Fatalf("expected non-instruction SYSTEM_MESSAGE to still reopen turn, got %+v", stWakeup)
	}
}
