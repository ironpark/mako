package daemon

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/ironpark/mako/internal/agent/sshdirect"
	"github.com/ironpark/mako/internal/dev/forge"
	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/dev/gitops/gitref"
	"github.com/ironpark/mako/internal/sys/safeexec"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
	"github.com/ironpark/mako/pkg/fsutil"
)

// Front-ends browse the files of a session's project, and its git changes,
// through its node's daemon. Whoever can reach a daemon can already start a shell on it, so
// reading its files opens nothing new.

// maxRead caps what ReadFile returns of a file: what an editor opens
// whole, its base64 well inside a frame.
const maxRead = 4 << 20

// maxImage caps the image ReadFile returns whole: a frame carries the bytes
// in base64, a third more.
const maxImage = 5 << 20

func (d *Daemon) handleListDir(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serveWithDirect(d, ctx, stream, env, protocol.TypeDir,
		func(r *protocol.ListDir) (*protocol.Dir, error) {
			if d.isDirectSSH(r.GetNodeId()) {
				host, ctrl, home, _, err := d.ssh.directConnInfo(ctx, r.GetNodeId())
				if err != nil {
					return nil, err
				}
				return sshdirect.ListDir(ctx, host, ctrl, home, r.GetPath())
			}
			return listDir(fsutil.ExpandHome(r.GetPath()))
		})
}

func (d *Daemon) handleReadFile(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serveWithDirect(d, ctx, stream, env, protocol.TypeFile,
		func(r *protocol.ReadFile) (*protocol.File, error) {
			if d.isDirectSSH(r.GetNodeId()) {
				host, ctrl, home, _, err := d.ssh.directConnInfo(ctx, r.GetNodeId())
				if err != nil {
					return nil, err
				}
				return sshdirect.ReadFile(ctx, host, ctrl, home, r)
			}
			path := fsutil.ExpandHome(r.GetPath()) // as a terminal may write it
			switch {
			case r.GetImage():
				return readImage(path)
			case r.GetRaw():
				return readPiece(path, r.GetOffset(), int(r.GetMax()))
			}
			return readFile(path, int(r.GetMax()))
		})
}

func (d *Daemon) handleWriteFile(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serveWithDirect(d, ctx, stream, env, protocol.TypeFile,
		func(r *protocol.WriteFile) (*protocol.File, error) {
			if d.isDirectSSH(r.GetNodeId()) {
				host, ctrl, home, _, err := d.ssh.directConnInfo(ctx, r.GetNodeId())
				if err != nil {
					return nil, err
				}
				return sshdirect.WriteFile(ctx, host, ctrl, home, r)
			}
			if r.GetOffset() > 0 {
				return writePiece(r.GetPath(), r.GetOffset(), r.GetData())
			}
			return writeFileWithMode(r.GetPath(), r.GetData(), protocol.TimeOf(r.GetModTime()), r.GetMode())
		})
}

func (d *Daemon) handleGitStatus(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serveWithDirect(d, ctx, stream, env, protocol.TypeGitChanges,
		func(r *protocol.GitStatus) (*protocol.GitChanges, error) {
			if d.isDirectSSH(r.GetNodeId()) {
				host, ctrl, home, _, err := d.ssh.directConnInfo(ctx, r.GetNodeId())
				if err != nil {
					return nil, err
				}
				return sshdirect.GitStatus(ctx, host, ctrl, home, r)
			}
			return d.gitStatusLocal(ctx, r)
		})
}

func (d *Daemon) gitStatusLocal(ctx context.Context, r *protocol.GitStatus) (*protocol.GitChanges, error) {
	return d.gitStatusLocalIn(ctx, r, "")
}

func (d *Daemon) gitStatusLocalIn(ctx context.Context, r *protocol.GitStatus, pathPrefix string) (*protocol.GitChanges, error) {
	if err := absolute(r.GetPath()); err != nil {
		return nil, err
	}
	var (
		ch  *protocol.GitChanges
		err error
	)
	if r.GetBase() != "" {
		ch, err = inRepo(ctx, r.GetPath(), func(ctx context.Context) (*protocol.GitChanges, error) {
			return gitops.BaseStatusIn(ctx, r.GetPath(), r.GetBase(), pathPrefix)
		})
	} else {
		ch, err = gitops.Status(ctx, r.GetPath())
	}
	if err != nil {
		return nil, err
	}
	if ch != nil && !ch.GetNotRepo() {
		if wt := d.localWorktreeAt(r.GetPath()); wt != nil {
			ch.Worktree = wt
		} else if ch.GetRoot() != "" {
			ch.Worktree = d.localWorktreeAt(ch.GetRoot())
		}
		if r.GetWorktrees() {
			wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			if list, err := gitops.ListWorktrees(wctx, cmp.Or(ch.GetRoot(), r.GetPath())); err == nil {
				ch.Worktrees = list
			}
		}
	}
	return ch, nil
}

func (d *Daemon) handleGitDiff(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serveWithDirect(d, ctx, stream, env, protocol.TypeDiff,
		func(r *protocol.GitDiff) (*protocol.Diff, error) {
			if err := validateGitDiffSelectors(r); err != nil {
				return nil, err
			}
			if d.isDirectSSH(r.GetNodeId()) {
				host, ctrl, home, _, err := d.ssh.directConnInfo(ctx, r.GetNodeId())
				if err != nil {
					return nil, err
				}
				return sshdirect.GitDiff(ctx, host, ctrl, home, r)
			}
			p, from := gitref.DiskPath(r.GetPath()), gitref.DiskPath(r.GetFrom())
			return inRepo(ctx, r.GetRoot(), func(ctx context.Context) (*protocol.Diff, error) {
				if r.GetPull() > 0 {
					return forge.PullDiff(ctx, r.GetRoot(), r.GetPull(), r.GetCommit(), r.GetPath())
				}
				if r.GetCommit() != "" {
					return gitops.CommitDiff(ctx, r.GetRoot(), r.GetCommit(), p, from)
				}
				if r.GetCheckpoint() != "" || r.GetSessionId() != "" {
					entry, ok, disabled, err := d.resolveTurnCheckpoint(ctx, r.GetRoot(), r.GetSessionId(), r.GetCheckpoint())
					if err != nil {
						return nil, err
					}
					if !ok {
						if disabled != "" {
							return nil, errors.New(disabled)
						}
						return nil, errors.New("no turn checkpoint available")
					}
					toCP := strings.TrimSpace(r.GetCheckpointTo())
					if toCP != "" {
						if err := d.validateCheckpointEndpoint(ctx, r.GetRoot(), toCP); err != nil {
							return nil, err
						}
					}
					diff, err := gitops.CheckpointDiff(ctx, r.GetRoot(), entry.Commit, toCP, p, from)
					if err != nil {
						return nil, err
					}
					diff.Path = r.GetPath()
					return diff, nil
				}
				if r.GetBase() != "" {
					base := strings.TrimSpace(r.GetBase())
					if base == "auto" {
						res := gitops.ResolveBaseBranch(ctx, r.GetRoot(), d.localWorktreeBaseAt(r.GetRoot()))
						if res.DisabledReason != "" {
							return nil, errors.New(res.DisabledReason)
						}
						base = res.CompareRef
					} else {
						res := gitops.ResolveExplicitBase(ctx, r.GetRoot(), base)
						if res.DisabledReason != "" {
							return nil, errors.New(res.DisabledReason)
						}
						base = res.CompareRef
					}
					return gitops.BaseDiff(ctx, r.GetRoot(), base, p, from)
				}
				return gitops.Diff(r.GetRoot(), p, from)
			})
		})
}

func validateGitDiffSelectors(r *protocol.GitDiff) error {
	isPR := r.GetPull() > 0
	isCommit := !isPR && r.GetCommit() != ""
	isBase := r.GetBase() != ""
	isCP := r.GetCheckpoint() != "" || r.GetSessionId() != ""
	n := 0
	for _, set := range []bool{isPR, isCommit, isBase, isCP} {
		if set {
			n++
		}
	}
	if n > 1 {
		return errors.New("conflicting diff selectors: specify at most one of pull, commit, base, or checkpoint/session_id")
	}
	if r.GetCheckpointTo() != "" && !isCP {
		return errors.New("checkpoint_to requires checkpoint or session_id")
	}
	return nil
}

func (d *Daemon) localWorktreeBaseAt(dir string) string {
	if wt := d.localWorktreeAt(dir); wt != nil && wt.GetBase() != "" {
		return wt.GetBase()
	}
	if top := gitops.WorkTreeRoot(dir); top != "" {
		if wt := d.localWorktreeAt(top); wt != nil && wt.GetBase() != "" {
			return wt.GetBase()
		}
	}
	return ""
}

// validateCheckpointEndpoint verifies that sha is a genuine mako checkpoint
// commit belonging to dir's worktree.
func (d *Daemon) validateCheckpointEndpoint(ctx context.Context, dir, sha string) error {
	found, exists, err := gitops.FindCheckpoint(ctx, dir, sha)
	if err != nil {
		return err
	}
	if !exists {
		return errors.New("checkpoint_to is not a valid mako checkpoint")
	}
	return gitops.ValidateCheckpointWorktree(ctx, dir, found)
}

// resolveTurnCheckpoint resolves the checkpoint entry for a latest_turn request
// and validates its checkpoint provenance, worktree ownership, and (when both
// sessionID and explicitSHA are supplied) session-to-SHA association.
func (d *Daemon) resolveTurnCheckpoint(ctx context.Context, dir, sessionID, explicitSHA string) (entry gitops.CheckpointEntry, ok bool, disabled string, err error) {
	sid := strings.TrimSpace(sessionID)
	if sha := strings.TrimSpace(explicitSHA); sha != "" {
		found, exists, findErr := gitops.FindCheckpoint(ctx, dir, sha)
		if findErr != nil {
			return gitops.CheckpointEntry{}, false, "", findErr
		}
		if !exists {
			return gitops.CheckpointEntry{}, false, "Checkpoint not found.", nil
		}
		if err := gitops.ValidateCheckpointWorktree(ctx, dir, found); err != nil {
			return gitops.CheckpointEntry{}, false, "", err
		}
		if sid != "" {
			matched := false
			if rec, recorded := d.turns.latest(sid); recorded {
				if rec.commit == sha {
					matched = true
				}
			}
			if !matched {
				if found.SessionID == sid {
					matched = true
				} else if belongs, berr := gitops.CheckpointBelongsToSession(ctx, dir, sid, sha); berr == nil && belongs {
					matched = true
				}
			}
			if !matched {
				return gitops.CheckpointEntry{}, false, "", errors.New("checkpoint does not belong to the specified session")
			}
		}
		return found, true, "", nil
	}
	if sid == "" {
		return gitops.CheckpointEntry{}, false, "Select a session to inspect latest turn changes.", nil
	}
	if rec, recorded := d.turns.latest(sid); recorded {
		if rec.commit == "" {
			msg := rec.disabled
			if msg == "" {
				msg = "No checkpoint was captured for the current turn."
			}
			return gitops.CheckpointEntry{}, false, msg, nil
		}
		cand := gitops.CheckpointEntry{
			Kind:        gitops.CheckpointTurn,
			Commit:      rec.commit,
			SessionID:   sid,
			WorktreeKey: rec.worktreeKey,
			CreatedAt:   rec.createdAt,
		}
		if err := gitops.ValidateCheckpointWorktree(ctx, dir, cand); err != nil {
			return gitops.CheckpointEntry{}, false, "This session's latest checkpoint belongs to a different worktree.", nil
		}
		return cand, true, "", nil
	}
	found, exists, findErr := gitops.LatestTurnCheckpoint(ctx, dir, sid)
	if findErr != nil {
		if errors.Is(findErr, gitops.ErrNoWorkTree) {
			return gitops.CheckpointEntry{}, false, "Not a git repository.", nil
		}
		return gitops.CheckpointEntry{}, false, "", findErr
	}
	if !exists {
		return gitops.CheckpointEntry{}, false, "No turn checkpoint yet for this session.", nil
	}
	return found, true, "", nil
}

// cachedSnapshotTree returns a cached worktree snapshot tree T for root's
// canonical worktree top, gated by stamp + generation, or computes it on-demand.
func (d *Daemon) cachedSnapshotTree(ctx context.Context, root string) (string, error) {
	key, gen := d.snapCache.begin(root)
	stamp := gitops.Stamp(root)
	if tree, ok := d.snapCache.get(key, stamp); ok {
		return tree, nil
	}
	tree, err := gitops.WorktreeSnapshotTree(ctx, root)
	if err != nil {
		return "", err
	}
	d.snapCache.put(key, gen, stamp, tree)
	return tree, nil
}

func (d *Daemon) handleGitScopedChanges(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serveWithDirectCtx(d, ctx, stream, env, protocol.TypeGitScopedChangesResult,
		func(reqCtx context.Context, r *protocol.GitScopedChanges) (*protocol.GitScopedChangesResult, error) {
			if err := validateScopedChangesReq(r); err != nil {
				return nil, err
			}
			if d.isDirectSSH(r.GetNodeId()) {
				host, ctrl, home, _, err := d.ssh.directConnInfo(reqCtx, r.GetNodeId())
				if err != nil {
					return nil, err
				}
				return sshdirect.GitScopedChanges(reqCtx, host, ctrl, home, r)
			}
			return d.gitScopedChangesLocal(reqCtx, r)
		})
}

func validateScopedChangesReq(r *protocol.GitScopedChanges) error {
	switch r.GetDiffScope() {
	case protocol.DiffScopeLatestTurn:
		if r.GetBase() != "" {
			return errors.New("conflicting selectors: base cannot be combined with latest_turn")
		}
		return nil
	case protocol.DiffScopeBranch:
		if r.GetCheckpoint() != "" || r.GetCheckpointTo() != "" || r.GetSessionId() != "" {
			return errors.New("conflicting selectors: checkpoint/session_id cannot be combined with branch")
		}
		return nil
	default:
		return fmt.Errorf("unknown diff_scope %q (want %q or %q)", r.GetDiffScope(), protocol.DiffScopeLatestTurn, protocol.DiffScopeBranch)
	}
}

func (d *Daemon) gitScopedChangesLocal(ctx context.Context, r *protocol.GitScopedChanges) (*protocol.GitScopedChangesResult, error) {
	return d.gitScopedChangesLocalIn(ctx, r, "")
}

func (d *Daemon) gitScopedChangesLocalIn(ctx context.Context, r *protocol.GitScopedChanges, pathPrefix string) (*protocol.GitScopedChangesResult, error) {
	if err := validateScopedChangesReq(r); err != nil {
		return nil, err
	}
	return inRepo(ctx, r.GetPath(), func(ctx context.Context) (*protocol.GitScopedChangesResult, error) {
		switch r.GetDiffScope() {
		case protocol.DiffScopeBranch:
			return gitops.BranchScopedChangesIn(ctx, r.GetPath(), d.localWorktreeBaseAt(r.GetPath()), r.GetBase(), pathPrefix)
		case protocol.DiffScopeLatestTurn:
			entry, ok, disabled, err := d.resolveTurnCheckpoint(ctx, r.GetPath(), r.GetSessionId(), r.GetCheckpoint())
			if err != nil {
				return nil, err
			}
			if !ok {
				return &protocol.GitScopedChangesResult{
					Root:              gitops.WorkTreeRoot(r.GetPath()),
					Branch:            gitops.Branch(r.GetPath()),
					DiffScope:         protocol.DiffScopeLatestTurn,
					DisabledReason:    disabled,
					HasTurnCheckpoint: false,
				}, nil
			}
			toCP := strings.TrimSpace(r.GetCheckpointTo())
			liveCompare := toCP == ""
			target := toCP
			if !liveCompare {
				if err := d.validateCheckpointEndpoint(ctx, r.GetPath(), toCP); err != nil {
					return nil, err
				}
			} else {
				target, err = d.cachedSnapshotTree(ctx, r.GetPath())
				if err != nil {
					return nil, err
				}
			}
			return gitops.CheckpointChangesIn(ctx, r.GetPath(), entry.Commit, target, entry.CreatedAt, liveCompare, pathPrefix)
		default:
			return nil, fmt.Errorf("unknown diff_scope %q", r.GetDiffScope())
		}
	})
}

func (d *Daemon) handleGitDiffSearch(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serveWithDirectCtx(d, ctx, stream, env, protocol.TypeGitDiffSearchResult,
		func(reqCtx context.Context, r *protocol.GitDiffSearch) (*protocol.GitDiffSearchResult, error) {
			if err := validateDiffSearchReq(r); err != nil {
				return nil, err
			}
			// Enforce the 5-second search budget across the entire RPC:
			// checkpoint resolution, snapshot T construction, SSH, and parsing.
			searchCtx, cancel := context.WithTimeout(reqCtx, gitops.DiffSearchTimeout)
			defer cancel()
			if d.isDirectSSH(r.GetNodeId()) {
				host, ctrl, home, _, err := d.ssh.directConnInfo(searchCtx, r.GetNodeId())
				if err != nil {
					return nil, err
				}
				return sshdirect.GitDiffSearch(searchCtx, host, ctrl, home, r)
			}
			return d.gitDiffSearchLocal(searchCtx, r)
		})
}

func validateDiffSearchReq(r *protocol.GitDiffSearch) error {
	if r.GetQuery() == "" {
		return errors.New("search query is empty")
	}
	scope := strings.TrimSpace(r.GetDiffScope())
	if scope == "" {
		scope = protocol.DiffScopeUncommitted
	}
	switch scope {
	case protocol.DiffScopeUncommitted:
		if r.GetBase() != "" || r.GetCommit() != "" || r.GetCheckpoint() != "" || r.GetSessionId() != "" {
			return errors.New("conflicting selectors for uncommitted diff search")
		}
	case protocol.DiffScopeLatestTurn:
		if r.GetBase() != "" || r.GetCommit() != "" {
			return errors.New("conflicting selectors for latest_turn diff search")
		}
	case protocol.DiffScopeCommit:
		if r.GetBase() != "" || r.GetCheckpoint() != "" || r.GetSessionId() != "" || r.GetCommit() == "" {
			return errors.New("commit diff search requires commit and forbids base/checkpoint/session_id")
		}
	case protocol.DiffScopeBranch:
		if r.GetCommit() != "" || r.GetCheckpoint() != "" || r.GetSessionId() != "" {
			return errors.New("conflicting selectors for branch diff search")
		}
	default:
		return fmt.Errorf("unknown diff_scope %q", scope)
	}
	return nil
}

func (d *Daemon) gitDiffSearchLocal(ctx context.Context, r *protocol.GitDiffSearch) (*protocol.GitDiffSearchResult, error) {
	if err := validateDiffSearchReq(r); err != nil {
		return nil, err
	}
	return inRepoWithin(ctx, r.GetRoot(), gitops.DiffSearchTimeout, func(ctx context.Context) (*protocol.GitDiffSearchResult, error) {
		scope := strings.TrimSpace(r.GetDiffScope())
		if scope == "" {
			scope = protocol.DiffScopeUncommitted
		}
		req := gitops.DiffSearchRequest{
			Query:        r.GetQuery(),
			Scope:        scope,
			Base:         r.GetBase(),
			WorktreeBase: d.localWorktreeBaseAt(r.GetRoot()),
			Commit:       r.GetCommit(),
			MaxMatches:   int(r.GetMaxMatches()),
		}
		if scope == protocol.DiffScopeLatestTurn {
			entry, ok, disabled, err := d.resolveTurnCheckpoint(ctx, r.GetRoot(), r.GetSessionId(), r.GetCheckpoint())
			if err != nil {
				return nil, err
			}
			if !ok {
				return &protocol.GitDiffSearchResult{
					DiffScope:      scope,
					DisabledReason: disabled,
				}, nil
			}
			snapTree, err := d.cachedSnapshotTree(ctx, r.GetRoot())
			if err != nil {
				return nil, err
			}
			req.Checkpoint = entry.Commit
			req.SnapshotTree = snapTree
		}
		return gitops.SearchDiff(ctx, r.GetRoot(), req)
	})
}

func (d *Daemon) handleFileOp(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serveWithDirect(d, ctx, stream, env, protocol.TypeFile, func(r *protocol.FileOp) (*protocol.File, error) {
		if d.isDirectSSH(r.GetNodeId()) {
			host, ctrl, home, _, err := d.ssh.directConnInfo(ctx, r.GetNodeId())
			if err != nil {
				return nil, err
			}
			return sshdirect.FileOp(ctx, host, ctrl, home, r)
		}
		return fileOp(r)
	})
}

// gitTimeout bounds a git operation, a push or a pull over a slow link
// among them.
const gitTimeout = 2 * time.Minute

// inRepo runs work on the repository at root, an absolute path, within
// gitTimeout.
func inRepo[T any](ctx context.Context, root string, work func(context.Context) (T, error)) (T, error) {
	return inRepoWithin(ctx, root, gitTimeout, work)
}

// inRepoWithin runs work on the repository at root, an absolute path,
// within timeout.
func inRepoWithin[T any](ctx context.Context, root string, timeout time.Duration, work func(context.Context) (T, error)) (T, error) {
	if err := absolute(root); err != nil {
		var zero T
		return zero, err
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return work(ctx)
}

// opTimeout is how long a git or forge operation op is given: a stack's
// moves, one after another, or a multi-megabyte attachment upload over a
// slower uplink, take longer than one ordinary call.
func opTimeout(op string) time.Duration {
	switch op {
	case protocol.GitOpRestack, protocol.ForgeOpMergeStack:
		return gitops.StackTimeout
	case protocol.ForgeOpAttach:
		return 5 * time.Minute
	}
	return gitTimeout
}

func (d *Daemon) handleGitLog(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serveWithDirect(d, ctx, stream, env, protocol.TypeGitHistory,
		func(r *protocol.GitLog) (*protocol.GitHistory, error) {
			if d.isDirectSSH(r.GetNodeId()) {
				host, ctrl, home, _, err := d.ssh.directConnInfo(ctx, r.GetNodeId())
				if err != nil {
					return nil, err
				}
				return sshdirect.GitLog(ctx, host, ctrl, home, r)
			}
			return d.gitLogLocal(ctx, r)
		})
}

func (d *Daemon) gitLogLocal(ctx context.Context, r *protocol.GitLog) (*protocol.GitHistory, error) {
	return inRepo(ctx, r.GetRoot(), func(ctx context.Context) (*protocol.GitHistory, error) {
		var wtBase string
		if r.GetBase() == "auto" {
			wtBase = d.localWorktreeBaseAt(r.GetRoot())
		}
		return gitops.LogWithBase(ctx, r.GetRoot(), int(r.GetMax()), r.GetKnown(), r.GetBase(), wtBase)
	})
}

func (d *Daemon) handleGitShow(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serveWithDirect(d, ctx, stream, env, protocol.TypeGitCommitInfo,
		func(r *protocol.GitShow) (*protocol.GitCommitInfo, error) {
			if d.isDirectSSH(r.GetNodeId()) {
				host, ctrl, home, _, err := d.ssh.directConnInfo(ctx, r.GetNodeId())
				if err != nil {
					return nil, err
				}
				return sshdirect.GitShow(ctx, host, ctrl, home, r)
			}
			return d.gitShowLocal(ctx, r)
		})
}

func (d *Daemon) gitShowLocal(ctx context.Context, r *protocol.GitShow) (*protocol.GitCommitInfo, error) {
	return inRepo(ctx, r.GetRoot(), func(ctx context.Context) (*protocol.GitCommitInfo, error) {
		return gitops.Show(ctx, r.GetRoot(), r.GetHash())
	})
}

func (d *Daemon) handleGitSnapshot(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serveWithDirect(d, ctx, stream, env, protocol.TypeGitSnapshotResult,
		func(r *protocol.GitSnapshot) (*protocol.GitSnapshotResult, error) {
			if d.isDirectSSH(r.GetNodeId()) {
				host, ctrl, home, _, err := d.ssh.directConnInfo(ctx, r.GetNodeId())
				if err != nil {
					return nil, err
				}
				return sshdirect.GitSnapshot(ctx, host, ctrl, home, r)
			}
			return d.gitSnapshotLocalIn(ctx, r, "")
		})
}

func (d *Daemon) gitSnapshotLocalIn(ctx context.Context, r *protocol.GitSnapshot, pathPrefix string) (*protocol.GitSnapshotResult, error) {
	if err := absolute(r.GetPath()); err != nil {
		return nil, err
	}
	res := &protocol.GitSnapshotResult{}
	var (
		mu sync.Mutex
		wg sync.WaitGroup
	)
	wg.Go(func() {
		ch, err := d.gitStatusLocalIn(ctx, &protocol.GitStatus{
			Path:      r.GetPath(),
			Base:      r.GetBase(),
			Worktrees: r.GetWorktrees(),
		}, pathPrefix)
		mu.Lock()
		if err != nil {
			res.StatusError = err.Error()
		} else {
			res.Status = ch
		}
		mu.Unlock()
	})
	if r.GetIncludeHistory() {
		wg.Go(func() {
			hist, err := d.gitLogLocal(ctx, &protocol.GitLog{
				Root:  r.GetPath(),
				Max:   r.GetHistoryMax(),
				Known: r.GetHistoryKnown(),
			})
			mu.Lock()
			if err != nil {
				res.HistoryError = err.Error()
			} else {
				res.History = hist
			}
			mu.Unlock()
		})
	}
	switch strings.TrimSpace(r.GetDiffScope()) {
	case protocol.DiffScopeLatestTurn, protocol.DiffScopeBranch:
		wg.Go(func() {
			scoped, err := d.gitScopedChangesLocalIn(ctx, &protocol.GitScopedChanges{
				Path:       r.GetPath(),
				DiffScope:  r.GetDiffScope(),
				Base:       r.GetScopeBase(),
				SessionId:  r.GetSessionId(),
				Checkpoint: r.GetCheckpoint(),
			}, pathPrefix)
			mu.Lock()
			if err != nil {
				res.ScopedError = err.Error()
			} else {
				res.Scoped = scoped
			}
			mu.Unlock()
		})
	case "commits":
		wg.Go(func() {
			bc, err := d.gitLogLocal(ctx, &protocol.GitLog{
				Root: r.GetPath(),
				Max:  r.GetBranchCommitsMax(),
				Base: cmp.Or(strings.TrimSpace(r.GetScopeBase()), "auto"),
			})
			mu.Lock()
			if err != nil {
				res.BranchCommitsError = err.Error()
			} else {
				res.BranchCommits = bc
			}
			mu.Unlock()
		})
	}
	wg.Wait()
	return res, nil
}

func (d *Daemon) handleGitRun(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serveWithDirect(d, ctx, stream, env, protocol.TypeGitResult,
		func(r *protocol.GitRun) (*protocol.GitResult, error) {
			if d.isDirectSSH(r.GetNodeId()) {
				host, ctrl, home, _, err := d.ssh.directConnInfo(ctx, r.GetNodeId())
				if err != nil {
					return nil, err
				}
				return sshdirect.GitRun(ctx, host, ctrl, home, r)
			}
			return d.gitRunLocal(ctx, r)
		})
}

func (d *Daemon) gitRunLocal(ctx context.Context, r *protocol.GitRun) (*protocol.GitResult, error) {
	if r.GetOp() == protocol.GitOpAuth {
		return d.gitAuthLocal(ctx, r)
	}
	if r.GetOp() == protocol.GitOpClone {
		dest := fsutil.ExpandHome(strings.TrimSpace(r.GetRoot()))
		if err := absolute(dest); err != nil {
			return nil, err
		}
		cloneCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
		defer cancel()
		clonedPath, err := gitops.Clone(cloneCtx, r.GetMessage(), dest)
		if err != nil {
			return nil, err
		}
		return &protocol.GitResult{Output: clonedPath}, nil
	}
	if r.GetOp() == protocol.GitOpRemoveWT {
		return d.removeWorktreeLocal(ctx, r)
	}
	return inRepoWithin(ctx, r.GetRoot(), opTimeout(r.GetOp()), func(ctx context.Context) (*protocol.GitResult, error) {
		run := gitops.Run
		if r.GetOp() == protocol.GitOpPR {
			// A pull request is opened through GitHub's CLI.
			if r.GetWorktree() == nil {
				return nil, errors.New("no worktree named")
			}
			run = func(ctx context.Context, r *protocol.GitRun) (string, error) {
				return forge.WorktreePR(ctx, r.GetWorktree())
			}
		}
		out, err := run(ctx, r)
		d.snapCache.invalidate(r.GetRoot())
		return &protocol.GitResult{Output: out}, err
	})
}

// removeWorktreeLocal removes the worktree r names, which gitops checks
// is one git has of its repository, with the changes it has when r says
// to force it. The repository's teardown_cmd runs only while the user
// trusts its file as it reads, in time of its own within
// gitops.RemoveWorktreeTimeout, more than gitTimeout, so that one that
// runs out of time does not fail the removal.
func (d *Daemon) removeWorktreeLocal(ctx context.Context, r *protocol.GitRun) (*protocol.GitResult, error) {
	if err := absolute(r.GetRoot()); err != nil {
		return nil, err
	}
	if r.GetWorktree() == nil {
		return nil, errors.New("no worktree named")
	}
	ctx, cancel := context.WithTimeout(ctx, gitops.RemoveWorktreeTimeout)
	defer cancel()
	// Validate worktree registration and non-force dirtiness BEFORE canceling
	// any healthy running setup_cmd so a rejected removal never disrupts it.
	if err := gitops.PreflightRemoveWorktree(ctx, r.GetWorktree(), r.GetForce()); err != nil {
		return nil, err
	}
	wtKey := canonicalWorktreePath(r.GetWorktree().GetPath())
	// Atomically reserve this worktree for removal, closing new hook admission
	// and draining any queued/running async setup_cmd or session_close_cmd.
	release, err := d.worktreeHooks.reserveRemoval(ctx, wtKey)
	if err != nil {
		return nil, fmt.Errorf("waiting for worktree hooks to cancel: %w", err)
	}
	removed := false
	defer func() { release(removed) }()

	var trusted gitops.HookTrust
	if !d.worktreeSandboxed(wtKey) && d.repoTrust != nil {
		trusted = d.repoTrust.Trusted
	}
	out, err := gitops.RemoveWorktree(ctx, r.GetWorktree(), gitops.RemoveWorktreeOptions{Force: r.GetForce(), Trusted: trusted})
	if err == nil {
		removed = true
		d.forgetSandboxedWorktree(wtKey)
	}
	return &protocol.GitResult{Output: out}, err
}

func (d *Daemon) gitAuthLocal(ctx context.Context, r *protocol.GitRun) (*protocol.GitResult, error) {
	var req gitops.HTTPSAuthRequest
	if err := json.Unmarshal([]byte(r.GetMessage()), &req); err != nil {
		return nil, errors.New("invalid HTTPS credential request")
	}
	targetURL := strings.TrimSpace(req.URL)
	if targetURL == "" {
		root := fsutil.ExpandHome(strings.TrimSpace(r.GetRoot()))
		if err := absolute(root); err != nil {
			return nil, err
		}
		targetURL = gitops.PrimaryHTTPSURL(root)
	}
	if !gitops.IsHTTPURL(targetURL) {
		return nil, errors.New("repository does not have an HTTP or HTTPS remote")
	}
	save := req.Save || r.GetForce()
	if save {
		if err := gitops.ApproveHTTPSCredential(ctx, targetURL, req.Username, req.Password); err != nil {
			return nil, err
		}
	} else {
		if err := gitops.SetHTTPSCredential(targetURL, gitops.HTTPSCredential{
			Username: req.Username,
			Password: req.Password,
		}); err != nil {
			return nil, err
		}
	}
	return &protocol.GitResult{}, nil
}

func (d *Daemon) handleGitHubList(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serve(d, ctx, stream, env, protocol.TypeForgeItems,
		func(r *protocol.ForgeList) (*protocol.ForgeItems, error) {
			return d.forgeListLocal(ctx, r)
		})
}

func (d *Daemon) forgeListLocal(ctx context.Context, r *protocol.ForgeList) (*protocol.ForgeItems, error) {
	return inRepo(ctx, r.GetRoot(), func(ctx context.Context) (*protocol.ForgeItems, error) {
		return forge.List(ctx, r)
	})
}

func (d *Daemon) handleForgeBranchStatus(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serve(d, ctx, stream, env, protocol.TypeForgeBranchStatusResult,
		func(r *protocol.ForgeBranchStatus) (*protocol.ForgeBranchStatusResult, error) {
			return d.forgeBranchStatusLocal(ctx, r)
		})
}

func (d *Daemon) forgeBranchStatusLocal(ctx context.Context, r *protocol.ForgeBranchStatus) (*protocol.ForgeBranchStatusResult, error) {
	branch := strings.TrimSpace(r.GetBranch())
	useCurrent := branch == ""
	if !useCurrent {
		if cur := gitops.Branch(r.GetRoot()); cur != "" && cur == branch {
			useCurrent = true
		}
	}
	maxPRs := r.GetMaxPrs()
	if maxPRs <= 0 {
		maxPRs = maxBranchPRs
	}
	maxRuns := r.GetMaxRuns()
	if maxRuns <= 0 {
		maxRuns = 20
	}
	prReq := &protocol.ForgeList{
		Root:    r.GetRoot(),
		Kind:    protocol.ForgePR,
		Current: useCurrent,
		AllPrs:  true,
		Max:     maxPRs,
	}
	runsReq := &protocol.ForgeList{
		Root:    r.GetRoot(),
		Kind:    protocol.ForgeRuns,
		Current: useCurrent,
		Max:     maxRuns,
	}
	if !useCurrent {
		prReq.Branch = branch
		prReq.State = "all"
		runsReq.Branch = branch
	}
	var (
		prRes, runsRes *protocol.ForgeItems
		prErr, runsErr error
	)
	done := make(chan struct{})
	go func() {
		defer close(done)
		prRes, prErr = d.forgeListLocal(ctx, prReq)
	}()
	runsRes, runsErr = d.forgeListLocal(ctx, runsReq)
	<-done
	if err := cmp.Or(prErr, runsErr); err != nil {
		return nil, err
	}
	res := &protocol.ForgeBranchStatusResult{
		Prs:  prRes,
		Runs: runsRes,
	}
	if cmp.Or(runsRes.GetForge(), prRes.GetForge()) != "" {
		if host, path := gitops.RepoPath(gitops.FetchURL(r.GetRoot())); host != "" && path != "" {
			res.Url = "https://" + host + "/" + path
		}
	}
	return res, nil
}

func (d *Daemon) handleGitHubView(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serve(d, ctx, stream, env, protocol.TypeForgeDetail,
		func(r *protocol.ForgeView) (*protocol.ForgeDetail, error) {
			return d.forgeViewLocal(ctx, r)
		})
}

func (d *Daemon) forgeViewLocal(ctx context.Context, r *protocol.ForgeView) (*protocol.ForgeDetail, error) {
	return inRepo(ctx, r.GetRoot(), func(ctx context.Context) (*protocol.ForgeDetail, error) { return forge.View(ctx, r) })
}

func (d *Daemon) handleGitHubRun(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serve(d, ctx, stream, env, protocol.TypeGitResult,
		func(r *protocol.ForgeRun) (*protocol.GitResult, error) {
			return d.forgeRunLocal(ctx, r)
		})
}

func (d *Daemon) forgeRunLocal(ctx context.Context, r *protocol.ForgeRun) (*protocol.GitResult, error) {
	return inRepoWithin(ctx, r.GetRoot(), opTimeout(r.GetOp()), func(ctx context.Context) (*protocol.GitResult, error) {
		if op := r.GetOp(); op == protocol.ForgeOpAttach || op == protocol.ForgeOpAttachText {
			return d.attachFilesLocal(ctx, r, op == protocol.ForgeOpAttach)
		}
		out, err := forge.Run(ctx, r)
		res := &protocol.GitResult{Output: out}
		if err == nil && r.GetOp() == protocol.ForgeOpDiff && r.GetMax() > 0 {
			// Cut here, on the node serving it: a whole diff may not fit
			// a reply across to a peer's asker.
			res.Output, res.Truncated = forge.CutDiff(out, int(r.GetMax()))
		}
		return res, err
	})
}

func absolute(path string) error {
	if !filepath.IsAbs(path) {
		return errors.New("the path must be absolute")
	}
	return nil
}

func listDir(path string) (*protocol.Dir, error) {
	if err := absolute(path); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, err
	}
	out := &protocol.Dir{Path: path, Entries: make([]*protocol.DirEntry, 0, len(entries))}
	for _, e := range entries {
		de := &protocol.DirEntry{Name: e.Name(), Dir: e.IsDir(), Link: e.Type()&os.ModeSymlink != 0}
		if info, err := e.Info(); err == nil {
			de.Size, de.ModTime = info.Size(), protocol.Time(info.ModTime())
			de.Mode = uint32(info.Mode().Perm())
		}
		if de.GetLink() {
			// A link is shown as what it points to, so one to a
			// directory opens like one.
			if target, err := os.Stat(filepath.Join(path, e.Name())); err == nil {
				de.Dir = target.IsDir()
				de.Mode = uint32(target.Mode().Perm())
			}
		}
		out.Entries = append(out.Entries, de)
	}
	markIgnored(path, out.GetEntries())
	slices.SortFunc(out.Entries, func(a, b *protocol.DirEntry) int {
		if a.GetDir() != b.GetDir() {
			if a.GetDir() {
				return -1
			}
			return 1
		}
		return strings.Compare(strings.ToLower(a.GetName()), strings.ToLower(b.GetName()))
	})
	return out, nil
}

// markIgnored marks the entries of a directory that git leaves out of its
// repository, as .gitignore and the like say; outside a repository, or
// without git, none are.
func markIgnored(dir string, entries []*protocol.DirEntry) {
	if len(entries) == 0 {
		return
	}
	var in bytes.Buffer
	for _, e := range entries {
		in.WriteString(e.GetName())
		if e.GetDir() {
			in.WriteByte('/') // so a pattern for directories matches
		}
		in.WriteByte(0)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "check-ignore", "-z", "--stdin")
	cmd.Stdin = &in
	out, _ := safeexec.Output(cmd) // it exits 1 when none is ignored, 128 outside a repository
	ignored := map[string]bool{}
	for name := range strings.SplitSeq(string(out), "\x00") {
		ignored[strings.TrimSuffix(name, "/")] = true
	}
	for i := range entries {
		entries[i].Ignored = ignored[entries[i].GetName()]
	}
}

// openToRead opens the file at path, not a directory, for a read of at
// most limit bytes, capped at maxRead.
func openToRead(path string, limit int) (*os.File, os.FileInfo, int, error) {
	if err := absolute(path); err != nil {
		return nil, nil, 0, err
	}
	if limit <= 0 || limit > maxRead {
		limit = maxRead
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, 0, err
	}
	info, err := f.Stat()
	if err == nil && info.IsDir() {
		err = errors.New("a directory is not a file")
	}
	if err != nil {
		f.Close()
		return nil, nil, 0, err
	}
	return f, info, limit, nil
}

func readFile(path string, limit int) (*protocol.File, error) {
	f, info, limit, err := openToRead(path, limit)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, int64(limit)))
	if err != nil {
		return nil, err
	}
	out := &protocol.File{Path: path, Size: info.Size(), ModTime: protocol.Time(info.ModTime()), Mode: uint32(info.Mode().Perm()), Truncated: info.Size() > int64(len(data))}
	if isBinary(data, out.GetTruncated()) {
		out.Binary = true
		return out, nil
	}
	out.Data = data
	return out, nil
}

// readPiece reads a file from offset on, at most limit bytes of it,
// whatever they are: a piece of a download. A negative offset counts from
// the end, as the end of a log is read.
func readPiece(path string, offset int64, limit int) (*protocol.File, error) {
	f, info, limit, err := openToRead(path, limit)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if offset < 0 {
		offset = max(0, info.Size()+offset)
	}
	data := make([]byte, max(0, min(int64(limit), info.Size()-offset)))
	n, err := f.ReadAt(data, offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return &protocol.File{Path: path, Size: info.Size(), ModTime: protocol.Time(info.ModTime()), Mode: uint32(info.Mode().Perm()), Data: data[:n],
		Truncated: offset+int64(n) < info.Size()}, nil
}

// writePiece adds a later piece of an upload to the end of the file the
// first one wrote, which must be offset long: a piece sent twice, or one
// gone missing, fails rather than leaving the file wrong.
func writePiece(path string, offset int64, data []byte) (*protocol.File, error) {
	if err := absolute(path); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if info.Size() != offset {
		return nil, fmt.Errorf("%s is %d bytes long, not %d", filepath.Base(path), info.Size(), offset)
	}
	if _, err := f.WriteAt(data, offset); err != nil {
		return nil, err
	}
	if info, err = f.Stat(); err != nil {
		return nil, err
	}
	return &protocol.File{Path: path, Size: info.Size(), ModTime: protocol.Time(info.ModTime()), Mode: uint32(info.Mode().Perm())}, f.Close()
}

// writeFile replaces a file's contents, or creates it. The data goes to a
// file beside it first, renamed over it once whole, so a failed write
// leaves the old contents; the file keeps its mode. A link is written
// through to its target. Unless was is zero, a file changed since then is
// left alone.
func writeFile(path string, data []byte, was time.Time) (*protocol.File, error) {
	return writeFileWithMode(path, data, was, 0)
}

func writeFileWithMode(path string, data []byte, was time.Time, reqMode uint32) (*protocol.File, error) {
	if err := absolute(path); err != nil {
		return nil, err
	}
	asked := path
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	mode := os.FileMode(0o644)
	switch info, err := os.Stat(path); {
	case err == nil && info.IsDir():
		return nil, errors.New("a directory is not a file")
	case err == nil:
		mode = info.Mode().Perm()
		if !was.IsZero() && !info.ModTime().Equal(was) {
			return nil, &protocol.CodedError{Code: protocol.CodeChanged, Message: "the file changed on disk since it was read"}
		}
	case !errors.Is(err, os.ErrNotExist):
		return nil, err
	}
	if reqMode&0o777 != 0 {
		mode = os.FileMode(reqMode) & 0o777
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".mako-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(tmp.Name()) // gone already once renamed
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return nil, err
	}
	if err := tmp.Chmod(mode); err != nil {
		tmp.Close()
		return nil, err
	}
	if err := tmp.Close(); err != nil {
		return nil, err
	}
	if err := fsutil.ReplaceFile(tmp.Name(), path); err != nil {
		return nil, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	return &protocol.File{Path: asked, Size: info.Size(), ModTime: protocol.Time(info.ModTime()), Mode: uint32(info.Mode().Perm())}, nil
}

// readImage reads an image file whole, or only its size when it is larger
// than maxImage.
func readImage(path string) (*protocol.File, error) {
	if err := absolute(path); err != nil {
		return nil, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return nil, errors.New("a directory is not a file")
	}
	out := &protocol.File{Path: path, Size: info.Size(), Binary: true, ModTime: protocol.Time(info.ModTime()), Mode: uint32(info.Mode().Perm())}
	if info.Size() > maxImage {
		out.Truncated = true
		return out, nil
	}
	if out.Data, err = os.ReadFile(path); err != nil {
		return nil, err
	}
	return out, nil
}

// isBinary guesses as git does: a NUL in the first 8000 bytes, or text that
// is not UTF-8. A cut may split the last rune, which does not count.
func isBinary(data []byte, cut bool) bool {
	if gitops.Binary(data) {
		return true
	}
	for i := 0; cut && i < utf8.UTFMax-1 && len(data) > 0 && !utf8.Valid(data); i++ {
		data = data[:len(data)-1]
	}
	return !utf8.Valid(data)
}

// fileOp makes, renames or deletes a file or folder. None of them replaces
// what is already there.
func fileOp(r *protocol.FileOp) (*protocol.File, error) {
	if err := absolute(r.GetPath()); err != nil {
		return nil, err
	}
	p := filepath.Clean(r.GetPath())
	if filepath.Dir(p) == p {
		return nil, errors.New("not the root of the file system")
	}
	switch r.GetOp() {
	case protocol.FileCreate:
		f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err != nil {
			return nil, err
		}
		return &protocol.File{Path: p}, f.Close()
	case protocol.FileMkdir:
		return &protocol.File{Path: p}, os.Mkdir(p, 0o755)
	case protocol.FileRename:
		if err := absolute(r.GetTo()); err != nil {
			return nil, err
		}
		to := filepath.Clean(r.GetTo())
		if filepath.Dir(to) == to {
			return nil, errors.New("not the root of the file system")
		}
		if dstInfo, err := os.Lstat(to); err == nil {
			if !r.GetReplace() {
				return nil, fmt.Errorf("%s already exists", filepath.Base(to))
			}
			if dstInfo.IsDir() {
				return nil, fmt.Errorf("%s is a directory", filepath.Base(to))
			}
			srcInfo, serr := os.Lstat(p)
			if serr != nil {
				return nil, serr
			}
			if srcInfo.IsDir() {
				return nil, fmt.Errorf("cannot replace %s with a directory", filepath.Base(to))
			}
		}
		if err := renamePathWithMeta(p, to, r.GetReplace(), r.GetMtimeUnixNano(), r.GetMode()); err != nil {
			return nil, err
		}
		out := &protocol.File{Path: to}
		if info, err := os.Stat(to); err == nil {
			out.Size = info.Size()
			out.ModTime = protocol.Time(info.ModTime())
			out.Mode = uint32(info.Mode().Perm())
		}
		return out, nil
	case protocol.FileDelete:
		if _, err := os.Lstat(p); err != nil {
			return nil, err
		}
		return &protocol.File{Path: p}, os.RemoveAll(p)
	case protocol.FileCopy:
		if err := absolute(r.GetTo()); err != nil {
			return nil, err
		}
		to := filepath.Clean(r.GetTo())
		if _, err := os.Lstat(to); err == nil {
			return nil, fmt.Errorf("%s already exists", filepath.Base(to))
		}
		if to == p || strings.HasPrefix(to, p+string(filepath.Separator)) {
			return nil, errors.New("a folder cannot be copied into itself")
		}
		if err := copyTree(p, to); err != nil {
			os.RemoveAll(to) // not left half done
			return nil, err
		}
		return &protocol.File{Path: to}, nil
	}
	return nil, fmt.Errorf("unknown file operation %q", r.GetOp())
}

// copyTree copies the file, link or folder at from, and all a folder
// holds, to the new path to, keeping their modes.
func copyTree(from, to string) error {
	return filepath.WalkDir(from, func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(from, p)
		if err != nil {
			return err
		}
		dst := filepath.Join(to, rel)
		info, err := e.Info()
		if err != nil {
			return err
		}
		switch {
		case e.IsDir():
			return os.Mkdir(dst, info.Mode().Perm()|0o700)
		case e.Type()&fs.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			return os.Symlink(target, dst)
		case !e.Type().IsRegular():
			return nil // a socket or device is not copied
		}
		return copyFile(p, dst, info.Mode().Perm())
	})
}

func copyFile(from, to string, mode fs.FileMode) error {
	src, err := os.Open(from)
	if err != nil {
		return err
	}
	defer src.Close()
	dst, err := os.OpenFile(to, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	if _, err := io.Copy(dst, src); err != nil {
		dst.Close()
		return err
	}
	return dst.Close()
}

func renamePathWithMeta(from, to string, replace bool, mtimeUnixNano int64, reqMode uint32) error {
	if replace {
		if f, err := os.OpenFile(from, os.O_RDWR, 0); err == nil {
			_ = f.Sync()
			_ = f.Close()
		}
	}
	perm := fs.FileMode(reqMode & 0o777)
	if mtimeUnixNano != 0 || perm != 0 {
		srcInfo, err := os.Lstat(from)
		if err != nil {
			return err
		}
		if srcInfo.Mode()&os.ModeSymlink != 0 {
			return errors.New("cannot set mode or modification time on a symbolic link")
		}
		if mtimeUnixNano != 0 {
			mtime := time.Unix(0, mtimeUnixNano)
			if err := os.Chtimes(from, mtime, mtime); err != nil {
				return err
			}
		}
		if perm != 0 {
			if err := os.Chmod(from, perm); err != nil {
				return err
			}
		}
	}
	if replace {
		if err := fsutil.ReplaceFile(from, to); err != nil {
			return err
		}
		fsutil.SyncDir(filepath.Dir(to))
		return nil
	}
	return os.Rename(from, to)
}
