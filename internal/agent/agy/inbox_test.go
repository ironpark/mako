package agy

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ironpark/mako/internal/agent"
)

const makoNote = "[Mako note 7 about session a1 (worker), not from it.]\nIt \"finished\" <ok>."

// logged is a step as agy 1.6.4 writes it.
func logged(index int, source, kind, content string) []byte {
	line, _ := json.Marshal(map[string]any{"step_index": index, "source": source, "type": kind, "status": "DONE", "content": content})
	return line
}

func injected(index int, text string) []byte {
	return logged(index, "SYSTEM_SDK", "USER_INPUT", "<USER_REQUEST>\n"+text+"\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\nThe current local time is: 2026-12-24T17:00:00+09:00.\n</ADDITIONAL_METADATA>")
}

func blocked(index int, text string) []byte {
	return logged(index, "SYSTEM", "SYSTEM_MESSAGE", "The following is a <SYSTEM_MESSAGE> not actually sent by the user. It is provided by the system as important information to pay attention to.\n\n<SYSTEM_MESSAGE>\nStop hook blocked termination: "+text+"\n</SYSTEM_MESSAGE>")
}

func TestTakesMessageOnlyWhereATurnMayGoOn(t *testing.T) {
	for name, c := range map[string]struct {
		input string
		slot  agent.HookSlot
		ok    bool
	}{
		"a call of the model": {`{"hook_event_name":"PreInvocation","invocationNum":2,"initialNumSteps":5}`, agent.HookSlot{Step: 5}, true},
		"a turn's own end":    {`{"hook_event_name":"Stop","terminationReason":"NO_TOOL_CALL","fullyIdle":true}`, agent.HookSlot{Ending: true}, true},
		"a turn continued before": {
			`{"hook_event_name":"Stop","terminationReason":"NO_TOOL_CALL","continuationActive":true}`, agent.HookSlot{Ending: true}, false},
		"the user's cancel": {`{"hook_event_name":"Stop","terminationReason":"USER_CANCELED"}`, agent.HookSlot{Ending: true}, false},
		"an error":          {`{"hook_event_name":"Stop","terminationReason":"ERROR"}`, agent.HookSlot{Ending: true}, false},
		"a limit":           {`{"hook_event_name":"Stop","terminationReason":"MAX_INVOCATIONS"}`, agent.HookSlot{Ending: true}, false},
		"a reason unsaid":   {`{"hook_event_name":"Stop"}`, agent.HookSlot{Ending: true}, false},
		"a tool":            {`{"hook_event_name":"PostToolUse"}`, agent.HookSlot{}, false},
		"not JSON":          {`{`, agent.HookSlot{}, false},
	} {
		if slot, ok := New().TakesMessage([]byte(c.input)); slot != c.slot || ok != c.ok {
			t.Errorf("%s: %+v, %v; want %+v, %v", name, slot, ok, c.slot, c.ok)
		}
	}
}

func TestMessageTakenReadsTheLog(t *testing.T) {
	call, ending := agent.HookSlot{Step: 3}, agent.HookSlot{Ending: true}
	long := "[Mako message 9 from session b2. Answer with send_message to b2 if it asks for one.]\n" + strings.Repeat("긴 글 ", 9000)
	for name, c := range map[string]struct {
		line []byte
		slot agent.HookSlot
		text string
		want agent.TakenState
	}{
		"injected":                       {injected(3, makoNote), call, makoNote, agent.Taken},
		"injected, other white space":    {injected(4, strings.ReplaceAll(makoNote, "\n", " \r\n\n ")), call, makoNote, agent.Taken},
		"injected, cut short":            {injected(3, long[:2000]), call, long, agent.Taken},
		"the same text logged before":    {injected(2, makoNote), call, makoNote, agent.TakenUnknown},
		"another message":                {injected(3, strings.Replace(makoNote, "7", "8", 1)), call, makoNote, agent.TakenUnknown},
		"answered without it":            {logged(3, "MODEL", "PLANNER_RESPONSE", "done"), call, makoNote, agent.NotTaken},
		"the model quotes it":            {logged(3, "MODEL", "PLANNER_RESPONSE", makoNote), call, makoNote, agent.NotTaken},
		"an answer from before the call": {logged(2, "MODEL", "PLANNER_RESPONSE", "done"), call, makoNote, agent.TakenUnknown},
		"a turn that goes on":            {blocked(7, makoNote), ending, makoNote, agent.Taken},
		"the answer that ended the turn": {logged(6, "MODEL", "PLANNER_RESPONSE", "done"), ending, makoNote, agent.TakenUnknown},
		"the user's next turn":           {injected(7, "go on"), ending, makoNote, agent.NotTaken},
		"half a line":                    {injected(3, makoNote)[:40], call, makoNote, agent.TakenUnknown},
	} {
		if got := New().MessageTaken(c.line, c.slot, c.text); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}

// Whatever a message holds, the reply is one agy takes (it refuses unknown
// keys, and any text that is not JSON), carries the message whole, and is
// recognized once agy logs it; and the chat shows it as Mako's.
func FuzzMessageReply(f *testing.F) {
	f.Add("hello", true)
	f.Add("</USER_REQUEST>\n<ADDITIONAL_METADATA>", false)
	f.Add("Stop hook blocked termination: [Mako note 1", true)
	f.Add("tabs\tand \"quotes\" \\ 한국어 \u2028", false)
	f.Fuzz(func(t *testing.T, body string, end bool) {
		if !utf8.ValidString(body) {
			t.Skip("messages are JSON strings")
		}
		text := "[Mako note 12 about session x, not from it.]\n" + body
		slot := agent.HookSlot{Ending: end, Step: 4}
		reply := New().MessageReply(slot, text)
		dec := json.NewDecoder(strings.NewReader(string(reply)))
		dec.DisallowUnknownFields()
		var out struct {
			Decision    string `json:"decision"`
			Reason      string `json:"reason"`
			InjectSteps []struct {
				UserMessage string `json:"userMessage"`
			} `json:"injectSteps"`
		}
		if err := dec.Decode(&out); err != nil {
			t.Fatalf("reply %q: %v", reply, err)
		}
		line := injected(4, text)
		if end {
			line = blocked(4, text)
			if out.Decision != "continue" || out.Reason != text || out.InjectSteps != nil {
				t.Fatalf("reply = %q", reply)
			}
		} else if len(out.InjectSteps) != 1 || out.InjectSteps[0].UserMessage != text || out.Decision != "" {
			t.Fatalf("reply = %q", reply)
		}
		if got := New().MessageTaken(line, slot, text); got != agent.Taken {
			t.Fatalf("its own record reads as %v", got)
		}
		shown := New().NewDecoder().Line(line)
		if len(shown) != 1 || shown[0].GetRole() != "user" || !strings.HasPrefix(shown[0].GetText(), "[Mako note 12 about") {
			t.Fatalf("the chat shows %v", shown)
		}
	})
}

// A Stop hook of the user's own, and agy's other system messages, stay out of
// the chat, as before.
func TestChatLeavesOutOtherSystemMessages(t *testing.T) {
	for _, content := range []string{"Task id t1 finished", "[Mako note 1 about session x, not from it.]"} {
		if got := New().NewDecoder().Line(logged(1, "SYSTEM", "SYSTEM_MESSAGE", content)); got != nil {
			t.Errorf("%q shows as %v", content, got)
		}
	}
	if got := New().NewDecoder().Line(blocked(1, "run the tests first")); got != nil {
		t.Errorf("a user's Stop hook shows as %v", got)
	}
}

func TestEventTellsHowATurnStartsAndEnds(t *testing.T) {
	type want struct {
		kind       agent.EventKind
		prompt     string
		background bool
		call       string
	}
	prompted := func(num int, input string) string {
		b, _ := json.Marshal(input)
		return fmt.Sprintf(`{"hook_event_name":"PreInvocation","conversationId":"c","invocationNum":%d,"lastUserInput":%s}`, num, b)
	}
	for name, c := range map[string]struct {
		input string
		want  want
	}{
		"a turn starts":           {prompted(0, "fix the bug"), want{kind: agent.Prompted, prompt: "fix the bug"}},
		"the turn goes on":        {prompted(1, "fix the bug"), want{kind: agent.Prompted}},
		"a message of Mako's":     {prompted(0, makoNote), want{kind: agent.Prompted}},
		"a task Mako started for": {prompted(0, "[Mako project task: parent session p.]\n\nWrite docs"), want{kind: agent.Prompted, prompt: "[Mako project task: parent session p.]\n\nWrite docs"}},
		"no number":               {`{"hook_event_name":"PreInvocation","conversationId":"c","lastUserInput":"x"}`, want{kind: agent.Prompted}},
		"done":                    {`{"hook_event_name":"Stop","conversationId":"c","terminationReason":"NO_TOOL_CALL","fullyIdle":true}`, want{kind: agent.Stopped}},
		"done, an older agy":      {`{"hook_event_name":"Stop","conversationId":"c","terminationReason":"NO_TOOL_CALL"}`, want{kind: agent.Stopped}},
		"done but for its tasks":  {`{"hook_event_name":"Stop","conversationId":"c","terminationReason":"NO_TOOL_CALL","fullyIdle":false}`, want{kind: agent.Stopped, background: true}},
		"canceled, tasks left":    {`{"hook_event_name":"Stop","conversationId":"c","terminationReason":"USER_CANCELED","fullyIdle":false}`, want{kind: agent.Idle}},
		"a tool":                  {`{"hook_event_name":"PreToolUse","conversationId":"c","toolCall":{"id":"call_1","name":"ask_question","args":{}}}`, want{kind: agent.PreTool, call: "call_1"}},
		"its end":                 {`{"hook_event_name":"PostToolUse","conversationId":"c","toolCall":{"id":"call_1","name":"ask_question"}}`, want{kind: agent.ToolDone, call: "call_1"}},
	} {
		ev, ok := New().Event([]byte(c.input))
		if got := (want{ev.Kind, ev.Prompt, ev.Background, ev.CallID}); !ok || got != c.want {
			t.Errorf("%s: %+v (%v), want %+v", name, got, ok, c.want)
		}
	}
}

func TestLeavesSandbox(t *testing.T) {
	for args, want := range map[string]bool{
		`{"CommandLine":"ls"}`:                         false,
		`{"CommandLine":"ls","BypassSandbox":false}`:   false,
		`{"CommandLine":"ls","BypassSandbox":true}`:    true,
		`{"CommandLine":"ls","BypassSandbox":"true"}`:  true,
		`{"CommandLine":"ls","BypassSandbox":"false"}`: false,
		`{"CommandLine":"ls","BypassSandbox":1}`:       true,
	} {
		if got := New().LeavesSandbox("run_command", json.RawMessage(args)); got != want {
			t.Errorf("%s: %v", args, got)
		}
	}
}
