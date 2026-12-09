package gitops

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

const promoteRefs = makoRefs + "promote/" // refs/mako/promote/<sessionID>/{work,index}

// PromoteOptions configures PreparePromotion.
type PromoteOptions struct {
	SessionID  string
	Project    string
	Branch     string
	Base       string
	Trusted    HookTrust
	SetupAsync *bool
	// OnBeforeCreate, if set, is called with the promotion's mark right
	// after resolving it and BEFORE creating any git refs, branches, or
	// worktrees so the caller can durably journal the intended promotion.
	OnBeforeCreate func(PromotionMark) error
}

// A PromotionMark is what a promotion journals of what it is to make,
// before it makes it: its repository, worktree, branch and snapshot refs,
// and how to know them for its own, should it be rolled back, from what
// reuses their names since: Token, which it writes into the worktree's
// administrative folder (promotionTokenFile) once it makes it, and the
// message of its branch's first reflog entry, which creates it
// (promotionReflog), at Base.
type PromotionMark struct {
	Repo, WorktreePath, Branch, SnapshotPrefix string
	Base, Token                                string
}

// promotionTokenFile, in a worktree's administrative folder, is the token
// of the promotion that made the worktree (PromotionMark.Token).
const promotionTokenFile = "mako-promotion"

// promotionReflog is the message of the reflog entry by which the
// promotion of token creates its branch: a branch deleted and made again
// since, of whatever commit, has a reflog of its own, without it.
func promotionReflog(token string) string { return "mako promotion " + token }

// PreparedPromotion is the worktree and snapshot state created by
// PreparePromotion before the daemon persists the re-rooted session and cleans
// the main checkout.
type PreparedPromotion struct {
	Made           MadeWorktree
	NewProject     string // worktree root or preserved relSubdir inside it
	RelSubdir      string // relative path from repo root to project ("." if root)
	SnapshotPrefix string // refs/mako/promote/<sessionID>
	Mark           PromotionMark
	HeadSHA        string
	HeadSymRef     string // symbolic ref (e.g. refs/heads/main) or "" when detached
	HeadTree       string
	IndexTree      string
	WorkTree       string
	WorkCommit     string
	HasChanges     bool
	MovedFiles     int
	PendingSetup   *PendingSetup
	Warnings       []string
}

// ValidatePromotion performs a read-only precondition check that project is in
// a git repository's main checkout and safe to promote into a worktree. Callers
// invoke this before stopping a live agent; PreparePromotion re-validates under
// lockRepo and lockWorktree to prevent TOCTOU races.
func ValidatePromotion(ctx context.Context, project, branch, base string) error {
	repo, mainGitDir, err := resolveMainCheckout(ctx, project)
	if err != nil {
		return err
	}
	branch = strings.TrimSpace(branch)
	if branch != "" {
		if err := checkBranch(ctx, repo, branch); err != nil {
			return err
		}
		if _, err := gitOut(ctx, repo, nil, "show-ref", "--verify", "--quiet", "refs/heads/"+branch); err == nil {
			return fmt.Errorf("branch %q already exists", branch)
		}
		parent := filepath.Join(filepath.Dir(repo), filepath.Base(repo)+".worktrees")
		wtPath := filepath.Join(parent, strings.ReplaceAll(branch, "/", "-"))
		if _, err := os.Stat(wtPath); err == nil {
			return fmt.Errorf("%s already exists", wtPath)
		}
	}
	base = strings.TrimSpace(base)
	if base != "" {
		if err := checkBranch(ctx, repo, base); err != nil {
			return err
		}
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

func activeGitOperation(ctx context.Context, repo, gitDir string) (string, error) {
	for _, marker := range []string{"MERGE_HEAD", "REBASE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "rebase-merge", "rebase-apply"} {
		if _, err := os.Stat(filepath.Join(gitDir, marker)); err == nil {
			return marker, nil
		}
	}
	unmerged, err := gitOut(ctx, repo, nil, "ls-files", "--unmerged")
	if err != nil {
		return "", fmt.Errorf("check index conflicts: %w", err)
	}
	if len(bytes.TrimSpace(unmerged)) > 0 {
		return "unmerged index entries", nil
	}
	return "", nil
}

func symbolicHeadRef(ctx context.Context, repo string) string {
	out, err := gitOut(ctx, repo, nil, "symbolic-ref", "--quiet", "HEAD")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// validatePromotionLocked checks all promotion preconditions on the main
// checkout at repo. Returns any non-fatal warnings (e.g. submodules present).
func validatePromotionLocked(ctx context.Context, repo, mainGitDir string) ([]string, error) {
	// 1. Unborn HEAD.
	if _, err := gitOut(ctx, repo, nil, "rev-parse", "--verify", "HEAD"); err != nil {
		return nil, errors.New("cannot promote: repository has no commits yet (unborn HEAD)")
	}
	// 2. Active git operation or unmerged/conflicted index entries.
	if op, err := activeGitOperation(ctx, repo, mainGitDir); err != nil {
		return nil, err
	} else if op != "" {
		return nil, fmt.Errorf("cannot promote: a git operation is in progress (%s)", op)
	}
	// 3. Sparse-checkout, skip-worktree, or assume-unchanged index entries.
	if sc, err := gitOut(ctx, repo, nil, "config", "--bool", "--get", "core.sparseCheckout"); err == nil && strings.TrimSpace(string(sc)) == "true" {
		return nil, errors.New("cannot promote: sparse-checkout repositories are not supported")
	}
	if lsV, err := gitOut(ctx, repo, nil, "ls-files", "-v", "-z"); err != nil {
		return nil, fmt.Errorf("check index flags: %w", err)
	} else {
		for entry := range strings.SplitSeq(string(lsV), "\x00") {
			if len(entry) < 2 {
				continue
			}
			switch b := entry[0]; {
			case b == 'S' || b == 's':
				return nil, errors.New("cannot promote: index has skip-worktree entries")
			case b >= 'a' && b <= 'z':
				return nil, errors.New("cannot promote: index has assume-unchanged entries")
			}
		}
	}
	// 4. Dirty submodules or staged gitlink (160000) changes.
	// --no-renames prevents two-path rename records from misaligning the NUL
	// raw diff parser, and --ignore-submodules=none overrides user git config.
	for _, diffArgs := range [][]string{
		{"diff", "--cached", "--raw", "--no-renames", "--ignore-submodules=none", "-z"},
		{"diff", "--raw", "--no-renames", "--ignore-submodules=none", "-z"},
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

func promoteRefNames(prefix string) (workRef, indexRef string) {
	prefix = strings.TrimSuffix(prefix, "/")
	return prefix + "/work", prefix + "/index"
}

// PreparePromotion creates a new worktree from project's main checkout,
// atomically transfers the main checkout's staged, unstaged, and untracked
// changes via durable snapshot commits pinned under
// refs/mako/promote/<sid>/{work,index}, verifies transfer integrity, runs
// bootstrapPaths and relSubdir creation, and runs or defers setup_cmd. Main
// checkout is NOT modified here.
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
	if base != "" {
		if err := checkBranch(ctx, repo, base); err != nil {
			return PreparedPromotion{}, err
		}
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
	headSymRef := symbolicHeadRef(ctx, repo)

	// Detached HEAD always yields Worktree.Base = "" even if -base was supplied
	// so Merge/PR actions remain hidden cleanly.
	curBranch := localBranch(ctx, repo, "HEAD")
	fromBase := ""
	if curBranch != "" {
		fromBase = cmp.Or(base, curBranch)
	}

	cfg, err := LoadWorktreeConfig(repo)
	if err != nil {
		return PreparedPromotion{}, err
	}

	parent := filepath.Join(filepath.Dir(repo), filepath.Base(repo)+".worktrees")
	if branch == "" {
		branch, err = freeBranch(ctx, repo, parent)
		if err != nil {
			return PreparedPromotion{}, err
		}
	} else {
		if _, err := gitOut(ctx, repo, nil, "show-ref", "--verify", "--quiet", "refs/heads/"+branch); err == nil {
			return PreparedPromotion{}, fmt.Errorf("branch %q already exists", branch)
		}
	}
	wtPath := filepath.Join(parent, strings.ReplaceAll(branch, "/", "-"))
	if _, err := os.Stat(wtPath); err == nil {
		return PreparedPromotion{}, fmt.Errorf("%s already exists", wtPath)
	}

	snapPrefix := promoteRefs + sid
	workRef, indexRef := promoteRefNames(snapPrefix)

	// Journal intended promotion identity BEFORE creating git refs, branch, or
	// worktree so any crash during creation/transfer/setup is recoverable.
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		return PreparedPromotion{}, err
	}
	mark := PromotionMark{Repo: repo, WorktreePath: wtPath, Branch: branch, SnapshotPrefix: snapPrefix, Base: headSHA, Token: hex.EncodeToString(token[:])}
	if opts.OnBeforeCreate != nil {
		if err := opts.OnBeforeCreate(mark); err != nil {
			return PreparedPromotion{}, fmt.Errorf("journal promotion: %w", err)
		}
	}

	// Capture index tree I and working-tree commit W before touching anything.
	idxOut, err := gitOut(ctx, repo, nil, "write-tree")
	if err != nil {
		return PreparedPromotion{}, fmt.Errorf("capture index tree: %w", err)
	}
	indexTree := strings.TrimSpace(string(idxOut))
	if err := checkHash(indexTree); err != nil {
		return PreparedPromotion{}, fmt.Errorf("capture index tree: %w", err)
	}
	indexCommitOut, err := gitEnvOut(ctx, repo, checkpointEnv(""), nil, "commit-tree", "--no-gpg-sign", indexTree, "-p", headSHA, "-m", "mako promote index")
	if err != nil {
		return PreparedPromotion{}, fmt.Errorf("commit index snapshot: %w", err)
	}
	indexCommit := strings.TrimSpace(string(indexCommitOut))

	workEntry, err := captureCommit(ctx, repo, mainGitDir, Checkpoint{Kind: CheckpointPreRestore})
	if err != nil {
		return PreparedPromotion{}, fmt.Errorf("capture working tree snapshot: %w", err)
	}
	wTreeOut, err := gitOut(ctx, repo, nil, "rev-parse", "--verify", workEntry.Commit+"^{tree}")
	if err != nil {
		return PreparedPromotion{}, fmt.Errorf("resolve snapshot tree: %w", err)
	}
	workTree := strings.TrimSpace(string(wTreeOut))

	// Pin both W and I under refs/mako/promote/<sid>/{work,index}.
	if _, err := gitOut(ctx, repo, nil, "update-ref", workRef, workEntry.Commit); err != nil {
		return PreparedPromotion{}, fmt.Errorf("pin worktree snapshot: %w", err)
	}
	if _, err := gitOut(ctx, repo, nil, "update-ref", indexRef, indexCommit); err != nil {
		_, _ = gitOut(ctx, repo, nil, "update-ref", "-d", workRef)
		return PreparedPromotion{}, fmt.Errorf("pin index snapshot: %w", err)
	}

	// What it made is taken back as a rollback after a crash would, of
	// what is still its own (rollbackPromotionLocked); its caller retries
	// it (RollbackPromotion) until it succeeds.
	rollback := func() { _ = rollbackPromotionLocked(ctx, mark, true) }

	// The branch is created, at HEAD, as this promotion's, by its first
	// reflog entry (promotionReflog), and only if no branch of its name is.
	if _, err := run(ctx, repo, nil, "update-ref", "--create-reflog", "-m", promotionReflog(mark.Token), "refs/heads/"+branch, headSHA, ""); err != nil {
		rollback()
		return PreparedPromotion{}, fmt.Errorf("create branch %s: %w", branch, err)
	}
	if _, err := run(ctx, repo, nil, "worktree", "add", "--", wtPath, branch); err != nil {
		rollback()
		return PreparedPromotion{}, err
	}
	if err := markPromotionWorktree(ctx, wtPath, mark.Token); err != nil {
		rollback()
		return PreparedPromotion{}, fmt.Errorf("mark promotion worktree: %w", err)
	}

	hasChanges := headTree != workTree || headTree != indexTree
	movedFiles := 0
	if hasChanges {
		movedFiles = countTreeDiffFiles(ctx, repo, headTree, workTree, indexTree)
		if _, err := gitOut(ctx, wtPath, nil, "read-tree", "-u", "--reset", workTree); err != nil {
			rollback()
			return PreparedPromotion{}, fmt.Errorf("transfer working tree to worktree: %w", err)
		}
		if _, err := gitOut(ctx, wtPath, nil, "read-tree", indexTree); err != nil {
			rollback()
			return PreparedPromotion{}, fmt.Errorf("transfer staged index to worktree: %w", err)
		}
		// Refresh index stat cache; exit code 1 is expected when unstaged
		// changes exist between index I and working tree W.
		_, _ = gitOut(ctx, wtPath, nil, "update-index", "-q", "--refresh")

		wtGitDir, err := worktreeGitDir(ctx, wtPath)
		if err != nil {
			rollback()
			return PreparedPromotion{}, fmt.Errorf("verify transferred worktree: %w", err)
		}
		gotTree, err := captureWorkTreeSHA(ctx, wtPath, wtGitDir)
		if err != nil {
			rollback()
			return PreparedPromotion{}, fmt.Errorf("verify transferred worktree: %w", err)
		}
		if gotTree != workTree {
			rollback()
			return PreparedPromotion{}, fmt.Errorf("promotion transfer verification failed: tree %s != %s", short(gotTree), short(workTree))
		}
	}

	// Run bootstrapPaths AFTER transfer so the user's dirty/untracked files
	// win over shared_paths/copy_paths collisions automatically.
	if err := bootstrapPaths(repo, wtPath, cfg); err != nil {
		rollback()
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
			rollback()
			return PreparedPromotion{}, err
		}
		mkErr := wtRoot.MkdirAll(relSubdir, 0o755)
		_ = wtRoot.Close()
		if mkErr != nil {
			rollback()
			return PreparedPromotion{}, fmt.Errorf("create subdirectory %s in worktree: %w", relSubdir, mkErr)
		}
		newProject = filepath.Join(wtPath, relSubdir)
	}

	pending, skipped, err := runOrDeferSetup(ctx, repo, wtPath, branch, fromBase, cfg, opts.Trusted, opts.SetupAsync)
	if err != nil {
		rollback()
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
		Made:           made,
		NewProject:     newProject,
		RelSubdir:      relSubdir,
		SnapshotPrefix: snapPrefix,
		Mark:           mark,
		HeadSHA:        headSHA,
		HeadSymRef:     headSymRef,
		HeadTree:       headTree,
		IndexTree:      indexTree,
		WorkTree:       workTree,
		WorkCommit:     workEntry.Commit,
		HasChanges:     hasChanges,
		MovedFiles:     movedFiles,
		PendingSetup:   pending,
		Warnings:       warnings,
	}, nil
}

// VerifyPromotionDestination checks that wtPath is still a registered worktree
// of repo and that every transferred path (in W vs HEAD) and the staged index
// (I) are still intact in wtPath (i.e. setup_cmd or concurrent activity did
// not overwrite, delete, or unstage any promoted user edits). Extra files added
// by bootstrapPaths or setup_cmd are permitted.
func VerifyPromotionDestination(ctx context.Context, repo, wtPath, headTree, indexTree, workTree string) error {
	if err := checkRegistered(ctx, repo, wtPath); err != nil {
		return fmt.Errorf("worktree no longer registered: %w", err)
	}
	curIdx, err := gitOut(ctx, wtPath, nil, "write-tree")
	if err != nil {
		return fmt.Errorf("read worktree index: %w", err)
	}
	if strings.TrimSpace(string(curIdx)) != indexTree {
		return errors.New("staged index in destination worktree was modified by setup or concurrently")
	}
	if headTree == workTree {
		return nil
	}
	diffOut, err := gitOut(ctx, repo, nil, "diff-tree", "-r", "-z", "--no-renames", "--raw", headTree, workTree)
	if err != nil {
		return fmt.Errorf("diff promoted paths: %w", err)
	}
	wtRoot, err := os.OpenRoot(wtPath)
	if err != nil {
		return err
	}
	defer wtRoot.Close()

	fields := strings.Split(string(diffOut), "\x00")
	for i := 0; i+1 < len(fields); i += 2 {
		meta, p := strings.Fields(strings.TrimPrefix(fields[i], ":")), fields[i+1]
		if len(meta) != 5 || p == "" || inWorkTree(p) != nil || hasDotGitSegment(p) {
			continue
		}
		if meta[0] == gitlinkMode || meta[1] == gitlinkMode {
			continue
		}
		status := meta[4]
		if status == "D" {
			if _, err := wtRoot.Lstat(filepath.FromSlash(p)); err == nil {
				return fmt.Errorf("deleted path %s reappeared in destination worktree", p)
			}
			continue
		}
		u := untrackedBlob{Path: p, Mode: meta[1], SHA: meta[3]}
		if !matchesSnapshotBlob(ctx, wtPath, wtRoot, u) {
			return fmt.Errorf("promoted path %s was modified or removed in destination worktree", p)
		}
	}
	return nil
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
// lockWorktree that HEAD, symbolic HEAD, real index I, working tree W, and git
// operation state are unchanged, preflights path obstructions so ignored files
// or protected bootstrap sources are never deleted, and performs path-scoped
// restoration instead of a whole-checkout reset --hard.
func FinalizePromotionCleanMain(ctx context.Context, repo, snapPrefix, headSHA, headSymRef, headTree, indexTree, workTree, workCommit string) (warning string, err error) {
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

	// 1. Verify git op state, HEAD, symbolic HEAD, real index I, and working tree W.
	if op, opErr := activeGitOperation(ctx, repo, mainGitDir); opErr != nil || op != "" {
		_ = cleanupPromotionRefsLocked(ctx, repo, snapPrefix)
		return "Changes were copied to the worktree, but main checkout changed concurrently and was left untouched.", nil
	}
	curHeadOut, err := gitOut(ctx, repo, nil, "rev-parse", "--verify", "HEAD")
	if err != nil || strings.TrimSpace(string(curHeadOut)) != headSHA {
		_ = cleanupPromotionRefsLocked(ctx, repo, snapPrefix)
		return "Changes were copied to the worktree, but main checkout changed concurrently and was left untouched.", nil
	}
	if symbolicHeadRef(ctx, repo) != headSymRef {
		_ = cleanupPromotionRefsLocked(ctx, repo, snapPrefix)
		return "Changes were copied to the worktree, but main checkout changed concurrently and was left untouched.", nil
	}
	curIdxOut, err := gitOut(ctx, repo, nil, "write-tree")
	if err != nil || strings.TrimSpace(string(curIdxOut)) != indexTree {
		_ = cleanupPromotionRefsLocked(ctx, repo, snapPrefix)
		return "Changes were copied to the worktree, but main checkout changed concurrently and was left untouched.", nil
	}
	curTree, err := captureWorkTreeSHA(ctx, repo, mainGitDir)
	if err != nil || curTree != workTree {
		_ = cleanupPromotionRefsLocked(ctx, repo, snapPrefix)
		return "Changes were copied to the worktree, but main checkout changed concurrently and was left untouched.", nil
	}

	// 2. Compute exact path-scoped changes from W -> HEAD and preflight
	// obstructions (such as a tracked file replaced by a directory containing
	// ignored files, or a protected bootstrap source obstructing a tracked path).
	changes, err := restoreChanges(ctx, repo, workCommit, headSHA)
	if err != nil {
		return "", err
	}
	cfg, _ := LoadWorktreeConfig(repo)
	protected := protectedBootstrapPrefixes(cfg)

	mainRoot, err := os.OpenRoot(repo)
	if err != nil {
		return "", err
	}
	defer mainRoot.Close()

	// Map W blobs for every path scheduled for removal so we verify blob
	// equality immediately before unlinking.
	removeBlobs, err := workTreeBlobs(ctx, repo, workTree)
	if err != nil {
		return "", err
	}

	removed := map[string]bool{}
	var removePaths []string
	var writePaths []string
	for _, c := range changes {
		if c.Remove {
			if isProtectedPath(c.Path, protected) {
				continue
			}
			removed[c.Path] = true
			removePaths = append(removePaths, c.Path)
		} else {
			if isProtectedPath(c.Path, protected) {
				_ = cleanupPromotionRefsLocked(ctx, repo, snapPrefix)
				return "Changes were copied to the worktree, but main checkout contains protected bootstrap paths obstructing cleanup and was left untouched.", nil
			}
			writePaths = append(writePaths, c.Path)
		}
	}
	for _, c := range changes {
		if !c.Remove {
			if err := restorable(mainRoot, c, removed); err != nil {
				_ = cleanupPromotionRefsLocked(ctx, repo, snapPrefix)
				return "Changes were copied to the worktree, but main checkout contains local ignored files obstructing cleanup and was left untouched.", nil
			}
		}
	}

	// 3. Path-scoped cleanup: remove verified added/untracked paths (never
	// protected bootstrap sources), restore modified/deleted tracked paths from
	// HEAD via temp index, then reset the real index to HEAD.
	for _, p := range removePaths {
		u, ok := removeBlobs[p]
		if !ok || !matchesSnapshotBlob(ctx, repo, mainRoot, u) {
			continue
		}
		native := filepath.FromSlash(p)
		if err := mainRoot.Remove(native); err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("remove promoted file %s: %w", p, err)
		}
		removeEmptyParents(mainRoot, p)
	}
	if len(writePaths) > 0 {
		idx, done, err := tempIndex()
		if err != nil {
			return "", err
		}
		defer done()
		env := checkpointEnv(idx)
		if _, err := gitEnvOut(ctx, repo, env, nil, "read-tree", headSHA); err != nil {
			return "", fmt.Errorf("restore main read-tree: %w", err)
		}
		if _, err := gitEnvOut(ctx, repo, env, []byte(strings.Join(writePaths, "\x00")+"\x00"), "checkout-index", "-f", "-z", "--stdin"); err != nil {
			return "", fmt.Errorf("restore main checkout-index: %w", err)
		}
	}
	if _, err := gitOut(ctx, repo, nil, "read-tree", headTree); err != nil {
		return "", fmt.Errorf("reset main index: %w", err)
	}
	_, _ = gitOut(ctx, repo, nil, "update-index", "-q", "--refresh")

	_ = cleanupPromotionRefsLocked(ctx, repo, snapPrefix)
	return "", nil
}

func workTreeBlobs(ctx context.Context, repo, workTree string) (map[string]untrackedBlob, error) {
	out, err := gitOut(ctx, repo, nil, "ls-tree", "-r", "-z", workTree)
	if err != nil {
		return nil, fmt.Errorf("list worktree snapshot: %w", err)
	}
	res := map[string]untrackedBlob{}
	for entry := range strings.SplitSeq(string(out), "\x00") {
		if entry == "" {
			continue
		}
		metaStr, p, ok := strings.Cut(entry, "\t")
		if !ok || p == "" {
			continue
		}
		meta := strings.Fields(metaStr)
		if len(meta) != 3 {
			continue
		}
		res[p] = untrackedBlob{Path: p, Mode: meta[0], SHA: meta[2]}
	}
	return res, nil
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

func matchesSnapshotBlob(ctx context.Context, repo string, root *os.Root, u untrackedBlob) bool {
	native := filepath.FromSlash(u.Path)
	info, err := root.Lstat(native)
	if err != nil {
		return false
	}
	if u.Mode == "120000" {
		if info.Mode()&os.ModeSymlink == 0 {
			return false
		}
		target, err := root.Readlink(native)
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

func cleanupPromotionRefsLocked(ctx context.Context, repo, snapPrefix string) error {
	if repo == "" || snapPrefix == "" {
		return nil
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
	defer cancel()
	workRef, indexRef := promoteRefNames(snapPrefix)
	var firstErr error
	for _, ref := range []string{workRef, indexRef, snapPrefix} {
		if _, err := gitOut(rctx, repo, nil, "show-ref", "--verify", "--quiet", ref); err != nil {
			continue
		}
		if _, err := gitOut(rctx, repo, nil, "update-ref", "-d", ref); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// CleanupPromotionRef removes a promotion's snapshot refs from repo.
func CleanupPromotionRef(ctx context.Context, repo, snapPrefix string) error {
	if repo == "" || snapPrefix == "" {
		return nil
	}
	return cleanupPromotionRefsLocked(ctx, repo, snapPrefix)
}

// markPromotionWorktree writes token into the administrative folder of
// the worktree at wtPath, which is removed with it.
func markPromotionWorktree(ctx context.Context, wtPath, token string) error {
	gitDir, err := worktreeGitDir(ctx, wtPath)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(gitDir, promotionTokenFile), []byte(token), 0o600)
}

// promotionMarked reports whether the worktree at wtPath is the one the
// promotion of token made.
func promotionMarked(ctx context.Context, wtPath, token string) bool {
	if token == "" {
		return false
	}
	gitDir, err := worktreeGitDir(ctx, wtPath)
	if err != nil {
		return false
	}
	got, err := os.ReadFile(filepath.Join(gitDir, promotionTokenFile))
	return err == nil && string(got) == token
}

// branchCheckedOut reports whether a work tree of repo has branch checked
// out (or whether that cannot be told).
func branchCheckedOut(ctx context.Context, repo, branch string) bool {
	out, err := gitOut(ctx, repo, nil, "worktree", "list", "--porcelain")
	if err != nil {
		return true
	}
	for line := range strings.Lines(string(out)) {
		if strings.TrimRight(line, "\r\n") == "branch refs/heads/"+branch {
			return true
		}
	}
	return false
}

// promotionBranch reports whether branch m.Branch is the one the promotion
// of m created: its reflog begins with the promotion's creation of it.
func promotionBranch(ctx context.Context, m PromotionMark) bool {
	if m.Token == "" || m.Branch == "" {
		return false
	}
	out, err := gitOut(ctx, m.Repo, nil, "reflog", "show", "--format=%gs", "refs/heads/"+m.Branch)
	if err != nil {
		return false
	}
	lines := strings.Split(strings.TrimRight(string(out), "\r\n"), "\n")
	return strings.TrimSpace(lines[len(lines)-1]) == promotionReflog(m.Token)
}

// RollbackPromotion takes back what the promotion of m made, right after
// it made it, as the promotion fails (rollbackPromotionLocked with force):
// its worktree, with the changes it moved there from the main checkout,
// which still has them. It returns an error while anything of the
// promotion's own is left that a retry would remove.
func RollbackPromotion(ctx context.Context, m PromotionMark) error {
	return withRepoLock(ctx, m, true)
}

// RecoverPromotion takes back, as a boot recovers it after a crash, what is
// still certainly the promotion of m's own, and nothing that may be the
// user's work (rollbackPromotionLocked without force): its worktree only if
// it has no changes, which git refuses to remove otherwise; its branch
// not at all. It returns an error while the promotion's own worktree is
// left, which a boot retries.
func RecoverPromotion(ctx context.Context, m PromotionMark) error {
	return withRepoLock(ctx, m, false)
}

func withRepoLock(ctx context.Context, m PromotionMark, force bool) error {
	if m.Repo == "" {
		return nil
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
	defer cancel()
	unlock, err := lockRepo(rctx, m.Repo)
	if err != nil {
		return err
	}
	defer unlock()
	return rollbackPromotionLocked(rctx, m, force)
}

// rollbackPromotionLocked removes what of the promotion of m is its own,
// as far as it can know it, and leaves all else as it is:
//
//   - its worktree, if it has the promotion's token, with "git worktree
//     remove": forced (force), its changes with it, as a promotion takes
//     back the worktree it just made; else as git removes a worktree
//     without changes, untracked files or a lock, and only such;
//   - its branch, only with force, and only if it is still the one the
//     promotion created (promotionBranch), at its base, checked out
//     nowhere, deleted only if it is still at its base as it is deleted
//     (git update-ref -d with the old value): one it was never, or no
//     longer, the promotion's own, or that has commits since, is the user's;
//   - its snapshot refs.
//
// A mark without a token has its refs removed, and nothing else, which it
// cannot know for its own. It returns an error while the promotion's
// worktree is left, or its refs could not be removed.
func rollbackPromotionLocked(ctx context.Context, m PromotionMark, force bool) error {
	var firstErr error
	if m.WorktreePath != "" && promotionMarked(ctx, m.WorktreePath, m.Token) {
		args := []string{"worktree", "remove"}
		if force {
			args = append(args, "--force")
		}
		if _, err := run(ctx, m.Repo, nil, append(args, "--", m.WorktreePath)...); err != nil {
			firstErr = fmt.Errorf("remove promotion worktree %s: %w", m.WorktreePath, err)
		}
	}
	if force && firstErr == nil && m.Base != "" && promotionBranch(ctx, m) && !branchCheckedOut(ctx, m.Repo, m.Branch) {
		_, _ = run(ctx, m.Repo, nil, "update-ref", "-d", "refs/heads/"+m.Branch, m.Base)
	}
	if err := cleanupPromotionRefsLocked(ctx, m.Repo, m.SnapshotPrefix); err != nil && firstErr == nil {
		firstErr = err
	}
	return firstErr
}
