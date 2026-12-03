package gitops

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/dev/gitops/gitref"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// diffSearchTimeout caps a single cross-file diff search invocation.
const diffSearchTimeout = 5 * time.Second

// DiffSearchRequest configures a cross-file diff search in a repository.
type DiffSearchRequest struct {
	Query        string
	Scope        string // uncommitted, latest_turn, commit, branch
	Base         string
	WorktreeBase string
	Commit       string
	Checkpoint   string
	SnapshotTree string // optional precomputed worktree snapshot tree T for latest_turn
	MaxMatches   int
}

// SearchDiff streams a unified diff across all changed files in the requested
// diff scope and returns matching lines. It uses hardened git flags, pipe-based
// streaming, early process termination when MaxMatches is reached, and scans
// non-ignored untracked files (<= 4 MiB, non-binary) for uncommitted and branch
// scopes.
func SearchDiff(ctx context.Context, root string, req DiffSearchRequest) (*protocol.GitDiffSearchResult, error) {
	query := req.Query
	if query == "" {
		return nil, errors.New("search query is empty")
	}
	ctx, cancel := context.WithTimeout(ctx, diffSearchTimeout)
	defer cancel()

	top, err := worktreeTop(ctx, root)
	if err != nil {
		return nil, err
	}

	scope := strings.TrimSpace(req.Scope)
	if scope == "" {
		scope = protocol.DiffScopeUncommitted
	}

	opts := gitref.DiffSearchOptions{
		MaxMatches:    req.MaxMatches,
		PerFileMax:    gitref.PerFileSearchMaxMatches,
		MaxShownLines: gitref.MaxShownDiffLines,
	}

	// Hardened git flags shared across all scopes: no user diff drivers,
	// stable a/ and b/ prefixes, unquoted UTF-8 paths, ignore submodules, no locks.
	hardenedPrefix := []string{"-c", "core.quotePath=false", "--no-optional-locks"}
	hardenedDiff := []string{
		"--no-ext-diff",
		"--no-textconv",
		"--src-prefix=a/",
		"--dst-prefix=b/",
		"--ignore-submodules",
		"--no-color",
		"--unified=3",
	}

	var (
		args          []string
		scanUntracked bool
		resolvedBase  string
		checkpoint    string
	)

	switch scope {
	case protocol.DiffScopeUncommitted:
		baseRef := emptyTree
		if hasHead, err := repoHasHead(ctx, top); err == nil && hasHead {
			baseRef = "HEAD"
		}
		args = append(append(hardenedPrefix, "diff", "-M"), hardenedDiff...)
		args = append(args, baseRef)
		scanUntracked = true

	case protocol.DiffScopeLatestTurn:
		cp := strings.TrimSpace(req.Checkpoint)
		if err := checkHash(cp); err != nil {
			return nil, fmt.Errorf("invalid checkpoint: %w", err)
		}
		checkpoint = cp
		snapTree := strings.TrimSpace(req.SnapshotTree)
		if snapTree != "" {
			if err := checkHash(snapTree); err != nil {
				return nil, fmt.Errorf("invalid snapshot tree: %w", err)
			}
		} else {
			snapTree, err = WorktreeSnapshotTree(ctx, top)
			if err != nil {
				return nil, err
			}
		}
		args = append(append(hardenedPrefix, "diff-tree", "-p", "-r", "-M"), hardenedDiff...)
		args = append(args, cp, snapTree)

	case protocol.DiffScopeCommit:
		hash := strings.TrimSpace(req.Commit)
		if err := checkHash(hash); err != nil {
			return nil, fmt.Errorf("invalid commit: %w", err)
		}
		parent := emptyTree
		if pBytes, err := gitOut(ctx, top, nil, "--no-optional-locks", "rev-parse", "--verify", "-q", hash+"^"); err == nil {
			if p := strings.TrimSpace(string(pBytes)); p != "" {
				parent = p
			}
		}
		args = append(append(hardenedPrefix, "diff-tree", "-p", "-r", "-M", "--root"), hardenedDiff...)
		args = append(args, parent, hash)

	case protocol.DiffScopeBranch:
		var res BaseResolution
		if b := strings.TrimSpace(req.Base); b != "" && b != "auto" {
			res = ResolveExplicitBase(ctx, top, b)
		} else {
			res = ResolveBaseBranch(ctx, top, req.WorktreeBase)
		}
		resolvedBase = res.Base
		if res.DisabledReason != "" {
			return &protocol.GitDiffSearchResult{
				DiffScope:    scope,
				ResolvedBase: resolvedBase,
			}, nil
		}
		mb, err := mergeBase(ctx, top, res.CompareRef)
		if err != nil {
			return &protocol.GitDiffSearchResult{
				DiffScope:    scope,
				ResolvedBase: resolvedBase,
			}, nil
		}
		args = append(append(hardenedPrefix, "diff", "-M"), hardenedDiff...)
		args = append(args, mb)
		scanUntracked = true

	default:
		return nil, fmt.Errorf("unknown diff_scope %q", scope)
	}

	out, err := streamGitDiffSearch(ctx, top, args, query, opts)
	if err != nil {
		return nil, err
	}

	if scanUntracked && !out.BudgetReached && ctx.Err() == nil {
		if err := scanUntrackedFiles(ctx, top, query, opts, &out); err != nil && ctx.Err() == nil {
			// Best-effort: return tracked diff matches already collected.
		}
	}

	return &protocol.GitDiffSearchResult{
		DiffScope:    scope,
		Matches:      out.Matches,
		TotalFiles:   int32(out.TotalFiles),
		Truncated:    out.Truncated,
		ResolvedBase: resolvedBase,
		Checkpoint:   checkpoint,
	}, nil
}

func streamGitDiffSearch(ctx context.Context, root string, args []string, query string, opts gitref.DiffSearchOptions) (gitref.DiffSearchOutput, error) {
	cmdCtx, cmdCancel := context.WithCancel(ctx)
	defer cmdCancel()

	cmd := gitCommand(cmdCtx, root, nil, args)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return gitref.DiffSearchOutput{}, err
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return gitref.DiffSearchOutput{}, gitErr(err, stderr.String())
	}

	out, parseErr := gitref.ParseDiffSearchStream(stdout, query, opts)
	if out.BudgetReached {
		// Kill git early once match budget is reached.
		cmdCancel()
		_ = stdout.Close()
		_ = cmd.Wait()
		return out, nil
	}
	waitErr := cmd.Wait()
	if parseErr != nil {
		return out, cmp.Or(ctx.Err(), parseErr)
	}
	if waitErr != nil {
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		return out, gitErr(waitErr, stderr.String())
	}
	return out, nil
}

func scanUntrackedFiles(ctx context.Context, top, query string, opts gitref.DiffSearchOptions, out *gitref.DiffSearchOutput) error {
	raw, err := gitOut(ctx, top, nil, "--no-optional-locks", "ls-files", "--others", "--exclude-standard", "--full-name", "-z", "--", ":/")
	if err != nil {
		return err
	}
	for p := range strings.SplitSeq(string(raw), "\x00") {
		if p == "" {
			continue
		}
		if ctx.Err() != nil || out.BudgetReached {
			break
		}
		full := filepath.Join(top, filepath.FromSlash(p))
		info, err := os.Lstat(full)
		if err != nil || !info.Mode().IsRegular() || info.Size() > gitref.MaxSearchFileBytes {
			continue
		}
		f, err := os.Open(full)
		if err != nil {
			continue
		}
		_ = gitref.SearchUntrackedReader(p, query, f, opts, out)
		_ = f.Close()
	}
	return nil
}
