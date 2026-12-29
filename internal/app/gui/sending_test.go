package gui

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// sentLog is an agent's log as the daemon reads it for a chat: its
// messages, each record 10 bytes long, and the window a read gives of
// them, which begins at a record and ends with the log.
type sentLog struct {
	msgs  []*protocol.ChatMessage
	start int // the first message of the window
}

func (l *sentLog) say(role, text string, at int64) {
	l.msgs = append(l.msgs, &protocol.ChatMessage{Role: role, Text: text, At: at})
}

func (l *sentLog) read(state *chatState) {
	signal.Set(state.result, chatResult{Loaded: true, Chat: &protocol.Chat{
		Supported: true, Conversation: "c", Start: int64(l.start) * 10,
		Messages: slices.Clone(l.msgs[l.start:]),
	}})
	settlePending(state)
}

func sentTexts(state *chatState) []string {
	var out []string
	for _, p := range signal.Peek(state.pending) {
		out = append(out, p.Text)
	}
	return out
}

// A message sent after a long turn goes once the log has it, though the
// window, moving on with the log, has left behind every message it held
// when the message was sent: the message it followed among them.
func TestASentMessageGoesThoughItsTurnLeftTheWindow(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	state := m.chatState("s")
	log := &sentLog{}
	log.say("user", "look into it", 1)
	for i := range 150 {
		log.say("tool", fmt.Sprint("call ", i), int64(2+i))
	}
	log.read(state)
	m.notePending("s", "now fix it")

	log.say("user", "now fix it", 500)
	for i := range 60 {
		log.say("tool", fmt.Sprint("fix ", i), int64(501+i))
	}
	log.start = 40 // the window kept the latest messages: the turn's own went
	log.read(state)
	if got := sentTexts(state); len(got) != 0 {
		t.Fatalf("the log has the message, and it still shows as sent: %q", got)
	}
}

// The window moving on is not the log having the message: one the agent
// has not taken up yet waits, however far its turn goes.
func TestASentMessageWaitsWhileTheLogOnlyGrows(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	state := m.chatState("s")
	log := &sentLog{}
	log.say("user", "look into it", 1)
	log.say("assistant", "looking", 2)
	log.read(state)
	m.notePending("s", "and the tests")

	for round := range 5 {
		for i := range 80 {
			log.say("tool", fmt.Sprint("call ", round, i), int64(10+round*100+i))
		}
		log.start = len(log.msgs) - 60
		log.read(state)
		if got := sentTexts(state); !slices.Equal(got, []string{"and the tests"}) {
			t.Fatalf("round %d: the agent has not taken the message up, pending %q", round, got)
		}
	}
	log.say("user", "and the tests", 900)
	log.read(state)
	if got := sentTexts(state); len(got) != 0 {
		t.Fatalf("the log has the message, pending %q", got)
	}
}

// The same words sent twice are two messages: the log's having the first
// is not its having the second.
func TestTheSameWordsSentTwiceAreLoggedTwice(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	state := m.chatState("s")
	log := &sentLog{}
	log.say("user", "start", 0)
	log.read(state)
	m.notePending("s", "continue")
	m.notePending("s", "continue")
	log.say("user", "continue", 0)
	log.read(state)
	if got := sentTexts(state); !slices.Equal(got, []string{"continue"}) {
		t.Fatalf("one of the two is logged, pending %q", got)
	}
	log.say("assistant", "ok", 0)
	log.say("user", "continue", 0)
	log.read(state)
	if got := sentTexts(state); len(got) != 0 {
		t.Fatalf("both are logged, pending %q", got)
	}
}

// A message sent before the chat was read has nothing to be told from: it
// is in when the latest message says it, and else follows what the first
// read finds.
func TestAMessageSentBeforeTheChatWasRead(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	state := m.chatState("s")
	log := &sentLog{}
	log.say("user", "yes", 1)
	log.say("assistant", "done", 2)

	m.notePending("s", "then this")
	log.read(state)
	if got := sentTexts(state); !slices.Equal(got, []string{"then this"}) {
		t.Fatalf("the log had other messages only, pending %q", got)
	}
	log.say("user", "then this", 3)
	log.read(state)
	if got := sentTexts(state); len(got) != 0 {
		t.Fatalf("the log has the message, pending %q", got)
	}

	// One the first read already finds.
	state = m.chatState("s2")
	m.notePending("s2", "then this")
	log.read(state)
	if got := sentTexts(state); len(got) != 0 {
		t.Fatalf("the first read found the message, pending %q", got)
	}
}

// A conversation begun anew, as one cleared is, is another log: what the
// message was told from is gone, and it is told from the new log as read.
func TestASentMessageOutlivesItsConversation(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	state := m.chatState("s")
	read := func(conv string, texts ...string) {
		var msgs []*protocol.ChatMessage
		for _, text := range texts {
			msgs = append(msgs, &protocol.ChatMessage{Role: "user", Text: text})
		}
		signal.Set(state.result, chatResult{Loaded: true, Chat: &protocol.Chat{Supported: true, Conversation: conv, Messages: msgs}})
		settlePending(state)
	}
	read("one", "a", "b")
	m.notePending("s", "c")
	read("two", "summary of a and b")
	if got := sentTexts(state); !slices.Equal(got, []string{"c"}) {
		t.Fatalf("the new conversation does not say it yet, pending %q", got)
	}
	read("two", "summary of a and b", "c")
	if got := sentTexts(state); len(got) != 0 {
		t.Fatalf("the new conversation has the message, pending %q", got)
	}
}

// FuzzSentMessagesSettle drives a chat's log and the windows read of it:
// messages sent at any time and taken up by the agent in the order sent,
// while the log grows, its window moves on, and a read anew reaches as far
// back as it will. A message sent never goes before the log has it; and one
// whose record a read holds goes with that read, where records can be told
// apart.
func FuzzSentMessagesSettle(f *testing.F) {
	f.Add([]byte{0, 3, 0, 1, 4, 2, 4})
	f.Add([]byte{1, 3, 1, 1, 1, 1, 2, 4, 0, 3, 4, 5, 4})
	f.Add([]byte{2, 0, 0, 3, 3, 4, 5, 4, 1, 4, 5, 4, 1, 4})
	f.Add([]byte{3, 1, 1, 1, 3, 2, 2, 6, 4, 13, 4, 5, 20, 5, 4})
	f.Add([]byte{0, 3, 3, 3, 5, 2, 2, 4, 5, 5, 2, 2, 2, 4})
	f.Fuzz(func(t *testing.T, ops []byte) {
		if len(ops) == 0 {
			return
		}
		t.Setenv("MAKO_HOME", t.TempDir())
		m := newModel(config.Default(), "")
		state := m.chatState("s")
		// The first byte says how well a record tells itself from another:
		// by when it was written, and by words no other says.
		timed, distinct := ops[0]&1 != 0, ops[0]&2 != 0
		log := &sentLog{}
		clock := int64(0)
		at := func() int64 {
			if !timed {
				return 0
			}
			clock++
			return clock
		}
		type sent struct {
			text   string
			record int // where the log has it, -1 while it has not
		}
		var all []*sent   // in the order sent
		taken := 0        // how many of them the agent took up
		backward := false // a read reached further back than the one before
		words := []string{"yes", "continue", "ok"}
		log.say("user", "begin", at())
		log.read(state)
		for i, op := range ops[1:] {
			switch op % 7 {
			case 0: // the agent goes on with its turn
				log.say("tool", fmt.Sprint("call ", i), at())
			case 1:
				log.say("assistant", fmt.Sprint("reply ", i), at())
			case 2: // the window moves on, by a message
				if log.start < len(log.msgs)-1 {
					log.start++
				}
			case 3: // a message is sent
				text := words[i%len(words)]
				if distinct {
					text = fmt.Sprint("message ", i)
				}
				m.notePending("s", text)
				all = append(all, &sent{text: text, record: -1})
			case 4: // the chat is read
				log.read(state)
			case 5: // the agent takes up the next message sent
				if taken < len(all) {
					all[taken].record = len(log.msgs)
					log.say("user", all[taken].text, at())
					taken++
				}
			case 6: // a read anew, which reaches as far back as it will
				before := log.start
				log.start = int(op/7) % len(log.msgs)
				backward = backward || log.start < before
				log.read(state)
			}
			shown := sentTexts(state)
			sentOf, loggedOf, shownOf := map[string]int{}, map[string]int{}, map[string]int{}
			for _, s := range all {
				sentOf[s.text]++
				if s.record >= 0 {
					loggedOf[s.text]++
				}
			}
			for _, text := range shown {
				shownOf[text]++
			}
			for text, n := range sentOf {
				if shownOf[text] > n {
					t.Fatalf("op %d: %q shows as sent %d times, sent %d", i, text, shownOf[text], n)
				}
				// A read that reaches back past what was read before cannot
				// tell the same words said before from those said since.
				if gone := n - shownOf[text]; gone > loggedOf[text] && (distinct || !backward) {
					t.Fatalf("op %d: %d of %q went, and the log has %d (showing %q)", i, gone, text, loggedOf[text], shown)
				}
			}
			if op%7 != 4 && op%7 != 6 || !timed || !distinct || backward {
				continue
			}
			for _, s := range all {
				if s.record >= log.start && shownOf[s.text] > 0 {
					t.Fatalf("op %d: the read holds %q, record %d of a window from %d, and it shows as sent", i, s.text, s.record, log.start)
				}
			}
		}
	})
}

func TestIsDeliveryUncertainAndMayHaveSentForNodeUnreachable(t *testing.T) {
	replyErr := protocol.NodeUnreachable("Studio", protocol.ReachReply, context.DeadlineExceeded)
	if !isDeliveryUncertain(replyErr) {
		t.Fatalf("isDeliveryUncertain(ReachReply) = false, want true")
	}
	if !mayHaveSent(replyErr) {
		t.Fatalf("mayHaveSent(ReachReply) = false, want true")
	}
	for _, stage := range []string{protocol.ReachLink, protocol.ReachTrust, protocol.ReachStream} {
		err := protocol.NodeUnreachable("Studio", stage, context.DeadlineExceeded)
		if isDeliveryUncertain(err) {
			t.Fatalf("isDeliveryUncertain(%s) = true, want false", stage)
		}
		if mayHaveSent(err) {
			t.Fatalf("mayHaveSent(%s) = true, want false", stage)
		}
	}
}

func TestSentWindowRejectsEmptyToNamedConversationChange(t *testing.T) {
	prev := &sentWindow{Conversation: "", Start: 0, Marks: []string{"m1@1"}, Texts: []string{"hello"}}
	now := &sentWindow{Conversation: "conv-1", Start: 20, Marks: []string{"m2@2"}, Texts: []string{"other"}}
	if gained, told := prev.since(now); told || len(gained) != 0 {
		t.Fatalf("since(\"\" -> \"conv-1\") = (%q, %v), want (nil, false)", gained, told)
	}
}

func TestClearChatTranscriptResetsRetryAndSentWindow(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	state := m.chatState("s")
	state.sentSeen = &sentWindow{Conversation: "c", Start: 10}
	state.failed = 3
	state.retryAt = chatNow().Add(chatPollInterval)
	clearChatTranscript(state)
	if state.sentSeen != nil || state.failed != 0 || !state.retryAt.IsZero() {
		t.Fatalf("clearChatTranscript left stale state: sentSeen=%v failed=%d retryAt=%v", state.sentSeen, state.failed, state.retryAt)
	}
}
