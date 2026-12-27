package ahp

import (
	"fmt"
	"slices"
	"testing"

	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// followed is a session's host as the mirror hears it: the messages in its
// window, the latest max, sent as patches.
type followed struct {
	m   *mirror
	max int
	all []*protocol.ChatMessage
	was []*protocol.ChatMessage
}

func (f *followed) window() []*protocol.ChatMessage {
	return slices.Clone(f.all[max(len(f.all)-f.max, 0):])
}

// say adds msgs to the conversation and tells the mirror by a patch.
func (f *followed) say(status string, msgs ...*protocol.ChatMessage) {
	f.all = append(f.all, msgs...)
	now := f.window()
	p := &protocol.HostChatPatch{Conversation: "c"}
	switch drop := slices.Index(f.was, now[0]); {
	case drop < 0:
		p.Whole = true
	default:
		p.Drop, p.Keep = int32(drop), int32(len(f.was)-drop)
	}
	f.was = now
	f.m.applyEvent(state(status, nil, now...), &protocol.HostEvent{Body: &protocol.HostEvent_Chat{Chat: p}})
}

// again gives the mirror the whole window, as after its stream broke.
func (f *followed) again(status string) {
	f.was = f.window()
	f.m.apply(state(status, nil, f.was...))
}

// shown is a turn's parts, by call ID or text.
func shown(parts []ahptypes.ResponsePart) []string {
	var out []string
	for _, p := range parts {
		switch v := p.Value.(type) {
		case *ahptypes.MarkdownResponsePart:
			out = append(out, v.Content)
		case *ahptypes.ToolCallResponsePart:
			if c, ok := v.ToolCall.Value.(*ahptypes.ToolCallCompletedState); ok {
				out = append(out, c.ToolCallId)
			} else {
				out = append(out, "open")
			}
		}
	}
	return out
}

func call(i int) *protocol.ChatMessage {
	return &protocol.ChatMessage{Role: "tool", Id: fmt.Sprintf("t%d", i), Tool: "Bash", Result: "ok"}
}

func text(i int) *protocol.ChatMessage {
	return &protocol.ChatMessage{Role: "assistant", Text: fmt.Sprintf("step %d", i)}
}

// A turn longer than the session's chat window is shown whole, to its last
// answer, though the message that began it has left the window.
func TestMirrorShowsATurnLongerThanTheWindow(t *testing.T) {
	for name, user := range map[string]*protocol.ChatMessage{
		"with an ID": {Role: "user", Id: "u1", Text: "go"},
		"without":    {Role: "user", Text: "go"},
	} {
		for _, reconnect := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, reconnect %v", name, reconnect), func(t *testing.T) {
				b, m := testMirror(t)
				f := &followed{m: m, max: 20}
				f.say(protocol.AgentWorking, user)
				var want []string
				for i := range 60 {
					f.say(protocol.AgentWorking, call(i), text(i))
					want = append(want, fmt.Sprintf("t%d", i), fmt.Sprintf("step %d", i))
					if reconnect && i%7 == 0 {
						f.all = append(f.all, call(1000+i)) // unheard while it was broken
						want = append(want, fmt.Sprintf("t%d", 1000+i))
						f.again(protocol.AgentWorking)
					}
				}
				f.say(protocol.AgentWorking, &protocol.ChatMessage{Role: "assistant", Text: "All done."})
				want = append(want, "All done.")
				f.again(protocol.AgentIdle)
				c, _ := b.host.ChatState(m.chat)
				if c.ActiveTurn != nil || len(c.Turns) != 1 {
					t.Fatalf("%d turns, active %v", len(c.Turns), c.ActiveTurn)
				}
				if got := shown(c.Turns[0].ResponseParts); !slices.Equal(got, want) {
					t.Fatalf("shown %q\nwant %q", got, want)
				}

				// The next turn is one of its own.
				f.say(protocol.AgentWorking, &protocol.ChatMessage{Role: "user", Id: "u2", Text: "more"}, call(100))
				c, _ = b.host.ChatState(m.chat)
				if len(c.Turns) != 1 || c.ActiveTurn == nil || !slices.Equal(shown(c.ActiveTurn.ResponseParts), []string{"t100"}) {
					t.Fatalf("next turn: %d turns, active %+v", len(c.Turns), c.ActiveTurn)
				}
			})
		}
	}
}

// A call that was running when its turn's message left the window still
// shows how it ended.
func TestMirrorCompletesACallOfATurnPastTheWindow(t *testing.T) {
	b, m := testMirror(t)
	f := &followed{m: m, max: 3}
	f.say(protocol.AgentWorking, &protocol.ChatMessage{Role: "user", Text: "go"}, text(0), &protocol.ChatMessage{Role: "tool", Id: "t1", Tool: "Bash", Pending: true})
	f.say(protocol.AgentWorking, text(1))
	f.all[2] = call(1)
	f.was = f.window()
	m.applyEvent(state(protocol.AgentWorking, nil, f.was...), &protocol.HostEvent{Body: &protocol.HostEvent_Chat{
		Chat: &protocol.HostChatPatch{Conversation: "c", Keep: 1, Messages: f.was[1:]},
	}})
	c, _ := b.host.ChatState(m.chat)
	if got := shown(c.ActiveTurn.ResponseParts); !slices.Equal(got, []string{"step 0", "t1", "step 1"}) {
		t.Fatalf("shown %q", got)
	}
}

// A session first seen in the middle of a turn longer than its window is
// shown from there on; what precedes a user message still in the window is
// an earlier turn's, and is left out.
func TestMirrorFirstSeenInTheMiddleOfATurn(t *testing.T) {
	b, m := testMirror(t)
	f := &followed{m: m, max: 2, all: []*protocol.ChatMessage{{Role: "user", Text: "go"}, text(0), text(1), text(2)}}
	f.again(protocol.AgentWorking)
	f.say(protocol.AgentWorking, text(3))
	c, _ := b.host.ChatState(m.chat)
	if len(c.Turns) != 0 || c.ActiveTurn == nil || !slices.Equal(shown(c.ActiveTurn.ResponseParts), []string{"step 1", "step 2", "step 3"}) {
		t.Fatalf("%d turns, active %+v", len(c.Turns), c.ActiveTurn)
	}

	b, m = testMirror(t)
	m.apply(state(protocol.AgentWorking, nil, text(0), &protocol.ChatMessage{Role: "user", Text: "next"}, text(1)))
	c, _ = b.host.ChatState(m.chat)
	if len(c.Turns) != 0 || c.ActiveTurn == nil || c.ActiveTurn.Message.Text != "next" || !slices.Equal(shown(c.ActiveTurn.ResponseParts), []string{"step 1"}) {
		t.Fatalf("%d turns, active %+v", len(c.Turns), c.ActiveTurn)
	}
}

// Another conversation's messages are not taken for the end of a turn of
// the one before it.
func TestMirrorKeepsAnotherConversationOutOfALongTurn(t *testing.T) {
	b, m := testMirror(t)
	m.apply(state(protocol.AgentWorking, nil, &protocol.ChatMessage{Role: "user", Text: "go"}, text(0)))
	st := state(protocol.AgentWorking, nil, text(7), text(8))
	st.Chat.Conversation = "d"
	m.apply(st)
	c, _ := b.host.ChatState(m.chat)
	if len(c.Turns) != 1 || !slices.Equal(shown(c.Turns[0].ResponseParts), []string{"step 0"}) {
		t.Fatalf("turns %+v", c.Turns)
	}
	if c.ActiveTurn == nil || !slices.Equal(shown(c.ActiveTurn.ResponseParts), []string{"step 7", "step 8"}) {
		t.Fatalf("active %+v", c.ActiveTurn)
	}
}
