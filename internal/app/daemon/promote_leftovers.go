package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

func (d *Daemon) handleListWorktreeLeftovers(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serveWithDirect(d, ctx, stream, env, protocol.TypeWorktreeLeftovers, func(r *protocol.ListWorktreeLeftovers) (*protocol.WorktreeLeftovers, error) {
		return d.listWorktreeLeftovers(ctx, r)
	})
}

func (d *Daemon) handleResolveWorktreeLeftover(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serveWithDirect(d, ctx, stream, env, protocol.TypeResolveWorktreeLeftoverResult, func(r *protocol.ResolveWorktreeLeftover) (*protocol.ResolveWorktreeLeftoverResult, error) {
		return d.resolveWorktreeLeftover(ctx, r)
	})
}

func (d *Daemon) listWorktreeLeftovers(ctx context.Context, req *protocol.ListWorktreeLeftovers) (*protocol.WorktreeLeftovers, error) {
	if d.promotions == nil {
		return &protocol.WorktreeLeftovers{}, nil
	}
	repoFilter := strings.TrimSpace(req.GetRepo())
	if repoFilter != "" {
		if resolved := gitops.Repo(repoFilter); resolved != "" {
			repoFilter = resolved
		}
		repoFilter = canonicalWorktreePath(repoFilter)
	}
	sessionFilter := strings.TrimSpace(req.GetSessionId())
	nodeID := d.config().NodeID

	entries := d.promotions.List()
	out := &protocol.WorktreeLeftovers{
		Leftovers: make([]*protocol.WorktreeLeftover, 0, len(entries)),
	}
	for _, entry := range entries {
		// Only explicitly orphaned entries are surfaced as user leftovers;
		// active intended/made/moved promotions are still managed by the
		// promotion flow or boot reconciliation.
		if entry.Phase != PromoOrphaned {
			continue
		}
		if sessionFilter != "" && entry.SessionID != sessionFilter {
			continue
		}
		if repoFilter != "" && canonicalWorktreePath(entry.Repo) != repoFilter {
			continue
		}
		item := &protocol.WorktreeLeftover{
			Token:         entry.Token,
			NodeId:        nodeID,
			SessionId:     entry.SessionID,
			Repo:          entry.Repo,
			SourceProject: entry.SourceProject,
			WorktreePath:  entry.WorktreePath,
			DestProject:   entry.DestProject,
			Branch:        entry.Branch,
			BaseOid:       entry.BaseOID,
			Phase:         string(entry.Phase),
			OrphanReason:  entry.OrphanReason,
		}
		if !entry.CreatedAt.IsZero() {
			item.CreatedAt = timestamppb.New(entry.CreatedAt)
		}
		if !entry.UpdatedAt.IsZero() {
			item.UpdatedAt = timestamppb.New(entry.UpdatedAt)
		}
		if entry.WorktreePath != "" {
			if _, statErr := os.Stat(entry.WorktreePath); statErr == nil {
				item.WorktreeExists = true
				files, inspectErr := gitops.InspectWorktree(ctx, entry.Repo, entry.WorktreePath, entry.BootstrapFiles)
				if inspectErr != nil {
					item.InspectError = inspectErr.Error()
				} else {
					item.ModifiedFiles = files.Modified
					item.UntrackedFiles = files.Untracked
					item.IgnoredFiles = files.Ignored
				}
			} else if !errors.Is(statErr, os.ErrNotExist) {
				item.InspectError = statErr.Error()
			}
		}
		if entry.Repo != "" && entry.Branch != "" {
			if exists, berr := gitops.BranchExists(ctx, entry.Repo, entry.Branch); berr != nil {
				if item.InspectError == "" {
					item.InspectError = berr.Error()
				}
			} else {
				item.BranchExists = exists
			}
		}
		out.Leftovers = append(out.Leftovers, item)
	}
	return out, nil
}

func (d *Daemon) resolveWorktreeLeftover(ctx context.Context, req *protocol.ResolveWorktreeLeftover) (*protocol.ResolveWorktreeLeftoverResult, error) {
	token := strings.TrimSpace(req.GetToken())
	if token == "" {
		return nil, errors.New("resolve worktree leftover: missing token")
	}
	action := strings.TrimSpace(req.GetAction())
	if d.promotions == nil {
		return nil, fmt.Errorf("resolve worktree leftover: unknown token %q", token)
	}
	entry, ok := d.promotions.Get(token)
	if !ok {
		return nil, fmt.Errorf("resolve worktree leftover: unknown token %q", token)
	}
	if entry.Phase != PromoOrphaned {
		return nil, fmt.Errorf("resolve worktree leftover: promotion %q is in phase %q, not orphaned", token, entry.Phase)
	}

	switch action {
	case protocol.LeftoverActionKeep:
		return d.resolveLeftoverKeep(ctx, entry)
	case protocol.LeftoverActionRetire:
		return d.resolveLeftoverRetire(ctx, entry, req)
	case protocol.LeftoverActionResumeMove:
		return d.resolveLeftoverResumeMove(ctx, entry, req)
	default:
		return nil, fmt.Errorf("resolve worktree leftover: unsupported action %q (want %q, %q, or %q)",
			action, protocol.LeftoverActionResumeMove, protocol.LeftoverActionKeep, protocol.LeftoverActionRetire)
	}
}

func (d *Daemon) resolveLeftoverKeep(ctx context.Context, entry PromotionEntry) (*protocol.ResolveWorktreeLeftoverResult, error) {
	if entry.SnapshotPrefix != "" && entry.Repo != "" {
		if err := gitops.CleanupPromotionRef(ctx, entry.Repo, entry.SnapshotPrefix); err != nil {
			return nil, fmt.Errorf("clean snapshot refs: %w", err)
		}
	}
	if err := d.promotions.Delete(entry.Token); err != nil {
		return nil, fmt.Errorf("update promotion ledger: %w", err)
	}
	return &protocol.ResolveWorktreeLeftoverResult{
		Token:    entry.Token,
		Action:   protocol.LeftoverActionKeep,
		Resolved: true,
		Message:  fmt.Sprintf("Kept worktree %s (branch %s) as a regular git worktree.", entry.WorktreePath, entry.Branch),
	}, nil
}

func (d *Daemon) resolveLeftoverRetire(ctx context.Context, entry PromotionEntry, req *protocol.ResolveWorktreeLeftover) (*protocol.ResolveWorktreeLeftoverResult, error) {
	if entry.WorktreePath != "" {
		d.sessionMu.Lock()
		occupied := d.hasSessionInWorktreeLocked(entry.WorktreePath)
		d.sessionMu.Unlock()
		if occupied {
			return nil, fmt.Errorf("retire worktree %s: worktree is currently occupied by a session", entry.WorktreePath)
		}
	}
	retireCtx, cancel := context.WithTimeout(ctx, gitops.RemoveWorktreeTimeout)
	defer cancel()

	var release func(bool)
	if entry.WorktreePath != "" {
		wtKey := canonicalWorktreePath(entry.WorktreePath)
		var rerr error
		release, rerr = d.worktreeHooks.reserveRemoval(retireCtx, wtKey)
		if rerr != nil {
			return nil, fmt.Errorf("waiting for worktree hooks to cancel: %w", rerr)
		}
	}
	removed := false
	defer func() {
		if release != nil {
			release(removed)
		}
	}()

	branchDeleted := false
	if entry.WorktreePath != "" {
		if _, statErr := os.Stat(entry.WorktreePath); statErr == nil {
			res, err := gitops.Retire(retireCtx, gitops.RetireTarget{
				Repo:           entry.Repo,
				WorktreePath:   entry.WorktreePath,
				Branch:         entry.Branch,
				BaseOID:        entry.BaseOID,
				Token:          entry.Token,
				BootstrapFiles: entry.BootstrapFiles,
			}, gitops.RetireAllow{
				Modified:  req.GetAllowModified(),
				Untracked: req.GetAllowUntracked(),
				Ignored:   req.GetAllowIgnored(),
				Branch:    req.GetDeleteBranch(),
			})
			if err != nil {
				var refused *gitops.RetireRefusedError
				if errors.As(err, &refused) {
					return &protocol.ResolveWorktreeLeftoverResult{
						Token:          entry.Token,
						Action:         protocol.LeftoverActionRetire,
						Resolved:       false,
						ModifiedFiles:  refused.Files.Modified,
						UntrackedFiles: refused.Files.Untracked,
						IgnoredFiles:   refused.Files.Ignored,
						Message:        refused.Error(),
					}, nil
				}
				return nil, fmt.Errorf("retire worktree %s: %w", entry.WorktreePath, err)
			}
			removed = res.Removed
			branchDeleted = res.BranchDeleted
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return nil, fmt.Errorf("stat worktree %s: %w", entry.WorktreePath, statErr)
		}
	}

	if entry.SnapshotPrefix != "" && entry.Repo != "" {
		if err := gitops.CleanupPromotionRef(retireCtx, entry.Repo, entry.SnapshotPrefix); err != nil {
			return nil, fmt.Errorf("clean snapshot refs: %w", err)
		}
	}
	if err := d.promotions.Delete(entry.Token); err != nil {
		return nil, fmt.Errorf("update promotion ledger: %w", err)
	}
	if entry.WorktreePath != "" {
		d.worktreeHooks.forgetStatus(entry.WorktreePath)
	}
	msg := fmt.Sprintf("Retired worktree %s.", entry.WorktreePath)
	if branchDeleted {
		msg = fmt.Sprintf("Retired worktree %s and deleted branch %s.", entry.WorktreePath, entry.Branch)
	}
	return &protocol.ResolveWorktreeLeftoverResult{
		Token:         entry.Token,
		Action:        protocol.LeftoverActionRetire,
		Resolved:      true,
		BranchDeleted: branchDeleted,
		Message:       msg,
	}, nil
}

func (d *Daemon) resolveLeftoverResumeMove(ctx context.Context, entry PromotionEntry, req *protocol.ResolveWorktreeLeftover) (*protocol.ResolveWorktreeLeftoverResult, error) {
	if entry.WorktreePath == "" {
		return nil, errors.New("resume move: leftover entry has no worktree path")
	}
	if _, err := os.Stat(entry.WorktreePath); err != nil {
		return nil, fmt.Errorf("resume move: worktree %s does not exist: %w", entry.WorktreePath, err)
	}
	if entry.SessionID == "" {
		return nil, errors.New("resume move: leftover entry has no associated session")
	}
	release, ok := d.switchGuard.acquire(entry.SessionID)
	if !ok {
		return nil, errors.New("a session transition is already in progress for this session")
	}
	defer release()

	d.sessionMu.Lock()
	live, hasLive := d.sessions.get(entry.SessionID)
	saved, hasSaved := d.saved[entry.SessionID]
	childAtWork := d.childAtWorkLocked(entry.SessionID)
	occupied := d.hasSessionInWorktreeLocked(entry.WorktreePath)
	d.sessionMu.Unlock()
	if !hasLive && (!hasSaved || saved.Info == nil) {
		return nil, fmt.Errorf("resume move: unknown session %q", entry.SessionID)
	}
	if occupied {
		return nil, fmt.Errorf("resume move: worktree %s is already occupied by a session", entry.WorktreePath)
	}

	var info *protocol.SessionInfo
	if hasLive {
		info = live.Info()
	} else {
		info = proto.CloneOf(saved.Info)
	}
	if err := d.denyPeerSession(ctx, req.GetNodeId(), entry.SessionID, info); err != nil {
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

	// Refuse sandboxed sessions and sandbox-tainted checkouts/worktrees.
	curProject := strings.TrimSpace(info.GetProject())
	_, mainRepo := gitops.WorkTree(curProject)
	if saved.Sandbox != "" || d.sandboxed(entry.SessionID) ||
		d.worktreeSandboxed(curProject) ||
		d.worktreeSandboxed(entry.WorktreePath) ||
		(mainRepo != "" && d.worktreeSandboxed(mainRepo)) ||
		(entry.Repo != "" && d.worktreeSandboxed(entry.Repo)) ||
		d.folderSandbox(curProject) != "" {
		return nil, &protocol.CodedError{
			Code:    protocol.CodeUnsupported,
			Message: "mid-session worktree promotion is not supported for sandboxed or sandbox-tainted checkouts",
		}
	}

	if hasLive {
		if why := busyForPromotion(live, info, childAtWork); why != "" {
			return nil, fmt.Errorf("resume move: %s", why)
		}
	}

	wasRunning := hasLive && info.GetState() != protocol.StateExited
	if hasLive {
		endSwitchClose, err := d.stopLiveSessionForTransition(entry.SessionID, live)
		if err != nil {
			return nil, err
		}
		defer endSwitchClose()
	}

	destProject := cmp.Or(entry.DestProject, entry.WorktreePath)
	wtProto := &protocol.Worktree{
		Repo:   entry.Repo,
		Path:   entry.WorktreePath,
		Branch: entry.Branch,
	}

	d.sessionMu.Lock()
	prevSaved, hadPrev := d.saved[entry.SessionID]
	adopted := prevSaved
	if adopted.Info == nil {
		adopted.Info = proto.CloneOf(info)
	} else {
		adopted.Info = proto.CloneOf(adopted.Info)
	}
	if adopted.Request == nil {
		adopted.Request = &protocol.OpenSession{
			Agent:   adopted.Info.GetAgent(),
			Profile: adopted.Info.GetProfile(),
			Cols:    adopted.Info.GetCols(),
			Rows:    adopted.Info.GetRows(),
		}
	} else {
		adopted.Request = proto.CloneOf(adopted.Request)
	}
	oldProject := adopted.Info.GetProject()
	adopted.Info.Project = destProject
	adopted.Info.Worktree = proto.CloneOf(wtProto)
	adopted.Info.State = protocol.StateStopped
	adopted.Info.Status = ""
	adopted.Info.Approval = nil
	adopted.Info.Dialog = nil
	adopted.Info.AuthError = nil
	adopted.Request.Project = destProject
	adopted.Request.Worktree = proto.CloneOf(wtProto)
	adopted.Request.NodeId = ""
	adopted.Request.Prompt = ""
	adopted.Request.ParentSessionId = ""
	adopted.Request.Name = ""
	parentID := adopted.ParentID
	parentNodeID := adopted.ParentNodeID
	nextReq := proto.CloneOf(adopted.Request)

	if d.saved == nil {
		d.saved = map[string]savedSession{}
	}
	d.saved[entry.SessionID] = adopted
	if err := d.saveSessionsLocked(); err != nil {
		d.restoreSavedSessionLocked(entry.SessionID, prevSaved, hadPrev)
		d.sessionMu.Unlock()
		return nil, fmt.Errorf("resume move: save session: %w", err)
	}
	d.sessionMu.Unlock()

	var resultInfo *protocol.SessionInfo
	var warnings []string
	if wasRunning {
		nextSession, startErr := d.startSessionWithParent(ctx, entry.SessionID, nextReq, parentID, parentNodeID)
		if startErr != nil {
			warnings = append(warnings, fmt.Sprintf("Session moved to %s, but restart failed (%v); resume the session manually.", destProject, startErr))
			resultInfo = d.withHead(proto.CloneOf(adopted.Info))
		} else {
			resultInfo = d.withHead(nextSession.Info())
		}
	} else {
		resultInfo = d.withHead(proto.CloneOf(adopted.Info))
	}

	if entry.SnapshotPrefix != "" && entry.Repo != "" {
		_ = gitops.CleanupPromotionRef(ctx, entry.Repo, entry.SnapshotPrefix)
	}
	if err := d.promotions.Delete(entry.Token); err != nil {
		return nil, fmt.Errorf("resume move: update promotion ledger: %w", err)
	}
	d.heads.invalidate(oldProject, entry.Repo, destProject, entry.WorktreePath)
	d.pokeStatus()

	return &protocol.ResolveWorktreeLeftoverResult{
		Token:    entry.Token,
		Action:   protocol.LeftoverActionResumeMove,
		Resolved: true,
		Session:  resultInfo,
		Message:  fmt.Sprintf("Adopted worktree %s (branch %s) for session %s; main checkout was left untouched.", entry.WorktreePath, entry.Branch, entry.SessionID),
		Warnings: warnings,
	}, nil
}
