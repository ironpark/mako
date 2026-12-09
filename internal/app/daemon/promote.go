package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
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

	d.sessionMu.Lock()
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

	// Step 3-8: Create token-isolated snapshot refs (I and W), branch with
	// creation reflog token, worktree with admin token, transfer files,
	// bootstrapPaths (with recorded hashes), relSubdir, and sync/async setup.
	// Durably record PromoIntended in promotions.json BEFORE Git creates any
	// resources (Invariants I4, I5, I6).
	promoToken, err := gitops.NewPromotionToken()
	if err != nil {
		if hasLive {
			markStoppedAfterFailure()
		}
		return nil, fmt.Errorf("promote to worktree: %w", err)
	}
	if d.promotions == nil {
		d.promotions = newPromotionLedger()
	}

	wtCtx, wtCancel := context.WithTimeout(ctx, gitops.WorktreeTimeout)
	var trusted gitops.HookTrust
	if d.repoTrust != nil {
		trusted = d.repoTrust.Trusted
	}
	var releasePromo func()
	intendedWritten := false
	prep, err := gitops.PreparePromotion(wtCtx, gitops.PromoteOptions{
		SessionID:  sessionID,
		Token:      promoToken,
		Project:    oldProject,
		Branch:     strings.TrimSpace(req.GetBranch()),
		Base:       strings.TrimSpace(req.GetBase()),
		Trusted:    trusted,
		SetupAsync: req.SetupAsync,
		OnBeforeCreate: func(mark gitops.PromotionMark) error {
			if hasSaved {
				d.sessionMu.Lock()
				_, ok := d.saved[sessionID]
				d.sessionMu.Unlock()
				if !ok {
					return fmt.Errorf("session %q was removed during promotion", sessionID)
				}
			}
			now := time.Now().UTC()
			if putErr := d.promotions.Put(PromotionEntry{
				Token:          mark.Token,
				SessionID:      sessionID,
				Repo:           mark.Repo,
				SourceProject:  oldProject,
				WorktreePath:   mark.WorktreePath,
				DestProject:    mark.DestProject,
				Branch:         mark.Branch,
				BaseOID:        mark.BaseOID,
				SnapshotPrefix: mark.SnapshotPrefix,
				Phase:          PromoIntended,
				CreatedAt:      now,
				UpdatedAt:      now,
			}); putErr != nil {
				return putErr
			}
			intendedWritten = true
			releasePromo = d.worktreeHooks.reservePromotion(mark.WorktreePath)
			return nil
		},
	})
	wtCancel()
	if releasePromo != nil {
		defer releasePromo()
	}
	if err != nil {
		var prepErr *gitops.PreparePromotionError
		if errors.As(err, &prepErr) && (prepErr.WorktreeCreated || prepErr.BranchCreated) {
			// Invariant I5: NEVER delete worktree or branch on failure; retain
			// as PromoOrphaned so the user can inspect, adopt, keep, or retire.
			_ = d.promotions.Update(promoToken, func(e *PromotionEntry) error {
				e.Phase = PromoOrphaned
				e.OrphanReason = err.Error()
				if len(prepErr.BootstrapFiles) > 0 {
					e.BootstrapFiles = prepErr.BootstrapFiles
				}
				return nil
			})
			if entry, ok := d.promotions.Get(promoToken); ok {
				d.notifyOrphanedPromotion(sessionID, entry)
			}
		} else if intendedWritten {
			_ = d.promotions.Delete(promoToken)
		}
		if hasLive {
			markStoppedAfterFailure()
		}
		return nil, fmt.Errorf("promote to worktree: %w", err)
	}
	warnings = append(warnings, prep.Warnings...)

	// Transition ledger entry to PromoMade with exact bootstrap file hashes.
	if err := d.promotions.Update(promoToken, func(e *PromotionEntry) error {
		e.Phase = PromoMade
		e.DestProject = prep.NewProject
		e.BootstrapFiles = prep.BootstrapFiles
		return nil
	}); err != nil {
		_ = gitops.CleanupPromotionRef(ctx, prep.Made.Repo, prep.SnapshotPrefix)
		_ = d.promotions.Update(promoToken, func(e *PromotionEntry) error {
			e.Phase = PromoOrphaned
			e.OrphanReason = fmt.Sprintf("persist promotion ledger: %v", err)
			return nil
		})
		if hasLive {
			markStoppedAfterFailure()
		}
		return nil, fmt.Errorf("promote to worktree: persist promotion ledger: %w", err)
	}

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
	d.sessionMu.Lock()
	prevSaved, hadPrev := d.saved[sessionID]
	if hadPrev && prevSaved.Info != nil && prevSaved.Info.GetProject() != oldProject {
		d.sessionMu.Unlock()
		_ = gitops.CleanupPromotionRef(ctx, prep.Made.Repo, prep.SnapshotPrefix)
		_ = d.promotions.Update(promoToken, func(e *PromotionEntry) error {
			e.Phase = PromoOrphaned
			e.OrphanReason = "session changed concurrently during promotion"
			return nil
		})
		if entry, ok := d.promotions.Get(promoToken); ok {
			d.notifyOrphanedPromotion(sessionID, entry)
		}
		return nil, errors.New("promote to worktree: session changed concurrently during promotion")
	}
	rollbackBase := prevSaved
	parentID := prevSaved.ParentID
	parentNodeID := prevSaved.ParentNodeID
	promotedSaved := prevSaved
	if promotedSaved.Info == nil {
		promotedSaved.Info = proto.CloneOf(info)
	} else {
		promotedSaved.Info = proto.CloneOf(promotedSaved.Info)
	}
	promotedSaved.Info.Project = prep.NewProject
	promotedSaved.Info.Worktree = proto.CloneOf(wtProto)
	promotedSaved.Info.Command = nil
	promotedSaved.Info.State = protocol.StateStopped
	if fromAgent == "omp" {
		promotedSaved.Info.Headless = isACP || ompRPC
	}
	if ompRPC {
		promotedSaved.Info.AgentProtocol = agentspec.ProtocolOMPRPC
	}
	promotedSaved.Info.Status = ""
	promotedSaved.Info.Approval = nil
	promotedSaved.Info.Dialog = nil
	promotedSaved.Info.AuthError = nil
	promotedSaved.Request = proto.CloneOf(nextReq)
	promotedSaved.Segments = nextSegments
	promotedSaved.ExemptADBPorts = nil
	switch continuity {
	case protocol.PromoteModeNative:
		promotedSaved.Info.ConversationId = fromConvID
		promotedSaved.TranscriptPath = fromTranscriptPath
		promotedSaved.ForceFresh = false
	default:
		// Cwd-keyed/ACP/fresh drivers start a fresh native conversation in the
		// worktree; ForceFresh suppresses legacy transcript.Recover on next start.
		promotedSaved.Info.ConversationId = ""
		promotedSaved.TranscriptPath = ""
		promotedSaved.ACPSessionID = ""
		promotedSaved.OMPTranscriptExpected = false
		promotedSaved.ForceFresh = true
	}
	// Persist PendingHandoff BEFORE restart for BOTH live and stopped sessions
	// so delivery survives crashes and is cleared only after delivery succeeds.
	if deliverPrompt != "" {
		promotedSaved.PendingHandoff = deliverPrompt
	}
	if d.saved == nil {
		d.saved = map[string]savedSession{}
	}
	d.saved[sessionID] = promotedSaved
	if err := d.saveSessionsLocked(); err != nil {
		d.restoreSavedSessionLocked(sessionID, rollbackBase, hadPrev)
		d.sessionMu.Unlock()
		d.invalidatePriorSegments(sessionID)
		// Invariant I5: NEVER delete worktree or branch on save failure;
		// clean up only internal snapshot refs and retain as PromoOrphaned.
		_ = gitops.CleanupPromotionRef(ctx, prep.Made.Repo, prep.SnapshotPrefix)
		_ = d.promotions.Update(promoToken, func(e *PromotionEntry) error {
			e.Phase = PromoOrphaned
			e.OrphanReason = fmt.Sprintf("save session failed: %v", err)
			return nil
		})
		if entry, ok := d.promotions.Get(promoToken); ok {
			d.notifyOrphanedPromotion(sessionID, entry)
		}
		d.pokeStatus()
		return nil, fmt.Errorf("promote to worktree: save session: %w", err)
	}
	d.sessionMu.Unlock()
	_ = d.promotions.Update(promoToken, func(e *PromotionEntry) error {
		e.Phase = PromoMoved
		return nil
	})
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
			if rbErr := d.rollbackSavedSession(sessionID, rollbackBase, hadPrev); rbErr != nil {
				// Disk metadata may still reference the new worktree; keep it
				// and record PromoOrphaned so the user can inspect/resolve it.
				d.log.Error("promote to worktree: rollback failed to restore sessions.json; keeping destination worktree",
					"session", sessionID, "worktree", prep.Made.Path, "err", rbErr)
				_ = gitops.CleanupPromotionRef(ctx, prep.Made.Repo, prep.SnapshotPrefix)
				_ = d.promotions.Update(promoToken, func(e *PromotionEntry) error {
					e.Phase = PromoOrphaned
					e.OrphanReason = fmt.Sprintf("restart %s failed (%v); rollback save failed (%v)", fromAgent, startErr, rbErr)
					return nil
				})
				d.pokeStatus()
				return nil, fmt.Errorf("promote to worktree: restart %s (%v); rollback save failed: %w", fromAgent, startErr, rbErr)
			}
			// Invariant I5: NEVER delete worktree or branch when restart fails;
			// clean up only internal snapshot refs and retain as PromoOrphaned.
			_ = gitops.CleanupPromotionRef(ctx, prep.Made.Repo, prep.SnapshotPrefix)
			_ = d.promotions.Update(promoToken, func(e *PromotionEntry) error {
				e.Phase = PromoOrphaned
				e.OrphanReason = fmt.Sprintf("restart %s failed: %v", fromAgent, startErr)
				return nil
			})
			if entry, ok := d.promotions.Get(promoToken); ok {
				d.notifyOrphanedPromotion(sessionID, entry)
			}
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
				} else {
					_ = d.promotions.Update(promoToken, func(e *PromotionEntry) error {
						e.MainCleaned = true
						return nil
					})
				}
			}
		}
	}
	if !keepSnapshotRefs {
		_ = gitops.CleanupPromotionRef(ctx, prep.Made.Repo, prep.SnapshotPrefix)
	}

	// Remove completed entry from promotions.json now that promotion finished.
	_ = d.promotions.Delete(promoToken)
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

// notifyOrphanedPromotion posts a non-intrusive notice to the session (when
// currently live) surfacing the retained orphaned worktree so users never miss
// leftovers.
func (d *Daemon) notifyOrphanedPromotion(sessionID string, entry PromotionEntry) {
	if sessionID == "" {
		return
	}
	d.sessionMu.Lock()
	live, ok := d.sessions.get(sessionID)
	d.sessionMu.Unlock()
	if !ok || live == nil {
		return
	}
	reason := strings.TrimSpace(entry.OrphanReason)
	if reason == "" {
		reason = "promotion did not finish"
	}
	live.PostNotice("Worktree promotion left behind",
		fmt.Sprintf("Preserved worktree %s on branch %s (%s). Resolve via Source Control or `mako worktree leftovers`.",
			entry.WorktreePath, entry.Branch, reason))
}

// reconcilePromotions reconciles all entries in promotions.json on daemon boot
// using a strictly 100% non-destructive protocol (Invariant I5):
//   - NEVER calls `git worktree remove`.
//   - NEVER deletes or modifies `refs/heads/*`.
//   - NEVER replays destructive main cleanup.
//   - Cleans up only internal `refs/mako/promote/<token>/*` snapshot refs and
//     transitions any unapplied worktrees to PromoOrphaned so they are surfaced
//     to the user via RPC, CLI, session notices, and GUI banner.
func (d *Daemon) reconcilePromotions(ctx context.Context) {
	if d.promotions == nil {
		return
	}
	entries := d.promotions.List()
	if len(entries) == 0 {
		return
	}
	for _, entry := range entries {
		d.sessionMu.Lock()
		saved, hasSaved := d.saved[entry.SessionID]
		d.sessionMu.Unlock()

		movedInSession := hasSaved &&
			saved.Info.GetWorktree().GetPath() != "" &&
			entry.WorktreePath != "" &&
			canonicalWorktreePath(saved.Info.GetWorktree().GetPath()) == canonicalWorktreePath(entry.WorktreePath)

		switch entry.Phase {
		case PromoMoved:
			if !movedInSession {
				// Daemon crashed after rolling sessions.json back to main but
				// before updating promotions.json to PromoOrphaned: preserve
				// the worktree as PromoOrphaned instead of dropping the entry.
				_ = gitops.CleanupPromotionRef(ctx, entry.Repo, entry.SnapshotPrefix)
				_ = d.promotions.Update(entry.Token, func(e *PromotionEntry) error {
					e.Phase = PromoOrphaned
					if e.OrphanReason == "" {
						e.OrphanReason = "daemon restarted after promotion rollback"
					}
					return nil
				})
				if updated, ok := d.promotions.Get(entry.Token); ok {
					d.notifyOrphanedPromotion(entry.SessionID, updated)
				}
				continue
			}
			if err := gitops.CleanupPromotionRef(ctx, entry.Repo, entry.SnapshotPrefix); err != nil {
				d.log.Warn("reconcile promotions: ref cleanup failed; retaining ledger entry",
					"token", entry.Token, "session", entry.SessionID, "err", err)
				continue
			}
			_ = d.promotions.Delete(entry.Token)

		case PromoMade:
			if movedInSession {
				// Session already moved durably: roll forward and prune only
				// internal snapshot refs (never replay main cleanup).
				_ = d.promotions.Update(entry.Token, func(e *PromotionEntry) error {
					e.Phase = PromoMoved
					return nil
				})
				if err := gitops.CleanupPromotionRef(ctx, entry.Repo, entry.SnapshotPrefix); err != nil {
					d.log.Warn("reconcile promotions: ref cleanup failed; retaining ledger entry",
						"token", entry.Token, "session", entry.SessionID, "err", err)
					continue
				}
				_ = d.promotions.Delete(entry.Token)
				continue
			}
			// Session did NOT move before crash: never auto-move or delete.
			_ = gitops.CleanupPromotionRef(ctx, entry.Repo, entry.SnapshotPrefix)
			_ = d.promotions.Update(entry.Token, func(e *PromotionEntry) error {
				e.Phase = PromoOrphaned
				if e.OrphanReason == "" {
					e.OrphanReason = "daemon restarted before session moved to worktree"
				}
				return nil
			})
			if updated, ok := d.promotions.Get(entry.Token); ok {
				d.notifyOrphanedPromotion(entry.SessionID, updated)
			}

		case PromoIntended:
			if movedInSession {
				if err := gitops.CleanupPromotionRef(ctx, entry.Repo, entry.SnapshotPrefix); err != nil {
					d.log.Warn("reconcile promotions: ref cleanup failed; retaining ledger entry",
						"token", entry.Token, "session", entry.SessionID, "err", err)
					continue
				}
				_ = d.promotions.Delete(entry.Token)
				continue
			}
			// Inspect read-only whether any worktree or branch was created.
			// Read/permission errors retain the entry as PromoOrphaned (B4).
			wtExists := false
			wtCheckErr := false
			if entry.WorktreePath != "" {
				if matched, err := gitops.WorktreeMatchesToken(ctx, entry.WorktreePath, entry.Token); err == nil {
					wtExists = matched
				} else if !errors.Is(err, os.ErrNotExist) {
					if _, serr := os.Stat(entry.WorktreePath); serr == nil || !errors.Is(serr, os.ErrNotExist) {
						wtCheckErr = true
					}
				}
				if !wtExists && !wtCheckErr {
					if _, serr := os.Stat(entry.WorktreePath); serr == nil {
						wtExists = true
					}
				}
			}
			branchExists := false
			if entry.Repo != "" && entry.Branch != "" {
				if exists, err := gitops.BranchExists(ctx, entry.Repo, entry.Branch); err != nil {
					wtCheckErr = true
				} else {
					branchExists = exists
				}
			}
			if wtExists || branchExists || wtCheckErr {
				_ = gitops.CleanupPromotionRef(ctx, entry.Repo, entry.SnapshotPrefix)
				_ = d.promotions.Update(entry.Token, func(e *PromotionEntry) error {
					e.Phase = PromoOrphaned
					if e.OrphanReason == "" {
						e.OrphanReason = "daemon restarted during promotion preparation"
					}
					return nil
				})
				if updated, ok := d.promotions.Get(entry.Token); ok {
					d.notifyOrphanedPromotion(entry.SessionID, updated)
				}
				continue
			}
			// Neither worktree nor branch exists: clean up internal snapshot
			// refs only, then delete the ledger entry.
			if err := gitops.CleanupPromotionRef(ctx, entry.Repo, entry.SnapshotPrefix); err != nil {
				d.log.Warn("reconcile promotions: ref cleanup failed; retaining ledger entry",
					"token", entry.Token, "session", entry.SessionID, "err", err)
				continue
			}
			_ = d.promotions.Delete(entry.Token)

		case PromoOrphaned:
			// Always retain orphaned entries until the user explicitly resolves
			// them; clean up any stale internal snapshot refs best-effort and
			// notify if the session is currently live.
			_ = gitops.CleanupPromotionRef(ctx, entry.Repo, entry.SnapshotPrefix)
			d.notifyOrphanedPromotion(entry.SessionID, entry)
		}
	}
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
