package daemon

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// fakeAgy is an agy session whose hooks, status line and log the test plays,
// and whose terminal keeps what is typed into it.
type fakeAgy struct {
	t    *testing.T
	d    *Daemon
	s    *session.Session
	conv string
	log  string
	pty  string
	seq  int64
	step int
	ends atomic.Int32 // turns told as done
}

func newFakeAgy(t *testing.T, sandbox string) *fakeAgy {
	t.Helper()
	home, project := t.TempDir(), t.TempDir()
	a := &fakeAgy{t: t, conv: "0492e25a-38a3-40ec-8f63-03cd7b76b08a", pty: filepath.Join(project, "pty.out")}
	a.log = agyLog(home, a.conv)
	if err := os.MkdirAll(filepath.Dir(a.log), 0o755); err != nil {
		t.Fatal(err)
	}
	a.d = meshDaemon(t, "agy-turns")
	s, err := session.Start(session.Spec{
		ID: "agy-turns", NodeID: a.d.config().NodeID, Agent: "agy", Project: project,
		Command: []string{"/bin/sh", "-c", `stty -echo; printf '\033[?2004h'; while IFS= read -r line; do printf '%s\n' "$line" >> pty.out; done`},
		Env:     map[string]string{"HOME": home},
		Cols:    80, Rows: 24,
		OnLifecycleEvent: func(ev session.LifecycleEvent) {
			if ev.Kind == session.LifecycleTurnCompleted {
				a.ends.Add(1)
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	a.s = s
	t.Cleanup(func() { _ = s.Close() })
	waitFor(t, "bracketed paste enabled", s.BracketedPaste)
	a.d.sessions.add(s)
	_, run := seedTestRecordWithRun(t, a.d, sessionstore.Record{
		ID:    s.ID(),
		Def:   sessionstore.Definition{Request: &protocol.OpenSession{Agent: "agy", Project: project, AutoName: true}, NodeID: s.Info().GetNodeId(), Agent: "agy", Sandbox: sandbox},
		Place: sessionstore.Place{Project: project},
	}, sessionstore.PhaseLive, sessionstore.ExecState{})
	a.d.storeSessions().RunAttachSession(run, s)
	a.d.trackConversation(s)
	_, release := a.d.projectAgents.server(t.Context(), "", s.ID(), "")
	t.Cleanup(release)
	go a.d.deliverAgentMessages(a.d.projectAgents.activate(s))
	return a
}

func agyLog(home, conv string) string {
	return filepath.Join(home, ".gemini", "antigravity-cli", "brain", conv, ".system_generated", "logs", "transcript_full.jsonl")
}

func (a *fakeAgy) send(kind string, msg map[string]any, inject bool) string {
	a.t.Helper()
	a.seq = max(a.seq+1, time.Now().UnixNano())
	input, _ := json.Marshal(msg)
	reply, err := sendServeHookPipe(a.t, a.d, hookMessage{Kind: kind, Session: a.s.ID(), Token: a.d.hookToken(a.s.ID()), Seq: a.seq, Inject: inject, Input: input})
	if err != nil && err != io.EOF {
		a.t.Fatal(err)
	}
	return string(reply.Output)
}

func (a *fakeAgy) hook(event string, fields map[string]any) string {
	a.t.Helper()
	msg := map[string]any{"hook_event_name": event, "conversationId": a.conv, "transcriptPath": a.log}
	for k, v := range fields {
		msg[k] = v
	}
	return a.send(hookArg, msg, event == "PreInvocation" || event == "Stop")
}

// invoke is a call of the model, the num'th of its turn, and what its hook has
// injected.
func (a *fakeAgy) invoke(num int, input string) string {
	a.t.Helper()
	return a.hook("PreInvocation", map[string]any{"invocationNum": num, "initialNumSteps": a.step, "lastUserInput": input})
}

func (a *fakeAgy) stop(idle, again bool) string {
	a.t.Helper()
	return a.hook("Stop", map[string]any{"terminationReason": "NO_TOOL_CALL", "fullyIdle": idle, "continuationActive": again})
}

func (a *fakeAgy) status(state string, tasks int) {
	a.t.Helper()
	msg := map[string]any{"conversation_id": a.conv, "agent_state": state}
	if tasks > 0 {
		msg["task_count"] = tasks
	}
	a.send(statusArg, msg, false)
}

func (a *fakeAgy) write(source, kind, content string) {
	a.t.Helper()
	line, _ := json.Marshal(map[string]any{"step_index": a.step, "source": source, "type": kind, "status": "DONE", "content": content})
	a.step++
	f, err := os.OpenFile(a.log, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		a.t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.Write(append(line, '\n')); err != nil {
		a.t.Fatal(err)
	}
}

func (a *fakeAgy) user(text string) {
	a.write("USER_EXPLICIT", "USER_INPUT", "<USER_REQUEST>\n"+text+"\n</USER_REQUEST>")
}

// turn starts a turn on the user's prompt.
func (a *fakeAgy) turn(prompt string) {
	a.t.Helper()
	a.user(prompt)
	if reply := a.invoke(0, prompt); reply != "" {
		a.t.Fatalf("reply with no message waiting: %q", reply)
	}
	a.wantStatus(protocol.AgentWorking)
}

func (a *fakeAgy) wantStatus(want protocol.AgentStatus) {
	a.t.Helper()
	if got := a.s.Info().GetStatus(); got != want {
		a.t.Fatalf("status = %q, want %q", got, want)
	}
}

func (a *fakeAgy) message(text string) {
	a.t.Helper()
	if _, err := a.d.projectAgents.messages.send("coord", a.s.ID(), text, ""); err != nil {
		a.t.Fatal(err)
	}
}

func (a *fakeAgy) typed() string {
	raw, _ := os.ReadFile(a.pty)
	return string(raw)
}

// states is what is recorded of each message, oldest first.
func (a *fakeAgy) states() []string {
	_, history := a.d.projectAgents.messages.monitor("", map[string]bool{a.s.ID(): true}, 50)
	var states []string
	for _, m := range history {
		states = append(states, m.GetState())
	}
	return states
}

func (a *fakeAgy) waitStates(want ...string) {
	a.t.Helper()
	waitForWithin(a.t, 15*time.Second, "messages "+strings.Join(want, ", "), func() bool { return slices.Equal(a.states(), want) })
}

// injectedText and continuedText are the message a hook replied with.
func injectedText(t *testing.T, reply string) string {
	t.Helper()
	var out struct {
		InjectSteps []struct {
			UserMessage string `json:"userMessage"`
		} `json:"injectSteps"`
	}
	if json.Unmarshal([]byte(reply), &out) != nil || len(out.InjectSteps) != 1 {
		t.Fatalf("no message injected: %q", reply)
	}
	return out.InjectSteps[0].UserMessage
}

func continuedText(t *testing.T, reply string) string {
	t.Helper()
	var out struct{ Decision, Reason string }
	if json.Unmarshal([]byte(reply), &out) != nil || out.Decision != "continue" {
		t.Fatalf("the turn does not go on: %q", reply)
	}
	return out.Reason
}

func TestAgyTakesMessagesWhileItWorks(t *testing.T) {
	for _, sandbox := range []string{"", agentspec.SandboxWorkspace} {
		t.Run("sandbox="+sandbox, func(t *testing.T) {
			t.Parallel()
			a := newFakeAgy(t, sandbox)
			a.turn("build it")

			a.message("first")
			text := injectedText(t, a.invoke(1, "build it"))
			if !strings.HasPrefix(text, "[Mako message 1 from session ") || !strings.HasSuffix(text, "\nfirst") {
				t.Fatalf("injected %q", text)
			}
			// It is on its way until the log has it, and nothing overtakes it.
			a.message("second")
			if reply := a.invoke(2, "build it"); reply != "" {
				t.Fatalf("replied %q with a message in flight", reply)
			}
			if got := a.states(); !slices.Equal(got, []string{"pending", "pending"}) {
				t.Fatalf("states %v before the log tells", got)
			}
			a.write("SYSTEM_SDK", "USER_INPUT", "<USER_REQUEST>\n"+text+"\n</USER_REQUEST>")
			a.waitStates("delivered", "pending")

			// The end of the turn takes the next, and is not told as one.
			a.write("MODEL", "PLANNER_RESPONSE", "done")
			reason := continuedText(t, a.stop(true, false))
			if !strings.HasSuffix(reason, "\nsecond") {
				t.Fatalf("reason %q", reason)
			}
			a.wantStatus(protocol.AgentWorking)
			a.write("SYSTEM", "SYSTEM_MESSAGE", "<SYSTEM_MESSAGE>\nStop hook blocked termination: "+reason+"\n</SYSTEM_MESSAGE>")
			a.waitStates("delivered", "delivered")
			if reply := a.invoke(3, "build it"); reply != "" {
				t.Fatalf("replied %q with nothing waiting", reply)
			}

			// A turn goes on once: what comes later is typed at the prompt.
			a.message("third")
			if reply := a.stop(true, true); reply != "" {
				t.Fatalf("a turn already continued replied %q", reply)
			}
			a.wantStatus(protocol.AgentDone)
			if n := a.ends.Load(); n != 1 {
				t.Fatalf("%d turns told as done, want 1", n)
			}
			a.waitStates("delivered", "delivered", "delivered")
			waitFor(t, "the third typed", func() bool { return strings.Contains(a.typed(), "third") })
			if got := a.typed(); strings.Contains(got, "first") || strings.Contains(got, "second") {
				t.Fatalf("typed again: %q", got)
			}
		})
	}
}

// A message a hook printed and agy did not take is typed, once, and the turn
// it was to have go on is over.
func TestAgyMessageNotTakenIsTyped(t *testing.T) {
	for name, offer := range map[string]func(a *fakeAgy){
		"at a call of the model": func(a *fakeAgy) {
			injectedText(a.t, a.invoke(1, "build it"))
			a.write("MODEL", "PLANNER_RESPONSE", "done")
			waitFor(a.t, "the offer withdrawn", func() bool {
				_, open := a.d.projectAgents.messages.offered(a.s.ID())
				return !open
			})
			if reply := a.stop(true, false); reply != "" {
				a.t.Fatalf("offered again: %q", reply)
			}
		},
		"at the turn's end": func(a *fakeAgy) {
			continuedText(a.t, a.stop(true, false))
			a.wantStatus(protocol.AgentWorking)
			if n := a.ends.Load(); n != 0 {
				a.t.Fatal("the turn told as done while it may go on")
			}
		},
		"canceled": func(a *fakeAgy) {
			injectedText(a.t, a.invoke(1, "build it"))
			a.hook("Stop", map[string]any{"terminationReason": "USER_CANCELED"})
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			a := newFakeAgy(t, "")
			a.turn("build it")
			a.message("hello there")
			offer(a)
			a.waitStates("delivered")
			waitFor(t, "the message typed", func() bool { return strings.Count(a.typed(), "hello there") == 1 })
			want := int32(1)
			if name == "canceled" {
				want = 0
			}
			if n := a.ends.Load(); n != want {
				t.Fatalf("%d turns told as done, want %d", n, want)
			}
		})
	}
}

// Messages whose fate the log cannot tell are not sent again: the user is told.
func TestAgyMessageIsUncertainWithoutTheLog(t *testing.T) {
	t.Parallel()
	a := newFakeAgy(t, "")
	a.turn("build it")
	a.message("hello there")
	injectedText(t, a.invoke(1, "build it"))
	if err := os.Remove(a.log); err != nil {
		t.Fatal(err)
	}
	a.hook("Stop", map[string]any{"terminationReason": "USER_CANCELED"})
	a.waitStates("uncertain")
	waitFor(t, "the user told", func() bool { return a.s.Info().GetNotice().GetTitle() == "Agent message delivery uncertain" })
	time.Sleep(deliverySettle + deliveryQuiet)
	if got := a.typed(); got != "" {
		t.Fatalf("typed %q", got)
	}
}

// Whatever happens to messages and offers, in memory or across a restart,
// each message is waiting or settled as one thing, once, in order.
func FuzzMessageOffers(f *testing.F) {
	f.Add([]byte{0, 1, 0, 2, 1, 3})
	f.Add([]byte{0, 0, 1, 6, 2, 0, 1, 4})
	f.Add([]byte{0, 1, 5, 0, 1, 6, 3})
	f.Fuzz(func(t *testing.T, ops []byte) {
		if len(ops) > 40 {
			t.Skip()
		}
		dir := t.TempDir()
		m := &agentMessages{}
		if err := m.load(dir); err != nil {
			t.Fatal(err)
		}
		sent := 0
		check := func(err error) {
			if err != nil {
				t.Fatal(err)
			}
		}
		for _, op := range ops {
			waiting, _ := m.pending("a")
			offer, open := m.offered("a")
			switch op % 7 {
			case 0:
				_, err := m.send("b", "a", "text", "")
				check(err)
				sent++
			case 1: // as offerMessages does
				if n := len(waiting); n > 0 && !open {
					check(m.offer("a", messageOffer{Through: waiting[int(op/7)%n].ID}))
				}
			case 2:
				check(m.settleOffer("a", "delivered"))
			case 3:
				check(m.withdraw("a"))
			case 4: // typed, which an open offer keeps from happening
				if len(waiting) > 0 && !open {
					check(m.delivered("a", waiting[0].ID))
				}
			case 5: // the agent read and acknowledged some
				if len(waiting) > 0 {
					check(m.ackMessages("a", waiting[0].ID))
				}
			case 6:
				m = &agentMessages{}
				check(m.load(dir))
				if again, still := m.offered("a"); again.Through != offer.Through || still != open {
					t.Fatalf("offer %+v (%v) reads as %+v (%v)", offer, open, again, still)
				}
			}
			inbox, _ := m.pending("a")
			free, _ := m.unoffered("a")
			offer, _ = m.offered("a")
			for _, msg := range free {
				if msg.ID <= offer.Through {
					t.Fatal("a message in flight reads as waiting")
				}
			}
			_, history := m.monitor("", map[string]bool{"a": true}, maxAgentHistory)
			if len(history) != sent {
				t.Fatalf("%d messages of %d", len(history), sent)
			}
			// Settled ones come first: none overtakes another.
			for i, msg := range history {
				if waits := i >= sent-len(inbox); waits != (msg.GetState() == "pending") {
					t.Fatalf("message %d is %s with %d waiting", i, msg.GetState(), len(inbox))
				}
			}
		}
	})
}

// What was offered when the daemon stopped is looked up in the log by the
// next, neither lost nor sent twice.
func TestAgyOfferSurvivesTheDaemon(t *testing.T) {
	a := newFakeAgy(t, "")
	a.d.projectAgents.messages.path = filepath.Join(t.TempDir(), "agent-messages.json")
	a.turn("build it")
	a.message("hello there")
	text := injectedText(t, a.invoke(1, "build it"))

	var next agentMessages
	if err := next.load(filepath.Dir(a.d.projectAgents.messages.path)); err != nil {
		t.Fatal(err)
	}
	offer, open := next.offered(a.s.ID())
	if inbox, _ := next.pending(a.s.ID()); !open || len(inbox) != 1 || offer.Through != inbox[0].ID || !strings.HasPrefix(text, offer.Text) {
		t.Fatalf("offer %+v (%v) on disk", offer, open)
	}
	if inbox, _ := next.unoffered(a.s.ID()); len(inbox) != 0 {
		t.Fatalf("a message in flight reads as waiting: %v", inbox)
	}
	if err := next.settleOffer(a.s.ID(), "delivered"); err != nil {
		t.Fatal(err)
	}
	if inbox, _ := next.pending(a.s.ID()); len(inbox) != 0 {
		t.Fatalf("inbox %v", inbox)
	}
}

func TestAgyMessagesOnlyReachTheForeground(t *testing.T) {
	a := newFakeAgy(t, "")
	a.turn("build it")
	a.message("hello there")
	main, mainLog := a.conv, a.log
	a.conv = "66666666-6666-4666-8666-666666666666"
	a.log = strings.Replace(mainLog, main, a.conv, 1)
	if err := os.MkdirAll(filepath.Dir(a.log), 0o755); err != nil {
		t.Fatal(err)
	}
	a.write("SYSTEM", "SYSTEM_MESSAGE", "[Message] sender=system task")
	if reply := a.invoke(1, "sub task"); reply != "" {
		t.Fatalf("a subagent was given %q", reply)
	}
	if reply := a.stop(true, false); reply != "" {
		t.Fatalf("a subagent was given %q", reply)
	}
	a.conv, a.log = main, mainLog
	injectedText(t, a.invoke(2, "build it"))
}

// A hook that does not say it prints the reply, one an older mako installed,
// is given no message to lose.
func TestAgyHookThatPrintsNothingGetsNoMessage(t *testing.T) {
	a := newFakeAgy(t, "")
	a.turn("build it")
	a.message("hello there")
	msg := map[string]any{"hook_event_name": "PreInvocation", "conversationId": a.conv, "transcriptPath": a.log, "invocationNum": 1}
	if reply := a.send(hookArg, msg, false); reply != "" {
		t.Fatalf("replied %q", reply)
	}
	if _, open := a.d.projectAgents.messages.offered(a.s.ID()); open {
		t.Fatal("offered")
	}
}

func TestAgyTurnWithBackgroundTasksIsDoneWithThem(t *testing.T) {
	t.Run("the task ends", func(t *testing.T) {
		t.Parallel()
		a := newFakeAgy(t, "")
		a.turn("build it")
		a.stop(false, false)
		a.status("idle", 1)
		a.wantStatus(protocol.AgentWorking)
		if at, _ := a.s.AtPrompt(); !at {
			t.Fatal("it takes a prompt meanwhile")
		}
		if !a.d.turns.resumes(a.s.ID(), "build it") {
			t.Fatal("the turn's checkpoint is closed")
		}
		a.status("idle", 0) // the task ended; agy's own turn is about to start
		a.invoke(0, "build it")
		a.wantStatus(protocol.AgentWorking)
		if n := a.ends.Load(); n != 0 {
			t.Fatalf("%d turns told as done before the work was", n)
		}
		a.stop(true, false)
		a.wantStatus(protocol.AgentDone)
		if n := a.ends.Load(); n != 1 {
			t.Fatalf("%d turns told as done, want 1", n)
		}
	})
	t.Run("the task is killed", func(t *testing.T) {
		t.Parallel()
		a := newFakeAgy(t, "")
		a.turn("build it")
		a.stop(false, false)
		a.status("idle", 1)
		a.status("idle", 0)
		a.wantStatus(protocol.AgentWorking)
		waitForWithin(t, 15*time.Second, "the turn over", func() bool { return a.s.Info().GetStatus() == protocol.AgentDone })
		waitFor(t, "its end told", func() bool { return a.ends.Load() == 1 })
	})
	t.Run("the user cancels", func(t *testing.T) {
		t.Parallel()
		a := newFakeAgy(t, "")
		a.turn("build it")
		a.stop(false, false)
		a.hook("Stop", map[string]any{"terminationReason": "USER_CANCELED", "fullyIdle": false})
		a.wantStatus(protocol.AgentIdle)
		if n := a.ends.Load(); n != 0 {
			t.Fatalf("%d turns told as done", n)
		}
	})
}

func TestAgyQuestionWaitsUntilAnswered(t *testing.T) {
	a := newFakeAgy(t, "")
	a.turn("build it")
	ask := map[string]any{"toolCall": map[string]any{"id": "call_1", "name": "ask_question", "args": map[string]any{
		"questions": []any{map[string]any{"question": "Which?", "options": []string{"a", "b"}}}}}}
	a.hook("PreToolUse", ask)
	a.wantStatus(protocol.AgentWaiting)
	a.status("tool_use", 0)
	a.hook("PostToolUse", map[string]any{"toolCall": map[string]any{"id": "call_0", "name": "view_file"}})
	a.wantStatus(protocol.AgentWaiting)
	a.hook("PostToolUse", ask)
	a.wantStatus(protocol.AgentWorking)

	// Dismissed with the turn.
	a.hook("PreToolUse", ask)
	a.wantStatus(protocol.AgentWaiting)
	a.hook("Stop", map[string]any{"terminationReason": "USER_CANCELED"})
	a.wantStatus(protocol.AgentIdle)
}

// A session is named for what the user asked of it, not for a message of
// another agent's that started a turn.
func TestAgySessionIsNamedForTheUsersPrompt(t *testing.T) {
	a := newFakeAgy(t, "")
	note := "[Mako message 4 from session b2. Answer with send_message to b2 if it asks for one.]\nReview the parser"
	a.user(note)
	a.invoke(0, note)
	if name := a.s.Info().GetName(); name != "" {
		t.Fatalf("named %q for a message", name)
	}
	a.stop(true, false)
	a.user("Fix the login redirect")
	a.invoke(0, "Fix the login redirect")
	if name := a.s.Info().GetName(); name != "Fix the login redirect" {
		t.Fatalf("named %q", name)
	}
}
