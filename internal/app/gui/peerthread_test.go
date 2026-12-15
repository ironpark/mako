package gui

import (
	"testing"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A thread takes each message by its ID as it stands now, however often
// and in whatever order its node sends it.
func TestAThreadTakesMessagesByTheirID(t *testing.T) {
	have := mergeMessages(nil, []*protocol.AgentMessage{{Id: 2, State: "pending"}, {Id: 1, State: "acknowledged"}})
	have = mergeMessages(have, []*protocol.AgentMessage{{Id: 2, State: "delivered"}, {Id: 3, State: "pending"}})
	// A stream that broke sends them all again.
	have = mergeMessages(have, []*protocol.AgentMessage{{Id: 1, State: "acknowledged"}, {Id: 2, State: "delivered"}, {Id: 3, State: "pending"}})
	want := []struct {
		id    uint64
		state string
	}{{1, "acknowledged"}, {2, "delivered"}, {3, "pending"}}
	if len(have) != len(want) {
		t.Fatalf("the thread holds %v", have)
	}
	for i, w := range want {
		if have[i].GetId() != w.id || have[i].GetState() != w.state {
			t.Fatalf("message %d is %v, want %d %s", i, have[i], w.id, w.state)
		}
	}
}

func threadModel(t *testing.T) *model {
	t.Helper()
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{
		{Id: "s", Agent: "claude", Name: "lead", State: protocol.StateRunning},
		{Id: "k", Agent: "codex", Name: "probe", State: protocol.StateRunning, ParentSessionId: "s",
			Approval: &protocol.Approval{Id: "a1", Tool: "AskUserQuestion", Questions: []*protocol.Question{{
				Question: "Pin the probe's server to port 3000?",
				Options:  []*protocol.QuestionOption{{Label: "Pin 3000"}, {Label: "Any free port"}},
			}}}},
	})
	return m
}

// A peer's thread shows what it asks, to answer there, and what was left
// for it until it is given it.
func TestAThreadShowsWhatThePeerAsksAndWhatWaitsForIt(t *testing.T) {
	m := threadModel(t)
	m.openThread("s", "k")
	state := m.chatState("s")
	p := ggui.ProbeBuilder(func() ggui.Widget { return peerThreadPanel(m, "s", state) }, ggui.Sz(380, 900))
	defer p.Close()
	p.Frame()
	if _, ok := p.Semantics().Find(ggui.RoleHeading, "Pin the probe's server to port 3000?"); !ok {
		t.Fatalf("the thread does not show what the peer asks:\n%s", p.Semantics().String())
	}
	if _, ok := p.Semantics().Find(ggui.RoleRadio, "Pin 3000"); !ok {
		t.Fatalf("no answer to give it at once:\n%s", p.Semantics().String())
	}
	signal.Set(state.thread.messages, []*protocol.AgentMessage{{Id: 4, FromSessionId: "user", ToSessionId: "k", Text: "Use any free port", State: "pending"}})
	p.Frame()
	if _, ok := p.Semantics().Find(ggui.RoleText, T("Given once its turn is over")); !ok {
		t.Fatalf("what waits for the peer is not shown:\n%s", p.Semantics().String())
	}
	signal.Set(state.thread.messages, []*protocol.AgentMessage{{Id: 4, FromSessionId: "user", ToSessionId: "k", Text: "Use any free port", State: "delivered"}})
	p.Frame()
	if _, ok := p.Semantics().Find(ggui.RoleText, T("Given once its turn is over")); ok {
		t.Fatal("a message the peer was given still shows as waiting")
	}
	closer, ok := p.Semantics().Find(ggui.RoleButton, T("Close the thread"))
	if !ok {
		t.Fatal("the thread has no way to close it")
	}
	p.Click(closer.Rect.Center())
	p.Frame()
	if got := signal.Peek(state.thread.peer); got != "" {
		t.Fatalf("closed, the thread still shows %q", got)
	}
}

// What a peer asks stands over its parent's dock too, and leads to its
// thread.
func TestWhatAPeerAsksStandsOverTheDock(t *testing.T) {
	m := threadModel(t)
	p := ggui.ProbeBuilder(func() ggui.Widget { return teamQuestions(m, "s") }, ggui.Sz(700, 400))
	defer p.Close()
	p.Frame()
	if _, ok := p.Semantics().Find(ggui.RoleHeading, "Pin the probe's server to port 3000?"); !ok {
		t.Fatalf("the parent does not show what its peer asks:\n%s", p.Semantics().String())
	}
	open, ok := p.Semantics().Find(ggui.RoleButton, T("Open its thread"))
	if !ok {
		t.Fatalf("no way to the peer's thread:\n%s", p.Semantics().String())
	}
	p.Click(open.Rect.Center())
	p.Frame()
	if got := signal.Peek(m.chatState("s").thread.peer); got != "k" {
		t.Fatalf("the thread opened is %q, want k", got)
	}
	// Its thread open, the peer asks there, not over the dock as well.
	if _, ok := p.Semantics().Find(ggui.RoleHeading, "Pin the probe's server to port 3000?"); ok {
		t.Fatal("what the peer asks shows over the dock and in its thread both")
	}
}

// What the user left in an agent's inbox reads in its conversation as the
// user's own turn.
func TestTheUsersMessageReadsAsTheirTurn(t *testing.T) {
	marks := chatMarks("[Mako message 7 from the user, sent from the Mako window while you worked. Answer in your reply, as you would to the user.]\nUse any free port")
	if len(marks) != 1 || marks[0].Kind != markNone || marks[0].Text != "Use any free port" {
		t.Fatalf("marks %+v", marks)
	}
}
