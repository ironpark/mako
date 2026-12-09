package daemon

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
	"weak"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/acp"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/codex/appserver"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/agent/transcript"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

// transcriptSegment records a prior agent's conversation inside a session
// before a mid-session agent switch so Chat history and MCP on-demand turn
// inspection stay continuous across switches.
type transcriptSegment struct {
	Agent            string    `json:"agent"`
	AgentProtocol    string    `json:"agent_protocol,omitempty"`
	Profile          string    `json:"profile,omitempty"`
	Model            string    `json:"model,omitempty"`
	Project          string    `json:"project,omitempty"`
	Sandbox          string    `json:"sandbox,omitempty"`
	SandboxKnown     bool      `json:"sandbox_known,omitempty"`
	ConversationID   string    `json:"conversation_id,omitempty"`
	TranscriptPath   string    `json:"transcript_path,omitempty"`
	ACPSessionID     string    `json:"acp_session_id,omitempty"`
	OMPLeaf          string    `json:"omp_leaf,omitempty"`
	OMPLeafKnown     bool      `json:"omp_leaf_known,omitempty"`
	SwitchedAt       time.Time `json:"switched_at"`
	TurnCount        int       `json:"turn_count,omitempty"`
	HandoffTokens    int       `json:"handoff_tokens,omitempty"`
	HandoffBudget    int       `json:"handoff_budget,omitempty"`
	HandoffToAgent   string    `json:"handoff_to_agent,omitempty"`
	HandoffToProfile string    `json:"handoff_to_profile,omitempty"`
	HandoffToModel   string    `json:"handoff_to_model,omitempty"`
}

// ratchetSwitchSandbox monotonically ratchets a session's sandbox mode across a
// mid-session agent switch so switching can tighten sandboxing ("" ->
// workspace-ssh -> workspace) but never relax an already-sandboxed session.
func ratchetSwitchSandbox(prior, target string) string {
	switch prior {
	case "":
		return target
	case agentspec.SandboxWorkspace:
		return agentspec.SandboxWorkspace
	case agentspec.SandboxWorkspaceSSH:
		if target == agentspec.SandboxWorkspace {
			return agentspec.SandboxWorkspace
		}
		return agentspec.SandboxWorkspaceSSH
	default:
		if target == agentspec.SandboxWorkspace {
			return agentspec.SandboxWorkspace
		}
		return prior
	}
}

// segmentSandbox returns the sandbox mode under which seg ran, distinguishing
// an explicitly unsandboxed prior segment (SandboxKnown && Sandbox == "") from
// a legacy saved segment where Sandbox was not yet recorded.
func segmentSandbox(seg transcriptSegment, fallback string) string {
	if seg.SandboxKnown || seg.Sandbox != "" {
		return seg.Sandbox
	}
	return fallback
}

// switchCloseTracker remembers child sessions currently closing or recently
// closed due to an in-place agent switch so followProjectAgent / noteExit does
// not emit spurious "It exited without reporting." notifications to the parent.
type switchCloseTracker struct {
	mu  sync.Mutex
	byD map[weak.Pointer[Daemon]]map[string]*switchCloseState
}

type switchCloseState struct {
	active     int
	switchedAt map[int64]bool
}

var switchClosings switchCloseTracker

func (d *Daemon) beginSwitchClose(sessionID string, startedAtNano int64) func() {
	dk := weak.Make(d)
	switchClosings.mu.Lock()
	if switchClosings.byD == nil {
		switchClosings.byD = map[weak.Pointer[Daemon]]map[string]*switchCloseState{}
	}
	if len(switchClosings.byD) >= 64 {
		for k := range switchClosings.byD {
			if k.Value() == nil {
				delete(switchClosings.byD, k)
			}
		}
	}
	m := switchClosings.byD[dk]
	if m == nil {
		m = map[string]*switchCloseState{}
		switchClosings.byD[dk] = m
	}
	st := m[sessionID]
	if st == nil {
		st = &switchCloseState{}
		m[sessionID] = st
	}
	st.active++
	if startedAtNano != 0 {
		if st.switchedAt == nil {
			st.switchedAt = map[int64]bool{}
		}
		st.switchedAt[startedAtNano] = true
	}
	switchClosings.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			switchClosings.mu.Lock()
			if m := switchClosings.byD[dk]; m != nil {
				if st := m[sessionID]; st != nil && st.active > 0 {
					st.active--
				}
			}
			switchClosings.mu.Unlock()
		})
	}
}

func (d *Daemon) isSwitchClosing(info *protocol.SessionInfo) bool {
	if info == nil {
		return false
	}
	dk := weak.Make(d)
	switchClosings.mu.Lock()
	defer switchClosings.mu.Unlock()
	m := switchClosings.byD[dk]
	if m == nil {
		return false
	}
	st := m[info.GetId()]
	if st == nil {
		return false
	}
	if st.active > 0 {
		return true
	}
	if ts := info.GetStartedAt(); ts != nil && ts.IsValid() {
		return st.switchedAt[ts.AsTime().UnixNano()]
	}
	return false
}

func (d *Daemon) forgetSwitchClose(sessionID string) {
	dk := weak.Make(d)
	switchClosings.mu.Lock()
	if m := switchClosings.byD[dk]; m != nil {
		delete(m, sessionID)
		if len(m) == 0 {
			delete(switchClosings.byD, dk)
		}
	}
	switchClosings.mu.Unlock()
}

// switchStart marks a context starting a replacement agent process during a
// mid-session switch so conversationFor starts a fresh native conversation
// instead of trying to recover or resume the outgoing agent's log.
type switchStart struct{}

func switching(ctx context.Context) context.Context {
	return context.WithValue(ctx, switchStart{}, true)
}

func isSwitching(ctx context.Context) bool {
	v, _ := ctx.Value(switchStart{}).(bool)
	return v
}

func (d *Daemon) registerSessionCleanup(s *session.Session) chan struct{} {
	ch := make(chan struct{})
	d.cleanupMu.Lock()
	if d.cleanups == nil {
		d.cleanups = map[*session.Session]chan struct{}{}
	}
	d.cleanups[s] = ch
	d.cleanupMu.Unlock()
	return ch
}

func (d *Daemon) finishSessionCleanup(s *session.Session, ch chan struct{}) {
	d.cleanupMu.Lock()
	if d.cleanups[s] == ch {
		delete(d.cleanups, s)
	}
	d.cleanupMu.Unlock()
	close(ch)
}

func (d *Daemon) waitSessionCleanup(s *session.Session) {
	if s == nil {
		return
	}
	d.cleanupMu.Lock()
	ch := d.cleanups[s]
	d.cleanupMu.Unlock()
	if ch != nil {
		<-ch
	}
}

func (d *Daemon) waitAllSessionCleanups() {
	for {
		d.cleanupMu.Lock()
		if len(d.cleanups) == 0 {
			d.cleanupMu.Unlock()
			return
		}
		chs := make([]chan struct{}, 0, len(d.cleanups))
		for _, ch := range d.cleanups {
			chs = append(chs, ch)
		}
		d.cleanupMu.Unlock()
		for _, ch := range chs {
			<-ch
		}
	}
}

func (d *Daemon) pendingSessionCleanup(id string) chan struct{} {
	d.cleanupMu.Lock()
	defer d.cleanupMu.Unlock()
	for s, ch := range d.cleanups {
		if s != nil && s.ID() == id {
			return ch
		}
	}
	return nil
}

func (d *Daemon) handoffBudgetTokens() int {
	return transcript.NormalizeHandoffBudget(d.followed().handoff.BudgetTokens)
}

func (d *Daemon) handleSwitchSessionAgent(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serveWithDirect(d, ctx, stream, env, protocol.TypeSwitchSessionAgentResult, func(r *protocol.SwitchSessionAgent) (*protocol.SwitchSessionAgentResult, error) {
		return d.switchSessionAgent(ctx, r)
	})
}

func (d *Daemon) handleBranchSessionFromTurn(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serveWithDirectCtx(d, ctx, stream, env, protocol.TypeBranchSessionResult, func(reqCtx context.Context, r *protocol.BranchSessionFromTurn) (*protocol.BranchSessionResult, error) {
		return d.branchSessionFromTurn(reqCtx, r)
	})
}

// cleanSwitchArgs strips stale conversation resume/selector flags (--resume,
// --session-id, --continue, --fork-session, etc.) and positional prompt args
// from an agent's OpenSession.Args while retaining runtime settings such as
// model, effort, add-dir, or permission flags.
func cleanSwitchArgs(agentName string, args []string) []string {
	if len(args) == 0 {
		return nil
	}
	if fl, ok := agentreg.As[agent.FreshLauncher](agentName); ok {
		cleaned := fl.Fresh(append([]string{agentName}, args...))
		if len(cleaned) <= 1 {
			return nil
		}
		return cleaned[1:]
	}
	return slices.Clone(args)
}

// buildTransitionOpenRequest builds a sanitized OpenSession request for an
// agent switch or turn branch, stripping stale conversation pickers, prompts,
// and routing fields.
func buildTransitionOpenRequest(
	baseReq *protocol.OpenSession,
	info *protocol.SessionInfo,
	targetAgent, targetProfile, targetModel, targetEffort string,
	preserveModelEffort, clearDevices bool,
) *protocol.OpenSession {
	var nextReq *protocol.OpenSession
	if baseReq != nil {
		nextReq = proto.CloneOf(baseReq)
	} else {
		nextReq = &protocol.OpenSession{
			Agent:   info.GetAgent(),
			Profile: info.GetProfile(),
			Project: info.GetProject(),
			Cols:    info.GetCols(),
			Rows:    info.GetRows(),
		}
	}
	nextReq.NodeId = ""
	nextReq.Agent = targetAgent
	nextReq.Profile = targetProfile
	nextReq.Prompt = ""
	nextReq.ParentSessionId = ""
	nextReq.Name = ""
	if clearDevices {
		nextReq.Devices = nil
		if w := nextReq.GetWorktree(); w != nil && w.GetPath() == "" {
			nextReq.Worktree = nil
		}
	}
	if targetAgent != info.GetAgent() {
		nextReq.OmpAcp = false
		if preserveModelEffort {
			nextReq.Model = ""
			nextReq.Effort = ""
		}
	}
	if !preserveModelEffort {
		nextReq.Model = targetModel
		nextReq.Effort = targetEffort
	}
	if targetAgent != info.GetAgent() || targetProfile != info.GetProfile() {
		nextReq.Args = nil
	} else {
		nextReq.Args = cleanSwitchArgs(targetAgent, nextReq.GetArgs())
	}
	if nextReq.Project == "" {
		nextReq.Project = info.GetProject()
	}
	if nextReq.Cols == 0 {
		nextReq.Cols = info.GetCols()
	}
	if nextReq.Rows == 0 {
		nextReq.Rows = info.GetRows()
	}
	return nextReq
}

// applyTransitionLaunchSeed stamps preflight-resolved protocol, capabilities,
// external-remote provenance, ForceFresh, and durable PendingHandoff onto dst
// so startup launches the exact backend verified during preflight and never
// silently drops handoff context on OMP RPC or ACP.
func applyTransitionLaunchSeed(dst *savedSession, req *protocol.OpenSession, resolved agentspec.Launch, pendingHandoff string) {
	targetAgent := req.GetAgent()
	targetProfile := req.GetProfile()
	nextOMPRPC := resolved.Protocol == agentspec.ProtocolOMPRPC
	if resolved.IsACP() && targetAgent == "omp" {
		req.OmpAcp = true
	}
	dst.Info.Agent = targetAgent
	dst.Info.Profile = targetProfile
	dst.Info.ConversationId = ""
	dst.Info.Command = nil
	dst.Info.Headless = resolved.IsACP() || nextOMPRPC
	dst.Info.AgentProtocol = ""
	var targetCaps uint32
	switch {
	case nextOMPRPC:
		dst.Info.AgentProtocol = agentspec.ProtocolOMPRPC
		targetCaps = agentreg.Caps(targetAgent) | ompRPCCaps
		dst.PendingHandoff = pendingHandoff
	case resolved.IsACP():
		dst.Info.AgentProtocol = agentspec.ProtocolACP
		targetCaps = acp.Caps
		dst.PendingHandoff = pendingHandoff
	default:
		targetCaps = agentreg.Caps(targetAgent)
		dst.PendingHandoff = ""
	}
	dst.Info.Caps = targetCaps &^ session.DynamicSessionCapMask
	dst.ExternalRemote = appserver.SplitRemoteLaunch(resolved.Command).ExternalRemote ||
		(req != nil && appserver.HasExternalRemoteFlag(req.GetArgs()))
	dst.Info.State = protocol.StateStopped
	dst.Info.Status = ""
	dst.Info.Approval = nil
	dst.Info.Dialog = nil
	dst.Info.AuthError = nil
	dst.Request = proto.CloneOf(req)
	dst.TranscriptPath = ""
	dst.ACPSessionID = ""
	dst.OMPTranscriptExpected = false
	dst.ExemptADBPorts = nil
	dst.ForceFresh = true
}

// deliverHandoffPrompt delivers handoff context to a freshly started switched
// or branched session. OMP RPC and ACP sessions deliver durably via
// PendingHandoff + deliverSessionNotice inside startSessionWithOwner; Codex
// and PTY sessions deliver here using a single captured bridge reference and
// Step A's 4-state delivery status.
func (d *Daemon) deliverHandoffPrompt(s *session.Session, resolved agentspec.Launch, prompt string) {
	if s == nil || prompt == "" {
		return
	}
	if resolved.Protocol == agentspec.ProtocolOMPRPC || resolved.IsACP() {
		return
	}
	id := s.ID()
	if b := d.acpBridge(id); b != nil {
		if st, err := b.dispatchPromptStatus(d.ctx, prompt, false); st != DeliveryAccepted && st != DeliveryUncertain {
			d.log.Warn("handoff prompt: acp delivery failed", "session", id, "err", err)
		}
		return
	}
	if b := d.codexBridge(id); b != nil {
		if b.threadID() == "" {
			go d.deliverCodexOrInitialPrompt(s, b, prompt)
			return
		}
		st, err := d.deliverViaCodexBridgeStatus(d.ctx, id, prompt)
		if st == DeliveryAccepted || st == DeliveryUncertain {
			if st == DeliveryUncertain {
				d.log.Warn("handoff prompt: codex delivery uncertain; settling to avoid replay", "session", id, "err", err)
			}
			return
		}
		go d.deliverCodexOrInitialPrompt(s, b, prompt)
		return
	}
	go d.deliverInitialPrompt(s, prompt)
}

func buildHandoffSummary(
	fromAgent, fromProfile, fromModel, toAgent, toProfile, toModel string,
	slice transcript.HandoffSlice,
	hasMCP bool,
) (*protocol.HandoffSummary, int) {
	omittedCount := 0
	if slice.OmittedFrom > 0 && slice.OmittedTo >= slice.OmittedFrom {
		omittedCount = slice.OmittedTo - slice.OmittedFrom + 1
	}
	return &protocol.HandoffSummary{
		FromAgent:       fromAgent,
		FromProfile:     fromProfile,
		FromModel:       fromModel,
		ToAgent:         toAgent,
		ToProfile:       toProfile,
		ToModel:         toModel,
		TotalTurns:      int32(slice.TotalTurns),
		IncludedTurns:   int32(len(slice.IncludedTurns)),
		OmittedTurns:    int32(omittedCount),
		EstimatedTokens: int32(slice.EstimatedTokens),
		BudgetTokens:    int32(slice.BudgetTokens),
		McpPointers:     hasMCP && omittedCount > 0,
	}, omittedCount
}

func (d *Daemon) branchSessionFromTurn(ctx context.Context, req *protocol.BranchSessionFromTurn) (*protocol.BranchSessionResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	sourceID := strings.TrimSpace(req.GetSourceSessionId())
	if sourceID == "" {
		return nil, errors.New("branch: missing source_session_id")
	}

	target := req.GetNodeId()
	d.sessionMu.Lock()
	live, hasLive := d.sessions.get(sourceID)
	if hasLive && !d.sessionMatchesTarget(target, live.Info().GetNodeId()) {
		live, hasLive = nil, false
	}
	saved, hasSaved := d.saved[sourceID]
	if hasSaved && (saved.Info == nil || !d.sessionMatchesTarget(target, saved.Info.GetNodeId())) {
		saved, hasSaved = savedSession{}, false
	}
	d.sessionMu.Unlock()
	if !hasLive && !hasSaved {
		return nil, fmt.Errorf("unknown session %q", sourceID)
	}

	var info *protocol.SessionInfo
	if hasLive {
		info = live.Info()
	} else {
		info = proto.CloneOf(saved.Info)
	}
	if err := d.denyPeerSession(ctx, target, sourceID, info); err != nil {
		return nil, err
	}

	directSSH := d.isDirectSSH(target) ||
		d.isDirectSSH(info.GetNodeId()) ||
		(config.IsSSHNodeID(info.GetNodeId()) && !d.local(info.GetNodeId())) ||
		info.GetCaps()&protocol.CapDirectSSH != 0
	if directSSH {
		return nil, &protocol.CodedError{
			Code:    protocol.CodeUnsupported,
			Message: "branching is not supported for direct-SSH sessions",
		}
	}
	if info.GetAgent() == "" || info.GetAgent() == agentspec.ShellName {
		return nil, &protocol.CodedError{
			Code:    protocol.CodeUnsupported,
			Message: "branching is not supported for shell sessions",
		}
	}

	targetAgent := strings.TrimSpace(req.GetTargetAgent())
	targetProfile := strings.TrimSpace(req.GetTargetProfile())
	if targetAgent == "" {
		targetAgent = info.GetAgent()
		if targetProfile == "" {
			targetProfile = info.GetProfile()
		}
	}
	if targetAgent == agentspec.ShellName {
		return nil, errors.New("branch: cannot branch to a plain shell session")
	}

	wantMsgID := strings.TrimSpace(req.GetMessageId())
	wantSHA := strings.ToLower(strings.TrimSpace(req.GetPromptSha256()))
	if wantMsgID == "" && wantSHA == "" {
		return nil, errors.New("branch: message_id or prompt_sha256 anchor is required")
	}

	// Build and validate the new session's OpenSession request before scanning,
	// stripping any stale resume/session-id/positional prompt flags.
	var baseReq *protocol.OpenSession
	if hasSaved && saved.Request != nil {
		baseReq = saved.Request
	}
	nextReq := buildTransitionOpenRequest(baseReq, info, targetAgent, targetProfile, "", "", true, true)

	// The branch's start is begun, its launch resolved as the session it
	// comes from resolves it (outgoing), pinned and checked, before
	// anything is published for it: its draft, its session.
	outgoing := saved
	outgoing.Info = info
	startCtx := switching(ctx)
	a, err := d.beginNewStart(startCtx, newSessionID(), nextReq, startFrom{prior: &outgoing, floor: saved.Sandbox})
	if err != nil {
		return nil, fmt.Errorf("branch: %w", err)
	}
	defer a.abort()
	resolved := a.launch

	// Resolve target segment index (defaulting to latest segment when unspecified).
	totalSegments := len(saved.Segments) + 1
	targetSegIdx := len(saved.Segments)
	if req.SegmentIndex != nil {
		targetSegIdx = int(req.GetSegmentIndex())
		if targetSegIdx < 0 || targetSegIdx >= totalSegments {
			return nil, &protocol.CodedError{
				Code:    protocol.CodeChanged,
				Message: fmt.Sprintf("branch: segment %d out of range (have %d)", targetSegIdx, totalSegments),
			}
		}
	}

	// Verify expected_conversation_id against the target segment. Whenever the
	// target segment has a known conversation ID, expected_conversation_id is
	// mandatory and must match exactly.
	var actualConvID string
	if targetSegIdx < len(saved.Segments) {
		actualConvID = saved.Segments[targetSegIdx].ConversationID
	} else {
		actualConvID = info.GetConversationId()
	}
	expectedConvID := strings.TrimSpace(req.GetExpectedConversationId())
	if (actualConvID != "" || expectedConvID != "") && actualConvID != expectedConvID {
		return nil, &protocol.CodedError{
			Code:    protocol.CodeChanged,
			Message: fmt.Sprintf("branch: conversation changed (expected %q, active %q)", expectedConvID, actualConvID),
		}
	}

	anchor := &transcript.BranchAnchor{
		HasUserTurn:  req.SegmentUserTurn != nil,
		UserTurn:     int(req.GetSegmentUserTurn()),
		MessageID:    wantMsgID,
		PromptSHA256: wantSHA,
	}

	// Stream target segment sequentially from byte 0 (NEVER head+tail elided),
	// stopping folding of messages, tool results, goals, and model usage
	// strictly BEFORE user turn T's record.
	var (
		targetSeg           transcript.SequentialSegment
		scannedOMPLeaf      string
		scannedOMPLeafKnown bool
	)
	if targetSegIdx < len(saved.Segments) {
		targetSeg, err = d.readSegmentSequential(ctx, info.GetProject(), saved.Segments[targetSegIdx], saved.Sandbox, anchor)
	} else {
		targetSeg, scannedOMPLeaf, scannedOMPLeafKnown, err = d.readCurrentSequential(ctx, sourceID, info, live, hasLive, saved, hasSaved, anchor)
	}
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		if errors.Is(err, transcript.ErrBranchAnchorNotFound) ||
			errors.Is(err, transcript.ErrBranchAnchorMismatch) ||
			errors.Is(err, transcript.ErrBranchAnchorAmbiguous) {
			return nil, &protocol.CodedError{
				Code:    protocol.CodeChanged,
				Message: "branch: " + err.Error(),
			}
		}
		return nil, fmt.Errorf("branch: read source transcript: %w", err)
	}

	resolvedTurn := targetSeg.ResolvedTurn
	draftPrompt := targetSeg.DraftPrompt

	// Collect ONLY turns strictly before (targetSegIdx, resolvedTurn):
	// prior segments 0..targetSegIdx-1 in full + targetSeg.Messages (already
	// cut strictly before user turn T's record). Goal state and model metadata
	// are folded strictly over 0..T-1 (never live post-cutoff SessionInfo).
	var (
		priorTurns []transcript.Turn
		priorGoal  transcript.GoalAtCutoff
		nextIdx    = 1
	)
	for segIdx := 0; segIdx < targetSegIdx; segIdx++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		seg := saved.Segments[segIdx]
		segData, segErr := d.readSegmentSequential(ctx, info.GetProject(), seg, saved.Sandbox, nil)
		if segErr != nil {
			if errors.Is(segErr, context.Canceled) || errors.Is(segErr, context.DeadlineExceeded) {
				return nil, segErr
			}
			return nil, fmt.Errorf("branch: read prior segment %d: %w", segIdx, segErr)
		}
		segTurns := transcript.GroupTurns(segData.Messages, transcript.TurnMeta{
			Segment: segIdx,
			Agent:   seg.Agent,
			Profile: seg.Profile,
			Model:   cmp.Or(segData.PriorModel, seg.Model),
		}, nextIdx)
		priorTurns = append(priorTurns, segTurns...)
		nextIdx += len(segTurns)
		if segData.FinalGoal.HasEvent {
			priorGoal = segData.FinalGoal
		}
	}

	var targetMeta transcript.TurnMeta
	if targetSegIdx < len(saved.Segments) {
		seg := saved.Segments[targetSegIdx]
		targetMeta = transcript.TurnMeta{
			Segment: targetSegIdx,
			Agent:   seg.Agent,
			Profile: seg.Profile,
			Model:   cmp.Or(targetSeg.PriorModel, seg.Model),
		}
	} else {
		var initialModel string
		if hasSaved && saved.Request != nil {
			initialModel = saved.Request.GetModel()
		}
		targetMeta = transcript.TurnMeta{
			Segment: targetSegIdx,
			Agent:   info.GetAgent(),
			Profile: info.GetProfile(),
			Model:   cmp.Or(targetSeg.PriorModel, initialModel),
		}
	}

	if len(targetSeg.Messages) > 0 {
		preTurns := transcript.GroupTurns(targetSeg.Messages, targetMeta, nextIdx)
		priorTurns = append(priorTurns, preTurns...)
	}

	goalText := ""
	if len(priorTurns) > 0 {
		if targetSeg.FinalGoal.HasEvent {
			goalText = targetSeg.FinalGoal.ActiveText
		} else if priorGoal.HasEvent {
			goalText = priorGoal.ActiveText
		}
	}

	budget := d.handoffBudgetTokens()
	var slice transcript.HandoffSlice
	if len(priorTurns) > 0 {
		// Suppress read_agent MCP pointers pointing into the mutable source
		// session so the branched session can never pull post-T turns or
		// mismatched elided ordinals from sourceID.
		slice = transcript.BuildHandoff(transcript.HandoffRequest{
			SessionID:    sourceID,
			Project:      nextReq.GetProject(),
			FromAgent:    targetMeta.Agent,
			FromProfile:  targetMeta.Profile,
			FromModel:    targetMeta.Model,
			ToAgent:      targetAgent,
			ToProfile:    targetProfile,
			ToModel:      nextReq.GetModel(),
			Goal:         goalText,
			Turns:        priorTurns,
			BudgetTokens: budget,
			HasMakoMCP:   false,
		})
	} else {
		slice = transcript.HandoffSlice{BudgetTokens: budget}
	}

	// Re-check source session state atomically right before spawning nextSession
	// to verify the source was not closed, switched, or moved to another
	// conversation / OMP active leaf while scanning.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	d.sessionMu.Lock()
	curLive, curHasLive := d.sessions.get(sourceID)
	if curHasLive && !d.sessionMatchesTarget(target, curLive.Info().GetNodeId()) {
		curLive, curHasLive = nil, false
	}
	curSaved, curHasSaved := d.saved[sourceID]
	if curHasSaved && (curSaved.Info == nil || !d.sessionMatchesTarget(target, curSaved.Info.GetNodeId())) {
		curSaved, curHasSaved = savedSession{}, false
	}
	d.sessionMu.Unlock()
	if !curHasLive && !curHasSaved {
		return nil, &protocol.CodedError{
			Code:    protocol.CodeChanged,
			Message: "branch: source session was closed during scan",
		}
	}
	if len(curSaved.Segments) != len(saved.Segments) {
		return nil, &protocol.CodedError{
			Code:    protocol.CodeChanged,
			Message: "branch: source session switched segments during scan",
		}
	}
	if targetSegIdx < len(curSaved.Segments) {
		curSeg := curSaved.Segments[targetSegIdx]
		origSeg := saved.Segments[targetSegIdx]
		if curSeg.ConversationID != actualConvID || curSeg.OMPLeaf != origSeg.OMPLeaf || curSeg.OMPLeafKnown != origSeg.OMPLeafKnown {
			return nil, &protocol.CodedError{
				Code:    protocol.CodeChanged,
				Message: fmt.Sprintf("branch: target segment %d changed during scan", targetSegIdx),
			}
		}
	} else {
		var curInfo *protocol.SessionInfo
		if curHasLive {
			curInfo = curLive.Info()
		} else {
			curInfo = curSaved.Info
		}
		if curInfo.GetConversationId() != actualConvID || curInfo.GetAgent() != info.GetAgent() {
			return nil, &protocol.CodedError{
				Code:    protocol.CodeChanged,
				Message: fmt.Sprintf("branch: conversation changed during scan (expected %q, active %q)", actualConvID, curInfo.GetConversationId()),
			}
		}
		curIsOMPRPC := curInfo.GetAgentProtocol() == agentspec.ProtocolOMPRPC || (curHasSaved && curSaved.isOMPRPC())
		if curIsOMPRPC && curHasLive && curInfo.GetState() == protocol.StateRunning {
			curLeaf, curLeafKnown, leafErr := d.liveOMPRPCLeaf(ctx, sourceID)
			if leafErr != nil || curLeafKnown != scannedOMPLeafKnown || curLeaf != scannedOMPLeaf {
				return nil, &protocol.CodedError{
					Code:    protocol.CodeChanged,
					Message: "branch: OMP active leaf changed during scan",
				}
			}
		}
	}

	// Pre-seed the new session's shared composer draft and preflight-resolved
	// launch state BEFORE publishing nextSession so subscribers never race with
	// an empty draft or an unnamed/wrong-protocol session, and OMP RPC / ACP
	// handoff context is durably backed by PendingHandoff.
	newID := a.id
	branchName := ""
	if origName := strings.TrimSpace(info.GetName()); origName != "" {
		branchName = origName + " (branch)"
	}
	seeded := d.seedSessionDraft(newID, draftPrompt)
	// However the start is left (an error, a panic), the draft of a
	// session it did not start is no session's.
	branched := false
	defer func() {
		if !branched {
			d.unseedSessionDraft(newID, seeded)
		}
	}()

	// The session the start resumes, saved by the start alone.
	seed := savedSession{
		Info: &protocol.SessionInfo{
			Id:      newID,
			NodeId:  d.config().NodeID,
			Project: a.req.GetProject(),
			Name:    branchName,
		},
		Sandbox: saved.Sandbox,
	}
	applyTransitionLaunchSeed(&seed, a.req, resolved, slice.Prompt)
	a.prior = &seed

	nextSession, err := a.start(startCtx)
	if err != nil {
		return nil, fmt.Errorf("branch: start %s: %w", targetAgent, err)
	}
	branched = true

	// Deliver prior-turn handoff context (if any) into the new session.
	d.deliverHandoffPrompt(nextSession, resolved, slice.Prompt)

	summary, _ := buildHandoffSummary(
		targetMeta.Agent, targetMeta.Profile, targetMeta.Model,
		targetAgent, targetProfile, nextReq.GetModel(),
		slice, false,
	)
	d.log.Info("session branched from turn",
		"source", sourceID,
		"branch", nextSession.ID(),
		"segment", targetSegIdx,
		"turn", resolvedTurn,
		"prior_turns", slice.TotalTurns,
		"target_agent", targetAgent,
	)
	return &protocol.BranchSessionResult{
		Session:     d.withHead(nextSession.Info()),
		Handoff:     summary,
		DraftPrompt: draftPrompt,
	}, nil
}

func (d *Daemon) readSegmentSequential(ctx context.Context, project string, seg transcriptSegment, sandboxMode string, anchor *transcript.BranchAnchor) (transcript.SequentialSegment, error) {
	if err := ctx.Err(); err != nil {
		return transcript.SequentialSegment{}, err
	}
	sandboxMode = segmentSandbox(seg, sandboxMode)
	segProject := cmp.Or(seg.Project, project)
	segInfo := &protocol.SessionInfo{
		Agent:          seg.Agent,
		AgentProtocol:  seg.AgentProtocol,
		Profile:        seg.Profile,
		Project:        segProject,
		ConversationId: seg.ConversationID,
	}
	isOMPRPC := seg.AgentProtocol == agentspec.ProtocolOMPRPC
	if isOMPRPC && seg.OMPLeafKnown && seg.OMPLeaf == "" {
		if anchor != nil {
			return transcript.SequentialSegment{}, transcript.ErrBranchAnchorNotFound
		}
		return transcript.SequentialSegment{}, nil
	}
	readPath := func(path string) (transcript.SequentialSegment, error) {
		if isOMPRPC {
			return transcript.ReadFullOMPBranchSequential(ctx, segInfo, path, seg.OMPLeaf, anchor)
		}
		return transcript.ReadFullSequential(ctx, segInfo, path, anchor)
	}
	if seg.TranscriptPath != "" {
		out, err := readPath(seg.TranscriptPath)
		if err == nil ||
			errors.Is(err, context.Canceled) ||
			errors.Is(err, context.DeadlineExceeded) ||
			errors.Is(err, transcript.ErrBranchAnchorNotFound) ||
			errors.Is(err, transcript.ErrBranchAnchorMismatch) ||
			errors.Is(err, transcript.ErrBranchAnchorAmbiguous) {
			return out, err
		}
	}
	if seg.ConversationID != "" {
		env := d.savedTranscriptEnv(savedSession{
			Info:           segInfo,
			Request:        &protocol.OpenSession{Agent: seg.Agent, Profile: seg.Profile, Project: segProject},
			TranscriptPath: seg.TranscriptPath,
			ACPSessionID:   seg.ACPSessionID,
			Sandbox:        sandboxMode,
		})
		path, err := transcript.Locate(ctx, segInfo, env)
		if err != nil {
			return transcript.SequentialSegment{}, err
		}
		if path != "" {
			return readPath(path)
		}
	}
	return transcript.SequentialSegment{}, errors.New("segment transcript not found")
}

func (d *Daemon) readCurrentSequential(
	ctx context.Context,
	sessionID string,
	info *protocol.SessionInfo,
	live *session.Session,
	hasLive bool,
	saved savedSession,
	hasSaved bool,
	anchor *transcript.BranchAnchor,
) (transcript.SequentialSegment, string, bool, error) {
	if err := ctx.Err(); err != nil {
		return transcript.SequentialSegment{}, "", false, err
	}
	isOMPRPC := info.GetAgentProtocol() == agentspec.ProtocolOMPRPC || (hasSaved && saved.isOMPRPC())
	var (
		ompLeaf      string
		ompLeafKnown bool
	)
	if isOMPRPC && hasLive && info.GetState() == protocol.StateRunning {
		leaf, ok, err := d.liveOMPRPCLeaf(ctx, cmp.Or(sessionID, info.GetId()))
		if err != nil {
			return transcript.SequentialSegment{}, "", false, fmt.Errorf("read OMP tree leaf: %w", err)
		}
		if ok {
			ompLeaf, ompLeafKnown = leaf, true
		}
	}
	if isOMPRPC && ompLeafKnown && ompLeaf == "" {
		if anchor != nil {
			return transcript.SequentialSegment{}, ompLeaf, ompLeafKnown, transcript.ErrBranchAnchorNotFound
		}
		return transcript.SequentialSegment{}, ompLeaf, ompLeafKnown, nil
	}
	path := ""
	if hasLive {
		path = live.TranscriptPath()
	}
	if path == "" && hasSaved {
		path = saved.TranscriptPath
	}
	if path == "" && info.GetConversationId() != "" {
		var env map[string]string
		if hasLive {
			env = live.TranscriptEnv()
		} else if hasSaved {
			env = d.savedTranscriptEnv(saved)
		}
		if located, err := transcript.Locate(ctx, info, env); err == nil && located != "" {
			path = located
		}
	}
	if path == "" {
		return transcript.SequentialSegment{}, ompLeaf, ompLeafKnown, errors.New("source session transcript not found")
	}
	if isOMPRPC {
		seg, err := transcript.ReadFullOMPBranchSequential(ctx, info, path, ompLeaf, anchor)
		return seg, ompLeaf, ompLeafKnown, err
	}
	seg, err := transcript.ReadFullSequential(ctx, info, path, anchor)
	return seg, ompLeaf, ompLeafKnown, err
}

func (d *Daemon) switchSessionAgent(ctx context.Context, req *protocol.SwitchSessionAgent) (*protocol.SwitchSessionAgentResult, error) {
	sessionID := strings.TrimSpace(req.GetSessionId())
	if sessionID == "" {
		return nil, errors.New("switch agent: missing session_id")
	}
	targetAgent := strings.TrimSpace(req.GetAgent())
	targetProfile := strings.TrimSpace(req.GetProfile())
	targetModel := strings.TrimSpace(req.GetModel())
	targetEffort := strings.TrimSpace(req.GetEffort())
	if targetAgent == "" {
		return nil, errors.New("switch agent: missing target agent")
	}
	if targetAgent == agentspec.ShellName {
		return nil, errors.New("switch agent: cannot hand off to a plain shell session")
	}

	release, ok := d.switchGuard.acquire(sessionID)
	if !ok {
		return nil, errors.New("an agent switch is already in progress for this session")
	}
	defer release()

	// The session as a start of it under way leaves it: a session still
	// starting is not yet one to switch, and may be none once it fails.
	if err := d.lockAfterStart(ctx, sessionID); err != nil {
		return nil, err
	}
	live, hasLive := d.sessions.get(sessionID)
	saved, hasSaved := d.saved[sessionID]
	d.sessionMu.Unlock()
	if !hasLive && (!hasSaved || saved.Info == nil) {
		return nil, fmt.Errorf("unknown session %q", sessionID)
	}

	var info *protocol.SessionInfo
	if hasLive {
		info = live.Info()
	} else {
		info = proto.CloneOf(saved.Info)
	}
	if err := d.denyPeerSession(ctx, req.GetNodeId(), sessionID, info); err != nil {
		return nil, err
	}
	fromOMPRPC := info.GetAgentProtocol() == agentspec.ProtocolOMPRPC
	if fromOMPRPC && hasLive && info.GetState() == protocol.StateRunning {
		if why := busyForPromotion(live, info, false); why != "" {
			return nil, fmt.Errorf("switch agent: %s", why)
		}
		if err := d.checkOMPRPCSettled(ctx, sessionID); err != nil {
			return nil, fmt.Errorf("switch agent: %w", err)
		}
	}

	directSSH := d.isDirectSSH(req.GetNodeId()) ||
		d.isDirectSSH(info.GetNodeId()) ||
		(config.IsSSHNodeID(info.GetNodeId()) && !d.local(info.GetNodeId()))
	if directSSH {
		return nil, &protocol.CodedError{
			Code:    protocol.CodeUnsupported,
			Message: "mid-session agent switching is not supported for direct-SSH sessions",
		}
	}

	// Build the replacement OpenSession request and validate it BEFORE stopping
	// the running session so an invalid target agent/profile/model never kills
	// the user's active agent.
	var baseReq *protocol.OpenSession
	if hasSaved && saved.Request != nil {
		baseReq = saved.Request
	}
	nextReq := buildTransitionOpenRequest(baseReq, info, targetAgent, targetProfile, targetModel, targetEffort, false, false)

	// The replacement's start is begun, its launch resolved as the running
	// session resolves it (outgoing), pinned and checked, and its devices
	// lent, before that session is touched: one refused (a coreless
	// endpoint, a sandbox this platform has not) leaves it running.
	outgoing := saved
	outgoing.Info = info
	startCtx := switching(ctx)
	a, _, err := d.beginStart(startCtx, sessionID, nextReq, "", "", "", startFrom{prior: &outgoing, replacing: true})
	if err != nil {
		return nil, fmt.Errorf("switch agent: %w", err)
	}
	defer a.abort()
	// What was read of the session is of the generation it is under the
	// claim, which no start of it can now change, or of none: one started
	// in between (a boot's restore) is not the one read, nor stopped as
	// it.
	d.sessionMu.Lock()
	now, nowLive := d.sessions.get(sessionID)
	d.sessionMu.Unlock()
	if nowLive != hasLive || now != live {
		return nil, fmt.Errorf("switch agent: session %q changed as the switch began; try again", sessionID)
	}
	configured := outgoing.launchAgents(a.req, a.configured)
	resolved := a.launch

	// Snapshot outgoing session metadata and full conversation turns across all
	// prior segments + current segment BEFORE closing the old process.
	fromAgent := info.GetAgent()
	fromProfile := info.GetProfile()
	fromModel := d.sessionCurrentModel(info, live, hasLive, saved)
	fromConvID := info.GetConversationId()
	fromTranscriptPath := ""
	if hasLive {
		fromTranscriptPath = live.TranscriptPath()
	}
	if fromTranscriptPath == "" && hasSaved {
		fromTranscriptPath = saved.TranscriptPath
	}
	if fromOMPRPC && saved.OMPTranscriptExpected {
		if err := transcript.Verify(info, fromTranscriptPath); err != nil {
			return nil, fmt.Errorf("switch agent: cannot verify OMP RPC transcript: %w", err)
		}
	}

	var fromOMPLeaf string
	var fromOMPLeafKnown bool
	if fromOMPRPC && hasLive && info.GetState() == protocol.StateRunning {
		var leafErr error
		fromOMPLeaf, fromOMPLeafKnown, leafErr = d.liveOMPRPCLeaf(ctx, sessionID)
		if leafErr != nil {
			return nil, fmt.Errorf("switch agent: read OMP tree leaf: %w", leafErr)
		}
	}

	allTurns, curSegTurns, _ := d.sessionAllTurns(ctx, sessionID, info, live, hasLive, saved, hasSaved, fromOMPLeaf, fromOMPLeafKnown)

	budget := d.handoffBudgetTokens()
	if req.GetBudgetTokens() > 0 {
		budget = transcript.NormalizeHandoffBudget(int(req.GetBudgetTokens()))
	}
	hasMCP := d.supportsAgentMCP(targetAgent, targetProfile, configured)
	goalText := ""
	if g := info.GetGoal(); g.Active() {
		goalText = g.GetText()
	}

	slice := transcript.BuildHandoff(transcript.HandoffRequest{
		SessionID:    sessionID,
		Project:      nextReq.GetProject(),
		FromAgent:    fromAgent,
		FromProfile:  fromProfile,
		FromModel:    fromModel,
		ToAgent:      targetAgent,
		ToProfile:    targetProfile,
		ToModel:      targetModel,
		Goal:         goalText,
		Turns:        allTurns,
		BudgetTokens: budget,
		HasMakoMCP:   hasMCP,
		ExtraNote:    req.GetNote(),
	})

	nextSegments := slices.Clone(saved.Segments)
	if fromAgent != "" && (fromConvID != "" || fromTranscriptPath != "" || curSegTurns > 0) {
		nextSegments = append(nextSegments, transcriptSegment{
			Agent:            fromAgent,
			AgentProtocol:    info.GetAgentProtocol(),
			Profile:          fromProfile,
			Model:            fromModel,
			Project:          info.GetProject(),
			Sandbox:          saved.Sandbox,
			SandboxKnown:     true,
			ConversationID:   fromConvID,
			TranscriptPath:   fromTranscriptPath,
			ACPSessionID:     saved.ACPSessionID,
			OMPLeaf:          fromOMPLeaf,
			OMPLeafKnown:     fromOMPLeafKnown,
			SwitchedAt:       time.Now().UTC(),
			TurnCount:        curSegTurns,
			HandoffTokens:    slice.EstimatedTokens,
			HandoffBudget:    slice.BudgetTokens,
			HandoffToAgent:   targetAgent,
			HandoffToProfile: targetProfile,
			HandoffToModel:   targetModel,
		})
	}

	// Stop the old process cleanly and wait for its teardown goroutine to
	// release MCP peers, token files, and bridges before reusing sessionID.
	if hasLive {
		endSwitchClose, err := d.stopLiveSessionForTransition(sessionID, live)
		if err != nil {
			return nil, err
		}
		defer endSwitchClose()
	}

	// The start resumes the session as it stopped, with its native
	// conversation bindings cleared and its segment archived: saved by the
	// start, which, should it fail, leaves the stopped session as it was,
	// its conversation resumable.
	d.sessionMu.Lock()
	switchedSaved := d.saved[sessionID]
	if switchedSaved.Info == nil {
		switchedSaved.Info = proto.CloneOf(info)
	} else {
		switchedSaved.Info = proto.CloneOf(switchedSaved.Info)
	}
	d.sessionMu.Unlock()
	applyTransitionLaunchSeed(&switchedSaved, a.req, resolved, slice.Prompt)
	switchedSaved.Segments = nextSegments
	a.prior = &switchedSaved

	nextSession, err := a.start(startCtx)
	d.invalidatePriorSegments(sessionID)
	if err != nil {
		return nil, fmt.Errorf("switch agent: start %s: %w", targetAgent, err)
	}

	d.deliverHandoffPrompt(nextSession, resolved, slice.Prompt)

	summary, omittedCount := buildHandoffSummary(
		fromAgent, fromProfile, fromModel,
		targetAgent, targetProfile, targetModel,
		slice, hasMCP,
	)
	d.log.Info("session agent switched",
		"id", sessionID,
		"from", fromAgent,
		"to", targetAgent,
		"turns", slice.TotalTurns,
		"omitted", omittedCount,
		"handoff_tokens", slice.EstimatedTokens,
	)
	return &protocol.SwitchSessionAgentResult{
		Session: d.withHead(nextSession.Info()),
		Handoff: summary,
	}, nil
}

// stopLiveSessionForTransition quiesces and closes an active session in place
// during an agent switch or worktree promotion without emitting spurious exit
// notifications or firing session_close_cmd. The caller must defer the returned
// cleanup function until the transition finishes.
func (d *Daemon) stopLiveSessionForTransition(sessionID string, live *session.Session) (func(), error) {
	// Stopped deliberately, from its first durable record of stopping on,
	// which unregisters it as one transition: no image of it a boot could
	// find has a restore start it again, nor can a shutdown's capture of
	// it, which saves only a generation still registered, save it to
	// restore again (applyShutdownCapture).
	d.sessionMu.Lock()
	if entry, ok := d.saved[sessionID]; ok {
		next, changed := entry.clearRestoreState()
		if next.RunID != "" {
			next.Intent, changed = "stopping", true
		}
		if changed {
			if err := d.storeSessionLocked(sessionID, next); err != nil {
				d.sessionMu.Unlock()
				return nil, err
			}
		}
	}
	d.sessions.remove(sessionID)
	d.sessionMu.Unlock()
	var liveStartedAt int64
	if ts := live.Info().GetStartedAt(); ts != nil && ts.IsValid() {
		liveStartedAt = ts.AsTime().UnixNano()
	}
	endSwitchClose := d.beginSwitchClose(sessionID, liveStartedAt)
	d.approvals.cancelSession(sessionID)
	d.endSessionSecrets(sessionID)
	_ = live.Close()
	d.waitSessionCleanup(live)
	d.live.forget(sessionID)
	d.sideForks.forget(sessionID)
	if err := d.finishStopping(sessionID); err != nil {
		endSwitchClose()
		return nil, err
	}
	// Stopped, core or none, as its record says (its exit, the session
	// removed, leaves it as it is): what a start replacing it leaves it
	// as, should that start fail. A core's was so as it finished stopping.
	d.sessionMu.Lock()
	if entry, ok := d.saved[sessionID]; ok && entry.Info.GetState() != protocol.StateStopped {
		d.journalSessionLocked(sessionID, entry.stopped(nil))
	}
	d.sessionMu.Unlock()
	return endSwitchClose, nil
}

// restoreSavedSessionLocked restores prevSaved (in StateStopped) or deletes
// sessionID from d.saved. Caller holds d.sessionMu.
func (d *Daemon) restoreSavedSessionLocked(sessionID string, prevSaved savedSession, hadPrev bool) {
	if hadPrev {
		prevSaved.Info = proto.CloneOf(prevSaved.Info)
		if prevSaved.Info != nil {
			prevSaved.Info.State = protocol.StateStopped
		}
		d.saved[sessionID] = prevSaved
	} else {
		delete(d.saved, sessionID)
	}
}

// rollbackSavedSession restores prevSaved on disk and invalidates cached prior
// transcript segments after an in-place transition fails. Returns any disk
// persistence error so callers do not destroy resources still referenced on
// disk.
func (d *Daemon) rollbackSavedSession(sessionID string, prevSaved savedSession, hadPrev bool) error {
	d.sessionMu.Lock()
	d.restoreSavedSessionLocked(sessionID, prevSaved, hadPrev)
	err := d.saveSessionsLocked()
	d.sessionMu.Unlock()
	d.invalidatePriorSegments(sessionID)
	return err
}

func (d *Daemon) sessionCurrentModel(info *protocol.SessionInfo, live *session.Session, hasLive bool, saved savedSession) string {
	if hasLive {
		if u := live.Reported(); u != nil && u.GetModel() != "" {
			return u.GetModel()
		}
		if u, err := d.usageForSession(live); err == nil && u != nil && u.GetModel() != "" {
			return u.GetModel()
		}
	}
	if saved.Request != nil && saved.Request.GetModel() != "" {
		return saved.Request.GetModel()
	}
	return ""
}

// sessionAllTurns loads every turn across a session's archived handoff segments
// followed by its current active conversation, numbered 1..N. It also returns
// how many turns belong to the current (latest) segment and whether any segment
// was truncated on disk.
func (d *Daemon) sessionAllTurns(
	ctx context.Context,
	sessionID string,
	info *protocol.SessionInfo,
	live *session.Session,
	hasLive bool,
	saved savedSession,
	hasSaved bool,
	ompLeaf string,
	ompLeafKnown bool,
) (all []transcript.Turn, currentSegTurns int, truncated bool) {
	nextIdx := 1
	for segIdx, seg := range saved.Segments {
		msgs, trunc := d.readSegmentMessages(ctx, info.GetProject(), seg, saved.Sandbox)
		if trunc {
			truncated = true
		}
		segTurns := transcript.GroupTurns(msgs, transcript.TurnMeta{
			Segment: segIdx,
			Agent:   seg.Agent,
			Profile: seg.Profile,
			Model:   seg.Model,
		}, nextIdx)
		all = append(all, segTurns...)
		nextIdx += len(segTurns)
	}

	curMsgs, curTrunc := d.readCurrentAllMessages(ctx, sessionID, info, live, hasLive, saved, hasSaved, ompLeaf, ompLeafKnown)
	if curTrunc {
		truncated = true
	}
	curTurns := transcript.GroupTurns(curMsgs, transcript.TurnMeta{
		Segment: len(saved.Segments),
		Agent:   info.GetAgent(),
		Profile: info.GetProfile(),
		Model:   d.sessionCurrentModel(info, live, hasLive, saved),
	}, nextIdx)
	all = append(all, curTurns...)
	return all, len(curTurns), truncated
}

func (d *Daemon) deliverCodexOrInitialPrompt(s *session.Session, b *codexBridge, prompt string) {
	var ctxDone <-chan struct{}
	if d.ctx != nil {
		ctxDone = d.ctx.Done()
	}
	deadline := time.NewTimer(initialPromptTimeout)
	defer deadline.Stop()
	tick := time.NewTicker(initialPromptPoll)
	defer tick.Stop()
	triedBridge := false
	for {
		if !triedBridge && d.codexBridge(s.ID()) == b && b.threadID() != "" {
			triedBridge = true
			if st, _ := d.deliverViaCodexBridgeStatus(d.ctx, s.ID(), prompt); st == DeliveryAccepted || st == DeliveryUncertain {
				return
			}
		}
		if d.initialPromptReady(s, time.Now()) {
			if !triedBridge && d.codexBridge(s.ID()) == b {
				if st, _ := d.deliverViaCodexBridgeStatus(d.ctx, s.ID(), prompt); st == DeliveryAccepted || st == DeliveryUncertain {
					return
				}
			}
			if err := s.Send(prompt, []byte{'\r'}); err != nil {
				d.log.Warn("handoff prompt: not typed", "session", s.ID(), "err", err)
			}
			return
		}
		select {
		case <-s.Done():
			return
		case <-ctxDone:
			return
		case <-deadline.C:
			d.log.Warn("handoff prompt: timed out waiting for prompt", "session", s.ID())
			return
		case <-tick.C:
		}
	}
}

func (d *Daemon) readSegmentMessages(ctx context.Context, project string, seg transcriptSegment, sandboxMode string) ([]*protocol.ChatMessage, bool) {
	sandboxMode = segmentSandbox(seg, sandboxMode)
	segProject := cmp.Or(seg.Project, project)
	segInfo := &protocol.SessionInfo{
		Agent:          seg.Agent,
		AgentProtocol:  seg.AgentProtocol,
		Profile:        seg.Profile,
		Project:        segProject,
		ConversationId: seg.ConversationID,
	}
	isOMPRPC := seg.AgentProtocol == agentspec.ProtocolOMPRPC
	if isOMPRPC && seg.OMPLeafKnown && seg.OMPLeaf == "" {
		return nil, false
	}
	readPath := func(path string) ([]*protocol.ChatMessage, bool, error) {
		if isOMPRPC {
			return transcript.ReadAllOMPBranch(segInfo, path, seg.OMPLeaf)
		}
		return transcript.ReadAllBound(segInfo, path)
	}
	if seg.TranscriptPath != "" {
		if msgs, trunc, err := readPath(seg.TranscriptPath); err == nil {
			return msgs, trunc
		}
	}
	if seg.ConversationID != "" {
		env := d.savedTranscriptEnv(savedSession{
			Info:           segInfo,
			Request:        &protocol.OpenSession{Agent: seg.Agent, Profile: seg.Profile, Project: segProject},
			TranscriptPath: seg.TranscriptPath,
			ACPSessionID:   seg.ACPSessionID,
			Sandbox:        sandboxMode,
		})
		if path, err := transcript.Locate(ctx, segInfo, env); err == nil && path != "" {
			if msgs, trunc, err := readPath(path); err == nil {
				return msgs, trunc
			}
		}
		if !isOMPRPC {
			if chat, err := transcript.Read(ctx, segInfo, env); err == nil && chat != nil {
				return chat.GetMessages(), chat.GetTruncated() || chat.GetStart() > 0
			}
		}
	}
	return nil, false
}

func (d *Daemon) readCurrentAllMessages(
	ctx context.Context,
	sessionID string,
	info *protocol.SessionInfo,
	live *session.Session,
	hasLive bool,
	saved savedSession,
	hasSaved bool,
	ompLeaf string,
	ompLeafKnown bool,
) ([]*protocol.ChatMessage, bool) {
	isOMPRPC := info.GetAgentProtocol() == agentspec.ProtocolOMPRPC || (hasSaved && saved.isOMPRPC())
	if isOMPRPC && !ompLeafKnown && hasLive && info.GetState() == protocol.StateRunning {
		if leaf, ok, err := d.liveOMPRPCLeaf(ctx, cmp.Or(sessionID, info.GetId())); err == nil && ok {
			ompLeaf, ompLeafKnown = leaf, true
		}
	}
	if isOMPRPC && ompLeafKnown && ompLeaf == "" {
		return nil, false
	}
	path := ""
	if hasLive {
		path = live.TranscriptPath()
	}
	if path == "" && hasSaved {
		path = saved.TranscriptPath
	}
	if path != "" && info.GetConversationId() != "" {
		var (
			msgs  []*protocol.ChatMessage
			trunc bool
			err   error
		)
		if isOMPRPC {
			msgs, trunc, err = transcript.ReadAllOMPBranch(info, path, ompLeaf)
		} else {
			msgs, trunc, err = transcript.ReadAllBound(info, path)
		}
		if err == nil {
			return msgs, trunc
		}
	}
	if hasLive {
		if chat, err := d.chatForSession(ctx, live, transcript.Span{}); err == nil && chat != nil {
			return chat.GetMessages(), chat.GetTruncated() || chat.GetStart() > 0
		}
	} else if hasSaved {
		if chat, err := d.chatForSaved(ctx, info, saved, transcript.Span{}); err == nil && chat != nil {
			return chat.GetMessages(), chat.GetTruncated() || chat.GetStart() > 0
		}
	}
	return nil, false
}

const maxPriorChatMessages = 200

type priorSegmentsKey struct {
	count            int
	lastSwitch       int64
	lastAgent        string
	lastProtocol     string
	lastProject      string
	lastConv         string
	lastPath         string
	lastOMPLeaf      string
	lastOMPLeafKnown bool
	lastSandbox      string
	lastSandboxKnown bool
	project          string
	sandbox          string
}

type priorSegmentsEntry struct {
	key        priorSegmentsKey
	prefix     []*protocol.ChatMessage
	truncated  bool
	hasMerged  bool
	baseChat   *protocol.Chat
	mergedChat *protocol.Chat
}

type priorSegmentsCache struct {
	mu  sync.Mutex
	byD map[weak.Pointer[Daemon]]map[string]*priorSegmentsEntry
	gen uint64
}

var priorChatCache priorSegmentsCache

func priorSegmentsKeyFor(saved savedSession) priorSegmentsKey {
	last := saved.Segments[len(saved.Segments)-1]
	return priorSegmentsKey{
		count:            len(saved.Segments),
		lastSwitch:       last.SwitchedAt.UnixNano(),
		lastAgent:        last.Agent,
		lastProtocol:     last.AgentProtocol,
		lastProject:      last.Project,
		lastConv:         last.ConversationID,
		lastPath:         last.TranscriptPath,
		lastOMPLeaf:      last.OMPLeaf,
		lastOMPLeafKnown: last.OMPLeafKnown,
		lastSandbox:      last.Sandbox,
		lastSandboxKnown: last.SandboxKnown,
		project:          saved.Info.GetProject(),
		sandbox:          saved.Sandbox,
	}
}

func (d *Daemon) invalidatePriorSegments(sessionID string) {
	dk := weak.Make(d)
	priorChatCache.mu.Lock()
	priorChatCache.gen++
	if m := priorChatCache.byD[dk]; m != nil {
		delete(m, sessionID)
		if len(m) == 0 {
			delete(priorChatCache.byD, dk)
		}
	}
	priorChatCache.mu.Unlock()
}

func mergePriorSegments(sessionID string, chat *protocol.Chat, prefix []*protocol.ChatMessage, prefixTruncated bool) *protocol.Chat {
	var out *protocol.Chat
	if chat != nil {
		out = shallow(chat)
	} else {
		out = &protocol.Chat{}
	}
	out.Supported = true
	if out.Conversation == "" {
		out.Conversation = "handoff:" + sessionID
	}
	if prefixTruncated {
		out.Truncated = true
	}
	merged := make([]*protocol.ChatMessage, 0, len(prefix)+len(out.Messages))
	merged = append(merged, prefix...)
	merged = append(merged, out.Messages...)
	out.Messages = merged
	return out
}

// withPriorSegments prepends archived handoff segments and their handoff
// divider messages onto a session's Chat reply when the reader is at the start
// of the current segment (Start == 0). This keeps the Chat feed continuous
// across mid-session agent switches without altering native log files.
func (d *Daemon) withPriorSegments(ctx context.Context, sessionID string, chat *protocol.Chat, span transcript.Span) *protocol.Chat {
	saved, ok := d.savedSession(sessionID)
	if !ok || len(saved.Segments) == 0 {
		return chat
	}
	// Only prepend prior segments when the current read reaches byte 0 of the
	// active conversation log (and not when reading an intermediate byte gap).
	if span.After > 0 {
		return chat
	}
	if chat != nil && chat.GetStart() > 0 {
		return chat
	}

	key := priorSegmentsKeyFor(saved)
	dk := weak.Make(d)

	priorChatCache.mu.Lock()
	gen := priorChatCache.gen
	if m := priorChatCache.byD[dk]; m != nil {
		if entry := m[sessionID]; entry != nil && entry.key == key {
			if entry.hasMerged && entry.baseChat == chat {
				cached := entry.mergedChat
				priorChatCache.mu.Unlock()
				return cached
			}
			// Archived prefix is cached; rebuild merged reply against the new
			// underlying chat pointer without re-reading archived segments.
			out := mergePriorSegments(sessionID, chat, entry.prefix, entry.truncated)
			entry.hasMerged = true
			entry.baseChat = chat
			entry.mergedChat = out
			priorChatCache.mu.Unlock()
			return out
		}
	}
	priorChatCache.mu.Unlock()

	project := saved.Info.GetProject()
	var prefix []*protocol.ChatMessage
	prefixTruncated := false
	for i, seg := range saved.Segments {
		segMsgs, trunc := d.readSegmentMessages(ctx, project, seg, saved.Sandbox)
		if trunc {
			prefixTruncated = true
		}
		prefix = append(prefix, segMsgs...)
		prefix = append(prefix, handoffDividerMessage(i, seg, trunc))
	}
	if len(prefix) > maxPriorChatMessages {
		prefix = slices.Clone(prefix[len(prefix)-maxPriorChatMessages:])
		prefixTruncated = true
	}

	out := mergePriorSegments(sessionID, chat, prefix, prefixTruncated)

	priorChatCache.mu.Lock()
	if priorChatCache.gen == gen {
		if priorChatCache.byD == nil {
			priorChatCache.byD = map[weak.Pointer[Daemon]]map[string]*priorSegmentsEntry{}
		}
		if len(priorChatCache.byD) >= 64 {
			for k := range priorChatCache.byD {
				if k.Value() == nil {
					delete(priorChatCache.byD, k)
				}
			}
		}
		m := priorChatCache.byD[dk]
		if m == nil {
			m = map[string]*priorSegmentsEntry{}
			priorChatCache.byD[dk] = m
		}
		m[sessionID] = &priorSegmentsEntry{
			key:        key,
			prefix:     prefix,
			truncated:  prefixTruncated,
			hasMerged:  true,
			baseChat:   chat,
			mergedChat: out,
		}
	}
	priorChatCache.mu.Unlock()
	return out
}

func handoffDividerMessage(idx int, seg transcriptSegment, truncated bool) *protocol.ChatMessage {
	from := seg.Agent
	if seg.Profile != "" {
		from += ":" + seg.Profile
	}
	to := seg.HandoffToAgent
	if seg.HandoffToProfile != "" {
		to += ":" + seg.HandoffToProfile
	}
	var parts []string
	parts = append(parts, fmt.Sprintf("Switched from %s to %s", cmp.Or(from, "agent"), cmp.Or(to, "agent")))
	if seg.TurnCount > 0 {
		if seg.TurnCount == 1 {
			parts = append(parts, "1 turn")
		} else {
			parts = append(parts, fmt.Sprintf("%d turns", seg.TurnCount))
		}
	}
	if seg.HandoffTokens > 0 {
		parts = append(parts, fmt.Sprintf("~%d tokens handed off", seg.HandoffTokens))
	}
	meta, _ := json.Marshal(struct {
		Segment        int    `json:"segment"`
		ConversationID string `json:"conversation_id,omitempty"`
		Truncated      bool   `json:"truncated,omitempty"`
		Turns          int    `json:"turns"`
		Tokens         int    `json:"tokens"`
	}{
		Segment:        idx,
		ConversationID: seg.ConversationID,
		Truncated:      truncated,
		Turns:          seg.TurnCount,
		Tokens:         seg.HandoffTokens,
	})
	return &protocol.ChatMessage{
		Role:   "handoff",
		Id:     fmt.Sprintf("handoff-%d-%d", idx, seg.SwitchedAt.Unix()),
		Kind:   "handoff",
		Tool:   from,
		Detail: to,
		Text:   strings.Join(parts, " · "),
		Result: string(meta),
	}
}
