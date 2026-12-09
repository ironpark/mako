package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/agent/transcript"
	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/sys/homefs"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

func (d *Daemon) handlePromoteToWorktree(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serveWithDirect(d, ctx, stream, env, protocol.TypePromoteToWorktreeResult, func(r *protocol.PromoteToWorktree) (*protocol.PromoteToWorktreeResult, error) {
		return d.promoteSessionToWorktree(ctx, r)
	})
}

// busyForPromotion reports why a live session cannot be promoted right now, or
// "" if it is quiescent enough to stop and re-root. Unlike restless (used for
// sleepSession), attached viewers and non-resumable/shell sessions are allowed;
// plain shells running a foreground command are refused on Unix where
// TIOCGPGRP reports foreground process group state.
func busyForPromotion(s *session.Session, info *protocol.SessionInfo, childAtWork bool) string {
	if s == nil || info == nil || info.GetState() != protocol.StateRunning {
		return ""
	}
	switch {
	case protocol.AtWork(info.GetStatus()) || info.GetBusy():
		return "session is currently busy"
	case info.GetAgent() == agentspec.ShellName && runtime.GOOS != "windows" && !info.GetIdle():
		return "shell session has an active foreground command"
	case info.GetApproval() != nil || info.GetDialog() != nil || info.GetStatus() == protocol.AgentWaiting:
		return "session is waiting on user approval or input"
	case slices.ContainsFunc(info.GetTasks(), (*protocol.BackgroundTask).GetRunning):
		return "session has a running background task"
	case s.SubagentsWorking():
		return "session has a working subagent"
	case childAtWork:
		return "a child session is currently at work"
	}
	return ""
}

// promoteSessionToWorktree moves an existing session from a repository's main
// checkout into a freshly created git worktree in place, preserving sessionID,
// conversation continuity (native resume for codex/agy, budgeted handoff for
// cwd-keyed/ACP drivers, fresh shell for shell), and crash safety.
func (d *Daemon) promoteSessionToWorktree(ctx context.Context, req *protocol.PromoteToWorktree) (*protocol.PromoteToWorktreeResult, error) {
	sessionID := strings.TrimSpace(req.GetSessionId())
	if sessionID == "" {
		return nil, errors.New("promote to worktree: missing session_id")
	}

	release, ok := d.switchGuard.acquire(sessionID)
	if !ok {
		return nil, errors.New("a session transition is already in progress for this session")
	}
	defer release()

	// A start under way is the session's one word on what it runs, and
	// where: the promotion is of the session that start leaves.
	if err := d.lockAfterStart(ctx, sessionID); err != nil {
		return nil, err
	}
	live, hasLive := d.sessions.get(sessionID)
	saved, hasSaved := d.saved[sessionID]
	childAtWork := d.childAtWorkLocked(sessionID)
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

	// Refuse direct SSH sessions.
	directSSH := d.isDirectSSH(req.GetNodeId()) ||
		d.isDirectSSH(info.GetNodeId()) ||
		(config.IsSSHNodeID(info.GetNodeId()) && !d.local(info.GetNodeId()))
	if directSSH {
		return nil, &protocol.CodedError{
			Code:    protocol.CodeUnsupported,
			Message: "mid-session worktree promotion is not supported for direct-SSH sessions",
		}
	}

	// Refuse sandboxed sessions AND any checkout tainted by an active or
	// previously closed sandboxed session BEFORE invoking any git subprocesses.
	oldProject := strings.TrimSpace(info.GetProject())
	_, mainRepo := gitops.WorkTree(oldProject)
	if saved.Sandbox != "" || d.sandboxed(sessionID) ||
		d.worktreeSandboxed(oldProject) ||
		(mainRepo != "" && d.worktreeSandboxed(mainRepo)) ||
		d.folderSandbox(oldProject) != "" {
		return nil, &protocol.CodedError{
			Code:    protocol.CodeUnsupported,
			Message: "mid-session worktree promotion is not supported for sandboxed or sandbox-tainted checkouts",
		}
	}

	// Refuse busy sessions before stopping anything.
	if hasLive {
		if why := busyForPromotion(live, info, childAtWork); why != "" {
			return nil, fmt.Errorf("promote to worktree: %s", why)
		}
		if info.GetAgentProtocol() == agentspec.ProtocolOMPRPC && info.GetState() == protocol.StateRunning {
			if err := d.checkOMPRPCSettled(ctx, sessionID); err != nil {
				return nil, fmt.Errorf("promote to worktree: %w", err)
			}
		}
	}

	if info.GetWorktree().GetPath() != "" || saved.Request.GetWorktree().GetPath() != "" {
		return nil, errors.New("promote to worktree: session is already in a worktree")
	}

	if err := gitops.ValidatePromotion(ctx, oldProject, strings.TrimSpace(req.GetBranch()), strings.TrimSpace(req.GetBase())); err != nil {
		return nil, fmt.Errorf("promote to worktree: %w", err)
	}
	if mainRepo == "" {
		mainRepo = gitops.Repo(oldProject)
	}

	// Check for other live sessions sharing the main checkout and child sessions
	// remaining in main.
	keepMainChanges := req.GetKeepMainChanges()
	var warnings []string
	d.sessionMu.Lock()
	otherLiveInMain := d.otherLiveInMainLocked(sessionID, mainRepo)
	hasChildInMain := d.childInMainLocked(sessionID, mainRepo)
	d.sessionMu.Unlock()
	if otherLiveInMain && !keepMainChanges {
		keepMainChanges = true
		warnings = append(warnings, "Another live session is active in the main checkout; uncommitted changes were copied to the worktree and kept in main.")
	}
	if hasChildInMain {
		warnings = append(warnings, "One or more child sessions remain in the main checkout.")
	}

	// Build replacement OpenSession request and validate agent resolution BEFORE
	// stopping a live session. For stopped-only promotions, defer executable
	// lookup if the binary isn't currently installed on this host.
	var baseReq *protocol.OpenSession
	if hasSaved && saved.Request != nil {
		baseReq = proto.CloneOf(saved.Request)
	} else {
		baseReq = &protocol.OpenSession{
			Agent:   info.GetAgent(),
			Profile: info.GetProfile(),
			Project: oldProject,
			Cols:    info.GetCols(),
			Rows:    info.GetRows(),
		}
	}
	nextReq := proto.CloneOf(baseReq)
	nextReq.NodeId = ""
	nextReq.Prompt = ""
	nextReq.ParentSessionId = ""
	nextReq.Name = ""
	if nextReq.Agent == "" {
		nextReq.Agent = info.GetAgent()
	}
	if nextReq.Profile == "" {
		nextReq.Profile = info.GetProfile()
	}
	if nextReq.Cols == 0 {
		nextReq.Cols = info.GetCols()
	}
	if nextReq.Rows == 0 {
		nextReq.Rows = info.GetRows()
	}

	// Strip stale directory flags (-C/--cd on codex, --cwd/-C on pi/omp) on the
	// saved request args; resolved profile flags are also stripped at launch.
	switch nextReq.GetAgent() {
	case "codex":
		nextReq.Args = stripFlagWithValue(nextReq.GetArgs(), "-C", "--cd")
	case "pi", "omp":
		nextReq.Args = stripFlagWithValue(nextReq.GetArgs(), "--cwd", "-C")
	}

	wasRunning := hasLive && info.GetState() != protocol.StateExited
	outgoing := saved
	outgoing.Info = info
	configuredAgents := outgoing.launchAgents(nextReq, d.agents())
	var launchPtr *agentspec.Launch
	resolved, resolveErr := resolveOpenLaunch(nextReq, nextReq.GetEnv(), configuredAgents)
	if resolveErr != nil {
		if wasRunning {
			return nil, fmt.Errorf("promote to worktree: %w", resolveErr)
		}
	} else {
		launchPtr = &resolved
	}

	// Snapshot conversation turns and resolve any legacy ConversationId and
	// TranscriptPath BEFORE stopping or changing Info.Project.
	fromAgent := info.GetAgent()
	fromProfile := info.GetProfile()
	fromModel := d.sessionCurrentModel(info, live, hasLive, saved)
	fromConvID := cmp.Or(info.GetConversationId(), saved.Info.GetConversationId())
	fromTranscriptPath := ""
	if hasLive {
		fromTranscriptPath = live.TranscriptPath()
	}
	if fromTranscriptPath == "" && hasSaved {
		fromTranscriptPath = saved.TranscriptPath
	}

	ompRPC := info.GetAgentProtocol() == agentspec.ProtocolOMPRPC
	if ompRPC && saved.OMPTranscriptExpected {
		if err := transcript.Verify(info, fromTranscriptPath); err != nil {
			return nil, fmt.Errorf("promote to worktree: cannot verify OMP RPC transcript: %w", err)
		}
	}
	isACP := info.GetHeadless() || nextReq.GetOmpAcp() || agentspec.IsACP(fromAgent, configuredAgents)
	if fromAgent == "omp" {
		isACP = !ompRPC && outgoing.hasACPEvidence()
	}
	var recoverErr error
	if !ompRPC && (fromConvID == "" || fromTranscriptPath == "") {
		outgoing.Request = nextReq
		env := d.savedTranscriptEnv(outgoing)
		if fromConvID == "" && hasSaved && !saved.ForceFresh {
			d.sessionMu.Lock()
			claimed := d.claimedLocked(sessionID)
			d.sessionMu.Unlock()
			recID, recPath, rerr := transcript.Recover(ctx, info, env, claimed)
			if rerr != nil {
				recoverErr = rerr
			} else if recID != "" {
				fromConvID = recID
				if recPath != "" {
					fromTranscriptPath = recPath
				}
			}
		}
		if fromConvID != "" && fromTranscriptPath == "" {
			lookup := proto.CloneOf(info)
			lookup.ConversationId = fromConvID
			if loc, lerr := transcript.Locate(ctx, lookup, env); lerr == nil && loc != "" {
				fromTranscriptPath = loc
			}
		}
	}

	continuity := classifyPromotionContinuity(fromAgent, launchPtr, isACP, fromConvID)
	// For native-resume drivers (codex/agy), refuse promotion BEFORE stopping
	// if legacy conversation recovery was ambiguous.
	if continuity == protocol.PromoteModeNative && fromConvID == "" && recoverErr != nil {
		return nil, fmt.Errorf("promote to worktree: cannot identify native conversation to resume: %w", recoverErr)
	}

	var fromOMPLeaf string
	var fromOMPLeafKnown bool
	if ompRPC && hasLive && info.GetState() == protocol.StateRunning {
		var leafErr error
		fromOMPLeaf, fromOMPLeafKnown, leafErr = d.liveOMPRPCLeaf(ctx, sessionID)
		if leafErr != nil {
			return nil, fmt.Errorf("promote to worktree: read OMP tree leaf: %w", leafErr)
		}
	}

	var allTurns []transcript.Turn
	var curSegTurns int
	if continuity == protocol.PromoteModeHandoff {
		allTurns, curSegTurns, _ = d.sessionAllTurns(ctx, sessionID, info, live, hasLive, saved, hasSaved, fromOMPLeaf, fromOMPLeafKnown)
	}

	// Step 2: Quiesce & stop old live session FIRST so it cannot write to main
	// while the snapshot and transfer run.
	if hasLive {
		endSwitchClose, err := d.stopLiveSessionForTransition(sessionID, live)
		if err != nil {
			return nil, err
		}
		defer endSwitchClose()
	}

	// Helper to durably mark the stopped state if promotion fails AFTER we
	// already stopped the live process, so clients never see a dead session as
	// still running.
	markStoppedAfterFailure := func() {
		d.sessionMu.Lock()
		if cur, ok := d.saved[sessionID]; ok {
			if cur.Info != nil {
				cur.Info = proto.CloneOf(cur.Info)
				cur.Info.State = protocol.StateStopped
				cur.Info.Busy = false
				cur.Info.Idle = false
				cur.Info.Status = ""
				cur.Info.Approval = nil
				cur.Info.Dialog = nil
			}
			d.saved[sessionID] = cur
			d.journalSessionsLocked()
		}
		d.sessionMu.Unlock()
		d.pokeStatus()
	}

	// Step 3-8: Create snapshot refs (I and W), worktree, transfer files,
	// bootstrapPaths, relSubdir, and sync setup_cmd (or PendingSetup if async).
	// Journal intended PendingPromotion BEFORE git creates any resources.
	wtCtx, wtCancel := context.WithTimeout(ctx, gitops.WorktreeTimeout)
	var trusted gitops.HookTrust
	if d.repoTrust != nil {
		trusted = d.repoTrust.Trusted
	}
	var releasePromo func()
	// mark is what the promotion is to make, journaled before it makes any
	// of it, and abandon, the one way out of every exit that fails, takes
	// it back: rolled back, the promotion's record goes with it; not, the
	// record stays, in memory and on disk, for a boot to retry it.
	var mark *gitops.PromotionMark
	abandon := func() {
		if mark == nil {
			return
		}
		if err := gitops.RollbackPromotion(ctx, *mark); err != nil {
			d.log.Warn("promote to worktree: rollback failed; keeping its record for boot to retry",
				"session", sessionID, "worktree", mark.WorktreePath, "err", err)
			d.keepPendingPromotion(sessionID, *mark)
			return
		}
		d.clearPendingPromotion(sessionID, mark.Token)
	}
	prep, err := gitops.PreparePromotion(wtCtx, gitops.PromoteOptions{
		SessionID:  sessionID,
		Project:    oldProject,
		Branch:     strings.TrimSpace(req.GetBranch()),
		Base:       strings.TrimSpace(req.GetBase()),
		Trusted:    trusted,
		SetupAsync: req.SetupAsync,
		OnBeforeCreate: func(m gitops.PromotionMark) error {
			releasePromo = d.worktreeHooks.reservePromotion(m.WorktreePath)
			d.sessionMu.Lock()
			defer d.sessionMu.Unlock()
			cur, ok := d.saved[sessionID]
			if !ok {
				if !hasSaved {
					return nil
				}
				return fmt.Errorf("session %q was removed during promotion", sessionID)
			}
			cur.PendingPromotion = pendingPromotionOf(m, "preparing")
			d.saved[sessionID] = cur
			if err := d.saveSessionsLocked(); err != nil {
				return err
			}
			mark = &m
			return nil
		},
	})
	wtCancel()
	if releasePromo != nil {
		defer releasePromo()
	}
	if err != nil {
		if hasLive {
			markStoppedAfterFailure()
		}
		abandon()
		return nil, fmt.Errorf("promote to worktree: %w", err)
	}
	warnings = append(warnings, prep.Warnings...)

	wtProto := &protocol.Worktree{
		Repo:         prep.Made.Repo,
		Path:         prep.Made.Path,
		Branch:       prep.Made.Branch,
		Base:         prep.Made.Base,
		SkippedHooks: prep.Made.SkippedHooks,
		SetupAsync:   req.SetupAsync,
	}
	nextReq.Project = prep.NewProject
	nextReq.Worktree = proto.CloneOf(wtProto)

	// Build neutral universal promotion notice (injected on EVERY non-shell
	// driver) and optional budgeted handoff prompt (for cwd-keyed/ACP drivers).
	notice := buildPromotionNotice(prep.NewProject, prep.Made.Repo, prep.Made.Path, prep.Made.Branch, prep.MovedFiles)
	deliverPrompt := ""
	nextSegments := slices.Clone(saved.Segments)
	switch continuity {
	case protocol.PromoteModeHandoff:
		budget := d.handoffBudgetTokens()
		hasMCP := d.supportsAgentMCP(fromAgent, fromProfile, configuredAgents)
		goalText := ""
		if g := info.GetGoal(); g.Active() {
			goalText = g.GetText()
		}
		if len(allTurns) > 0 {
			slice := transcript.BuildHandoff(transcript.HandoffRequest{
				SessionID:    sessionID,
				Project:      prep.NewProject,
				FromAgent:    fromAgent,
				FromProfile:  fromProfile,
				FromModel:    fromModel,
				ToAgent:      fromAgent,
				ToProfile:    fromProfile,
				ToModel:      fromModel,
				Goal:         goalText,
				Turns:        allTurns,
				BudgetTokens: budget,
				HasMakoMCP:   hasMCP,
				ExtraNote:    notice,
			})
			deliverPrompt = cmp.Or(slice.Prompt, notice)
			if fromAgent != "" && (fromConvID != "" || fromTranscriptPath != "" || curSegTurns > 0) {
				nextSegments = append(nextSegments, transcriptSegment{
					Agent:            fromAgent,
					AgentProtocol:    info.GetAgentProtocol(),
					Profile:          fromProfile,
					Model:            fromModel,
					Project:          oldProject,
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
					HandoffToAgent:   fromAgent,
					HandoffToProfile: fromProfile,
					HandoffToModel:   fromModel,
				})
			}
		} else {
			deliverPrompt = notice
			if fromAgent != "" && (fromConvID != "" || fromTranscriptPath != "") {
				nextSegments = append(nextSegments, transcriptSegment{
					Agent:            fromAgent,
					AgentProtocol:    info.GetAgentProtocol(),
					Profile:          fromProfile,
					Model:            fromModel,
					Project:          oldProject,
					Sandbox:          saved.Sandbox,
					SandboxKnown:     true,
					ConversationID:   fromConvID,
					TranscriptPath:   fromTranscriptPath,
					ACPSessionID:     saved.ACPSessionID,
					OMPLeaf:          fromOMPLeaf,
					OMPLeafKnown:     fromOMPLeafKnown,
					SwitchedAt:       time.Now().UTC(),
					HandoffToAgent:   fromAgent,
					HandoffToProfile: fromProfile,
					HandoffToModel:   fromModel,
				})
			}
		}
	case protocol.PromoteModeNative:
		deliverPrompt = notice
	case protocol.PromoteModeFresh:
		// Plain shell gets a UI/terminal notice via PostNotice, never prose typed
		// as a shell command.
	}

	// Step 9: Persist re-rooted session BEFORE cleaning main.
	if err := d.lockAfterStart(ctx, sessionID); err != nil {
		abandon()
		return nil, err
	}
	prevSaved, hadPrev := d.saved[sessionID]
	// Started since it was read (stopped, if it ran, above): of a run the
	// promotion did not move.
	_, startedSince := d.sessions.get(sessionID)
	if startedSince || hadPrev && prevSaved.Info != nil && prevSaved.Info.GetProject() != oldProject {
		d.sessionMu.Unlock()
		abandon()
		return nil, errors.New("promote to worktree: session changed concurrently during promotion")
	}
	// What the promotion moves, as it was, to give back should its restart
	// fail: only that, onto the entry as it is then; of its record, the
	// one it journaled as it began ("preparing"), which abandon clears once
	// it rolled the promotion back.
	unmoved := promotionFieldsOf(prevSaved)
	parentID := prevSaved.ParentID
	parentNodeID := prevSaved.ParentNodeID
	if prevSaved.Info == nil {
		prevSaved.Info = proto.CloneOf(info)
	}
	move := promotionMove{
		project: prep.NewProject, worktree: wtProto, request: nextReq, segments: nextSegments,
		mark: prep.Mark, native: continuity == protocol.PromoteModeNative,
		conversationID: fromConvID, transcriptPath: fromTranscriptPath, handoff: deliverPrompt,
	}
	if fromAgent == "omp" {
		move.headless = new(isACP || ompRPC)
	}
	if ompRPC {
		move.agentProtocol = agentspec.ProtocolOMPRPC
	}
	promotedSaved := move.onto(prevSaved)
	if d.saved == nil {
		d.saved = map[string]savedSession{}
	}
	d.saved[sessionID] = promotedSaved
	if err := d.saveSessionsLocked(); err != nil {
		d.unpromoteLocked(sessionID, unmoved, hadPrev)
		d.sessionMu.Unlock()
		d.invalidatePriorSegments(sessionID)
		abandon()
		d.pokeStatus()
		return nil, fmt.Errorf("promote to worktree: save session: %w", err)
	}
	d.sessionMu.Unlock()
	d.invalidatePriorSegments(sessionID)
	d.heads.invalidate(oldProject, prep.Made.Repo, prep.NewProject, prep.Made.Path)

	// Start/resume/handoff the new session BEFORE cleaning main.
	var resultInfo *protocol.SessionInfo
	resultMode := continuity
	if wasRunning {
		startCtx := ctx
		if continuity != protocol.PromoteModeNative {
			startCtx = switching(ctx)
		}
		nextSession, startErr := d.startSessionWithParent(startCtx, sessionID, nextReq, parentID, parentNodeID)
		if startErr != nil {
			rmCtx, rmCancel := context.WithTimeout(context.Background(), gitops.RemoveWorktreeTimeout)
			_ = d.worktreeHooks.cancelAndWait(rmCtx, prep.Made.Path)
			rmCancel()
			d.sessionMu.Lock()
			d.unpromoteLocked(sessionID, unmoved, hadPrev)
			rbErr := d.saveSessionsLocked()
			d.sessionMu.Unlock()
			d.invalidatePriorSegments(sessionID)
			if rbErr != nil {
				// Disk metadata may still reference the new worktree; do NOT
				// delete it so the user's session remains recoverable.
				d.log.Error("promote to worktree: rollback failed to restore sessions.json; keeping destination worktree",
					"session", sessionID, "worktree", prep.Made.Path, "err", rbErr)
				d.pokeStatus()
				return nil, fmt.Errorf("promote to worktree: restart %s (%v); rollback save failed: %w", fromAgent, startErr, rbErr)
			}
			abandon()
			d.worktreeHooks.forgetStatus(prep.Made.Path)
			d.heads.invalidate(oldProject, prep.Made.Repo, prep.NewProject, prep.Made.Path)
			d.pokeStatus()
			return nil, fmt.Errorf("promote to worktree: restart %s: %w", fromAgent, startErr)
		}
		if canonicalWorktreePath(nextSession.Info().GetProject()) != canonicalWorktreePath(prep.NewProject) {
			return nil, fmt.Errorf("promote to worktree: restarted session is in %q, expected %q", nextSession.Info().GetProject(), prep.NewProject)
		}
		if prep.PendingSetup != nil {
			d.worktreeHooks.startSetup(d, *prep.PendingSetup)
		}
		if continuity == protocol.PromoteModeFresh {
			nextSession.PostNotice("Moved to worktree", fmt.Sprintf("Branch %s (%s)", prep.Made.Branch, prep.NewProject))
		}
		resultInfo = d.withHead(nextSession.Info())
	} else {
		resultMode = protocol.PromoteModeStopped
		if prep.PendingSetup != nil {
			d.worktreeHooks.startSetup(d, *prep.PendingSetup)
		}
		resultInfo = d.withHead(proto.CloneOf(promotedSaved.Info))
	}

	// Step 10: Clean main LAST (only if !keepMainChanges and main had changes).
	// Re-check main occupancy and verify destination integrity after setup so
	// we never delete the only intact copy of the user's edits.
	keepSnapshotRefs := false
	if !keepMainChanges && prep.HasChanges {
		d.sessionMu.Lock()
		arrivedInMain := d.otherLiveInMainLocked(sessionID, prep.Made.Repo)
		d.sessionMu.Unlock()
		switch {
		case arrivedInMain:
			warnings = append(warnings, "Another live session started in the main checkout during promotion; uncommitted changes were copied and kept in main.")
		default:
			if verr := gitops.VerifyPromotionDestination(ctx, prep.Made.Repo, prep.Made.Path, prep.HeadTree, prep.IndexTree, prep.WorkTree); verr != nil {
				keepSnapshotRefs = true
				warnings = append(warnings, fmt.Sprintf("Changes were copied to the worktree, but destination files changed during setup (%v); main checkout was left untouched and snapshot refs %s/* were retained.", verr, prep.SnapshotPrefix))
			} else {
				warn, cleanErr := gitops.FinalizePromotionCleanMain(ctx, prep.Made.Repo, prep.SnapshotPrefix, prep.HeadSHA, prep.HeadSymRef, prep.HeadTree, prep.IndexTree, prep.WorkTree, prep.WorkCommit)
				if cleanErr != nil {
					keepSnapshotRefs = true
					warnings = append(warnings, fmt.Sprintf("Worktree created, but main checkout could not be cleaned: %v", cleanErr))
				} else if warn != "" {
					warnings = append(warnings, warn)
				}
			}
		}
	}
	if !keepSnapshotRefs {
		_ = gitops.CleanupPromotionRef(ctx, prep.Made.Repo, prep.SnapshotPrefix)
	}

	// Clear PendingPromotion now that promotion completed durably.
	d.clearPendingPromotion(sessionID, prep.Mark.Token)
	d.heads.invalidate(oldProject, prep.Made.Repo, prep.NewProject, prep.Made.Path)
	d.pokeStatus()

	if resultInfo != nil {
		resultInfo = d.withHead(resultInfo)
	}
	d.log.Info("session promoted to worktree",
		"id", sessionID,
		"agent", fromAgent,
		"from", oldProject,
		"to", prep.NewProject,
		"branch", prep.Made.Branch,
		"mode", resultMode,
		"moved_files", prep.MovedFiles,
	)
	return &protocol.PromoteToWorktreeResult{
		Session:    resultInfo,
		Mode:       resultMode,
		MovedFiles: int32(prep.MovedFiles),
		Warnings:   warnings,
	}, nil
}

// promotionMove is where a promotion moves a session (step 9): its
// worktree, the folder in it it runs in, its launch there, and how it goes
// on there with its conversation (native: the one it had; else a fresh
// one, with the handoff of the one it had).
type promotionMove struct {
	project        string
	worktree       *protocol.Worktree
	request        *protocol.OpenSession
	segments       []transcriptSegment
	mark           gitops.PromotionMark
	native         bool
	conversationID string
	transcriptPath string
	headless       *bool
	agentProtocol  string
	handoff        string
}

// onto is e moved: its promotionFields as the promotion has them, its last
// run stopped, and the promotion's record, persisted.
func (m promotionMove) onto(e savedSession) savedSession {
	e.Info = proto.CloneOf(e.Info)
	if e.Info == nil {
		e.Info = &protocol.SessionInfo{}
	}
	e.Info.Project = m.project
	e.Info.Worktree = proto.CloneOf(m.worktree)
	e.Info.Command = nil
	e.Info.State = protocol.StateStopped
	if m.headless != nil {
		e.Info.Headless = *m.headless
	}
	if m.agentProtocol != "" {
		e.Info.AgentProtocol = m.agentProtocol
	}
	e.Info.Status = ""
	e.Info.Approval = nil
	e.Info.Dialog = nil
	e.Info.AuthError = nil
	e.Request = proto.CloneOf(m.request)
	e.Segments = slices.Clone(m.segments)
	e.ExemptADBPorts = nil
	e.PendingPromotion = pendingPromotionOf(m.mark, "persisted")
	if m.native {
		e.Info.ConversationId = m.conversationID
		e.TranscriptPath = m.transcriptPath
		e.ForceFresh = false
	} else {
		// Cwd-keyed/ACP/fresh drivers start a fresh native conversation in the
		// worktree; ForceFresh suppresses legacy transcript.Recover on next start.
		e.Info.ConversationId = ""
		e.TranscriptPath = ""
		e.ACPSessionID = ""
		e.OMPTranscriptExpected = false
		e.ForceFresh = true
	}
	// Persist PendingHandoff BEFORE restart for BOTH live and stopped sessions
	// so delivery survives crashes and is cleared only after delivery succeeds.
	if m.handoff != "" {
		e.PendingHandoff = m.handoff
	}
	return e
}

// unpromoteLocked gives back what a promotion of session id moved, as it
// was (unmoved), onto the entry as it is now, all else as its writers left
// it; of a session the promotion alone saved (hadPrev false), the entry.
// The caller holds sessionMu.
func (d *Daemon) unpromoteLocked(id string, unmoved promotionFields, hadPrev bool) {
	cur, ok := d.saved[id]
	switch {
	case !ok:
	case !hadPrev:
		delete(d.saved, id)
	default:
		d.saved[id] = unmoved.onto(cur)
	}
}

// clearPendingPromotion clears the record of the promotion of token from
// session sessionID, once what it names is taken back or done with.
func (d *Daemon) clearPendingPromotion(sessionID, token string) {
	d.sessionMu.Lock()
	if cur, ok := d.saved[sessionID]; ok && cur.PendingPromotion != nil && cur.PendingPromotion.Token == token {
		cur.PendingPromotion = nil
		d.saved[sessionID] = cur
		d.journalSessionsLocked()
	}
	d.sessionMu.Unlock()
}

// keepPendingPromotion keeps the record of the promotion of m, whose
// rollback failed, on session sessionID, as it journaled it as it began,
// for a boot to retry it: in memory, which every later save writes, and on
// disk, now.
func (d *Daemon) keepPendingPromotion(sessionID string, m gitops.PromotionMark) {
	d.sessionMu.Lock()
	defer d.sessionMu.Unlock()
	cur, ok := d.saved[sessionID]
	if !ok {
		return
	}
	if p := cur.PendingPromotion; p == nil || p.Token != m.Token {
		cur.PendingPromotion = pendingPromotionOf(m, "preparing")
		d.saved[sessionID] = cur
	}
	if err := d.saveSessionsLocked(); err != nil {
		d.log.Warn("promote to worktree: its record not saved; a later save writes it", "session", sessionID, "err", err)
	}
}

// sweepPendingPromotions reconciles any leftover PendingPromotion journal
// recorded before a daemon crash, without replaying destructive main cleanup,
// and only clears each marker once cleanup/rollback succeeds durably.
func (d *Daemon) sweepPendingPromotions(ctx context.Context) {
	type sweepItem struct {
		id         string
		pp         pendingPromotion
		wasApplied bool
	}
	var items []sweepItem
	d.sessionMu.Lock()
	var occupied []string
	// A quarantined session can still be writing into its checkout.
	for _, e := range d.saved {
		if e.Intent != "" {
			occupied = append(occupied, e.Info.GetProject(), e.Info.GetWorktree().GetPath())
		}
	}
	for id, entry := range d.saved {
		if entry.PendingPromotion == nil {
			continue
		}
		target := canonicalWorktreePath(entry.PendingPromotion.WorktreePath)
		if slices.ContainsFunc(occupied, func(p string) bool { return pathMatchesWorktree(p, target) }) {
			continue
		}
		applied := entry.Info.GetWorktree().GetPath() != "" &&
			canonicalWorktreePath(entry.Info.GetWorktree().GetPath()) == canonicalWorktreePath(entry.PendingPromotion.WorktreePath)
		items = append(items, sweepItem{
			id:         id,
			pp:         *entry.PendingPromotion,
			wasApplied: applied,
		})
	}
	d.sessionMu.Unlock()
	if len(items) == 0 {
		return
	}
	succeeded := map[string]bool{}
	for _, it := range items {
		var err error
		if !it.wasApplied {
			if it.pp.Token == "" {
				d.log.Warn("sweep pending promotion: its record names no identity; leaving its worktree and branch",
					"session", it.id, "worktree", it.pp.WorktreePath, "branch", it.pp.Branch)
			}
			err = gitops.RecoverPromotion(ctx, it.pp.mark())
			if err == nil && it.pp.Branch != "" {
				d.log.Info("sweep pending promotion: its branch is left as it is, for the user to keep or delete",
					"session", it.id, "branch", it.pp.Branch)
			}
		} else {
			err = gitops.CleanupPromotionRef(ctx, it.pp.Repo, it.pp.SnapshotPrefix)
		}
		if err != nil {
			d.log.Warn("sweep pending promotion failed; retaining journal marker",
				"session", it.id, "worktree", it.pp.WorktreePath, "phase", it.pp.Phase, "err", err)
			continue
		}
		succeeded[it.id] = true
	}
	if len(succeeded) == 0 {
		return
	}
	d.sessionMu.Lock()
	dirty := false
	for id := range succeeded {
		if entry, ok := d.saved[id]; ok && entry.PendingPromotion != nil {
			entry.PendingPromotion = nil
			d.saved[id] = entry
			dirty = true
		}
	}
	if dirty {
		d.journalSessionsLocked()
	}
	d.sessionMu.Unlock()
}

// classifyPromotionContinuity decides how conversation continuity is handled
// for agentName when moving to a new worktree directory.
func classifyPromotionContinuity(agentName string, launch *agentspec.Launch, isACP bool, convID string) string {
	if agentName == "" || agentName == agentspec.ShellName {
		return protocol.PromoteModeFresh
	}
	if isACP || (launch != nil && launch.IsACP()) {
		return protocol.PromoteModeHandoff
	}
	switch agentName {
	case "codex", "agy":
		if launch == nil {
			// Stopped-only promotion without locally resolved binary: treat
			// codex/agy as native when conversation ID is known.
			if convID != "" {
				return protocol.PromoteModeNative
			}
			return protocol.PromoteModeNative
		}
		if len(launch.Command) > 0 {
			if entry, ok := agentreg.Native(agentName, launch.Command[0]); ok {
				_, launches := entry.Driver.(agent.Launcher)
				_, logs := entry.Driver.(agent.Logs)
				if launches && logs {
					return protocol.PromoteModeNative
				}
			}
		}
		return protocol.PromoteModeHandoff
	default:
		// claude, pi, omp, opencode, and any unknown cwd-keyed agent use
		// budgeted handoff so cwd-keyed conversation stores never lose history.
		return protocol.PromoteModeHandoff
	}
}

func buildPromotionNotice(newProject, repo, wtPath, branch string, movedFiles int) string {
	transfer := "Your working tree is now isolated on this branch."
	if movedFiles > 0 {
		transfer = fmt.Sprintf("Transferred %d uncommitted file(s) from the main checkout into this worktree.", movedFiles)
	}
	return fmt.Sprintf(
		"[Mako worktree promotion] This session moved from main checkout %s to git worktree %s on branch %s (working directory: %s). %s Do NOT read or edit files in %s; perform all further edits and commands in %s.",
		repo, wtPath, branch, newProject, transfer, repo, newProject,
	)
}

// stripFlagWithValue removes occurrences of flags (e.g. "-C", "--cd") and
// their values (both "--flag val" and "--flag=val") from args before "--".
func stripFlagWithValue(args []string, flags ...string) []string {
	if len(args) == 0 {
		return nil
	}
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			out = append(out, args[i:]...)
			break
		}
		matched := false
		for _, f := range flags {
			if a == f {
				i++ // skip value
				matched = true
				break
			}
			if strings.HasPrefix(a, f+"=") {
				matched = true
				break
			}
		}
		if !matched {
			out = append(out, a)
		}
	}
	return out
}

func (d *Daemon) otherLiveInMainLocked(excludeID, mainRepo string) bool {
	key := canonicalWorktreePath(mainRepo)
	if key == "" {
		return false
	}
	for _, info := range d.sessions.list() {
		if info.GetId() == excludeID || info.GetState() != protocol.StateRunning {
			continue
		}
		if info.GetWorktree().GetPath() != "" {
			continue
		}
		p := canonicalWorktreePath(info.GetProject())
		if p != "" && (p == key || homefs.Within(p, key)) {
			return true
		}
	}
	return false
}

func (d *Daemon) childInMainLocked(parentID, mainRepo string) bool {
	key := canonicalWorktreePath(mainRepo)
	if key == "" {
		return false
	}
	for id, entry := range d.saved {
		if entry.ParentID != parentID {
			continue
		}
		info := entry.Info
		if s, ok := d.sessions.get(id); ok {
			info = s.Info()
		}
		if info.GetWorktree().GetPath() != "" {
			continue
		}
		p := canonicalWorktreePath(info.GetProject())
		if p != "" && (p == key || homefs.Within(p, key)) {
			return true
		}
	}
	return false
}
