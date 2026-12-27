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

	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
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
	fromPeer := isFromPeer(ctx)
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
		if fromPeer && entry.SessionID != "" && !d.peerVisibleLocalSession(entry.SessionID) {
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
			_, statErr := os.Stat(entry.WorktreePath)
			if errors.Is(statErr, os.ErrNotExist) {
				// A retirement cut short left it in quarantine: resolving
				// the entry puts it back first.
				if at, err := gitops.RetiredPath(entry.WorktreePath, entry.Token); err != nil {
					statErr = err
				} else if at != "" {
					item.WorktreePath = at
					_, statErr = os.Stat(at)
				}
			}
			if statErr == nil {
				item.WorktreeExists = true
				files, inspectErr := gitops.InspectWorktree(ctx, entry.Repo, item.WorktreePath, entry.BootstrapFiles)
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

	if entry.Repo != "" && entry.WorktreePath != "" {
		if err := gitops.RecoverRetired(ctx, entry.Repo, entry.WorktreePath, entry.Token); err != nil {
			return nil, fmt.Errorf("resolve worktree leftover: %w", err)
		}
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
		if d.hasSessionInWorktree(entry.WorktreePath) {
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
		} else if entry.Repo != "" {
			// Gone from its slot is only gone if no worktree has its token.
			at, err := gitops.FindWorktree(retireCtx, entry.Repo, entry.Token)
			if err != nil {
				return nil, fmt.Errorf("retire worktree %s: %w", entry.WorktreePath, err)
			}
			if at != "" {
				return nil, fmt.Errorf("retire worktree %s: it was moved to %s; remove it there, or keep it", entry.WorktreePath, at)
			}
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
	lease, err := d.storeSessions().AcquireLease(ctx, entry.SessionID, sessionstore.LeasePromote)
	if err != nil {
		return nil, err
	}
	defer lease.Release()

	live, hasLive := d.sessions.get(entry.SessionID)
	saved, hasSaved := d.storeSessions().Get(entry.SessionID)
	childAtWork := d.childAtWork(entry.SessionID)
	occupied := d.hasSessionInWorktree(entry.WorktreePath)
	if !hasLive && !hasSaved {
		return nil, fmt.Errorf("resume move: unknown session %q", entry.SessionID)
	}
	if occupied {
		return nil, fmt.Errorf("resume move: worktree %s is already occupied by a session", entry.WorktreePath)
	}

	var info *protocol.SessionInfo
	if hasLive {
		info = live.Info()
	} else {
		info = d.synthesizeStoppedInfo(saved, d.agents())
	}
	if err := d.denyPeerSession(ctx, req.GetNodeId(), entry.SessionID, info); err != nil {
		return nil, err
	}

	directSSH := d.isDirectSSH(req.GetNodeId()) ||
		d.isDirectSSH(info.GetNodeId()) ||
		(config.IsSSHNodeID(info.GetNodeId()) && !d.local(info.GetNodeId()))
	if directSSH {
		return nil, &protocol.CodedError{
			Code:    protocol.CodeUnsupported,
			Message: "mid-session worktree promotion is not supported for direct-SSH sessions",
		}
	}

	curProject := strings.TrimSpace(info.GetProject())
	_, mainRepo := gitops.WorkTree(curProject)
	if (hasSaved && saved.Def.Sandbox != "") || d.sandboxed(entry.SessionID) ||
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
	if wasRunning {
		releaseSlot, serr := d.reserveSessionSlot(entry.SessionID)
		if serr != nil {
			return nil, serr
		}
		defer releaseSlot()
	}
	if hasLive {
		endSwitchClose, err := d.stopLiveSessionForTransition(lease, live)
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

	var nextReq *protocol.OpenSession
	var oldProject string
	if hasSaved && saved.Def.Request != nil {
		nextReq = d.withSessionRequestEnv(entry.SessionID, saved.Def.Request)
		oldProject = saved.Place.Project
	} else {
		oldProject = info.GetProject()
		nextReq = d.withSessionRequestEnv(entry.SessionID, &protocol.OpenSession{
			Agent:   info.GetAgent(),
			Profile: info.GetProfile(),
			Cols:    info.GetCols(),
			Rows:    info.GetRows(),
		})
	}
	nextReq.Project = destProject
	nextReq.Worktree = proto.CloneOf(wtProto)
	nextReq.NodeId = ""
	nextReq.Prompt = ""
	nextReq.ParentSessionId = ""
	nextReq.Name = ""

	var seedIfMissing *sessionstore.Record
	if !hasSaved {
		seedIfMissing = &sessionstore.Record{
			ID: entry.SessionID,
			Def: sessionstore.Definition{
				Request:  proto.CloneOf(nextReq),
				NodeID:   cmp.Or(info.GetNodeId(), d.config().NodeID),
				Agent:    info.GetAgent(),
				Profile:  info.GetProfile(),
				Protocol: info.GetAgentProtocol(),
				Headless: info.GetHeadless(),
			},
			Meta: sessionstore.Meta{
				Name:      info.GetName(),
				AutoTitle: info.GetAutoTitle(),
				Title:     info.GetTitle(),
			},
		}
	}

	var adoptedRec *sessionstore.Record
	if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
		var merr error
		adoptedRec, merr = tx.Move(lease, sessionstore.MoveOpts{
			Place: sessionstore.Place{
				Project:        destProject,
				Worktree:       proto.CloneOf(wtProto),
				PromotionToken: entry.Token,
			},
			Request:       proto.CloneOf(nextReq),
			SeedIfMissing: seedIfMissing,
		})
		return merr
	}); err != nil {
		return nil, fmt.Errorf("resume move: save session: %w", err)
	}

	var resultInfo *protocol.SessionInfo
	var warnings []string
	if wasRunning {
		var parentID, parentNodeID string
		if adoptedRec != nil {
			parentID, parentNodeID = adoptedRec.Def.ParentID, adoptedRec.Def.ParentNodeID
		}
		nextSession, startErr := d.startSessionWithLease(ctx, lease, nextReq, parentID, parentNodeID, "")
		if startErr != nil {
			warnings = append(warnings, fmt.Sprintf("Session moved to %s, but restart failed (%v); resume the session manually.", destProject, startErr))
			resultInfo = d.withHead(d.synthesizeStoppedInfo(adoptedRec, d.agents()))
		} else {
			resultInfo = d.withHead(nextSession.Info())
		}
	} else {
		resultInfo = d.withHead(d.synthesizeStoppedInfo(adoptedRec, d.agents()))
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
