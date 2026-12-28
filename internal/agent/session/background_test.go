package session

import (
	"testing"
	"time"

	"github.com/ironpark/mako/internal/wire/protocol"
)

func publishedStatus(s *Session) protocol.AgentStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recomputeLocked(time.Now())
	return s.pub.status
}

func TestBackgroundOverOnlyOnceNothingFollows(t *testing.T) {
	t.Parallel()
	now := time.Now()
	for name, c := range map[string]struct {
		after func(s *Session)
		at    time.Duration // from now
		over  bool
		held  bool
	}{
		"nothing said":            {func(*Session) {}, time.Minute, false, true},
		"nothing said for long":   {func(*Session) {}, backgroundHold + time.Second, true, true},
		"a task runs":             {func(s *Session) { s.ReportBackground(true, 3) }, time.Minute, false, true},
		"a task runs on":          {func(s *Session) { s.ReportBackground(true, 3) }, backgroundHold + time.Second, true, true},
		"none runs":               {func(s *Session) { s.ReportBackground(false, 3) }, backgroundSettle + time.Second, true, true},
		"none runs, just now":     {func(s *Session) { s.ReportBackground(false, 3) }, time.Second, false, true},
		"none ran before the end": {func(s *Session) { s.ReportBackground(false, 1) }, time.Minute, false, true},
		"another started since": {func(s *Session) {
			s.ReportBackground(false, 3)
			s.ReportBackground(true, 4)
		}, time.Minute, false, true},
		"the next turn began": {func(s *Session) {
			s.ReportBackground(false, 3)
			s.ReportStatus(protocol.AgentWorking, 4)
		}, time.Minute, false, true},
		"the next turn ended":  {func(s *Session) { s.ReportStatus(protocol.AgentWorking, 3); s.ReportTurnEnd(4) }, time.Hour, false, false},
		"it was canceled":      {func(s *Session) { s.ReportStatus(protocol.AgentIdle, 3) }, time.Hour, false, false},
		"another conversation": {func(s *Session) { s.SetConversation("other", "") }, time.Hour, false, false},
	} {
		s := &Session{state: protocol.StateRunning}
		s.ReportStatus(protocol.AgentWorking, 1)
		if !s.ReportTurnHeld(2) || publishedStatus(s) != protocol.AgentWorking {
			t.Fatalf("%s: a turn held reads as %q", name, publishedStatus(s))
		}
		c.after(s)
		if over, held := s.backgroundOver(2, now.Add(c.at)); over != c.over || held != c.held {
			t.Errorf("%s: over %v, held %v; want %v, %v", name, over, held, c.over, c.held)
		}
	}
}

// Whatever order the reports of an agent come in, a turn's end is told once
// at most and never while it goes on; a question waits through whatever is
// said of tools; and no turn stays held, nor question open, past the end.
func FuzzTurnReports(f *testing.F) {
	f.Add([]byte{0, 1, 4, 5, 0, 2})
	f.Add([]byte{0, 6, 8, 9, 7, 2})
	f.Add([]byte{0, 1, 0, 1, 5, 3})
	f.Add([]byte{0, 6, 1, 8, 0x82, 0x80})
	f.Fuzz(func(t *testing.T, ops []byte) {
		if len(ops) > 200 {
			t.Skip()
		}
		s := &Session{state: protocol.StateRunning}
		told := map[int64]int{} // ends told of the turn at work since
		seq := int64(100)
		for _, op := range ops {
			seq += 10
			at := seq
			if op&0x80 != 0 {
				at -= 25 // served late
			}
			s.mu.Lock()
			asking := s.question.open
			s.mu.Unlock()
			switch op & 0x7f % 10 {
			case 0:
				s.ReportStatus(protocol.AgentWorking, at)
			case 1:
				s.ReportTurnHeld(at)
			case 2:
				if s.ReportTurnEnd(at) {
					// Of a turn no report told the start of, each end counts.
					if told[s.turnAt]++; s.turnAt != 0 && told[s.turnAt] > 1 {
						t.Fatal("a turn's end told twice")
					}
				}
			case 3:
				s.ReportStatus(protocol.AgentIdle, at)
			case 4:
				s.ReportBackground(true, at)
			case 5:
				s.ReportBackground(false, at)
			case 6:
				if s.ReportQuestion("q", at) && publishedStatus(s) != protocol.AgentWaiting {
					t.Fatalf("a question reads as %q", publishedStatus(s))
				}
			case 7:
				s.ReportAnswered("q")
				s.ReportToolDone(at)
			case 8:
				s.ReportToolStatus(protocol.AgentWorking, at)
				if asking && publishedStatus(s) != protocol.AgentWaiting {
					t.Fatal("a heartbeat answered the question")
				}
			case 9:
				s.ReportAnswered("other")
				s.ReportToolDone(at)
				if asking && publishedStatus(s) != protocol.AgentWaiting {
					t.Fatal("another tool answered the question")
				}
			}
			s.mu.Lock()
			held, status := s.held.seq, s.status
			s.mu.Unlock()
			if held != 0 {
				if got := publishedStatus(s); got == protocol.AgentDone || got == protocol.AgentIdle {
					t.Fatalf("a turn held reads as %q", got)
				}
				if over, _ := s.backgroundOver(held, time.Now().Add(2*backgroundHold)); !over && !protocol.AtWork(status) && status != protocol.AgentWaiting {
					t.Fatal("a turn held may never end")
				}
			}
		}
		s.ReportTurnEnd(seq + 100)
		if got := publishedStatus(s); got != protocol.AgentDone || s.held.seq != 0 || s.question.open {
			t.Fatalf("after the last end: %q, held %d, question %v", got, s.held.seq, s.question.open)
		}
	})
}
