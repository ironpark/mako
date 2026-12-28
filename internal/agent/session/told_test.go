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
	t.Parallel()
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
			for i := range tt.log.Heard {
				tt.log.Heard[i].Text = transcript.Fold(tt.log.Heard[i].Text)
			}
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
	t.Parallel()
	now := time.Now()
	for _, told := range [][]string{{"", "a"}, {"a", ""}} {
		s := &Session{state: protocol.StateRunning}
		s.ReportTold(told[0], now)
		s.pub.status = protocol.AgentWorking
		s.ReportTold(told[1], now.Add(50*time.Millisecond))
		if len(s.given) != 1 || s.given[0].text != "a" || s.given[0].amid {
			t.Errorf("told %q: %+v", told, s.given)
		}
	}
}

// Of two messages given to an agent at rest one after the other, the turn
// begins with one, and the other waits in the agent's queue: its word on the
// first says nothing of that.
func TestToldTwiceBeforeATurnBegan(t *testing.T) {
	t.Parallel()
	now := time.Now()
	s := &Session{state: protocol.StateRunning}
	s.Tell("a")
	s.Tell("b")
	s.ReportTold("a", now.Add(200*time.Millisecond)) // as its hook says
	s.pub.status = protocol.AgentWorking
	s.settleToldLocked([]transcript.Prompt{{Text: "a", At: now}}, now.Add(time.Second))
	if lacks, _ := s.Unlogged(); !lacks {
		t.Fatal("the second is forgotten")
	}
	s.settleToldLocked([]transcript.Prompt{{Text: "a", At: now}, {Text: "b", At: now.Add(2 * time.Second)}}, now.Add(time.Second))
	if lacks, _ := s.Unlogged(); lacks {
		t.Fatalf("both are logged, but not %+v", s.given)
	}
}

// What the user says to an agent that asks amid its turn does not take from the
// queue what waits there for the turn to end.
func TestToldWhileItAsks(t *testing.T) {
	t.Parallel()
	now := time.Now()
	s := &Session{state: protocol.StateRunning}
	s.pub.status, s.pub.inTurn = protocol.AgentWorking, true
	s.Tell("queued")
	s.pub.status = protocol.AgentWaiting
	s.Tell("yes")
	s.pub.status = protocol.AgentWorking
	s.settleToldLocked(nil, now.Add(30*time.Second))
	if len(s.given) != 1 || s.given[0].text != "queued" {
		t.Fatalf("remembers %+v", s.given)
	}
}

// A record of the log is one message: the next one waits in the agent's queue
// though the log has the same text, or part of it, from the one before.
func TestOneRecordSettlesOneMessage(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct{ first, second string }{
		{"run tests", "run tests and commit"},
		{"continue", "continue"},
		{"run the tests", "tests"},
	} {
		for by, tell := range map[string]func(s *Session, at time.Time){
			"sent": func(s *Session, _ time.Time) { s.Tell(tt.second) },
			"typed in the terminal": func(s *Session, at time.Time) {
				s.queueLocked([]transcript.Prompt{{Text: tt.second, At: at}})
			},
		} {
			for read, early := range map[string]bool{"read before": true, "read after": false} {
				t.Run(tt.second+" "+by+" "+read, func(t *testing.T) {
					now := time.Now()
					s := &Session{state: protocol.StateRunning}
					s.Tell(tt.first)
					s.ReportTold(tt.first, now) // as its hook says
					s.pub.status, s.pub.inTurn = protocol.AgentWorking, true
					heard := []transcript.Prompt{{Text: tt.first, At: now.Add(100 * time.Millisecond)}}
					if early {
						s.settleToldLocked(heard, time.Time{})
					}
					tell(s, now.Add(time.Second))
					for range 2 { // however often the log is read
						s.settleToldLocked(heard, now.Add(1500*time.Millisecond))
						if lacks, _ := s.Unlogged(); !lacks {
							t.Fatal("the second counts as logged")
						}
					}
					s.ReportTold(tt.second, now.Add(2*time.Second)) // as it takes it
					s.settleToldLocked(append(heard, transcript.Prompt{Text: tt.second, At: now.Add(3 * time.Second)}), now)
					if lacks, _ := s.Unlogged(); lacks {
						t.Fatalf("both are logged, but not %+v", s.given[0])
					}
				})
			}
		}
	}
}

// A message that was not sent after all is none the agent has yet to write down,
// and those before it are as they were.
func TestUnsentIsNotTold(t *testing.T) {
	t.Parallel()
	s := &Session{state: protocol.StateRunning}
	s.Tell("a")()
	if lacks, _ := s.Unlogged(); lacks {
		t.Fatal("remembers what was not sent")
	}
	s.given = []*given{{text: "before", at: time.Now().Add(-time.Minute)}}
	s.Tell("a")()
	if len(s.given) != 1 || s.given[0].text != "before" {
		t.Fatalf("remembers %d", len(s.given))
	}
}

// The agent's own turn is over when it ends that, though its subagents go on.
func TestTurnIsTheAgentsOwn(t *testing.T) {
	t.Parallel()
	s := &Session{state: protocol.StateRunning, conversationID: "c"}
	base := time.Now().UnixNano()
	s.ReportStatus(protocol.AgentWorking, base)
	first := s.Turn()
	s.ReportStatus(protocol.AgentWaiting, base+1)
	if first == 0 || s.Turn() != first {
		t.Fatalf("turn %d, waiting for the user %d", first, s.Turn())
	}
	s.ReportStatus(protocol.AgentWorking, base+2)
	s.ReportSubagent("c", "a", true, base+3)
	s.ReportStatus(protocol.AgentDone, base+4)
	if s.Turn() != 0 || s.Info().GetTurn() != 0 || s.Info().GetStatus() != protocol.AgentWorking {
		t.Fatalf("on turn %d, %s", s.Turn(), s.Info().GetStatus())
	}
	s.ReportStatus(protocol.AgentWorking, base+5)
	if next := s.Turn(); next == 0 || next == first {
		t.Fatalf("the next is turn %d, after %d", next, first)
	}
}
