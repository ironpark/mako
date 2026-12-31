package gui

import (
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A conversation of another node shows by its end first and is read again
// at once for the rest. Until that comes nothing is read from further back,
// and a message sent waits to be told from what the log had before it.
func TestARemoteConversationShowsItsEndFirst(t *testing.T) {
	msg := func(text string) *protocol.ChatMessage {
		return &protocol.ChatMessage{Role: "user", Id: text, Text: text}
	}
	for _, node := range []string{"far", "local"} {
		t.Run(node, func(t *testing.T) {
			rest := make(chan struct{})
			glances, olders := make(chan bool, 8), make(chan int64, 8)
			m, run := answeredModel(t, func(a asked) {
				r := a.GetReadChat()
				if r == nil {
					return
				}
				chat := &protocol.Chat{Supported: true, Conversation: "c", Start: 40, Truncated: true}
				switch {
				case r.GetBefore() > 0:
					olders <- r.GetBefore()
					chat.Start, chat.Messages = 0, []*protocol.ChatMessage{msg("A")}
				case r.GetSeen() == 1 && r.GetPatch():
					<-rest
					glances <- r.GetGlance()
					chat.Digest, chat.Base, chat.Keep, chat.Lead = 2, 1, 1, 2
					chat.Messages = []*protocol.ChatMessage{msg("B"), msg("C"), msg("E")}
				case r.GetGlance():
					glances <- true
					chat.Digest, chat.Partial, chat.Messages = 1, true, []*protocol.ChatMessage{msg("D")}
				default:
					glances <- false
					chat.Digest, chat.Messages = 2, []*protocol.ChatMessage{msg("B"), msg("C"), msg("D"), msg("E")}
				}
				a.reply(protocol.TypeChat, chat)
			})
			signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", NodeId: node, State: protocol.StateRunning}})
			st := m.chatState("s")
			shown := func() string {
				var out strings.Builder
				for _, msg := range chatMessages(signal.Peek(st.result), signal.Peek(st.older)) {
					out.WriteString(msg.GetText())
				}
				return out.String()
			}
			m.loadChat("s", st)
			if node == "local" {
				run("the conversation", func() bool { return shown() == "BCDE" && !st.loading })
				if <-glances {
					t.Fatal("this node's own conversation was glanced at")
				}
				return
			}
			run("its end", func() bool { return shown() == "D" })
			m.loadOlder("s", st)
			if st.paging {
				t.Fatal("read from further back than an end whose start is not known")
			}
			if full, _ := chatHistoryContiguous(signal.Peek(st.result).Chat, chatPages{}); full || windowOf(signal.Peek(st.result)) != nil {
				t.Fatal("the end was taken for the whole")
			}
			close(rest)
			run("the rest", func() bool { return shown() == "BCDE" && !st.loading })
			if !<-glances || <-glances {
				t.Fatal("want one glance, then a read of the rest")
			}
			m.loadOlder("s", st)
			run("the page before", func() bool { return shown() == "ABCDE" })
			if before := <-olders; before != 40 || len(olders) != 0 {
				t.Fatalf("read before %d, want 40", before)
			}
		})
	}
}
