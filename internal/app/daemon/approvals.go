package daemon

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/ironpark/mako/internal/agent"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/bridgehost"
	"github.com/ironpark/mako/internal/wire/protocol"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// An agent about to ask for an approval runs its PermissionRequest hook
// first, and waits on it. While a front-end that shows approvals is
// watching, the hook waits for the user's answer there, so the approval
// is answered in the window; with none watching, or once it is told to,
// it leaves the question to the agent's own prompt in the terminal.

// approvalWatch is how long a front-end's listing counts as watching: a few
// of its polls.
const approvalWatch = 15 * time.Second

// maxApprovalInput caps the arguments an approval shows.
const maxApprovalInput = 16 << 10

type approvals struct {
	mu             sync.Mutex
	watched        time.Time                   // the last listing by a front-end showing approvals, here or on a peer
	here           time.Time                   // the last such listing by a front-end of this daemon
	held           int                         // the front-ends of this daemon's watching for approvals on a watch stream
	pending        map[string]*pendingApproval // by approval ID
	bootWatchGrace time.Time                   // deadline for front-ends to resubscribe after reattachment
	// sessions are the sessions a subscriber of their host shows the
	// approvals of, and until when, after the last left, they still count
	// as shown: a front-end that hands a session to another is not one
	// that stopped watching.
	sessions map[string]*sessionWatch
	// secretsWatched, secretsHere and secretsHeld are watched, here and
	// held for the front-ends that also take the secrets agents ask for
	// (revision 62): one older shows a secret's card it cannot answer.
	secretsWatched time.Time
	secretsHere    time.Time
	secretsHeld    int
}

type sessionWatch struct {
	held        int
	until       time.Time
	richHeld    int
	richUntil   time.Time
	secretHeld  int
	secretUntil time.Time
}

type pendingApproval struct {
	session      *session.Session
	reply        chan *protocol.AnswerApproval
	hasQuestions bool
}

func (a *approvals) setBootWatchGrace(until time.Time) {
	a.mu.Lock()
	a.bootWatchGrace = until
	a.mu.Unlock()
}

func (a *approvals) keepHookPending(id string, questions bool) bool {
	a.mu.Lock()
	inGrace := time.Now().Before(a.bootWatchGrace)
	a.mu.Unlock()
	if inGrace {
		return true
	}
	if questions {
		return a.watchingQuestions(id)
	}
	return a.watchingSession(id)
}

// watch notes a listing by a front-end that shows approvals: one of this
// daemon's own when here is set, which the daemon passes on to its peers,
// else a peer's.
func (a *approvals) watch(here bool) {
	a.mu.Lock()
	a.watched = time.Now()
	if here {
		a.here = a.watched
	}
	a.mu.Unlock()
}

// hold counts a front-end of this daemon's as watching until it calls
// release, as its watch stream asks.
func (a *approvals) hold() (release func()) {
	a.mu.Lock()
	a.held++
	a.mu.Unlock()
	return func() {
		a.mu.Lock()
		a.held--
		// Its going counts as a last listing, as a poll's would.
		a.watched, a.here = time.Now(), time.Now()
		a.mu.Unlock()
	}
}

// watchSecrets notes a listing by a front-end that also takes secrets, as
// watch does.
func (a *approvals) watchSecrets(here bool) {
	a.mu.Lock()
	a.secretsWatched = time.Now()
	if here {
		a.secretsHere = a.secretsWatched
	}
	a.mu.Unlock()
}

// holdSecrets counts a front-end of this daemon's as taking secrets until
// it calls release, as hold does.
func (a *approvals) holdSecrets() (release func()) {
	a.mu.Lock()
	a.secretsHeld++
	a.mu.Unlock()
	return func() {
		a.mu.Lock()
		a.secretsHeld--
		a.secretsWatched, a.secretsHere = time.Now(), time.Now()
		a.mu.Unlock()
	}
}

// watchedSecretsHere reports whether a front-end of this daemon's that
// takes secrets is watching.
func (a *approvals) watchedSecretsHere() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.secretsHeld > 0 || time.Since(a.secretsHere) < approvalWatch
}

// watchingSecretsAll reports whether a front-end that takes secrets is
// watching every session, here or on a peer.
func (a *approvals) watchingSecretsAll() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.secretsHeld > 0 || time.Since(a.secretsWatched) < approvalWatch
}

// watchedHere reports whether a front-end of this daemon's is watching.
func (a *approvals) watchedHere() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.held > 0 || time.Since(a.here) < approvalWatch
}

func (a *approvals) watching() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.held > 0 || time.Since(a.watched) < approvalWatch
}

// holdSession counts session id's approvals as shown until release is
// called, and for grace after.
func (a *approvals) holdSession(id string, grace time.Duration) (release func()) {
	return a.holdSessionFor(id, grace, true, false)
}

// holdSessionSecrets is holdSession for a front-end that also takes the
// secrets session id's agent asks for.
func (a *approvals) holdSessionSecrets(id string, grace time.Duration) (release func()) {
	return a.holdSessionFor(id, grace, true, true)
}

// holdSessionExternal counts session id's tool approvals as shown for an
// external front-end (such as AHP) that cannot answer structured questions.
func (a *approvals) holdSessionExternal(id string, grace time.Duration) (release func()) {
	return a.holdSessionFor(id, grace, false, false)
}

func (a *approvals) holdSessionFor(id string, grace time.Duration, rich, secrets bool) (release func()) {
	a.mu.Lock()
	a.pruneLocked(time.Now())
	if a.sessions == nil {
		a.sessions = map[string]*sessionWatch{}
	}
	w := a.sessions[id]
	if w == nil {
		w = &sessionWatch{}
		a.sessions[id] = w
	}
	w.held++
	if rich {
		w.richHeld++
	}
	if secrets {
		w.secretHeld++
	}
	a.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			a.mu.Lock()
			defer a.mu.Unlock()
			w.held--
			w.until = time.Now().Add(grace)
			if rich {
				w.richHeld--
				w.richUntil = time.Now().Add(grace)
			}
			if secrets {
				w.secretHeld--
				w.secretUntil = time.Now().Add(grace)
			}
		})
	}
}

// watchingSession reports whether session id's approvals are shown: by a
// front-end watching them all, or by one subscribed to its host.
func (a *approvals) watchingSession(id string) bool {
	a.mu.Lock()
	a.pruneLocked(time.Now())
	_, held := a.sessions[id]
	a.mu.Unlock()
	return held || a.watching()
}

// watchingQuestions reports whether a front-end that can answer structured
// questions is watching session id.
func (a *approvals) watchingQuestions(id string) bool {
	now := time.Now()
	a.mu.Lock()
	a.pruneLocked(now)
	w := a.sessions[id]
	rich := w != nil && (w.richHeld > 0 || now.Before(w.richUntil))
	a.mu.Unlock()
	return rich || a.watching()
}

// watchingSecrets reports whether a front-end that takes the secrets
// agents ask for (revision 62) is watching session id: one older would
// show a card it can neither draw nor seal.
func (a *approvals) watchingSecrets(id string) bool {
	now := time.Now()
	a.mu.Lock()
	a.pruneLocked(now)
	w := a.sessions[id]
	held := w != nil && (w.secretHeld > 0 || now.Before(w.secretUntil))
	a.mu.Unlock()
	return held || a.watchingSecretsAll()
}

// pruneLocked forgets the sessions no subscriber shows the approvals of
// any longer, their grace over.
func (a *approvals) pruneLocked(now time.Time) {
	for id, w := range a.sessions {
		if w.held <= 0 && !now.Before(w.until) && w.richHeld <= 0 && !now.Before(w.richUntil) && w.secretHeld <= 0 && !now.Before(w.secretUntil) {
			delete(a.sessions, id)
		}
	}
}

// isQuestion reports whether pending approval id asks structured questions.
func (a *approvals) isQuestion(id string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	p := a.pending[id]
	return p != nil && p.hasQuestions
}

// forgetSession forgets session id, closed: a subscriber still holding it
// releases a hold no longer counted.
func (a *approvals) forgetSession(id string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.sessions, id)
}

// sessionOf is the session the agent approval id waits for, and whether
// one does.
func (a *approvals) sessionOf(id string) (string, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	p, ok := a.pending[id]
	if !ok || p.session == nil {
		return "", false
	}
	return p.session.ID(), true
}

// ask holds an approval s's agent, the one called name, asks for until it
// is answered, the front-ends stop watching, the session ends or ctx does,
// and returns the hook's reply: "" leaves it to the agent's prompt. A
// question is held so only for an agent whose hook can answer it, and is
// answered with the user's answers.
func (a *approvals) ask(ctx context.Context, s *session.Session, name string, ev agent.Event, seq int64) hookReply {
	// The call reads as its kind does.
	kind, canon, shown := "", agent.Fields(ev.Input), ev.Input
	if tools, ok := agentreg.As[agent.Tools](name); ok {
		var read map[string]any
		if kind, read = tools.Tool(ev.Tool, ev.Input); read != nil {
			canon = read
			shown, _ = json.Marshal(read)
		}
	}
	var questions []*protocol.Question
	answerer, _ := agentreg.As[agent.HookAnswers](name)
	if kind == protocol.ToolQuestion {
		if questions = agent.Questions(canon); answerer == nil || len(questions) == 0 {
			return hookReply{}
		}
	}
	// Detach withdraws the card before closing Done. Shutdown can also
	// coincide with a watcher leaving or an already superseded request.
	withdrawn := func() hookReply { return hookReply{Retry: ctx.Err() != nil || s.Detached()} }
	if !a.keepHookPending(s.ID(), questions != nil) {
		return withdrawn()
	}
	var options []*protocol.ApprovalOption
	optioner, _ := agentreg.As[agent.ApprovalOptions](name)
	if optioner != nil && questions == nil {
		options = optioner.Options(kind, ev)
	}
	id := approvalID()
	p := &pendingApproval{session: s, reply: make(chan *protocol.AnswerApproval, 1), hasQuestions: len(questions) > 0}
	a.mu.Lock()
	if a.pending == nil {
		a.pending = map[string]*pendingApproval{}
	}
	a.pending[id] = p
	a.mu.Unlock()
	changed, current := s.BeginApproval(seq, &protocol.Approval{
		Id: id, Tool: ev.Tool, Detail: agent.Detail(kind, canon),
		Input: indentInput(shown), Since: timestamppb.Now(), Questions: questions,
		Kind: kind, Options: options,
	})
	status := protocol.AgentIdle // a disconnected hook abandoned its request
	defer func() {
		a.mu.Lock()
		delete(a.pending, id)
		a.mu.Unlock()
		s.FinishApproval(seq, id, status)
	}()
	if !current {
		return withdrawn()
	}

	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case r := <-p.reply:
			decision, reply := r.GetDecision(), hookReply{Decision: r.GetDecision(), Message: r.GetMessage()}
			if decision == protocol.DecisionDeny && reply.Message == "" {
				reply.Message = "The user denied this in mako."
				if optioner != nil && optioner.DenyMessage(kind) != "" {
					reply.Message = optioner.DenyMessage(kind)
				}
			}
			if questions != nil && decision == protocol.DecisionAllow {
				// Allowed, a question is answered; allowed unanswered, as
				// a front-end that knows no questions would, it is left to
				// the terminal.
				if !agent.Answered(questions, r.GetAnswers()) {
					decision = protocol.DecisionTerminal
				} else {
					reply.Output = answerer.AnswerReply(ev.Input, questions, r.GetAnswers())
				}
			} else if optioner != nil && decision == protocol.DecisionAllow {
				reply.Output = optioner.AllowReply(kind, ev, r.GetOption())
			}
			if decision == protocol.DecisionTerminal {
				status = protocol.AgentWaiting
				return hookReply{}
			}
			status = protocol.AgentWorking
			return reply
		case <-tick.C:
			if !a.keepHookPending(s.ID(), questions != nil) {
				status = protocol.AgentWaiting
				return withdrawn()
			}
		case <-s.Done():
			return hookReply{Retry: s.Detached()}
		case <-changed:
			return withdrawn()
		case <-ctx.Done():
			return hookReply{Retry: true}
		}
	}
}

// acpApprovalAnswer is the result of waiting for a user decision on an ACP
// RequestPermission prompt.
type acpApprovalAnswer = bridgehost.ApprovalAnswer

// askACP surfaces an ACP permission request as a Mako approval card and waits
// until the user answers it, the request context is cancelled, the approval is
// superseded, or the session exits. Unlike hook-based ask, it does not drop
// back to a PTY terminal when no front-end is watching because ACP sessions
// have no interactive terminal prompt.
func (a *approvals) askACP(
	ctx context.Context,
	s *session.Session,
	tool, kind, detail string,
	input json.RawMessage,
	options []*protocol.ApprovalOption,
) acpApprovalAnswer {
	if s == nil {
		return acpApprovalAnswer{Cancelled: true}
	}
	id := approvalID()
	p := &pendingApproval{session: s, reply: make(chan *protocol.AnswerApproval, 1)}
	a.mu.Lock()
	if a.pending == nil {
		a.pending = map[string]*pendingApproval{}
	}
	a.pending[id] = p
	a.mu.Unlock()

	seq, changed, ok := s.HoldApproval(&protocol.Approval{
		Id:      id,
		Tool:    tool,
		Detail:  detail,
		Input:   indentInput(input),
		Since:   timestamppb.Now(),
		Kind:    kind,
		Options: options,
	})
	status := protocol.AgentWorking
	defer func() {
		a.mu.Lock()
		delete(a.pending, id)
		a.mu.Unlock()
		if ok {
			s.FinishApproval(seq, id, status)
		}
	}()
	if !ok {
		return acpApprovalAnswer{Cancelled: true}
	}

	select {
	case r := <-p.reply:
		if r == nil || r.GetDecision() == "" {
			status = protocol.AgentIdle
			return acpApprovalAnswer{Cancelled: true}
		}
		return acpApprovalAnswer{
			Decision: r.GetDecision(),
			Option:   r.GetOption(),
			Message:  r.GetMessage(),
		}
	case <-s.Done():
		status = protocol.AgentIdle
		return acpApprovalAnswer{Cancelled: true}
	case <-changed:
		status = protocol.AgentIdle
		return acpApprovalAnswer{Cancelled: true}
	case <-ctx.Done():
		status = protocol.AgentIdle
		return acpApprovalAnswer{Cancelled: true}
	}
}

// answer passes the user's decision to the approval sessionID's agent waits
// for.
func (a *approvals) answer(sessionID string, req *protocol.AnswerApproval) error {
	switch req.GetDecision() {
	case protocol.DecisionAllow, protocol.DecisionDeny, protocol.DecisionTerminal:
	default:
		return fmt.Errorf("unknown decision %q", req.GetDecision())
	}
	a.mu.Lock()
	p, ok := a.pending[req.GetApprovalId()]
	a.mu.Unlock()
	if !ok || p.session.ID() != sessionID {
		return fmt.Errorf("the approval was answered or withdrawn")
	}
	select {
	case p.reply <- req:
	default: // answered twice at once; the first stands
	}
	return nil
}

// abortSession denies all pending approvals belonging to sessionID so any
// blocked PermissionRequest hook unblocks immediately when a turn is aborted.
func (a *approvals) abortSession(sessionID string) {
	a.mu.Lock()
	var targets []*pendingApproval
	var ids []string
	for id, p := range a.pending {
		if p.session != nil && p.session.ID() == sessionID {
			targets = append(targets, p)
			ids = append(ids, id)
		}
	}
	a.mu.Unlock()
	for i, p := range targets {
		select {
		case p.reply <- &protocol.AnswerApproval{
			SessionId:  sessionID,
			ApprovalId: ids[i],
			Decision:   protocol.DecisionDeny,
			Message:    "The user interrupted the turn.",
		}:
		default:
		}
	}
}

// cancelSession cancels all pending approvals belonging to sessionID with an
// empty decision so ACP permission waits return the ACP cancelled outcome.
func (a *approvals) cancelSession(sessionID string) {
	a.mu.Lock()
	var targets []*pendingApproval
	for _, p := range a.pending {
		if p.session != nil && p.session.ID() == sessionID {
			targets = append(targets, p)
		}
	}
	a.mu.Unlock()
	for _, p := range targets {
		select {
		case p.reply <- nil:
		default:
		}
	}
}

func approvalID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// indentInput is a tool call's arguments as the user reads them.
func indentInput(input json.RawMessage) string {
	if len(input) == 0 {
		return ""
	}
	var buf bytes.Buffer
	if json.Indent(&buf, input, "", "  ") != nil {
		return ""
	}
	out := buf.Bytes()
	if len(out) > maxApprovalInput {
		out = out[:maxApprovalInput]
		for len(out) > 0 && !utf8.Valid(out) {
			out = out[:len(out)-1] // not inside a rune
		}
		return string(out) + "\n…"
	}
	return string(out)
}
