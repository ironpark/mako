package gui

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/app/gui/i18n"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

// inLanguage sets the window's language for the test.
func inLanguage(t *testing.T, lang string) {
	t.Helper()
	was := i18n.Current()
	i18n.Set(lang)
	t.Cleanup(func() { i18n.Set(was) })
}

// A chat whose read fails keeps what was read on show, under why no more
// is, in the user's words; the read is asked again by itself, each time
// later while it keeps failing, and what it failed by goes once it lands.
func TestAChatReadThatFailsSaysWhyAndIsReadAgain(t *testing.T) {
	inLanguage(t, "en")
	var down atomic.Bool
	m, _ := fakeDaemonModel(t, func(s *transport.Stream, env *protocol.Envelope) bool {
		if env.Type() != protocol.TypeReadChat {
			return false
		}
		if down.Load() {
			return protocol.WriteError(s, env.GetId(), protocol.NodeUnreachable("Studio", protocol.ReachReply, context.DeadlineExceeded)) == nil
		}
		return s.Send(protocol.TypeChat, env.GetId(), &protocol.Chat{Supported: true, Conversation: "c",
			Messages: []*protocol.ChatMessage{{Role: "user", Text: "hello there"}}}) == nil
	})
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s", Agent: "claude", NodeId: "local", State: protocol.StateRunning}})
	posted := make(chan func(), 4)
	m.post = func(fn func()) { posted <- fn }
	state := m.chatState("s")
	read := func() chatResult {
		t.Helper()
		m.loadChat("s", state)
		select {
		case landed := <-posted:
			landed()
		case <-time.After(10 * time.Second):
			t.Fatal("the read never landed")
		}
		return signal.Peek(state.result)
	}

	if got := read(); got.Err != "" || len(got.Chat.GetMessages()) != 1 {
		t.Fatalf("the chat as first read: %+v", got)
	}
	state.follow.on, state.follow.polled = true, time.Now() // followed, and read just now
	if pollChat(state) {
		t.Fatal("a followed chat just read is due again")
	}

	down.Store(true)
	got := read()
	if got.Err != "Studio did not answer in time." || len(got.Chat.GetMessages()) != 1 || !got.Loaded {
		t.Fatalf("after a read that failed: %q over %d messages", got.Err, len(got.Chat.GetMessages()))
	}
	// Followed or not, it is read again: soon at first, then later.
	if pollChat(state) {
		t.Fatal("the read that failed is asked again at once")
	}
	first := time.Until(state.retryAt)
	state.retryAt = time.Now()
	if !pollChat(state) {
		t.Fatal("the read that failed is not asked again when its wait is over")
	}
	read()
	if second := time.Until(state.retryAt); second <= first {
		t.Fatalf("the second failure waits %v, no longer than the first's %v", second, first)
	}

	down.Store(false)
	if got := read(); got.Err != "" || len(got.Chat.GetMessages()) != 1 {
		t.Fatalf("after the node answers again: %+v", got)
	}
	if state.failed != 0 || pollChat(state) {
		t.Fatalf("a chat read again is still failing: %d failures", state.failed)
	}
}

// The wait before a failed read is asked again grows from the poll's own
// pace to the pace of a followed chat's, and no further.
func TestChatRetryWait(t *testing.T) {
	last := time.Duration(0)
	for failed := 1; failed <= 40; failed++ {
		wait := chatRetryWait(failed)
		if wait < chatPollInterval || wait > watchedPollInterval || wait < last {
			t.Fatalf("after %d failures the wait is %v, after one fewer %v", failed, wait, last)
		}
		last = wait
	}
	if got := chatRetryWait(1); got != chatPollInterval {
		t.Fatalf("the first wait is %v, want the poll's %v", got, chatPollInterval)
	}
	if last != watchedPollInterval {
		t.Fatalf("the wait ends at %v, want %v", last, watchedPollInterval)
	}
}

// Why a request to a node failed is said in the user's language where the
// failure is one a front-end knows, as it reads it from a daemon: by its
// code, whatever the daemon's own English. A deadline of the front-end's
// own is the daemon not answering, and one a daemon speaks of is its to say.
func TestNodeErrSaysWhatAFrontEndKnows(t *testing.T) {
	fromDaemon := func(err error) error { // as transport.Reply reads it
		ce, _ := errors.AsType[*protocol.CodedError](err)
		return &protocol.CodedError{Code: ce.Code, Message: protocol.RemoteMessage(ce.Message), Args: ce.Args}
	}
	// A dial over several networks joins what each said to what ended them.
	refused := errors.Join(errors.New("lan: connection refused"), errors.New("i2p: no tunnel"), errors.New("lan: connection refused"))
	late := errors.Join(context.DeadlineExceeded, errors.New("lan: connection refused"))
	for _, tc := range []struct {
		err    error
		en, ko string
	}{
		{fromDaemon(protocol.NodeUnreachable("Studio", protocol.ReachReply, context.DeadlineExceeded)),
			"Studio did not answer in time.", "Studio 노드가 제시간에 응답하지 않았습니다."},
		{fromDaemon(protocol.NodeUnreachable("Studio", protocol.ReachLink, context.DeadlineExceeded)),
			"Could not connect to Studio in time.", "Studio 노드에 제시간에 연결하지 못했습니다."},
		{fromDaemon(protocol.NodeUnreachable("Studio", protocol.ReachStream, context.DeadlineExceeded)),
			"The connection to Studio is not responding.", "Studio 노드와의 연결이 응답하지 않습니다."},
		{fromDaemon(protocol.NodeUnreachable("Studio", protocol.ReachLink, refused)),
			"Could not connect to Studio. (lan: connection refused; i2p: no tunnel)",
			"Studio 노드에 연결하지 못했습니다. (lan: connection refused; i2p: no tunnel)"},
		{fromDaemon(protocol.NodeUnreachable("Studio", protocol.ReachLink, late)), // time ran out, whatever else was said
			"Could not connect to Studio in time.", "Studio 노드에 제시간에 연결하지 못했습니다."},
		{fromDaemon(protocol.NodeUnreachable("Studio", "a stage to come", context.DeadlineExceeded)),
			"Could not reach Studio.", "Studio 노드에 닿지 못했습니다."},
		{fmt.Errorf("read chat: %w", context.DeadlineExceeded),
			"The daemon did not answer in time.", "데몬이 제시간에 응답하지 않았습니다."},
		{fromDaemon(&protocol.CodedError{Message: `unknown session "s"`}),
			`remote: unknown session "s"`, `remote: unknown session "s"`},
	} {
		for lang, want := range map[string]string{"en": tc.en, "ko": tc.ko} {
			inLanguage(t, lang)
			if got := nodeErr(tc.err); got != want {
				t.Errorf("in %s, %q is said %q, want %q", lang, tc.err, got, want)
			}
		}
	}
	// Every sentence takes the node's name, in each language.
	inLanguage(t, "ko")
	for _, stage := range []string{protocol.ReachLink, protocol.ReachTrust, protocol.ReachStream, protocol.ReachReply, "other"} {
		for _, cause := range []error{context.DeadlineExceeded, errors.New("why")} {
			if said := unreachedText("Studio", stage, protocol.BriefCause(cause)); !strings.Contains(said, "Studio") || strings.Contains(said, "%!") {
				t.Errorf("stage %s by %v is said %q", stage, cause, said)
			}
		}
	}
}
