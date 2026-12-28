package daemon

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"weak"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/codex/appserver"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/agent/transcript"
	"github.com/ironpark/mako/internal/app/daemon/codexbridge"
	"github.com/ironpark/mako/internal/app/daemon/launchgate"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

// transcriptSegment records a prior agent's conversation inside a session
// before a mid-session agent switch so Chat history and MCP on-demand turn
// inspection stay continuous across switches.
type transcriptSegment = sessionstore.TranscriptSegment

// ratchetSwitchSandbox monotonically ratchets a session's sandbox mode across a
// mid-session agent switch via the unified sandboxFor lattice so switching can
// tighten sandboxing ("" -> workspace-ssh -> workspace) but never relax an
// already-sandboxed session.
func ratchetSwitchSandbox(prior, target string) string {
	return launchgate.For(launchgate.SandboxOrigin{Prior: prior, PriorSwitch: true}, target)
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
	if fl, ok := agentreg.As[agent.Launcher](agentName); ok {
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

// buildTransitionLaunchDef computes the Definition and Outbox for a switched or
// branched session from preflight-resolved launch inputs.
func buildTransitionLaunchDef(req *protocol.OpenSession, resolved agentspec.Launch, nodeID, sandboxMode, pendingHandoff string) (sessionstore.Definition, sessionstore.Outbox) {
	targetAgent := req.GetAgent()
	targetProfile := req.GetProfile()
	nextOMPRPC := resolved.Protocol == agentspec.ProtocolOMPRPC
	if resolved.IsACP() && targetAgent == "omp" {
		req.OmpAcp = true
	}
	var protoMode, outboxPrompt string
	switch {
	case nextOMPRPC:
		protoMode = agentspec.ProtocolOMPRPC
		outboxPrompt = pendingHandoff
	case resolved.IsACP():
		protoMode = agentspec.ProtocolACP
		outboxPrompt = pendingHandoff
	}
	def := sessionstore.Definition{
		Request:  proto.CloneOf(req),
		NodeID:   nodeID,
		Agent:    targetAgent,
		Profile:  targetProfile,
		Protocol: protoMode,
		Headless: resolved.IsACP() || nextOMPRPC,
		Sandbox:  sandboxMode,
		ExternalRemote: appserver.SplitRemoteLaunch(resolved.Command).ExternalRemote ||
			(req != nil && appserver.HasExternalRemoteFlag(req.GetArgs())),
	}
	outbox := sessionstore.Outbox{
		PendingHandoff: outboxPrompt,
		ForceFresh:     true,
	}
	return def, outbox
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
		if st, err := b.DeliverPrompt(d.ctx, prompt); st != DeliveryAccepted && st != DeliveryUncertain {
			d.log.Warn("handoff prompt: acp delivery failed", "session", id, "err", err)
		}
		return
	}
	if b := d.codexBridge(id); b != nil {
		d.prompting.during(s, func() { d.deliverCodexOrInitialPrompt(s, b, prompt) })
		return
	}
	d.prompting.during(s, func() { d.deliverInitialPrompt(s, prompt) })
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
	live, hasLive := d.sessions.get(sourceID)
	if hasLive && !d.sessionMatchesTarget(target, live.Info().GetNodeId()) {
		live, hasLive = nil, false
	}
	saved, hasSaved := d.storeSessions().Get(sourceID)
	if hasSaved && !d.sessionMatchesTarget(target, cmp.Or(saved.Def.NodeID, d.config().NodeID)) {
		saved, hasSaved = nil, false
	}
	if !hasLive && !hasSaved {
		return nil, fmt.Errorf("unknown session %q", sourceID)
	}

	var info *protocol.SessionInfo
	if hasLive {
		info = live.Info()
	} else {
		info = d.synthesizeStoppedInfo(saved, d.agents())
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

	var baseReq *protocol.OpenSession
	if hasSaved && saved.Def.Request != nil {
		baseReq = saved.Def.Request
	}
	sameTarget := targetAgent == info.GetAgent() && targetProfile == info.GetProfile()
	nextReq := buildTransitionOpenRequest(baseReq, info, targetAgent, targetProfile, "", "", true, true)
	var branchEnv map[string]string
	if sameTarget {
		branchEnv = d.sessionRequestEnv(sourceID)
	}

	configured := recordLaunchAgents(saved, nextReq, d.agents())
	resolved, err := resolveOpenLaunch(nextReq, branchEnv, configured)
	if err != nil {
		return nil, fmt.Errorf("branch: %w", err)
	}
	if err := d.checkSessionLimit(""); err != nil {
		return nil, err
	}

	var savedSegments []transcriptSegment
	var savedSandbox string
	if hasSaved {
		savedSegments = saved.Conv.Segments
		savedSandbox = saved.Def.Sandbox
	}
	totalSegments := len(savedSegments) + 1
	targetSegIdx := len(savedSegments)
	if req.SegmentIndex != nil {
		targetSegIdx = int(req.GetSegmentIndex())
		if targetSegIdx < 0 || targetSegIdx >= totalSegments {
			return nil, &protocol.CodedError{
				Code:    protocol.CodeChanged,
				Message: fmt.Sprintf("branch: segment %d out of range (have %d)", targetSegIdx, totalSegments),
			}
		}
	}

	var actualConvID string
	if targetSegIdx < len(savedSegments) {
		actualConvID = savedSegments[targetSegIdx].ConversationID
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

	var (
		targetSeg           transcript.SequentialSegment
		scannedOMPLeaf      string
		scannedOMPLeafKnown bool
	)
	if targetSegIdx < len(savedSegments) {
		targetSeg, err = d.readSegmentSequential(ctx, info.GetProject(), savedSegments[targetSegIdx], savedSandbox, anchor)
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

	var (
		priorTurns []transcript.Turn
		priorGoal  transcript.GoalAtCutoff
		nextIdx    = 1
	)
	for segIdx := 0; segIdx < targetSegIdx; segIdx++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		seg := savedSegments[segIdx]
		segData, segErr := d.readSegmentSequential(ctx, info.GetProject(), seg, savedSandbox, nil)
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
	if targetSegIdx < len(savedSegments) {
		seg := savedSegments[targetSegIdx]
		targetMeta = transcript.TurnMeta{
			Segment: targetSegIdx,
			Agent:   seg.Agent,
			Profile: seg.Profile,
			Model:   cmp.Or(targetSeg.PriorModel, seg.Model),
		}
	} else {
		var initialModel string
		if hasSaved && saved.Def.Request != nil {
			initialModel = saved.Def.Request.GetModel()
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
	curLive, curHasLive := d.sessions.get(sourceID)
	if curHasLive && !d.sessionMatchesTarget(target, curLive.Info().GetNodeId()) {
		curLive, curHasLive = nil, false
	}
	curSaved, curHasSaved := d.storeSessions().Get(sourceID)
	if curHasSaved && !d.sessionMatchesTarget(target, cmp.Or(curSaved.Def.NodeID, d.config().NodeID)) {
		curSaved, curHasSaved = nil, false
	}
	if !curHasLive && !curHasSaved {
		return nil, &protocol.CodedError{
			Code:    protocol.CodeChanged,
			Message: "branch: source session was closed during scan",
		}
	}
	var curSegments []transcriptSegment
	if curHasSaved {
		curSegments = curSaved.Conv.Segments
	}
	if len(curSegments) != len(savedSegments) {
		return nil, &protocol.CodedError{
			Code:    protocol.CodeChanged,
			Message: "branch: source session switched segments during scan",
		}
	}
	if targetSegIdx < len(curSegments) {
		curSeg := curSegments[targetSegIdx]
		origSeg := savedSegments[targetSegIdx]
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
			curInfo = d.synthesizeStoppedInfo(curSaved, d.agents())
		}
		if curInfo.GetConversationId() != actualConvID || curInfo.GetAgent() != info.GetAgent() {
			return nil, &protocol.CodedError{
				Code:    protocol.CodeChanged,
				Message: fmt.Sprintf("branch: conversation changed during scan (expected %q, active %q)", actualConvID, curInfo.GetConversationId()),
			}
		}
		curIsOMPRPC := curInfo.GetAgentProtocol() == agentspec.ProtocolOMPRPC || recordIsOMPRPC(curSaved)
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

	newID := newSessionID()
	branchName := ""
	if origName := strings.TrimSpace(info.GetName()); origName != "" {
		branchName = origName + " (branch)"
	}
	d.seedSessionDraft(newID, draftPrompt)

	var branchExtraDirs []string
	if curHasSaved && len(curSaved.Place.ExtraDirs) > 0 &&
		(curSaved.Place.Project == "" || nextReq.GetProject() == "" || filepath.Clean(curSaved.Place.Project) == filepath.Clean(nextReq.GetProject())) {
		branchExtraDirs = slices.Clone(curSaved.Place.ExtraDirs)
	}
	seedDef, seedOutbox := buildTransitionLaunchDef(nextReq, resolved, d.config().NodeID, savedSandbox, slice.Prompt)
	seedRec := sessionstore.Record{
		ID:  newID,
		Def: seedDef,
		Meta: sessionstore.Meta{
			Name: branchName,
		},
		Place: sessionstore.Place{
			Project:   nextReq.GetProject(),
			ExtraDirs: branchExtraDirs,
		},
		Outbox: seedOutbox,
	}

	branchLease, err := d.storeSessions().AcquireLease(ctx, newID, sessionstore.LeaseStart)
	if err != nil {
		d.unseedSessionDraft(newID)
		return nil, err
	}
	defer branchLease.Release()

	if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
		_, err := tx.SeedRecord(branchLease, seedRec)
		return err
	}); err != nil {
		d.unseedSessionDraft(newID)
		return nil, fmt.Errorf("branch: save seed: %w", err)
	}
	if sameTarget {
		d.copySessionRequestEnv(sourceID, newID)
	}
	startCtx := switching(ctx)
	if savedSandbox != "" {
		startCtx = launchgate.WithOrigin(startCtx, launchgate.SandboxOrigin{Prior: savedSandbox, PriorSwitch: true})
	}

	nextSession, err := d.startSessionWithLease(startCtx, branchLease, nextReq, "", "", "")
	if err != nil {
		_ = d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
			return tx.DeleteSession(branchLease)
		})
		d.deleteSessionRequestEnv(newID)
		d.unseedSessionDraft(newID)
		return nil, fmt.Errorf("branch: start %s: %w", targetAgent, err)
	}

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
		env := d.savedTranscriptEnv(&sessionstore.Record{
			Def: sessionstore.Definition{
				Request:  &protocol.OpenSession{Agent: seg.Agent, Profile: seg.Profile, Project: segProject},
				Agent:    seg.Agent,
				Profile:  seg.Profile,
				Protocol: seg.AgentProtocol,
				Sandbox:  sandboxMode,
			},
			Place: sessionstore.Place{Project: segProject},
			Conv: sessionstore.Conversation{
				ConversationID: seg.ConversationID,
				TranscriptPath: seg.TranscriptPath,
				ACPSessionID:   seg.ACPSessionID,
			},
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
	saved *sessionstore.Record,
	hasSaved bool,
	anchor *transcript.BranchAnchor,
) (transcript.SequentialSegment, string, bool, error) {
	if err := ctx.Err(); err != nil {
		return transcript.SequentialSegment{}, "", false, err
	}
	isOMPRPC := info.GetAgentProtocol() == agentspec.ProtocolOMPRPC || recordIsOMPRPC(saved)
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
		path = saved.Conv.TranscriptPath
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

	lease, err := d.storeSessions().AcquireLease(ctx, sessionID, sessionstore.LeaseSwitch)
	if err != nil {
		return nil, err
	}
	defer lease.Release()

	live, hasLive := d.sessions.get(sessionID)
	saved, hasSaved := d.storeSessions().Get(sessionID)
	if !hasLive && !hasSaved {
		return nil, fmt.Errorf("unknown session %q", sessionID)
	}

	var info *protocol.SessionInfo
	if hasLive {
		info = live.Info()
	} else {
		info = d.synthesizeStoppedInfo(saved, d.agents())
	}
	if err := d.denyPeerSession(ctx, req.GetNodeId(), sessionID, info); err != nil {
		return nil, err
	}
	fromOMPRPC := info.GetAgentProtocol() == agentspec.ProtocolOMPRPC
	if fromOMPRPC && hasLive && info.GetState() == protocol.StateRunning {
		if why := busyForPromotion(live, info, false); why != "" {
			return nil, fmt.Errorf("switch agent: %w", &protocol.CodedError{Code: protocol.CodeBusy, Message: why})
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

	fromProject := info.GetProject()
	toProject, err := d.moveTarget(req.GetProject(), sessionID, live, info, saved)
	if err != nil {
		return nil, fmt.Errorf("move session: %w", err)
	}
	moving := toProject != ""

	var baseReq *protocol.OpenSession
	if hasSaved && saved.Def.Request != nil {
		baseReq = saved.Def.Request
	}
	keepModel := moving && targetModel == "" && targetEffort == ""
	nextReq := buildTransitionOpenRequest(baseReq, info, targetAgent, targetProfile, targetModel, targetEffort, keepModel, false)
	note := req.GetNote()
	if moving {
		nextReq.Project = toProject
		nextReq.Worktree = nil
		nextReq.Args = stripProjectFlags(targetAgent, nextReq.GetArgs())
		note = joinMoveNote(fromProject, toProject, note)
		if targetAgent == info.GetAgent() && targetProfile == info.GetProfile() {
			// The same agent goes on, with the environment it was opened
			// with, which the saved request leaves out.
			nextReq = d.withSessionRequestEnv(sessionID, nextReq)
		}
	}

	configured := recordLaunchAgents(saved, nextReq, d.agents())
	resolved, err := resolveOpenLaunch(nextReq, nextReq.GetEnv(), configured)
	if err != nil {
		return nil, fmt.Errorf("switch agent: %w", err)
	}

	cutOff := strings.TrimSpace(req.GetNote()) != ""
	if moving && hasLive {
		if err := d.checkLogged(ctx, live, cutOff); err != nil {
			return nil, fmt.Errorf("move session: %w", err)
		}
		info = live.Info()
	}
	fromAgent := info.GetAgent()
	fromProfile := info.GetProfile()
	fromModel := d.sessionCurrentModel(info, live, hasLive, saved)
	fromConvID := info.GetConversationId()
	fromTranscriptPath := ""
	if hasLive {
		fromTranscriptPath = live.TranscriptPath()
	}
	if fromTranscriptPath == "" && hasSaved {
		fromTranscriptPath = saved.Conv.TranscriptPath
	}
	if fromOMPRPC && hasSaved && saved.Conv.OMPTranscriptExpected {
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

	// An agent that moves and finds its conversation from the new folder
	// goes on with it: nothing is handed off.
	written := fromConvID != "" && fromTranscriptPath != "" && transcript.Verify(info, fromTranscriptPath) == nil
	resuming := moving && written && !info.GetHeadless() &&
		targetAgent == fromAgent && targetProfile == fromProfile &&
		resumesElsewhere(targetAgent, &resolved)

	var allTurns []transcript.Turn
	var curSegTurns int
	if !resuming {
		allTurns, curSegTurns, _ = d.sessionAllTurns(ctx, sessionID, info, live, hasLive, saved, hasSaved, fromOMPLeaf, fromOMPLeafKnown)
	}

	if moving && hasLive && tasked(live) && (resuming && info.GetLastMessage() == nil || !resuming && len(allTurns) == 0) {
		return nil, fmt.Errorf("move session: %w", errTaskUnfound)
	}

	budget := d.handoffBudgetTokens()
	if req.GetBudgetTokens() > 0 {
		budget = transcript.NormalizeHandoffBudget(int(req.GetBudgetTokens()))
	}
	hasMCP := d.supportsAgentMCP(targetAgent, targetProfile, configured)
	goalText := ""
	if g := info.GetGoal(); g.Active() {
		goalText = g.GetText()
	}

	var slice transcript.HandoffSlice
	switch {
	case resuming:
		slice.Prompt = strings.TrimSpace(req.GetNote())
	case moving && !written && len(allTurns) == 0 && strings.TrimSpace(req.GetNote()) == "":
		// Nothing was said yet, as far as mako knows, so there is nothing to tell.
	default:
		slice = transcript.BuildHandoff(transcript.HandoffRequest{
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
			ExtraNote:    note,
		})
	}

	var nextSegments []transcriptSegment
	var savedSandbox, savedACPID string
	if hasSaved {
		nextSegments = slices.Clone(saved.Conv.Segments)
		savedSandbox = saved.Def.Sandbox
		savedACPID = saved.Conv.ACPSessionID
	}
	if !resuming && fromAgent != "" && (fromConvID != "" || fromTranscriptPath != "" || curSegTurns > 0) {
		nextSegments = append(nextSegments, transcriptSegment{
			Agent:            fromAgent,
			AgentProtocol:    info.GetAgentProtocol(),
			Profile:          fromProfile,
			Model:            fromModel,
			Project:          info.GetProject(),
			Sandbox:          savedSandbox,
			SandboxKnown:     true,
			ConversationID:   fromConvID,
			TranscriptPath:   fromTranscriptPath,
			ACPSessionID:     savedACPID,
			OMPLeaf:          fromOMPLeaf,
			OMPLeafKnown:     fromOMPLeafKnown,
			SwitchedAt:       time.Now().UTC(),
			TurnCount:        curSegTurns,
			HandoffTokens:    slice.EstimatedTokens,
			HandoffBudget:    slice.BudgetTokens,
			HandoffToAgent:   targetAgent,
			HandoffToProfile: targetProfile,
			HandoffToModel:   targetModel,
			HandoffToProject: toProject,
		})
	}

	// Reserve or carry over a session slot before stopping any live session or
	// mutating the session record: active sessions retain their existing slot
	// across teardown, while inactive/exited sessions fail cleanly if MaxSessions
	// is already full.
	releaseSlot, err := d.reserveSessionSlot(sessionID)
	if err != nil {
		return nil, err
	}
	defer releaseSlot()

	if moving && hasLive { // which may have been told something meanwhile
		if err := unlogged(live, cutOff); err != nil {
			return nil, fmt.Errorf("move session: %w", err)
		}
	}

	if hasLive {
		endSwitchClose, err := d.stopLiveSessionForTransition(lease, live)
		if err != nil {
			return nil, err
		}
		defer endSwitchClose()
	}

	prevRec, hadPrev := d.storeSessions().Get(sessionID)
	switchDef, switchOutbox := buildTransitionLaunchDef(nextReq, resolved, cmp.Or(info.GetNodeId(), d.config().NodeID), savedSandbox, slice.Prompt)
	var seedIfMissing *sessionstore.Record
	if !hadPrev {
		seedIfMissing = &sessionstore.Record{
			ID:  sessionID,
			Def: switchDef,
			Meta: sessionstore.Meta{
				Name:      info.GetName(),
				AutoTitle: info.GetAutoTitle(),
				Title:     info.GetTitle(),
			},
			Place: sessionstore.Place{
				Project:  info.GetProject(),
				Worktree: proto.CloneOf(info.GetWorktree()),
			},
		}
	}

	nextConv := sessionstore.Conversation{Segments: nextSegments}
	startCtx := switching(ctx)
	if resuming {
		if hadPrev {
			nextConv = prevRec.Conv.Clone()
		}
		nextConv.ConversationID, nextConv.TranscriptPath = fromConvID, fromTranscriptPath
		switchOutbox.ForceFresh = false
		startCtx = ctx
	}

	var nextPlace, prevPlace *sessionstore.Place
	if moving {
		nextPlace = &sessionstore.Place{Project: toProject}
		if hadPrev {
			prevPlace = &prevRec.Place
		}
	}
	var switchedRec *sessionstore.Record
	if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
		var serr error
		switchedRec, serr = tx.CommitSwitch(lease, sessionstore.SwitchOpts{
			Def:           switchDef,
			Place:         nextPlace,
			Conv:          nextConv,
			Outbox:        switchOutbox,
			SeedIfMissing: seedIfMissing,
		})
		return serr
	}); err != nil {
		d.invalidatePriorSegments(sessionID)
		return nil, fmt.Errorf("switch agent: save session: %w", err)
	}
	d.invalidatePriorSegments(sessionID)

	var parentID, parentNodeID string
	if switchedRec != nil {
		parentID, parentNodeID = switchedRec.Def.ParentID, switchedRec.Def.ParentNodeID
	}
	prevReqEnv := d.sessionRequestEnv(sessionID)
	d.deleteSessionRequestEnv(sessionID)
	nextSession, err := d.startSessionWithLease(startCtx, lease, nextReq, parentID, parentNodeID, "")
	if err != nil {
		if len(prevReqEnv) > 0 && hadPrev {
			d.setSessionRequestEnv(sessionID, prevReqEnv)
		}
		// Forward-commit back to previous agent definition so the prior
		// conversation remains resumable without clobbering concurrent Meta/Checkpoint.
		_ = d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
			if !hadPrev {
				return tx.DeleteSession(lease)
			}
			_, err := tx.CommitSwitch(lease, sessionstore.SwitchOpts{
				Def:    prevRec.Def.Clone(),
				Place:  prevPlace,
				Conv:   prevRec.Conv.Clone(),
				Outbox: prevRec.Outbox,
			})
			return err
		})
		d.invalidatePriorSegments(sessionID)
		return nil, fmt.Errorf("switch agent: start %s: %w", targetAgent, err)
	}

	if moving && strings.TrimSpace(req.GetNote()) != "" {
		d.log.Info("move session: with a note to carry on", "session", sessionID, "resuming", resuming)
	}
	d.deliverHandoffPrompt(nextSession, resolved, slice.Prompt)

	summary, omittedCount := buildHandoffSummary(
		fromAgent, fromProfile, fromModel,
		targetAgent, targetProfile, targetModel,
		slice, hasMCP,
	)
	if moving {
		d.heads.invalidate(fromProject, toProject)
	}
	d.log.Info("session agent switched",
		"id", sessionID,
		"project", nextReq.GetProject(),
		"from", fromAgent,
		"to", targetAgent,
		"resumed", resuming,
		"turns", slice.TotalTurns,
		"omitted", omittedCount,
		"handoff_tokens", slice.EstimatedTokens,
	)
	if resuming {
		summary = nil
	}
	return &protocol.SwitchSessionAgentResult{
		Session: d.withHead(nextSession.Info()),
		Handoff: summary,
	}, nil
}

// moveTarget is the folder a switch asking for project moves the session to,
// or "" when it stays where it is. It fails before anything is stopped for
// a session that cannot leave now, and for a folder that is not there.
func (d *Daemon) moveTarget(project, sessionID string, live *session.Session, info *protocol.SessionInfo, saved *sessionstore.Record) (string, error) {
	project = strings.TrimSpace(project)
	if project == "" || cleanPath(project) == cleanPath(info.GetProject()) {
		return "", nil
	}
	if !filepath.IsAbs(project) {
		return "", fmt.Errorf("%q is not an absolute path", project)
	}
	if st, err := os.Stat(project); err != nil {
		return "", err
	} else if !st.IsDir() {
		return "", fmt.Errorf("%q is not a folder", project)
	}
	if (saved != nil && saved.Def.Sandbox != "") || d.sandboxed(sessionID) {
		return "", &protocol.CodedError{
			Code:    protocol.CodeUnsupported,
			Message: "a sandboxed session stays in its folder",
		}
	}
	if why := busyForPromotion(live, info, d.childAtWork(sessionID)); why != "" {
		return "", &protocol.CodedError{Code: protocol.CodeBusy, Message: why}
	}
	if live != nil && d.prompting.has(live) {
		return "", &protocol.CodedError{Code: protocol.CodeBusy, Message: "its first prompt is yet to be typed"}
	}
	return filepath.Clean(project), nil
}

// checkLogged reads the log of s's conversation, and is why s may not be
// stopped now to go on from that elsewhere: see unlogged.
func (d *Daemon) checkLogged(ctx context.Context, s *session.Session, cutOff bool) error {
	d.findConversation(ctx, s)
	return unlogged(s, cutOff)
}

// unlogged is an error if the agent of s was told something that its log
// lacks: started again from that, it would know nothing of it. What it rested
// without writing down is no reason, unless its turn was, or is to be, cut off
// for the move: then that may be why.
func unlogged(s *session.Session, cutOff bool) error {
	lacks, lost := s.Unlogged()
	switch {
	case !lacks || lost && !cutOff:
		return nil
	case lost:
		return errTaskUnfound
	}
	return &protocol.CodedError{Code: protocol.CodeBusy, Message: "the agent has yet to write down what it was told"}
}

// errTaskUnfound refuses a move that would start the agent with nothing of
// what it was told.
var errTaskUnfound = errors.New("the agent's conversation is not found, so it would lose what you told it")

// tasked reports whether the agent of s was told something. Of one mako
// follows no turns of, that is whether anything was typed to it.
func tasked(s *session.Session) bool {
	if s.Prompted() {
		return true
	}
	return agentreg.Caps(s.Agent())&protocol.CapHooks == 0 && !s.LastInput().IsZero()
}

// resumesElsewhere reports whether the agent launch starts can go on with a
// conversation it began in another folder. Claude Code finds one by its ID
// in any project's folder, and goes on writing the log it is in; pi, omp
// and opencode look only among the current folder's.
func resumesElsewhere(agentName string, launch *agentspec.Launch) bool {
	switch agentName {
	case "claude", "codex", "agy":
	default:
		return false
	}
	if launch.IsACP() || len(launch.Command) == 0 {
		return false
	}
	entry, ok := agentreg.Native(agentName, launch.Command[0])
	if !ok {
		return false
	}
	_, launches := entry.Driver.(agent.Launcher)
	_, logs := entry.Driver.(agent.Logs)
	return launches && logs
}

// joinMoveNote tells the agent that its session moved, before the user's
// own note, if any.
func joinMoveNote(from, to, note string) string {
	moved := fmt.Sprintf("The user moved this session from %s to %s, which is now the working directory. Nothing in %s was moved or changed. Work in %s from now on.", from, to, from, to)
	if note = strings.TrimSpace(note); note != "" {
		return moved + "\n\n" + note
	}
	return moved + " Acknowledge the move in one sentence and wait for the user's next instruction."
}

// stopLiveSessionForTransition quiesces and closes an active session in place
// under lease during an agent switch or worktree promotion.
func (d *Daemon) stopLiveSessionForTransition(lease *sessionstore.Lease, live *session.Session) (func(), error) {
	sessionID := lease.SessionID()
	if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
		return tx.MarkStopping(lease, false)
	}); err != nil {
		return nil, err
	}
	var liveStartedAt int64
	if ts := live.Info().GetStartedAt(); ts != nil && ts.IsValid() {
		liveStartedAt = ts.AsTime().UnixNano()
	}
	endSwitchClose := d.beginSwitchClose(sessionID, liveStartedAt)
	d.approvals.cancelSession(sessionID)
	d.endSessionSecrets(sessionID)
	if d.agentUI != nil {
		d.agentUI.CloseSession(sessionID)
	}
	d.sessions.remove(sessionID)
	_ = live.Close()
	d.waitSessionCleanup(live)
	d.live.forget(sessionID)
	d.mods.forget(sessionID)
	if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
		return tx.EndRun(sessionID, nil, lease, sessionstore.EndRunOpts{})
	}); err != nil {
		endSwitchClose()
		return nil, err
	}
	return endSwitchClose, nil
}

func (d *Daemon) sessionCurrentModel(info *protocol.SessionInfo, live *session.Session, hasLive bool, saved *sessionstore.Record) string {
	if hasLive {
		if u := live.Reported(); u != nil && u.GetModel() != "" {
			return u.GetModel()
		}
		if u, err := d.usageForSession(live); err == nil && u != nil && u.GetModel() != "" {
			return u.GetModel()
		}
	}
	if saved != nil && saved.Def.Request != nil && saved.Def.Request.GetModel() != "" {
		return saved.Def.Request.GetModel()
	}
	return ""
}

func (d *Daemon) sessionAllTurns(
	ctx context.Context,
	sessionID string,
	info *protocol.SessionInfo,
	live *session.Session,
	hasLive bool,
	saved *sessionstore.Record,
	hasSaved bool,
	ompLeaf string,
	ompLeafKnown bool,
) (all []transcript.Turn, currentSegTurns int, truncated bool) {
	nextIdx := 1
	var segs []transcriptSegment
	var sbMode string
	if hasSaved && saved != nil {
		segs = saved.Conv.Segments
		sbMode = saved.Def.Sandbox
	}
	for segIdx, seg := range segs {
		msgs, trunc := d.readSegmentMessages(ctx, info.GetProject(), seg, sbMode)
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
		Segment: len(segs),
		Agent:   info.GetAgent(),
		Profile: info.GetProfile(),
		Model:   d.sessionCurrentModel(info, live, hasLive, saved),
	}, nextIdx)
	all = append(all, curTurns...)
	return all, len(curTurns), truncated
}

func (d *Daemon) deliverCodexOrInitialPrompt(s *session.Session, b *codexbridge.Bridge, prompt string) {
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
		if !triedBridge && d.codexBridge(s.ID()) == b && b.ThreadID() != "" {
			triedBridge = true
			if d.promptCodex(s, b, prompt) {
				return
			}
		}
		if d.initialPromptReady(s, time.Now()) {
			if !triedBridge && d.codexBridge(s.ID()) == b && d.promptCodex(s, b, prompt) {
				return
			}
			d.typePrompt(s, prompt)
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

// promptCodex gives s's Codex prompt through b, and logs whether a turn began
// with it. It reports false if Codex did not get it, so that it may be typed.
func (d *Daemon) promptCodex(s *session.Session, b *codexbridge.Bridge, prompt string) bool {
	began, st, err := b.DeliverPrompt(d.ctx, prompt)
	switch {
	case began:
		d.log.Info("first prompt: given to codex, a turn began with it", "session", s.ID())
	case st != DeliveryAccepted && st != DeliveryUncertain:
		d.log.Warn("first prompt: codex did not take it", "session", s.ID(), "err", err)
		return false
	default:
		d.log.Warn("first prompt: sent to codex, but no turn began with it", "session", s.ID(), "err", err)
	}
	return true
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
		env := d.savedTranscriptEnv(&sessionstore.Record{
			Def: sessionstore.Definition{
				Request:  &protocol.OpenSession{Agent: seg.Agent, Profile: seg.Profile, Project: segProject},
				Agent:    seg.Agent,
				Profile:  seg.Profile,
				Protocol: seg.AgentProtocol,
				Sandbox:  sandboxMode,
			},
			Place: sessionstore.Place{Project: segProject},
			Conv: sessionstore.Conversation{
				ConversationID: seg.ConversationID,
				TranscriptPath: seg.TranscriptPath,
				ACPSessionID:   seg.ACPSessionID,
			},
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
	saved *sessionstore.Record,
	hasSaved bool,
	ompLeaf string,
	ompLeafKnown bool,
) ([]*protocol.ChatMessage, bool) {
	isOMPRPC := info.GetAgentProtocol() == agentspec.ProtocolOMPRPC || recordIsOMPRPC(saved)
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
	if path == "" && hasSaved && saved != nil {
		path = saved.Conv.TranscriptPath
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

func priorSegmentsKeyFor(saved *sessionstore.Record) priorSegmentsKey {
	last := saved.Conv.Segments[len(saved.Conv.Segments)-1]
	return priorSegmentsKey{
		count:            len(saved.Conv.Segments),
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
		project:          saved.Place.Project,
		sandbox:          saved.Def.Sandbox,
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
	saved, ok := d.savedRecord(sessionID)
	if !ok || len(saved.Conv.Segments) == 0 {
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

	project := saved.Place.Project
	var prefix []*protocol.ChatMessage
	prefixTruncated := false
	for i, seg := range saved.Conv.Segments {
		segMsgs, trunc := d.readSegmentMessages(ctx, project, seg, saved.Def.Sandbox)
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
	if seg.HandoffToProject != "" && from == to {
		parts = append(parts, "Moved to "+seg.HandoffToProject)
	} else {
		parts = append(parts, fmt.Sprintf("Switched from %s to %s", cmp.Or(from, "agent"), cmp.Or(to, "agent")))
	}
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
		Project        string `json:"project,omitempty"`
	}{
		Segment:        idx,
		ConversationID: seg.ConversationID,
		Truncated:      truncated,
		Turns:          seg.TurnCount,
		Tokens:         seg.HandoffTokens,
		Project:        seg.HandoffToProject,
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
