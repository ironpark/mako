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
	return serveWithDirect(d, ctx, stream, env, protocol.TypeBranchSessionResult, func(r *protocol.BranchSessionFromTurn) (*protocol.BranchSessionResult, error) {
		return d.branchSessionFromTurn(ctx, r)
	})
}

func (d *Daemon) branchSessionFromTurn(ctx context.Context, req *protocol.BranchSessionFromTurn) (*protocol.BranchSessionResult, error) {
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

	// Build and validate the new session's OpenSession request before scanning.
	var baseReq *protocol.OpenSession
	if hasSaved && saved.Request != nil {
		baseReq = proto.CloneOf(saved.Request)
	} else {
		baseReq = &protocol.OpenSession{
			Agent:   info.GetAgent(),
			Profile: info.GetProfile(),
			Project: info.GetProject(),
			Cols:    info.GetCols(),
			Rows:    info.GetRows(),
		}
	}
	nextReq := proto.CloneOf(baseReq)
	nextReq.NodeId = ""
	nextReq.Agent = targetAgent
	nextReq.Profile = targetProfile
	nextReq.Prompt = ""
	nextReq.ParentSessionId = ""
	nextReq.Name = ""
	if targetAgent != info.GetAgent() {
		nextReq.OmpAcp = false
		nextReq.Model = ""
		nextReq.Effort = ""
	}
	if targetAgent != info.GetAgent() || targetProfile != info.GetProfile() {
		nextReq.Args = nil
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

	outgoing := saved
	outgoing.Info = info
	configured := outgoing.launchAgents(nextReq, d.agents())
	resolved, err := resolveOpenLaunch(nextReq, nextReq.GetEnv(), configured)
	if err != nil {
		return nil, fmt.Errorf("branch: %w", err)
	}
	nextOMPRPC := resolved.Protocol == agentspec.ProtocolOMPRPC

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

	// Verify expected_conversation_id against the target segment.
	var actualConvID string
	if targetSegIdx < len(saved.Segments) {
		actualConvID = saved.Segments[targetSegIdx].ConversationID
	} else {
		actualConvID = info.GetConversationId()
	}
	expectedConvID := strings.TrimSpace(req.GetExpectedConversationId())
	if expectedConvID != "" && actualConvID != expectedConvID {
		return nil, &protocol.CodedError{
			Code:    protocol.CodeChanged,
			Message: fmt.Sprintf("branch: conversation changed (expected %q, active %q)", expectedConvID, actualConvID),
		}
	}

	// Read target segment sequentially from byte 0 (NEVER head+tail elided).
	var targetSeg transcript.SequentialSegment
	if targetSegIdx < len(saved.Segments) {
		targetSeg, err = d.readSegmentSequential(ctx, info.GetProject(), saved.Segments[targetSegIdx], saved.Sandbox)
	} else {
		targetSeg, err = d.readCurrentSequential(ctx, sourceID, info, live, hasLive, saved, hasSaved)
	}
	if err != nil {
		return nil, fmt.Errorf("branch: read source transcript: %w", err)
	}

	var userMsgIndices []int
	for i, m := range targetSeg.Messages {
		if m != nil && m.GetRole() == "user" {
			userMsgIndices = append(userMsgIndices, i)
		}
	}

	matchesAnchor := func(m *protocol.ChatMessage) bool {
		if m == nil || m.GetRole() != "user" {
			return false
		}
		if wantMsgID != "" && m.GetId() != wantMsgID {
			return false
		}
		if wantSHA != "" && protocol.PromptSHA256(m.GetText()) != wantSHA {
			return false
		}
		return true
	}

	var resolvedTurn int
	if req.SegmentUserTurn != nil {
		turnIdx := int(req.GetSegmentUserTurn())
		if turnIdx < 0 || turnIdx >= len(userMsgIndices) {
			return nil, &protocol.CodedError{
				Code:    protocol.CodeChanged,
				Message: fmt.Sprintf("branch: user turn %d not found in segment %d", turnIdx, targetSegIdx),
			}
		}
		if !matchesAnchor(targetSeg.Messages[userMsgIndices[turnIdx]]) {
			return nil, &protocol.CodedError{
				Code:    protocol.CodeChanged,
				Message: "branch: target turn anchor does not match current transcript",
			}
		}
		resolvedTurn = turnIdx
	} else {
		var matched []int
		for u, msgIdx := range userMsgIndices {
			if matchesAnchor(targetSeg.Messages[msgIdx]) {
				matched = append(matched, u)
			}
		}
		if len(matched) == 0 {
			return nil, &protocol.CodedError{
				Code:    protocol.CodeChanged,
				Message: "branch: target turn anchor not found in transcript",
			}
		}
		if len(matched) > 1 {
			return nil, &protocol.CodedError{
				Code:    protocol.CodeChanged,
				Message: fmt.Sprintf("branch: target turn anchor is ambiguous (%d matching turns); load full history to disambiguate", len(matched)),
			}
		}
		resolvedTurn = matched[0]
	}

	// Re-verify live conversation ID did not switch concurrently while scanning.
	if hasLive && targetSegIdx == len(saved.Segments) && expectedConvID != "" {
		if curID := live.Info().GetConversationId(); curID != expectedConvID {
			return nil, &protocol.CodedError{
				Code:    protocol.CodeChanged,
				Message: fmt.Sprintf("branch: conversation changed during scan (expected %q, active %q)", expectedConvID, curID),
			}
		}
	}

	selectedMsg := targetSeg.Messages[userMsgIndices[resolvedTurn]]
	draftPrompt := selectedMsg.GetText()

	// Collect ONLY turns strictly before (targetSegIdx, resolvedTurn):
	// prior segments 0..targetSegIdx-1 in full + messages[:userMsgIndices[resolvedTurn]].
	// Zero bytes from turn >= T may enter the handoff slice, and goal state is
	// folded strictly over 0..T-1 (never live SessionInfo.Goal).
	var (
		priorTurns []transcript.Turn
		priorGoal  transcript.GoalAtCutoff
		nextIdx    = 1
	)
	for segIdx := 0; segIdx < targetSegIdx; segIdx++ {
		seg := saved.Segments[segIdx]
		segData, segErr := d.readSegmentSequential(ctx, info.GetProject(), seg, saved.Sandbox)
		if segErr != nil {
			return nil, fmt.Errorf("branch: read prior segment %d: %w", segIdx, segErr)
		}
		segTurns := transcript.GroupTurns(segData.Messages, transcript.TurnMeta{
			Segment: segIdx,
			Agent:   seg.Agent,
			Profile: seg.Profile,
			Model:   seg.Model,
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
			Model:   seg.Model,
		}
	} else {
		targetMeta = transcript.TurnMeta{
			Segment: targetSegIdx,
			Agent:   info.GetAgent(),
			Profile: info.GetProfile(),
			Model:   d.sessionCurrentModel(info, live, hasLive, saved),
		}
	}

	preMsgs := targetSeg.Messages[:userMsgIndices[resolvedTurn]]
	if len(preMsgs) > 0 {
		preTurns := transcript.GroupTurns(preMsgs, targetMeta, nextIdx)
		priorTurns = append(priorTurns, preTurns...)
	}

	goalText := ""
	if len(priorTurns) > 0 {
		if resolvedTurn < len(targetSeg.GoalBeforeUser) && targetSeg.GoalBeforeUser[resolvedTurn].HasEvent {
			goalText = targetSeg.GoalBeforeUser[resolvedTurn].ActiveText
		} else if priorGoal.HasEvent {
			goalText = priorGoal.ActiveText
		}
	}

	budget := d.handoffBudgetTokens()
	hasMCP := d.supportsAgentMCP(targetAgent, targetProfile, configured)
	var slice transcript.HandoffSlice
	if len(priorTurns) > 0 {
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
			HasMakoMCP:   hasMCP,
		})
	} else {
		slice = transcript.HandoffSlice{BudgetTokens: budget}
	}

	// Start a brand-new session inheriting saved.Sandbox without touching the
	// source session's process, state, or transcript.
	newID := newSessionID()
	if saved.Sandbox != "" {
		d.sessionMu.Lock()
		if d.sandboxSeeds == nil {
			d.sandboxSeeds = map[string]string{}
		}
		d.sandboxSeeds[newID] = saved.Sandbox
		d.sessionMu.Unlock()
	}
	nextSession, err := d.startSessionAs(ctx, newID, nextReq, "")
	if err != nil {
		d.sessionMu.Lock()
		delete(d.sandboxSeeds, newID)
		d.sessionMu.Unlock()
		return nil, fmt.Errorf("branch: start %s: %w", targetAgent, err)
	}
	if origName := strings.TrimSpace(info.GetName()); origName != "" {
		_, _ = d.renameSession(nextSession.ID(), origName+" (branch)")
	}

	// Pre-populate the new session's shared composer draft with turn T's prompt
	// text (never auto-submitted).
	d.seedSessionDraft(nextSession.ID(), draftPrompt)

	// Deliver prior-turn handoff context (if any) into the new session.
	if slice.Prompt != "" {
		switch {
		case nextOMPRPC:
			if !d.deliverSessionNotice(d.ctx, nextSession, slice.Prompt) {
				d.log.Warn("branch handoff prompt: omp rpc delivery failed", "session", nextSession.ID())
			}
		case d.acpBridge(nextSession.ID()) != nil:
			if err := d.acpBridge(nextSession.ID()).sendPrompt(d.ctx, slice.Prompt); err != nil {
				d.log.Warn("branch handoff prompt: acp send failed", "session", nextSession.ID(), "err", err)
			}
		case d.codexBridge(nextSession.ID()) != nil:
			b := d.codexBridge(nextSession.ID())
			if b.threadID() == "" {
				go d.deliverCodexOrInitialPrompt(nextSession, b, slice.Prompt)
			} else if st, _ := d.deliverViaCodexBridgeStatus(d.ctx, nextSession.ID(), slice.Prompt); st != DeliveryAccepted && st != DeliveryUncertain {
				go d.deliverCodexOrInitialPrompt(nextSession, b, slice.Prompt)
			}
		default:
			go d.deliverInitialPrompt(nextSession, slice.Prompt)
		}
	}

	omittedCount := 0
	if slice.OmittedFrom > 0 && slice.OmittedTo >= slice.OmittedFrom {
		omittedCount = slice.OmittedTo - slice.OmittedFrom + 1
	}
	summary := &protocol.HandoffSummary{
		FromAgent:       targetMeta.Agent,
		FromProfile:     targetMeta.Profile,
		FromModel:       targetMeta.Model,
		ToAgent:         targetAgent,
		ToProfile:       targetProfile,
		ToModel:         nextReq.GetModel(),
		TotalTurns:      int32(slice.TotalTurns),
		IncludedTurns:   int32(len(slice.IncludedTurns)),
		OmittedTurns:    int32(omittedCount),
		EstimatedTokens: int32(slice.EstimatedTokens),
		BudgetTokens:    int32(slice.BudgetTokens),
		McpPointers:     hasMCP && omittedCount > 0,
	}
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

func (d *Daemon) readSegmentSequential(ctx context.Context, project string, seg transcriptSegment, sandboxMode string) (transcript.SequentialSegment, error) {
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
		return transcript.SequentialSegment{}, nil
	}
	readPath := func(path string) (transcript.SequentialSegment, error) {
		if isOMPRPC {
			msgs, err := transcript.ReadFullOMPBranchSequential(segInfo, path, seg.OMPLeaf)
			return transcript.SequentialSegment{Messages: msgs}, err
		}
		return transcript.ReadFullSequential(segInfo, path)
	}
	if seg.TranscriptPath != "" {
		if out, err := readPath(seg.TranscriptPath); err == nil {
			return out, nil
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
) (transcript.SequentialSegment, error) {
	isOMPRPC := info.GetAgentProtocol() == agentspec.ProtocolOMPRPC || (hasSaved && saved.isOMPRPC())
	var (
		ompLeaf      string
		ompLeafKnown bool
	)
	if isOMPRPC && hasLive && info.GetState() == protocol.StateRunning {
		if leaf, ok, err := d.liveOMPRPCLeaf(ctx, cmp.Or(sessionID, info.GetId())); err == nil && ok {
			ompLeaf, ompLeafKnown = leaf, true
		}
	}
	if isOMPRPC && ompLeafKnown && ompLeaf == "" {
		return transcript.SequentialSegment{}, nil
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
		return transcript.SequentialSegment{}, errors.New("source session transcript not found")
	}
	if isOMPRPC {
		msgs, err := transcript.ReadFullOMPBranchSequential(info, path, ompLeaf)
		return transcript.SequentialSegment{Messages: msgs}, err
	}
	return transcript.ReadFullSequential(info, path)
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

	d.sessionMu.Lock()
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
		baseReq = proto.CloneOf(saved.Request)
	} else {
		baseReq = &protocol.OpenSession{
			Project: info.GetProject(),
			Cols:    info.GetCols(),
			Rows:    info.GetRows(),
		}
	}
	nextReq := proto.CloneOf(baseReq)
	nextReq.NodeId = ""
	nextReq.Agent = targetAgent
	nextReq.Profile = targetProfile
	nextReq.Model = targetModel
	nextReq.Effort = targetEffort
	nextReq.Prompt = ""
	nextReq.ParentSessionId = ""
	nextReq.Name = ""
	if targetAgent != info.GetAgent() {
		nextReq.OmpAcp = false
	}
	// Drop outgoing agent-specific launch flags when switching agents so
	// incompatible flags (e.g. Claude flags passed to Codex) are never carried.
	if targetAgent != info.GetAgent() || targetProfile != info.GetProfile() {
		nextReq.Args = nil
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

	outgoing := saved
	outgoing.Info = info
	configured := outgoing.launchAgents(nextReq, d.agents())
	resolved, err := resolveOpenLaunch(nextReq, nextReq.GetEnv(), configured)
	if err != nil {
		return nil, fmt.Errorf("switch agent: %w", err)
	}
	nextOMPRPC := resolved.Protocol == agentspec.ProtocolOMPRPC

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

	// Update d.saved[sessionID] with cleared native conversation bindings and
	// the archived segment before starting the replacement agent. Keep a copy
	// of prevSaved so we can roll back if launching the new agent fails.
	d.sessionMu.Lock()
	prevSaved, hadPrev := d.saved[sessionID]
	parentID := prevSaved.ParentID
	parentNodeID := prevSaved.ParentNodeID
	switchedSaved := prevSaved
	if switchedSaved.Info == nil {
		switchedSaved.Info = proto.CloneOf(info)
	} else {
		switchedSaved.Info = proto.CloneOf(switchedSaved.Info)
	}
	switchedSaved.Info.Agent = targetAgent
	switchedSaved.Info.Profile = targetProfile
	switchedSaved.Info.ConversationId = ""
	switchedSaved.Info.Command = nil
	switchedSaved.Info.Headless = resolved.IsACP() || nextOMPRPC
	switchedSaved.Info.AgentProtocol = ""
	var targetCaps uint32
	switch {
	case nextOMPRPC:
		switchedSaved.Info.AgentProtocol = agentspec.ProtocolOMPRPC
		targetCaps = agentreg.Caps(targetAgent) | ompRPCCaps
		switchedSaved.PendingHandoff = slice.Prompt
	case resolved.IsACP():
		switchedSaved.Info.AgentProtocol = agentspec.ProtocolACP
		targetCaps = acp.Caps
		if fromOMPRPC {
			switchedSaved.PendingHandoff = ""
		}
	default:
		targetCaps = agentreg.Caps(targetAgent)
		if fromOMPRPC {
			switchedSaved.PendingHandoff = ""
		}
	}
	switchedSaved.Info.Caps = targetCaps &^ session.DynamicSessionCapMask
	switchedSaved.ExternalRemote = appserver.SplitRemoteLaunch(resolved.Command).ExternalRemote ||
		(nextReq != nil && appserver.HasExternalRemoteFlag(nextReq.GetArgs()))
	switchedSaved.Info.State = protocol.StateStopped
	switchedSaved.Info.Status = ""
	switchedSaved.Info.Approval = nil
	switchedSaved.Info.Dialog = nil
	switchedSaved.Info.AuthError = nil
	switchedSaved.Request = proto.CloneOf(nextReq)
	switchedSaved.TranscriptPath = ""
	switchedSaved.ACPSessionID = ""
	switchedSaved.OMPTranscriptExpected = false
	if targetAgent == "omp" {
		switchedSaved.ForceFresh = true
	}
	switchedSaved.Segments = nextSegments
	if d.saved == nil {
		d.saved = map[string]savedSession{}
	}
	d.saved[sessionID] = switchedSaved
	if err := d.saveSessionsLocked(); err != nil {
		d.restoreSavedSessionLocked(sessionID, prevSaved, hadPrev)
		d.sessionMu.Unlock()
		d.invalidatePriorSegments(sessionID)
		return nil, fmt.Errorf("switch agent: save session: %w", err)
	}
	d.sessionMu.Unlock()
	d.invalidatePriorSegments(sessionID)

	nextSession, err := d.startSessionWithParent(switching(ctx), sessionID, nextReq, parentID, parentNodeID)
	if err != nil {
		// Restore previous saved metadata on launch failure so the prior
		// conversation remains resumable.
		d.rollbackSavedSession(sessionID, prevSaved, hadPrev)
		return nil, fmt.Errorf("switch agent: start %s: %w", targetAgent, err)
	}

	if slice.Prompt != "" && !nextOMPRPC {
		if b := d.acpBridge(sessionID); b != nil {
			if err := b.sendPrompt(d.ctx, slice.Prompt); err != nil {
				d.log.Warn("handoff prompt: acp send failed", "session", sessionID, "err", err)
			}
		} else if b := d.codexBridge(sessionID); b != nil {
			if b.threadID() == "" {
				go d.deliverCodexOrInitialPrompt(nextSession, b, slice.Prompt)
			} else if st, _ := d.deliverViaCodexBridgeStatus(d.ctx, sessionID, slice.Prompt); st != DeliveryAccepted && st != DeliveryUncertain {
				go d.deliverCodexOrInitialPrompt(nextSession, b, slice.Prompt)
			}
		} else {
			go d.deliverInitialPrompt(nextSession, slice.Prompt)
		}
	}

	omittedCount := 0
	if slice.OmittedFrom > 0 && slice.OmittedTo >= slice.OmittedFrom {
		omittedCount = slice.OmittedTo - slice.OmittedFrom + 1
	}
	summary := &protocol.HandoffSummary{
		FromAgent:       fromAgent,
		FromProfile:     fromProfile,
		FromModel:       fromModel,
		ToAgent:         targetAgent,
		ToProfile:       targetProfile,
		ToModel:         targetModel,
		TotalTurns:      int32(slice.TotalTurns),
		IncludedTurns:   int32(len(slice.IncludedTurns)),
		OmittedTurns:    int32(omittedCount),
		EstimatedTokens: int32(slice.EstimatedTokens),
		BudgetTokens:    int32(slice.BudgetTokens),
		McpPointers:     hasMCP && omittedCount > 0,
	}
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
	d.sessionMu.Lock()
	if entry, ok := d.saved[sessionID]; ok && entry.RunID != "" {
		entry.Intent = "stopping"
		if err := d.storeSessionLocked(sessionID, entry); err != nil {
			d.sessionMu.Unlock()
			return nil, err
		}
	}
	d.sessionMu.Unlock()
	var liveStartedAt int64
	if ts := live.Info().GetStartedAt(); ts != nil && ts.IsValid() {
		liveStartedAt = ts.AsTime().UnixNano()
	}
	endSwitchClose := d.beginSwitchClose(sessionID, liveStartedAt)
	d.approvals.cancelSession(sessionID)
	d.endSessionSecrets(sessionID)
	d.sessionMu.Lock()
	d.sessions.remove(sessionID)
	d.sessionMu.Unlock()
	_ = live.Close()
	d.waitSessionCleanup(live)
	d.live.forget(sessionID)
	d.sideForks.forget(sessionID)
	if err := d.finishStopping(sessionID); err != nil {
		endSwitchClose()
		return nil, err
	}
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
		prefix = append(prefix, handoffDividerMessage(i, seg))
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

func handoffDividerMessage(idx int, seg transcriptSegment) *protocol.ChatMessage {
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
		Turns  int `json:"turns"`
		Tokens int `json:"tokens"`
	}{
		Turns:  seg.TurnCount,
		Tokens: seg.HandoffTokens,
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
