package daemon

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"

	omprpc "github.com/can1357/oh-my-pi/sdk/go/omp-rpc"
	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/codex/appserver"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/agent/transcript"
	"github.com/ironpark/mako/internal/app/daemon/bridgehost"
	"github.com/ironpark/mako/internal/app/daemon/codexbridge"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// DeliveryStatus is bridgehost.DeliveryStatus: how a native prompt or
// inter-agent message delivery attempt fared.
type DeliveryStatus = bridgehost.DeliveryStatus

const (
	DeliveryUnsupported = bridgehost.DeliveryUnsupported
	DeliveryAccepted    = bridgehost.DeliveryAccepted
	DeliveryUnsentError = bridgehost.DeliveryUnsentError
	DeliveryUncertain   = bridgehost.DeliveryUncertain
)

// ErrDeliveryUncertain marks an error whose underlying request left on the wire
// without an acknowledgment.
var ErrDeliveryUncertain = agent.ErrDeliveryUncertain

// errDeliveryTransient marks a pre-write delivery rejection that is transient
// (for example, a full prompt queue) so handleSessionAction does not wrap it
// as a permanent CodeNotTaken refusal and AHP/front-ends can retry with the
// same client_seq.
var errDeliveryTransient = bridgehost.ErrDeliveryTransient

type uncertainDeliveryErr struct {
	coded *protocol.CodedError
	cause error
}

func (e *uncertainDeliveryErr) Error() string { return e.coded.Message }

func (e *uncertainDeliveryErr) Unwrap() []error {
	if e.cause != nil {
		return []error{ErrDeliveryUncertain, e.coded, e.cause}
	}
	return []error{ErrDeliveryUncertain, e.coded}
}

func newUncertainDeliveryError(cause error) error {
	msg := ErrDeliveryUncertain.Error()
	if cause != nil && strings.TrimSpace(cause.Error()) != "" {
		msg = fmt.Sprintf("%s (%s)", msg, cause.Error())
	}
	return &uncertainDeliveryErr{
		coded: &protocol.CodedError{
			Code:    protocol.CodeDeliveryUncertain,
			Message: msg,
		},
		cause: cause,
	}
}

// turnSubmitter unifies native user-turn submission and turn interruption across
// headless bridges (OMP RPC, ACP) and PTY-backed bridge controllers (Codex app-server).
type turnSubmitter interface {
	SubmitUserTurn(ctx context.Context, text string) (DeliveryStatus, error)
	InterruptTurn(ctx context.Context) (DeliveryStatus, error)
	HeadlessLabel() string
}

// modeTurnSubmitter is an optional extension implemented by native turn
// controllers that distinguish queued follow-up prompts from mid-turn steering.
type modeTurnSubmitter interface {
	SubmitUserTurnWithMode(ctx context.Context, text string, mode agent.SubmitMode) (DeliveryStatus, error)
}

func submitModeFromProto(m protocol.SubmitMode) agent.SubmitMode {
	switch m {
	case protocol.SubmitMode_SUBMIT_MODE_STEER:
		return agent.SubmitSteer
	case protocol.SubmitMode_SUBMIT_MODE_QUEUE:
		return agent.SubmitQueue
	default:
		return agent.SubmitDefault
	}
}

func (b *ompRPCBridge) HeadlessLabel() string { return "OMP RPC" }

func (b *ompRPCBridge) SubmitUserTurn(ctx context.Context, text string) (DeliveryStatus, error) {
	return b.promptStatus(ctx, text)
}

func (b *ompRPCBridge) SubmitUserTurnWithMode(ctx context.Context, text string, mode agent.SubmitMode) (DeliveryStatus, error) {
	if mode != agent.SubmitSteer || b.session == nil || !protocol.AtWork(b.session.Info().GetStatus()) {
		return b.promptStatus(ctx, text)
	}
	if err := ompRPCPromptAllowed(text); err != nil {
		return DeliveryUnsentError, err
	}
	if err := b.d.admitOMPRPCPrompt(b); err != nil {
		return DeliveryUnsentError, err
	}
	if ctx != nil && ctx.Err() != nil {
		return DeliveryUnsentError, ctx.Err()
	}
	if b.closing.Load() || (b.ctx != nil && b.ctx.Err() != nil) || (b.client != nil && b.client.Err() != nil) || (b.client == nil && b.commands.Transport == nil) {
		return DeliveryUnsentError, errors.New("OMP RPC session is closed")
	}
	err := b.commands.Steer(ctx, omprpc.SteerCommand{Message: text})
	if err == nil {
		return DeliveryAccepted, nil
	}
	if _, ok := errors.AsType[*omprpc.CommandError](err); ok {
		return DeliveryUnsentError, err
	}
	return DeliveryUncertain, err
}

func (b *ompRPCBridge) InterruptTurn(ctx context.Context) (DeliveryStatus, error) {
	if err := b.abort(ctx); err != nil {
		return DeliveryUnsentError, err
	}
	return DeliveryAccepted, nil
}

func (b *ompRPCBridge) DeliverAgentMessages(ctx context.Context, _ *agentPeer, _ *session.Session, batch []agentMessage) (DeliveryStatus, error) {
	return b.promptStatus(ctx, b.d.agentPrompt(batch))
}

func (b *ompRPCBridge) promptStatus(ctx context.Context, text string) (DeliveryStatus, error) {
	if err := ompRPCPromptAllowed(text); err != nil {
		return DeliveryUnsentError, err
	}
	if err := b.d.admitOMPRPCPrompt(b); err != nil {
		return DeliveryUnsentError, err
	}
	if ctx != nil && ctx.Err() != nil {
		return DeliveryUnsentError, ctx.Err()
	}
	if b.closing.Load() || (b.ctx != nil && b.ctx.Err() != nil) || (b.client != nil && b.client.Err() != nil) || (b.client == nil && b.commands.Transport == nil) {
		return DeliveryUnsentError, errors.New("OMP RPC session is closed")
	}
	_, err := b.commands.Prompt(ctx, omprpc.PromptCommand{
		Message:           text,
		StreamingBehavior: omprpc.Ptr(omprpc.StreamingBehaviorFollowUp),
	})
	if err == nil {
		return DeliveryAccepted, nil
	}
	if _, ok := errors.AsType[*omprpc.CommandError](err); ok {
		return DeliveryUnsentError, err
	}
	return DeliveryUncertain, err
}

type codexTurnControl struct {
	d *Daemon
	s *session.Session
	b *codexbridge.Bridge
}

func (codexTurnControl) HeadlessLabel() string { return "" }

func (c codexTurnControl) SubmitUserTurn(ctx context.Context, text string) (DeliveryStatus, error) {
	return c.b.DeliverMessageStatus(ctx, text)
}

func (c codexTurnControl) SubmitUserTurnWithMode(ctx context.Context, text string, mode agent.SubmitMode) (DeliveryStatus, error) {
	return c.b.DeliverMessageWithModeStatus(ctx, text, mode)
}

func (c codexTurnControl) InterruptTurn(ctx context.Context) (DeliveryStatus, error) {
	res := c.d.abortCodexTurn(ctx, c.s, c.b, codexbridge.AbortOptions{})
	if res.HadActiveTurn {
		return DeliveryAccepted, nil
	}
	return DeliveryUnsupported, nil
}

func (c codexTurnControl) DeliverAgentMessages(ctx context.Context, _ *agentPeer, _ *session.Session, batch []agentMessage) (DeliveryStatus, error) {
	return c.b.DeliverMessageStatus(ctx, c.d.agentPrompt(batch))
}

func (d *Daemon) turnSubmitterFor(s *session.Session) (turnSubmitter, error) {
	if s == nil {
		return nil, nil
	}
	if s.IsHeadless() && s.Info().GetAgentProtocol() == agentspec.ProtocolOMPRPC {
		b, err := d.requireOMPRPCBridge(s.ID())
		if err != nil {
			return nil, err
		}
		return b, nil
	}
	if b := d.acpBridge(s.ID()); b != nil {
		return b, nil
	}
	if s.IsHeadless() {
		return nil, fmt.Errorf("headless session %q is not connected", s.ID())
	}
	if b := d.codexBridge(s.ID()); b != nil {
		return codexTurnControl{d: d, s: s, b: b}, nil
	}
	return nil, nil
}

func (d *Daemon) deliverNativeAgentMessages(peer *agentPeer, batch []agentMessage) (DeliveryStatus, error) {
	if len(batch) == 0 {
		return DeliveryUnsupported, nil
	}
	if peer.ctx != nil && peer.ctx.Err() != nil {
		return DeliveryUnsentError, peer.ctx.Err()
	}
	s, err := d.projectCaller(peer)
	if err != nil {
		return DeliveryUnsupported, err
	}
	info := s.Info()
	if info.GetAgentProtocol() == agentspec.ProtocolOMPRPC {
		b, err := d.requireOMPRPCBridge(peer.id)
		if err != nil {
			return DeliveryUnsentError, err
		}
		return b.DeliverAgentMessages(peer.ctx, peer, s, batch)
	}
	if b := d.acpBridge(peer.id); b != nil {
		return b.DeliverPrompt(peer.ctx, d.agentPrompt(batch))
	}
	if b := d.codexBridge(peer.id); b != nil {
		return codexTurnControl{d: d, s: s, b: b}.DeliverAgentMessages(peer.ctx, peer, s, batch)
	}
	// Sandboxed sessions never bypass their workspace sandbox via external host
	// sidecars or agentapi delivery: check d.sandboxed strictly before any
	// sidecar or MessageDeliverer call.
	if d.sandboxed(peer.id) {
		return DeliveryUnsupported, nil
	}
	convID := info.GetConversationId()
	if convID == "" {
		return DeliveryUnsupported, nil
	}
	deliverer, ok := agentreg.As[agent.MessageDeliverer](info.GetAgent())
	if !ok {
		return DeliveryUnsupported, nil
	}
	title := "Mako message"
	if len(batch) == 1 {
		var mesh []*protocol.SessionInfo
		switch {
		case batch[0].Event:
			title = "Mako window event"
		case batch[0].Note:
			title = "Mako note about " + d.agentLabel(batch[0].From, &mesh)
		default:
			title = "Mako message from " + d.agentLabel(batch[0].From, &mesh)
		}
	}
	body := d.agentPrompt(batch)
	env := s.TranscriptEnv()
	logPath := s.TranscriptPath()
	if logPath == "" {
		logPath = transcript.ExpectedLogPath(info.GetAgent(), env, convID)
	}
	appDataDir := appDataDirFromTranscriptPath(logPath)
	if _, hasSidecar := agentreg.As[agent.SidecarInstaller](info.GetAgent()); hasSidecar {
		st, err := d.deliverViaAgySidecarStatus(peer.ctx, sidecarPush{
			ID:             batch[len(batch)-1].ID,
			SessionID:      peer.id,
			ConversationID: convID,
			Title:          title,
			Text:           body,
			Home:           env["HOME"],
			AppDataDir:     appDataDir,
		})
		switch st {
		case DeliveryAccepted, DeliveryUncertain:
			return st, err
		case DeliveryUnsentError:
			d.log.Warn("sidecar delivery failed; trying direct message deliverer", "session", peer.id, "agent", info.GetAgent(), "err", err)
		}
	}
	if peer.ctx != nil && peer.ctx.Err() != nil {
		return DeliveryUnsentError, peer.ctx.Err()
	}
	if err := deliverer.DeliverMessage(peer.ctx, convID, title, body, env); err != nil {
		if errors.Is(err, agent.ErrDeliveryUnsupported) {
			return DeliveryUnsupported, nil
		}
		if errors.Is(err, agent.ErrDeliveryUncertain) {
			return DeliveryUncertain, err
		}
		return DeliveryUnsentError, err
	}
	return DeliveryAccepted, nil
}

// appDataDirFromTranscriptPath derives the runtime app data directory (e.g.
// ~/.gemini/antigravity-cli) from a brain-rooted transcript path
// (<appDataDir>/brain/<convID>/...).
func appDataDirFromTranscriptPath(logPath string) string {
	logPath = strings.TrimSpace(logPath)
	if logPath == "" {
		return ""
	}
	cur := filepath.Clean(logPath)
	for {
		if filepath.Base(cur) == "brain" {
			parent := filepath.Dir(cur)
			if parent == cur || parent == "." {
				return ""
			}
			return parent
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return ""
		}
		cur = parent
	}
}

type rewindBackend int

const (
	rewindBackendNone rewindBackend = iota
	rewindBackendACP
	rewindBackendTranscript
	rewindBackendThread
)

type sessionRewindEligibility struct {
	backend     rewindBackend
	dynamicCaps uint32
	reason      string
	code        string
}

func (e sessionRewindEligibility) err() error {
	if e.backend != rewindBackendNone {
		return nil
	}
	msg := e.reason
	if msg == "" {
		msg = "conversation rewind is not supported for this session"
	}
	if e.code != "" {
		return &protocol.CodedError{Code: e.code, Message: msg}
	}
	return errors.New(msg)
}

// evaluateSessionRewindEligibility is the single source of truth shared by
// computeDynamicSessionCaps and rewindSession. Pure state only — does not
// acquire store or bridge locks.
func (d *Daemon) evaluateSessionRewindEligibility(
	info *protocol.SessionInfo,
	saved *sessionstore.Record,
	hasLiveACPForkTip bool,
	liveThreadID string,
	configured map[string]agentspec.Agent,
) sessionRewindEligibility {
	if info == nil {
		return sessionRewindEligibility{reason: "rewind: missing session info"}
	}
	if config.IsSSHNodeID(info.GetNodeId()) || info.GetCaps()&protocol.CapDirectSSH != 0 {
		return sessionRewindEligibility{
			code:   protocol.CodeUnsupported,
			reason: "rewind requires a remote makod daemon on SSH hosts",
		}
	}
	if info.GetAgentProtocol() == agentspec.ProtocolOMPRPC || recordIsOMPRPC(saved) {
		return sessionRewindEligibility{
			reason: "conversation rewind is not supported for OMP RPC sessions",
		}
	}
	if recordIsACPFor(saved, info, configured) {
		caps := protocol.CapRewindFresh
		if hasLiveACPForkTip && info.GetConversationId() != "" {
			caps |= protocol.CapForkTip
		}
		return sessionRewindEligibility{
			backend:     rewindBackendACP,
			dynamicCaps: caps,
		}
	}
	agentName := info.GetAgent()
	if _, ok := agentreg.As[agent.TranscriptForker](agentName); ok {
		if info.GetConversationId() == "" {
			return sessionRewindEligibility{
				reason: fmt.Sprintf("%s rewind: session has no conversation to rewind", agentName),
			}
		}
		return sessionRewindEligibility{
			backend:     rewindBackendTranscript,
			dynamicCaps: protocol.CapRewind | protocol.CapRewindByMessageID | protocol.CapRewindFresh,
		}
	}
	if tr, ok := agentreg.As[agent.ThreadRewinder](agentName); ok && tr.SupportsThreadRewind() {
		if saved != nil && (saved.Def.ExternalRemote || (saved.Def.Request != nil && appserver.HasExternalRemoteFlag(saved.Def.Request.GetArgs()))) {
			return sessionRewindEligibility{
				reason: fmt.Sprintf("%s rewind: external --remote sessions are not supported", agentName),
			}
		}
		convID := info.GetConversationId()
		if convID == "" {
			convID = liveThreadID
		}
		if convID == "" {
			return sessionRewindEligibility{
				reason: fmt.Sprintf("%s rewind: session has no conversation to rewind", agentName),
			}
		}
		if !d.hasNativeAgentCLI(agentName, configured) {
			return sessionRewindEligibility{
				reason: fmt.Sprintf("%s rewind: requires native CLI", agentName),
			}
		}
		return sessionRewindEligibility{
			backend:     rewindBackendThread,
			dynamicCaps: protocol.CapRewind | protocol.CapRewindFresh,
		}
	}
	return sessionRewindEligibility{
		reason: fmt.Sprintf("conversation rewind is not supported for %q sessions", agentName),
	}
}

// nativeSessionDriver returns the native PTY agent.Driver for a session when
// it is not direct-SSH, OMP RPC, or ACP, and the configured command resolves to
// the agent's native executable (never a custom wrapper).
func (d *Daemon) nativeSessionDriver(
	info *protocol.SessionInfo,
	saved *sessionstore.Record,
	configured map[string]agentspec.Agent,
) (agent.Driver, bool) {
	if info == nil {
		return nil, false
	}
	if config.IsSSHNodeID(info.GetNodeId()) || info.GetCaps()&protocol.CapDirectSSH != 0 {
		return nil, false
	}
	if info.GetAgentProtocol() == agentspec.ProtocolOMPRPC || recordIsOMPRPC(saved) {
		return nil, false
	}
	if recordIsACPFor(saved, info, configured) {
		return nil, false
	}
	a, ok := agentspec.Lookup(info.GetAgent(), configured)
	if !ok || len(a.Command) == 0 {
		return nil, false
	}
	return nativeAgentDriver(info.GetAgent(), a.Command)
}

// computeSessionGoalCap returns protocol.CapGoal only when the session is
// running and its actual backend can set/manage goals: OMP RPC, a live Codex
// app-server bridge supporting goal RPCs, or a native PTY GoalSetter driver
// (never direct-SSH, ACP, custom wrappers, or unbridged Codex).
func (d *Daemon) computeSessionGoalCap(
	info *protocol.SessionInfo,
	saved *sessionstore.Record,
	hasLiveCodexGoal bool,
	configured map[string]agentspec.Agent,
) uint32 {
	if info == nil || info.GetState() != protocol.StateRunning {
		return 0
	}
	if config.IsSSHNodeID(info.GetNodeId()) || info.GetCaps()&protocol.CapDirectSSH != 0 {
		return 0
	}
	if info.GetAgentProtocol() == agentspec.ProtocolOMPRPC || recordIsOMPRPC(saved) {
		return protocol.CapGoal
	}
	if hasLiveCodexGoal {
		return protocol.CapGoal
	}
	if drv, ok := d.nativeSessionDriver(info, saved, configured); ok {
		if _, canSet := drv.(agent.GoalCommands); canSet {
			return protocol.CapGoal
		}
	}
	return 0
}

// computeSessionQueueSteerCap returns protocol.CapQueueSteer only when the
// session is running and its actual backend supports explicit queue vs. steer
// prompt submission while working: OMP RPC, a live Codex app-server bridge, or
// a native PTY QueueSteer driver (never direct-SSH, ACP, or custom wrappers).
func (d *Daemon) computeSessionQueueSteerCap(
	info *protocol.SessionInfo,
	saved *sessionstore.Record,
	hasLiveCodexBridge bool,
	configured map[string]agentspec.Agent,
) uint32 {
	if info == nil || info.GetState() != protocol.StateRunning {
		return 0
	}
	if config.IsSSHNodeID(info.GetNodeId()) || info.GetCaps()&protocol.CapDirectSSH != 0 {
		return 0
	}
	if info.GetAgentProtocol() == agentspec.ProtocolOMPRPC || recordIsOMPRPC(saved) {
		return protocol.CapQueueSteer
	}
	if hasLiveCodexBridge {
		return protocol.CapQueueSteer
	}
	if drv, ok := d.nativeSessionDriver(info, saved, configured); ok {
		if _, canQS := drv.(agent.QueueSteer); canQS {
			return protocol.CapQueueSteer
		}
	}
	return 0
}

// computeDynamicSessionCaps computes the dynamic capability bits (bits 8..11,
// bit 17 / CapGoal, and bit 18 / CapQueueSteer) for a session without acquiring
// store locks.
func (d *Daemon) computeDynamicSessionCaps(
	info *protocol.SessionInfo,
	saved *sessionstore.Record,
	hasLiveACPForkTip bool,
	configured map[string]agentspec.Agent,
) uint32 {
	hasLiveCodexBridge := false
	hasLiveCodexGoal := false
	if d != nil && info != nil && info.GetId() != "" && info.GetState() == protocol.StateRunning {
		if cb := d.codexBridge(info.GetId()); cb != nil {
			hasLiveCodexBridge = true
			canEdit, _ := cb.GoalActionCapabilities()
			hasLiveCodexGoal = canEdit
		}
	}
	return d.evaluateSessionRewindEligibility(info, saved, hasLiveACPForkTip, "", configured).dynamicCaps |
		d.computeSessionGoalCap(info, saved, hasLiveCodexGoal, configured) |
		d.computeSessionQueueSteerCap(info, saved, hasLiveCodexBridge, configured)
}

// nativeAgentDriver resolves command[0] via agent.Find / exec.LookPath and
// returns the driver when it is the native executable for agentName. Shared by
// hasNativeAgentCLI (dynamic rewind eligibility), nativeSessionDriver (goals),
// and agentInfo (LaunchCaps).
func nativeAgentDriver(agentName string, command []string) (agent.Driver, bool) {
	if len(command) == 0 || strings.TrimSpace(command[0]) == "" {
		return nil, false
	}
	prog := command[0]
	var dirs []string
	if e, ok := agentreg.ByProgram(prog); ok {
		dirs = e.Info.Dirs
	} else if e, ok := agentreg.Lookup(agentName); ok {
		dirs = e.Info.Dirs
	}
	if resolved, err := agent.Find(prog, dirs...); err == nil && resolved != "" {
		prog = resolved
	} else if resolved, err := exec.LookPath(prog); err == nil && resolved != "" {
		prog = resolved
	}
	if e, ok := agentreg.Native(agentName, prog); ok {
		return e.Driver, true
	}
	return nil, false
}

func (d *Daemon) hasNativeAgentCLI(agentName string, configured map[string]agentspec.Agent) bool {
	a, ok := agentspec.Lookup(agentName, configured)
	if !ok || len(a.Command) == 0 {
		return false
	}
	_, native := nativeAgentDriver(agentName, a.Command)
	return native
}

// refreshSessionDynamicCaps recomputes and atomically publishes s's dynamic
// capability bits (bits 8..11 and bit 17 / CapGoal), keeping bridge-owned
// fast-mode capability coherent with live Codex bridge state without
// disturbing OMP RPC's independently managed fast-mode capability. Serialized
// via d.dynCapsMu so an older concurrent refresh cannot overwrite a newer
// bindConversation or bridge transition. Must be called WITHOUT holding
// store, d.acpMu, d.codexMu, or s locks.
func (d *Daemon) refreshSessionDynamicCaps(s *session.Session) {
	if d == nil || s == nil {
		return
	}
	d.dynCapsMu.Lock()
	defer d.dynCapsMu.Unlock()
	for {
		info := s.Info()
		saved, _ := d.savedRecord(s.ID())
		b := d.acpBridge(s.ID())
		hasLiveACPForkTip := b != nil && b.CanFork() && info.GetState() == protocol.StateRunning
		cb := d.codexBridge(s.ID())
		liveThreadID := ""
		hasLiveCodexBridge := false
		hasLiveCodexGoal := false
		if cb != nil {
			liveThreadID = cb.ThreadID()
			if info.GetState() == protocol.StateRunning {
				hasLiveCodexBridge = true
				canEdit, _ := cb.GoalActionCapabilities()
				hasLiveCodexGoal = canEdit
			}
		}
		configured := d.agents()
		dyn := d.evaluateSessionRewindEligibility(info, saved, hasLiveACPForkTip, liveThreadID, configured).dynamicCaps |
			d.computeSessionGoalCap(info, saved, hasLiveCodexGoal, configured) |
			d.computeSessionQueueSteerCap(info, saved, hasLiveCodexBridge, configured)
		var fastSupported *bool
		isOMPRPC := info.GetAgentProtocol() == agentspec.ProtocolOMPRPC || recordIsOMPRPC(saved)
		if !isOMPRPC && !recordIsACPFor(saved, info, configured) {
			live := cb != nil && info.GetState() == protocol.StateRunning
			fastSupported = &live
		}
		if !d.codexMgr().RunIfCurrent(s.ID(), cb, func() {
			s.SetDynamicCapsAndFastMode(dyn, fastSupported)
		}) {
			continue
		}
		return
	}
}
