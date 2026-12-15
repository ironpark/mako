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
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/launchgate"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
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
	// ConfigDir is the daemon's configuration folder ("" when unavailable).
	ConfigDir string
	// ConfigDirErr is why ConfigDir is unavailable, if it is.
	ConfigDirErr error
	// StageRoot is the daemon's attachment staging folder ("" when unavailable).
	StageRoot string
	// StageRootErr is why StageRoot is unavailable, if it is.
	StageRootErr error
	// CoreBinary is the path to the mako-core helper binary ("" when disabled).
	CoreBinary string
	// CoreBuildHash is the daemon's build hash passed to mako-core.
	CoreBuildHash string
	// IsolateHome reports whether Mako's global isolated home is enabled.
	IsolateHome bool
	// Confinement confines the daemon's sandboxed launches.
	Confinement launchgate.Confinement
	// MaxDetachedLogBytes caps detached session core output rings when > 0.
	MaxDetachedLogBytes int64
}

// GetRunDir returns c.RunDir and c.RunDirErr.
func (c RuntimeConfig) GetRunDir() (string, error) {
	if c.RunDirErr != nil {
		return "", c.RunDirErr
	}
	return c.RunDir, nil
}

// GetConfigDir returns c.ConfigDir and c.ConfigDirErr.
func (c RuntimeConfig) GetConfigDir() (string, error) {
	if c.ConfigDirErr != nil {
		return "", c.ConfigDirErr
	}
	return c.ConfigDir, nil
}

// GetStageRoot returns c.StageRoot and c.StageRootErr.
func (c RuntimeConfig) GetStageRoot() (string, error) {
	if c.StageRootErr != nil {
		return "", c.StageRootErr
	}
	return c.StageRoot, nil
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

	// CompletedBefore is the first block index still streaming after a native
	// bridge reports completion. Zero leaves reconciliation to log growth.
	CompletedBefore int32 `json:"-"`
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
	// SetSuggestion records a native follow-up suggestion for sessionID.
	SetSuggestion(sessionID, text string)
	// ClearSuggestion removes any active follow-up suggestion for sessionID.
	ClearSuggestion(sessionID string)
}

// ApprovalAnswer is the result of waiting for a user decision on an interactive
// permission request.
type ApprovalAnswer struct {
	Decision  string
	Option    string
	Message   string
	Cancelled bool
}

// ApprovalBroker is the daemon's pending tool-approval registry.
type ApprovalBroker interface {
	// AbortApprovals fails every approval sessionID is waiting on with a deny decision.
	AbortApprovals(sessionID string)
	// CancelApprovals cancels every approval sessionID is waiting on with an empty decision.
	CancelApprovals(sessionID string)
	// AskApproval surfaces a permission request as a Mako approval card and waits
	// for the user's answer, cancellation, or session exit.
	AskApproval(
		ctx context.Context,
		s *session.Session,
		tool, kind, detail string,
		input json.RawMessage,
		options []*protocol.ApprovalOption,
	) ApprovalAnswer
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
	// SetAutoTitle sets a session's auto-title unconditionally for run.
	SetAutoTitle(run *sessionstore.Run, sessionID, title string)
}

// TurnLifecycleHooks are the daemon reactions to a bridge's turn and
// capability transitions.
type TurnLifecycleHooks interface {
	// TurnDone runs the daemon's end-of-turn hooks for s.
	TurnDone(s *session.Session)
	// RefreshDynamicCaps recomputes s's dynamic capabilities. Must be called
	// without holding bridge or session locks.
	RefreshDynamicCaps(s *session.Session)
	// CheckpointTurn captures a turn start checkpoint for s.
	CheckpointTurn(ctx context.Context, s *session.Session, seq int64, ev agent.Event)
	// EndTurn closes the open turn checkpoint tracker for sessionID at seq.
	EndTurn(sessionID string, seq int64)
	// BindExecTokens binds a session's daemon tokens to the promoted exec ref.
	BindExecTokens(sessionID string, ref sessionstore.ExecRef)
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

// SetSuggestion invokes h.Live.SetSuggestion if h.Live is non-nil.
func (h Hooks) SetSuggestion(sessionID, text string) {
	if h.Live != nil {
		h.Live.SetSuggestion(sessionID, text)
	}
}

// ClearSuggestion invokes h.Live.ClearSuggestion if h.Live is non-nil.
func (h Hooks) ClearSuggestion(sessionID string) {
	if h.Live != nil {
		h.Live.ClearSuggestion(sessionID)
	}
}

// AbortApprovals invokes h.Approvals.AbortApprovals if h.Approvals is non-nil.
func (h Hooks) AbortApprovals(sessionID string) {
	if h.Approvals != nil {
		h.Approvals.AbortApprovals(sessionID)
	}
}

// CancelApprovals invokes h.Approvals.CancelApprovals if h.Approvals is non-nil.
func (h Hooks) CancelApprovals(sessionID string) {
	if h.Approvals != nil {
		h.Approvals.CancelApprovals(sessionID)
	}
}

// AskApproval invokes h.Approvals.AskApproval, or returns Cancelled when nil.
func (h Hooks) AskApproval(
	ctx context.Context,
	s *session.Session,
	tool, kind, detail string,
	input json.RawMessage,
	options []*protocol.ApprovalOption,
) ApprovalAnswer {
	if h.Approvals == nil {
		return ApprovalAnswer{Cancelled: true}
	}
	return h.Approvals.AskApproval(ctx, s, tool, kind, detail, input, options)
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

// SetAutoTitle invokes h.Conversations.SetAutoTitle if h.Conversations is non-nil.
func (h Hooks) SetAutoTitle(run *sessionstore.Run, sessionID, title string) {
	if h.Conversations != nil {
		h.Conversations.SetAutoTitle(run, sessionID, title)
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

// CheckpointTurn invokes h.Turns.CheckpointTurn if h.Turns is non-nil.
func (h Hooks) CheckpointTurn(ctx context.Context, s *session.Session, seq int64, ev agent.Event) {
	if h.Turns != nil {
		h.Turns.CheckpointTurn(ctx, s, seq, ev)
	}
}

// EndTurn invokes h.Turns.EndTurn if h.Turns is non-nil.
func (h Hooks) EndTurn(sessionID string, seq int64) {
	if h.Turns != nil {
		h.Turns.EndTurn(sessionID, seq)
	}
}

// BindExecTokens invokes h.Turns.BindExecTokens if h.Turns is non-nil.
func (h Hooks) BindExecTokens(sessionID string, ref sessionstore.ExecRef) {
	if h.Turns != nil {
		h.Turns.BindExecTokens(sessionID, ref)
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

// NewRunID generates a random 8-byte hex execution/session identifier.
func NewRunID() string {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		panic(fmt.Sprintf("mako: no entropy for run id: %v", err))
	}
	return hex.EncodeToString(buf[:])
}

// ExecOriginForRun returns the sessionstore.ExecOrigin recorded on run.
func ExecOriginForRun(run *sessionstore.Run) sessionstore.ExecOrigin {
	if run == nil {
		return sessionstore.ExecOrigin{}
	}
	rp := run.Persist()
	return sessionstore.ExecOrigin{
		SandboxFloor: rp.Launch.Sandbox,
		ParentID:     rp.Launch.ParentID,
		ParentNodeID: rp.Launch.ParentNodeID,
	}
}

// TruncateUTF8 trims s to at most maxBytes without splitting a multi-byte UTF-8 rune.
func TruncateUTF8(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// TruncateUTF8Tail keeps at most maxBytes from the end of s without splitting
// a leading multi-byte UTF-8 rune.
func TruncateUTF8Tail(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

// LastNonEmptyLine returns the final non-blank trimmed line of s (capped at
// 240 UTF-8 bytes with a trailing ellipsis), or "".
func LastNonEmptyLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	for _, line := range slices.Backward(lines) {
		if l := strings.TrimSpace(line); l != "" {
			if len(l) > 240 {
				return TruncateUTF8(l, 240) + "…"
			}
			return l
		}
	}
	return ""
}

// ErrDeliveryTransient marks a pre-write delivery rejection that is transient
// (for example, a full prompt queue) so callers can retry safely.
var ErrDeliveryTransient = errors.New("delivery transiently rejected")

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
