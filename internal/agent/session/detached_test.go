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
	firstAsk, _ := s.HoldDetachedApproval(&protocol.Approval{Id: "first"})
	secondAsk, _ := s.HoldDetachedApproval(&protocol.Approval{Id: "second"})
	first, second := firstAsk.Done, secondAsk.Done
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

// An agent that waits on the user in its terminal is not taken to be beside its
// work: the question there is what the user is asked.
func TestAQuestionInTheTerminalComesBeforeACard(t *testing.T) {
	t.Parallel()
	s := &Session{state: protocol.StateRunning}
	s.ReportStatus(protocol.AgentWorking, 10)
	if !s.ReportQuestion("call", 20) {
		t.Fatal("the question was refused")
	}
	held, err := s.HoldDetachedApproval(&protocol.Approval{Id: "card"})
	if err != nil {
		t.Fatal(err)
	}
	if info := s.Info(); info.GetApproval() != nil || info.GetStatus() != protocol.AgentWaiting || closed(held.Shown) {
		t.Fatalf("the card stands before the question: %v", info)
	}
	s.ReportAnswered("call")
	s.ReportToolDone(30)
	if got := s.Info().GetApproval().GetId(); got != "card" || !closed(held.Shown) {
		t.Fatalf("the question answered, the user is asked %q", got)
	}
	// So with any other wait, as a screen or a hook tells it.
	s.ReportStatus(protocol.AgentWaiting, 40)
	if s.Info().GetApproval() != nil {
		t.Fatal("the card stands before what the agent waits on")
	}
}

// A listener hears of each card as the user is asked it, with the session
// showing that card, and once.
func TestACardIsAnnouncedAsItIsShown(t *testing.T) {
	t.Parallel()
	var heard []string
	s := &Session{state: protocol.StateRunning}
	s.spec.OnLifecycleEvent = func(ev LifecycleEvent) {
		if ev.Kind != LifecycleApprovalRequested {
			return
		}
		if got := ev.Session.GetApproval().GetId(); got != ev.ApprovalID {
			t.Errorf("told of %s while the session shows %q", ev.ApprovalID, got)
		}
		heard = append(heard, ev.ApprovalID)
	}
	seq, _, _ := s.HoldApproval(&protocol.Approval{Id: "tool"})
	for _, id := range []string{"first", "second"} {
		if _, err := s.HoldDetachedApproval(&protocol.Approval{Id: id}); err != nil {
			t.Fatal(err)
		}
	}
	s.FinishApproval(seq, "tool", protocol.AgentWorking)
	seq, _, _ = s.HoldApproval(&protocol.Approval{Id: "again"})
	s.FinishApproval(seq, "again", protocol.AgentWorking)
	s.ClearDetachedApproval("first")
	if want := []string{"tool", "first", "again", "second"}; !slices.Equal(heard, want) {
		t.Errorf("told of %q, want %q", heard, want)
	}
}

// FuzzDetachedApprovals holds the session to a list of cards and the agent's
// own approval over it: none is lost, shown out of turn, or left open.
func FuzzDetachedApprovals(f *testing.F) {
	f.Add([]byte{0, 0, 2, 3, 1, 1})
	f.Add([]byte{2, 0, 2, 3, 5, 0, 1, 4})
	f.Add(make([]byte, maxDetachedAsks+2))
	f.Fuzz(func(t *testing.T, ops []byte) {
		s := &Session{state: protocol.StateRunning}
		type card struct {
			id          string
			shown, done <-chan struct{}
		}
		var cards, gone []card
		own, next, seq := "", 0, int64(1)
		shown := map[string]bool{}
		id := func() string { next++; return string(rune('a'+next%26)) + time.Duration(next).String() }
		for _, op := range ops[:min(len(ops), 64)] {
			switch op % 6 {
			case 0:
				c := card{id: id()}
				held, err := s.HoldDetachedApproval(&protocol.Approval{Id: c.id})
				if (err != nil) != (len(cards) == maxDetachedAsks) {
					t.Fatalf("with %d cards: %v", len(cards), err)
				}
				if err != nil {
					break
				}
				c.shown, c.done = held.Shown, held.Done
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
			shown[want] = true
			for _, c := range cards {
				if closed(c.shown) != shown[c.id] {
					t.Fatalf("after %v card %s is told shown %v, want %v", ops, c.id, closed(c.shown), shown[c.id])
				}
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
