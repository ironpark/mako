//go:build unix

package daemon

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// joined is what a reader makes of patch and the chat it has.
func joined(t *testing.T, has, patch *protocol.Chat) []*protocol.ChatMessage {
	t.Helper()
	if patch.GetBase() == 0 {
		return patch.GetMessages()
	}
	if patch.GetBase() != has.GetDigest() {
		t.Fatalf("a patch of %d, for a reader of %d", patch.GetBase(), has.GetDigest())
	}
	old, msgs := has.GetMessages(), patch.GetMessages()
	drop, keep, lead := patch.GetDrop(), patch.GetKeep(), patch.GetLead()
	return slices.Concat(msgs[:lead], old[drop:drop+keep], msgs[lead:])
}

func sameMessages(a, b []*protocol.ChatMessage) bool { return slices.EqualFunc(a, b, sameMessage) }

// A long conversation of another node shows by its end, and the rest comes
// without the end again.
func TestALongConversationIsGlancedAtFirst(t *testing.T) {
	a := meshDaemon(t, "glance-a")
	b := meshDaemon(t, "glance-b", p2pAddr(a))
	letIn(t, b, a)
	letIn(t, a, b)
	addSessionOf(t, b, "agent", "claude")
	s, _ := b.sessions.get("agent")
	b.trackConversation(s) // as a session it starts is
	log := newClaudeLog(t, s)
	say := func(i int) {
		log.add([]string{"user", "assistant"}[i%2], fmt.Sprintf("%d: %s", i, strings.Repeat("word ", 600)))
	}
	say(0)
	waitFor(t, "the other node", func() bool { return lists(t.Context(), dialDaemon(t, a), "agent") })
	c, node := dialDaemon(t, a), b.config().NodeID
	read := func(req *protocol.ReadChat) *protocol.Chat {
		t.Helper()
		req.NodeId, req.SessionId = node, "agent"
		chat, err := c.ReadChat(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		return chat
	}

	if short := read(&protocol.ReadChat{Glance: true}); short.GetPartial() || len(short.GetMessages()) != 1 {
		t.Fatalf("a short conversation came as %d messages, partial %v; want it whole", len(short.GetMessages()), short.GetPartial())
	}
	for i := 1; i < 60; i++ {
		say(i)
	}
	part := read(&protocol.ReadChat{Glance: true})
	if n := len(part.GetMessages()); !part.GetPartial() || n == 0 || proto.Size(part) > glanceText+glanceText/2 {
		t.Fatalf("a glance of %d messages and %d bytes, partial %v", n, proto.Size(part), part.GetPartial())
	}
	say(60) // while the reader has only the end
	rest := read(&protocol.ReadChat{Seen: part.GetDigest(), Patch: true})
	whole := read(&protocol.ReadChat{})
	if rest.GetPartial() || rest.GetLead() == 0 || rest.GetKeep() != int32(len(part.GetMessages())) {
		t.Fatalf("the rest keeps %d of %d messages, with %d before them", rest.GetKeep(), len(part.GetMessages()), rest.GetLead())
	}
	if got := joined(t, part, rest); !sameMessages(got, whole.GetMessages()) || len(got) != 61 {
		t.Fatalf("the two make %d messages, want the whole's %d", len(got), len(whole.GetMessages()))
	}
	if again := read(&protocol.ReadChat{Seen: rest.GetDigest(), Patch: true}); !again.GetUnchanged() {
		t.Fatal("a reader of the whole was sent it again")
	}

	// The session's host: the end at once, of no seq to come back from,
	// then the whole.
	frames := func(req *protocol.SubscribeSession) (out []*protocol.HostState) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		enough := errors.New("enough")
		req.NodeId, req.SessionId = node, "agent"
		err := c.SubscribeSession(ctx, req, func(first *protocol.HostSubscribed, _ *protocol.HostEvent) error {
			if first.GetState() == nil {
				return nil
			}
			out = append(out, first.GetState())
			if first.GetState().GetSeq() == 0 {
				return nil
			}
			return enough
		})
		if !errors.Is(err, enough) {
			t.Fatal(err)
		}
		return out
	}
	got := frames(&protocol.SubscribeSession{ClientId: "phone", Glance: true})
	if len(got) != 2 || !got[0].GetChat().GetPartial() || got[1].GetChat().GetPartial() || !sameMessages(got[1].GetChat().GetMessages(), whole.GetMessages()) {
		t.Fatalf("the host told %d states, want a glance and the whole", len(got))
	}
	if got := frames(&protocol.SubscribeSession{ClientId: "old"}); len(got) != 1 || got[0].GetChat().GetPartial() {
		t.Fatalf("a front-end that asked for no glance got %d states", len(got))
	}
}

// A front-end that reads the conversation otherwise is told all the host
// has but that, and the events after it still apply.
func TestAHostTellsNoConversationToOneThatReadsItOtherwise(t *testing.T) {
	d := meshDaemon(t, "host")
	addSessionOf(t, d, "agent", "claude")
	s, _ := d.sessions.get("agent")
	log := newClaudeLog(t, s)
	log.add("user", "Look at the build")
	c := dialDaemon(t, d)
	other := followHost(t, c, &protocol.SubscribeSession{SessionId: "agent", ClientId: "phone"}, nil)
	other.until("the conversation", func(st *protocol.HostState) bool { return lastText(st) == "Look at the build" })
	f := followHost(t, dialDaemon(t, d), &protocol.SubscribeSession{SessionId: "agent", ClientId: "desk", NoChat: true}, nil)
	f.until("the session", func(st *protocol.HostState) bool { return st.GetInfo().GetId() == "agent" && st.GetSeq() > 0 })
	log.add("assistant", "It is green")
	other.until("the answer", func(st *protocol.HostState) bool { return lastText(st) == "It is green" })
	act(t, c, &protocol.SessionAction{SessionId: "agent", ClientId: "phone", ClientSeq: 1, Action: &protocol.SessionAction_SetDraft{SetDraft: &protocol.HostSetDraft{Text: "ship it"}}})
	st := f.until("the draft", func(st *protocol.HostState) bool { return st.GetDraft().GetText() == "ship it" })
	if st.GetChat() != nil || st.GetLive() != nil {
		t.Fatalf("told the conversation: %v", st.GetChat())
	}
	// Back from before the answer, what it missed has none of it either.
	held := f.stop()
	held.Seq--
	from := held.GetSeq() // the follower moves held on in place
	back := followHost(t, dialDaemon(t, d), &protocol.SubscribeSession{SessionId: "agent", ClientId: "desk", NoChat: true}, held)
	if st := back.until("what it missed", func(st *protocol.HostState) bool { return st.GetSeq() > from }); st.GetChat() != nil {
		t.Fatal("the conversation was replayed")
	}
}

// Whatever two reads have in common, messages alike among them, what is
// sent and what the reader has make the second.
func FuzzAPatchMakesTheWhole(f *testing.F) {
	f.Add([]byte("abcd"), []byte("bcde"), uint8(0), false)
	f.Add([]byte("abcabc"), []byte("abcabcd"), uint8(3), true)
	f.Add([]byte("aaaa"), []byte("aaaaa"), uint8(2), true)
	f.Fuzz(func(t *testing.T, before, after []byte, from uint8, partial bool) {
		chat := func(texts []byte) *protocol.Chat {
			c := &protocol.Chat{}
			for _, b := range texts {
				c.Messages = append(c.Messages, &protocol.ChatMessage{Role: "user", Text: string('a' + rune(b)%4)})
			}
			return c
		}
		base, reply := chat(before), chat(after)
		base.Digest = 7
		if partial {
			base.Partial, base.Messages = true, base.Messages[min(int(from), len(base.Messages)):]
		}
		whole := reply.GetMessages()
		patch(reply, base, 7)
		if !partial && reply.GetLead() != 0 {
			t.Fatal("a reader that glanced at nothing was sent a lead")
		}
		if got := joined(t, base, reply); !sameMessages(got, whole) {
			t.Fatalf("%q after %q came out as %d messages, want %d", after, before, len(got), len(whole))
		}
	})
}
