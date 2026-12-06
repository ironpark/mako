package daemon

import (
	"context"
	"errors"
	"fmt"
	"strings"

	omprpc "github.com/can1357/oh-my-pi/sdk/go/omp-rpc"
	acpgo "github.com/ironpark/acp-go"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/codex/appserver"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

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

// ErrDeliveryUncertain marks an error whose underlying request left on the wire
// without an acknowledgment.
var ErrDeliveryUncertain = errors.New("delivery uncertain: prompt was sent but acknowledgment was lost; check the conversation before resending")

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
			Code:    protocol.CodeNotTaken,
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

// agentMsgDeliverer delivers a batch of inter-agent messages over a native channel.
type agentMsgDeliverer interface {
	DeliverAgentMessages(ctx context.Context, peer *agentPeer, s *session.Session, batch []agentMessage) (DeliveryStatus, error)
}

func (b *acpBridge) HeadlessLabel() string { return "ACP" }

func (b *acpBridge) SubmitUserTurn(ctx context.Context, text string) (DeliveryStatus, error) {
	return b.dispatchPromptStatus(ctx, text, true)
}

func (b *acpBridge) InterruptTurn(ctx context.Context) (DeliveryStatus, error) {
	b.cancelTurn(ctx)
	return DeliveryAccepted, nil
}

func (b *acpBridge) DeliverAgentMessages(ctx context.Context, _ *agentPeer, _ *session.Session, batch []agentMessage) (DeliveryStatus, error) {
	return b.dispatchPromptStatus(ctx, b.d.agentPrompt(batch), false)
}

func classifyACPPromptError(err error) DeliveryStatus {
	if err == nil {
		return DeliveryAccepted
	}
	var reqErr *acpgo.RequestError
	if errors.As(err, &reqErr) {
		return DeliveryUnsentError
	}
	return DeliveryUncertain
}

func (b *ompRPCBridge) HeadlessLabel() string { return "OMP RPC" }

func (b *ompRPCBridge) SubmitUserTurn(ctx context.Context, text string) (DeliveryStatus, error) {
	return b.promptStatus(ctx, text)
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
	if b.closing.Load() || (b.ctx != nil && b.ctx.Err() != nil) {
		return DeliveryUnsentError, errors.New("OMP RPC session is closed")
	}
	_, err := b.commands.Prompt(ctx, omprpc.PromptCommand{
		Message:           text,
		StreamingBehavior: omprpc.Ptr(omprpc.StreamingBehaviorFollowUp),
	})
	if err == nil {
		return DeliveryAccepted, nil
	}
	var cmdErr *omprpc.CommandError
	if errors.As(err, &cmdErr) {
		return DeliveryUnsentError, err
	}
	return DeliveryUncertain, err
}

type codexTurnControl struct {
	d *Daemon
	s *session.Session
	b *codexBridge
}

func (codexTurnControl) HeadlessLabel() string { return "" }

func (c codexTurnControl) SubmitUserTurn(ctx context.Context, text string) (DeliveryStatus, error) {
	return c.b.deliverMessageStatus(ctx, text)
}

func (c codexTurnControl) InterruptTurn(ctx context.Context) (DeliveryStatus, error) {
	res := c.d.abortCodexTurn(ctx, c.s, c.b, codexAbortOptions{})
	if res.HadActiveTurn {
		return DeliveryAccepted, nil
	}
	return DeliveryUnsupported, nil
}

func (c codexTurnControl) DeliverAgentMessages(ctx context.Context, _ *agentPeer, _ *session.Session, batch []agentMessage) (DeliveryStatus, error) {
	return c.b.deliverMessageStatus(ctx, c.d.agentPrompt(batch))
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
		return b.DeliverAgentMessages(peer.ctx, peer, s, batch)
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
	if _, hasSidecar := agentreg.As[agent.SidecarInstaller](info.GetAgent()); hasSidecar {
		st, err := d.deliverViaAgySidecarStatus(peer.ctx, sidecarPush{
			ID:             batch[len(batch)-1].ID,
			SessionID:      peer.id,
			ConversationID: convID,
			Title:          title,
			Text:           body,
			Home:           env["HOME"],
		})
		switch st {
		case DeliveryAccepted, DeliveryUncertain:
			return st, err
		case DeliveryUnsentError:
			d.log.Warn("sidecar delivery failed; trying direct message deliverer", "session", peer.id, "agent", info.GetAgent(), "err", err)
		}
	}
	if err := deliverer.DeliverMessage(peer.ctx, convID, title, body, env); err != nil {
		if errors.Is(err, ErrDeliveryUncertain) || (peer.ctx != nil && peer.ctx.Err() != nil) {
			return DeliveryUncertain, err
		}
		return DeliveryUnsentError, err
	}
	return DeliveryAccepted, nil
}

// computeDynamicSessionCaps computes the dynamic capability bits (bits 8..11)
// for a session from pure state without acquiring d.sessionMu or bridge locks.
func (d *Daemon) computeDynamicSessionCaps(
	info *protocol.SessionInfo,
	saved savedSession,
	hasLiveACPForkTip bool,
	configured map[string]agentspec.Agent,
) uint32 {
	if info == nil || config.IsSSHNodeID(info.GetNodeId()) || info.GetCaps()&protocol.CapDirectSSH != 0 {
		return 0
	}
	if info.GetAgentProtocol() == agentspec.ProtocolOMPRPC || saved.isOMPRPC() {
		return 0
	}
	if saved.isACPFor(info, configured) {
		caps := protocol.CapRewindFresh
		if hasLiveACPForkTip {
			caps |= protocol.CapForkTip
		}
		return caps
	}
	agentName := info.GetAgent()
	if _, ok := agentreg.As[agent.TranscriptForker](agentName); ok {
		if info.GetConversationId() != "" {
			return protocol.CapRewind | protocol.CapRewindByMessageID | protocol.CapRewindFresh
		}
		return 0
	}
	if tr, ok := agentreg.As[agent.ThreadRewinder](agentName); ok && tr.SupportsThreadRewind() {
		if saved.ExternalRemote {
			return 0
		}
		if saved.Request != nil && appserver.HasExternalRemoteFlag(saved.Request.GetArgs()) {
			return 0
		}
		if info.GetConversationId() == "" {
			return 0
		}
		if !d.hasNativeAgentCLI(agentName, configured) {
			return 0
		}
		return protocol.CapRewind | protocol.CapRewindFresh
	}
	return 0
}

func (d *Daemon) hasNativeAgentCLI(agentName string, configured map[string]agentspec.Agent) bool {
	a, ok := agentspec.Lookup(agentName, configured)
	if !ok || len(a.Command) == 0 {
		return false
	}
	_, native := agentreg.Native(agentName, a.Command[0])
	return native
}

// refreshSessionDynamicCaps recomputes and atomically publishes s's dynamic
// capability bits (bits 8..11). Must be called WITHOUT holding d.sessionMu.
func (d *Daemon) refreshSessionDynamicCaps(s *session.Session) {
	if d == nil || s == nil {
		return
	}
	info := s.Info()
	saved, _ := d.savedEntry(s.ID())
	b := d.acpBridge(s.ID())
	hasLiveACPForkTip := b != nil && b.canFork() && info.GetState() == protocol.StateRunning
	dyn := d.computeDynamicSessionCaps(info, saved, hasLiveACPForkTip, d.agents())
	s.SetDynamicCaps(dyn)
}
