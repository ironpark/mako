package gitops

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/ggrep/regexp"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestWorktreeLifecycle(t *testing.T) {
	t.Parallel()
	root, run := cliRepo(t)
	ctx := context.Background()
	write(t, root, "a.txt", "one\ntwo\n")
	run("add", "-A")
	run("commit", "-q", "-m", "first")

	if _, err := AddWorktree(ctx, root, NewWorktree{Branch: "-x"}); err == nil {
		t.Fatal("an option taken for a branch")
	}
	wt, err := AddWorktree(ctx, root, NewWorktree{Branch: "feat/x", Start: "main"})
	if err != nil {
		t.Fatal(err)
	}
	repo, path, made := wt.Repo, wt.Path, wt.Branch
	if made != "feat/x" || repo != root && !sameDir(repo, root) || filepath.Base(path) != "feat-x" || filepath.Base(filepath.Dir(path)) != filepath.Base(root)+".worktrees" {
		t.Fatalf("repo %s path %s branch %s", repo, path, made)
	}
	t.Cleanup(func() { os.RemoveAll(filepath.Dir(path)) })
	if Branch(path) != "feat/x" {
		t.Fatalf("branch %q", Branch(path))
	}

	// What the worktree did since main: a commit, an edit, a new file.
	write(t, path, "a.txt", "one\nTWO\n")
	git := func(args ...string) { t.Helper(); run(append([]string{"-C", path}, args...)...) }
	git("commit", "-q", "-am", "edit")
	write(t, path, "b.txt", "new\n")
	ch, err := BaseStatus(ctx, path, "main")
	if err != nil {
		t.Fatal(err)
	}
	want := []*protocol.GitFile{
		{Path: "a.txt", Status: protocol.GitModified, Added: 1, Removed: 1},
		{Path: "b.txt", Status: protocol.GitAdded, Added: 1},
	}
	if !protocol.Equal(ch.GetFiles(), want) || ch.GetBranch() != "feat/x" {
		t.Fatalf("changes %+v", ch)
	}
	d, err := BaseDiff(ctx, path, "main", "a.txt", "")
	if err != nil || len(d.GetLines()) != 4 || d.GetLines()[2].GetText() != "two" || d.GetLines()[3].GetText() != "TWO" {
		t.Fatalf("diff %+v %v", d, err)
	}

	w := &protocol.Worktree{Repo: repo, Path: path, Branch: "feat/x", Base: "main"}
	if _, err := RemoveWorktree(ctx, w, RemoveWorktreeOptions{}); err == nil {
		t.Fatal("removed a worktree with changes")
	}
	os.Remove(filepath.Join(path, "b.txt"))
	if out, err := Merge(ctx, w); err != nil {
		t.Fatalf("merge: %v %s", err, out)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "a.txt")); string(b) != "one\nTWO\n" {
		t.Fatalf("merged a.txt %q", b)
	}
	if _, err := RemoveWorktree(ctx, w, RemoveWorktreeOptions{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("worktree left")
	}
	if strings.Contains(run("branch"), "feat/x") {
		t.Fatal("merged branch left")
	}
}

func TestForcedRemoveTakesChangesAndUnmergedBranch(t *testing.T) {
	t.Parallel()
	root, run := cliRepo(t)
	ctx := context.Background()
	write(t, root, "a.txt", "one\n")
	run("add", "-A")
	run("commit", "-q", "-m", "first")
	wt, err := AddWorktree(ctx, root, NewWorktree{Branch: "race/lost", Start: "main"})
	if err != nil {
		t.Fatal(err)
	}
	repo, path, made := wt.Repo, wt.Path, wt.Branch
	t.Cleanup(func() { os.RemoveAll(filepath.Dir(path)) })

	// A commit main does not have, an edit and a new file left in it.
	write(t, path, "a.txt", "two\n")
	run("-C", path, "commit", "-q", "-am", "lost work")
	write(t, path, "a.txt", "three\n")
	write(t, path, "b.txt", "new\n")

	w := &protocol.Worktree{Repo: repo, Path: path, Branch: made, Base: "main"}
	if _, err := RemoveWorktree(ctx, w, RemoveWorktreeOptions{}); err == nil {
		t.Fatal("removed a worktree with changes without force")
	}
	if _, err := RemoveWorktree(ctx, w, RemoveWorktreeOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("worktree left")
	}
	if strings.Contains(run("branch"), made) {
		t.Fatal("unmerged branch left")
	}
}

func TestWorktreeWithoutBranchIsNamedAfterRepo(t *testing.T) {
	t.Parallel()
	root, run := cliRepo(t)
	ctx := context.Background()
	write(t, root, "a.txt", "one\n")
	run("add", "-A")
	run("commit", "-q", "-m", "first")

	named := regexp.MustCompile(`^` + regexp.QuoteMeta(branchStem(filepath.Base(root))) + `-[0-9a-z]{6}$`)
	seen := map[string]bool{}
	for range 2 {
		wt, err := AddWorktree(ctx, root, NewWorktree{Start: "main"})
		if err != nil {
			t.Fatal(err)
		}
		path, made := wt.Path, wt.Branch
		t.Cleanup(func() { os.RemoveAll(filepath.Dir(path)) })
		if !named.MatchString(made) || filepath.Base(path) != made || Branch(path) != made || seen[made] {
			t.Fatalf("branch %q path %s", made, path)
		}
		seen[made] = true
	}
}

func TestBranchStem(t *testing.T) {
	t.Parallel()
	for name, want := range map[string]string{
		"mako":        "mako",
		"My Repo":     "My-Repo",
		"web.app":     "web-app",
		"a--b__c":     "a-b__c",
		"-.lock.":     "lock",
		"..":          "worktree",
		"한글":          "worktree",
		"repo (copy)": "repo-copy",
	} {
		if got := branchStem(name); got != want {
			t.Errorf("branchStem(%q) = %q, want %q", name, got, want)
		}
	}
}

func sameDir(a, b string) bool {
	ra, _ := filepath.EvalSymlinks(a)
	rb, _ := filepath.EvalSymlinks(b)
	return ra == rb
}

func TestDiscardHunkUndoesOnlyThatHunk(t *testing.T) {
	t.Parallel()
	root, run := cliRepo(t)
	var lines []string
	for i := range 20 {
		lines = append(lines, string(rune('a'+i)))
	}
	write(t, root, "f.txt", strings.Join(lines, "\n")+"\n")
	run("add", "-A")
	run("commit", "-q", "-m", "first")
	changed := slices.Clone(lines)
	changed[1] = "B"                            // first hunk
	changed = slices.Insert(changed, 15, "new") // second hunk
	write(t, root, "f.txt", strings.Join(changed, "\n")+"\n")

	d, err := Diff(root, "f.txt", "")
	if err != nil {
		t.Fatal(err)
	}
	var hunks [][]*protocol.DiffLine
	for _, l := range d.GetLines() {
		if l.GetOp() == "@" {
			hunks = append(hunks, nil)
			continue
		}
		hunks[len(hunks)-1] = append(hunks[len(hunks)-1], l)
	}
	if len(hunks) != 2 {
		t.Fatalf("hunks %+v", d.GetLines())
	}
	if err := DiscardHunk(t.Context(), root, "f.txt", hunks[1]); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(filepath.Join(root, "f.txt"))
	want := slices.Clone(lines)
	want[1] = "B"
	if string(got) != strings.Join(want, "\n")+"\n" {
		t.Fatalf("after discard:\n%s", got)
	}
	// The first hunk, read before, no longer matches where it says.
	write(t, root, "f.txt", "other\n")
	if err := DiscardHunk(t.Context(), root, "f.txt", hunks[0]); err == nil {
		t.Fatal("discarded a hunk the file no longer has")
	}
	if err := DiscardHunk(t.Context(), root, "../f.txt", hunks[0]); err == nil {
		t.Fatal("left the work tree")
	}
}

// A hunk the diff was cut in is not the change it is of: with every line
// removed and only some of those added, undoing it would leave the rest of
// the new lines after the old. It is refused, and the file left alone.
func TestDiscardHunkRefusesAHunkCutShort(t *testing.T) {
	t.Parallel()
	root, run := cliRepo(t)
	numbered := func(word string) string {
		var b strings.Builder
		for i := range MaxDiffLines - 1000 {
			fmt.Fprintf(&b, "%s %d\n", word, i)
		}
		return b.String()
	}
	write(t, root, "f.txt", numbered("old"))
	run("add", "-A")
	run("commit", "-q", "-m", "first")
	write(t, root, "f.txt", numbered("new"))
	d, err := Diff(root, "f.txt", "")
	if err != nil {
		t.Fatal(err)
	}
	if !d.GetTruncated() {
		t.Fatal("the diff is whole")
	}
	if err := DiscardHunk(t.Context(), root, "f.txt", d.GetLines()[1:]); err == nil {
		t.Error("discarded part of a hunk")
	}
	if got, _ := os.ReadFile(filepath.Join(root, "f.txt")); string(got) != numbered("new") {
		t.Errorf("the file was written: %d lines", strings.Count(string(got), "\n"))
	}
}

// A renamed file's hunk is undone against the path HEAD has it at, down to
// the line break its last line lacks, and the file keeps its new name.
func TestDiscardHunkOfARenamedFile(t *testing.T) {
	t.Parallel()
	root, run := cliRepo(t)
	old := strings.Repeat("the same line\n", 20) + "last"
	write(t, root, "before.txt", old)
	run("add", "-A")
	run("commit", "-q", "-m", "first")
	run("mv", "before.txt", "after.txt")
	write(t, root, "after.txt", old+"\nmore\n")
	st, err := Status(t.Context(), root)
	if err != nil || len(st.GetFiles()) != 1 || st.GetFiles()[0].GetFrom() != "before.txt" {
		t.Fatalf("status %v, %v", st, err)
	}
	d, err := Diff(root, "after.txt", "before.txt")
	if err != nil {
		t.Fatal(err)
	}
	if err := DiscardHunk(t.Context(), root, "after.txt", d.GetLines()[1:]); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(root, "after.txt")); string(got) != old {
		t.Fatalf("after discard: %q", got)
	}
}

// A file HEAD has too large to diff has no hunks, as one too large on the
// disk has none: read as empty there, undoing its one hunk would empty it.
func TestAFileTooLargeInHEADHasNoHunks(t *testing.T) {
	t.Parallel()
	root, run := cliRepo(t)
	write(t, root, "big.txt", strings.Repeat("a line\n", maxCounted/7+1))
	run("add", "-A")
	run("commit", "-q", "-m", "first")
	write(t, root, "big.txt", "small\n")
	d, err := Diff(root, "big.txt", "")
	if err != nil || !d.GetBinary() || len(d.GetLines()) != 0 {
		t.Fatalf("diff binary=%v with %d lines, %v", d.GetBinary(), len(d.GetLines()), err)
	}
	if err := DiscardHunk(t.Context(), root, "big.txt", []*protocol.DiffLine{{Op: "+", New: 1, Text: "small"}}); err == nil {
		t.Error("discarded a hunk of it")
	}
	if got, _ := os.ReadFile(filepath.Join(root, "big.txt")); string(got) != "small\n" {
		t.Errorf("the file was written: %q", got)
	}
}
