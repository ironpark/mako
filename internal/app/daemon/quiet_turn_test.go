package daemon

import (
	"encoding/json"
	"io"
	"os"
	"slices"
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

// What the recipient expected is said when a message is left: the project's
// history forgets whom it wrote to, and a closed agent's record is gone.
func TestAnExpectedMessageStaysExpected(t *testing.T) {
	q := newQuietTurns(t)
	id, messages := q.s.ID(), &q.d.projectAgents.messages
	send := func(from, to, text string) {
		t.Helper()
		msg, err := messages.send(from, to, text, "")
		if err != nil {
			t.Fatal(err)
		}
		if err := messages.ackMessages(to, msg.ID); err != nil {
			t.Fatal(err)
		}
	}
	send(id, "asked", "Is main green?")
	if err := messages.relayed(agentMessage{From: id, To: "far", Text: "Is main green?"}, messageEnds{}); err != nil {
		t.Fatal(err)
	}
	for range maxAgentHistory + 1 {
		send("x", "y", "unrelated")
	}
	for _, peer := range []string{"asked", "far"} {
		if messages.sentSince(id, peer, time.Time{}) {
			t.Fatalf("the history still has the message to %s", peer)
		}
		if !q.asks(q.told(peer)) {
			t.Errorf("the answer of %s, asked long ago, is not unread", peer)
		}
	}

	seedTestRecord(t, q.d, sessionstore.Record{ID: "child", Def: sessionstore.Definition{Agent: "claude", ParentID: id}})
	report := q.told("child")
	if err := q.d.closeSession("child"); err != nil {
		t.Fatal(err)
	}
	if q.d.storeSessions().HasRecord("child") {
		t.Fatal("the closed agent is still on record")
	}
	if !q.asks(report) {
		t.Error("the report of an agent closed since is not unread")
	}
	if q.asks(q.told("peer")) {
		t.Error("another agent's own word is unread")
	}
}

// A daemon that kept no contacts left a history that says some.
func TestContactsAreReadFromAnOlderHistory(t *testing.T) {
	dir := t.TempDir()
	var old, m agentMessages
	if err := old.load(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := old.send("a", "b", "Is main green?", ""); err != nil {
		t.Fatal(err)
	}
	old.data.Contacts = nil
	data, err := json.Marshal(old.data)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(old.path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.load(dir); err != nil {
		t.Fatal(err)
	}
	for from, want := range map[string]bool{"b": false, "c": true} {
		msg, err := m.send(from, "a", "It is.", "")
		if err != nil {
			t.Fatal(err)
		}
		if rec, _ := m.received("a", msg.ID); rec.Unasked != want {
			t.Errorf("the message of %s is unasked: %v, want %v", from, rec.Unasked, want)
		}
	}
}

// A tool's hook served after its turn's Stop still says the turn did work.
func TestAToolToldOfAfterItsTurnEndedTurnsItUnread(t *testing.T) {
	q := newQuietTurns(t)
	if !q.asked(func() {
		at := q.seq + 1
		q.sendAt(at, prompted(q.told("peer")))
		q.sendAt(at+2, stopped)
		q.sendAt(at+1, toolDone("Bash"))
		q.seq = at + 2
	}) {
		t.Error("the work of the turn is not unread")
	}
	// One of the turn before is none of the next's.
	if !q.asks("Fix the parser") {
		t.Fatal("the user's turn is not unread")
	}
	before := q.seq
	if q.asked(func() {
		q.seq += 2
		q.send(prompted(q.told("peer")))
		q.sendAt(before-1, toolDone("Bash"))
		q.send(stopped)
		q.sendAt(before-1, toolDone("Bash"))
	}) {
		t.Error("a tool of the turn before made a message unread")
	}
	// Nor is it lost while the turn waits for its subagents.
	if !q.asked(func() {
		at := q.seq + 1
		q.sendAt(at, prompted(q.told("peer")))
		q.s.ReportSubagent("", "a1", true, at)
		q.sendAt(at+2, stopped)
		q.sendAt(at+1, toolDone("Bash"))
		q.seq = at + 3
		q.s.ReportSubagent("", "a1", false, q.seq)
	}) {
		t.Error("the work of a turn that waited for its subagent is not unread")
	}
}

// A message's prompt hook served after the user interrupted its turn says
// nothing of the next turn, which may start without a prompt hook.
func TestAStalePromptDoesNotQuietTheNextTurn(t *testing.T) {
	q := newQuietTurns(t)
	if !q.asked(func() {
		q.seq += 2
		q.s.ReportStatus(protocol.AgentIdle, q.seq)
		q.sendAt(q.seq-1, prompted(q.told("peer")))
		q.seq++
		q.s.ReportStatus(protocol.AgentWorking, q.seq)
		q.sendAt(q.seq-2, prompted(q.told("peer")))
		q.send(stopped)
	}) {
		t.Error("a message of the turn before quieted this one")
	}
}

// A user's turn that ended while its subagent still ran is not swallowed if a
// peer's turn reports working before its quiet prompt hook is served.
func TestSubagentTurnEndNotSwallowedByEarlyWorking(t *testing.T) {
	q := newQuietTurns(t)
	if !q.asked(func() {
		q.send(prompted("Fix the parser"))
		q.seq++
		q.s.ReportSubagent("", "a1", true, q.seq)
		q.send(stopped)
		at := q.seq + 1
		q.s.ReportStatus(protocol.AgentWorking, at+1)
		q.sendAt(at, prompted(q.told("peer")))
		q.seq = at + 2
		q.send(stopped)
		q.seq++
		q.s.ReportSubagent("", "a1", false, q.seq)
	}) {
		t.Error("user turn end with running subagent was swallowed")
	}
}

// A turn that waited on the user still ends unread even if an unasked prompt
// hook arrives late after work resumes, or another arrives in the same turn.
func TestTurnThatWaitedStillEndsUnread(t *testing.T) {
	q := newQuietTurns(t)
	// Delayed unasked prompt arriving after Working -> Waiting -> Working.
	at := q.seq + 1
	q.s.ReportStatus(protocol.AgentWorking, at+1)
	q.s.ReportToolStatus(protocol.AgentWaiting, at+2)
	afterWait := q.s.Info().GetAttentionSeq()
	q.s.ReportToolStatus(protocol.AgentWorking, at+3)
	q.sendAt(at, prompted(q.told("peer")))
	q.seq = at + 4
	q.send(stopped)
	if got := q.s.Info().GetAttentionSeq(); got <= afterWait {
		t.Errorf("delayed prompt silenced completion after waiting: attention %d <= %d", got, afterWait)
	}

	// Second quiet prompt in the same turn after Waiting -> Working.
	q.send(prompted(q.told("peer")))
	q.seq++
	q.s.ReportToolStatus(protocol.AgentWaiting, q.seq)
	afterWait = q.s.Info().GetAttentionSeq()
	q.seq++
	q.s.ReportToolStatus(protocol.AgentWorking, q.seq)
	q.send(prompted(q.told("peer")))
	q.send(stopped)
	if got := q.s.Info().GetAttentionSeq(); got <= afterWait {
		t.Errorf("second quiet prompt silenced completion after waiting: attention %d <= %d", got, afterWait)
	}
}

// A late PostToolUse from an earlier quiet turn still raises attention even if
// a second quiet turn already ended before the hook was served, and an idle
// interruption prevents an earlier loud prompt from bleeding into the next turn.
func TestLateToolAcrossTwoQuietTurnsAndIdleBoundary(t *testing.T) {
	q := newQuietTurns(t)
	before, turns := q.s.Info().GetAttentionSeq(), q.s.Turns()
	at := q.seq + 1
	q.sendAt(at, prompted(q.told("peer")))
	q.sendAt(at+2, stopped)
	q.sendAt(at+3, prompted(q.told("peer")))
	q.sendAt(at+4, stopped)
	if got := q.s.Info().GetAttentionSeq(); got != before {
		t.Fatalf("two quiet turns unexpectedly raised attention: %d > %d", got, before)
	}
	q.sendAt(at+1, toolDone("Bash"))
	q.seq = at + 4
	if q.s.Turns() != turns+2 || q.s.Info().GetAttentionSeq() <= before {
		t.Fatalf("late PostToolUse from first quiet turn was lost after second quiet turn: turns=%d, attention=%d (was %d)", q.s.Turns(), q.s.Info().GetAttentionSeq(), before)
	}

	// User turn interrupted to idle does not bleed into a subsequent quiet turn
	// whose Working arrived before its prompt hook.
	q.send(prompted("Start work"))
	q.seq++
	q.s.ReportStatus(protocol.AgentIdle, q.seq)
	if q.asked(func() {
		at := q.seq + 1
		q.s.ReportStatus(protocol.AgentWorking, at+1)
		q.sendAt(at, prompted(q.told("peer")))
		q.seq = at + 2
		q.send(stopped)
	}) {
		t.Error("earlier interrupted user prompt made next quiet turn unread")
	}
}

// Removing a closed session drops its own Contacts key while leaving other
// live sessions' records of having contacted it intact.
func TestRemovePrunesOwnContactsKeyOnly(t *testing.T) {
	var m agentMessages
	if err := m.load(t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if _, err := m.send("live", "closed", "Question", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := m.send("closed", "live", "Answer", ""); err != nil {
		t.Fatal(err)
	}
	if err := m.remove("closed"); err != nil {
		t.Fatal(err)
	}
	if _, ok := m.data.Contacts["closed"]; ok {
		t.Fatal("closed session's own Contacts key was not pruned")
	}
	if !slices.Contains(m.data.Contacts["live"], "closed") {
		t.Fatal("live session's contact with closed session was dropped")
	}
}
