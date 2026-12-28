package daemon

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// stopForMove asks for the turn of s to be stopped as Move now does.
func stopForMove(t *testing.T, d *Daemon, s *session.Session) error {
	t.Helper()
	return d.sendRequestToSession(t.Context(), s, &protocol.Send{SessionId: s.ID(), Keys: []byte("\x1b"), IfLogged: true})
}

func moveTo(t *testing.T, d *Daemon, s *session.Session, note string) error {
	t.Helper()
	_, err := d.switchSessionAgent(t.Context(), &protocol.SwitchSessionAgent{SessionId: s.ID(), Agent: s.Agent(), Project: t.TempDir(), Note: note})
	return err
}

func stillThere(t *testing.T, d *Daemon, s *session.Session) {
	t.Helper()
	if live, _ := d.sessions.get(s.ID()); live != s || s.Info().GetState() != protocol.StateRunning {
		t.Fatal("its agent was stopped")
	}
}

// logged appends a record of role saying text to the log of a Claude Code.
func logged(t *testing.T, s *session.Session, role, text string) {
	t.Helper()
	line, _ := json.Marshal(map[string]any{
		"type": role, "uuid": conversationUUID(), "sessionId": s.Info().GetConversationId(), "cwd": s.Info().GetProject(),
		"timestamp": time.Now(), "message": map[string]any{"role": role, "content": []map[string]any{{"type": "text", "text": text}}},
	})
	f, err := os.OpenFile(s.TranscriptPath(), os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.Write(append(line, '\n'))
	if err := errors.Join(err, f.Close()); err != nil {
		t.Fatal(err)
	}
}

// toldClaude is a session on a turn after its first, which its log has, begun
// ago with text, which that has not.
func toldClaude(t *testing.T, text string, ago time.Duration) (*Daemon, *session.Session) {
	t.Helper()
	d, s, conv, path := slowLog(t)
	at := func(before time.Duration) int64 { return time.Now().Add(-ago - before).UnixNano() }
	s.ReportPrompt(false, at(3*time.Second))
	s.ReportTurnEnd(at(2 * time.Second))
	writeTurn(t, path, conv, s.Info().GetProject())
	d.findConversation(t.Context(), s)
	if s.TranscriptPath() != path || s.Info().GetUnlogged() {
		t.Fatalf("bound to %q, unlogged %v", s.TranscriptPath(), s.Info().GetUnlogged())
	}
	s.ReportTold(text, time.Now().Add(-ago))
	s.ReportPrompt(false, at(0))
	return d, s
}

// On any turn the agent is not stopped for a move, nor moved, before its log has
// what it was told, whoever told it, however late it writes that.
func TestMoveNowWaitsForTheLogOfClaude(t *testing.T) {
	d, s, conv, path := slowLog(t)
	turn(s)
	writeTurn(t, path, conv, s.Info().GetProject())
	d.findConversation(t.Context(), s)
	input, _ := json.Marshal(map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": conv, "transcript_path": path, "prompt": "do\nthis"})
	_, _ = sendServeHookPipe(t, d, hookMessage{Token: d.hookToken(s.ID()), Session: s.ID(), Agent: "claude", Seq: time.Now().UnixNano(), Input: input}) // which has no answer
	waitFor(t, "the turn", func() bool { return s.Info().GetStatus() == protocol.AgentWorking })
	if err := stopForMove(t, d, s); !protocol.HasCode(err, protocol.CodeBusy) || !s.Info().GetUnlogged() {
		t.Fatalf("stopped before its log had the message: %v", err)
	}
	// Told something else while at that, it has that in its queue.
	s.ReportTold("and that", time.Now())
	logged(t, s, "user", "do this")
	logged(t, s, "assistant", "I am at it.")
	if err := stopForMove(t, d, s); !protocol.HasCode(err, protocol.CodeBusy) {
		t.Fatalf("stopped with a message in its queue: %v", err)
	}
	// Stopped all the same, as by a window that does not ask.
	s.ReportStatus(protocol.AgentIdle, time.Now().UnixNano())
	for _, note := range []string{"", "carry on"} {
		if err := moveTo(t, d, s, note); !protocol.HasCode(err, protocol.CodeBusy) {
			t.Fatalf("moved without its message: %v", err)
		}
		stillThere(t, d, s)
	}
	logged(t, s, "user", "and that")
	if err := stopForMove(t, d, s); err != nil || s.Info().GetUnlogged() {
		t.Fatalf("not stopped with all in its log: %v", err)
	}
	if err := moveTo(t, d, s, "carry on"); err != nil {
		t.Fatal(err)
	}
}

// A message Claude Code never writes down, as that of a command, does not hold
// it for good: it went on without, or rested without.
func TestMoveClaudeThatNeverLogsAMessage(t *testing.T) {
	t.Run("went on", func(t *testing.T) {
		d, s := toldClaude(t, "/command", time.Second)
		if err := stopForMove(t, d, s); !protocol.HasCode(err, protocol.CodeBusy) {
			t.Fatalf("stopped: %v", err)
		}
		logged(t, s, "assistant", "Done as commanded.")
		if err := stopForMove(t, d, s); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("rested", func(t *testing.T) {
		d, s := toldClaude(t, "/command", time.Second)
		s.ReportStatus(protocol.AgentIdle, time.Now().UnixNano())
		waitForWithin(t, 15*time.Second, "a rest", func() bool { _, lost := s.Unlogged(); return lost })
		// Stopped for the move it may have lost the message by that.
		if err := moveTo(t, d, s, "carry on"); !errors.Is(err, errTaskUnfound) {
			t.Fatalf("moved with a note: %v", err)
		}
		stillThere(t, d, s)
		if err := moveTo(t, d, s, ""); err != nil {
			t.Fatal(err)
		}
	})
}

func TestMoveNowWaitsForTheLogOfCodex(t *testing.T) {
	for _, text := range []string{"long, written late", "long, unwritten"} {
		t.Run(text, func(t *testing.T) {
			d, s, _, state := openQueueCodex(t)
			b := d.codexBridge(s.ID())
			send := func(text string) {
				t.Helper()
				if err := b.DeliverMessage(t.Context(), text); err != nil {
					t.Fatal(err)
				}
				waitFor(t, "the turn", func() bool { on, _ := b.ActiveTurn(); return on && s.Info().GetStatus() == protocol.AgentWorking })
			}
			send("the first")
			waitFor(t, "its end", func() bool { on, _ := b.ActiveTurn(); return !on && s.Info().GetStatus() != protocol.AgentWorking })
			send(text)
			// One in Codex's queue stays there, and is no reason to wait.
			if err := b.DeliverMessage(t.Context(), "queued"); err != nil {
				t.Fatal(err)
			}
			if err := stopForMove(t, d, s); !protocol.HasCode(err, protocol.CodeBusy) {
				t.Fatalf("stopped before its log had the message: %v", err)
			}
			want := []string{"the first", text, "carry on", "queued"}
			if strings.Contains(text, "unwritten") {
				time.Sleep(time.Second)
				if err := stopForMove(t, d, s); !protocol.HasCode(err, protocol.CodeBusy) {
					t.Fatalf("stopped though its log has no message: %v", err)
				}
				if err := d.sendToSession(t.Context(), s, "", []byte("\x1b")); err != nil { // the user does
					t.Fatal(err)
				}
				waitFor(t, "the stop", func() bool { return state().Held })
				if err := moveTo(t, d, s, ""); !protocol.HasCode(err, protocol.CodeBusy) {
					t.Fatalf("moved at once: %v", err)
				}
				stillThere(t, d, s)
				waitForWithin(t, 15*time.Second, "a rest", func() bool { return moveTo(t, d, s, "") == nil })
				return
			}
			waitFor(t, "the log", func() bool { return stopForMove(t, d, s) == nil })
			waitFor(t, "the stop", func() bool { return state().Held })
			if err := moveTo(t, d, s, "carry on"); err != nil {
				t.Fatal(err)
			}
			waitFor(t, "the turns", func() bool { return len(state().Took) == len(want) })
			if got := state().Took; strings.Join(got, "|") != strings.Join(want, "|") {
				t.Fatalf("turns began with %q, want %q", got, want)
			}
		})
	}
}

// A message typed in the terminal while Claude Code works goes to its queue,
// of which only its log tells. Stopped, it would not have that.
func TestMoveNowWaitsForWhatClaudeHasQueued(t *testing.T) {
	d, s := toldClaude(t, "the second task", time.Second)
	logged(t, s, "user", "the second task")
	logged(t, s, "assistant", "I am at it.")
	queued := func(content string) {
		t.Helper()
		line, _ := json.Marshal(map[string]any{"type": "queue-operation", "operation": "enqueue", "timestamp": time.Now(), "sessionId": s.Info().GetConversationId(), "content": content})
		f, err := os.OpenFile(s.TranscriptPath(), os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		_, err = f.Write(append(line, '\n'))
		if err := errors.Join(err, f.Close()); err != nil {
			t.Fatal(err)
		}
	}
	queued("<task-notification>\n<task-id>b3</task-id>\n<status>completed</status>\n</task-notification>")
	if err := stopForMove(t, d, s); err != nil {
		t.Fatalf("a notice of its own holds it: %v", err)
	}
	queued("and the docs")
	for range 2 { // however often the log is read
		if err := stopForMove(t, d, s); !protocol.HasCode(err, protocol.CodeBusy) {
			t.Fatalf("stopped with a message in its queue: %v", err)
		}
	}
	logged(t, s, "user", "and the docs")
	if err := stopForMove(t, d, s); err != nil {
		t.Fatal(err)
	}
	// One taken out of the queue again holds it for that turn only.
	queued("never mind")
	if err := stopForMove(t, d, s); !protocol.HasCode(err, protocol.CodeBusy) {
		t.Fatalf("stopped with a message in its queue: %v", err)
	}
	s.ReportTurnEnd(time.Now().UnixNano())
	s.ReportTold("the third task", time.Now())
	s.ReportPrompt(false, time.Now().UnixNano())
	logged(t, s, "user", "the third task")
	if err := stopForMove(t, d, s); err != nil {
		t.Fatal(err)
	}
}

// The prompt that tells of another conversation, as one resumed, is told in
// that one.
func TestMoveNowWaitsForThePromptOfAnotherConversation(t *testing.T) {
	d, s, conv, path := slowLog(t)
	turn(s)
	writeTurn(t, path, conv, s.Info().GetProject())
	d.findConversation(t.Context(), s)
	next := conversationUUID()
	nextPath := filepath.Join(filepath.Dir(path), next+".jsonl")
	writeTurn(t, nextPath, next, s.Info().GetProject())
	input, _ := json.Marshal(map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": next, "transcript_path": nextPath, "prompt": "do this"})
	_, _ = sendServeHookPipe(t, d, hookMessage{Token: d.hookToken(s.ID()), Session: s.ID(), Agent: "claude", Seq: time.Now().UnixNano(), Input: input})
	waitFor(t, "the conversation", func() bool { return s.TranscriptPath() == nextPath && s.Info().GetStatus() == protocol.AgentWorking })
	if err := stopForMove(t, d, s); !protocol.HasCode(err, protocol.CodeBusy) {
		t.Fatalf("stopped before its log had the message: %v", err)
	}
	logged(t, s, "user", "do this")
	if err := stopForMove(t, d, s); err != nil {
		t.Fatal(err)
	}
}
