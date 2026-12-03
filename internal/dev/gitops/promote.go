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
	"slices"
	"strings"
)

const promoteRefs = makoRefs + "promote/" // refs/mako/promote/<sessionID>

// PromoteOptions configures PreparePromotion.
type PromoteOptions struct {
	SessionID  string
	Project    string
	Branch     string
	Base       string
	Trusted    HookTrust
	SetupAsync *bool
}

// PreparedPromotion is the worktree and snapshot state created by
// PreparePromotion before the daemon persists the re-rooted session and cleans
// the main checkout.
type PreparedPromotion struct {
	Made         MadeWorktree
	NewProject   string // worktree root or preserved relSubdir inside it
	RelSubdir    string // relative path from repo root to project ("." if root)
	SnapshotRef  string // refs/mako/promote/<sessionID>
	HeadSHA      string
	IndexTree    string
	WorkTree     string
	HasChanges   bool
	MovedFiles   int
	PendingSetup *PendingSetup
	Warnings     []string
}

// ValidatePromotion performs a read-only precondition check that project is in
// a git repository's main checkout and safe to promote into a worktree. Callers
// may invoke this before stopping a live agent; PreparePromotion re-validates
// under lockRepo and lockWorktree to prevent TOCTOU races.
func ValidatePromotion(ctx context.Context, project, branch, base string) error {
	repo, mainGitDir, err := resolveMainCheckout(ctx, project)
	if err != nil {
		return err
	}
	if branch != "" {
		if err := checkBranch(ctx, repo, branch); err != nil {
			return err
		}
	}
	if base != "" && strings.HasPrefix(base, "-") {
		return fmt.Errorf("%q is not a branch or commit", base)
	}
	_, err = validatePromotionLocked(ctx, repo, mainGitDir)
	return err
}

// resolveMainCheckout verifies that project lies inside the main checkout of a
// git repository (not a linked worktree) and returns the repository root and
// its absolute git directory.
func resolveMainCheckout(ctx context.Context, project string) (repo, mainGitDir string, err error) {
	if strings.TrimSpace(project) == "" {
		return "", "", errors.New("session has no project directory")
	}
	top, mainRepo := WorkTree(project)
	if top == "" || mainRepo == "" {
		return "", "", errors.New("project is not inside a git repository")
	}
	if !samePath(top, mainRepo) {
		return "", "", errors.New("session is already in a linked worktree, not the main checkout")
	}
	common, err := gitOut(ctx, project, nil, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", "", fmt.Errorf("inspect git repository: %w", err)
	}
	gitDir, err := worktreeGitDir(ctx, mainRepo)
	if err != nil {
		return "", "", err
	}
	resolvedRepo := filepath.Dir(strings.TrimSpace(string(common)))
	if !samePath(resolvedRepo, mainRepo) || !samePath(Repo(project), resolvedRepo) {
		return "", "", fmt.Errorf("%s is not in the main checkout of %s", project, resolvedRepo)
	}
	return resolvedRepo, gitDir, nil
}

// validatePromotionLocked checks all promotion preconditions on the main
// checkout at repo. Returns any non-fatal warnings (e.g. submodules present).
func validatePromotionLocked(ctx context.Context, repo, mainGitDir string) ([]string, error) {
	// 1. Unborn HEAD.
	if _, err := gitOut(ctx, repo, nil, "rev-parse", "--verify", "HEAD"); err != nil {
		return nil, errors.New("cannot promote: repository has no commits yet (unborn HEAD)")
	}
	// 2. Active git operation or unmerged/conflicted index entries.
	for _, marker := range []string{"MERGE_HEAD", "REBASE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "rebase-merge", "rebase-apply"} {
		if _, err := os.Stat(filepath.Join(mainGitDir, marker)); err == nil {
			return nil, fmt.Errorf("cannot promote: a git operation is in progress (%s)", marker)
		}
	}
	if unmerged, err := gitOut(ctx, repo, nil, "ls-files", "--unmerged"); err != nil {
		return nil, fmt.Errorf("check index conflicts: %w", err)
	} else if len(bytes.TrimSpace(unmerged)) > 0 {
		return nil, errors.New("cannot promote: index has unmerged or conflicted entries")
	}
	// 3. Sparse-checkout or skip-worktree index entries.
	if sc, err := gitOut(ctx, repo, nil, "config", "--bool", "--get", "core.sparseCheckout"); err == nil && strings.TrimSpace(string(sc)) == "true" {
		return nil, errors.New("cannot promote: sparse-checkout repositories are not supported")
	}
	if lsV, err := gitOut(ctx, repo, nil, "ls-files", "-v", "-z"); err != nil {
		return nil, fmt.Errorf("check skip-worktree entries: %w", err)
	} else {
		for entry := range strings.SplitSeq(string(lsV), "\x00") {
			if len(entry) >= 2 && (entry[0] == 'S' || entry[0] == 's') {
				return nil, errors.New("cannot promote: index has skip-worktree entries")
			}
		}
	}
	// 4. Dirty submodules or staged gitlink (160000) changes.
	for _, diffArgs := range [][]string{
		{"diff", "--cached", "--raw", "-z"},
		{"diff", "--raw", "--ignore-submodules=none", "-z"},
	} {
		raw, err := gitOut(ctx, repo, nil, diffArgs...)
		if err != nil {
			return nil, fmt.Errorf("check submodule changes: %w", err)
		}
		if hasGitlinkDiff(string(raw)) {
			return nil, errors.New("cannot promote: repository has dirty or staged submodule changes")
		}
	}
	hasSubmodules, dirtySubmodule, err := checkSubmodules(ctx, repo)
	if err != nil {
		return nil, err
	}
	if dirtySubmodule {
		return nil, errors.New("cannot promote: repository has dirty or conflicted submodules")
	}
	// 5. Untracked directory containing .git (nested git repository).
	if nested, err := findUntrackedNestedGit(ctx, repo); err != nil {
		return nil, err
	} else if nested != "" {
		return nil, fmt.Errorf("cannot promote: untracked nested git repository at %s", nested)
	}

	var warnings []string
	if hasSubmodules {
		warnings = append(warnings, "Repository has submodules; initialize them in the new worktree if needed.")
	}
	return warnings, nil
}

func hasGitlinkDiff(raw string) bool {
	fields := strings.Split(raw, "\x00")
	for i := 0; i+1 < len(fields); i += 2 {
		meta := strings.Fields(strings.TrimPrefix(fields[i], ":"))
		if len(meta) >= 2 && (meta[0] == gitlinkMode || meta[1] == gitlinkMode) {
			return true
		}
	}
	return false
}

func checkSubmodules(ctx context.Context, repo string) (hasSubmodules, dirty bool, err error) {
	out, err := gitOut(ctx, repo, nil, "ls-tree", "-r", "-z", "HEAD")
	if err != nil {
		return false, false, fmt.Errorf("inspect HEAD tree: %w", err)
	}
	var gitlinks []string
	for entry := range strings.SplitSeq(string(out), "\x00") {
		if entry == "" {
			continue
		}
		meta, p, ok := strings.Cut(entry, "\t")
		if !ok {
			continue
		}
		if strings.HasPrefix(meta, gitlinkMode+" ") {
			hasSubmodules = true
			gitlinks = append(gitlinks, p)
		}
	}
	if !hasSubmodules {
		if _, statErr := os.Stat(filepath.Join(repo, ".gitmodules")); statErr == nil {
			hasSubmodules = true
		}
	}
	if !hasSubmodules {
		return false, false, nil
	}
	for _, p := range gitlinks {
		subDir := filepath.Join(repo, filepath.FromSlash(p))
		if _, statErr := os.Stat(filepath.Join(subDir, ".git")); statErr != nil {
			continue // uninitialized submodule is allowed (reported via warning)
		}
		st, stErr := gitOut(ctx, subDir, nil, "status", "--porcelain=v1", "-z")
		if stErr != nil {
			return true, true, nil
		}
		if len(st) > 0 {
			return true, true, nil
		}
	}
	return true, false, nil
}

func findUntrackedNestedGit(ctx context.Context, repo string) (string, error) {
	out, err := gitOut(ctx, repo, nil, "status", "--porcelain=v1", "-z", "--untracked-files=all")
	if err != nil {
		return "", fmt.Errorf("check untracked files: %w", err)
	}
	records := strings.Split(string(out), "\x00")
	for i := 0; i < len(records); i++ {
		r := records[i]
		if len(r) < 4 {
			continue
		}
		xy, p := r[:2], r[3:]
		if xy[0] == 'R' || xy[0] == 'C' {
			i++
			continue
		}
		if xy != "??" {
			continue
		}
		clean := strings.TrimSuffix(p, "/")
		if strings.HasSuffix(p, "/") {
			if _, err := os.Lstat(filepath.Join(repo, filepath.FromSlash(clean), ".git")); err == nil {
				return clean, nil
			}
		}
		if dotGitPath(clean) {
			return clean, nil
		}
	}
	return "", nil
}

// captureWorkTreeSHA captures the working tree (tracked + non-ignored
// untracked files) of root into a tree object using a temporary index without
// touching the real index.
func captureWorkTreeSHA(ctx context.Context, root, gitDir string) (string, error) {
	index, done, err := tempIndex()
	if err != nil {
		return "", err
	}
	defer done()
	if err := copyFile(filepath.Join(gitDir, "index"), index); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("copy index: %w", err)
	}
	env := checkpointEnv(index)
	if _, err := gitEnvOut(ctx, root, env, nil, "add", "-A"); err != nil {
		return "", fmt.Errorf("snapshot add: %w", cmp.Or(ctx.Err(), err))
	}
	tree, err := gitEnvOut(ctx, root, env, nil, "write-tree")
	if err != nil {
		return "", fmt.Errorf("snapshot write-tree: %w", cmp.Or(ctx.Err(), err))
	}
	sha := strings.TrimSpace(string(tree))
	if err := checkHash(sha); err != nil {
		return "", fmt.Errorf("snapshot write-tree: %w", err)
	}
	return sha, nil
}

// PreparePromotion creates a new worktree from project's main checkout,
// atomically transfers the main checkout's staged, unstaged, and untracked
// changes via durable snapshot commits pinned under refs/mako/promote/<sid>,
// verifies transfer integrity, runs bootstrapPaths and relSubdir creation,
// and runs or defers setup_cmd. Main checkout is NOT modified here.
func PreparePromotion(ctx context.Context, opts PromoteOptions) (PreparedPromotion, error) {
	sid := sessionRefPart(opts.SessionID)
	if sid == "" {
		return PreparedPromotion{}, errors.New("promote: invalid session ID")
	}
	repo, mainGitDir, err := resolveMainCheckout(ctx, opts.Project)
	if err != nil {
		return PreparedPromotion{}, err
	}
	branch := strings.TrimSpace(opts.Branch)
	if branch != "" {
		if err := checkBranch(ctx, repo, branch); err != nil {
			return PreparedPromotion{}, err
		}
	}
	base := strings.TrimSpace(opts.Base)
	if base != "" && strings.HasPrefix(base, "-") {
		return PreparedPromotion{}, fmt.Errorf("%q is not a branch or commit", base)
	}

	// Lock ordering: lockRepo -> lockWorktree -> (optional) lockRepoHooks.
	unlockRepo, err := lockRepo(ctx, repo)
	if err != nil {
		return PreparedPromotion{}, err
	}
	defer unlockRepo()
	unlockWT := lockWorktree(mainGitDir)
	defer unlockWT()

	warnings, err := validatePromotionLocked(ctx, repo, mainGitDir)
	if err != nil {
		return PreparedPromotion{}, err
	}

	headOut, err := gitOut(ctx, repo, nil, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return PreparedPromotion{}, fmt.Errorf("resolve HEAD: %w", err)
	}
	headSHA := strings.TrimSpace(string(headOut))
	headTreeOut, err := gitOut(ctx, repo, nil, "rev-parse", "--verify", "HEAD^{tree}")
	if err != nil {
		return PreparedPromotion{}, fmt.Errorf("resolve HEAD tree: %w", err)
	}
	headTree := strings.TrimSpace(string(headTreeOut))

	// Detached HEAD yields "" for localBranch so Worktree.Base stays "".
	curBranch := localBranch(ctx, repo, "HEAD")
	fromBase := cmp.Or(base, curBranch)

	// Capture index tree I and working-tree commit W before touching anything.
	idxOut, err := gitOut(ctx, repo, nil, "write-tree")
	if err != nil {
		return PreparedPromotion{}, fmt.Errorf("capture index tree: %w", err)
	}
	indexTree := strings.TrimSpace(string(idxOut))
	if err := checkHash(indexTree); err != nil {
		return PreparedPromotion{}, fmt.Errorf("capture index tree: %w", err)
	}

	workEntry, err := captureCommit(ctx, repo, mainGitDir, Checkpoint{Kind: CheckpointPreRestore})
	if err != nil {
		return PreparedPromotion{}, fmt.Errorf("capture working tree snapshot: %w", err)
	}
	wTreeOut, err := gitOut(ctx, repo, nil, "rev-parse", "--verify", workEntry.Commit+"^{tree}")
	if err != nil {
		return PreparedPromotion{}, fmt.Errorf("resolve snapshot tree: %w", err)
	}
	workTree := strings.TrimSpace(string(wTreeOut))

	snapshotRef := promoteRefs + sid
	if _, err := gitOut(ctx, repo, nil, "update-ref", snapshotRef, workEntry.Commit); err != nil {
		return PreparedPromotion{}, fmt.Errorf("pin promotion snapshot: %w", err)
	}
	rollback := func(wtPath, createdBranch string) {
		rollbackWorktreeLocked(ctx, repo, wtPath, createdBranch)
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
		defer cancel()
		_, _ = gitOut(rctx, repo, nil, "update-ref", "-d", snapshotRef)
	}

	cfg, err := LoadWorktreeConfig(repo)
	if err != nil {
		rollback("", "")
		return PreparedPromotion{}, err
	}

	parent := filepath.Join(filepath.Dir(repo), filepath.Base(repo)+".worktrees")
	if branch == "" {
		branch, err = freeBranch(ctx, repo, parent)
		if err != nil {
			rollback("", "")
			return PreparedPromotion{}, err
		}
	}
	wtPath := filepath.Join(parent, strings.ReplaceAll(branch, "/", "-"))
	if _, err := os.Stat(wtPath); err == nil {
		rollback("", "")
		return PreparedPromotion{}, fmt.Errorf("%s already exists", wtPath)
	}

	if _, err := run(ctx, repo, nil, "worktree", "add", "-b", branch, "--", wtPath, headSHA); err != nil {
		rollback("", "")
		return PreparedPromotion{}, err
	}

	hasChanges := headTree != workTree || headTree != indexTree
	movedFiles := 0
	if hasChanges {
		movedFiles = countTreeDiffFiles(ctx, repo, headTree, workTree, indexTree)
		if _, err := gitOut(ctx, wtPath, nil, "read-tree", "-u", "--reset", workTree); err != nil {
			rollback(wtPath, branch)
			return PreparedPromotion{}, fmt.Errorf("transfer working tree to worktree: %w", err)
		}
		if _, err := gitOut(ctx, wtPath, nil, "read-tree", indexTree); err != nil {
			rollback(wtPath, branch)
			return PreparedPromotion{}, fmt.Errorf("transfer staged index to worktree: %w", err)
		}
		// Refresh index stat cache; exit code 1 is expected when unstaged
		// changes exist between index I and working tree W.
		_, _ = gitOut(ctx, wtPath, nil, "update-index", "-q", "--refresh")

		wtGitDir, err := worktreeGitDir(ctx, wtPath)
		if err != nil {
			rollback(wtPath, branch)
			return PreparedPromotion{}, fmt.Errorf("verify transferred worktree: %w", err)
		}
		gotTree, err := captureWorkTreeSHA(ctx, wtPath, wtGitDir)
		if err != nil {
			rollback(wtPath, branch)
			return PreparedPromotion{}, fmt.Errorf("verify transferred worktree: %w", err)
		}
		if gotTree != workTree {
			rollback(wtPath, branch)
			return PreparedPromotion{}, fmt.Errorf("promotion transfer verification failed: tree %s != %s", short(gotTree), short(workTree))
		}
	}

	// Run bootstrapPaths AFTER transfer so the user's dirty/untracked files
	// win over shared_paths/copy_paths collisions automatically.
	if err := bootstrapPaths(repo, wtPath, cfg); err != nil {
		rollback(wtPath, branch)
		return PreparedPromotion{}, err
	}

	// Preserve relative subdirectory inside the new worktree.
	realRepo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		realRepo = repo
	}
	realProj, err := filepath.EvalSymlinks(opts.Project)
	if err != nil {
		realProj = opts.Project
	}
	relSubdir, err := filepath.Rel(realRepo, realProj)
	if err != nil || relSubdir == ".." || strings.HasPrefix(relSubdir, ".."+string(filepath.Separator)) {
		relSubdir = "."
	}
	newProject := wtPath
	if relSubdir != "." && relSubdir != "" {
		wtRoot, err := os.OpenRoot(wtPath)
		if err != nil {
			rollback(wtPath, branch)
			return PreparedPromotion{}, err
		}
		mkErr := wtRoot.MkdirAll(relSubdir, 0o755)
		_ = wtRoot.Close()
		if mkErr != nil {
			rollback(wtPath, branch)
			return PreparedPromotion{}, fmt.Errorf("create subdirectory %s in worktree: %w", relSubdir, mkErr)
		}
		newProject = filepath.Join(wtPath, relSubdir)
	}

	pending, skipped, err := runOrDeferSetup(ctx, repo, wtPath, branch, fromBase, cfg, opts.Trusted, opts.SetupAsync)
	if err != nil {
		rollback(wtPath, branch)
		return PreparedPromotion{}, err
	}

	made := MadeWorktree{
		Repo:         repo,
		Path:         wtPath,
		Branch:       branch,
		Base:         fromBase,
		PendingSetup: pending,
	}
	if skipped {
		made.SkippedHooks = filepath.Join(repo, filepath.FromSlash(WorktreeConfigFile))
	}
	return PreparedPromotion{
		Made:         made,
		NewProject:   newProject,
		RelSubdir:    relSubdir,
		SnapshotRef:  snapshotRef,
		HeadSHA:      headSHA,
		IndexTree:    indexTree,
		WorkTree:     workTree,
		HasChanges:   hasChanges,
		MovedFiles:   movedFiles,
		PendingSetup: pending,
		Warnings:     warnings,
	}, nil
}

func countTreeDiffFiles(ctx context.Context, repo, headTree, workTree, indexTree string) int {
	seen := map[string]struct{}{}
	for _, target := range []string{workTree, indexTree} {
		if target == headTree {
			continue
		}
		out, err := gitOut(ctx, repo, nil, "diff-tree", "-r", "--name-only", "-z", headTree, target)
		if err != nil {
			continue
		}
		for p := range strings.SplitSeq(string(out), "\x00") {
			if p != "" {
				seen[p] = struct{}{}
			}
		}
	}
	return len(seen)
}

type untrackedBlob struct {
	Path string
	Mode string
	SHA  string
}

// FinalizePromotionCleanMain cleans the main checkout after the promoted
// session has been persisted and started. It re-verifies under lockRepo +
// lockWorktree that HEAD and the working tree still match the captured
// snapshot; if main changed concurrently, main is left untouched and a
// non-fatal warning is returned. Untracked paths under .mako/worktree.toml's
// shared_paths or copy_paths are preserved as bootstrap sources.
func FinalizePromotionCleanMain(ctx context.Context, repo, snapshotRef, headSHA, indexTree, workTree string) (warning string, err error) {
	mainGitDir, err := worktreeGitDir(ctx, repo)
	if err != nil {
		return "", err
	}
	unlockRepo, err := lockRepo(ctx, repo)
	if err != nil {
		return "", err
	}
	defer unlockRepo()
	unlockWT := lockWorktree(mainGitDir)
	defer unlockWT()

	defer func() {
		if snapshotRef != "" {
			rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
			defer cancel()
			_, _ = gitOut(rctx, repo, nil, "update-ref", "-d", snapshotRef)
		}
	}()

	curHeadOut, err := gitOut(ctx, repo, nil, "rev-parse", "--verify", "HEAD")
	if err != nil || strings.TrimSpace(string(curHeadOut)) != headSHA {
		return "Changes were copied to the worktree, but main checkout changed concurrently and was left untouched.", nil
	}
	curTree, err := captureWorkTreeSHA(ctx, repo, mainGitDir)
	if err != nil || curTree != workTree {
		return "Changes were copied to the worktree, but main checkout changed concurrently and was left untouched.", nil
	}

	headTreeOut, err := gitOut(ctx, repo, nil, "rev-parse", "--verify", headSHA+"^{tree}")
	if err != nil {
		return "", fmt.Errorf("resolve HEAD tree: %w", err)
	}
	headTree := strings.TrimSpace(string(headTreeOut))

	// Identify untracked files in W \ (HEAD U I) BEFORE reset --hard HEAD.
	untracked, err := untrackedBlobs(ctx, repo, headTree, indexTree, workTree)
	if err != nil {
		return "", err
	}
	cfg, _ := LoadWorktreeConfig(repo)
	protected := protectedBootstrapPrefixes(cfg)

	if _, err := gitOut(ctx, repo, nil, "reset", "--hard", "HEAD"); err != nil {
		return "", fmt.Errorf("reset main checkout: %w", err)
	}

	if len(untracked) == 0 {
		return "", nil
	}
	mainRoot, err := os.OpenRoot(repo)
	if err != nil {
		return "", err
	}
	defer mainRoot.Close()

	for _, u := range untracked {
		if isProtectedPath(u.Path, protected) {
			continue
		}
		if !matchesSnapshotBlob(ctx, repo, mainRoot, u) {
			continue
		}
		native := filepath.FromSlash(u.Path)
		if err := mainRoot.Remove(native); err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("remove promoted untracked file %s: %w", u.Path, err)
		}
		removeEmptyParents(mainRoot, u.Path)
	}
	return "", nil
}

func untrackedBlobs(ctx context.Context, repo, headTree, indexTree, workTree string) ([]untrackedBlob, error) {
	idxNamesOut, err := gitOut(ctx, repo, nil, "ls-tree", "-r", "-z", "--name-only", indexTree)
	if err != nil {
		return nil, fmt.Errorf("list index tree: %w", err)
	}
	inIndex := map[string]bool{}
	for p := range strings.SplitSeq(string(idxNamesOut), "\x00") {
		if p != "" {
			inIndex[p] = true
		}
	}
	diffOut, err := gitOut(ctx, repo, nil, "diff-tree", "-r", "-z", "--no-renames", "--diff-filter=A", "--raw", headTree, workTree)
	if err != nil {
		return nil, fmt.Errorf("diff untracked snapshot: %w", err)
	}
	var out []untrackedBlob
	fields := strings.Split(string(diffOut), "\x00")
	for i := 0; i+1 < len(fields); i += 2 {
		meta, p := strings.Fields(strings.TrimPrefix(fields[i], ":")), fields[i+1]
		if len(meta) != 5 || p == "" || inWorkTree(p) != nil || hasDotGitSegment(p) {
			continue
		}
		if inIndex[p] || meta[1] == gitlinkMode {
			continue
		}
		out = append(out, untrackedBlob{Path: p, Mode: meta[1], SHA: meta[3]})
	}
	return out, nil
}

func protectedBootstrapPrefixes(cfg WorktreeConfig) []string {
	var out []string
	for _, raw := range append(slices.Clone(cfg.SharedPaths), cfg.CopyPaths...) {
		if rel, err := cleanWorktreeRelPath(raw); err == nil {
			out = append(out, filepath.ToSlash(rel))
		}
	}
	return out
}

func isProtectedPath(p string, protected []string) bool {
	p = path.Clean(p)
	for _, pref := range protected {
		if p == pref || strings.HasPrefix(p, pref+"/") {
			return true
		}
	}
	return false
}

func matchesSnapshotBlob(ctx context.Context, repo string, mainRoot *os.Root, u untrackedBlob) bool {
	native := filepath.FromSlash(u.Path)
	info, err := mainRoot.Lstat(native)
	if err != nil {
		return false
	}
	if u.Mode == "120000" {
		if info.Mode()&os.ModeSymlink == 0 {
			return false
		}
		target, err := mainRoot.Readlink(native)
		if err != nil {
			return false
		}
		blob, err := gitOut(ctx, repo, nil, "cat-file", "blob", u.SHA)
		return err == nil && string(blob) == target
	}
	if !info.Mode().IsRegular() {
		return false
	}
	hashOut, err := gitOut(ctx, repo, nil, "hash-object", "--", u.Path)
	return err == nil && strings.TrimSpace(string(hashOut)) == u.SHA
}

// CleanupPromotionRef removes a promotion snapshot ref from repo.
func CleanupPromotionRef(ctx context.Context, repo, snapshotRef string) {
	if repo == "" || snapshotRef == "" {
		return
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
	defer cancel()
	_, _ = gitOut(rctx, repo, nil, "update-ref", "-d", snapshotRef)
}

// RollbackPromotionWorktree removes a worktree and branch created during a
// failed promotion along with its snapshot ref.
func RollbackPromotionWorktree(ctx context.Context, repo, wtPath, branch, snapshotRef string) {
	if repo == "" {
		return
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
	defer cancel()
	unlock, err := lockRepo(rctx, repo)
	if err != nil {
		return
	}
	defer unlock()
	rollbackWorktreeLocked(rctx, repo, wtPath, branch)
	if snapshotRef != "" {
		_, _ = gitOut(rctx, repo, nil, "update-ref", "-d", snapshotRef)
	}
}
