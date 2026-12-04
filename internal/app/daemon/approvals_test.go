package daemon

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// startPendingHook runs inside a synctest bubble so reaching the first wait
// also guarantees the card and its one-second ticker have been installed.
func startPendingHook(t *testing.T, a *approvals, ctx context.Context, s *session.Session, ev agent.Event) (<-chan hookReply, string) {
	t.Helper()
	const seq = 1
	if !s.ReportStatus(protocol.AgentWaiting, seq) {
		t.Fatal("session rejected approval status")
	}
	out := make(chan hookReply, 1)
	go func() { out <- a.ask(ctx, s, "claude", ev, seq) }()
	synctest.Wait()
	card := s.Info().GetApproval()
	if card.GetId() == "" {
		t.Fatal("approval card missing")
	}
	if id, ok := a.sessionOf(card.GetId()); !ok || id != s.ID() {
		t.Fatalf("pending session = %q, %t", id, ok)
	}
	return out, card.GetId()
}

func TestApprovalHookContinuity(t *testing.T) {
	for _, end := range []string{"cancel", "detach", "exit", "close"} {
		t.Run(end, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, err := session.StartHeadless(session.Spec{ID: "test"})
				if err != nil {
					t.Fatal(err)
				}
				defer s.Close()
				var a approvals
				defer a.holdSession(s.ID(), 0)()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				out, id := startPendingHook(t, &a, ctx, s, agent.Event{Tool: "Bash"})
				switch end {
				case "cancel":
					cancel()
				case "detach":
					err = s.Detach()
				case "exit":
					s.ExitHeadless(0)
				case "close":
					err = s.Close()
				}
				if err != nil {
					t.Fatal(err)
				}
				want := hookReply{Retry: end == "cancel" || end == "detach"}
				if got := <-out; !reflect.DeepEqual(got, want) {
					t.Fatalf("reply = %+v, want %+v", got, want)
				}
				if _, ok := a.sessionOf(id); ok || s.Info().GetApproval() != nil {
					t.Fatal("withdrawn approval still pending")
				}
			})
		})
	}
}

func TestApprovalBootWatchGrace(t *testing.T) {
	for _, ev := range []agent.Event{
		{Tool: "Bash", Input: json.RawMessage(`{"command":"pwd"}`)},
		{Tool: "AskUserQuestion", Input: json.RawMessage(`{"questions":[{"question":"Which color?","options":[{"label":"Blue"},{"label":"Green"}]}]}`)},
	} {
		for _, reconnect := range []string{"subscribe", "expire"} {
			t.Run(ev.Tool+"/"+reconnect, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					s, err := session.StartHeadless(session.Spec{ID: "test"})
					if err != nil {
						t.Fatal(err)
					}
					defer s.Close()
					var a approvals
					if ev.Tool == "AskUserQuestion" {
						// This subscriber can show tool approvals but cannot answer questions.
						defer a.holdSessionExternal(s.ID(), 0)()
					}
					a.setBootWatchGrace(time.Now().Add(10 * time.Second))
					out, id := startPendingHook(t, &a, t.Context(), s, ev)
					time.Sleep(9 * time.Second)
					synctest.Wait()
					if got := s.Info().GetApproval().GetId(); got != id {
						t.Fatalf("card at 9s = %q, want %q", got, id)
					}
					if reconnect == "subscribe" {
						defer a.holdSession(s.ID(), 0)()
					}
					time.Sleep(2 * time.Second)
					synctest.Wait()
					if reconnect == "subscribe" {
						card := s.Info().GetApproval()
						if card.GetId() != id || (len(card.GetQuestions()) > 0) != (ev.Tool == "AskUserQuestion") {
							t.Fatalf("reconnected subscriber saw card %v", card)
						}
						err := a.answer(s.ID(), &protocol.AnswerApproval{ApprovalId: id, Decision: protocol.DecisionAllow, Answers: []*protocol.QuestionAnswer{{Picked: []int32{0}}}})
						if err != nil {
							t.Fatal(err)
						}
						if got := <-out; got.Decision != protocol.DecisionAllow {
							t.Fatalf("answered hook = %+v", got)
						}
					} else if got := <-out; !reflect.DeepEqual(got, hookReply{}) {
						t.Fatalf("unwatched hook after grace = %+v", got)
					}
					if _, ok := a.sessionOf(id); ok || s.Info().GetApproval() != nil {
						t.Fatal("completed approval still pending")
					}
				})
			})
		}
	}
}
