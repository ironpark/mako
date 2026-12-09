package daemon

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	omprpc "github.com/can1357/oh-my-pi/sdk/go/omp-rpc"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/codexbridge"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

var (
	claudeGoalConfirmWait = 2 * time.Second
	claudeGoalConfirmPoll = 100 * time.Millisecond
)

// goalActionGuard serializes goal actions per session so concurrent requests
// cannot interleave commands or RPCs.
type goalActionGuard struct {
	mu       sync.Mutex
	inFlight map[string]bool
}

func (g *goalActionGuard) acquire(sessionID string) (func(), bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.inFlight == nil {
		g.inFlight = map[string]bool{}
	}
	if g.inFlight[sessionID] {
		return nil, false
	}
	g.inFlight[sessionID] = true
	return func() {
		g.mu.Lock()
		delete(g.inFlight, sessionID)
		g.mu.Unlock()
	}, true
}

// handleGoalAction sets, edits, clears, pauses, resumes, or drops a session's
// tracked long-running goal.
func (d *Daemon) handleGoalAction(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serveWithDirect(d, ctx, stream, env, protocol.TypeSessionInfo, func(r *protocol.GoalAction) (*protocol.SessionInfo, error) {
		return d.goalAction(ctx, r)
	})
}

func (d *Daemon) goalAction(ctx context.Context, req *protocol.GoalAction) (*protocol.SessionInfo, error) {
	s, ok := d.scopedSession(req.GetNodeId(), req.GetSessionId())
	if !ok {
		return nil, fmt.Errorf("unknown session %q", req.GetSessionId())
	}
	if config.IsSSHNodeID(s.Info().GetNodeId()) || s.Info().GetCaps()&protocol.CapDirectSSH != 0 {
		return nil, &protocol.CodedError{
			Code:    protocol.CodeUnsupported,
			Message: "goal actions require a remote makod daemon on SSH hosts",
		}
	}

	action := strings.ToLower(strings.TrimSpace(req.GetAction()))
	objective := strings.TrimSpace(req.GetObjective())
	targetRev := strings.TrimSpace(req.GetTargetRevision())
	switch action {
	case protocol.GoalActionSet, protocol.GoalActionEdit:
		if objective == "" {
			return nil, errors.New("goal objective cannot be empty")
		}
	case protocol.GoalActionClear, protocol.GoalActionPause, protocol.GoalActionResume, protocol.GoalActionDrop:
	default:
		return nil, fmt.Errorf("unsupported goal action %q", req.GetAction())
	}

	release, acquired := d.goalActions.acquire(s.ID())
	if !acquired {
		return nil, errors.New("goal action already in progress")
	}
	defer release()

	d.refreshActivity(s)
	info := s.Info()
	if info.GetState() != protocol.StateRunning {
		return nil, errors.New("session is not running")
	}
	if targetRev != "" {
		cur := info.GetGoal()
		if !cur.Active() || cur.GetSourceRevision() != targetRev {
			return nil, errors.New("the goal changed; review the current goal and try again")
		}
	}

	if info.GetAgentProtocol() == agentspec.ProtocolOMPRPC {
		return d.ompRPCGoalAction(ctx, s, info, action, objective, targetRev)
	}
	if b := d.codexBridge(s.ID()); b != nil {
		return d.codexGoalAction(ctx, s, b, action, objective)
	}
	return d.commandGoalAction(ctx, s, info, action, objective)
}

func (d *Daemon) ompRPCGoalAction(ctx context.Context, s *session.Session, info *protocol.SessionInfo, action, objective, targetRev string) (*protocol.SessionInfo, error) {
	b, err := d.requireOMPRPCBridge(s.ID())
	if err != nil {
		return nil, err
	}
	switch action {
	case protocol.GoalActionSet:
		if err := b.ompWorkGoal(ctx, omprpc.GoalCommand{
			Op:        omprpc.GoalOpCreate,
			Objective: &objective,
		}, ""); err != nil {
			return nil, err
		}
		return s.Info(), nil
	case protocol.GoalActionPause, protocol.GoalActionResume, protocol.GoalActionDrop:
		cur := info.GetGoal()
		if !cur.Active() {
			return nil, fmt.Errorf("no active goal to %s", action)
		}
		id := targetRev
		if id == "" {
			id = cur.GetSourceRevision()
		}
		var op omprpc.GoalOp
		switch action {
		case protocol.GoalActionPause:
			op = omprpc.GoalOpPause
		case protocol.GoalActionResume:
			op = omprpc.GoalOpResume
		case protocol.GoalActionDrop:
			op = omprpc.GoalOpDrop
		}
		if err := b.ompWorkGoal(ctx, omprpc.GoalCommand{Op: op}, id); err != nil {
			return nil, err
		}
		return s.Info(), nil
	default:
		return nil, &protocol.CodedError{
			Code:    protocol.CodeUnsupported,
			Message: fmt.Sprintf("goal action %q is not supported on this session", action),
		}
	}
}

func (d *Daemon) codexGoalAction(ctx context.Context, s *session.Session, b *codexbridge.Bridge, action, objective string) (*protocol.SessionInfo, error) {
	var err error
	switch action {
	case protocol.GoalActionClear:
		err = b.ClearGoal(ctx, s)
	case protocol.GoalActionSet, protocol.GoalActionEdit:
		err = b.SetGoal(ctx, s, objective)
	default:
		return nil, &protocol.CodedError{
			Code:    protocol.CodeUnsupported,
			Message: fmt.Sprintf("goal action %q is not supported on this session", action),
		}
	}
	if err != nil {
		if protocol.HasCode(err, protocol.CodeUnsupported) {
			d.refreshSessionDynamicCaps(s)
		}
		return nil, err
	}
	return s.Info(), nil
}

func (d *Daemon) commandGoalAction(ctx context.Context, s *session.Session, info *protocol.SessionInfo, action, objective string) (*protocol.SessionInfo, error) {
	saved, _ := d.savedRecord(s.ID())
	if d.acpBridge(s.ID()) != nil {
		return nil, &protocol.CodedError{
			Code:    protocol.CodeUnsupported,
			Message: fmt.Sprintf("agent %q does not support goal actions", info.GetAgent()),
		}
	}
	drv, ok := d.nativeSessionDriver(info, saved, d.agents())
	if !ok {
		return nil, &protocol.CodedError{
			Code:    protocol.CodeUnsupported,
			Message: fmt.Sprintf("agent %q does not support goal actions", info.GetAgent()),
		}
	}
	cur := info.GetGoal()
	var (
		cmd      string
		wantText string
	)
	switch action {
	case protocol.GoalActionSet:
		gs, ok := drv.(agent.GoalSetter)
		if !ok {
			return nil, &protocol.CodedError{
				Code:    protocol.CodeUnsupported,
				Message: fmt.Sprintf("agent %q does not support goal actions", info.GetAgent()),
			}
		}
		cmd = gs.GoalSetCommand(objective)
		wantText = strings.TrimSpace(strings.TrimPrefix(cmd, "/"+gs.GoalCommandName()))
	case protocol.GoalActionEdit:
		ge, ok := drv.(agent.GoalEditor)
		if !ok {
			return nil, &protocol.CodedError{
				Code:    protocol.CodeUnsupported,
				Message: "editing the goal is not supported on this session",
			}
		}
		if !cur.Active() {
			return nil, errors.New("no active goal to edit")
		}
		if !cur.GetCanEdit() {
			return nil, &protocol.CodedError{
				Code:    protocol.CodeUnsupported,
				Message: "editing the goal is not supported on this session",
			}
		}
		cmd = ge.GoalEditCommand(objective)
		if gs, ok := drv.(agent.GoalSetter); ok {
			wantText = strings.TrimSpace(strings.TrimPrefix(cmd, "/"+gs.GoalCommandName()))
		} else {
			wantText = strings.TrimSpace(objective)
		}
	case protocol.GoalActionClear:
		gc, ok := drv.(agent.GoalClearer)
		if !ok {
			return nil, &protocol.CodedError{
				Code:    protocol.CodeUnsupported,
				Message: "clearing the goal is not supported on this session",
			}
		}
		if !cur.Active() {
			return nil, errors.New("no active goal to clear")
		}
		if !cur.GetCanClear() {
			return nil, &protocol.CodedError{
				Code:    protocol.CodeUnsupported,
				Message: "clearing the goal is not supported on this session",
			}
		}
		cmd = gc.GoalClearCommand()
	default:
		return nil, &protocol.CodedError{
			Code:    protocol.CodeUnsupported,
			Message: fmt.Sprintf("goal action %q is not supported on this session", action),
		}
	}

	// Readiness checks so `/goal ...` never corrupts an active turn, dialog, or approval.
	if info.GetApproval() != nil || info.GetDialog() != nil {
		return nil, errors.New("goal action is not ready while waiting on a dialog or approval")
	}
	if info.GetBusy() {
		return nil, errors.New("goal action is not ready while the agent is busy")
	}
	atPrompt, _ := s.AtPrompt()
	if !atPrompt {
		return nil, errors.New("goal action is only available while the agent is idle at its prompt")
	}

	if cmd == "" {
		return nil, errors.New("goal objective cannot be empty")
	}

	prevRev := cur.GetSourceRevision()
	if err := s.Send(cmd, []byte{'\r'}); err != nil {
		return nil, err
	}

	if s.TranscriptPath() != "" && claudeGoalConfirmWait > 0 {
		if err := d.waitForGoalTranscript(ctx, s, action, prevRev, wantText); err != nil {
			return nil, err
		}
	}
	return s.Info(), nil
}

// waitForGoalTranscript polls refreshActivity briefly after submitting a slash
// command so GoalAction returns the updated SessionInfo as soon as the agent
// writes its goal_status attachment.
func (d *Daemon) waitForGoalTranscript(ctx context.Context, s *session.Session, action, prevRev, wantText string) error {
	deadline := time.NewTimer(claudeGoalConfirmWait)
	defer deadline.Stop()
	tick := time.NewTicker(claudeGoalConfirmPoll)
	defer tick.Stop()
	for {
		d.refreshActivity(s)
		g := s.Info().GetGoal()
		if action == protocol.GoalActionClear {
			if !g.Active() {
				return nil
			}
		} else if g.Active() && g.GetSourceRevision() != prevRev && (wantText == "" || strings.TrimSpace(g.GetText()) == wantText) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-s.Done():
			return nil
		case <-deadline.C:
			return nil
		case <-tick.C:
		}
	}
}
