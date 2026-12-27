package gitops

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/dev/gitops/gitref"
	"github.com/ironpark/mako/internal/sys/safeexec"
	"github.com/ironpark/mako/internal/sys/sandbox"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// The operations a front-end runs on a work tree beyond committing and
// syncing: stashes, discarding and ignoring files, managing branches, and
// what a commit in the history offers. Each runs git itself, so hooks,
// credentials and config apply as they do in a terminal.

// commitArg checks a commit an operation names.
func commitArg(c string) (string, error) {
	if !hashPattern.MatchString(c) {
		return "", fmt.Errorf("%q is not a commit", c)
	}
	return c, nil
}

// branchArg checks a branch name an operation is given.
func branchArg(ctx context.Context, root, name string) (string, error) {
	if _, err := gitOut(ctx, root, nil, "check-ref-format", "--branch", name); err != nil || strings.HasPrefix(name, "-") {
		return "", fmt.Errorf("%q is not a branch name", name)
	}
	return name, nil
}

// stashArg is the stash an operation is of.
func stashArg(i int64) (string, error) {
	if i < 0 {
		return "", errors.New("no stash named")
	}
	return fmt.Sprintf("stash@{%d}", i), nil
}

// runOp runs the operations of this file, reporting false for one that is
// not.
func runOp(ctx context.Context, r *protocol.GitRun) (string, bool, error) {
	root := r.GetRoot()
	var out string
	var err error
	switch r.GetOp() {
	case protocol.GitOpDiscardFiles:
		err = discardFiles(ctx, root, r.GetPaths())
	case protocol.GitOpIgnore:
		err = ignore(root, r.GetPaths())
	case protocol.GitOpStash:
		if len(r.GetPaths()) > 0 {
			out, err = stashPaths(ctx, root, r.GetMessage(), r.GetPaths())
		} else {
			args := []string{"stash", "push", "--include-untracked"}
			if msg := strings.TrimSpace(r.GetMessage()); msg != "" {
				args = append(args, "-m", msg)
			}
			out, err = run(ctx, root, nil, args...)
		}
	case protocol.GitOpReset:
		out, err = reset(ctx, root, r.GetCommit(), r.GetResetMode())
	case protocol.GitOpResolveConflict:
		out, err = resolveConflict(ctx, root, r.GetPaths(), r.GetConflictSide())
	case protocol.GitOpStashApply, protocol.GitOpStashPop, protocol.GitOpStashDrop:
		var ref string
		if ref, err = stashArg(r.GetStash()); err == nil {
			out, err = run(ctx, root, nil, "stash", strings.TrimPrefix(r.GetOp(), "stash_"), ref)
		}
	case protocol.GitOpTrack:
		var b string
		if b, err = branchArg(ctx, root, r.GetBranch()); err == nil {
			out, err = run(ctx, root, nil, "switch", "--track", b)
		}
	case protocol.GitOpDeleteBranch:
		var b string
		if b, err = branchArg(ctx, root, r.GetBranch()); err == nil {
			out, err = run(ctx, root, nil, "branch", pick(r.GetForce(), "-D", "-d"), "--", b)
		}
	case protocol.GitOpMergeBranch:
		var b string
		if b, err = branchArg(ctx, root, r.GetBranch()); err == nil {
			out, err = run(ctx, root, nil, "merge", "--no-edit", b)
		}
	case protocol.GitOpRebase:
		var b string
		if b, err = branchArg(ctx, root, r.GetBranch()); err == nil {
			out, err = run(ctx, root, nil, "rebase", b)
		}
	case protocol.GitOpRestack:
		out, err = restack(ctx, r)
	case protocol.GitOpDetach, protocol.GitOpCherryPick, protocol.GitOpRevert:
		var c string
		if c, err = commitArg(r.GetCommit()); err == nil {
			switch r.GetOp() {
			case protocol.GitOpDetach:
				out, err = run(ctx, root, nil, "switch", "--detach", c)
			case protocol.GitOpCherryPick:
				out, err = run(ctx, root, nil, "cherry-pick", c)
			default:
				out, err = run(ctx, root, nil, "revert", "--no-edit", c)
			}
		}
	case protocol.GitOpTag:
		out, err = tag(ctx, r)
	case protocol.GitOpContinue, protocol.GitOpAbort:
		out, err = resume(ctx, root, r.GetOp() == protocol.GitOpAbort)
	case protocol.GitOpDraftContext:
		out, err = runDraftContextOp(ctx, r)
	default:
		return "", false, nil
	}
	return out, true, err
}

func pick[T any](cond bool, a, b T) T {
	if cond {
		return a
	}
	return b
}

// validateWorkTreePaths cleans and validates work-tree-relative paths against
// traversal, .git segments, and symbolic links within rootDir.
func validateWorkTreePaths(rootDir *os.Root, paths []string, rejectLeafSymlink bool) ([]string, error) {
	if len(paths) == 0 {
		return nil, errors.New("no files named")
	}
	cleanPaths := make([]string, len(paths))
	for i, p := range paths {
		if err := inWorkTree(p); err != nil || p == "" {
			return nil, orErr(err, errors.New("an empty path"))
		}
		clean := path.Clean(p)
		rel := filepath.FromSlash(clean)
		if clean == "." || filepath.Clean(p) == "." ||
			filepath.IsAbs(rel) || strings.HasPrefix(filepath.Clean(rel), "..") ||
			hasDotGitSegment(clean) ||
			hasDotGitSegment(filepath.ToSlash(filepath.Clean(rel))) {
			return nil, fmt.Errorf("%q is not a file in the work tree", p)
		}
		cleanPaths[i] = clean
	}
	for i, clean := range cleanPaths {
		if err := checkNoIntermediateSymlink(rootDir, clean, paths[i]); err != nil {
			return nil, err
		}
		if rejectLeafSymlink {
			info, err := rootDir.Lstat(filepath.FromSlash(clean))
			if err == nil && info.Mode()&os.ModeSymlink != 0 {
				return nil, fmt.Errorf("%q is a symbolic link", paths[i])
			}
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return nil, err
			}
		}
	}
	return cleanPaths, nil
}

// stashPaths stashes only the named paths (including untracked files).
func stashPaths(ctx context.Context, root, message string, paths []string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	rootDir, err := os.OpenRoot(root)
	if err != nil {
		return "", err
	}
	defer rootDir.Close()
	cleanPaths, err := validateWorkTreePaths(rootDir, paths, false)
	if err != nil {
		return "", err
	}
	top, err := worktreeTop(ctx, root)
	if err != nil {
		return "", err
	}
	prefixOut, err := gitOut(ctx, root, nil, "rev-parse", "--show-prefix")
	if err != nil {
		return "", err
	}
	relPrefix := strings.TrimSuffix(strings.TrimSpace(string(prefixOut)), "/")
	repoPaths := make([]string, len(cleanPaths))
	for i, clean := range cleanPaths {
		if relPrefix != "" {
			repoPaths[i] = path.Join(relPrefix, clean)
		} else {
			repoPaths[i] = clean
		}
	}
	args := []string{"--literal-pathspecs", "stash", "push", "--include-untracked"}
	if msg := strings.TrimSpace(message); msg != "" {
		args = append(args, "-m", msg)
	}
	args = append(args, "--")
	args = append(args, repoPaths...)
	return run(ctx, top, nil, args...)
}

// reset moves HEAD to target with mode "soft" or "mixed". Hard reset is
// intentionally never allowed.
func reset(ctx context.Context, root, target, mode string) (string, error) {
	switch mode {
	case protocol.GitResetSoft, protocol.GitResetMixed:
	default:
		return "", fmt.Errorf("unsupported reset mode %q (only soft and mixed are allowed)", mode)
	}
	target = strings.TrimSpace(target)
	if target != "HEAD~1" && !hashPattern.MatchString(target) {
		return "", fmt.Errorf("%q is not a valid reset target", target)
	}
	return run(ctx, root, nil, "reset", "--"+mode, target, "--")
}

// resolveConflict takes side ("ours" or "theirs") of each validated unmerged
// path and stages it: what that side has of the file, or its deletion.
func resolveConflict(ctx context.Context, root string, paths []string, side string) (string, error) {
	switch side {
	case protocol.GitConflictOurs, protocol.GitConflictTheirs:
	default:
		return "", fmt.Errorf("unsupported conflict side %q (must be ours or theirs)", side)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	rootDir, err := os.OpenRoot(root)
	if err != nil {
		return "", err
	}
	defer rootDir.Close()
	cleanPaths, err := validateWorkTreePaths(rootDir, paths, true)
	if err != nil {
		return "", err
	}
	top, err := worktreeTop(ctx, root)
	if err != nil {
		return "", err
	}
	prefixOut, err := gitOut(ctx, root, nil, "rev-parse", "--show-prefix")
	if err != nil {
		return "", err
	}
	relPrefix := strings.TrimSuffix(strings.TrimSpace(string(prefixOut)), "/")
	stages, err := unmergedStages(ctx, top)
	if err != nil {
		return "", err
	}
	stage := pick(side == protocol.GitConflictOurs, stageOurs, stageTheirs)
	var has, deleted []string
	for i, clean := range cleanPaths {
		s, ok := stages[path.Join(relPrefix, clean)]
		switch {
		case !ok:
			return "", fmt.Errorf("%q is not an unmerged conflicted file", paths[i])
		case s&stage != 0:
			has = append(has, clean)
		default:
			deleted = append(deleted, clean)
		}
	}
	var out string
	if len(has) > 0 {
		if out, err = run(ctx, root, nil, append([]string{"--literal-pathspecs", "checkout", "--" + side, "--"}, has...)...); err != nil {
			return out, err
		}
		if _, err := gitOut(ctx, root, nil, append([]string{"--literal-pathspecs", "add", "--"}, has...)...); err != nil {
			return out, err
		}
	}
	if len(deleted) > 0 {
		if _, err := gitOut(ctx, root, nil, append([]string{"--literal-pathspecs", "rm", "--quiet", "--"}, deleted...)...); err != nil {
			return out, err
		}
	}
	return out, nil
}

// The sides of a conflict that have the file, by its stages in the index.
const (
	stageOurs   = 1 << 2
	stageTheirs = 1 << 3
)

// unmergedStages are the stages, as bits, that the index has of each unmerged
// file of the work tree at top.
func unmergedStages(ctx context.Context, top string) (map[string]int, error) {
	out, err := gitOut(ctx, top, nil, "ls-files", "-u", "-z")
	if err != nil {
		return nil, err
	}
	stages := map[string]int{}
	for entry := range strings.SplitSeq(string(out), "\x00") {
		// mode, object and stage, then the path after a tab.
		info, p, ok := strings.Cut(entry, "\t")
		if f := strings.Fields(info); ok && len(f) == 3 {
			n, _ := strconv.Atoi(f[2])
			stages[p] |= 1 << n
		}
	}
	return stages, nil
}

// discardFiles throws away the changes of paths: a tracked file goes back
// to HEAD's, from the index too, and one HEAD does not have is removed.
func discardFiles(ctx context.Context, root string, paths []string) error {
	if len(paths) == 0 {
		return errors.New("no files named")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	rootDir, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer rootDir.Close()
	cleanPaths, err := validateWorkTreePaths(rootDir, paths, false)
	if err != nil {
		return err
	}
	hasHead, err := repoHasHead(ctx, root)
	if err != nil {
		return err
	}
	inHead := map[string]bool{}
	if hasHead {
		if inHead, err = headPaths(ctx, root, cleanPaths); err != nil {
			return cmp.Or(ctx.Err(), err)
		}
	}
	var tracked, untracked []string
	for _, p := range cleanPaths {
		if inHead[p] {
			tracked = append(tracked, p)
		} else {
			untracked = append(untracked, p)
		}
	}
	if len(tracked) > 0 {
		if _, err := gitOut(ctx, root, pathspecs(tracked), "--literal-pathspecs", "restore", "--source=HEAD", "--staged", "--worktree",
			"--pathspec-from-file=-", "--pathspec-file-nul"); err != nil {
			return cmp.Or(ctx.Err(), err)
		}
	}
	if len(untracked) > 0 {
		// New to the index, or never added: out of both.
		if _, err := gitOut(ctx, root, pathspecs(untracked), "--literal-pathspecs", "rm", "--cached", "-r", "--quiet", "--ignore-unmatch",
			"--pathspec-from-file=-", "--pathspec-file-nul"); err != nil {
			return cmp.Or(ctx.Err(), err)
		}
		for _, p := range untracked {
			if err := rootDir.RemoveAll(filepath.FromSlash(p)); err != nil {
				return err
			}
		}
	}
	return nil
}

// pathspecs are paths as git reads them with --pathspec-file-nul.
func pathspecs(paths []string) []byte { return []byte(strings.Join(paths, "\x00")) }

// maxPathArgs is about how many bytes of paths one git is given as arguments:
// a command line holds 32 KB on Windows.
const maxPathArgs = 24 << 10

// headPaths are those of paths HEAD has, a file or a folder. git takes the
// paths to list only as arguments, so they are asked for some at a time.
func headPaths(ctx context.Context, root string, paths []string) (map[string]bool, error) {
	in := map[string]bool{}
	for len(paths) > 0 {
		n, size := 0, 0
		for n < len(paths) && (n == 0 || size+len(paths[n]) < maxPathArgs) {
			size += len(paths[n]) + 1
			n++
		}
		out, err := gitOut(ctx, root, nil, append([]string{"--literal-pathspecs", "ls-tree", "-r", "-z", "--name-only", "HEAD", "--"}, paths[:n]...)...)
		if err != nil {
			return nil, err
		}
		for f := range strings.SplitSeq(string(out), "\x00") {
			// And the folders it is in.
			for ; f != "" && f != "." && !in[f]; f = path.Dir(f) {
				in[f] = true
			}
		}
		paths = paths[n:]
	}
	return in, nil
}

func hasDotGitSegment(p string) bool {
	return slices.ContainsFunc(strings.Split(p, "/"), func(seg string) bool {
		return strings.EqualFold(seg, ".git")
	})
}

func checkNoIntermediateSymlink(rootDir *os.Root, clean, orig string) error {
	dir := path.Dir(clean)
	if dir == "." {
		return nil
	}
	prefix := ""
	for seg := range strings.SplitSeq(dir, "/") {
		if prefix == "" {
			prefix = seg
		} else {
			prefix += "/" + seg
		}
		info, err := rootDir.Lstat(filepath.FromSlash(prefix))
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%q traverses a symbolic link", orig)
		}
		if !info.IsDir() {
			return fmt.Errorf("%q traverses non-directory %q", orig, prefix)
		}
	}
	return nil
}

func repoHasHead(ctx context.Context, root string) (bool, error) {
	if _, err := gitOut(ctx, root, nil, "rev-parse", "--verify", "--quiet", "HEAD"); err == nil {
		return true, nil
	} else if ctxErr := ctx.Err(); ctxErr != nil {
		return false, ctxErr
	}
	// HEAD did not resolve: only treat as unborn HEAD inside a valid work
	// tree whose HEAD is an unborn symbolic ref.
	out, err := gitOut(ctx, root, nil, "rev-parse", "--is-inside-work-tree")
	if err != nil {
		return false, cmp.Or(ctx.Err(), err)
	}
	if strings.TrimSpace(string(out)) != "true" {
		return false, errors.New("not inside a git work tree")
	}
	if _, err := gitOut(ctx, root, nil, "symbolic-ref", "--quiet", "HEAD"); err != nil {
		return false, cmp.Or(ctx.Err(), err)
	}
	return false, nil
}

func orErr(err, fallback error) error {
	if err != nil {
		return err
	}
	return fallback
}

// ignore adds paths to the .gitignore at the root, each anchored there.
func ignore(root string, paths []string) error {
	if len(paths) == 0 {
		return errors.New("no files named")
	}
	dir, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer dir.Close()
	const file = ".gitignore"
	var old []byte
	info, err := dir.Lstat(file)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return err
	case info.Mode()&os.ModeSymlink != 0:
		return fmt.Errorf("%s is a symbolic link: %w", file, sandbox.ErrSymlink)
	case !info.Mode().IsRegular():
		return fmt.Errorf("%s is not a regular file", file)
	default:
		f, err := dir.Open(file)
		if err != nil {
			return err
		}
		opened, statErr := f.Stat()
		if statErr != nil {
			_ = f.Close()
			return statErr
		}
		if !opened.Mode().IsRegular() || !os.SameFile(info, opened) {
			_ = f.Close()
			return fmt.Errorf("%s changed during open: %w", file, sandbox.ErrSymlink)
		}
		old, err = io.ReadAll(f)
		closeErr := f.Close()
		if err != nil {
			return err
		}
		if closeErr != nil {
			return closeErr
		}
	}
	have := map[string]bool{}
	for l := range strings.SplitSeq(string(old), "\n") {
		have[strings.TrimSpace(l)] = true
	}
	var b strings.Builder
	b.Write(old)
	if len(old) > 0 && !bytes.HasSuffix(old, []byte("\n")) {
		b.WriteByte('\n')
	}
	for _, p := range paths {
		if err := inWorkTree(p); err != nil || p == "" || strings.ContainsAny(p, "\n\r") {
			return orErr(err, fmt.Errorf("%q cannot be ignored", p))
		}
		line := "/" + strings.TrimPrefix(p, "/")
		if !have[line] {
			b.WriteString(line + "\n")
			have[line] = true
		}
	}
	return sandbox.WriteConfinedFile(dir, file, []byte(b.String()), sandbox.ConfinedWriteOptions{
		FilePerm: 0o644,
		DenyGit:  true,
	})
}

// tag makes Tag at Commit, annotated when there is a message.
func tag(ctx context.Context, r *protocol.GitRun) (string, error) {
	name := r.GetTag()
	if _, err := gitOut(ctx, r.GetRoot(), nil, "check-ref-format", "refs/tags/"+name); err != nil || name == "" || strings.HasPrefix(name, "-") {
		return "", fmt.Errorf("%q is not a tag name", name)
	}
	c, err := commitArg(r.GetCommit())
	if err != nil {
		return "", err
	}
	if msg := strings.TrimSpace(r.GetMessage()); msg != "" {
		return run(ctx, r.GetRoot(), []byte(msg+"\n"), "tag", "-a", "-F", "-", "--", name, c)
	}
	return run(ctx, r.GetRoot(), nil, "tag", "--no-sign", "--", name, c)
}

// resume continues or aborts the operation under way.
func resume(ctx context.Context, root string, abort bool) (string, error) {
	op := Operation(ctx, root)
	switch {
	case op == "":
		return "", errors.New("no merge, rebase, cherry-pick or revert is under way")
	case abort:
		return run(ctx, root, nil, op, "--abort")
	}
	top, err := worktreeTop(ctx, root)
	if err != nil {
		return "", err
	}
	unmerged, err := unmergedFiles(ctx, top)
	if err != nil {
		return "", err
	}
	if len(unmerged) > 0 {
		unresolved, err := conflictedWithMarkers(ctx, top, unmerged)
		if err != nil {
			return "", err
		}
		if len(unresolved) > 0 {
			return "", fmt.Errorf("resolve conflict markers in %s before continuing", strings.Join(unresolved, ", "))
		}
		if _, err := gitOut(ctx, top, nil, append([]string{"--literal-pathspecs", "add", "--"}, unmerged...)...); err != nil {
			return "", err
		}
	}
	if op == "merge" {
		// Finish a merge with a commit of the staged changes.
		return run(ctx, top, nil, "commit", "--no-edit")
	}
	return run(ctx, top, nil, op, "--continue")
}

// Operation is the merge, rebase, cherry-pick or revert under way in the
// work tree at root, "" for none.
func Operation(ctx context.Context, root string) string {
	out, err := gitOut(ctx, root, nil, "rev-parse", "--git-path", "MERGE_HEAD", "--git-path", "rebase-merge",
		"--git-path", "rebase-apply", "--git-path", "CHERRY_PICK_HEAD", "--git-path", "REVERT_HEAD")
	if err != nil {
		return ""
	}
	ops := []string{"merge", "rebase", "rebase", "cherry-pick", "revert"}
	for i, p := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if i >= len(ops) {
			break
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(root, p)
		}
		if _, err := os.Stat(p); err == nil {
			return ops[i]
		}
	}
	return ""
}

// conflicted returns the unmerged files from the active operation.
func conflicted(ctx context.Context, root string) map[string]bool {
	list, err := unmergedFiles(ctx, root)
	if err != nil {
		return nil
	}
	files := make(map[string]bool, len(list))
	for _, p := range list {
		files[p] = true
	}
	return files
}

func unmergedFiles(ctx context.Context, root string) ([]string, error) {
	out, err := gitOut(ctx, root, nil, "diff", "--name-only", "--diff-filter=U", "-z")
	if err != nil {
		return nil, err
	}
	var files []string
	for p := range strings.SplitSeq(string(out), "\x00") {
		if p != "" {
			files = append(files, p)
		}
	}
	slices.Sort(files)
	return slices.Compact(files), nil
}

// conflictedWithMarkers lists unmerged paths that still have conflict markers.
func conflictedWithMarkers(ctx context.Context, top string, unmerged []string) ([]string, error) {
	const (
		markerSuffix = ": leftover conflict marker"
		noWhitespace = "-blank-at-eol,-blank-at-eof,-space-before-tab,-indent-with-non-tab,-tab-in-indent,-cr-at-eol"
	)
	known := make(map[string]bool, len(unmerged))
	var batch, newlinePaths []string
	for _, p := range unmerged {
		known[p] = true
		if strings.ContainsAny(p, "\n\r") {
			newlinePaths = append(newlinePaths, p)
		} else {
			batch = append(batch, p)
		}
	}
	runCheck := func(paths []string) (string, error) {
		args := append([]string{
			"-c", "core.quotePath=false",
			"-c", "core.whitespace=" + noWhitespace,
			"--literal-pathspecs", "diff", "--check", "--",
		}, paths...)
		cmd := gitCommand(ctx, top, nil, args)
		cmd.Env = append(cmd.Env, "LC_ALL=C", "LANG=C")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := safeexec.Output(cmd)
		if err == nil {
			return "", nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return "", ctxErr
		}
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 2 {
			return string(out), nil
		}
		return "", gitErr(err, stderr.String()+"\n"+string(out))
	}
	var flagged []string
	if len(batch) > 0 {
		out, err := runCheck(batch)
		if err != nil {
			return nil, err
		}
		for line := range strings.SplitSeq(out, "\n") {
			line = strings.TrimSuffix(line, "\r")
			rest, ok := strings.CutSuffix(line, markerSuffix)
			if !ok {
				continue
			}
			if i := strings.LastIndexByte(rest, ':'); i > 0 && hasOnlyDigits(rest[i+1:]) && known[rest[:i]] {
				flagged = append(flagged, rest[:i])
			}
		}
	}
	for _, p := range newlinePaths {
		out, err := runCheck([]string{p})
		if err != nil {
			return nil, err
		}
		if strings.Contains(out, markerSuffix) {
			flagged = append(flagged, p)
		}
	}
	slices.Sort(flagged)
	return slices.Compact(flagged), nil
}

func hasOnlyDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// stashes lists the work tree's stashes, the newest first.
func stashes(ctx context.Context, root string) []*protocol.GitStash {
	out, err := gitOut(ctx, root, nil, "stash", "list", "--format=%gd%x00%ct%x00%gs")
	if err != nil {
		return nil
	}
	var list []*protocol.GitStash
	for l := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		f := strings.SplitN(l, "\x00", 3)
		if len(f) < 3 {
			continue
		}
		i, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(f[0], "stash@{"), "}"), 10, 64)
		if err != nil {
			continue
		}
		at, _ := strconv.ParseInt(f[1], 10, 64)
		list = append(list, &protocol.GitStash{Index: i, Message: gitref.ValidText(f[2]), Time: protocol.Time(time.Unix(at, 0))})
	}
	return list
}
