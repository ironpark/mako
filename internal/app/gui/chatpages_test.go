package gui

import (
	"fmt"
	"strings"
	"sync"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// Pages joined read as one read would: a result the newer page begins with
// goes on the call in the older one, which is left as it was.
func TestJoinChatPutsResultsOnTheirCalls(t *testing.T) {
	call := &protocol.ChatMessage{Role: "tool", Id: "t1", Tool: "Bash", Pending: true, At: 1000}
	older := []*protocol.ChatMessage{{Role: "user", Text: "hi"}, call}
	newer := []*protocol.ChatMessage{
		{Role: "tool", Id: "t1", Text: "ok", Output: true, ExitCode: new(int32(2)), At: 2500},
		{Role: "assistant", Text: "done"},
	}
	got := joinChat(older, newer)
	if len(got) != 3 || got[1].GetResult() != "ok" || got[1].GetPending() || got[2].GetText() != "done" {
		t.Fatalf("joined %v", got)
	}
	if got[1].ExitCode == nil || got[1].GetExitCode() != 2 || got[1].GetTook() != 1500 {
		t.Fatalf("the call ended %v after %dms, want exit 2 after 1500ms", got[1].ExitCode, got[1].GetTook())
	}
	if call.GetResult() != "" || !call.GetPending() {
		t.Fatal("changed the older page's call")
	}
}

// The latest may move on past an older page while that page is read: what
// came between is read once it lands, or once a quiet chat is read again
// if that failed, so that no message is missing from between them.
func TestOlderPageMeetsALatestThatMovedOn(t *testing.T) {
	for _, gapFails := range []bool{false, true} {
		t.Run(fmt.Sprintf("gapFails=%v", gapFails), func(t *testing.T) {
			var mu sync.Mutex
			start, end, digest := 10, 15, uint64(1)
			gaps := 0
			page := make(chan struct{})
			m, run := answeredModel(t, func(env *protocol.Envelope, reply func(protocol.Type, proto.Message)) {
				r := env.GetReadChat()
				if r == nil {
					return
				}
				chat := func(lo, hi int) *protocol.Chat {
					c := &protocol.Chat{Supported: true, Conversation: "c", Start: int64(lo)}
					for i := lo; i < hi; i++ {
						text := string(rune('A' + i))
						c.Messages = append(c.Messages, &protocol.ChatMessage{Role: "user", Id: text, Text: text})
					}
					return c
				}
				if r.GetBefore() > 0 && r.GetAfter() == 0 {
					<-page
					reply(protocol.TypeChat, chat(5, int(r.GetBefore())))
					return
				}
				mu.Lock()
				defer mu.Unlock()
				if r.GetAfter() > 0 {
					if gaps++; gapFails && gaps == 1 {
						reply(protocol.TypeError, &protocol.Error{Message: "the node is busy"})
						return
					}
					reply(protocol.TypeChat, chat(int(r.GetAfter()), int(r.GetBefore())))
					return
				}
				if r.GetSeen() == digest {
					reply(protocol.TypeChat, &protocol.Chat{Supported: true, Unchanged: true})
					return
				}
				c := chat(start, end)
				c.Digest = digest
				reply(protocol.TypeChat, c)
			})
			signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", NodeId: "local", State: protocol.StateRunning}})
			st := m.chatState("s")
			still := func() bool { return !st.loading && !st.paging }
			m.loadChat("s", st)
			run("the latest", still)

			m.loadOlder("s", st)
			mu.Lock()
			start, end, digest = 14, 20, 2
			mu.Unlock()
			m.loadChat("s", st)
			run("the latest, moved on", func() bool { return !st.loading })
			close(page)
			run("the page and the gap", still)
			if gapFails {
				m.loadChat("s", st)
				run("a poll of the quiet chat", still)
			}

			var shown strings.Builder
			for _, msg := range loadedMessages(st) {
				shown.WriteString(msg.GetText())
			}
			if got, want := shown.String(), "FGHIJKLMNOPQRST"; got != want {
				t.Fatalf("shown %q, want %q", got, want)
			}
		})
	}
}
