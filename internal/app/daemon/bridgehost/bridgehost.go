// Package bridgehost is the minimal contract between package daemon and the
// session bridge runtimes it hosts (codexbridge today, acpbridge and
// ompbridge next).
//
// Static daemon values travel in the immutable RuntimeConfig value; the
// already thread-safe domain objects (*session.Session, *sessionstore.Store,
// *sessionstore.Run) are handed to bridges directly; and only the five
// daemon-global side effects a bridge cannot own are interfaces, grouped in
// Hooks.
package bridgehost

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"log/slog"
	"slices"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/launchgate"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// RuntimeConfig is an immutable snapshot of the daemon-wide values a bridge
// runtime reads. The daemon builds one per bridge operation, so a bridge never
// calls back into the daemon for configuration.
type RuntimeConfig struct {
	// Lifetime is the daemon's run context; bridges outlive the request that
	// started them but end with it. Nil before the daemon runs.
	Lifetime context.Context
	// Log is the daemon's logger.
	Log *slog.Logger
	// RunDir is the daemon's private run folder ("" when unavailable).
	RunDir string
	// RunDirErr is why RunDir is unavailable, if it is.
	RunDirErr error
	// Confinement confines the daemon's sandboxed launches.
	Confinement launchgate.Confinement
}

// LifetimeOr is c.Lifetime, or fallback when the daemon has not started.
func (c RuntimeConfig) LifetimeOr(fallback context.Context) context.Context {
	if c.Lifetime != nil {
		return c.Lifetime
	}
	return fallback
}

// Logger returns c.Log, or a discard logger when c.Log is nil.
func (c RuntimeConfig) Logger() *slog.Logger {
	if c.Log != nil {
		return c.Log
	}
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// EffectiveConfinement returns c.Confinement, or launchgate.SystemSandbox{}.
func (c RuntimeConfig) EffectiveConfinement() launchgate.Confinement {
	if c.Confinement != nil {
		return c.Confinement
	}
	return launchgate.SystemSandbox{}
}

// LivePost is what a bridge streams of a turn: pieces of a step of the turn
// of a session's agent, or of its subagent, named turn:index, the first post
// of a step with none, and end with the last.
type LivePost struct {
	Session string      `json:"session"`
	Token   string      `json:"token"`
	Agent   string      `json:"agent"`
	Step    string      `json:"step"`
	End     bool        `json:"end"`
	Pieces  []LivePiece `json:"pieces"`
}

// LivePiece is one piece of a LivePost.
type LivePiece struct {
	Kind  string `json:"k"` // text, thinking, tool, or input: a tool's arguments
	Index int32  `json:"i"`
	Text  string `json:"t"`
	Tool  string `json:"n"`
}

// LiveSink is the daemon's live reply stream.
type LiveSink interface {
	// TakeLive records p and reports whether it opened its step.
	TakeLive(p LivePost) (first bool)
	// NotifyLiveChanged tells live followers that sessionID's state changed.
	NotifyLiveChanged(sessionID string)
	// ClearLive drops sessionID's live replies.
	ClearLive(sessionID string)
}

// ApprovalBroker is the daemon's pending tool-approval registry.
type ApprovalBroker interface {
	// AbortApprovals fails every approval sessionID is waiting on.
	AbortApprovals(sessionID string)
}

// SecretBroker is the daemon's agent secret-request registry.
type SecretBroker interface {
	// AbortSecretAsks fails every secret request sessionID is waiting on.
	AbortSecretAsks(sessionID string)
	// EndSessionSecrets releases the secrets sessionID was granted.
	EndSessionSecrets(sessionID string)
}

// ConversationBinder ties a session to the agent conversation it runs.
type ConversationBinder interface {
	// BindConversation records that s runs conversation id, logged at path.
	BindConversation(s *session.Session, id, path string) error
	// RefreshActivity re-reads s's transcript activity.
	RefreshActivity(s *session.Session)
}

// TurnLifecycleHooks are the daemon reactions to a bridge's turn and
// capability transitions.
type TurnLifecycleHooks interface {
	// TurnDone runs the daemon's end-of-turn hooks for s.
	TurnDone(s *session.Session)
	// RefreshDynamicCaps recomputes s's dynamic capabilities. Must be called
	// without holding bridge or session locks.
	RefreshDynamicCaps(s *session.Session)
}

// Hooks are the daemon-global side effects a bridge triggers.
type Hooks struct {
	Live          LiveSink
	Approvals     ApprovalBroker
	Secrets       SecretBroker
	Conversations ConversationBinder
	Turns         TurnLifecycleHooks
}

// TakeLive invokes h.Live.TakeLive if h.Live is non-nil.
func (h Hooks) TakeLive(p LivePost) bool {
	if h.Live == nil {
		return false
	}
	return h.Live.TakeLive(p)
}

// NotifyLiveChanged invokes h.Live.NotifyLiveChanged if h.Live is non-nil.
func (h Hooks) NotifyLiveChanged(sessionID string) {
	if h.Live != nil {
		h.Live.NotifyLiveChanged(sessionID)
	}
}

// ClearLive invokes h.Live.ClearLive if h.Live is non-nil.
func (h Hooks) ClearLive(sessionID string) {
	if h.Live != nil {
		h.Live.ClearLive(sessionID)
	}
}

// AbortApprovals invokes h.Approvals.AbortApprovals if h.Approvals is non-nil.
func (h Hooks) AbortApprovals(sessionID string) {
	if h.Approvals != nil {
		h.Approvals.AbortApprovals(sessionID)
	}
}

// AbortSecretAsks invokes h.Secrets.AbortSecretAsks if h.Secrets is non-nil.
func (h Hooks) AbortSecretAsks(sessionID string) {
	if h.Secrets != nil {
		h.Secrets.AbortSecretAsks(sessionID)
	}
}

// EndSessionSecrets invokes h.Secrets.EndSessionSecrets if h.Secrets is non-nil.
func (h Hooks) EndSessionSecrets(sessionID string) {
	if h.Secrets != nil {
		h.Secrets.EndSessionSecrets(sessionID)
	}
}

// BindConversation invokes h.Conversations.BindConversation if h.Conversations is non-nil.
func (h Hooks) BindConversation(s *session.Session, id, path string) error {
	if h.Conversations == nil {
		return nil
	}
	return h.Conversations.BindConversation(s, id, path)
}

// RefreshActivity invokes h.Conversations.RefreshActivity if h.Conversations is non-nil.
func (h Hooks) RefreshActivity(s *session.Session) {
	if h.Conversations != nil {
		h.Conversations.RefreshActivity(s)
	}
}

// TurnDone invokes h.Turns.TurnDone if h.Turns is non-nil.
func (h Hooks) TurnDone(s *session.Session) {
	if h.Turns != nil {
		h.Turns.TurnDone(s)
	}
}

// RefreshDynamicCaps invokes h.Turns.RefreshDynamicCaps if h.Turns is non-nil.
func (h Hooks) RefreshDynamicCaps(s *session.Session) {
	if h.Turns != nil {
		h.Turns.RefreshDynamicCaps(s)
	}
}

// ToProtoModels converts agent.ModelInfo entries into protocol.AgentModel protos.
func ToProtoModels(in []agent.ModelInfo) []*protocol.AgentModel {
	out := make([]*protocol.AgentModel, len(in))
	for i, m := range in {
		out[i] = &protocol.AgentModel{
			Id:       m.ID,
			Name:     m.Name,
			Efforts:  slices.Clone(m.Efforts),
			Overflow: m.Overflow,
		}
	}
	return out
}

// NewUUID generates a random RFC 4122 version 4 UUID string.
func NewUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	b[6] = (b[6] & 15) | 64
	b[8] = (b[8] & 63) | 128
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// DeliveryStatus classifies the outcome of a native prompt or inter-agent
// message delivery attempt so callers know whether PTY fallback or retry is safe.
type DeliveryStatus int

const (
	// DeliveryUnsupported means no native delivery path exists for this session;
	// falling back to PTY typing is safe.
	DeliveryUnsupported DeliveryStatus = iota
	// DeliveryAccepted means the native backend confirmed receipt; do not fall
	// back to PTY or retry.
	DeliveryAccepted
	// DeliveryUnsentError means delivery was rejected before request bytes were
	// accepted by the backend (for example, bridge disconnected, queue full, or
	// explicit RPC rejection). Headless sessions fail closed; PTY-backed sessions
	// may fall back according to caller policy.
	DeliveryUnsentError
	// DeliveryUncertain means request bytes were already written to the native
	// transport before the acknowledgment was lost or timed out. Callers MUST NOT
	// fall back to PTY typing or automatically retry, to prevent duplicate submission.
	DeliveryUncertain
)
