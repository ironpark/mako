package daemon

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/ironpark/gostty/input"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

// local reports whether nodeID addresses this daemon.
func (d *Daemon) local(nodeID string) bool {
	return nodeID == "" || nodeID == d.config().NodeID
}

func (d *Daemon) handleListSessions(ctx context.Context, stream *transport.Stream, env *protocol.Envelope, fromPeer bool) error {
	req, _ := protocol.Body[*protocol.ListSessions](env) // older front-ends send nothing
	if req.GetApprovals() {
		d.approvals.watch(!fromPeer)
		if req.GetSecrets() && !isExternalFrontEnd(ctx) {
			d.approvals.watchSecrets(!fromPeer)
		}
	}
	sessions := d.listSessionsForCaller(fromPeer)
	// A peer asking is already fanning out itself; answering with local
	// sessions only keeps a mesh cycle from recursing. A local-scoped AHP
	// endpoint is likewise restricted to this node's sessions.
	if fromPeer || isLocalOnlyAHP(ctx) {
		localOnly := make([]*protocol.SessionInfo, 0, len(sessions))
		for _, info := range sessions {
			if d.local(info.GetNodeId()) {
				localOnly = append(localOnly, info)
			}
		}
		sessions = localOnly
		return stream.Send(protocol.TypeSessions, env.GetId(), &protocol.Sessions{Sessions: sessions})
	}
	// A front-end asking a single daemon for sessions expects the whole mesh,
	// so fold in what the peers that let this daemon in sent of the nodes
	// it reaches through them, plus any tunneled SSH daemons.
	sessions = append(sessions, d.meshSessions(d.routing())...)
	if d.ssh != nil {
		sessions = appendUnlisted(sessions, d.ssh.daemonSessions())
	}
	return stream.Send(protocol.TypeSessions, env.GetId(), &protocol.Sessions{Sessions: sessions})
}

// remoteOwnsSession reports whether sessionID is known to live on remote
// node targetNode (and not locally on this daemon).
func (d *Daemon) remoteOwnsSession(targetNode, sessionID string) bool {
	targetNode = strings.TrimSpace(targetNode)
	sessionID = strings.TrimSpace(sessionID)
	if targetNode == "" || sessionID == "" || d.local(targetNode) {
		return false
	}
	_, localKnown := d.storeSessions().Sandbox(sessionID)
	if localKnown {
		return false
	}
	for _, info := range d.meshSessions(d.routing()) {
		if info.GetId() == sessionID && info.GetNodeId() == targetNode {
			return true
		}
	}
	if d.ssh != nil {
		for _, info := range d.ssh.daemonSessions() {
			if info.GetId() == sessionID && info.GetNodeId() == targetNode {
				return true
			}
		}
	}
	return false
}

func (d *Daemon) handleOpenSession(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	if req, err := protocol.Body[*protocol.OpenSession](env); err == nil {
		if err := d.denyPeerRequest(ctx, req); err != nil {
			return err
		}
		if !d.local(req.GetNodeId()) && !d.isDirectSSH(req.GetNodeId()) {
			if pid := strings.TrimSpace(req.GetParentSessionId()); pid != "" && !d.remoteOwnsSession(req.GetNodeId(), pid) {
				if rerr := d.refuseRemoteFromSandbox(pid); rerr != nil {
					return rerr
				}
			}
		}
	}
	return serveWithDirect(d, ctx, stream, env, protocol.TypeSessionInfo, func(r *protocol.OpenSession) (*protocol.SessionInfo, error) {
		var (
			s   *session.Session
			err error
		)
		if d.isDirectSSH(r.GetNodeId()) {
			s, err = d.openDirectSSHSession(ctx, r)
			if errors.Is(err, errSSHDirectModeEnded) {
				if pid := strings.TrimSpace(r.GetParentSessionId()); pid != "" && !d.remoteOwnsSession(r.GetNodeId(), pid) {
					if rerr := d.refuseRemoteFromSandbox(pid); rerr != nil {
						return nil, rerr
					}
				}
				return forward[*protocol.SessionInfo](ctx, d, protocol.TypeOpenSession, r)
			}
		} else {
			s, err = d.openSession(ctx, r)
		}
		if err != nil {
			return nil, err
		}
		// As the listing has it, which the front-end places it by at once.
		return d.withHead(s.Info()), nil
	})
}

func (d *Daemon) handleCloseSession(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serveWithDirect(d, ctx, stream, env, protocol.TypeExited, func(r *protocol.CloseSession) (*protocol.Exited, error) {
		if err := d.closeSessionKeeping(r.GetSessionId(), r.GetReopenable()); err != nil {
			return nil, err
		}
		return &protocol.Exited{SessionId: r.GetSessionId()}, nil
	})
}

func (d *Daemon) handleAnswerApproval(ctx context.Context, stream *transport.Stream, env *protocol.Envelope, fromPeer bool) error {
	if isLocalOnlyAHP(ctx) {
		if req, err := protocol.Body[*protocol.AnswerApproval](env); err == nil && !d.local(req.GetNodeId()) {
			return fmt.Errorf("ahp scope is local; remote node %q is not allowed", req.GetNodeId())
		}
	}
	if req, err := protocol.Body[*protocol.AnswerApproval](env); err == nil {
		markExternalAnswer(ctx, req)
	}
	return serveWithDirect(d, ctx, stream, env, protocol.TypeSessionInfo, func(r *protocol.AnswerApproval) (*protocol.SessionInfo, error) {
		s, ok := d.scopedSession(r.GetNodeId(), r.GetSessionId())
		if !ok {
			return nil, fmt.Errorf("unknown session %q", r.GetSessionId())
		}
		if isLocalOnlyAHP(ctx) && !d.local(s.Info().GetNodeId()) {
			return nil, fmt.Errorf("ahp scope is local; remote node %q is not allowed", s.Info().GetNodeId())
		}
		if err := d.answerApproval(ctx, s, r, fromPeer); err != nil {
			return nil, err
		}
		d.tellApprovalAnswered(s.ID(), r)
		return s.Info(), nil
	})
}

// markExternalAnswer marks r, an answer a front-end sent, as an external
// front-end's when it is one, so that the session's node, this one or a
// peer it goes on to, holds it to what an external front-end may answer.
// r is the request's own body, changed in place.
func markExternalAnswer(ctx context.Context, r *protocol.AnswerApproval) {
	if r != nil && isExternalFrontEnd(ctx) {
		r.External = true
	}
}

// answerApproval passes a front-end's answer to the approval of session s
// it names: a template's, a layout change's, or the agent's own. An
// answer an external front-end sent, here or through the node that passed
// it on (AnswerApproval.external), answers no secret, template or
// question.
func (d *Daemon) answerApproval(ctx context.Context, s *session.Session, r *protocol.AnswerApproval, fromPeer bool) error {
	external := isExternalFrontEnd(ctx) || r.GetExternal()
	// A meta prompt is saved atomically by the daemon once approved in Mako.
	// External (AHP) front-ends cannot approve saving Mako meta prompts.
	if d.metaPromptAsks.owns(r.GetApprovalId()) {
		if external {
			return fmt.Errorf("a meta prompt is saved in Mako")
		}
		return d.metaPromptAsks.answer(r.GetApprovalId(), metaPromptAnswer{decision: r.GetDecision(), option: r.GetOption(), message: r.GetMessage()})
	}
	if d.links.owns(r.GetApprovalId()) {
		if external {
			return fmt.Errorf("what an agent does in another project is allowed in Mako")
		}
		return d.answerLinkAsk(s, r)
	}
	// A secret is given in a Mako window, sealed to the request's key; a
	// front-end that cannot seal it may still decline it.
	if d.secretAsks.owns(r.GetApprovalId()) {
		if external {
			return fmt.Errorf("a secret is given in a Mako window")
		}
		if d.isDirectSSH(s.Info().GetNodeId()) {
			return errSecretSSH
		}
		return d.secretAsks.answer(r.GetApprovalId(), s.ID(), r)
	}
	// A change of the window layout is shown, and so answered, on its own
	// node's local Mako window alone.
	if d.layouts.owns(r.GetApprovalId()) {
		if fromPeer || external {
			return fmt.Errorf("a layout change is answered on its own node")
		}
		return d.layouts.answer(r.GetApprovalId(), layoutAnswer{decision: r.GetDecision(), option: r.GetOption(), message: r.GetMessage()})
	}
	approval := s.Info().GetApproval()
	var form *protocol.OMPForm
	if approval.GetId() == r.GetApprovalId() {
		form = approval.GetOmpForm()
	}
	if external && (d.approvals.isQuestion(r.GetApprovalId()) || form != nil) {
		return fmt.Errorf("questions are answered in Mako")
	}
	if form != nil {
		switch r.GetDecision() {
		case protocol.DecisionAllow:
			if err := validateOMPFormReply(form, r.GetOmpFormData()); err != nil {
				return err
			}
		case protocol.DecisionDeny:
		default:
			return fmt.Errorf("OMP forms are answered or declined in Mako")
		}
	}
	return d.approvals.answer(s.ID(), r)
}

// approvalSession is the session the approval id waits for, whichever
// kind it is, and whether one waits as id: a template's and a layout
// change's say the session whose agent asked, "" for none.
func (d *Daemon) approvalSession(id string) (string, bool) {
	if sid, ok := d.metaPromptAsks.sessionOf(id); ok {
		return sid, true
	}
	if sid, ok := d.links.sessionOf(id); ok {
		return sid, true
	}
	if sid, ok := d.layouts.sessionOf(id); ok {
		return sid, true
	}
	if sid, ok := d.secretAsks.sessionOf(id); ok {
		return sid, true
	}
	return d.approvals.sessionOf(id)
}

func (d *Daemon) handleSend(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	req, err := protocol.Body[*protocol.Send](env)
	if err != nil {
		return err
	}
	if (len(req.GetKeyNames()) > 0 || req.GetRaw()) &&
		!d.local(req.GetNodeId()) && !d.isDirectSSH(req.GetNodeId()) && !d.ownsLocalSSHSession(req.GetNodeId(), req.GetSessionId()) {
		if node, nerr := d.node(req.GetNodeId()); nerr == nil && node != nil && node.GetRevision() > 0 && node.GetRevision() < protocol.RevisionTerminalIO {
			name := node.GetName()
			if name == "" {
				name = node.GetId()
			}
			return fmt.Errorf("node %s runs protocol revision %d (need >= %d for send-key / raw send); upgrade and restart makod on that node",
				name, node.GetRevision(), protocol.RevisionTerminalIO)
		}
	}
	if (req.GetSubmitMode() != protocol.SubmitMode_SUBMIT_MODE_UNSPECIFIED || strings.TrimSpace(req.GetTuiAction()) != "") &&
		!d.local(req.GetNodeId()) && !d.isDirectSSH(req.GetNodeId()) && !d.ownsLocalSSHSession(req.GetNodeId(), req.GetSessionId()) {
		if node, nerr := d.node(req.GetNodeId()); nerr == nil && node != nil && node.GetRevision() > 0 && node.GetRevision() < protocol.RevisionQueueSteer {
			name := node.GetName()
			if name == "" {
				name = node.GetId()
			}
			return fmt.Errorf("node %s runs protocol revision %d (need >= %d for queue/steer submit mode or TUI actions); upgrade and restart makod on that node",
				name, node.GetRevision(), protocol.RevisionQueueSteer)
		}
	}
	return serveWithDirect(d, ctx, stream, env, protocol.TypeSessionInfo, func(r *protocol.Send) (*protocol.SessionInfo, error) {
		s, ok := d.scopedSession(r.GetNodeId(), r.GetSessionId())
		if !ok {
			if _, saved := d.scopedSavedRecord(r.GetNodeId(), r.GetSessionId()); saved {
				return nil, fmt.Errorf("session %q is stopped", r.GetSessionId())
			}
			return nil, fmt.Errorf("unknown session %q", r.GetSessionId())
		}
		if err := d.sendRequestToSession(ctx, s, r); err != nil {
			return nil, err
		}
		return s.Info(), nil
	})
}

func (d *Daemon) handleCaptureSession(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serveWithDirect(d, ctx, stream, env, protocol.TypeCapturedScreen, func(r *protocol.CaptureSession) (*protocol.CapturedScreen, error) {
		s, ok := d.scopedSession(r.GetNodeId(), r.GetSessionId())
		if !ok {
			if _, saved := d.scopedSavedRecord(r.GetNodeId(), r.GetSessionId()); saved {
				return nil, fmt.Errorf("session %q is stopped", r.GetSessionId())
			}
			return nil, fmt.Errorf("unknown session %q", r.GetSessionId())
		}
		return s.Capture(r.GetFormat(), r.GetScreenOnly(), r.GetUnwrap())
	})
}

func (d *Daemon) handleWaitSession(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	req, err := protocol.Body[*protocol.WaitSession](env)
	if err != nil {
		return err
	}
	if err := d.denyPeerSSHTarget(ctx, req.GetNodeId(), req.GetSessionId()); err != nil {
		return err
	}
	if !d.local(req.GetNodeId()) {
		if isLocalOnlyAHP(ctx) {
			return fmt.Errorf("ahp scope is local; remote node %q is not allowed", req.GetNodeId())
		}
		if !d.isDirectSSH(req.GetNodeId()) && !d.ownsLocalSSHSession(req.GetNodeId(), req.GetSessionId()) {
			return d.relayToPeer(ctx, protocol.TypeWaitSession, req, stream)
		}
	}
	if s, ok := d.scopedSession(req.GetNodeId(), req.GetSessionId()); ok {
		if isLocalOnlyAHP(ctx) && !d.local(s.Info().GetNodeId()) {
			return fmt.Errorf("ahp scope is local; remote node %q is not allowed", s.Info().GetNodeId())
		}
		select {
		case <-s.Done():
			if s.Detached() {
				return errors.New("session detached")
			}
			return stream.Send(protocol.TypeExited, env.GetId(), &protocol.Exited{
				SessionId: s.ID(),
				ExitCode:  s.Info().GetExitCode(),
			})
		default:
		}
		reqCtx, stop := requestContext(ctx, stream, env)
		defer stop()
		select {
		case <-s.Done():
			stop()
			if s.Detached() {
				return errors.New("session detached")
			}
			return stream.Send(protocol.TypeExited, env.GetId(), &protocol.Exited{
				SessionId: s.ID(),
				ExitCode:  s.Info().GetExitCode(),
			})
		case <-reqCtx.Done():
			stop()
			return reqCtx.Err()
		}
	}
	if saved, ok := d.scopedSavedRecord(req.GetNodeId(), req.GetSessionId()); ok {
		savedNodeID := cmp.Or(saved.Def.NodeID, d.config().NodeID)
		if isLocalOnlyAHP(ctx) && !d.local(savedNodeID) {
			return fmt.Errorf("ahp scope is local; remote node %q is not allowed", savedNodeID)
		}
		if saved.Last.ExitCode != nil {
			return stream.Send(protocol.TypeExited, env.GetId(), &protocol.Exited{
				SessionId: saved.ID,
				ExitCode:  *saved.Last.ExitCode,
			})
		}
		return fmt.Errorf("session %q is stopped and has no exit status", req.GetSessionId())
	}
	return fmt.Errorf("unknown session %q", req.GetSessionId())
}

// holdMessages keeps the messages of other agents from s until it is on its way
// to where it moves, or release says that it does not move after all. One being
// delivered goes through first, as it may begin a turn.
func (d *Daemon) holdMessages(s *session.Session) (release func()) {
	peer := d.projectAgents.peer(s.ID())
	if peer == nil {
		return func() {}
	}
	hold := func(until time.Time) {
		peer.delivery.mu.Lock()
		defer peer.delivery.mu.Unlock()
		peer.delivery.held = until
	}
	hold(time.Now().Add(deliveryMove))
	return func() { hold(time.Time{}) }
}

// checkStop is why turn of s may not be stopped now for a move: the user is
// asked something in it, it is over, or its log lacks something.
func (d *Daemon) checkStop(ctx context.Context, s *session.Session, turn uint64) error {
	if err := d.checkLogged(ctx, s, true); err != nil {
		return err
	}
	info := s.Info()
	if tasked(s) && info.GetLastMessage() == nil {
		return errTaskUnfound
	}
	if info.GetStatus() == protocol.AgentWaiting || info.GetApproval() != nil || info.GetDialog() != nil {
		return &protocol.CodedError{Code: protocol.CodeConflict, Message: "the agent waits for the user"}
	}
	if on := s.Turn(); on == 0 || on != turn {
		return &protocol.CodedError{Code: protocol.CodeConflict, Message: "the agent is not on that turn any more"}
	}
	return nil
}

func (d *Daemon) sendRequestToSession(ctx context.Context, s *session.Session, r *protocol.Send) (err error) {
	if r.GetIfLogged() {
		release := d.holdMessages(s)
		defer func() {
			if err != nil && !protocol.HasCode(err, protocol.CodeDeliveryUncertain) {
				release()
			}
		}()
		if err := d.checkStop(ctx, s, r.GetTurn()); err != nil {
			return err
		}
	}
	text := r.GetText()
	keys := r.GetKeys()
	keyNames := r.GetKeyNames()
	raw := r.GetRaw()
	tuiAction := strings.TrimSpace(r.GetTuiAction())
	mode := submitModeFromProto(r.GetSubmitMode())

	if tuiAction != "" {
		if text != "" || len(keys) > 0 || len(keyNames) > 0 || raw || mode != agent.SubmitDefault {
			return errors.New("tui_action cannot be combined with text, keys, raw input, or submit_mode")
		}
		ctrl, err := d.turnSubmitterFor(s)
		if err != nil {
			return err
		}
		if ctrl != nil && ctrl.HeadlessLabel() != "" {
			return fmt.Errorf("TUI action %q is not supported for headless %s sessions", tuiAction, ctrl.HeadlessLabel())
		}
		return s.RunTUIAction(tuiAction)
	}

	if mode != agent.SubmitDefault && (raw || len(keyNames) > 0 || (len(keys) > 0 && !isSubmitKeys(keys))) {
		return errors.New("queue/steer submit_mode requires non-raw prompt text without extra keys")
	}

	ctrl, err := d.turnSubmitterFor(s)
	if err != nil {
		return err
	}
	if ctrl != nil && ctrl.HeadlessLabel() != "" {
		return d.sendToHeadlessWithMode(ctx, s, ctrl, text, keys, keyNames, raw, mode)
	}
	if len(keyNames) == 0 && !raw {
		return d.sendToSessionWithMode(ctx, s, text, keys, mode)
	}

	var encoded []byte
	if len(keyNames) > 0 {
		var err error
		encoded, err = s.EncodeNamedKeys(keyNames)
		if err != nil {
			return err
		}
	}
	if len(encoded) > 0 {
		combined := make([]byte, 0, len(keys)+len(encoded))
		combined = append(combined, keys...)
		combined = append(combined, encoded...)
		keys = combined
	}

	if raw {
		if text == "" && len(keys) == 0 {
			return nil
		}
		payload := make([]byte, 0, len(text)+len(keys))
		payload = append(payload, text...)
		payload = append(payload, keys...)
		_, err := s.Write(payload)
		return err
	}
	return d.sendToSessionInternal(ctx, s, text, keys, len(keyNames) > 0, mode)
}

func isHeadlessInterruptKey(ev input.KeyEvent) bool {
	return (ev.Key == input.KeyEscape && ev.Mods == input.KeyMods{}) ||
		(ev.Key == input.KeyKeyC && ev.Mods == input.KeyMods{Ctrl: true})
}

func isHeadlessSubmitKey(ev input.KeyEvent) bool {
	return ev.Key == input.KeyEnter && ev.Mods == input.KeyMods{}
}

func isHeadlessInterruptBytes(keys []byte) bool {
	return isInterruptKeys(keys) || bytes.Equal(keys, []byte("\x03"))
}

func (d *Daemon) sendToHeadlessWithMode(ctx context.Context, s *session.Session, t turnSubmitter, text string, keys []byte, keyNames []string, raw bool, mode agent.SubmitMode) error {
	label := t.HeadlessLabel()
	if mode != agent.SubmitDefault && strings.TrimSpace(text) == "" {
		return errors.New("queue/steer submit_mode requires prompt text")
	}
	// 1. Bare interrupt: raw or non-raw Escape / Ctrl+C.
	if text == "" {
		if len(keyNames) == 0 && len(keys) > 0 && isHeadlessInterruptBytes(keys) {
			st, err := t.InterruptTurn(ctx)
			if st == DeliveryUncertain {
				return newUncertainDeliveryError(err)
			}
			return err
		}
		if len(keys) == 0 && len(keyNames) == 1 {
			ev, _, err := session.ParseKeyToken(keyNames[0])
			if err != nil {
				return err
			}
			if isHeadlessInterruptKey(ev) {
				st, err := t.InterruptTurn(ctx)
				if st == DeliveryUncertain {
					return newUncertainDeliveryError(err)
				}
				return err
			}
		}
	}

	// 2. Raw text is never valid for headless sessions.
	if raw && text != "" {
		return fmt.Errorf("raw terminal input is not supported for headless %s sessions", label)
	}

	var parsedKeys []input.KeyEvent
	if len(keyNames) > 0 {
		parsedKeys = make([]input.KeyEvent, len(keyNames))
		for i, name := range keyNames {
			ev, _, err := session.ParseKeyToken(name)
			if err != nil {
				return err
			}
			parsedKeys[i] = ev
		}
	}

	// 3. Prompt submission: non-raw non-empty text with no keys, legacy submit
	// keys, or a single unmodified Enter key name.
	if !raw && strings.TrimSpace(text) != "" {
		validKeys := false
		switch {
		case len(keys) == 0 && len(parsedKeys) == 0:
			validKeys = true
		case len(parsedKeys) == 0 && isSubmitKeys(keys):
			validKeys = true
		case len(keys) == 0 && len(parsedKeys) == 1 && isHeadlessSubmitKey(parsedKeys[0]):
			validKeys = true
		}
		if validKeys {
			var (
				st  DeliveryStatus
				err error
			)
			if mode != agent.SubmitDefault {
				mt, ok := t.(modeTurnSubmitter)
				if !ok {
					return fmt.Errorf("queue/steer submit mode is not supported for headless %s sessions", label)
				}
				st, err = mt.SubmitUserTurnWithMode(ctx, text, mode)
			} else {
				st, err = t.SubmitUserTurn(ctx, text)
			}
			switch st {
			case DeliveryAccepted:
				s.ClearAuthErrorNow()
				d.maybeAutoNameSession(ctx, s, "", text)
				return nil
			case DeliveryUncertain:
				return newUncertainDeliveryError(err)
			default:
				return err
			}
		}
	}

	// 4. Any remaining named keys are unsupported on headless sessions.
	if len(keyNames) > 0 {
		bad := keyNames[0]
		for i, ev := range parsedKeys {
			if !isHeadlessSubmitKey(ev) {
				bad = keyNames[i]
				break
			}
		}
		return fmt.Errorf("key %q is not supported for headless %s sessions", bad, label)
	}

	// 5. Any remaining raw input or unsupported key bytes.
	if raw || len(keys) > 0 {
		return fmt.Errorf("raw terminal input is not supported for headless %s sessions", label)
	}
	return nil
}

func (d *Daemon) requireOMPRPCBridge(id string) (*ompRPCBridge, error) {
	b := d.ompRPCBridge(id)
	if b == nil {
		return nil, fmt.Errorf("OMP RPC session %q is not connected", id)
	}
	return b, nil
}

// sendToSession gives session s what a front-end's composer sends: text,
// then keys. A bare interrupt goes to an agent that stops its turn itself,
// and a prompt to one that takes prompts itself, the terminal otherwise.
func (d *Daemon) sendToSession(ctx context.Context, s *session.Session, text string, keys []byte) error {
	return d.sendToSessionWithMode(ctx, s, text, keys, agent.SubmitDefault)
}

func (d *Daemon) sendToSessionWithMode(ctx context.Context, s *session.Session, text string, keys []byte, mode agent.SubmitMode) error {
	return d.sendToSessionInternal(ctx, s, text, keys, false, mode)
}

func (d *Daemon) sendToSessionInternal(ctx context.Context, s *session.Session, text string, keys []byte, hasExplicitKeyNames bool, mode agent.SubmitMode) error {
	ctrl, err := d.turnSubmitterFor(s)
	if err != nil {
		return err
	}
	if ctrl != nil && ctrl.HeadlessLabel() != "" {
		return d.sendToHeadlessWithMode(ctx, s, ctrl, text, keys, nil, false, mode)
	}
	if mode != agent.SubmitDefault {
		if strings.TrimSpace(text) == "" {
			return errors.New("queue/steer submit_mode requires prompt text")
		}
		if len(keys) > 0 && !isSubmitKeys(keys) {
			return errors.New("queue/steer submit_mode cannot be combined with custom keys")
		}
		deliveredNatively := false
		if mt, ok := ctrl.(modeTurnSubmitter); ok && canDeliverUserPromptNatively(s, text, []byte{'\r'}) {
			st, err := mt.SubmitUserTurnWithMode(ctx, text, mode)
			switch st {
			case DeliveryAccepted:
				deliveredNatively = true
			case DeliveryUncertain:
				d.log.Warn("native user prompt delivery uncertain; skipping PTY fallback to prevent duplicate submission", "session", s.ID(), "mode", mode, "err", err)
				return newUncertainDeliveryError(err)
			case DeliveryUnsentError:
				d.log.Warn("native user prompt delivery failed before acceptance; falling back to PTY", "session", s.ID(), "mode", mode, "err", err)
			}
		}
		if !deliveredNatively {
			d.followUps.choose(s.ID(), mode)
			if err := s.SubmitWithMode(text, mode); err != nil {
				return err
			}
		}
		s.ClearAuthErrorNow()
		d.maybeAutoNameSession(ctx, s, "", text)
		return nil
	}
	if !hasExplicitKeyNames && canAbortTurnNatively(s, text, keys) {
		if ctrl != nil {
			st, err := ctrl.InterruptTurn(ctx)
			switch st {
			case DeliveryAccepted:
				return nil
			case DeliveryUncertain:
				return newUncertainDeliveryError(err)
			}
		}
		return s.SendInterrupt()
	}
	submitted := isSubmitKeys(keys)
	deliveredNatively := false
	if ctrl != nil && canDeliverUserPromptNatively(s, text, keys) {
		st, err := ctrl.SubmitUserTurn(ctx, text)
		switch st {
		case DeliveryAccepted:
			deliveredNatively = true
		case DeliveryUncertain:
			d.log.Warn("native user prompt delivery uncertain; skipping PTY fallback to prevent duplicate submission", "session", s.ID(), "err", err)
			return newUncertainDeliveryError(err)
		case DeliveryUnsentError:
			d.log.Warn("native user prompt delivery failed before acceptance; falling back to PTY", "session", s.ID(), "err", err)
		}
	}
	if !deliveredNatively {
		if submitted {
			keys = s.EncodeEnter()
		}
		if err := s.Send(text, keys); err != nil {
			return err
		}
	}
	if strings.TrimSpace(text) != "" {
		s.ClearAuthErrorNow()
		if submitted {
			d.maybeAutoNameSession(ctx, s, "", text)
		}
	}
	return nil
}

// isInterruptKeys reports whether keys is a bare Escape interrupt sequence
// (plain ESC or Kitty CSI-u Escape).
func isInterruptKeys(keys []byte) bool {
	return bytes.Equal(keys, []byte("\x1b")) ||
		bytes.Equal(keys, []byte("\x1b[27u")) ||
		bytes.Equal(keys, []byte("\x1b[27;1u"))
}

// canAbortTurnNatively reports whether a Send request is a bare interrupt
// request safe to route through turn-abort handling (native controller or
// keymap-resolved interrupt shortcut). Bare Escape while idle, during an open
// terminal dialog, or while waiting on a terminal prompt without an out-of-band
// approval card is passed straight through to the PTY untouched.
func canAbortTurnNatively(s *session.Session, text string, keys []byte) bool {
	if text != "" || !isInterruptKeys(keys) {
		return false
	}
	info := s.Info()
	if info.GetState() != protocol.StateRunning || info.GetDialog() != nil {
		return false
	}
	// If the agent is waiting on an interactive terminal prompt without an
	// out-of-band approval card (e.g. request_user_input), let Escape go to
	// the PTY so it cancels the prompt cleanly.
	if info.GetStatus() == protocol.AgentWaiting && info.GetApproval() == nil {
		return false
	}
	return protocol.AtWork(info.GetStatus()) || info.GetBusy() || info.GetApproval() != nil
}

// isSubmitKeys reports whether keys is a plain Enter submission from the
// composer or CLI (standard CR/LF or Kitty CSI-u Enter, including event-type forms).
func isSubmitKeys(keys []byte) bool {
	return bytes.Equal(keys, []byte("\r")) ||
		bytes.Equal(keys, []byte("\n")) ||
		bytes.Equal(keys, []byte("\x1b[13u")) ||
		bytes.Equal(keys, []byte("\x1b[13;1u")) ||
		bytes.Equal(keys, []byte("\x1b[13:1u")) ||
		bytes.Equal(keys, []byte("\x1b[13;1:1u")) ||
		bytes.Equal(keys, []byte("\x1b[13;1:1u\x1b[13;1:3u"))
}

// canDeliverUserPromptNatively reports whether a Send request is a regular
// composer user prompt safe to route through an agent's native prompt API
// instead of typing into the PTY. Slash commands, shell escapes, bare keys,
// paste-only writes, and interactive TUI dialogs stay on the PTY.
func canDeliverUserPromptNatively(s *session.Session, text string, keys []byte) bool {
	if !isSubmitKeys(keys) {
		return false
	}
	trimmed := strings.TrimSpace(text)
	if trimmed == "" || strings.Contains(text, "\x1b[201~") {
		return false
	}
	if strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, "!") {
		return false
	}
	info := s.Info()
	if info.GetState() != protocol.StateRunning || info.GetDialog() != nil {
		return false
	}
	// If the agent is waiting on an interactive terminal prompt (not an
	// approval card handled out-of-band), let the PTY receive the input.
	if info.GetStatus() == protocol.AgentWaiting && info.GetApproval() == nil {
		return false
	}
	return true
}

// handleAnswerQuestion answers the questions a session's agent shows in
// its terminal, by typing the answers there, as its driver says to, once
// its screen shows them asked.
func (d *Daemon) handleAnswerQuestion(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serveWithDirect(d, ctx, stream, env, protocol.TypeSessionInfo, func(r *protocol.AnswerQuestion) (*protocol.SessionInfo, error) {
		s, ok := d.scopedSession(r.GetNodeId(), r.GetSessionId())
		if !ok {
			return nil, fmt.Errorf("unknown session %q", r.GetSessionId())
		}
		keyed, ok := agentreg.As[agent.KeyedAnswers](s.Agent())
		if !ok {
			return nil, errors.New("this agent's questions are answered in its terminal")
		}
		if !agent.Answered(r.GetQuestions(), r.GetAnswers()) {
			return nil, errors.New("every question needs an answer")
		}
		if !s.Shows(keyed.Asking) {
			return nil, errors.New("the agent is not asking now")
		}
		if err := s.TypeDialogAnswer(keyed.AnswerKeys(r.GetQuestions(), r.GetAnswers())); err != nil {
			return nil, err
		}
		return s.Info(), nil
	})
}

// handleAnswerDialog picks an option of the dialog a session's agent shows
// in its terminal, as the user would there.
func (d *Daemon) handleAnswerDialog(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serveWithDirect(d, ctx, stream, env, protocol.TypeSessionInfo, func(r *protocol.AnswerDialog) (*protocol.SessionInfo, error) {
		s, ok := d.scopedSession(r.GetNodeId(), r.GetSessionId())
		if !ok {
			return nil, fmt.Errorf("unknown session %q", r.GetSessionId())
		}
		if err := s.AnswerDialog(r.GetDialogId(), int(r.GetOption())); err != nil {
			return nil, err
		}
		return s.Info(), nil
	})
}

// handleSeeSession records what of a session's attention the user has
// looked at, which every front-end then shows as seen.
func (d *Daemon) handleSeeSession(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serveWithDirect(d, ctx, stream, env, protocol.TypeSessionInfo, func(r *protocol.SeeSession) (*protocol.SessionInfo, error) {
		s, ok := d.scopedSession(r.GetNodeId(), r.GetSessionId())
		if !ok {
			return nil, fmt.Errorf("unknown session %q", r.GetSessionId())
		}
		s.See(r.GetSeq())
		return s.Info(), nil
	})
}

// handleConfigureAgent sets a session's agent's mode, model, effort, or fast
// mode as its driver or native bridge supports.
func (d *Daemon) handleConfigureAgent(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serveWithDirect(d, ctx, stream, env, protocol.TypeSessionInfo, func(r *protocol.ConfigureAgent) (*protocol.SessionInfo, error) {
		s, ok := d.scopedSession(r.GetNodeId(), r.GetSessionId())
		if !ok {
			return nil, fmt.Errorf("unknown session %q", r.GetSessionId())
		}
		if s.IsHeadless() && s.Info().GetAgentProtocol() == agentspec.ProtocolOMPRPC {
			b, err := d.requireOMPRPCBridge(s.ID())
			if err != nil {
				return nil, err
			}
			if err := b.configure(ctx, r); err != nil {
				return nil, err
			}
			return s.Info(), nil
		}
		if r.GetModelRole() != "" {
			return nil, errors.New("model roles require an OMP RPC session")
		}
		if b := d.acpBridge(s.ID()); b != nil {
			if r.GetMode() != "" || r.GetModel() != "" || r.GetEffort() != "" {
				if err := b.Configure(ctx, r.GetMode(), r.GetModel(), r.GetEffort()); err != nil {
					return nil, err
				}
			}
			return s.Info(), nil
		}
		if b := d.codexBridge(s.ID()); b != nil {
			if r.FastMode != nil {
				if err := b.SetFastMode(ctx, s, r.GetFastMode()); err != nil {
					return nil, err
				}
			}
			if r.GetMode() != "" || r.GetModel() != "" || r.GetEffort() != "" {
				if err := b.Configure(ctx, s, r.GetMode(), r.GetModel(), r.GetEffort()); err != nil {
					return nil, err
				}
			}
			d.live.notifyChanged(s.ID())
			return s.Info(), nil
		}
		if r.FastMode != nil {
			if err := s.ConfigureFastMode(d.modSetter(ctx, s), r.GetFastMode()); err != nil {
				return nil, err
			}
		}
		if r.GetOrchestratorPlanner() != "" || r.GetOrchestratorExecutor() != "" {
			if err := s.ConfigureOrchestrator(r.GetOrchestratorPlanner(), r.GetOrchestratorExecutor()); err != nil {
				return nil, err
			}
			d.live.notifyChanged(s.ID())
		}
		if r.GetModel() != "" {
			if err := d.ensureDynamicModelsForConfigure(ctx, s, r.GetModel()); err != nil {
				return nil, err
			}
		}
		if r.GetMode() != "" || r.GetModel() != "" || r.GetEffort() != "" {
			if err := s.Configure(d.modSetter(ctx, s), r.GetMode(), r.GetModel(), r.GetEffort()); err != nil {
				return nil, err
			}
			d.live.notifyChanged(s.ID())
		}
		return s.Info(), nil
	})
}

func (d *Daemon) dynamicModelCatalog(agentName string) (agent.ModelCatalog, bool) {
	entry, ok := agentreg.Lookup(agentName)
	if !ok {
		return nil, false
	}
	m, ok := entry.Driver.(agent.Models)
	if !ok || len(m.Models()) > 0 {
		return nil, false
	}
	cat, ok := entry.Driver.(agent.ModelCatalog)
	return cat, ok
}

func catalogModelIDsAndVariants(models []agent.ModelInfo) (ids, variants []string) {
	ids = make([]string, 0, len(models))
	for _, m := range models {
		if m.ID == "" {
			continue
		}
		ids = append(ids, m.ID)
		for _, tier := range m.Efforts {
			if tier != "" {
				variants = append(variants, m.ID+"-"+tier)
			}
		}
	}
	return ids, variants
}

func catalogContainsModel(models []agent.ModelInfo, want string) bool {
	if want == "" {
		return false
	}
	for _, m := range models {
		if m.ID == want {
			return true
		}
		for _, tier := range m.Efforts {
			if tier != "" && m.ID+"-"+tier == want {
				return true
			}
		}
	}
	return false
}

func (d *Daemon) applyDynamicModels(s *session.Session, models []agent.ModelInfo) {
	ids, variants := catalogModelIDsAndVariants(models)
	s.SetDynamicModelVariants(variants)
	s.SetDynamicModels(ids)
}

// seedDynamicModels populates SessionInfo.Controls.Models for agents whose
// models come from a dynamic ModelCatalog (such as agy). When the catalog
// cache is warm it finishes synchronously before openSession returns; when
// cold it continues in the background without blocking session startup.
// The returned channel is closed once it is done.
func (d *Daemon) seedDynamicModels(s *session.Session) <-chan struct{} {
	done := make(chan struct{})
	if s == nil {
		close(done)
		return done
	}
	cat, ok := d.dynamicModelCatalog(s.Agent())
	if !ok {
		close(done)
		return done
	}
	req := agentspec.CatalogRequestForAgent(s.Agent(), d.isolateHome(), d.agents(), d.catalogLimitOf(s).mode(agent.CatalogCached))
	parentCtx := d.ctx
	if parentCtx == nil {
		parentCtx = context.Background()
	}
	go func() {
		defer close(done)
		ctx, cancel := context.WithTimeout(parentCtx, 12*time.Second)
		defer cancel()
		models, err := cat.Catalog(ctx, req)
		if err != nil || len(models) == 0 {
			return
		}
		d.applyDynamicModels(s, models)
	}()
	select {
	case <-done:
	case <-time.After(25 * time.Millisecond):
	}
	return done
}

// ensureDynamicModelsForConfigure loads (and refreshes if needed) the dynamic
// model catalog before Configure validates wantModel against the session.
func (d *Daemon) ensureDynamicModelsForConfigure(ctx context.Context, s *session.Session, wantModel string) error {
	cat, ok := d.dynamicModelCatalog(s.Agent())
	if !ok {
		return nil
	}
	// How far both lookups may go is decided once, of this session: the
	// first may outlast it.
	limit := d.catalogLimitOf(s)
	req := agentspec.CatalogRequestForAgent(s.Agent(), d.isolateHome(), d.agents(), limit.mode(agent.CatalogCached))
	models, err := cat.Catalog(ctx, req)
	if err != nil || !catalogContainsModel(models, wantModel) {
		req.Mode = limit.mode(agent.CatalogRefresh)
		if refreshed, rerr := cat.Catalog(ctx, req); rerr == nil && len(refreshed) > 0 {
			models, err = refreshed, nil
		} else if err == nil && rerr != nil && len(models) == 0 {
			err = rerr
		}
	}
	if len(models) > 0 {
		d.applyDynamicModels(s, models)
		return nil
	}
	if err != nil && len(s.Info().GetControls().GetModels()) == 0 {
		return fmt.Errorf("load %s models: %w", s.Agent(), err)
	}
	return nil
}

// maxSessionName caps a session's name, which every listing carries.
const maxSessionName = 200

func (d *Daemon) handleRenameSession(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serveWithDirect(d, ctx, stream, env, protocol.TypeSessionInfo, func(r *protocol.RenameSession) (*protocol.SessionInfo, error) {
		name := strings.Join(strings.Fields(r.GetName()), " ") // one line
		if len(name) > maxSessionName {
			return nil, fmt.Errorf("a session name is at most %d bytes", maxSessionName)
		}
		return d.renameSession(r.GetSessionId(), name)
	})
}

// handleSleepSession stops the program of a session whose agent rests,
// keeping the session to resume when it is next attached.
func (d *Daemon) handleSleepSession(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serveWithDirect(d, ctx, stream, env, protocol.TypeSessionInfo, func(r *protocol.SleepSession) (*protocol.SessionInfo, error) {
		info, err := d.sleepSession(r.GetSessionId())
		if err != nil {
			return nil, err
		}
		return d.withHead(info), nil
	})
}

// handleResumeSession restarts an exited or stopped session in place, keeping
// its session ID, saved launch inputs, and native conversation when available,
// or brings back a closed one when asked to.
func (d *Daemon) handleResumeSession(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serveWithDirect(d, ctx, stream, env, protocol.TypeSessionInfo, func(r *protocol.ResumeSession) (*protocol.SessionInfo, error) {
		resume := d.resumeSession
		if r.GetReopen() {
			resume = d.reopenSession
		}
		s, err := resume(ctx, r.GetSessionId())
		if err != nil {
			return nil, err
		}
		info := s.Info()
		if saved, ok := d.savedRecord(s.ID()); ok {
			saved.Def.Lead(info)
		}
		return d.withHead(info), nil
	})
}

// handleListCommands lists the commands of a session, or the OMP skills
// available to a composer that has not started a session yet.
func (d *Daemon) handleListCommands(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serveWithDirectCtx(d, ctx, stream, env, protocol.TypeCommands, func(reqCtx context.Context, r *protocol.ListCommands) (*protocol.Commands, error) {
		if r.GetSessionId() == "" {
			return d.listPrelaunchSkills(reqCtx, r)
		}
		s, ok := d.scopedSession(r.GetNodeId(), r.GetSessionId())
		if !ok {
			return nil, fmt.Errorf("unknown session %s", r.GetSessionId())
		}
		info := s.Info()
		if info.GetAgentProtocol() == agentspec.ProtocolOMPRPC {
			b, err := d.requireOMPRPCBridge(s.ID())
			if err != nil {
				return nil, err
			}
			return b.availableCommands(reqCtx)
		}
		if b := d.acpBridge(s.ID()); b != nil {
			return b.AvailableCommands(), nil
		}
		out := &protocol.Commands{}
		if config.IsSSHNodeID(info.GetNodeId()) {
			return out, nil
		}
		commands, ok := agentreg.As[agent.Commands](info.GetAgent())
		if !ok {
			return out, nil
		}
		list := commands.Commands(info.GetProject(), s.TranscriptEnv())
		if live, ok := d.liveCommands(reqCtx, s, list); ok {
			list = live
		} else {
			// Those the agent brings along, which its log alone names,
			// read up to now.
			d.refreshActivity(s)
			list = withLogged(list, d.loggedCommands.of(s.ID(), info.GetAgent()))
		}
		for _, c := range list {
			out.Commands = append(out.Commands, &protocol.Command{Name: c.Name, Description: c.Description, Args: c.Args, Source: c.Source})
		}
		return out, nil
	})
}

// handleAttach turns the stream into a live session pipe: session output flows
// out, and input frames from the front-end flow into the PTY.
func (d *Daemon) handleAttach(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	req, err := protocol.Body[*protocol.Attach](env)
	if err != nil {
		return err
	}
	if err := d.denyPeerSSHTarget(ctx, req.GetNodeId(), req.GetSessionId()); err != nil {
		return err
	}
	if !d.local(req.GetNodeId()) && !d.isDirectSSH(req.GetNodeId()) && !d.ownsLocalSSHSession(req.GetNodeId(), req.GetSessionId()) {
		return d.relayToPeer(ctx, protocol.TypeAttach, req, stream)
	}
	return d.attachLocal(ctx, req, attachWire{stream: stream, id: env.GetId(), sessionID: req.GetSessionId()})
}

// attachLocal pipes a session of this daemon through w.
func (d *Daemon) attachLocal(ctx context.Context, req *protocol.Attach, w attachWire) (err error) {
	s, err := d.attachScopedSession(ctx, req.GetNodeId(), req.GetSessionId())
	if err != nil {
		return err
	}
	if req.GetPackStream() {
		w.stream.PackStream()
	}
	var sub *session.Subscription
	defer func() {
		if sub != nil {
			sub.Close()
		}
	}()

	// resync follows the output from the screen as it is now on.
	resync := func() error {
		next, snap, err := s.SubscribeSnapshot(true)
		if err != nil {
			return err
		}
		sub = next
		return sendSnapshot(w, snap)
	}
	if req.GetReplay() {
		if err := resync(); err != nil {
			return err
		}
	} else {
		sub = s.Subscribe()
	}

	served := ctx
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Inbound frames on an attached stream are input, resize and
	// pause_output only.
	// readInput is the stream's one reader until the front-end hangs up,
	// so the attach waits for it: serveStream reads the stream next. An
	// error is told the front-end first, as it hangs up once it hears of
	// the attach's end; a daemon stopping hangs up itself.
	input := make(chan struct{})
	paused := make(chan bool, 1) // the last the front-end said, until taken
	go func() {
		defer close(input)
		defer cancel()
		w.readInput(s, paused)
	}()
	defer func() {
		hadErr := err != nil
		if served.Err() == nil && err != nil && !isClosed(err) {
			if wd, ok := w.stream.ReadWriteCloser.(interface{ SetWriteDeadline(time.Time) error }); ok {
				_ = wd.SetWriteDeadline(time.Now().Add(2 * time.Second))
				err = protocol.WriteError(w.stream, w.id, err)
				_ = wd.SetWriteDeadline(time.Time{})
			} else {
				err = protocol.WriteError(w.stream, w.id, err)
			}
		}
		if served.Err() != nil {
			_ = w.stream.Hangup()
			<-input
			return
		}
		grace := 2 * time.Second
		if !hadErr && err == nil {
			grace = 5 * time.Second
		}
		timer := time.NewTimer(grace)
		defer timer.Stop()
		select {
		case <-input:
		case <-served.Done():
			_ = w.stream.Hangup()
			<-input
		case <-timer.C:
			_ = w.stream.Hangup()
			<-input
		}
	}()

	for {
		select {
		case p := <-paused:
			if p && sub.Rest(ctx, paused) {
				sub.Close()
				if err := resync(); err != nil {
					return err
				}
			}
			continue
		default:
		}
		chunk, ok := sub.Next(ctx)
		if !ok {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			info := s.Info()
			if info.GetState() != protocol.StateExited {
				// The session dropped us for falling behind. Resubscribe
				// and resync from the current screen instead of
				// reporting an exit.
				sub.Close()
				if err := resync(); err != nil {
					return err
				}
				continue
			}
			return w.exited(&protocol.Exited{SessionId: req.GetSessionId(), ExitCode: info.GetExitCode()})
		}
		if err := w.output(chunk); err != nil {
			if err == io.EOF || isClosed(err) {
				return nil
			}
			return err
		}
	}
}

// snapshotChunk is how much of a replay's screen text one piece of output
// carries, so a long scrollback neither exceeds the frame limit nor arrives
// as one piece.
const snapshotChunk = 256 << 10

// sendSnapshot sends snap without its text, then the screen as output the
// front-end feeds to its terminal like live output.
func sendSnapshot(w attachWire, snap *protocol.Snapshot) error {
	text := snap.GetText()
	// A copy: an exited session gives everyone who attaches the one it kept.
	head := shallow(snap)
	head.Text = ""
	if err := w.snapshot(head); err != nil {
		return err
	}
	for len(text) > 0 {
		n := min(len(text), snapshotChunk)
		if err := w.output([]byte(text[:n])); err != nil {
			return err
		}
		text = text[n:]
	}
	return nil
}

// attachWire is an attached stream's messages: the session's screen,
// output and end toward the front-end, its input and resizes back.
type attachWire struct {
	stream    *transport.Stream
	id        string
	sessionID string
}

func (w attachWire) snapshot(snap *protocol.Snapshot) error {
	return w.stream.Send(protocol.TypeSnapshot, w.id, snap)
}

func (w attachWire) output(p []byte) error {
	return w.stream.Send(protocol.TypeOutput, w.id, &protocol.Output{SessionId: w.sessionID, Data: p})
}

func (w attachWire) exited(ex *protocol.Exited) error {
	return w.stream.Send(protocol.TypeExited, w.id, ex)
}

// readInput feeds the front-end's input and resizes to s, and to paused
// whether it wants the output, until the stream ends.
func (w attachWire) readInput(s *session.Session, paused chan bool) {
	for {
		in, err := w.stream.Recv()
		if err != nil {
			return
		}
		switch in.Type() {
		case protocol.TypeInput:
			_, _ = s.Write(in.GetInput().GetData())
		case protocol.TypeResize:
			_ = resize(s, in.GetResize())
		case protocol.TypePauseOutput:
			select {
			case <-paused: // moot: only the last counts
			default:
			}
			paused <- in.GetPauseOutput().GetPaused()
		}
	}
}

// resize applies a Resize to s: the colours it carries, and its size
// unless it carries colours alone.
func resize(s *session.Session, r *protocol.Resize) error {
	s.SetColors(r.GetColors())
	if r.GetColors() != nil && r.GetCols() == 0 && r.GetRows() == 0 {
		return nil
	}
	return s.ResizeCells(uint16(r.GetCols()), uint16(r.GetRows()), uint16(r.GetCellWidth()), uint16(r.GetCellHeight()))
}
