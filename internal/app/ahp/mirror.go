package ahp

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/gosuda/go-ahp/host"
	"github.com/microsoft/agent-host-protocol/clients/go/ahptypes"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// A session's conversation, as its host has it, is its latest messages:
// a user's message, then what the agent did of it, its text and its tool
// calls. Each user message starts a turn of the AHP chat, and what
// follows it are the turn's parts. A turn ends when the next starts, or
// when the agent is no longer at work. Parts only grow: text that grows is
// sent as a delta, a call that ends as its completion. A pending approval
// is a tool call that waits for a client's confirmation.

// approvalPrefix marks the tool calls that are approvals: the rest of the
// ID is the approval's.
const approvalPrefix = "approval:"

// secretPrefix marks the tool call that says the session waits for a
// secret given in a Mako window: the rest of the ID is the approval's. It
// is shown running, with nothing to confirm, and answers nothing.
const secretPrefix = "secret:"

// queuedPrefix marks the chat's queued messages that are prompts of the
// session's queue, the one every front-end of the session shares: the rest
// of the ID is the prompt's (HostQueued.id).
const queuedPrefix = "queued:"

// goneMax bounds the prompts kept that left the session's queue after a
// turn was started from them, until the turn claims its prompt.
const goneMax = 32

// resultMax bounds the result of a tool call sent.
const resultMax = 8 << 10

// clientTurnWait is how long a turn a client started waits, the agent idle,
// for its message to show in the log before it is ended empty.
const clientTurnWait = 20 * time.Second

// defaultTurnEndGrace is how long an active turn stays open after a live
// HostEvent_Info moves the agent out of work so a trailing HostEvent_Chat
// flushing final assistant text or tool results is not dropped.
const defaultTurnEndGrace = 250 * time.Millisecond

// defaultSecretAnswerWait is how long a secret notice whose request left
// the session's info stays open, live, for the host's event of the
// answer, which may follow the info: the notice then says what the user
// did rather than that the request ended.
const defaultSecretAnswerWait = time.Second

type mirror struct {
	b             *Bridge
	key           sessionKey
	id, node, uri string
	chat          string
	agent         string // the session's agent, its provider in AHP
	// gen is the bridge's generation (Bridge.gen) when a client created
	// the session, 0 for one that the bridge found.
	gen uint64

	ctx    context.Context
	cancel context.CancelFunc

	// Overridable timings for tests; zero uses package defaults.
	turnEndGrace     time.Duration
	pendingWait      time.Duration
	secretAnswerWait time.Duration

	mu      sync.Mutex
	stopped bool

	conversation string
	window       []*mTurn          // turns currently in the chat window, oldest first
	turnsByID    map[string]*mTurn // by non-empty user message ID
	orderID      []string          // IDs in turnsByID, oldest first
	turnsByPos   map[int]*mTurn    // by absolute message index in the current stream
	msgOffset    int               // cumulative dropped messages for non-whole HostEvent_Chat patches
	haveOffset   bool

	active       *mTurn
	working      bool
	endTimer     *time.Timer
	pending      *host.Turn // a client's turn whose message is not yet in the log
	pendingAt    time.Time
	pendingTimer *time.Timer

	draft        string // the draft as last synced, either way
	draftWake    chan struct{}
	draftStarted bool
	draftPending bool
	draftToSend  string
	draftCancel  context.CancelFunc

	approval         string // the approval shown as a tool call
	approvalTurn     string
	approvalClosed   bool
	approvalDecision string
	// secret is the secret request shown as a notice, a running tool call
	// with nothing to confirm: a secret is given in a Mako window alone.
	secret         string
	secretTurn     string
	secretDecision string
	// secretTimer closes the notice of a request gone from the info whose
	// answer did not come (secretAnswerWait).
	secretTimer *time.Timer
	title       string
	n           int
	// present is the name the bridge is shown by among the session's
	// front-ends while an AHP client is active on it, "" for none. While
	// one is, the bridge follows the session's host as a front-end that
	// shows its approvals, so they wait for the client rather than going
	// to the agent's terminal; otherwise it follows as an observer, which
	// no front-end is shown. restart ends the stream for it to be
	// followed again so.
	present   string
	restart   context.CancelFunc
	restarted bool
	// queueFirst is set on a session an AHP client started: its first
	// message is queued in the session, to be typed once the agent is at
	// its prompt.
	queueFirst bool
	// queuedTurn is the client's turn whose message went to the session's
	// queue as queuedID, to be taken out of it if the turn is cancelled.
	queuedTurn, queuedID string

	// shown are the prompts of the session's queue that the chat shows as
	// its queued messages (queuedPrefix), in the queue's order. A prompt
	// that stands for a turn (queuedID) is not shown.
	shown []queuedPrompt
	// gone are prompts shown that left the session's queue after go-ahp
	// had started a turn from them, before StartTurn claimed them.
	gone []queuedPrompt
	// dropped are prompts a client took out of the chat, not shown again
	// while the session's queue still holds them.
	dropped map[string]bool
}

// queuedPrompt is a prompt of the session's queue.
type queuedPrompt struct {
	id, text string
}

type mTurn struct {
	id        string
	msgID     string
	user      string
	synthetic bool
	parts     []mPart
}

type mPart struct {
	id       string
	msgID    string
	tool     bool
	toolName string
	text     string
	closed   bool
}

func newMirror(b *Bridge, s *protocol.SessionInfo, key sessionKey, uri, chat string, parentCtx context.Context) *mirror {
	if parentCtx == nil {
		parentCtx = b.ctx
	}
	ctx, cancel := context.WithCancel(parentCtx)
	return &mirror{
		b:          b,
		key:        key,
		id:         s.GetId(),
		node:       s.GetNodeId(),
		agent:      s.GetAgent(),
		uri:        uri,
		chat:       chat,
		ctx:        ctx,
		cancel:     cancel,
		turnsByID:  map[string]*mTurn{},
		turnsByPos: map[int]*mTurn{},
		draftWake:  make(chan struct{}, 1),
		title:      title(s),
	}
}

func (m *mirror) endGrace() time.Duration {
	if m.turnEndGrace > 0 {
		return m.turnEndGrace
	}
	return defaultTurnEndGrace
}

func (m *mirror) secretWait() time.Duration {
	if m.secretAnswerWait > 0 {
		return m.secretAnswerWait
	}
	return defaultSecretAnswerWait
}

func (m *mirror) clientWait() time.Duration {
	if m.pendingWait > 0 {
		return m.pendingWait
	}
	return clientTurnWait
}

func (m *mirror) stop() {
	m.mu.Lock()
	m.stopped = true
	if m.endTimer != nil {
		m.endTimer.Stop()
		m.endTimer = nil
	}
	if m.pendingTimer != nil {
		m.pendingTimer.Stop()
		m.pendingTimer = nil
	}
	m.stopSecretTimerLocked()
	if m.draftCancel != nil {
		m.draftCancel()
		m.draftCancel = nil
	}
	cancel := m.cancel
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// run follows the session's host until stopped, coming back after a
// broken stream with what it missed.
func (m *mirror) run() {
	ctx := m.ctx
	defer m.cancel()
	var held *protocol.HostState
	for ctx.Err() == nil {
		sctx, scancel := context.WithCancel(ctx)
		m.mu.Lock()
		// A host older than observer takes it for a front-end, named so.
		name := cmp.Or(m.present, ClientName)
		req := &protocol.SubscribeSession{NodeId: m.node, SessionId: m.id, ClientId: m.b.clientID, ClientName: name, Approvals: m.present != "", Observer: m.present == ""}
		m.restart, m.restarted = scancel, false
		m.mu.Unlock()
		c, err := m.b.client(sctx)
		if err == nil {
			held, err = c.FollowSession(sctx, req, held, func(st *protocol.HostState, ev *protocol.HostEvent) {
				if ev == nil || wholeChanges(ev) {
					m.applyEvent(st, ev)
				}
			})
		}
		scancel()
		if ctx.Err() != nil {
			return
		}
		m.mu.Lock()
		again := m.restarted
		m.mu.Unlock()
		if again {
			continue // followed again at once, showing approvals or not
		}
		m.b.log.Debug("ahp: session host lost", "session", m.id, "err", err)
		timer := time.NewTimer(2 * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

// follow follows the session's host anew as front-end name, or as an
// observer for "", if that changed.
func (m *mirror) follow(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.present == name || m.stopped {
		return
	}
	m.present = name
	if m.restart != nil {
		m.restarted = true
		m.restart()
	}
}

// wholeChanges reports whether ev changes what the mirror shows.
func wholeChanges(ev *protocol.HostEvent) bool {
	switch ev.GetBody().(type) {
	case *protocol.HostEvent_Info, *protocol.HostEvent_Chat, *protocol.HostEvent_Draft, *protocol.HostEvent_Queue, *protocol.HostEvent_ApprovalAnswered:
		return true
	}
	return false
}

// dispatch sends a server action on the session's chat. An action the
// state already reflects is no error.
func (m *mirror) dispatch(a ahptypes.StateAction) error {
	_, err := m.b.host.Dispatch(m.chat, a)
	if errors.Is(err, host.ErrNoEffect) {
		return nil
	}
	return err
}

func (m *mirror) dispatchSession(a ahptypes.StateAction) error {
	_, err := m.b.host.Dispatch(m.uri, a)
	if errors.Is(err, host.ErrNoEffect) {
		return nil
	}
	return err
}

func now() string { return time.Now().UTC().Format("2006-01-02T15:04:05.000Z07:00") }

func userMessage(text string) ahptypes.Message {
	return ahptypes.Message{Text: text, Origin: ahptypes.MessageOrigin{Kind: ahptypes.MessageKindUser}}
}

// group is a user message and what followed it.
type group struct {
	msgID  string
	msgPos int // index of the user message in st.Chat.Messages
	user   string
	parts  []*protocol.ChatMessage
}

// groups splits msgs into turns, each starting at a user message. What comes
// before the first user message began before the window, and is left out.
func groups(msgs []*protocol.ChatMessage) []group {
	var out []group
	for i, msg := range msgs {
		if msg.GetRole() == "user" {
			out = append(out, group{msgID: msg.GetId(), msgPos: i, user: msg.GetText()})
			continue
		}
		if len(out) > 0 {
			out[len(out)-1].parts = append(out[len(out)-1].parts, msg)
		}
	}
	return out
}

// atWork reports whether the session's agent is at a turn.
func atWork(info *protocol.SessionInfo) bool {
	if info == nil {
		return false
	}
	return protocol.AtWork(info.GetStatus()) || info.GetStatus() == protocol.AgentWaiting || info.GetApproval() != nil
}

// mirrorableApproval reports whether a can be answered with AHP's binary
// tool-call confirmation (allow/deny). Layout changes are local-window-only,
// template saves require a Mako window to write the file, questions need
// structured answers, and a secret is sealed in a Mako window to the
// request's key.
func mirrorableApproval(a *protocol.Approval) bool {
	if a == nil || a.GetId() == "" {
		return false
	}
	if len(a.GetQuestions()) > 0 || secretApproval(a) {
		return false
	}
	switch a.GetKind() {
	case protocol.ToolLayout, protocol.ToolTemplate, protocol.ToolQuestion:
		return false
	}
	return true
}

// secretApproval reports whether a asks the user for a secret: its kind
// says so, or it carries the key a secret is sealed to.
func secretApproval(a *protocol.Approval) bool {
	if a == nil || a.GetId() == "" {
		return false
	}
	return a.GetKind() == protocol.ToolSecret || len(a.GetSecretPub()) > 0
}

// apply brings the AHP session to snapshot st synchronously.
func (m *mirror) apply(st *protocol.HostState) {
	m.applyEvent(st, nil)
}

// applyEvent brings the AHP session to st resulting from ev (nil for a full
// snapshot).
func (m *mirror) applyEvent(st *protocol.HostState, ev *protocol.HostEvent) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopped {
		return
	}
	if aa := ev.GetApprovalAnswered(); aa != nil && aa.GetApprovalId() != "" {
		switch aa.GetApprovalId() {
		case m.approval:
			m.approvalDecision = aa.GetDecision()
		case m.secret:
			m.secretDecision = aa.GetDecision()
		}
	}
	info := st.GetInfo()
	if t := title(info); info != nil && t != m.title {
		m.title = t
		_ = m.dispatchSession(ahptypes.StateAction{Value: &ahptypes.SessionTitleChangedAction{Title: t}})
	}
	if text := st.GetDraft().GetText(); text != m.draft {
		m.draft = text
		var draft *ahptypes.Message
		if text != "" {
			msg := userMessage(text)
			draft = &msg
		}
		_ = m.dispatch(ahptypes.StateAction{Value: &ahptypes.ChatDraftChangedAction{Draft: draft}})
	}
	m.syncQueueLocked(st.GetQueue().GetItems())

	m.syncChatLocked(st.GetChat(), ev)

	working := atWork(info)
	m.working = working
	m.syncApprovalLocked(info.GetApproval(), ev != nil)

	if working {
		m.stopEndTimerLocked()
	} else if m.active != nil {
		if ev == nil {
			// Full snapshot: Info and Chat arrived together, complete now.
			m.endTurnLocked(m.active)
		} else {
			// Live event: keep m.active open briefly so a trailing
			// HostEvent_Chat flushing final text/tool results is not dropped,
			// and do not preempt a pending secret-answer wait (secretTimer).
			delay := m.endGrace()
			if hasOpenTools(m.active) {
				delay *= 2
			}
			if m.secretTimer != nil {
				delay = max(delay, m.secretWait())
			}
			if _, isChat := ev.GetBody().(*protocol.HostEvent_Chat); isChat && !hasOpenTools(m.active) && m.secretTimer == nil {
				// Chat already arrived while idle and no pending tools remain;
				// shorten the grace window to finish promptly.
				m.resetEndTimerLocked(delay / 2)
			} else if m.endTimer == nil {
				m.resetEndTimerLocked(delay)
			}
		}
	}

	if m.pending != nil {
		if working || m.active != nil {
			m.stopPendingTimerLocked()
			m.pendingAt = time.Now()
		} else {
			if time.Since(m.pendingAt) >= m.clientWait() {
				m.expirePendingLocked()
			} else if m.pendingTimer == nil {
				m.armPendingTimerLocked()
			}
		}
	}
}

func (m *mirror) syncChatLocked(chat *protocol.Chat, ev *protocol.HostEvent) {
	conv := chat.GetConversation()
	if conv != "" && m.conversation != "" && conv != m.conversation {
		m.window = nil
		m.turnsByPos = map[int]*mTurn{}
		m.msgOffset = 0
		m.haveOffset = false
	}
	if conv != "" {
		m.conversation = conv
	}

	gs := groups(chat.GetMessages())

	useOffset := false
	if ev != nil {
		switch b := ev.GetBody().(type) {
		case *protocol.HostEvent_Chat:
			if b.Chat.GetWhole() {
				m.haveOffset = false
			} else if m.haveOffset {
				m.msgOffset += int(b.Chat.GetDrop())
				useOffset = true
			}
		default:
			useOffset = m.haveOffset
		}
	} else {
		m.haveOffset = false
	}

	matched := make([]*mTurn, len(gs))
	if useOffset {
		for i, g := range gs {
			if g.msgID != "" {
				if t := m.turnsByID[g.msgID]; t != nil {
					matched[i] = t
					continue
				}
			}
			if t := m.turnsByPos[m.msgOffset+g.msgPos]; t != nil && groupMatchesTurn(t, g) {
				matched[i] = t
			}
		}
	} else {
		// Whole snapshot or direct apply: match by message ID where present,
		// otherwise align the suffix of m.window to the prefix of gs so
		// repeated ID-less prompts sliding out of the window do not collide.
		lastIDMatch := -1
		for i, g := range gs {
			if g.msgID != "" {
				if t := m.turnsByID[g.msgID]; t != nil {
					matched[i] = t
					lastIDMatch = i
				}
			}
		}
		if lastIDMatch >= 0 {
			// Skip anything older than the last known ID'd turn; align tail if needed.
			for i := 0; i < lastIDMatch; i++ {
				if matched[i] == nil {
					matched[i] = &mTurn{} // sentinel: older than mirrored window
				}
			}
		} else if len(m.window) > 0 && len(gs) > 0 {
			if drop, rem := alignWindow(m.window, gs); rem > 0 {
				for j := range rem {
					matched[j] = m.window[drop+j]
				}
			}
		}
		m.msgOffset = 0
		m.haveOffset = true
	}

	newWindow := make([]*mTurn, 0, len(gs))
	newByPos := make(map[int]*mTurn, len(gs))
	for i, g := range gs {
		t := matched[i]
		if t != nil && t.id == "" {
			continue // older than mirrored window
		}
		if t == nil {
			t = m.startTurnLocked(g)
		}
		if t == m.active {
			m.syncPartsLocked(t, g.parts)
		}
		newWindow = append(newWindow, t)
		newByPos[m.msgOffset+g.msgPos] = t
	}
	m.window = newWindow
	m.turnsByPos = newByPos
}

// alignWindow finds the longest suffix of window that matches a prefix of gs.
func alignWindow(window []*mTurn, gs []group) (drop, rem int) {
	for d := range window {
		n := len(window) - d
		if n > len(gs) {
			continue
		}
		ok := true
		for j := range n {
			if !groupMatchesTurn(window[d+j], gs[j]) {
				ok = false
				break
			}
		}
		if ok {
			return d, n
		}
	}
	return len(window), 0
}

func groupMatchesTurn(t *mTurn, g group) bool {
	if t == nil {
		return false
	}
	if t.msgID != "" || g.msgID != "" {
		return t.msgID == g.msgID
	}
	if t.user != g.user {
		return false
	}
	if len(t.parts) == 0 {
		return true
	}
	if len(g.parts) < len(t.parts) {
		return false
	}
	for i, tp := range t.parts {
		gm := g.parts[i]
		switch {
		case tp.tool:
			if gm.GetRole() != "tool" || gm.GetTool() != tp.toolName {
				return false
			}
			if tp.msgID != "" && gm.GetId() != tp.msgID {
				return false
			}
		case tp.id != "":
			if gm.GetRole() != "assistant" || !strings.HasPrefix(gm.GetText(), tp.text) {
				return false
			}
		}
	}
	return true
}

func hasOpenTools(t *mTurn) bool {
	if t == nil {
		return false
	}
	for i := range t.parts {
		if t.parts[i].tool && !t.parts[i].closed {
			return true
		}
	}
	return false
}

func (m *mirror) stopEndTimerLocked() {
	if m.endTimer != nil {
		m.endTimer.Stop()
		m.endTimer = nil
	}
}

func (m *mirror) resetEndTimerLocked(d time.Duration) {
	m.stopEndTimerLocked()
	if d <= 0 {
		d = time.Millisecond
	}
	var timer *time.Timer
	timer = time.AfterFunc(d, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.stopped || m.endTimer != timer {
			return
		}
		m.endTimer = nil
		if m.active != nil && !m.working {
			m.endTurnLocked(m.active)
		}
	})
	m.endTimer = timer
}

func (m *mirror) stopPendingTimerLocked() {
	if m.pendingTimer != nil {
		m.pendingTimer.Stop()
		m.pendingTimer = nil
	}
}

func (m *mirror) armPendingTimerLocked() {
	m.stopPendingTimerLocked()
	rem := m.clientWait() - time.Since(m.pendingAt)
	if rem <= 0 {
		rem = time.Millisecond
	}
	var timer *time.Timer
	timer = time.AfterFunc(rem, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.stopped || m.pendingTimer != timer {
			return
		}
		m.pendingTimer = nil
		if m.pending != nil && m.active == nil && !m.working {
			m.expirePendingLocked()
		}
	})
	m.pendingTimer = timer
}

func (m *mirror) expirePendingLocked() {
	if m.pending == nil {
		return
	}
	id := m.pending.ID
	m.pending = nil
	m.stopPendingTimerLocked()
	if m.approvalTurn == id {
		m.closeApprovalLocked()
	}
	if m.secretTurn == id {
		m.closeSecretLocked()
	}
	_ = m.dispatch(ahptypes.StateAction{Value: &ahptypes.ChatTurnCompleteAction{TurnId: id}})
}

// startTurnLocked starts the turn of g: a client's turn waiting for its
// message, or one of the agent's own, the active turn ended first.
func (m *mirror) startTurnLocked(g group) *mTurn {
	m.stopEndTimerLocked()
	if m.active != nil {
		m.endTurnLocked(m.active)
	}
	var t *mTurn
	if p := m.pending; p != nil {
		t = &mTurn{id: p.ID, msgID: g.msgID, user: g.user}
		m.pending = nil
		m.stopPendingTimerLocked()
	} else {
		m.n++
		t = &mTurn{id: fmt.Sprintf("%s.%d.%d", m.id, time.Now().UnixMilli(), m.n), msgID: g.msgID, user: g.user}
		if err := m.dispatch(ahptypes.StateAction{Value: &ahptypes.ChatTurnStartedAction{TurnId: t.id, StartedAt: now(), Message: userMessage(g.user)}}); err != nil {
			m.b.log.Debug("ahp: turn not started", "session", m.id, "err", err)
		}
	}
	if g.msgID != "" {
		m.turnsByID[g.msgID] = t
		m.orderID = append(m.orderID, g.msgID)
		for len(m.orderID) > 512 {
			delete(m.turnsByID, m.orderID[0])
			m.orderID = m.orderID[1:]
		}
	}
	m.active = t
	return t
}

func (m *mirror) startSyntheticTurnLocked(a *protocol.Approval) *mTurn {
	m.n++
	t := &mTurn{
		id:        fmt.Sprintf("%s.%d.%d", m.id, time.Now().UnixMilli(), m.n),
		synthetic: true,
	}
	if err := m.dispatch(ahptypes.StateAction{Value: &ahptypes.ChatTurnStartedAction{
		TurnId:    t.id,
		StartedAt: now(),
		Message:   userMessage(strings.TrimSpace(a.GetTool())),
	}}); err != nil {
		m.b.log.Debug("ahp: synthetic approval turn not started", "session", m.id, "err", err)
	}
	m.active = t
	return t
}

func (m *mirror) endTurnLocked(t *mTurn) {
	m.stopEndTimerLocked()
	if m.approvalTurn == t.id {
		m.closeApprovalLocked()
	}
	if m.secretTurn == t.id {
		m.closeSecretLocked()
	}
	for i := range t.parts {
		if p := &t.parts[i]; p.tool && !p.closed {
			m.completeToolLocked(t, p, &protocol.ChatMessage{})
		}
	}
	_ = m.dispatch(ahptypes.StateAction{Value: &ahptypes.ChatTurnCompleteAction{TurnId: t.id}})
	if m.active == t {
		m.active = nil
	}
}

// syncPartsLocked sends what is new of the turn's parts.
func (m *mirror) syncPartsLocked(t *mTurn, msgs []*protocol.ChatMessage) {
	for i, msg := range msgs {
		if i >= len(t.parts) {
			t.parts = append(t.parts, m.newPartLocked(t, i, msg))
			continue
		}
		p := &t.parts[i]
		switch {
		case p.tool:
			if !p.closed && !msg.GetPending() {
				m.completeToolLocked(t, p, msg)
			}
		case p.id != "":
			if text := msg.GetText(); len(text) > len(p.text) && strings.HasPrefix(text, p.text) {
				_ = m.dispatch(ahptypes.StateAction{Value: &ahptypes.ChatDeltaAction{TurnId: t.id, PartId: p.id, Content: text[len(p.text):]}})
				p.text = text
			}
		case msg.GetRole() == "assistant" && msg.GetText() != "":
			*p = m.newPartLocked(t, i, msg)
		}
	}
}

func (m *mirror) newPartLocked(t *mTurn, i int, msg *protocol.ChatMessage) mPart {
	switch msg.GetRole() {
	case "tool":
		id := msg.GetId()
		if id == "" {
			id = fmt.Sprintf("%s.t%d", t.id, i)
		}
		p := mPart{id: id, msgID: msg.GetId(), tool: true, toolName: msg.GetTool()}
		_ = m.dispatch(ahptypes.StateAction{Value: &ahptypes.ChatToolCallStartAction{TurnId: t.id, ToolCallId: id, ToolName: msg.GetTool(), DisplayName: msg.GetTool()}})
		confirmed := ahptypes.ToolCallConfirmationReasonNotNeeded
		ready := &ahptypes.ChatToolCallReadyAction{TurnId: t.id, ToolCallId: id, InvocationMessage: ahptypes.NewStringOrMarkdownPlain(callLabel(msg)), Confirmed: &confirmed}
		if d := msg.GetDetail(); d != "" {
			ready.ToolInput = &ahptypes.ToolInput{Inline: &d}
		}
		_ = m.dispatch(ahptypes.StateAction{Value: ready})
		if !msg.GetPending() {
			m.completeToolLocked(t, &p, msg)
		}
		return p
	case "assistant":
		if msg.GetText() == "" {
			return mPart{}
		}
		id := fmt.Sprintf("%s.p%d", t.id, i)
		_ = m.dispatch(ahptypes.StateAction{Value: &ahptypes.ChatResponsePartAction{TurnId: t.id, Part: ahptypes.ResponsePart{Value: &ahptypes.MarkdownResponsePart{
			Kind: ahptypes.ResponsePartKindMarkdown, Id: id, Content: msg.GetText(),
		}}}})
		return mPart{id: id, text: msg.GetText()}
	}
	return mPart{}
}

func callLabel(msg *protocol.ChatMessage) string {
	if d := firstLine(msg.GetDetail()); d != "" {
		return msg.GetTool() + ": " + d
	}
	return msg.GetTool()
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	return s
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	for n > 0 && !utf8.ValidString(s[max(0, n-4):n]) {
		n--
	}
	return s[:n] + "\n…"
}

func (m *mirror) completeToolLocked(t *mTurn, p *mPart, msg *protocol.ChatMessage) {
	p.closed = true
	result := ahptypes.ToolCallResult{Success: !msg.GetError(), PastTenseMessage: ahptypes.NewStringOrMarkdownPlain(callLabel(msg))}
	if r := msg.GetResult(); r != "" {
		r = truncateUTF8(r, resultMax)
		result.Content = []ahptypes.ToolResultContent{{Value: &ahptypes.ToolResultTextContent{Type: ahptypes.ToolResultContentTypeText, Text: r}}}
	}
	_ = m.dispatch(ahptypes.StateAction{Value: &ahptypes.ChatToolCallCompleteAction{TurnId: t.id, ToolCallId: p.id, Result: result}})
}

// syncApprovalLocked shows a mirrorable approval as a tool call waiting for a
// client's confirmation, and closes the one shown once it was answered or
// withdrawn. A secret request is shown as a notice instead; live says
// the state came with an event, not as a whole snapshot.
func (m *mirror) syncApprovalLocked(a *protocol.Approval, live bool) {
	if secretApproval(a) {
		m.syncSecretLocked(a, live)
	} else {
		m.syncSecretLocked(nil, live)
	}
	if !mirrorableApproval(a) {
		a = nil
	}
	if m.approval != "" && a.GetId() != m.approval {
		m.closeApprovalLocked()
	}
	if a == nil || a.GetId() == m.approval {
		return
	}
	turnID := m.approvalTurnLocked(a)
	id := approvalPrefix + a.GetId()
	m.approval, m.approvalTurn, m.approvalClosed, m.approvalDecision = a.GetId(), turnID, false, ""
	_ = m.dispatch(ahptypes.StateAction{Value: &ahptypes.ChatToolCallStartAction{TurnId: turnID, ToolCallId: id, ToolName: a.GetTool(), DisplayName: a.GetTool()}})
	ready := &ahptypes.ChatToolCallReadyAction{
		TurnId: turnID, ToolCallId: id,
		InvocationMessage: ahptypes.NewStringOrMarkdownPlain(strings.TrimSpace(a.GetTool() + ": " + firstLine(a.GetDetail()))),
	}
	if in := a.GetInput(); in != "" {
		ready.ToolInput = &ahptypes.ToolInput{Inline: &in}
	}
	title := ahptypes.NewStringOrMarkdownPlain("Allow " + a.GetTool() + "?")
	ready.ConfirmationTitle = &title
	_ = m.dispatch(ahptypes.StateAction{Value: ready})
}

// approvalTurnLocked is the turn approval a is shown in: the active one, a
// client's waiting for its message, or one started for it.
func (m *mirror) approvalTurnLocked(a *protocol.Approval) string {
	switch {
	case m.active != nil:
		return m.active.id
	case m.pending != nil:
		return m.pending.ID
	default:
		return m.startSyntheticTurnLocked(a).id
	}
}

// syncSecretLocked shows secret request a as a notice: a tool call already
// running, with nothing to confirm, that says the secret is given in the
// Mako app. Neither the request's input (its prompt, its environment
// variable, the session's metadata) nor its key goes with it: an AHP client
// cannot seal a secret, and the daemon refuses its answer. The notice
// completes once the request was answered or withdrawn: a request gone
// from a live state with no answer seen waits a moment for the host's
// event of it, which the info may come before.
func (m *mirror) syncSecretLocked(a *protocol.Approval, live bool) {
	if m.secret != "" && a.GetId() != m.secret {
		if a == nil && live && m.secretDecision == "" {
			m.awaitSecretAnswerLocked()
		} else {
			m.closeSecretLocked()
		}
	}
	if a == nil || a.GetId() == m.secret {
		return
	}
	turnID := m.approvalTurnLocked(a)
	id := secretPrefix + a.GetId()
	m.secret, m.secretTurn, m.secretDecision = a.GetId(), turnID, ""
	tool := strings.TrimSpace(a.GetTool())
	if tool == "" {
		tool = "request_secret"
	}
	label := "Waiting for a secret: give or decline it in the Mako app"
	if name := firstLine(a.GetDetail()); name != "" {
		label = fmt.Sprintf("Waiting for the secret %q: give or decline it in the Mako app", name)
	}
	confirmed := ahptypes.ToolCallConfirmationReasonNotNeeded
	_ = m.dispatch(ahptypes.StateAction{Value: &ahptypes.ChatToolCallStartAction{TurnId: turnID, ToolCallId: id, ToolName: tool, DisplayName: tool}})
	_ = m.dispatch(ahptypes.StateAction{Value: &ahptypes.ChatToolCallReadyAction{
		TurnId: turnID, ToolCallId: id,
		InvocationMessage: ahptypes.NewStringOrMarkdownPlain(label),
		Confirmed:         &confirmed,
	}})
}

// awaitSecretAnswerLocked closes the secret notice shown after
// secretWait, unless the answer's event closes it first.
func (m *mirror) awaitSecretAnswerLocked() {
	if m.secretTimer != nil {
		return
	}
	var timer *time.Timer
	timer = time.AfterFunc(m.secretWait(), func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.stopped || m.secretTimer != timer {
			return
		}
		m.closeSecretLocked()
	})
	m.secretTimer = timer
}

func (m *mirror) stopSecretTimerLocked() {
	if m.secretTimer != nil {
		m.secretTimer.Stop()
		m.secretTimer = nil
	}
}

// closeSecretLocked completes the secret notice shown, as the request was
// answered in a Mako window, or withdrawn.
func (m *mirror) closeSecretLocked() {
	m.stopSecretTimerLocked()
	if m.secret == "" {
		return
	}
	id := secretPrefix + m.secret
	turnID, decision := m.secretTurn, m.secretDecision
	m.secret, m.secretTurn, m.secretDecision = "", "", ""
	result := ahptypes.ToolCallResult{PastTenseMessage: ahptypes.NewStringOrMarkdownPlain("Secret request ended")}
	switch decision {
	case protocol.DecisionAllow:
		result = ahptypes.ToolCallResult{Success: true, PastTenseMessage: ahptypes.NewStringOrMarkdownPlain("Secret given in the Mako app")}
	case protocol.DecisionDeny:
		result.PastTenseMessage = ahptypes.NewStringOrMarkdownPlain("Secret declined in the Mako app")
	}
	_ = m.dispatch(ahptypes.StateAction{Value: &ahptypes.ChatToolCallCompleteAction{TurnId: turnID, ToolCallId: id, Result: result}})
}

// closeApprovalLocked transitions the mirrored approval to completed (only when
// explicitly allowed) or cancelled (denied or skipped/withdrawn).
func (m *mirror) closeApprovalLocked() {
	if m.approval == "" {
		return
	}
	id := approvalPrefix + m.approval
	turnID := m.approvalTurn
	closed := m.approvalClosed
	decision := m.approvalDecision
	m.approval, m.approvalTurn, m.approvalClosed, m.approvalDecision = "", "", false, ""

	if closed {
		// An AHP client already dispatched ChatToolCallConfirmedAction:
		// approved calls are Running and need completion; denied calls are
		// already Cancelled.
		if decision == protocol.DecisionAllow {
			_ = m.dispatch(ahptypes.StateAction{Value: &ahptypes.ChatToolCallCompleteAction{
				TurnId: turnID, ToolCallId: id,
				Result: ahptypes.ToolCallResult{Success: true, PastTenseMessage: ahptypes.NewStringOrMarkdownPlain("Allowed")},
			}})
		}
		return
	}

	switch decision {
	case protocol.DecisionAllow:
		reason := ahptypes.ToolCallConfirmationReasonUserAction
		_ = m.dispatch(ahptypes.StateAction{Value: &ahptypes.ChatToolCallConfirmedAction{
			TurnId: turnID, ToolCallId: id, Approved: true, Confirmed: &reason,
		}})
		_ = m.dispatch(ahptypes.StateAction{Value: &ahptypes.ChatToolCallCompleteAction{
			TurnId: turnID, ToolCallId: id,
			Result: ahptypes.ToolCallResult{Success: true, PastTenseMessage: ahptypes.NewStringOrMarkdownPlain("Allowed")},
		}})
	case protocol.DecisionDeny:
		reason := ahptypes.ToolCallCancellationReasonDenied
		_ = m.dispatch(ahptypes.StateAction{Value: &ahptypes.ChatToolCallConfirmedAction{
			TurnId: turnID, ToolCallId: id, Approved: false, Reason: &reason,
		}})
	default:
		reason := ahptypes.ToolCallCancellationReasonSkipped
		msg := ahptypes.NewStringOrMarkdownPlain("Resolved outside AHP")
		if decision == protocol.DecisionTerminal {
			msg = ahptypes.NewStringOrMarkdownPlain("Answered in terminal")
		}
		_ = m.dispatch(ahptypes.StateAction{Value: &ahptypes.ChatToolCallConfirmedAction{
			TurnId: turnID, ToolCallId: id, Approved: false, Reason: &reason, ReasonMessage: &msg,
		}})
	}
}

// clientTurn notes a turn a client started: the next user message in the
// log is its.
func (m *mirror) clientTurn(t *host.Turn) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.stopped {
		return
	}
	m.stopEndTimerLocked()
	if m.active != nil && m.active.id != t.ID {
		// The host started the client's turn over the agent's own.
		m.active = nil
	}
	m.pending, m.pendingAt = t, time.Now()
	if !m.working {
		m.armPendingTimerLocked()
	} else {
		m.stopPendingTimerLocked()
	}
}

// queuesNext reports whether the message of the turn a client starts is
// to be queued in the session, which only the first of a session a client
// started is.
func (m *mirror) queuesNext() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.queueFirst
}

// queued notes that the session took the message of turn to its queue,
// as queuedID: the next message goes to the agent at once. The prompt
// stands for the turn, and the chat does not show it queued.
func (m *mirror) queued(turn, queuedID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.queueFirst = false
	m.queuedTurn, m.queuedID = turn, queuedID
	if i := slices.IndexFunc(m.shown, func(p queuedPrompt) bool { return p.id == queuedID }); i >= 0 {
		m.shown = slices.Delete(m.shown, i, i+1)
		m.removeQueuedLocked(queuedID)
	}
}

// syncQueueLocked shows the session's queue, items, as the chat's queued
// messages: what left it leaves the chat, and what came to it is added.
func (m *mirror) syncQueueLocked(items []*protocol.HostQueued) {
	in := make(map[string]bool, len(items))
	for _, it := range items {
		in[it.GetId()] = true
	}
	for id := range m.dropped {
		if !in[id] {
			delete(m.dropped, id)
		}
	}
	shown := m.shown[:0:0]
	for _, p := range m.shown {
		if in[p.id] {
			shown = append(shown, p)
			continue
		}
		if !m.removeQueuedLocked(p.id) {
			// go-ahp took it to start a turn, whose StartTurn is to come.
			m.gone = append(m.gone, p)
			if len(m.gone) > goneMax {
				m.gone = m.gone[len(m.gone)-goneMax:]
			}
		}
	}
	m.shown = shown
	for _, it := range items {
		id := it.GetId()
		if id == "" || id == m.queuedID || m.dropped[id] || slices.ContainsFunc(m.shown, func(p queuedPrompt) bool { return p.id == id }) {
			continue
		}
		if _, err := m.b.host.Dispatch(m.chat, ahptypes.StateAction{Value: &ahptypes.ChatPendingMessageSetAction{
			Kind: ahptypes.PendingMessageKindQueued, Id: queuedPrefix + id, Message: userMessage(it.GetText()),
		}}); err != nil {
			m.b.log.Debug("ahp: queued prompt not shown", "session", m.id, "err", err)
			continue
		}
		m.shown = append(m.shown, queuedPrompt{id: id, text: it.GetText()})
	}
}

// removeQueuedLocked takes the queued prompt id out of the chat, and
// reports whether the chat still showed it.
func (m *mirror) removeQueuedLocked(id string) bool {
	_, err := m.b.host.Dispatch(m.chat, ahptypes.StateAction{Value: &ahptypes.ChatPendingMessageRemovedAction{
		Kind: ahptypes.PendingMessageKindQueued, Id: queuedPrefix + id,
	}})
	return err == nil
}

// claim finds the queued prompt that go-ahp started turn t from, which
// the session delivers itself: the turn stands for it, and it is not sent
// again. waiting says it is still in the session's queue, to be taken out
// of it if the turn is cancelled.
func (m *mirror) claim(t *host.Turn) (waiting, ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	text := t.Message.Text
	if i := slices.IndexFunc(m.gone, func(p queuedPrompt) bool { return p.text == text }); i >= 0 {
		m.gone = slices.Delete(m.gone, i, i+1)
		return false, true
	}
	chat, _ := m.b.host.ChatState(m.chat)
	inChat := func(p queuedPrompt) bool {
		return slices.ContainsFunc(chat.QueuedMessages, func(q ahptypes.PendingMessage) bool { return q.Id == queuedPrefix+p.id })
	}
	i := slices.IndexFunc(m.shown, func(p queuedPrompt) bool { return p.text == text && !inChat(p) })
	if i < 0 {
		return false, false
	}
	m.queuedTurn, m.queuedID = t.ID, m.shown[i].id
	m.shown = slices.Delete(m.shown, i, i+1)
	return true, true
}

// dropQueued forgets the queued prompt id, which a client took out of the
// chat, and reports whether the chat showed it. No turn was started from
// it, and none claims it.
func (m *mirror) dropQueued(id string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.dropped == nil {
		m.dropped = map[string]bool{}
	}
	m.dropped[id] = true
	byID := func(p queuedPrompt) bool { return p.id == id }
	m.gone = slices.DeleteFunc(m.gone, byID)
	i := slices.IndexFunc(m.shown, byID)
	if i < 0 {
		return false
	}
	m.shown = slices.Delete(m.shown, i, i+1)
	return true
}

// takeQueued returns the id that the message of turn has in the session's
// queue, "" for a message that did not go to the queue.
func (m *mirror) takeQueued(turn string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if turn == "" || m.queuedTurn != turn {
		return ""
	}
	id := m.queuedID
	m.queuedTurn, m.queuedID = "", ""
	return id
}

// turnEnded notes a turn a client cancelled or that failed to start.
func (m *mirror) turnEnded(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pending != nil && m.pending.ID == id {
		m.pending = nil
		m.stopPendingTimerLocked()
	}
	if m.active != nil && m.active.id == id {
		m.stopEndTimerLocked()
		m.active = nil
	}
	if m.approvalTurn == id {
		m.approval, m.approvalTurn, m.approvalClosed, m.approvalDecision = "", "", false, ""
	}
	if m.secretTurn == id {
		m.stopSecretTimerLocked()
		m.secret, m.secretTurn, m.secretDecision = "", "", ""
	}
}

// approvalAnswered notes an approval a client answered and reports whether id
// matches the approval currently mirrored on this session.
func (m *mirror) approvalAnswered(id string, approved bool) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.approval != id {
		return false
	}
	m.approvalClosed = true
	if approved {
		m.approvalDecision = protocol.DecisionAllow
	} else {
		m.approvalDecision = protocol.DecisionDeny
	}
	return true
}

// queueDraft records a client's draft and schedules a coalesced send off
// go-ahp's serial queue, cancelling any superseded in-flight draft retry.
func (m *mirror) queueDraft(text string) {
	m.mu.Lock()
	if m.stopped || text == m.draft {
		m.mu.Unlock()
		return
	}
	m.draft = text
	m.draftToSend = text
	m.draftPending = true
	if m.draftCancel != nil {
		m.draftCancel()
		m.draftCancel = nil
	}
	startWorker := false
	if !m.draftStarted {
		m.draftStarted = true
		startWorker = true
	}
	m.mu.Unlock()

	if startWorker {
		m.b.wg.Go(func() {
			m.runDrafts()
		})
	}
	select {
	case m.draftWake <- struct{}{}:
	default:
	}
}

func (m *mirror) runDrafts() {
	for {
		select {
		case <-m.ctx.Done():
			return
		case <-m.draftWake:
		}
		for {
			m.mu.Lock()
			if m.stopped || !m.draftPending {
				m.mu.Unlock()
				break
			}
			text := m.draftToSend
			m.draftPending = false
			dctx, dcancel := context.WithCancel(m.ctx)
			m.draftCancel = dcancel
			m.mu.Unlock()

			_, err := m.b.actWithTimeout(dctx, m, &protocol.SessionAction{
				Action: &protocol.SessionAction_SetDraft{SetDraft: &protocol.HostSetDraft{Text: text}},
			}, draftRetryTimeout)
			dcancel()

			m.mu.Lock()
			if m.draftCancel != nil {
				m.draftCancel = nil
			}
			more := m.draftPending
			m.mu.Unlock()

			if err != nil && dctx.Err() == nil && m.ctx.Err() == nil {
				m.b.log.Debug("ahp: draft not set", "session", m.id, "err", err)
			}
			if !more {
				break
			}
		}
	}
}
