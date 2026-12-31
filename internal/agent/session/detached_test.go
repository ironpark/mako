package session

import (
	"slices"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/wire/protocol"
)

func closed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// What the agent waits on is shown before a card it does not wait on, which
// comes back once that is answered, as do several in turn.
func TestDetachedApprovalsWaitTheirTurn(t *testing.T) {
	t.Parallel()
	s := &Session{state: protocol.StateRunning}
	s.ReportStatus(protocol.AgentWorking, 10)
	first, _ := s.HoldDetachedApproval(&protocol.Approval{Id: "first"})
	second, _ := s.HoldDetachedApproval(&protocol.Approval{Id: "second"})
	shows := func(want string) {
		t.Helper()
		if got := s.Info().GetApproval().GetId(); got != want {
			t.Fatalf("the user is asked %q, want %q", got, want)
		}
	}
	shows("first")
	s.ReportStatus(protocol.AgentWaiting, 20)
	if _, ok := s.BeginApproval(20, &protocol.Approval{Id: "tool"}); !ok {
		t.Fatal("the agent's own request was refused")
	}
	shows("tool")
	asked := pubOf(s).attention
	s.ReportStatus(protocol.AgentWorking, 30)
	shows("first")
	if pubOf(s).attention <= asked {
		t.Error("the card asked for no attention as it came back")
	}
	// One that waits its turn waits for no detached card.
	seq, _, ok, busy := s.HoldFreeApproval(&protocol.Approval{Id: "secret"})
	if !ok || busy {
		t.Fatalf("held = %v, busy = %v beside a detached card", ok, busy)
	}
	shows("secret")
	s.FinishApproval(seq, "secret", protocol.AgentWorking)
	if closed(first) || closed(second) {
		t.Fatal("a card was withdrawn, not only covered")
	}
	s.ClearDetachedApproval("first")
	shows("second")
	if !closed(first) || closed(second) {
		t.Fatal("clearing the first card withdrew the wrong one")
	}
}

// FuzzDetachedApprovals holds the session to a list of cards and the agent's
// own approval over it: none is lost, shown out of turn, or left open.
func FuzzDetachedApprovals(f *testing.F) {
	f.Add([]byte{0, 0, 2, 3, 1, 1})
	f.Add([]byte{2, 0, 2, 3, 5, 0, 1, 4})
	f.Fuzz(func(t *testing.T, ops []byte) {
		s := &Session{state: protocol.StateRunning}
		type card struct {
			id   string
			done <-chan struct{}
		}
		var cards, gone []card
		own, next, seq := "", 0, int64(1)
		id := func() string { next++; return string(rune('a'+next%26)) + time.Duration(next).String() }
		for _, op := range ops[:min(len(ops), 64)] {
			switch op % 6 {
			case 0:
				c := card{id: id()}
				c.done, _ = s.HoldDetachedApproval(&protocol.Approval{Id: c.id})
				cards = append(cards, c)
			case 1:
				if len(cards) > 0 {
					i := int(op/6) % len(cards)
					s.ClearDetachedApproval(cards[i].id)
					gone = append(gone, cards[i])
					cards = slices.Delete(cards, i, i+1)
				}
			case 2:
				own = id()
				if seq, _, _ = s.HoldApproval(&protocol.Approval{Id: own}); seq == 0 {
					t.Fatal("the agent's own approval was refused")
				}
			case 3:
				s.FinishApproval(seq, own, protocol.AgentWorking)
				own = ""
			case 4:
				s.SetStatus(protocol.AgentIdle)
				own = ""
			case 5:
				s.ClearDetachedApproval("unknown")
			}
			want := own
			if want == "" && len(cards) > 0 {
				want = cards[0].id
			}
			if got := s.Info().GetApproval().GetId(); got != want {
				t.Fatalf("after %v the user is asked %q, want %q", ops, got, want)
			}
			if (statusOf(s) == protocol.AgentWaiting) != (own != "") {
				t.Fatalf("status %q with %q held", statusOf(s), own)
			}
			for _, c := range cards {
				if closed(c.done) {
					t.Fatalf("card %s withdrawn while it waits", c.id)
				}
			}
			for _, c := range gone {
				if !closed(c.done) {
					t.Fatalf("card %s cleared, but not told", c.id)
				}
			}
		}
		s.mu.Lock()
		s.state = protocol.StateExited
		s.clearApprovalsLocked()
		s.mu.Unlock()
		for _, c := range cards {
			if !closed(c.done) {
				t.Fatalf("card %s outlived the session", c.id)
			}
		}
	})
}
