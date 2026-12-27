package gitops

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/dev/gitops/gitref"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// DiffSearchTimeout caps a single cross-file diff search invocation.
const DiffSearchTimeout = 5 * time.Second

// DiffSearchRequest configures a cross-file diff search in a repository.
type DiffSearchRequest struct {
	Query        string
	Scope        string // uncommitted, latest_turn, commit, branch
	Base         string
	WorktreeBase string
	Commit       string
	Checkpoint   string
	SnapshotTree string // optional precomputed worktree snapshot tree T for latest_turn
	PathPrefix   string // optional literal repo-relative subfolder restriction
	MaxMatches   int
}

// subfolderPrefix returns the repo-relative slash path from top to root when
// root is a proper subdirectory of top (after symlink resolution), or "" when
// root is top itself.
func subfolderPrefix(top, root string) string {
	realTop, err1 := filepath.EvalSymlinks(top)
	if err1 != nil {
		realTop = filepath.Clean(top)
	}
	realRoot, err2 := filepath.EvalSymlinks(root)
	if err2 != nil {
		realRoot = filepath.Clean(root)
	}
	if realTop == realRoot {
		return ""
	}
	rel, err := filepath.Rel(realTop, realRoot)
	if err != nil || rel == "." || !filepath.IsLocal(rel) {
		return ""
	}
	return filepath.ToSlash(rel)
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
	ctx, cancel := context.WithTimeout(ctx, DiffSearchTimeout)
	defer cancel()

	top, err := worktreeTop(ctx, root)
	if err != nil {
		return nil, err
	}

	pathPrefix := strings.TrimSpace(req.PathPrefix)
	if pathPrefix == "" {
		pathPrefix = subfolderPrefix(top, root)
	}
	if err := inWorkTree(pathPrefix); err != nil {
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
	if pathPrefix != "" {
		hardenedPrefix = append(hardenedPrefix, "--literal-pathspecs")
	}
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
		oldRev        string
		newRev        string // empty means live worktree side
		checkWorktree bool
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
		oldRev = baseRef
		checkWorktree = true

	case protocol.DiffScopeLatestTurn:
		cp := strings.TrimSpace(req.Checkpoint)
		if err := checkHash(cp); err != nil {
			return nil, fmt.Errorf("invalid checkpoint: %w", err)
		}
		checkpoint = cp
		baseTree := comparisonBaseline(ctx, top, cp)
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
		args = append(args, baseTree, snapTree)
		oldRev = baseTree
		checkWorktree = true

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
		oldRev = parent
		newRev = hash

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
				DiffScope:      scope,
				ResolvedBase:   resolvedBase,
				DisabledReason: res.DisabledReason,
			}, nil
		}
		mb, err := mergeBase(ctx, top, res.CompareRef)
		if err != nil {
			return &protocol.GitDiffSearchResult{
				DiffScope:      scope,
				ResolvedBase:   resolvedBase,
				DisabledReason: err.Error(),
			}, nil
		}
		args = append(append(hardenedPrefix, "diff", "-M"), hardenedDiff...)
		args = append(args, mb)
		scanUntracked = true
		oldRev = mb
		checkWorktree = true

	default:
		return nil, fmt.Errorf("unknown diff_scope %q", scope)
	}

	if pathPrefix != "" {
		args = append(args, "--", pathPrefix)
	}

	out, err := streamGitDiffSearch(ctx, top, args, query, opts)
	if err != nil {
		return nil, err
	}

	// Mark hits in tracked files exceeding maxCounted on either preview side as
	// drawer_only so the GUI does not advertise unopenable inline jumps.
	markOversizedTrackedMatches(ctx, top, oldRev, newRev, checkWorktree, out.Matches)

	if scanUntracked {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := scanUntrackedFiles(ctx, top, pathPrefix, query, opts, &out); err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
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

// markOversizedTrackedMatches checks each unique matched path against the
// 4 MiB preview size cap on its relevant old/new sides (worktree via os.OpenRoot
// and git trees via a single batched cat-file --batch-check) and marks matches
// in oversized files as drawer_only.
func markOversizedTrackedMatches(ctx context.Context, top, oldRev, newRev string, checkWorktree bool, matches []*protocol.GitDiffSearchMatch) {
	if len(matches) == 0 || ctx.Err() != nil {
		return
	}
	type pathPair struct {
		path string
		from string
	}
	seen := map[string]pathPair{}
	order := make([]string, 0, 16)
	for _, m := range matches {
		if m.GetDrawerOnly() {
			continue
		}
		p := m.GetPath()
		if _, ok := seen[p]; !ok {
			seen[p] = pathPair{path: gitref.DiskPath(p), from: gitref.DiskPath(m.GetFrom())}
			order = append(order, p)
		}
	}
	if len(order) == 0 {
		return
	}
	oversized := map[string]bool{}
	if checkWorktree {
		if r, err := os.OpenRoot(top); err == nil {
			defer r.Close()
			for _, p := range order {
				name := filepath.FromSlash(strings.TrimPrefix(path.Clean(seen[p].path), "./"))
				if name == "" || name == "." || !filepath.IsLocal(name) {
					continue
				}
				if info, err := r.Lstat(name); err == nil && info.Mode().IsRegular() && info.Size() > maxCounted {
					oversized[p] = true
				}
			}
		}
	}

	var queries []string
	var queryPaths []string
	for _, p := range order {
		if oversized[p] {
			continue
		}
		pair := seen[p]
		if oldRev != "" && oldRev != emptyTree {
			queries = append(queries, oldRev+":"+cmp.Or(pair.from, pair.path))
			queryPaths = append(queryPaths, p)
		}
		if newRev != "" && newRev != emptyTree {
			queries = append(queries, newRev+":"+pair.path)
			queryPaths = append(queryPaths, p)
		}
	}
	if len(queries) > 0 {
		stdin := []byte(strings.Join(queries, "\n") + "\n")
		if raw, err := gitOut(ctx, top, stdin, "--no-optional-locks", "cat-file", "--batch-check=%(objectsize)"); err == nil {
			lines := bytes.Split(bytes.TrimRight(raw, "\n"), []byte("\n"))
			for i := 0; i < len(lines) && i < len(queryPaths); i++ {
				sz, err := strconv.ParseInt(strings.TrimSpace(string(lines[i])), 10, 64)
				if err == nil && sz > maxCounted {
					oversized[queryPaths[i]] = true
				}
			}
		}
	}

	if len(oversized) == 0 {
		return
	}
	for _, m := range matches {
		if oversized[m.GetPath()] {
			m.DrawerOnly = true
		}
	}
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

	out, parseErr := gitref.ParseDiffSearchStreamCtx(cmdCtx, stdout, query, opts)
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

func scanUntrackedFiles(ctx context.Context, top, pathPrefix, query string, opts gitref.DiffSearchOptions, out *gitref.DiffSearchOutput) error {
	lsArgs := []string{"--no-optional-locks"}
	if pathPrefix != "" {
		lsArgs = append(lsArgs, "--literal-pathspecs", "ls-files", "--others", "--exclude-standard", "--full-name", "-z", "--", pathPrefix)
	} else {
		lsArgs = append(lsArgs, "ls-files", "--others", "--exclude-standard", "--full-name", "-z", "--", ":/")
	}
	raw, err := gitOut(ctx, top, nil, lsArgs...)
	if err != nil {
		return cmp.Or(ctx.Err(), err)
	}
	rootHandle, err := os.OpenRoot(top)
	if err != nil {
		return err
	}
	defer rootHandle.Close()

	for p := range strings.SplitSeq(string(raw), "\x00") {
		if p == "" {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		name := filepath.FromSlash(strings.TrimPrefix(path.Clean(p), "./"))
		if name == "" || name == "." || !filepath.IsLocal(name) {
			continue
		}
		info, lerr := rootHandle.Lstat(name)
		if lerr != nil || !info.Mode().IsRegular() || info.Size() > gitref.MaxSearchFileBytes {
			continue
		}
		if out.BudgetReached {
			// Eligible untracked files remain while budget is already full.
			out.Truncated = true
			return nil
		}
		f, oerr := rootHandle.Open(name)
		if oerr != nil {
			if errors.Is(oerr, os.ErrNotExist) {
				continue
			}
			return oerr
		}
		serr := gitref.SearchUntrackedReaderCtx(ctx, p, query, f, opts, out)
		_ = f.Close()
		if serr != nil {
			return cmp.Or(ctx.Err(), serr)
		}
	}
	return ctx.Err()
}
