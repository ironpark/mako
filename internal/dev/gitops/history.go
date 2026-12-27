package gitops

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ironpark/ggrep/regexp"
	"github.com/ironpark/mako/internal/dev/gitops/gitref"
	"github.com/ironpark/mako/internal/sys/safeexec"
	"github.com/ironpark/mako/internal/wire/protocol"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// The history, a commit's changes, and the operations that change the
// repository go through the git program: it writes what the user's own git
// would, runs their hooks, and reaches remotes with their credentials.

// maxLog caps the commits a history lists.
const maxLog = 500

// emptyTree is the tree a root commit's changes are read against.
const emptyTree = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"

var (
	hashPattern     = regexp.MustCompile(`^[0-9a-f]{7,64}$`)
	stashRefPattern = regexp.MustCompile(`^stash@\{[0-9]+\}$`)
)

// gitOut runs git in root and returns what it wrote to stdout; a failure's
// error carries what it wrote to stderr.
func gitOut(ctx context.Context, root string, stdin []byte, args ...string) ([]byte, error) {
	return outputOf(gitCommand(ctx, root, stdin, args))
}

// outputOf runs a git command and returns what it wrote to stdout; a
// failure's error carries what it wrote to stderr.
func outputOf(cmd *exec.Cmd) ([]byte, error) {
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := safeexec.Output(cmd)
	return out, gitErr(err, stderr.String()+"\n"+string(out))
}

// run runs git in root for what it does, returning all it printed, which
// for a push or a pull is on stderr.
func run(ctx context.Context, root string, stdin []byte, args ...string) (string, error) {
	out, err := safeexec.CombinedOutput(gitCommand(ctx, root, stdin, args))
	text := strings.TrimSpace(string(out))
	return text, gitErr(err, text)
}

// gitErr is a failed git's error, saying what it printed.
func gitErr(err error, printed string) error {
	switch printed = gitref.ValidText(strings.TrimSpace(printed)); {
	case err == nil, errors.Is(err, exec.ErrWaitDelay):
		return nil // done, though what a hook left running holds its output open
	case errors.Is(err, exec.ErrNotFound):
		return errors.New("git is not installed on this node")
	case printed != "":
		return errors.New(printed)
	}
	return err
}

// GitCommandObserver receives every git subprocess invocation executed through
// gitops when attached to a context via WithGitCommandObserver.
type GitCommandObserver func(root string, args []string)

type gitObserverKey struct{}

// WithGitCommandObserver attaches obs to ctx so every git command executed by
// gitops under ctx reports its working directory and arguments before running.
func WithGitCommandObserver(ctx context.Context, obs GitCommandObserver) context.Context {
	if obs == nil {
		return ctx
	}
	return context.WithValue(ctx, gitObserverKey{}, obs)
}

// IsDestructiveGitCommand reports whether args invokes a destructive git
// operation forbidden on automatic paths (Invariant I5): removing a worktree
// or deleting/mutating refs under refs/heads/*. Deleting internal
// refs/mako/promote/* snapshot refs is NOT destructive.
func IsDestructiveGitCommand(args []string) bool {
	if len(args) == 0 {
		return false
	}
	// Skip leading global flags such as --no-optional-locks or -c k=v.
	i := 0
	for i < len(args) {
		a := args[i]
		if a == "-C" || a == "-c" || a == "--git-dir" || a == "--work-tree" {
			i += 2
			continue
		}
		if strings.HasPrefix(a, "-") {
			i++
			continue
		}
		break
	}
	if i >= len(args) {
		return false
	}
	sub := args[i]
	rest := args[i+1:]
	switch sub {
	case "worktree":
		return len(rest) > 0 && rest[0] == "remove"
	case "branch":
		for _, a := range rest {
			if a == "--" {
				break
			}
			if a == "-d" || a == "-D" || a == "--delete" || a == "-f" || a == "--force" {
				return true
			}
		}
	case "update-ref":
		del := false
		for _, a := range rest {
			if a == "-d" {
				del = true
			}
			if del && strings.HasPrefix(a, "refs/heads/") {
				return true
			}
		}
	}
	return false
}

// gitPipeDelay is how long a git that ended is waited on for what it
// started and left holding its output open.
const gitPipeDelay = 2 * time.Second

// gitProcess is git with args, as every git of this package is started.
// Remotes are never asked for a password, nor an editor opened: there is no
// terminal to type in. Nor is a signature shown, which log.showSignature puts
// before the commit a format writes, where it is read as part of it. ctx
// ending ends git and what it started, as gitGroup does.
func gitProcess(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "log.showSignature=false"}, args...)...)
	gitGroup(cmd)
	cmd.WaitDelay = gitPipeDelay
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GCM_INTERACTIVE=never", "GIT_EDITOR=true")
	if os.Getenv("GIT_SSH_COMMAND") == "" {
		cmd.Env = append(cmd.Env, "GIT_SSH_COMMAND=ssh -o BatchMode=yes")
	}
	return cmd
}

// gitCommand is git run in root.
func gitCommand(ctx context.Context, root string, stdin []byte, args []string) *exec.Cmd {
	if obs, ok := ctx.Value(gitObserverKey{}).(GitCommandObserver); ok && obs != nil {
		obs(root, slices.Clone(args))
	}
	cmd := gitProcess(ctx, append([]string{"-C", root}, args...)...)
	if isRemoteGitCommand(args) {
		cmd.Env = appendHTTPSAuthEnv(cmd.Env, repoHTTPSOrigins(root, args), nil)
	}
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	return cmd
}

// checkHash refuses what is not a commit's hash, which git would read as an
// option or a revision expression.
func checkHash(hash string) error {
	if !hashPattern.MatchString(hash) {
		return fmt.Errorf("%q is not a commit hash", hash)
	}
	return nil
}

// checkShowRef accepts a commit hash or a strict stash reference (stash@{N}).
func checkShowRef(ref string) error {
	if !hashPattern.MatchString(ref) && !stashRefPattern.MatchString(ref) {
		return fmt.Errorf("%q is not a commit hash or stash ref", ref)
	}
	return nil
}

// IsStashRef reports whether ref is exactly a stash's name, stash@{N}.
func IsStashRef(ref string) bool { return stashRefPattern.MatchString(ref) }

// inWorkTree refuses a path that leaves the work tree, as a GitFile path
// never does; "" is no path, and passes.
func inWorkTree(p string) error {
	if p == "" {
		return nil
	}
	if strings.ContainsAny(p, "\x00\\") || strings.HasPrefix(p, "/") {
		return fmt.Errorf("%q is not in the work tree", p)
	}
	clean := path.Clean(p)
	if path.IsAbs(p) || clean == ".." || strings.HasPrefix(clean, "../") {
		return fmt.Errorf("%q is not in the work tree", p)
	}
	return nil
}

// logFormat is a commit as Log and Show read it, its fields apart by unit
// separators.
const logFormat = "%H%x1f%P%x1f%an%x1f%at%x1f%D%x1f%s"

// parseCommit reads a commit's fields as logFormat writes them. git gives them
// as they are for one written in an encoding it does not name.
func parseCommit(f []string) (*protocol.GitCommit, bool) {
	if len(f) < 6 {
		return &protocol.GitCommit{}, false
	}
	at, _ := strconv.ParseInt(f[3], 10, 64)
	c := &protocol.GitCommit{Hash: f[0], Parents: strings.Fields(f[1]), Author: gitref.ValidText(f[2]), Time: timestamppb.New(time.Unix(at, 0)), Subject: gitref.ValidText(f[5])}
	for ref := range strings.SplitSeq(gitref.ValidText(f[4]), ", ") {
		if ref != "" {
			c.Refs = append(c.Refs, ref)
		}
	}
	return c, true
}

// Log lists the newest commits of the repository at root: those on its
// branches, remote branches and tags, children before their parents. The
// history is fingerprinted by its refs and HEAD: when it matches known, the
// commits are not read again and Unchanged is set.
func Log(ctx context.Context, root string, max int, known string) (*protocol.GitHistory, error) {
	return LogWithBase(ctx, root, max, known, "", "")
}

// LogWithBase lists commits of root. When base is empty, it returns the full
// repository log across branches/remotes/tags. When base is non-empty (or
// "auto"), it returns --first-parent <merge-base>..HEAD (or recent first-parent
// HEAD commits when already on the base branch).
func LogWithBase(ctx context.Context, root string, max int, known, base, worktreeBase string) (*protocol.GitHistory, error) {
	if max <= 0 || max > maxLog {
		max = maxLog
	}
	if base = strings.TrimSpace(base); base != "" {
		return logSinceBase(ctx, root, max, known, base, worktreeBase)
	}
	out := &protocol.GitHistory{}
	if cur, err := gitOut(ctx, root, nil, "symbolic-ref", "--quiet", "--short", "HEAD"); err == nil {
		out.Current = strings.TrimSpace(string(cur))
	}
	// show-ref fails, printing nothing, before the first commit.
	refs, _ := gitOut(ctx, root, nil, "show-ref", "--head")
	refs = historyRefs(refs)
	sum := sha256.Sum256(append(refs, out.GetCurrent()...))
	out.Fingerprint = hex.EncodeToString(sum[:8])
	if out.GetFingerprint() == known {
		out.Unchanged = true
		return out, nil
	}
	if !bytes.Contains(refs, []byte(" HEAD\n")) {
		return out, nil // nothing committed yet
	}
	log, err := gitOut(ctx, root, nil, "log", "--branches", "--remotes", "--tags", "HEAD",
		"--topo-order", "-z", "--format="+logFormat, "-n", strconv.Itoa(max+1))
	if err != nil {
		return out, err
	}
	for r := range strings.SplitSeq(string(log), "\x00") {
		if c, ok := parseCommit(strings.Split(strings.TrimPrefix(r, "\n"), "\x1f")); ok {
			out.Commits = append(out.Commits, c)
		}
	}
	if len(out.GetCommits()) > max {
		out.Commits, out.More = out.GetCommits()[:max], true
	}
	return out, nil
}

func logSinceBase(ctx context.Context, root string, max int, known, base, worktreeBase string) (*protocol.GitHistory, error) {
	out := &protocol.GitHistory{}
	top, err := worktreeTop(ctx, root)
	if err != nil {
		return out, err
	}
	if cur, err := gitOut(ctx, top, nil, "--no-optional-locks", "symbolic-ref", "--quiet", "--short", "HEAD"); err == nil {
		out.Current = strings.TrimSpace(string(cur))
	}
	var res BaseResolution
	if base == "auto" {
		res = ResolveBaseBranch(ctx, top, worktreeBase)
	} else {
		res = ResolveExplicitBase(ctx, top, base)
	}
	out.ResolvedBase = res.Base
	out.OnBaseBranch = res.OnBaseBranch
	if res.DisabledReason != "" {
		out.DisabledReason = res.DisabledReason
		return out, nil
	}

	headSHA, err := gitOut(ctx, top, nil, "--no-optional-locks", "rev-parse", "--verify", "-q", "HEAD")
	if err != nil {
		return out, nil // unborn HEAD
	}
	baseSHA, _ := gitOut(ctx, top, nil, "--no-optional-locks", "rev-parse", "--verify", "-q", res.CompareRef)
	sum := sha256.Sum256([]byte("base:" + res.Base + "\x00" + strings.TrimSpace(string(headSHA)) + "\x00" + strings.TrimSpace(string(baseSHA)) + "\x00" + out.Current))
	out.Fingerprint = hex.EncodeToString(sum[:8])
	if known != "" && out.Fingerprint == known {
		out.Unchanged = true
		return out, nil
	}

	var rangeArg string
	if res.OnBaseBranch {
		rangeArg = "HEAD"
	} else {
		mb, err := mergeBase(ctx, top, res.CompareRef)
		if err != nil {
			out.DisabledReason = "Cannot determine merge-base with " + res.Base + "."
			return out, nil
		}
		rangeArg = mb + "..HEAD"
	}
	logOut, err := gitOut(ctx, top, nil, "--no-optional-locks", "log", "--first-parent", rangeArg,
		"-z", "--format="+logFormat, "-n", strconv.Itoa(max+1))
	if err != nil {
		return out, err
	}
	for r := range strings.SplitSeq(string(logOut), "\x00") {
		if c, ok := parseCommit(strings.Split(strings.TrimPrefix(r, "\n"), "\x1f")); ok {
			out.Commits = append(out.Commits, c)
		}
	}
	if len(out.GetCommits()) > max {
		out.Commits, out.More = out.GetCommits()[:max], true
	}
	return out, nil
}

// historyRefs is show-ref's listing without mako's own refs, as the
// checkpoints a turn makes are: the history shows none of them, and would
// be read again at every turn if they changed its fingerprint.
func historyRefs(refs []byte) []byte {
	if !bytes.Contains(refs, []byte(" "+makoRefs)) {
		return refs
	}
	var kept []byte
	for line := range bytes.Lines(refs) {
		if _, name, _ := bytes.Cut(line, []byte(" ")); !bytes.HasPrefix(name, []byte(makoRefs)) {
			kept = append(kept, line...)
		}
	}
	return kept
}

// Show is what one commit (or stash@{N}) changed against its first parent.
func Show(ctx context.Context, root, hash string) (*protocol.GitCommitInfo, error) {
	out := &protocol.GitCommitInfo{}
	if err := checkShowRef(hash); err != nil {
		return out, err
	}
	meta, err := gitOut(ctx, root, nil, "show", "-s", "--format="+logFormat+"%x1f%ae%x1f%b", hash)
	if err != nil {
		return out, err
	}
	fields := strings.SplitN(strings.TrimSuffix(string(meta), "\n"), "\x1f", 8)
	c, ok := parseCommit(fields)
	if !ok || len(fields) < 8 {
		return out, fmt.Errorf("cannot read commit %s", hash)
	}
	out.Commit, out.Email, out.Body = c, gitref.ValidText(fields[6]), gitref.ValidText(strings.TrimSpace(fields[7]))
	base := emptyTree
	if len(c.GetParents()) > 0 {
		base = c.GetParents()[0]
	}
	files, err := diffTreeFiles(ctx, root, base, c.GetHash())
	if err != nil {
		return out, err
	}
	// A stash created with --include-untracked stores untracked files in its
	// rootless 3rd parent (stash@{N}^3).
	if stashRefPattern.MatchString(hash) && len(c.GetParents()) >= 3 {
		untracked, uerr := diffTreeFiles(ctx, root, emptyTree, c.GetParents()[2])
		if uerr != nil {
			return out, uerr
		}
		if len(untracked) > 0 {
			seen := make(map[string]bool, len(files))
			for _, f := range files {
				seen[f.GetPath()] = true
			}
			for _, f := range untracked {
				if !seen[f.GetPath()] {
					seen[f.GetPath()] = true
					files = append(files, f)
				}
			}
			slices.SortFunc(files, func(a, b *protocol.GitFile) int { return strings.Compare(a.GetPath(), b.GetPath()) })
		}
	}
	out.Files = files
	return out, nil
}

// diffTreeFiles reads the changed files and line stats between two trees/commits.
func diffTreeFiles(ctx context.Context, root, base, target string) ([]*protocol.GitFile, error) {
	diffTree := func(format string) ([]byte, error) {
		return gitOut(ctx, root, nil, "diff-tree", "-r", "-M", "-z", format, base, target)
	}
	var nums []byte
	var numsErr error
	done := make(chan struct{})
	go func() { defer close(done); nums, numsErr = diffTree("--numstat") }()
	names, err := diffTree("--name-status")
	<-done
	if err = cmp.Or(err, numsErr); err != nil {
		return nil, err
	}
	return treeChanges(string(names), string(nums)), nil
}

// treeChanges reads diff-tree's -z --name-status and --numstat of the same
// two trees as their changed files, their paths as a message holds them.
func treeChanges(names, nums string) []*protocol.GitFile {
	var files []*protocol.GitFile
	at := map[string]int{}
	f := strings.Split(names, "\x00")
	for i := 0; i+1 < len(f); i += 2 {
		file := &protocol.GitFile{Path: f[i+1]}
		switch f[i][0] {
		case 'A':
			file.Status = protocol.GitAdded
		case 'D':
			file.Status = protocol.GitDeleted
		case 'R', 'C': // a rename or copy: the path it came from, then its own
			if i+2 >= len(f) {
				continue
			}
			file.Status, file.From, file.Path = protocol.GitRenamed, f[i+1], f[i+2]
			if f[i][0] == 'C' {
				file.Status, file.From = protocol.GitAdded, ""
			}
			i++
		default:
			file.Status = protocol.GitModified
		}
		at[file.GetPath()] = len(files)
		files = append(files, file)
	}
	// numstat: "added\tremoved\tpath", or for a rename "added\tremoved\t"
	// then the two paths as records of their own; "-" counts are binary.
	n := strings.Split(nums, "\x00")
	for i := 0; i < len(n); i++ {
		parts := strings.SplitN(n[i], "\t", 3)
		if len(parts) != 3 {
			continue
		}
		p := parts[2]
		if p == "" && i+2 < len(n) {
			p = n[i+2]
			i += 2
		}
		j, ok := at[p]
		if !ok {
			continue
		}
		if parts[0] == "-" {
			files[j].Binary = true
			continue
		}
		files[j].Added, _ = strconv.ParseInt(parts[0], 10, 64)
		files[j].Removed, _ = strconv.ParseInt(parts[1], 10, 64)
	}
	for _, f := range files {
		f.Path, f.From = gitref.WirePath(f.GetPath()), gitref.WirePath(f.GetFrom())
	}
	slices.SortFunc(files, func(a, b *protocol.GitFile) int { return strings.Compare(a.GetPath(), b.GetPath()) })
	return files
}

// CommitDiff is one file's changes in a commit (or stash@{N}), against its
// first parent. from is the path the parent has it at, for a rename, or "";
// both as the disk has them.
func CommitDiff(ctx context.Context, root, hash, p, from string) (*protocol.Diff, error) {
	if err := cmp.Or(checkShowRef(hash), inWorkTree(p), inWorkTree(from)); err != nil {
		return nil, err
	}
	// A root commit has no parent, whose blob then reads as none.
	old, oldOK := blobContent(ctx, root, hash+"^", cmp.Or(from, p))
	cur, curOK := blobContent(ctx, root, hash, p)
	// A stash's untracked files are in neither it nor its first parent but
	// in its rootless third parent. Asked only when both sides miss the
	// file, which no ordinary commit's listed file does; by the stash's hash
	// too, as Show answers with it.
	if !oldOK && !curOK && isStashUntrackedParent(ctx, root, hash) {
		cur, _ = blobContent(ctx, root, hash+"^3", p)
	}
	out := &protocol.Diff{Path: gitref.WirePath(p), DiffScope: protocol.DiffScopeCommit}
	if Binary(old) || Binary(cur) {
		out.Binary = true
		return out, nil
	}
	out.Lines, out.Truncated = unified(old, cur)
	return out, nil
}

// isStashUntrackedParent reports whether hash has a rootless 3rd parent (as a
// git stash created with --include-untracked does).
func isStashUntrackedParent(ctx context.Context, root, hash string) bool {
	if _, err := gitOut(ctx, root, nil, "rev-parse", "--verify", "--quiet", hash+"^3^{commit}"); err != nil {
		return false
	}
	_, err := gitOut(ctx, root, nil, "rev-parse", "--verify", "--quiet", hash+"^3^")
	return err != nil
}

// blobContent is a file as a commit has it, whether it existed, and a NUL for
// one too large to diff, which then shows as binary.
func blobContent(ctx context.Context, root, rev, p string) (string, bool) {
	size, err := gitOut(ctx, root, nil, "cat-file", "-s", rev+":"+p)
	if err != nil {
		return "", false
	}
	if n, _ := strconv.Atoi(strings.TrimSpace(string(size))); n > maxCounted {
		return "\x00", true
	}
	b, err := gitOut(ctx, root, nil, "cat-file", "blob", rev+":"+p)
	if err != nil {
		return "", false
	}
	return string(b), true
}

// blob is a file as a commit has it, "" where it has none, and a NUL for
// one too large to diff, which then shows as binary.
func blob(ctx context.Context, root, rev, p string) string {
	s, _ := blobContent(ctx, root, rev, p)
	return s
}

// Run runs a git operation on the work tree at root and returns what git
// printed.
func Run(ctx context.Context, r *protocol.GitRun) (string, error) {
	defer forgetWorktreeDirty()
	r = proto.CloneOf(r)
	for i, p := range r.GetPaths() {
		r.Paths[i] = gitref.DiskPath(p)
	}
	out, err := runRequest(ctx, r)
	return gitref.ValidText(out), err
}

// runRequest is Run of a request whose paths are as the disk has them.
func runRequest(ctx context.Context, r *protocol.GitRun) (string, error) {
	switch r.GetOp() {
	case protocol.GitOpCommit:
		return commit(ctx, r)
	case protocol.GitOpPush:
		return push(ctx, r.GetRoot(), r.GetForce())
	case protocol.GitOpPull:
		return run(ctx, r.GetRoot(), nil, "pull", pick(r.GetRebase(), "--rebase", "--ff-only"))
	case protocol.GitOpFetch:
		return run(ctx, r.GetRoot(), nil, "fetch", "--all", "--prune")
	case protocol.GitOpCheckout, protocol.GitOpBranch:
		if _, err := gitOut(ctx, r.GetRoot(), nil, "check-ref-format", "--branch", r.GetBranch()); err != nil || strings.HasPrefix(r.GetBranch(), "-") {
			return "", fmt.Errorf("%q is not a branch name", r.GetBranch())
		}
		if r.GetOp() == protocol.GitOpBranch {
			if r.GetCommit() == "" {
				return run(ctx, r.GetRoot(), nil, "switch", "-c", r.GetBranch())
			}
			c, err := commitArg(r.GetCommit())
			if err != nil {
				return "", err
			}
			return run(ctx, r.GetRoot(), nil, "switch", "-c", r.GetBranch(), c)
		}
		// Allow switching to a branch already checked out in another worktree
		// (e.g. a sibling session worktree or the main work tree); conflicting
		// uncommitted changes in this work tree are still refused by git.
		return run(ctx, r.GetRoot(), nil, "switch", "--ignore-other-worktrees", r.GetBranch())
	case protocol.GitOpDiscard:
		if len(r.GetPaths()) != 1 {
			return "", errors.New("a discard is of one file")
		}
		return "", DiscardHunk(ctx, r.GetRoot(), r.GetPaths()[0], r.GetHunk())
	case protocol.GitOpRestoreCheckpoint, protocol.GitOpListCheckpoints:
		return runCheckpointOp(ctx, r.GetOp(), r.GetRoot(), r.GetCommit(), strings.TrimSpace(r.GetMessage()))
	case protocol.GitOpMerge, protocol.GitOpRemoveWT:
		if r.GetWorktree() == nil {
			return "", errors.New("no worktree named")
		}
		if r.GetOp() == protocol.GitOpMerge {
			return Merge(ctx, r.GetWorktree())
		}
		// A daemon answers remove_worktree itself, with the user's trust
		// in the repository's teardown_cmd; without it, none runs.
		return RemoveWorktree(ctx, r.GetWorktree(), RemoveWorktreeOptions{Force: r.GetForce()})
	}
	if out, ok, err := runOp(ctx, r); ok {
		return out, err
	}
	return "", fmt.Errorf("unknown git operation %q", r.GetOp())
}

// commit commits the paths named, or every change, with the message.
func commit(ctx context.Context, r *protocol.GitRun) (string, error) {
	msg := strings.TrimSpace(r.GetMessage())
	if msg == "" && !r.GetAmend() {
		return "", errors.New("a commit needs a message")
	}
	for _, p := range r.GetPaths() {
		if err := inWorkTree(p); err != nil || p == "" {
			return "", cmp.Or(err, errors.New("an empty path"))
		}
	}
	// Ask about the entire index, even when root is a scoped subdirectory.
	unmerged, err := gitOut(ctx, r.GetRoot(), nil, "ls-files", "-u", "--", ":/")
	if err != nil {
		return "", err
	}
	if len(unmerged) != 0 {
		return "", errors.New("resolve conflicts before committing")
	}
	add := []string{"--literal-pathspecs", "add", "-A"}
	args := []string{"--literal-pathspecs", "commit"}
	if r.GetAmend() {
		args = append(args, "--amend")
	}
	var stdin []byte
	if msg != "" {
		args, stdin = append(args, "-F", "-"), []byte(msg+"\n")
	} else {
		args = append(args, "--no-edit")
	}
	if r.GetAmend() && len(r.GetPaths()) == 0 {
		// The original commit may itself have an empty tree diff.
		return run(ctx, r.GetRoot(), stdin, append(args, "--only", "--allow-empty")...)
	}
	if len(r.GetPaths()) > 0 {
		add = append(append(add, "--"), r.GetPaths()...)
		args = append(append(args, "--"), r.GetPaths()...)
	}
	if _, err := gitOut(ctx, r.GetRoot(), nil, add...); err != nil {
		return "", err
	}
	return run(ctx, r.GetRoot(), stdin, args...)
}

// isProtectedDefaultBranch reports whether branch is the repository's default
// branch (main, master, or the remote HEAD symref).
func isProtectedDefaultBranch(root, remote, branch string) bool {
	if branch == "" {
		return false
	}
	if branch == "main" || branch == "master" {
		return true
	}
	if remote != "" {
		if def := RemoteDefaultBranch(root, remote); def != "" && branch == def {
			return true
		}
	}
	if remote != "origin" {
		if def := RemoteDefaultBranch(root, "origin"); def != "" && branch == def {
			return true
		}
	}
	return false
}

// push pushes the branch to its upstream, setting one on the remote first
// when the branch has none and the repository has one remote to push to.
// With force it rewrites the branch on its remote instead (forcePush).
func push(ctx context.Context, root string, force bool) (string, error) {
	if force {
		return forcePush(ctx, root)
	}
	if _, err := gitOut(ctx, root, nil, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{upstream}"); err == nil {
		return run(ctx, root, nil, "push")
	}
	remote, err := resolvePushRemote(ctx, root)
	if err != nil {
		return "", err
	}
	return run(ctx, root, nil, "push", "--set-upstream", remote, "HEAD")
}

// forcePush rewrites the branch checked out at root on the remote it pushes
// to, as git would resolve that destination, with an explicit refspec and
// an explicit lease on what the remote-tracking ref says the remote has: no
// other ref is pushed, whatever push.default says, and a remote that moved
// since the last fetch refuses it. A detached HEAD, a destination that is
// not a branch of a configured remote, and the repository's default branch
// (main, master, or the remote's HEAD) are refused.
func forcePush(ctx context.Context, root string) (string, error) {
	// The full name: --short gives heads/<b> for a branch a tag shares.
	curOut, err := gitOut(ctx, root, nil, "symbolic-ref", "--quiet", "HEAD")
	cur, ok := strings.CutPrefix(strings.TrimSpace(string(curOut)), "refs/heads/")
	if err != nil || !ok || cur == "" {
		return "", errors.New("cannot force-push from a detached HEAD")
	}
	remote, dst, tracking, err := pushDestination(ctx, root, cur)
	if err != nil {
		return "", err
	}
	for _, b := range []string{dst, cur} {
		if isProtectedDefaultBranch(root, remote, b) {
			return "", fmt.Errorf("refusing to force-push default branch %q", b)
		}
	}
	// What the remote-tracking ref says the remote has; none, when the
	// branch was never seen there, leases on its not being there.
	lease := ""
	if sha, err := gitOut(ctx, root, nil, "rev-parse", "--verify", "--quiet", tracking+"^{commit}"); err == nil {
		lease = strings.TrimSpace(string(sha))
	}
	args := []string{"push", "--force-with-lease=refs/heads/" + dst + ":" + lease}
	if gitConfig(ctx, root, "branch."+cur+".merge") == "" {
		args = append(args, "--set-upstream")
	}
	return run(ctx, root, nil, append(args, remote, "HEAD:refs/heads/"+dst)...)
}

// pushDestination is the remote and the branch on it that a push of branch
// cur goes to, as git resolves them (branch.<cur>.pushRemote,
// remote.pushDefault, branch.<cur>.remote, push.default), else the one remote
// of the repository and a branch of cur's name; and the remote-tracking ref
// that follows that branch, by the remote's fetch refspec where git knows
// it. The remote must be one the repository configures, not "." or a URL.
func pushDestination(ctx context.Context, root, cur string) (remote, branch, tracking string, err error) {
	out, _ := gitOut(ctx, root, nil, "for-each-ref", "--format=%(refname)%00%(push:remotename)%00%(push:remoteref)%00%(push)", "refs/heads/"+cur)
	var ref string
	for line := range strings.SplitSeq(string(out), "\n") {
		// The pattern matches cur's namesakes below it too: cur/x.
		if f := strings.Split(line, "\x00"); len(f) == 4 && f[0] == "refs/heads/"+cur {
			remote, ref, tracking = f[1], f[2], f[3]
		}
	}
	if remote == "" {
		if remote, err = resolvePushRemote(ctx, root); err != nil {
			return "", "", "", err
		}
	}
	names, err := gitOut(ctx, root, nil, "remote")
	if err != nil {
		return "", "", "", err
	}
	if !slices.Contains(strings.Fields(string(names)), remote) {
		return "", "", "", fmt.Errorf("%q pushes to %q, not a configured remote: force-push it from a terminal", cur, remote)
	}
	branch = cur
	if ref != "" {
		b, ok := strings.CutPrefix(ref, "refs/heads/")
		if !ok || b == "" {
			return "", "", "", fmt.Errorf("%q pushes to %q, not a branch", cur, ref)
		}
		branch = b
	}
	if _, err := gitOut(ctx, root, nil, "check-ref-format", "--branch", branch); err != nil || strings.HasPrefix(branch, "-") {
		return "", "", "", fmt.Errorf("%q is not a branch name", branch)
	}
	if !strings.HasPrefix(tracking, "refs/remotes/") {
		tracking = "refs/remotes/" + remote + "/" + branch
	}
	return remote, branch, tracking, nil
}

func resolvePushRemote(ctx context.Context, root string) (string, error) {
	remotes, err := gitOut(ctx, root, nil, "remote")
	if err != nil {
		return "", err
	}
	names := strings.Fields(string(remotes))
	remote := "origin"
	switch {
	case len(names) == 0:
		return "", errors.New("the repository has no remote to push to")
	case !slices.Contains(names, remote):
		if len(names) > 1 {
			return "", errors.New("the branch has no upstream, and there is more than one remote to choose from")
		}
		remote = names[0]
	}
	return remote, nil
}
