package customactions

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// SessionSummary describes a peer-visible session exposed to mako.sessions.*
// and mako.on(...) handlers in actions.js.
type SessionSummary struct {
	ID              string `json:"id"`
	NodeID          string `json:"nodeId"`
	Agent           string `json:"agent"`
	Profile         string `json:"profile,omitempty"`
	Name            string `json:"name,omitempty"`
	Title           string `json:"title,omitempty"`
	Project         string `json:"project,omitempty"`
	Branch          string `json:"branch,omitempty"`
	State           string `json:"state,omitempty"`
	Status          string `json:"status,omitempty"`
	ParentSessionID string `json:"parentSessionId,omitempty"`
}

// OpenSessionRequest configures mako.sessions.open(...).
type OpenSessionRequest struct {
	Agent    string   `json:"agent"`
	Profile  string   `json:"profile,omitempty"`
	Project  string   `json:"project,omitempty"`
	Prompt   string   `json:"prompt,omitempty"`
	Name     string   `json:"name,omitempty"`
	Args     []string `json:"args,omitempty"`
	Worktree bool     `json:"worktree,omitempty"`
	Branch   string   `json:"branch,omitempty"`
}

// SendSessionRequest configures mako.sessions.send(...).
type SendSessionRequest struct {
	SessionID string `json:"sessionId"`
	Text      string `json:"text"`
	Enter     bool   `json:"enter"`
	Raw       bool   `json:"raw,omitempty"`
}

// LifecycleEvent is the payload delivered to mako.on(...) handlers.
type LifecycleEvent struct {
	Event          string `json:"event"`
	NodeID         string `json:"nodeId"`
	SessionID      string `json:"sessionId"`
	Agent          string `json:"agent"`
	Profile        string `json:"profile,omitempty"`
	Name           string `json:"name,omitempty"`
	Title          string `json:"title,omitempty"`
	Project        string `json:"project,omitempty"`
	Branch         string `json:"branch,omitempty"`
	State          string `json:"state,omitempty"`
	Status         string `json:"status,omitempty"`
	PreviousStatus string `json:"previousStatus,omitempty"`
	TurnID         string `json:"turnId,omitempty"`
	ExitCode       *int64 `json:"exitCode,omitempty"`
}

// Host bridges actions.js host calls (mako.sessions.{list,open,send,rename})
// onto the daemon's validated session paths.
type Host interface {
	NodeID() string
	ListSessions(ctx context.Context) ([]SessionSummary, error)
	OpenSession(ctx context.Context, req OpenSessionRequest) (SessionSummary, error)
	SendSession(ctx context.Context, req SendSessionRequest) (SessionSummary, error)
	RenameSession(ctx context.Context, sessionID, name string) (SessionSummary, error)
}

type callerSessionIDKey struct{}

func withCallerSessionID(ctx context.Context, sessionID string) context.Context {
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return ctx
	}
	return context.WithValue(ctx, callerSessionIDKey{}, sessionID)
}

// CallerSessionID returns the invoking session ID bound to ctx for the active
// custom action or lifecycle hook run, or "" for sessionless invocations.
func CallerSessionID(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	v, _ := ctx.Value(callerSessionIDKey{}).(string)
	return v
}

type promptOutcome struct {
	Value     string `json:"value"`
	Cancelled bool   `json:"cancelled"`
}

type activePrompt struct {
	seq    uint64
	genID  uint64
	runID  string
	prompt *protocol.ActionPrompt
	done   func(promptOutcome)
}

const (
	maxOpenPrompts      = 32
	maxAnsweredHistory  = 256
	promptWatchChanSize = 64
)

// promptBroker coordinates cross-device first-answer-wins interactive prompts
// for mako.input(...) and mako.pick(...).
type promptBroker struct {
	mu          sync.Mutex
	nextSeq     uint64
	nextSubID   uint64
	open        map[string]*activePrompt
	answered    map[string]bool
	answeredOrd []string
	subs        map[uint64]chan *protocol.ActionPromptEvent
}

func newPromptBroker() *promptBroker {
	return &promptBroker{
		open:     map[string]*activePrompt{},
		answered: map[string]bool{},
		subs:     map[uint64]chan *protocol.ActionPromptEvent{},
	}
}

func randomHexID(prefix string) string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return prefix + hex.EncodeToString(b[:])
}

func (b *promptBroker) openPrompt(genID uint64, p *protocol.ActionPrompt, onDone func(promptOutcome)) (string, error) {
	if strings.TrimSpace(p.GetRunId()) == "" {
		return "", errors.New("interactive prompt requires an active run")
	}
	b.mu.Lock()
	if len(b.open) >= maxOpenPrompts {
		b.mu.Unlock()
		return "", fmt.Errorf("too many concurrent action prompts (%d)", maxOpenPrompts)
	}
	if p.PromptId == "" {
		p.PromptId = randomHexID("ap-")
	}
	if p.CreatedAtMs == 0 {
		p.CreatedAtMs = time.Now().UnixMilli()
	}
	b.nextSeq++
	cloned := proto.CloneOf(p)
	b.open[cloned.PromptId] = &activePrompt{
		seq:    b.nextSeq,
		genID:  genID,
		runID:  cloned.GetRunId(),
		prompt: cloned,
		done:   onDone,
	}
	ev := &protocol.ActionPromptEvent{
		PromptId: cloned.GetPromptId(),
		NodeId:   cloned.GetNodeId(),
		Opened:   true,
		Prompt:   proto.CloneOf(cloned),
	}
	b.broadcastLocked(ev)
	b.mu.Unlock()
	return cloned.GetPromptId(), nil
}

func validPickValue(items []*protocol.ActionPromptItem, value string) bool {
	for _, it := range items {
		if it.GetId() == value {
			return true
		}
	}
	return false
}

func (b *promptBroker) answer(promptID, value string, cancelled bool) (*protocol.AnswerActionPromptResult, error) {
	promptID = strings.TrimSpace(promptID)
	res := &protocol.AnswerActionPromptResult{PromptId: promptID}
	if promptID == "" {
		return res, nil
	}

	b.mu.Lock()
	ap, ok := b.open[promptID]
	if !ok {
		res.AlreadyAnswered = b.answered[promptID]
		b.mu.Unlock()
		return res, nil
	}
	if !cancelled && ap.prompt.GetKind() == protocol.ActionPromptKindPick {
		if !validPickValue(ap.prompt.GetItems(), value) {
			b.mu.Unlock()
			return nil, fmt.Errorf("invalid choice %q for pick prompt %q", value, promptID)
		}
	}
	delete(b.open, promptID)
	b.recordAnsweredLocked(promptID)
	ev := &protocol.ActionPromptEvent{
		PromptId:  promptID,
		NodeId:    ap.prompt.GetNodeId(),
		Closed:    true,
		Cancelled: cancelled,
		Prompt:    proto.CloneOf(ap.prompt),
	}
	b.broadcastLocked(ev)
	done := ap.done
	b.mu.Unlock()

	res.Accepted = true
	if done != nil {
		done(promptOutcome{Value: value, Cancelled: cancelled})
	}
	return res, nil
}

// cancelPrompt closes and cancels a single open prompt by ID (for example when
// a background mako.on / mako.every prompt times out).
func (b *promptBroker) cancelPrompt(promptID string) {
	if promptID == "" {
		return
	}
	var done func(promptOutcome)
	b.mu.Lock()
	if ap, ok := b.open[promptID]; ok {
		delete(b.open, promptID)
		b.recordAnsweredLocked(promptID)
		b.broadcastLocked(&protocol.ActionPromptEvent{
			PromptId:  promptID,
			NodeId:    ap.prompt.GetNodeId(),
			Closed:    true,
			Cancelled: true,
			Prompt:    proto.CloneOf(ap.prompt),
		})
		done = ap.done
	}
	b.mu.Unlock()
	if done != nil {
		done(promptOutcome{Cancelled: true})
	}
}

// cancelRun closes and dismisses all still-open prompts belonging to runID
// (when an action call context is cancelled or times out).
func (b *promptBroker) cancelRun(runID string) {
	if runID == "" {
		return
	}
	var callbacks []func(promptOutcome)
	b.mu.Lock()
	for id, ap := range b.open {
		if ap.runID != runID {
			continue
		}
		delete(b.open, id)
		b.recordAnsweredLocked(id)
		b.broadcastLocked(&protocol.ActionPromptEvent{
			PromptId:  id,
			NodeId:    ap.prompt.GetNodeId(),
			Closed:    true,
			Cancelled: true,
			Prompt:    proto.CloneOf(ap.prompt),
		})
		if ap.done != nil {
			callbacks = append(callbacks, ap.done)
		}
	}
	b.mu.Unlock()

	for _, fn := range callbacks {
		fn(promptOutcome{Cancelled: true})
	}
}

// cancelGeneration closes and dismisses all open prompts belonging to genID
// after that generation has been closed.
func (b *promptBroker) cancelGeneration(genID uint64) {
	if genID == 0 {
		return
	}
	var callbacks []func(promptOutcome)
	b.mu.Lock()
	for id, ap := range b.open {
		if ap.genID != genID {
			continue
		}
		delete(b.open, id)
		b.recordAnsweredLocked(id)
		b.broadcastLocked(&protocol.ActionPromptEvent{
			PromptId:  id,
			NodeId:    ap.prompt.GetNodeId(),
			Closed:    true,
			Cancelled: true,
			Prompt:    proto.CloneOf(ap.prompt),
		})
		if ap.done != nil {
			callbacks = append(callbacks, ap.done)
		}
	}
	b.mu.Unlock()

	for _, fn := range callbacks {
		fn(promptOutcome{Cancelled: true})
	}
}

// cancelAll closes and dismisses all open prompts (on daemon shutdown).
func (b *promptBroker) cancelAll() {
	var callbacks []func(promptOutcome)
	b.mu.Lock()
	for id, ap := range b.open {
		delete(b.open, id)
		b.recordAnsweredLocked(id)
		b.broadcastLocked(&protocol.ActionPromptEvent{
			PromptId:  id,
			NodeId:    ap.prompt.GetNodeId(),
			Closed:    true,
			Cancelled: true,
			Prompt:    proto.CloneOf(ap.prompt),
		})
		if ap.done != nil {
			callbacks = append(callbacks, ap.done)
		}
	}
	b.mu.Unlock()

	for _, fn := range callbacks {
		fn(promptOutcome{Cancelled: true})
	}
}

func (b *promptBroker) recordAnsweredLocked(id string) {
	if b.answered[id] {
		return
	}
	b.answered[id] = true
	b.answeredOrd = append(b.answeredOrd, id)
	if len(b.answeredOrd) > maxAnsweredHistory {
		evict := b.answeredOrd[0]
		b.answeredOrd = b.answeredOrd[1:]
		delete(b.answered, evict)
	}
}

func (b *promptBroker) broadcastLocked(ev *protocol.ActionPromptEvent) {
	for _, ch := range b.subs {
		select {
		case ch <- proto.CloneOf(ev):
		default:
			// Drop oldest queued notification on slow subscriber to prevent head-of-line stall.
			select {
			case <-ch:
			default:
			}
			select {
			case ch <- proto.CloneOf(ev):
			default:
			}
		}
	}
}

func (b *promptBroker) watch(ctx context.Context, fn func(*protocol.ActionPromptEvent) error) error {
	b.mu.Lock()
	b.nextSubID++
	subID := b.nextSubID
	ch := make(chan *protocol.ActionPromptEvent, promptWatchChanSize)

	// Snapshot currently waiting prompts in creation order so newly connected
	// devices immediately surface already-open prompts.
	initial := make([]*activePrompt, 0, len(b.open))
	for _, ap := range b.open {
		initial = append(initial, ap)
	}
	slices.SortFunc(initial, func(a, c *activePrompt) int {
		switch {
		case a.seq < c.seq:
			return -1
		case a.seq > c.seq:
			return 1
		default:
			return 0
		}
	})
	snapshot := make([]*protocol.ActionPromptEvent, len(initial))
	for i, ap := range initial {
		snapshot[i] = &protocol.ActionPromptEvent{
			PromptId: ap.prompt.GetPromptId(),
			NodeId:   ap.prompt.GetNodeId(),
			Opened:   true,
			Prompt:   proto.CloneOf(ap.prompt),
		}
	}
	b.subs[subID] = ch
	b.mu.Unlock()

	defer func() {
		b.mu.Lock()
		delete(b.subs, subID)
		b.mu.Unlock()
	}()

	for _, ev := range snapshot {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := fn(ev); err != nil {
			return err
		}
	}

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case ev := <-ch:
			if err := fn(ev); err != nil {
				return err
			}
		}
	}
}
