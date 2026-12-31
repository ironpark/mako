package gui

import (
	"context"
	"errors"
	"slices"
	"strconv"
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

// pendingMessage is a message sent and not yet in the log.
type pendingMessage struct {
	Text string
	At   time.Time
}

// sentWindow is the user messages of one read of a log's latest window. A
// window is the log's end: the log only grows, and the window's start moves
// on with it, so two windows of one log tell what the log gained between
// them by where they meet. No single message of the first does: a turn of a
// few hundred calls leaves every message of it behind, the one a message
// sent followed among them.
type sentWindow struct {
	Conversation string
	Start        int64
	Marks        []string // each user message's, told from another saying the same
	Texts        []string // what each says
}

// windowOf is the window r read, nil for a read that has none, or only the
// last of it: the rest, when it comes, is not what the log gained.
func windowOf(r chatResult) *sentWindow {
	if !r.Loaded || r.Chat == nil || r.Chat.GetPartial() {
		return nil
	}
	w := &sentWindow{Conversation: r.Chat.GetConversation(), Start: r.Chat.GetStart()}
	for _, msg := range r.Chat.GetMessages() {
		if msg.GetRole() != "user" {
			continue
		}
		w.Marks = append(w.Marks, chatMessageKey(msg)+"@"+strconv.FormatInt(msg.GetAt(), 36))
		w.Texts = append(w.Texts, strings.TrimSpace(msg.GetText()))
	}
	return w
}

// since is what now's user messages say that the log gained after w. It is
// false when the two cannot be told to be of one log: another conversation,
// or a window that does not hold what w's would leave it.
//
// Where the same words said twice leave more than one way for the windows
// to meet, the one that leaves the fewest gained is taken: a message shows
// as sent a little longer, rather than going before the log has it.
func (w *sentWindow) since(now *sentWindow) ([]string, bool) {
	if w.Conversation != now.Conversation {
		return nil, false
	}
	switch {
	case now.Start == w.Start:
		// The same window, grown.
		if len(now.Marks) < len(w.Marks) || !slices.Equal(now.Marks[:len(w.Marks)], w.Marks) {
			return nil, false
		}
		return now.Texts[len(w.Marks):], true
	case now.Start > w.Start:
		// The window moved on: it begins with what it kept of w's, which
		// may be nothing.
		for left := w.Marks; ; left = left[1:] {
			if len(left) <= len(now.Marks) && slices.Equal(now.Marks[:len(left)], left) {
				return now.Texts[len(left):], true
			}
		}
	default:
		// A window read anew may reach further back: w's are within it.
		// With none to find, what came before w is not told from what
		// came after.
		if len(w.Marks) == 0 {
			return nil, false
		}
		for at := len(now.Marks) - len(w.Marks); at >= 0; at-- {
			if slices.Equal(now.Marks[at:at+len(w.Marks)], w.Marks) {
				return now.Texts[at+len(w.Marks):], true
			}
		}
		return nil, false
	}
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
	// What the log holds as of now came before the message.
	settlePending(state)
	signal.Set(state.pending, append(slices.Clip(signal.Peek(state.pending)), pendingMessage{Text: text, At: time.Now()}))
}

// settlePending drops the messages sent that the log has now, and those
// that waited too long.
//
// The log has a message sent once it gained a user message since: each one
// gained is one message sent, the first that says it, or, saying none of
// them, as the agent may write a message down in other words, the first
// sent. What the log gained is told from the window read when a message
// was last sent or settled (sentWindow.since), which this read then is.
func settlePending(state *chatState) {
	now := windowOf(signal.Peek(state.result))
	pending := signal.Peek(state.pending)
	if len(pending) == 0 {
		state.sentSeen = now
		return
	}
	kept := slices.Clone(pending)
	if now != nil {
		gained, told := []string(nil), false
		if state.sentSeen != nil {
			gained, told = state.sentSeen.since(now)
		}
		state.sentSeen = now
		if !told {
			// Nothing to tell them from: sent before the chat was read, or
			// into a log since replaced. Only the latest messages, as many
			// as wait, can be theirs, and only by saying what they do.
			gained = now.Texts[max(len(now.Texts)-len(kept), 0):]
		}
		for _, text := range gained {
			at := slices.IndexFunc(kept, func(p pendingMessage) bool { return strings.TrimSpace(p.Text) == text })
			if at < 0 && told && len(kept) > 0 {
				at = 0
			}
			if at >= 0 {
				kept = slices.Delete(kept, at, at+1)
			}
		}
	}
	kept = slices.DeleteFunc(kept, func(p pendingMessage) bool {
		wait := pendingFor
		if strings.HasPrefix(strings.TrimSpace(p.Text), "/") {
			wait = pendingCommandFor
		}
		return time.Since(p.At) > wait
	})
	if len(kept) != len(pending) {
		signal.Set(state.pending, kept)
	}
}

// dropPending takes text off the messages sent, which it was not.
func dropPending(state *chatState, text string) {
	signal.Set(state.pending, slices.DeleteFunc(slices.Clone(signal.Peek(state.pending)), func(p pendingMessage) bool { return p.Text == text }))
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

// delivery is a message on its way to a session, and what comes of it, one
// of sent, uncertain and refused, on the UI goroutine.
type delivery struct {
	text string
	mode protocol.SubmitMode
	// clearDraft empties the draft of the session's host with it, as the
	// composer's message, which was that draft, does.
	clearDraft bool
	sent       func(hosted bool)
	// uncertain is for one that may have been taken, whatever the error
	// says: sent again, it could be typed twice.
	uncertain func(error)
	refused   func(error)
}

// deliver gives session id d's text, pasted and then Enter, through the
// session's node, which waits between the two: a program that tells a
// paste by the burst it arrives in, as Codex does on Windows, where its
// console marks no paste's end, takes an Enter right behind it as a line
// of the paste and does not submit. Sent through the terminal's own
// stream, a gap kept here could close on the way. Should the node not take
// it, it goes through the terminal as before. To a node that hosts the
// session, it goes as the host's action, taken once: tried again until the
// host answers, and through the terminal only from a host that does not
// know the action. An error returned is a message that did not go at all.
func (m *model) deliver(id string, conn *termConn, d delivery) error {
	s, ok := m.session(id)
	rpc := isOMPRPCSession(s)
	if rpc && signal.Peek(m.chatState(id).ompSteering) {
		return errors.New(T("Wait for the OMP queue action to finish."))
	}
	var enter []byte
	if conn != nil {
		enter = conn.Enter()
	}
	plain := d.mode == protocol.SubmitMode_SUBMIT_MODE_UNSPECIFIED
	if !ok || !m.link.isLinked() {
		if conn == nil || rpc || !plain {
			return errors.New("session is not connected")
		}
		return conn.SendText(d.text)
	}
	if len(enter) == 0 {
		enter = []byte{'\r'}
	}
	nodeID := m.remoteID(s.GetNodeId())
	var hosted *protocol.SessionAction
	if m.hostable(id) && (plain || m.canQueueSteerPeek(id)) {
		if d.clearDraft {
			m.sendingPrompt(m.chatState(id), d.text)
		}
		var hostKeys []byte
		if plain {
			hostKeys = enter
		}
		hosted = &protocol.SessionAction{
			NodeId: nodeID, SessionId: id, ClientId: hostClient.id, ClientSeq: hostClient.seq.Add(1),
			Action: &protocol.SessionAction_SendPrompt{SendPrompt: &protocol.HostSendPrompt{
				Text:       d.text,
				Keys:       hostKeys,
				ClearDraft: d.clearDraft,
				SubmitMode: d.mode,
			}},
		}
	}
	dial := m.hostDialer()
	prev, done := submitAfter(id)
	// lost says the node may have taken it, its answer lost on the way.
	send := func() (lost bool, err error) {
		// One message at a time, in the order sent.
		defer submitDone(id, done)
		<-prev
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if hosted != nil {
			_, err := sendHostAction(ctx, dial, hosted)
			return false, err
		}
		c, err := m.link.client(ctx)
		if err != nil {
			return false, err
		}
		req := &protocol.Send{NodeId: nodeID, SessionId: id, Text: d.text, SubmitMode: d.mode}
		if plain {
			req.Keys = enter
		}
		_, err = c.Send(ctx, req)
		_, answered := errors.AsType[*protocol.CodedError](err)
		return err != nil && !answered && !client.Unreachable(err), err
	}
	finish := func(lost bool, err error) {
		switch {
		case err == nil:
			d.sent(hosted != nil)
		case isDeliveryUncertain(err):
			// Uncertain delivery after provider write or lost remote reply:
			// never fall back to PTY or restore the prompt as unsent (risks
			// duplicate submission).
			d.uncertain(err)
		case plain && !rpc && !lost && (hosted == nil || protocol.HasCode(err, protocol.CodeUnsupported)):
			if conn == nil {
				d.refused(err)
				return
			}
			if ferr := conn.SendText(d.text); ferr != nil {
				d.refused(ferr)
			}
		case protocol.HasCode(err, protocol.CodeNotTaken) || protocol.HasCode(err, protocol.CodeUnsupported) ||
			(hosted == nil && !plain && !client.Unreachable(err)):
			d.refused(err)
		default:
			// Lost on the way, after the host may have taken it: not sent
			// again by another way, which could type it twice.
			d.uncertain(err)
		}
	}
	if post := m.post; post != nil {
		// Whatever becomes of the view it was sent from, as an inbox card,
		// which goes as its session is answered.
		go func() {
			lost, err := send()
			post(func() { finish(lost, err) })
		}()
		return nil
	}
	signal.Async(send, finish)
	return nil
}

// submitWithMode delivers the composer's message msg, made of draft, to
// session id, and empties the draft its host keeps.
func (m *model) submitWithMode(id string, conn *termConn, draft string, msg sentMessage, mode protocol.SubmitMode) error {
	state := m.chatState(id)
	return m.deliver(id, conn, delivery{
		text: msg.text, mode: mode, clearDraft: true,
		sent: func(hosted bool) {
			if !hosted {
				return
			}
			state.host.setSendNote("")
			if draft != "" && draft != msg.text && state.host.host.GetClientId() != hostClient.id &&
				state.host.host.GetText() == draft && m.composerDraft(id) == "" && !state.host.flying {
				m.commitDraft(id, state, "")
			}
		},
		uncertain: func(err error) { state.host.setSendNote(deliveryUncertain(err)) },
		refused:   func(err error) { m.promptRefused(id, msg, err) },
	})
}

// deliveryUncertain says a message may not have been sent, and why.
func deliveryUncertain(err error) string {
	return Tf("The message may not have been sent: %s", err.Error())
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
	dropPending(state, msg.text)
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
