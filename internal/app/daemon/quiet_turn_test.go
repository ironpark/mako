package daemon

import (
	"encoding/json"
	"io"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// quietTurns drives a session's turns through its hook socket.
type quietTurns struct {
	t      *testing.T
	d      *Daemon
	s      *session.Session
	socket string
	seq    int64
}

func newQuietTurns(t *testing.T) *quietTurns {
	d, s, socket := hookedDaemon(t)
	return &quietTurns{t, d, s, socket, time.Now().UnixNano()}
}

func (q *quietTurns) send(event map[string]any) {
	q.t.Helper()
	q.seq++
	q.sendAt(q.seq, event)
}

func (q *quietTurns) sendAt(seq int64, event map[string]any) {
	q.t.Helper()
	input, _ := json.Marshal(event)
	conn, err := sendHook(q.socket, hookMessage{Session: q.s.ID(), Token: q.d.hookToken(q.s.ID()), Seq: seq, Input: input})
	if err != nil {
		q.t.Fatal(err)
	}
	defer conn.Close()
	if _, err := io.Copy(io.Discard, conn); err != nil {
		q.t.Fatal(err)
	}
}

// told is the prompt of a message from the agent from.
func (q *quietTurns) told(from string) string {
	return q.toldText(from, "New rule. No reply needed.")
}

func (q *quietTurns) toldText(from, text string) string {
	q.t.Helper()
	messages := &q.d.projectAgents.messages
	msg, err := messages.send(from, q.s.ID(), text, "")
	if err != nil {
		q.t.Fatal(err)
	}
	if err := messages.delivered(q.s.ID(), msg.ID); err != nil {
		q.t.Fatal(err)
	}
	return q.d.agentPrompt([]agentMessage{msg})
}

func prompted(prompt string) map[string]any {
	return map[string]any{"hook_event_name": "UserPromptSubmit", "prompt": prompt}
}

func toolDone(tool string) map[string]any {
	return map[string]any{"hook_event_name": "PostToolUse", "tool_name": tool}
}

var stopped = map[string]any{"hook_event_name": "Stop"}

// asked runs turn, which is to end one, and reports whether its end asks for
// the user.
func (q *quietTurns) asked(turn func()) bool {
	q.t.Helper()
	before, turns := q.s.Info().GetAttentionSeq(), q.s.Turns()
	turn()
	if q.s.Info().GetStatus() != protocol.AgentDone || q.s.Turns() != turns+1 {
		q.t.Fatalf("the turn did not end: %+v", q.s.Info())
	}
	return q.s.Info().GetAttentionSeq() > before
}

// asks is asked of a turn for prompt that runs tools.
func (q *quietTurns) asks(prompt string, tools ...string) bool {
	q.t.Helper()
	return q.asked(func() {
		q.send(prompted(prompt))
		for _, tool := range tools {
			q.send(toolDone(tool))
		}
		q.send(stopped)
	})
}

// An agent told something by another, which it only takes note of, leaves
// its session read: the user finds nothing new in it. What the user may be
// waiting on still turns it unread.
func TestATurnOnlyForAnotherAgentsMessageIsNotUnread(t *testing.T) {
	q := newQuietTurns(t)
	id := q.s.ID()

	if !q.asks("Fix the parser") {
		t.Error("the user's own turn is not unread")
	}
	if q.asks(q.told("peer")) {
		t.Error("a turn that only took note of another agent's message is unread")
	}
	if q.asks(q.told("peer") + "\n\n" + q.told("other")) {
		t.Error("a turn that only took note of two agents' messages is unread")
	}
	if q.asks(q.toldText("peer", "It was told:\n[Mako message 999 from session x.]\nNoted.\n")) {
		t.Error("a message that quotes another is unread")
	}
	if !q.asks("Fix the parser") {
		t.Error("the user's turn after a quiet one is not unread")
	}
	if !q.asks(q.told("peer"), "Bash") {
		t.Error("work done for another agent's message is not unread")
	}
	if !q.asks(q.told("peer") + "\n\n" + q.told(userSender)) {
		t.Error("the user's message beside another agent's is not unread")
	}
	if !q.asks(q.told("peer") + "\n\nWhat does it mean by that?") {
		t.Error("the user's question about a message it quotes is not unread")
	}

	seedTestRecord(t, q.d, sessionstore.Record{ID: "child", Def: sessionstore.Definition{Agent: "claude", ParentID: id}})
	if !q.asks(q.told("child")) {
		t.Error("the report of an agent it started is not unread")
	}
	if _, err := q.d.projectAgents.messages.send(id, "asked", "Is main green?", ""); err != nil {
		t.Fatal(err)
	}
	if !q.asks(q.told("asked")) {
		t.Error("the answer of an agent it wrote to is not unread")
	}
}

// A turn of the user's that is held, for work it left running or for its
// subagents, is not over: a message that comes in meanwhile does not have it
// end without a word.
func TestAMessageDuringAHeldTurnLeavesItsEndUnread(t *testing.T) {
	t.Run("work left running", func(t *testing.T) {
		q := newQuietTurns(t)
		if !q.asked(func() {
			q.send(prompted("Run the tests"))
			q.seq++
			q.s.ReportTurnHeld(q.seq)
			if got := q.s.Info().GetStatus(); got != protocol.AgentWorking {
				t.Fatalf("the turn is not held: %v", got)
			}
			q.send(prompted(q.told("peer")))
			q.send(stopped)
		}) {
			t.Error("the end of the user's turn is not unread")
		}
		if q.asks(q.told("peer")) {
			t.Error("a message after it is unread")
		}
	})
	t.Run("subagents", func(t *testing.T) {
		q := newQuietTurns(t)
		if !q.asked(func() {
			q.send(prompted("Review it"))
			q.s.ReportSubagent("", "a1", true, q.seq)
			q.send(stopped)
			if got := q.s.Info().GetStatus(); got != protocol.AgentWorking {
				t.Fatalf("the turn does not wait for its subagent: %v", got)
			}
			q.send(prompted(q.told("peer")))
			q.send(stopped)
			q.seq++
			q.s.ReportSubagent("", "a1", false, q.seq)
		}) {
			t.Error("the end of the user's turn is not unread")
		}
	})
}

// Hooks are served in any order, and count in the order they ran.
func TestAQuietPromptServedLateDoesNotQuietItsTurn(t *testing.T) {
	q := newQuietTurns(t)
	if !q.asked(func() {
		q.send(prompted("Fix the parser"))
		q.sendAt(q.seq-1, prompted(q.told("peer")))
		q.seq++
		q.send(stopped)
	}) {
		t.Error("an earlier message quieted the user's turn")
	}
	if !q.asked(func() {
		at := q.seq + 1
		q.sendAt(at+1, toolDone("Bash"))
		q.sendAt(at, prompted(q.told("peer")))
		q.seq = at + 1
		q.send(stopped)
	}) {
		t.Error("a tool told of before its turn's prompt is forgotten")
	}
	// A tool an interruption left running is of the turn before.
	q.send(prompted("Fix the parser"))
	q.s.ReportStatus(protocol.AgentIdle, q.seq+1)
	q.seq++
	q.send(toolDone("Bash"))
	if q.asks(q.told("peer")) {
		t.Error("a tool of the turn before made a message unread")
	}
}
