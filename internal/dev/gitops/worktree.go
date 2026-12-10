package gitops

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/sys/sandbox"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A session can work in a git worktree of its own, on a branch made for it,
// so agents working on one repository at once do not write over each
// other's files. The worktree sits beside the repository, in a folder
// named after it: ../<repo>.worktrees/<branch>.

// WorktreeTimeout is how long making a worktree can take, the
// repository's setup_cmd included, which itself has two minutes: a
// front-end waits at least this long for a session that starts in one.
const WorktreeTimeout = 3 * time.Minute

// RemoveWorktreeTimeout is how long removing a worktree can take, the
// repository's teardown_cmd included, which itself has two minutes and
// leaves removeReserve of what is left to git: a front-end, or a daemon
// answering one, gives a removal at least this long.
const RemoveWorktreeTimeout = 3 * time.Minute

// removeReserve is what a removal keeps of its time for git once the
// teardown_cmd ran, so that a teardown_cmd that runs out of time, which
// does not stop the removal, does not leave git none.
const removeReserve = 30 * time.Second

// rollbackTimeout is how long undoing a worktree that failed to bootstrap
// can take, even after the request it was made for ended.
const rollbackTimeout = 30 * time.Second

// repoLocks holds a token for each repository while a worktree of it is
// made or removed, so one is made or removed at a time: the bootstraps of
// two could fight over the paths they share with the repository, as two
// setup_cmds installing into one shared node_modules would, and two could
// pick one free name.
var repoLocks sync.Map // the repository's path, links resolved: chan struct{}

// lockRepo waits for the repository at repo to be the caller's to make or
// remove a worktree of, or for ctx to end; unlock gives it back.
func lockRepo(ctx context.Context, repo string) (unlock func(), err error) {
	key := repo
	if real, err := filepath.EvalSymlinks(repo); err == nil {
		key = real
	}
	v, _ := repoLocks.LoadOrStore(key, make(chan struct{}, 1))
	token := v.(chan struct{})
	select {
	case token <- struct{}{}:
		return func() { <-token }, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("waiting for another worktree of %s to be made or removed: %w", repo, ctx.Err())
	}
}

// NewWorktree is a worktree for AddWorktree to make.
type NewWorktree struct {
	// Branch is the new branch; "" names one after Suggest (if provided and
	// valid) or after the repository and a short random ID, such as mako-k3x9q2.
	Branch string
	// Suggest is an optional lowercase kebab-case slug hint used when Branch is
	// empty. Collision resolution runs under lockRepo: Suggest, then
	// Suggest-<shortID>, checking both git refs and worktree directory path,
	// falling back to freeBranch when invalid or exhausted.
	Suggest string
	// Start is the branch or commit it starts at; "" for the repository's
	// base_ref, or without one dir's HEAD.
	Start string
	// Base is the branch the caller records as the one it came off, as a
	// session's worktree does; "" for the one MadeWorktree.Base works out.
	// The setup_cmd is told of it as the teardown_cmd is later.
	Base string
	// Trusted says whether the repository's setup_cmd may run; nil runs
	// none.
	Trusted HookTrust
	// SetupAsync optionally overrides .mako/worktree.toml's setup_async.
	// Nil honors the repo config; *false forces synchronous setup_cmd
	// completion before AddWorktree returns.
	SetupAsync *bool
}

// MadeWorktree is the worktree AddWorktree made.
type MadeWorktree struct {
	Repo   string // the repository's main work tree
	Path   string
	Branch string
	// Start is the branch or commit it started at, as NewWorktree or the
	// repository's base_ref named it; "" for dir's HEAD.
	Start string
	// Base is the local branch it came off, which it merges into and
	// opens its pull request against: NewWorktree's Base; or Start's,
	// origin/main's being main; or, for a commit or tag, or no Start, the
	// branch dir has checked out. "" when there is none.
	Base string
	// SkippedHooks is the repository's command file, as an absolute path,
	// whose setup_cmd did not run because the user does not trust it as it
	// reads; "" when none was skipped.
	SkippedHooks string
	// PendingSetup is set when setup_cmd was deferred for asynchronous
	// execution (setup_async = true).
	PendingSetup *PendingSetup
	// Token is the 128-bit ownership token written into the worktree's Git
	// administrative directory and branch creation reflog.
	Token string
	// BaseOID is the commit hash at which Branch was created.
	BaseOID string
	// BootstrapFiles records slash-separated relPaths created by bootstrapPaths
	// mapped to their canonical digest ("sha256:<hex>" or "symlink:<target>").
	BootstrapFiles map[string]string
}

// WorktreePreservedError is returned by AddWorktree when bootstrap or setup_cmd
// failed AFTER creating the worktree and Move-Then-Verify Retire refused to
// delete the worktree (for example because setup_cmd created a .gitignore'd
// file such as .env). Callers can inspect Made to record a PromoOrphaned
// leftover entry.
type WorktreePreservedError struct {
	Made      MadeWorktree
	Err       error
	RetireErr error
}

func (e *WorktreePreservedError) Error() string {
	if e == nil || e.Err == nil {
		return ""
	}
	return e.Err.Error()
}

func (e *WorktreePreservedError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// AddWorktree makes a worktree on a new branch in the repository dir is
// in, beside its main work tree, and bootstraps it as the repository's
// .mako/worktree.toml says.
func AddWorktree(ctx context.Context, dir string, w NewWorktree) (MadeWorktree, error) {
	branch, base := w.Branch, w.Start
	if branch != "" {
		if err := checkBranch(ctx, dir, branch); err != nil {
			return MadeWorktree{}, err
		}
	}
	if base != "" && strings.HasPrefix(base, "-") {
		return MadeWorktree{}, fmt.Errorf("%q is not a branch or commit", base)
	}
	// The main work tree, even from inside another worktree.
	common, err := gitOut(ctx, dir, nil, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return MadeWorktree{}, err
	}
	repo := filepath.Dir(strings.TrimSpace(string(common)))
	// git follows a .git file wherever it points, but a folder whose .git
	// points into a repository that does not list it as a worktree is a
	// repository of its own (Repo), not that one: its worktree would run
	// that repository's trusted setup_cmd for whoever wrote the .git file.
	if !samePath(Repo(dir), repo) {
		return MadeWorktree{}, fmt.Errorf("%s is not in the main work tree of %s or a worktree it lists, so no worktree of it is made from there", dir, repo)
	}
	unlock, err := lockRepo(ctx, repo)
	if err != nil {
		return MadeWorktree{}, err
	}
	defer unlock()
	cfg, err := LoadWorktreeConfig(repo)
	if err != nil {
		return MadeWorktree{}, err
	}
	// What the caller names wins over what the repository's config says.
	if base == "" {
		base = strings.TrimSpace(cfg.BaseRef)
	}
	parent := filepath.Join(filepath.Dir(repo), filepath.Base(repo)+".worktrees")
	if branch == "" {
		if b, ok := resolveSuggestedBranch(ctx, repo, parent, w.Suggest); ok {
			branch = b
		} else if branch, err = freeBranch(ctx, repo, parent); err != nil {
			return MadeWorktree{}, err
		}
	}
	path := filepath.Join(parent, strings.ReplaceAll(branch, "/", "-"))
	if _, err := os.Lstat(path); err == nil {
		return MadeWorktree{}, fmt.Errorf("%s already exists", path)
	}
	startRef := cmp.Or(base, "HEAD")
	oidOut, err := gitOut(ctx, dir, nil, "rev-parse", "--verify", startRef+"^{commit}")
	if err != nil {
		return MadeWorktree{}, err
	}
	startOID := strings.TrimSpace(string(oidOut))
	if err := checkHash(startOID); err != nil {
		return MadeWorktree{}, fmt.Errorf("resolve start commit %q: %w", startRef, err)
	}
	token, err := NewPromotionToken()
	if err != nil {
		return MadeWorktree{}, err
	}
	// Create the branch create-only with a single token-tagged reflog entry.
	if _, err := run(ctx, repo, nil, "update-ref", "--create-reflog", "-m", promotionReflog(token), "refs/heads/"+branch, startOID, ""); err != nil {
		return MadeWorktree{}, err
	}
	// From dir, so that without a start the worktree starts at dir's HEAD,
	// the branch it records as its base, even when dir is a worktree.
	if _, err := run(ctx, dir, nil, "worktree", "add", "--", path, branch); err != nil {
		return MadeWorktree{}, err
	}
	if err := markPromotionWorktree(ctx, path, token); err != nil {
		made := MadeWorktree{Repo: repo, Path: path, Branch: branch, Start: base, Token: token, BaseOID: startOID}
		return made, &WorktreePreservedError{Made: made, Err: fmt.Errorf("mark worktree token: %w", err)}
	}
	// The base the setup_cmd is told of is the one the worktree records,
	// which its teardown_cmd is told of in turn.
	from := cmp.Or(w.Base, localBranch(ctx, repo, base), localBranch(ctx, dir, "HEAD"))
	bootstrapFiles, pending, skipped, err := applyWorktreeBootstrap(ctx, repo, path, branch, from, cfg, w.Trusted, w.SetupAsync)
	if err != nil {
		// Same-call cleanup of a freshly created worktree uses Move-Then-Verify
		// Retire with zero dirty-file allowance: if setup_cmd created any file
		// (including .gitignore'd files like .env), Retire refuses and leaves
		// the worktree intact rather than destroying user/setup data.
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
		defer cancel()
		_, retireErr := retireLocked(rctx, RetireTarget{
			Repo:           repo,
			WorktreePath:   path,
			Branch:         branch,
			BaseOID:        startOID,
			Token:          token,
			BootstrapFiles: bootstrapFiles,
		}, RetireAllow{Branch: true})
		if retireErr != nil {
			made := MadeWorktree{
				Repo:           repo,
				Path:           path,
				Branch:         branch,
				Start:          base,
				Base:           from,
				Token:          token,
				BaseOID:        startOID,
				BootstrapFiles: bootstrapFiles,
			}
			return made, &WorktreePreservedError{Made: made, Err: err, RetireErr: retireErr}
		}
		return MadeWorktree{}, err
	}
	made := MadeWorktree{
		Repo:           repo,
		Path:           path,
		Branch:         branch,
		Start:          base,
		Base:           from,
		PendingSetup:   pending,
		Token:          token,
		BaseOID:        startOID,
		BootstrapFiles: bootstrapFiles,
	}
	if skipped {
		made.SkippedHooks = filepath.Join(repo, filepath.FromSlash(WorktreeConfigFile))
	}
	return made, nil
}

// localBranch is the local branch name ref is, or follows on a remote:
// main for main or origin/main; "" for a commit, a tag, or "".
func localBranch(ctx context.Context, repo, ref string) string {
	if ref == "" {
		return ""
	}
	out, err := gitOut(ctx, repo, nil, "rev-parse", "--symbolic-full-name", ref)
	if err != nil {
		return ""
	}
	full := strings.TrimSpace(string(out))
	if name, ok := strings.CutPrefix(full, "refs/heads/"); ok {
		return name
	}
	rest, ok := strings.CutPrefix(full, "refs/remotes/")
	if !ok {
		return ""
	}
	remotes, err := gitOut(ctx, repo, nil, "remote")
	if err != nil {
		return ""
	}
	// The longest remote it is under, as a remote's name can have a slash.
	name := ""
	for r := range strings.Lines(string(remotes)) {
		if r = strings.TrimSpace(r); r == "" {
			continue
		}
		if n, ok := strings.CutPrefix(rest, r+"/"); ok && (name == "" || len(n) < len(name)) {
			name = n
		}
	}
	if name == "HEAD" {
		return ""
	}
	return name
}

// idAlphabet is what a worktree's random ID is made of, as nanoid makes
// its IDs of an alphabet: lowercase letters and digits, which git takes in
// a branch and every file system in a folder's name, told apart even where
// case is not.
const idAlphabet = "0123456789abcdefghijklmnopqrstuvwxyz"

// idLen is how long a worktree's random ID is: 36^6, about two billion
// IDs, which a repository's worktrees do not run out of.
const idLen = 6

// shortID is a random ID of idLen characters of idAlphabet.
func shortID() string {
	b := make([]byte, idLen)
	for i := range b {
		b[i] = idAlphabet[rand.IntN(len(idAlphabet))]
	}
	return string(b)
}

// freeBranch names a new worktree's branch after repo and a short random
// ID, one no branch and no folder in parent has yet.
func freeBranch(ctx context.Context, repo, parent string) (string, error) {
	name := branchStem(filepath.Base(repo))
	for range 8 {
		b := name + "-" + shortID()
		if !branchSlotFree(ctx, repo, parent, b) {
			continue
		}
		return b, nil
	}
	return "", errors.New("no free name for the worktree's branch")
}

// branchExists reports whether local branch b collides with an existing local
// branch, an ancestor ref (e.g. "feature" blocking "feature/sub"), or a
// descendant ref (e.g. "feature/sub" blocking "feature").
func branchExists(ctx context.Context, repo, b string) bool {
	if out, err := gitOut(ctx, repo, nil, "for-each-ref", "--count=1", "refs/heads/"+b, "refs/heads/"+b+"/*"); err == nil && len(bytes.TrimSpace(out)) > 0 {
		return true
	}
	// Check ancestor prefixes in case b contains '/'.
	for i := strings.IndexByte(b, '/'); i > 0; {
		prefix := b[:i]
		if _, err := gitOut(ctx, repo, nil, "show-ref", "--verify", "--quiet", "refs/heads/"+prefix); err == nil {
			return true
		}
		next := strings.IndexByte(b[i+1:], '/')
		if next < 0 {
			break
		}
		i += 1 + next
	}
	return false
}

// branchSlotFree reports whether neither the worktree directory (including a
// dangling symlink via os.Lstat) nor a conflicting ref namespace exists for b.
func branchSlotFree(ctx context.Context, repo, parent, b string) bool {
	if _, err := os.Lstat(filepath.Join(parent, strings.ReplaceAll(b, "/", "-"))); err == nil {
		return false
	} else if !os.IsNotExist(err) {
		return false
	}
	return !branchExists(ctx, repo, b)
}

// sanitizeBranchSlug enforces a strict [a-z0-9-] slug of length 3..40 with at
// least one ASCII letter verified AFTER truncation.
func sanitizeBranchSlug(raw string) string {
	raw = strings.ToLower(strings.TrimSpace(raw))
	var b strings.Builder
	b.Grow(len(raw))
	prevDash := false
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') {
			b.WriteByte(ch)
			prevDash = false
		} else if !prevDash && b.Len() > 0 {
			b.WriteByte('-')
			prevDash = true
		}
	}
	slug := strings.Trim(b.String(), "-")
	if len(slug) > 40 {
		slug = strings.TrimRight(slug[:40], "-")
	}
	if len(slug) < 3 {
		return ""
	}
	hasLetter := false
	for i := 0; i < len(slug); i++ {
		if slug[i] >= 'a' && slug[i] <= 'z' {
			hasLetter = true
			break
		}
	}
	if !hasLetter {
		return ""
	}
	return slug
}

// resolveSuggestedBranch resolves a suggested branch slug under lockRepo,
// trying slug, then slug-<shortID>, checking both git refs and the worktree
// directory path. Returns ("", false) when suggest is invalid or exhausted.
func resolveSuggestedBranch(ctx context.Context, repo, parent, suggest string) (string, bool) {
	slug := sanitizeBranchSlug(suggest)
	if slug == "" {
		return "", false
	}
	if checkBranch(ctx, repo, slug) == nil && branchSlotFree(ctx, repo, parent, slug) {
		return slug, true
	}
	for range 8 {
		cand := slug + "-" + shortID()
		if checkBranch(ctx, repo, cand) == nil && branchSlotFree(ctx, repo, parent, cand) {
			return cand, true
		}
	}
	return "", false
}

// nonBranch is a run of what a worktree's branch does not take of its
// repository's folder name.
var nonBranch = regexp.MustCompile(`[^A-Za-z0-9_]+`)

// branchStem is a repository's folder name as a branch begins with it:
// each run of what is not a letter, a digit or _ becomes one -, and a name
// with nothing left is "worktree".
func branchStem(name string) string {
	return cmp.Or(strings.Trim(nonBranch.ReplaceAllString(name, "-"), "-"), "worktree")
}

// checkBranch refuses what is not a name a new branch can have, as it is
// written: not one git reads as another, as @{-1} for the branch checked
// out before.
func checkBranch(ctx context.Context, dir, branch string) error {
	out, err := gitOut(ctx, dir, nil, "check-ref-format", "--branch", branch)
	if err != nil || branch == "" || strings.HasPrefix(branch, "-") || strings.TrimSpace(string(out)) != branch {
		return fmt.Errorf("%q is not a branch name", branch)
	}
	return nil
}

// RemoveWorktreeOptions are how RemoveWorktree removes a worktree.
type RemoveWorktreeOptions struct {
	// Force removes the worktree with the changes it still has, and its
	// branch merged or not: what a caller does only once the user has said
	// that work may go.
	Force bool
	// Trusted says whether the repository's teardown_cmd may run; nil runs
	// none.
	Trusted HookTrust
}

// checkRegistered refuses a worktree w does not name as git has it: its
// Repo must be the main work tree of a repository, and its Path a
// worktree of it added beside it, not the main work tree itself. A
// request names them, so that the teardown_cmd of a repository the user
// trusts runs, and what its bootstrap made is taken out, only in a
// worktree of that repository.
func checkRegistered(ctx context.Context, repo, path string) error {
	out, err := gitOut(ctx, repo, nil, "worktree", "list", "--porcelain")
	if err != nil {
		return err
	}
	var trees []string
	for line := range strings.Lines(string(out)) {
		if p, ok := strings.CutPrefix(strings.TrimRight(line, "\r\n"), "worktree "); ok {
			trees = append(trees, p)
		}
	}
	if len(trees) == 0 || !samePath(trees[0], repo) {
		return fmt.Errorf("%s is not the main work tree of a repository", repo)
	}
	if !slices.ContainsFunc(trees[1:], func(p string) bool { return samePath(p, path) }) || samePath(path, repo) {
		return fmt.Errorf("%s is not a worktree of %s", path, repo)
	}
	return nil
}

// samePath reports whether a and b are one folder, however each is
// written: through links, or in another case where the file system does
// not tell cases apart. One that does not exist is no folder.
func samePath(a, b string) bool {
	fa, err := os.Stat(a)
	if err != nil {
		return false
	}
	fb, err := os.Stat(b)
	return err == nil && os.SameFile(fa, fb)
}

// PreflightRemoveWorktree performs a non-destructive validation of w before
// the caller cancels any in-flight background hooks on the worktree: it checks
// branch syntax, git worktree registration, and (unless force) whether the
// worktree has uncommitted or untracked changes.
func PreflightRemoveWorktree(ctx context.Context, w *protocol.Worktree, force bool) error {
	repo, path, branch := w.GetRepo(), w.GetPath(), w.GetBranch()
	if path == "" || repo == "" {
		return errors.New("no worktree to remove")
	}
	if branch != "" {
		if err := checkBranch(ctx, repo, branch); err != nil {
			return err
		}
	}
	if err := checkRegistered(ctx, repo, path); err != nil {
		return err
	}
	if force {
		return nil
	}
	cfg, err := LoadWorktreeConfig(repo)
	if err != nil {
		cfg = WorktreeConfig{}
	}
	_, files, err := inspectWorktreeWithMade(ctx, repo, path, cfg, nil)
	if err != nil {
		return err
	}
	if !files.Empty() {
		return &RetireRefusedError{
			WorktreePath: path,
			Files:        files,
			Reason:       formatRetireRefusedReason(path, files, RetireAllow{}),
		}
	}
	return nil
}

// RemoveWorktree removes a session's worktree, which must have no modified,
// untracked, or ignored non-bootstrap files left unless opts.Force, and its
// branch once merged, or with Force at all. It routes removal through the
// Move-Then-Verify Retire engine so `.gitignore` files (such as `.env`) are
// surfaced rather than silently deleted and external checkout replacements
// cannot be removed via path TOCTOU.
func RemoveWorktree(ctx context.Context, w *protocol.Worktree, opts RemoveWorktreeOptions) (string, error) {
	repo, path, branch := w.GetRepo(), w.GetPath(), w.GetBranch()
	if path == "" || repo == "" {
		return "", errors.New("no worktree to remove")
	}
	if branch != "" {
		if err := checkBranch(ctx, repo, branch); err != nil {
			return "", err
		}
	}
	unlock, err := lockRepo(ctx, repo)
	if err != nil {
		return "", err
	}
	defer unlock()
	if err := checkRegistered(ctx, repo, path); err != nil {
		return "", err
	}
	// A malformed config does not stop the removal: it bootstraps nothing.
	cfg, err := LoadWorktreeConfig(repo)
	if err != nil {
		cfg = WorktreeConfig{}
	}
	_, files, err := inspectWorktreeWithMade(ctx, repo, path, cfg, nil)
	if err != nil {
		return "", err
	}
	if !files.Empty() && !opts.Force {
		return "", &RetireRefusedError{
			WorktreePath: path,
			Files:        files,
			Reason:       formatRetireRefusedReason(path, files, RetireAllow{}),
		}
	}
	notice := teardownWorktree(ctx, repo, path, branch, w.GetBase(), cfg, opts.Trusted)
	allow := RetireAllow{
		Modified:  opts.Force,
		Untracked: opts.Force,
		Ignored:   opts.Force,
		Branch:    false, // User-requested branch deletion uses git branch -d/-D below.
	}
	if _, err := retireLocked(ctx, RetireTarget{Repo: repo, WorktreePath: path}, allow); err != nil {
		return "", err
	}
	out := ""
	if branch != "" {
		// Without Force, a branch with work not merged anywhere stays: -d
		// refuses it.
		more, err := run(ctx, repo, nil, "branch", pick(opts.Force, "-D", "-d"), "--", branch)
		switch {
		case err == nil:
			out = strings.TrimSpace(out + "\n" + more)
		case opts.Force:
			return out, fmt.Errorf("removed the worktree, but not its branch %s: %w", branch, err)
		}
	}
	if notice != "" {
		out = strings.TrimSpace(out + "\n" + notice)
	}
	return out, nil
}

// Merge merges a session's branch into the branch checked out in the main
// work tree, which must be the one the worktree started from.
func Merge(ctx context.Context, w *protocol.Worktree) (string, error) {
	if err := checkBranch(ctx, w.GetRepo(), w.GetBranch()); err != nil {
		return "", err
	}
	head, err := gitOut(ctx, w.GetRepo(), nil, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return "", err
	}
	if cur := strings.TrimSpace(string(head)); w.GetBase() != "" && cur != w.GetBase() {
		return "", fmt.Errorf("the repository has %s checked out, not %s; check out %s there to merge into it", cur, w.GetBase(), w.GetBase())
	}
	return run(ctx, w.GetRepo(), nil, "merge", "--no-ff", "--no-edit", w.GetBranch())
}

// mergeBase is where the work tree at root left base.
func mergeBase(ctx context.Context, root, base string) (string, error) {
	if strings.HasPrefix(base, "-") || base == "" {
		return "", fmt.Errorf("%q is not a branch or commit", base)
	}
	out, err := gitOut(ctx, root, nil, "merge-base", base, "HEAD")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// BaseStatus is the work tree's changes since it left base: its commits
// since and what it has not committed, untracked files included.
func BaseStatus(ctx context.Context, root, base string) (*protocol.GitChanges, error) {
	return BaseStatusIn(ctx, root, base, "")
}

// BaseStatusIn is BaseStatus optionally restricted to a literal repo-relative
// subfolder prefix while keeping all returned file paths repo-relative.
func BaseStatusIn(ctx context.Context, root, base, pathPrefix string) (*protocol.GitChanges, error) {
	if err := inWorkTree(pathPrefix); err != nil {
		return nil, err
	}
	top, err := worktreeTop(ctx, root)
	if err != nil {
		return nil, err
	}
	mb, err := mergeBase(ctx, top, base)
	if err != nil {
		return nil, err
	}
	diffArgs := func(format string) []string {
		args := []string{"--no-optional-locks"}
		if pathPrefix != "" {
			args = append(args, "--literal-pathspecs")
		}
		args = append(args, "diff", "-M", format, "-z", mb)
		if pathPrefix != "" {
			args = append(args, "--", pathPrefix)
		}
		return args
	}
	names, err := gitOut(ctx, top, nil, diffArgs("--name-status")...)
	if err != nil {
		return nil, err
	}
	nums, err := gitOut(ctx, top, nil, diffArgs("--numstat")...)
	if err != nil {
		return nil, err
	}
	files := treeChanges(string(names), string(nums))
	byPath := make(map[string]int, len(files))
	for i, f := range files {
		byPath[f.GetPath()] = i
	}

	lsArgs := []string{"--no-optional-locks"}
	if pathPrefix != "" {
		lsArgs = append(lsArgs, "--literal-pathspecs", "ls-files", "--others", "--exclude-standard", "--full-name", "-z", "--", pathPrefix)
	} else {
		lsArgs = append(lsArgs, "ls-files", "--others", "--exclude-standard", "--full-name", "-z", "--", ":/")
	}
	untracked, err := gitOut(ctx, top, nil, lsArgs...)
	if err == nil {
		if rootHandle, rerr := os.OpenRoot(top); rerr == nil {
			defer rootHandle.Close()
			var dropped map[int]bool
			for p := range strings.SplitSeq(string(untracked), "\x00") {
				if p == "" {
					continue
				}
				cur, eligible, ok := readEligibleUntrackedInRoot(rootHandle, p)
				if !ok {
					continue
				}
				if idx, dup := byPath[p]; dup {
					if files[idx].GetStatus() == protocol.GitDeleted {
						// Path existed at merge-base, was removed from the index,
						// and recreated untracked on disk: reconcile against mb.
						old := blob(ctx, top, mb, p)
						if eligible && old == cur {
							if dropped == nil {
								dropped = map[int]bool{}
							}
							dropped[idx] = true
						} else {
							f := &protocol.GitFile{Path: p, Status: protocol.GitModified}
							if !eligible || Binary(old) || Binary(cur) {
								f.Binary = true
							} else {
								a, rm := count(old, cur)
								f.Added, f.Removed = int64(a), int64(rm)
							}
							files[idx] = f
						}
					}
					continue
				}
				if !eligible {
					// Keep oversized/binary/non-regular untracked files consistent
					// with search eligibility so Branch status and search agree.
					continue
				}
				f := &protocol.GitFile{Path: p, Status: protocol.GitAdded, Added: int64(lineCount(cur))}
				byPath[p] = len(files)
				files = append(files, f)
			}
			if len(dropped) > 0 {
				kept := make([]*protocol.GitFile, 0, len(files)-len(dropped))
				for i, f := range files {
					if !dropped[i] {
						kept = append(kept, f)
					}
				}
				files = kept
			}
		}
	}
	slices.SortFunc(files, func(a, b *protocol.GitFile) int { return strings.Compare(a.GetPath(), b.GetPath()) })
	return &protocol.GitChanges{Root: top, Branch: Branch(top), Files: files}, nil
}

// readEligibleUntrackedInRoot applies the shared untracked eligibility policy
// (regular file confined to r, <= maxCounted bytes, non-binary). ok is false
// when the path does not exist or is a directory/outside root; eligible is
// false when the path exists on disk but is a symlink, special file, oversized,
// or binary.
func readEligibleUntrackedInRoot(r *os.Root, p string) (content string, eligible, ok bool) {
	if err := inWorkTree(p); err != nil || p == "" {
		return "", false, false
	}
	name := filepath.FromSlash(strings.TrimPrefix(path.Clean(p), "./"))
	if name == "" || name == "." || !filepath.IsLocal(name) {
		return "", false, false
	}
	info, err := r.Lstat(name)
	if err != nil || info.IsDir() {
		return "", false, false
	}
	if !info.Mode().IsRegular() || info.Size() > maxCounted {
		return "", false, true
	}
	b, err := readBoundedRegularInRoot(r, name, maxCounted)
	if err != nil {
		if errors.Is(err, errTooLarge) {
			return "", false, true
		}
		return "", false, false
	}
	if Binary(b) {
		return "", false, true
	}
	return string(b), true, true
}

// BaseDiff is one file's changes since the work tree left base.
func BaseDiff(ctx context.Context, root, base, p, from string) (*protocol.Diff, error) {
	if err := cmp.Or(inWorkTree(p), inWorkTree(from)); err != nil {
		return nil, err
	}
	top, err := worktreeTop(ctx, root)
	if err != nil {
		return nil, err
	}
	mb, err := mergeBase(ctx, top, base)
	if err != nil {
		return nil, err
	}
	old := blob(ctx, top, mb, cmp.Or(from, p))
	cur, _ := diskContent(top, p)
	out := &protocol.Diff{Path: p, DiffScope: protocol.DiffScopeBranch}
	if Binary(old) || Binary(cur) {
		out.Binary = true
		return out, nil
	}
	out.Lines, out.Truncated = unified(old, cur)
	return out, nil
}

// DiscardHunk undoes one hunk of a file's changes against HEAD: the lines
// the hunk added or changed go back to what HEAD has. The file must still
// read as the hunk says it does there, or nothing is written.
func DiscardHunk(root, p string, hunk []*protocol.DiffLine) error {
	if err := inWorkTree(p); err != nil || p == "" {
		return cmp.Or(err, errors.New("an empty path"))
	}
	clean := path.Clean(p)
	rel := filepath.FromSlash(clean)
	if clean == "." || filepath.Clean(p) == "." ||
		filepath.IsAbs(rel) || strings.HasPrefix(filepath.Clean(rel), "..") ||
		hasDotGitSegment(clean) || hasDotGitSegment(filepath.ToSlash(filepath.Clean(rel))) {
		return fmt.Errorf("%q is not a file in the work tree", p)
	}
	var cur, old []string
	start := 0
	for _, l := range hunk {
		switch l.GetOp() {
		case " ", "+":
			if start == 0 {
				start = int(l.GetNew())
			}
			cur = append(cur, l.GetText())
			if l.GetOp() == " " {
				old = append(old, l.GetText())
			}
		case "-":
			old = append(old, l.GetText())
		}
	}
	r, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer r.Close()
	dir := path.Dir(clean)
	base := path.Base(clean)
	atRoot := dir == "."
	parent, err := sandbox.OpenConfinedDir(r, dir, sandbox.ConfinedDirOptions{
		DenyGit: true,
	})
	if err != nil {
		return err
	}
	defer parent.Close()
	info, err := sandbox.CheckConfinedLeafWithOptions(parent, base, sandbox.ConfinedLeafOptions{
		AtRoot:  atRoot,
		DenyGit: true,
	})
	if err != nil {
		return err
	}
	if info == nil {
		return fmt.Errorf("%s: %w", p, fs.ErrNotExist)
	}
	data, err := readBoundedRegularInRoot(parent, base, maxCounted)
	if err != nil {
		return err
	}
	text := string(data)
	trailing := strings.HasSuffix(text, "\n")
	lines := splitLines(text)
	if text == "" {
		lines = nil
	}
	if start == 0 {
		// A hunk that only removed lines keeps none here: they go back
		// after the line before them.
		for _, l := range hunk {
			if l.GetOp() == "-" && l.GetOld() > 0 {
				start = int(l.GetOld())
				break
			}
		}
		// Lines removed from the end, or the whole file, go back at the end.
		start = min(start, len(lines)+1)
	}
	at := start - 1
	if at < 0 || at+len(cur) > len(lines) {
		return errors.New("the file changed since its diff was read")
	}
	for i, l := range cur {
		if lines[at+i] != l {
			return errors.New("the file changed since its diff was read")
		}
	}
	next := append(append(append([]string{}, lines[:at]...), old...), lines[at+len(cur):]...)
	out := strings.Join(next, "\n")
	if trailing || (len(next) > 0 && len(lines) == 0) {
		out += "\n"
	}
	return sandbox.WriteConfinedLeaf(parent, base, []byte(out), atRoot, sandbox.ConfinedWriteOptions{
		FilePerm:     info.Mode().Perm(),
		PreservePerm: true,
		DenyGit:      true,
		TempPrefix:   ".mako-discard-",
	})
}

// maxWorktreeList caps the entries returned by ListWorktrees.
const maxWorktreeList = 64

// ListWorktrees parses `git worktree list --porcelain` for the repository at
// root, bounded to 64 entries, and marks each live non-bare worktree's dirty
// state.
func ListWorktrees(ctx context.Context, root string) ([]*protocol.GitWorktreeListEntry, error) {
	return listWorktrees(ctx, root, "", false, false)
}

func listWorktrees(ctx context.Context, root, knownRoot string, knownDirty, hasKnownDirty bool) ([]*protocol.GitWorktreeListEntry, error) {
	out, err := gitOut(ctx, root, nil, "--no-optional-locks", "worktree", "list", "--porcelain")
	if err != nil {
		return nil, err
	}
	entries := parseWorktreeListPorcelain(string(out), maxWorktreeList)
	if len(entries) == 0 {
		return nil, nil
	}
	var toCheck []*protocol.GitWorktreeListEntry
	for _, e := range entries {
		if e.GetBare() || e.GetPrunable() || e.GetPath() == "" {
			continue
		}
		if hasKnownDirty && knownRoot != "" && samePath(e.GetPath(), knownRoot) {
			e.Dirty = knownDirty
			continue
		}
		toCheck = append(toCheck, e)
	}
	if len(toCheck) > 0 {
		sem := make(chan struct{}, 4)
		var wg sync.WaitGroup
		for _, e := range toCheck {
			wg.Add(1)
			go func(entry *protocol.GitWorktreeListEntry) {
				defer wg.Done()
				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
				case <-ctx.Done():
					return
				}
				stOut, stErr := gitOut(ctx, entry.GetPath(), nil, "--no-optional-locks", "status", "--porcelain=v1", "--untracked-files=normal")
				if stErr == nil && len(bytes.TrimSpace(stOut)) > 0 {
					entry.Dirty = true
				}
			}(e)
		}
		wg.Wait()
	}
	return entries, nil
}

// parseWorktreeListPorcelain parses `git worktree list --porcelain` output into
// at most limit GitWorktreeListEntry records. The first stanza is always the
// main worktree per git-worktree(1).
func parseWorktreeListPorcelain(raw string, limit int) []*protocol.GitWorktreeListEntry {
	if limit <= 0 {
		limit = maxWorktreeList
	}
	var out []*protocol.GitWorktreeListEntry
	var cur *protocol.GitWorktreeListEntry
	flush := func() {
		if cur == nil {
			return
		}
		if cur.Path != "" && len(out) < limit {
			if len(out) == 0 {
				cur.Main = true
			}
			out = append(out, cur)
		}
		cur = nil
	}
	for line := range strings.SplitSeq(raw, "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			flush()
			if len(out) >= limit {
				break
			}
			continue
		}
		if cur == nil {
			cur = &protocol.GitWorktreeListEntry{}
		}
		switch {
		case strings.HasPrefix(line, "worktree "):
			cur.Path = strings.TrimPrefix(line, "worktree ")
		case strings.HasPrefix(line, "HEAD "):
			cur.Head = strings.TrimPrefix(line, "HEAD ")
		case strings.HasPrefix(line, "branch "):
			ref := strings.TrimPrefix(line, "branch ")
			cur.Branch = strings.TrimPrefix(ref, "refs/heads/")
		case line == "bare":
			cur.Bare = true
		case line == "locked" || strings.HasPrefix(line, "locked "):
			cur.Locked = true
		case line == "prunable" || strings.HasPrefix(line, "prunable "):
			cur.Prunable = true
		}
	}
	flush()
	return out
}
