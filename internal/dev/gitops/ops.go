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
	"strconv"
	"strings"
	"time"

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
		args := []string{"stash", "push", "--include-untracked"}
		if msg := strings.TrimSpace(r.GetMessage()); msg != "" {
			args = append(args, "-m", msg)
		}
		out, err = run(ctx, root, nil, args...)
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

// discardFiles throws away the changes of paths: a tracked file goes back
// to HEAD's, from the index too, and one HEAD does not have is removed.
func discardFiles(ctx context.Context, root string, paths []string) error {
	if len(paths) == 0 {
		return errors.New("no files named")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	cleanPaths := make([]string, len(paths))
	for i, p := range paths {
		if err := inWorkTree(p); err != nil || p == "" {
			return orErr(err, errors.New("an empty path"))
		}
		clean := path.Clean(p)
		rel := filepath.FromSlash(clean)
		if clean == "." || filepath.Clean(p) == "." ||
			filepath.IsAbs(rel) || strings.HasPrefix(filepath.Clean(rel), "..") ||
			hasDotGitSegment(clean) ||
			hasDotGitSegment(filepath.ToSlash(filepath.Clean(rel))) {
			return fmt.Errorf("%q is not a file in the work tree", p)
		}
		cleanPaths[i] = clean
	}
	rootDir, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer rootDir.Close()
	for i, clean := range cleanPaths {
		if err := checkNoIntermediateSymlink(rootDir, clean, paths[i]); err != nil {
			return err
		}
	}
	hasHead, err := repoHasHead(ctx, root)
	if err != nil {
		return err
	}
	var tracked, untracked []string
	if !hasHead {
		untracked = append(untracked, cleanPaths...)
	} else {
		for _, p := range cleanPaths {
			out, err := gitOut(ctx, root, nil, "--literal-pathspecs", "ls-tree", "--name-only", "HEAD", "--", p)
			if err != nil {
				return cmp.Or(ctx.Err(), err)
			}
			if len(bytes.TrimSpace(out)) > 0 {
				tracked = append(tracked, p)
			} else {
				untracked = append(untracked, p)
			}
		}
	}
	if len(tracked) > 0 {
		if _, err := gitOut(ctx, root, nil, append([]string{"--literal-pathspecs", "restore", "--source=HEAD", "--staged", "--worktree", "--"}, tracked...)...); err != nil {
			return cmp.Or(ctx.Err(), err)
		}
	}
	for _, p := range untracked {
		// New to the index, or never added: out of both.
		if _, err := gitOut(ctx, root, nil, "--literal-pathspecs", "rm", "--cached", "--quiet", "--ignore-unmatch", "--", p); err != nil {
			return cmp.Or(ctx.Err(), err)
		}
		if err := rootDir.RemoveAll(filepath.FromSlash(p)); err != nil {
			return err
		}
	}
	return nil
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
	old, err := dir.ReadFile(file)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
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
	return dir.WriteFile(file, []byte(b.String()), 0o644)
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
	// tag.gpgSign would make a light tag a signed annotated one, which asks
	// for a message there is no editor to write and for a key.
	return run(ctx, r.GetRoot(), nil, "-c", "tag.gpgSign=false", "tag", "--", name, c)
}

// resume carries on with the operation under way, or abandons it. Going
// on stages the files the operation left unmerged, and only those: other
// changes to the work tree stay out of its commit. A file that still
// holds a conflict's markers is not resolved, and nothing goes on.
func resume(ctx context.Context, root string, abort bool) (string, error) {
	op := Operation(ctx, root)
	switch {
	case op == "":
		return "", errors.New("no merge, rebase, cherry-pick or revert is under way")
	case abort:
		return run(ctx, root, nil, op, "--abort")
	}
	if err := stageResolved(ctx, root); err != nil {
		return "", err
	}
	switch op {
	case "merge":
		// A merge goes on as a commit of what was resolved.
		return run(ctx, root, nil, "commit", "--no-edit")
	case "rebase":
		// A rebase will not go on beside unstaged changes, and git says
		// only that conflicts remain.
		out, err := gitOut(ctx, root, nil, "diff", "--name-only", "-z")
		if err != nil {
			return "", cmp.Or(ctx.Err(), err)
		}
		if files := strings.FieldsFunc(string(out), func(r rune) bool { return r == 0 }); len(files) > 0 {
			return "", fmt.Errorf("the rebase cannot go on with unstaged changes to %s: stash or discard them first", strings.Join(files, ", "))
		}
	}
	return run(ctx, root, nil, op, "--continue")
}

// stageResolved stages the unmerged files at root, as their work tree has
// them, once none holds a conflict marker.
func stageResolved(ctx context.Context, root string) error {
	paths, err := unmergedPaths(ctx, root)
	if err != nil || len(paths) == 0 {
		return err
	}
	marked, err := withConflictMarkers(ctx, root, paths)
	if err != nil {
		return err
	}
	if len(marked) > 0 {
		return fmt.Errorf("conflict markers remain in %s: resolve them before continuing", strings.Join(marked, ", "))
	}
	// -A stages a file the resolution deleted as removed.
	list := []byte(strings.Join(paths, "\x00") + "\x00")
	_, err = gitOut(ctx, root, list, "--literal-pathspecs", "add", "-A", "--pathspec-from-file=-", "--pathspec-file-nul")
	return err
}

// withConflictMarkers are those of paths, unmerged files at root, whose
// work tree file still holds a conflict marker. A file the resolution
// deleted, a link or a binary file has none.
func withConflictMarkers(ctx context.Context, root string, paths []string) ([]string, error) {
	sizes, err := conflictMarkerSizes(ctx, root, paths)
	if err != nil {
		return nil, err
	}
	dir, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	var marked []string
	for _, p := range paths {
		name := filepath.FromSlash(p)
		info, err := dir.Lstat(name)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !info.Mode().IsRegular() {
			continue
		}
		data, err := dir.ReadFile(name)
		if err != nil {
			return nil, err
		}
		if hasConflictMarker(data, cmp.Or(sizes[p], defaultConflictMarkerSize)) {
			marked = append(marked, p)
		}
	}
	return marked, nil
}

// defaultConflictMarkerSize is how long git makes a conflict's markers
// unless the conflict-marker-size attribute says otherwise.
const defaultConflictMarkerSize = 7

// conflictMarkerSizes are the conflict-marker-size attributes of paths that
// set one.
func conflictMarkerSizes(ctx context.Context, root string, paths []string) (map[string]int, error) {
	list := []byte(strings.Join(paths, "\x00") + "\x00")
	out, err := gitOut(ctx, root, list, "check-attr", "-z", "--stdin", "conflict-marker-size")
	if err != nil {
		return nil, err
	}
	sizes := map[string]int{}
	// Each path's answer is path NUL attribute NUL value NUL.
	f := strings.Split(string(out), "\x00")
	for i := 0; i+2 < len(f); i += 3 {
		if n, err := strconv.Atoi(f[i+2]); err == nil && n > 0 {
			sizes[f[i]] = n
		}
	}
	return sizes, nil
}

// hasConflictMarker reports whether data, a text file, has a line that
// is a conflict marker as `git diff --check` sees one: size of '<', '=',
// '>' or '|' followed by white space or the line's end.
func hasConflictMarker(data []byte, size int) bool {
	if size <= 0 || bytes.IndexByte(data, 0) >= 0 {
		return false
	}
	for line := range bytes.Lines(data) {
		if len(line) < size {
			continue
		}
		c := line[0]
		if c != '<' && c != '=' && c != '>' && c != '|' {
			continue
		}
		if bytes.Count(line[:size], []byte{c}) != size {
			continue
		}
		if len(line) == size || isSpace(line[size]) {
			return true
		}
	}
	return false
}

func isSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f'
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

// conflicted are the files the operation under way left unmerged.
func conflicted(ctx context.Context, root string) map[string]bool {
	paths, err := unmergedPaths(ctx, root)
	if err != nil {
		return nil
	}
	files := make(map[string]bool, len(paths))
	for _, p := range paths {
		files[p] = true
	}
	return files
}

// unmergedPaths are the files the operation under way left unmerged.
func unmergedPaths(ctx context.Context, root string) ([]string, error) {
	out, err := gitOut(ctx, root, nil, "diff", "--name-only", "--diff-filter=U", "-z")
	if err != nil {
		return nil, cmp.Or(ctx.Err(), err)
	}
	var paths []string
	for p := range strings.SplitSeq(string(out), "\x00") {
		if p != "" {
			paths = append(paths, p)
		}
	}
	return paths, nil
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
		list = append(list, &protocol.GitStash{Index: i, Message: f[2], Time: protocol.Time(time.Unix(at, 0))})
	}
	return list
}
