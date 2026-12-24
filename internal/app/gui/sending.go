package gui

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A message sent from the composer shows in the feed at once, faded, as
// sent: the agent writes it to its log only as it takes it up, which may
// be a while when it is at work. It goes once the log has it, and the
// agent's own record of it stands in its place; or, as a command the
// agent does not log, once a while has passed.

// pendingMessage is a message sent and not yet in the log. It is in the
// log once the log says it after the user message that was the latest
// when it was sent, After's Occurrence-th of that key (none for ""), or
// has more user messages there than Ahead, those sent before it and still
// waiting then, which come first.
type pendingMessage struct {
	Text       string
	After      string
	Occurrence int
	Ahead      int
	At         time.Time
}

// pendingFor is how long a message sent waits for the log, a command less
// long: one that only changes the agent's settings is not logged.
const (
	pendingFor        = 2 * time.Minute
	pendingCommandFor = 10 * time.Second
)

// notePending keeps text as sent to session id, to show until the log has
// it.
func (m *model) notePending(id, text string) {
	if strings.TrimSpace(text) == "" {
		return
	}
	// OMP's native snapshots show messages until the transcript records them.
	// A second, text-matched echo would survive removing or restoring a queue item.
	if s, _ := m.session(id); isOMPRPCSession(s) {
		return
	}
	state := m.chatState(id)
	settlePending(state)
	after, occurrence := latestUser(loadedMessages(state))
	pending := signal.Peek(state.pending)
	signal.Set(state.pending, append(pending, pendingMessage{Text: text, After: after, Occurrence: occurrence, Ahead: len(pending), At: time.Now()}))
}

// loadedMessages are the messages of the session's chat as read.
func loadedMessages(state *chatState) []*protocol.ChatMessage {
	return chatMessages(signal.Peek(state.result), signal.Peek(state.older))
}

// latestUser is the key of the latest user message of messages, and which
// of the user messages of that key it is, from 1.
func latestUser(messages []*protocol.ChatMessage) (string, int) {
	key := ""
	for _, message := range slices.Backward(messages) {
		if message.GetRole() == "user" {
			key = chatMessageKey(message)
			break
		}
	}
	if key == "" {
		return "", 0
	}
	n := 0
	for _, msg := range messages {
		if msg.GetRole() == "user" && chatMessageKey(msg) == key {
			n++
		}
	}
	return key, n
}

// usersAfter counts the user messages of messages after p's anchor, and
// reports whether one of them says what p does.
func usersAfter(messages []*protocol.ChatMessage, p pendingMessage) (int, bool) {
	start, seen := 0, 0
	if p.After != "" {
		start = -1
		for i, msg := range messages {
			if msg.GetRole() == "user" && chatMessageKey(msg) == p.After {
				if seen++; seen == p.Occurrence {
					start = i + 1
					break
				}
			}
		}
		if start < 0 {
			return 0, false // the anchor is not read yet, or gone
		}
	}
	n, said := 0, false
	want := strings.TrimSpace(p.Text)
	for _, msg := range messages[start:] {
		if msg.GetRole() == "user" {
			n++
			said = said || strings.TrimSpace(msg.GetText()) == want
		}
	}
	return n, said
}

// settlePending drops the messages sent that the log has now, and those
// that waited too long.
func settlePending(state *chatState) {
	pending := signal.Peek(state.pending)
	if len(pending) == 0 {
		return
	}
	messages := loadedMessages(state)
	var kept []pendingMessage
	for _, p := range pending {
		n, said := usersAfter(messages, p)
		wait := pendingFor
		if strings.HasPrefix(strings.TrimSpace(p.Text), "/") {
			wait = pendingCommandFor
		}
		if said || n > p.Ahead || time.Since(p.At) > wait {
			continue
		}
		kept = append(kept, p)
	}
	if len(kept) != len(pending) {
		signal.Set(state.pending, kept)
	}
}

// pendingTurns are the turns of the messages sent and not yet logged, at
// the foot of the feed.
func pendingTurns(pending []pendingMessage) []chatTurnItem {
	out := make([]chatTurnItem, len(pending))
	for i, p := range pending {
		out[i] = chatTurnItem{
			Key:      "sent:" + p.At.Format(time.RFC3339Nano),
			Messages: []*protocol.ChatMessage{{Role: "user", Text: p.Text}},
			Sending:  true,
		}
	}
	return out
}

// submit gives session id text as its composer does, pasted and then
// Enter, through the session's node, which waits between the two: a
// program that tells a paste by the burst it arrives in, as Codex does on
// Windows, where its console marks no paste's end, takes an Enter right
// behind it as a line of the paste and does not submit. Sent through the
// terminal's own stream, a gap kept here could close on the way. Should
// the node not take it, it goes through the terminal as before. To a node
// that hosts the session, it goes as the host's action, taken once, and
// empties the draft there too: tried again until the host answers, and
// through the terminal only from a host that does not know the action.
func (m *model) submitWithMode(id string, conn *termConn, draft string, msg sentMessage, mode protocol.SubmitMode) error {
	text := msg.text
	s, ok := m.session(id)
	rpc := isOMPRPCSession(s)
	if rpc && signal.Peek(m.chatState(id).ompSteering) {
		return errors.New(T("Wait for the OMP queue action to finish."))
	}
	var enter []byte
	if conn != nil {
		enter = conn.Enter()
	}
	if !ok || !m.link.isLinked() {
		if conn == nil || rpc || mode != protocol.SubmitMode_SUBMIT_MODE_UNSPECIFIED {
			return errors.New("session is not connected")
		}
		return conn.SendText(text)
	}
	if len(enter) == 0 {
		enter = []byte{'\r'}
	}
	nodeID := m.remoteID(s.GetNodeId())
	var hosted *protocol.SessionAction
	if m.hostable(id) && (mode == protocol.SubmitMode_SUBMIT_MODE_UNSPECIFIED || m.canQueueSteerPeek(id)) {
		state := m.chatState(id)
		m.sendingPrompt(state, text)
		var hostKeys []byte
		if mode == protocol.SubmitMode_SUBMIT_MODE_UNSPECIFIED {
			hostKeys = enter
		}
		hosted = &protocol.SessionAction{
			NodeId: nodeID, SessionId: id, ClientId: hostClient.id, ClientSeq: hostClient.seq.Add(1),
			Action: &protocol.SessionAction_SendPrompt{SendPrompt: &protocol.HostSendPrompt{
				Text:       text,
				Keys:       hostKeys,
				ClearDraft: true,
				SubmitMode: mode,
			}},
		}
	}
	dial := m.hostDialer()
	prev, done := submitAfter(id)
	signal.Async(func() (struct{}, error) {
		// One message at a time, in the order sent.
		defer submitDone(id, done)
		<-prev
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if hosted != nil {
			_, err := sendHostAction(ctx, dial, hosted)
			return struct{}{}, err
		}
		c, err := m.link.client(ctx)
		if err != nil {
			return struct{}{}, err
		}
		req := &protocol.Send{NodeId: nodeID, SessionId: id, Text: text, SubmitMode: mode}
		if mode == protocol.SubmitMode_SUBMIT_MODE_UNSPECIFIED {
			req.Keys = enter
		}
		_, err = c.Send(ctx, req)
		return struct{}{}, err
	}, func(_ struct{}, err error) {
		switch {
		case err == nil:
			if hosted != nil {
				state := m.chatState(id)
				state.host.setSendNote("")
				if draft != "" && draft != text && state.host.host.GetClientId() != hostClient.id &&
					state.host.host.GetText() == draft && m.composerDraft(id) == "" && !state.host.flying {
					m.commitDraft(id, state, "")
				}
			}
		case protocol.HasCode(err, protocol.CodeDeliveryUncertain):
			// Uncertain delivery after provider write: never fall back to PTY
			// or restore the prompt as unsent (risks duplicate submission).
			m.chatState(id).host.setSendNote(Tf("The message may not have been sent: %s", err.Error()))
		case mode == protocol.SubmitMode_SUBMIT_MODE_UNSPECIFIED && !rpc && (hosted == nil || protocol.HasCode(err, protocol.CodeUnsupported)):
			if conn == nil {
				m.promptRefused(id, msg, err)
				return
			}
			if ferr := conn.SendText(text); ferr != nil {
				m.promptRefused(id, msg, ferr)
			}
		case protocol.HasCode(err, protocol.CodeNotTaken) || protocol.HasCode(err, protocol.CodeUnsupported) ||
			(hosted == nil && mode != protocol.SubmitMode_SUBMIT_MODE_UNSPECIFIED && !client.Unreachable(err)):
			m.promptRefused(id, msg, err)
		default:
			// Lost on the way, after the host may have taken it: not sent
			// again by another way, which could type it twice.
			m.chatState(id).host.setSendNote(Tf("The message may not have been sent: %s", err.Error()))
		}
	})
	return nil
}

// sentMessage is a message as it was sent, and what it was made of: the
// words written and the files they went with.
type sentMessage struct {
	text   string
	prompt string
	files  takenFiles
}

// promptRefused says why session id's host refused msg, takes it off the
// messages sent, and gives it back to the composer to be sent again: its
// files, and its words if none have been written since.
func (m *model) promptRefused(id string, msg sentMessage, err error) {
	state := m.chatState(id)
	state.host.setSendNote(Tf("The message was not sent: %s", err.Error()))
	signal.Set(state.pending, slices.DeleteFunc(slices.Clone(signal.Peek(state.pending)), func(p pendingMessage) bool { return p.Text == msg.text }))
	if !state.host.flying {
		state.host.hostText = state.host.host.GetText()
		if state.host.host != nil {
			state.host.base, state.host.known = state.host.hostText, true
		}
	}
	state.putBack(msg.files)
	if m.composerDraft(id) == "" {
		m.composerRestored(state, msg.prompt)
		m.setComposerDraft(id, msg.prompt)
	}
}

// submitted is, for each session sent to, what closes once the last
// message sent to it has gone, which the next waits for.
var submitted = struct {
	sync.Mutex
	last map[string]chan struct{}
}{last: map[string]chan struct{}{}}

// submitAfter is what a message to session id waits for, closed when the
// one before it has gone, and what it closes when it has.
func submitAfter(id string) (prev <-chan struct{}, done chan struct{}) {
	submitted.Lock()
	defer submitted.Unlock()
	done = make(chan struct{})
	p, ok := submitted.last[id]
	if !ok {
		p = make(chan struct{})
		close(p)
	}
	submitted.last[id] = done
	return p, done
}

// submitDone lets the message after the one done go, and forgets the
// session's turn if none waits.
func submitDone(id string, done chan struct{}) {
	close(done)
	submitted.Lock()
	if submitted.last[id] == done {
		delete(submitted.last, id)
	}
	submitted.Unlock()
}
