package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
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
// sleepSession), attached viewers and non-resumable/shell sessions are allowed.
func busyForPromotion(s *session.Session, info *protocol.SessionInfo, childAtWork bool) string {
	if s == nil || info == nil || info.GetState() != protocol.StateRunning {
		return ""
	}
	switch {
	case protocol.AtWork(info.GetStatus()) || info.GetBusy():
		return "session is currently busy"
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

	// Refuse sandboxed sessions in v1 (unsandboxed daemon git filters/hooks and
	// .git/shared_paths boundary escape).
	if saved.Sandbox != "" || d.sandboxed(sessionID) {
		return nil, &protocol.CodedError{
			Code:    protocol.CodeUnsupported,
			Message: "mid-session worktree promotion is not supported for sandboxed sessions",
		}
	}

	// Refuse busy sessions before stopping anything.
	if hasLive {
		if why := busyForPromotion(live, info, childAtWork); why != "" {
			return nil, fmt.Errorf("promote to worktree: %s", why)
		}
	}

	if info.GetWorktree().GetPath() != "" || saved.Request.GetWorktree().GetPath() != "" {
		return nil, errors.New("promote to worktree: session is already in a worktree")
	}

	oldProject := strings.TrimSpace(info.GetProject())
	if err := gitops.ValidatePromotion(ctx, oldProject, strings.TrimSpace(req.GetBranch()), strings.TrimSpace(req.GetBase())); err != nil {
		return nil, fmt.Errorf("promote to worktree: %w", err)
	}
	mainRepo := gitops.Repo(oldProject)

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
	// stopping the live session.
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

	// Strip stale directory flags (-C/--cd on codex, --cwd on pi/omp) so the
	// resumed or handed-off agent runs in the new worktree, not main.
	switch nextReq.GetAgent() {
	case "codex":
		nextReq.Args = stripFlagWithValue(nextReq.GetArgs(), "-C", "--cd")
	case "pi", "omp":
		nextReq.Args = stripFlagWithValue(nextReq.GetArgs(), "--cwd", "-C")
	}

	launch, err := agentspec.ResolveWith(nextReq.GetAgent(), nextReq.GetProfile(), nextReq.GetArgs(), nextReq.GetEnv(), agentspec.ResolveOptions{
		Model:  nextReq.GetModel(),
		Effort: nextReq.GetEffort(),
		Yolo:   nextReq.Yolo,
	}, d.agents())
	if err != nil {
		return nil, fmt.Errorf("promote to worktree: %w", err)
	}

	// Snapshot conversation turns and resolve any legacy ConversationId and
	// TranscriptPath BEFORE stopping or changing Info.Project.
	wasRunning := hasLive && info.GetState() != protocol.StateExited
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
	if fromConvID == "" || fromTranscriptPath == "" {
		env := d.savedTranscriptEnv(savedSession{Info: info, Request: nextReq, Sandbox: saved.Sandbox})
		if fromConvID == "" && hasSaved {
			d.sessionMu.Lock()
			claimed := d.claimedLocked(sessionID)
			d.sessionMu.Unlock()
			if recID, recPath, rerr := transcript.Recover(ctx, info, env, claimed); rerr == nil && recID != "" {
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

	continuity := classifyPromotionContinuity(fromAgent, &launch, fromConvID)

	var allTurns []transcript.Turn
	var curSegTurns int
	if continuity == protocol.PromoteModeHandoff {
		allTurns, curSegTurns, _ = d.sessionAllTurns(ctx, sessionID, info, live, hasLive, saved, hasSaved)
	}

	// Step 2: Quiesce & stop old live session FIRST so it cannot write to main
	// while the snapshot and transfer run.
	if hasLive {
		endSwitchClose := d.stopLiveSessionForTransition(sessionID, live)
		defer endSwitchClose()
	}

	// Step 3-8: Create snapshot refs, worktree, transfer files, bootstrapPaths,
	// relSubdir, and sync setup_cmd (or capture PendingSetup if async).
	wtCtx, wtCancel := context.WithTimeout(ctx, gitops.WorktreeTimeout)
	var trusted gitops.HookTrust
	if d.repoTrust != nil {
		trusted = d.repoTrust.Trusted
	}
	prep, err := gitops.PreparePromotion(wtCtx, gitops.PromoteOptions{
		SessionID:  sessionID,
		Project:    oldProject,
		Branch:     strings.TrimSpace(req.GetBranch()),
		Base:       strings.TrimSpace(req.GetBase()),
		Trusted:    trusted,
		SetupAsync: req.SetupAsync,
	})
	wtCancel()
	if err != nil {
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

	// Build universal promotion notice (injected on EVERY non-shell driver) and
	// optional budgeted handoff prompt (for cwd-keyed / ACP drivers).
	notice := buildPromotionNotice(oldProject, prep.NewProject, prep.Made.Repo, prep.Made.Path, prep.Made.Branch, prep.MovedFiles, keepMainChanges)
	deliverPrompt := ""
	nextSegments := slices.Clone(saved.Segments)
	switch continuity {
	case protocol.PromoteModeHandoff:
		budget := d.handoffBudgetTokens()
		hasMCP := d.supportsAgentMCP(fromAgent, fromProfile)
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
					Profile:          fromProfile,
					Model:            fromModel,
					Project:          oldProject,
					Sandbox:          saved.Sandbox,
					SandboxKnown:     true,
					ConversationID:   fromConvID,
					TranscriptPath:   fromTranscriptPath,
					ACPSessionID:     saved.ACPSessionID,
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
					Profile:          fromProfile,
					Model:            fromModel,
					Project:          oldProject,
					Sandbox:          saved.Sandbox,
					SandboxKnown:     true,
					ConversationID:   fromConvID,
					TranscriptPath:   fromTranscriptPath,
					ACPSessionID:     saved.ACPSessionID,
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
		// Plain shell gets no prose typed into the PTY.
	}

	// Step 9: Persist re-rooted session BEFORE cleaning main.
	d.sessionMu.Lock()
	prevSaved, hadPrev := d.saved[sessionID]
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
	promotedSaved.Info.Status = ""
	promotedSaved.Info.Approval = nil
	promotedSaved.Info.Dialog = nil
	promotedSaved.Info.AuthError = nil
	promotedSaved.Request = proto.CloneOf(nextReq)
	promotedSaved.Segments = nextSegments
	promotedSaved.PendingPromotion = &pendingPromotion{
		Repo:         prep.Made.Repo,
		WorktreePath: prep.Made.Path,
		Branch:       prep.Made.Branch,
		SnapshotRef:  prep.SnapshotRef,
		Phase:        "persisted",
	}
	switch continuity {
	case protocol.PromoteModeNative:
		promotedSaved.Info.ConversationId = fromConvID
		promotedSaved.TranscriptPath = fromTranscriptPath
	default:
		// Cwd-keyed/ACP/fresh drivers start a fresh native conversation in the
		// worktree (and stopped sessions are eagerly converted right here).
		promotedSaved.Info.ConversationId = ""
		promotedSaved.TranscriptPath = ""
		promotedSaved.ACPSessionID = ""
	}
	if !wasRunning && deliverPrompt != "" {
		promotedSaved.PendingHandoff = deliverPrompt
	}
	if d.saved == nil {
		d.saved = map[string]savedSession{}
	}
	d.saved[sessionID] = promotedSaved
	if err := d.saveSessionsLocked(); err != nil {
		d.restoreSavedSessionLocked(sessionID, prevSaved, hadPrev)
		d.sessionMu.Unlock()
		d.invalidatePriorSegments(sessionID)
		gitops.RollbackPromotionWorktree(ctx, prep.Made.Repo, prep.Made.Path, prep.Made.Branch, prep.SnapshotRef)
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
			d.rollbackSavedSession(sessionID, prevSaved, hadPrev)
			gitops.RollbackPromotionWorktree(ctx, prep.Made.Repo, prep.Made.Path, prep.Made.Branch, prep.SnapshotRef)
			d.worktreeHooks.forgetStatus(prep.Made.Path)
			d.heads.invalidate(oldProject, prep.Made.Repo, prep.NewProject, prep.Made.Path)
			return nil, fmt.Errorf("promote to worktree: restart %s: %w", fromAgent, startErr)
		}
		if prep.PendingSetup != nil {
			d.worktreeHooks.startSetup(d, *prep.PendingSetup)
		}
		if deliverPrompt != "" {
			d.deliverSessionNotice(nextSession, deliverPrompt)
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
	if !keepMainChanges && prep.HasChanges {
		warn, cleanErr := gitops.FinalizePromotionCleanMain(ctx, prep.Made.Repo, prep.SnapshotRef, prep.HeadSHA, prep.IndexTree, prep.WorkTree)
		if cleanErr != nil {
			warnings = append(warnings, fmt.Sprintf("Worktree created, but main checkout could not be cleaned: %v", cleanErr))
		} else if warn != "" {
			warnings = append(warnings, warn)
		}
	} else {
		gitops.CleanupPromotionRef(ctx, prep.Made.Repo, prep.SnapshotRef)
	}

	// Clear PendingPromotion now that promotion completed.
	d.sessionMu.Lock()
	if cur, ok := d.saved[sessionID]; ok {
		cur.PendingPromotion = nil
		d.saved[sessionID] = cur
		_ = d.saveSessionsLocked()
	}
	d.sessionMu.Unlock()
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

// sweepPendingPromotions cleans up any leftover PendingPromotion metadata
// recorded before a daemon crash.
func (d *Daemon) sweepPendingPromotions(ctx context.Context) {
	type sweepItem struct {
		id         string
		pp         pendingPromotion
		wasApplied bool
	}
	var items []sweepItem
	d.sessionMu.Lock()
	for id, entry := range d.saved {
		if entry.PendingPromotion == nil {
			continue
		}
		items = append(items, sweepItem{
			id:         id,
			pp:         *entry.PendingPromotion,
			wasApplied: entry.Info.GetWorktree().GetPath() != "",
		})
	}
	d.sessionMu.Unlock()
	if len(items) == 0 {
		return
	}
	for _, it := range items {
		if !it.wasApplied {
			gitops.RollbackPromotionWorktree(ctx, it.pp.Repo, it.pp.WorktreePath, it.pp.Branch, it.pp.SnapshotRef)
		} else {
			gitops.CleanupPromotionRef(ctx, it.pp.Repo, it.pp.SnapshotRef)
		}
	}
	d.sessionMu.Lock()
	dirty := false
	for _, it := range items {
		if entry, ok := d.saved[it.id]; ok && entry.PendingPromotion != nil {
			entry.PendingPromotion = nil
			d.saved[it.id] = entry
			dirty = true
		}
	}
	if dirty {
		_ = d.saveSessionsLocked()
	}
	d.sessionMu.Unlock()
}

// classifyPromotionContinuity decides how conversation continuity is handled
// for agentName when moving to a new worktree directory.
func classifyPromotionContinuity(agentName string, launch *agentspec.Launch, convID string) string {
	if agentName == "" || agentName == agentspec.ShellName {
		return protocol.PromoteModeFresh
	}
	if launch != nil && launch.IsACP() {
		return protocol.PromoteModeHandoff
	}
	switch agentName {
	case "codex", "agy":
		if launch != nil && len(launch.Command) > 0 {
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

func buildPromotionNotice(oldProject, newProject, repo, wtPath, branch string, movedFiles int, keepMain bool) string {
	transfer := "Your working tree is now isolated on this branch."
	if movedFiles > 0 {
		if keepMain {
			transfer = fmt.Sprintf("Copied %d uncommitted file(s) from the main checkout into this worktree (copies were kept in main).", movedFiles)
		} else {
			transfer = fmt.Sprintf("Moved %d uncommitted file(s) from the main checkout into this worktree.", movedFiles)
		}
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
