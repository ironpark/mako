package session

import (
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/transcript"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// What an agent was told is unlogged until its log has it: not another message,
// nor one from before, nor its own word on what it was at already.
func TestUnlogged(t *testing.T) {
	now := time.Now()
	heard := func(text string, after time.Duration) transcript.ActivityState {
		return transcript.ActivityState{Heard: []transcript.Prompt{{Text: text, At: now.Add(after)}}}
	}
	for name, tt := range map[string]struct {
		amid bool
		text string
		log  transcript.ActivityState
		want bool
	}{
		"nothing":                  {text: "a", want: true},
		"itself":                   {text: "a\n b", log: heard("a b", 0)},
		"itself, stamped before":   {text: "a", log: heard("a", -time.Second)},
		"the same, long before":    {text: "a", log: heard("a", -time.Minute), want: true},
		"another":                  {text: "a", log: heard("x", 0), want: true},
		"itself with more":         {text: "a", log: heard("a\n[image]", 0)},
		"any, for one unknown":     {log: heard("x", 0)},
		"one before, for that":     {log: heard("x", -time.Second), want: true},
		"the agent's word":         {text: "a", log: transcript.ActivityState{Acted: now.Add(time.Second)}},
		"its word before":          {text: "a", log: transcript.ActivityState{Acted: now.Add(-time.Second)}, want: true},
		"its word on another turn": {amid: true, text: "a", log: transcript.ActivityState{Acted: now.Add(time.Second)}, want: true},
	} {
		t.Run(name, func(t *testing.T) {
			s := &Session{state: protocol.StateRunning, conversationID: "c"}
			if tt.amid {
				s.pub.status = protocol.AgentWorking
			}
			s.ReportTold(tt.text, now)
			s.settleToldLocked(tt.log.Heard, tt.log.Acted)
			if got, _ := s.Unlogged(); got != tt.want {
				t.Fatalf("unlogged %v, want %v", got, tt.want)
			}
		})
	}
}

// Codex says that a turn began, and its hook, before or after, with what: that
// is one message.
func TestToldOfOneMessageTwice(t *testing.T) {
	now := time.Now()
	for _, told := range [][]string{{"", "a"}, {"a", ""}, {"a", "a"}} {
		s := &Session{state: protocol.StateRunning}
		s.ReportTold(told[0], now)
		s.pub.status = protocol.AgentWorking
		s.ReportTold(told[1], now.Add(50*time.Millisecond))
		if len(s.given) != 1 || s.given[0].text != "a" || s.given[0].amid {
			t.Errorf("told %q: %+v", told, s.given)
		}
	}
}
