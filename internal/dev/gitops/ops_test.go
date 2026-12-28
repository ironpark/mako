package gitops

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/sys/sandbox"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestStashDiscardAndIgnore(t *testing.T) {
	t.Parallel()
	root, git := cliRepo(t)
	ctx := context.Background()
	write(t, root, "a.txt", "one\n")
	git("add", ".")
	git("commit", "-qm", "first")
	op := func(r *protocol.GitRun) {
		t.Helper()
		r.Root = root
		if _, err := Run(ctx, r); err != nil {
			t.Fatalf("%s: %v", r.GetOp(), err)
		}
	}

	// A stash takes changes and new files, and pops them back.
	write(t, root, "a.txt", "two\n")
	write(t, root, "new.txt", "new\n")
	op(&protocol.GitRun{Op: protocol.GitOpStash, Message: "wip"})
	st, err := Status(t.Context(), root)
	if err != nil || len(st.GetFiles()) != 0 || len(st.GetStashes()) != 1 || !strings.Contains(st.GetStashes()[0].GetMessage(), "wip") {
		t.Fatalf("after stash: %v %v", st, err)
	}
	op(&protocol.GitRun{Op: protocol.GitOpStashPop, Stash: 0})
	if st, _ = Status(t.Context(), root); len(st.GetFiles()) != 2 || len(st.GetStashes()) != 0 {
		t.Fatalf("after pop: %v", st)
	}

	// Discarding puts a tracked file back and removes a new one.
	op(&protocol.GitRun{Op: protocol.GitOpDiscardFiles, Paths: []string{"a.txt", "new.txt"}})
	if b, _ := os.ReadFile(filepath.Join(root, "a.txt")); string(b) != "one\n" {
		t.Fatalf("a.txt %q", b)
	}
	if _, err := os.Stat(filepath.Join(root, "new.txt")); !os.IsNotExist(err) {
		t.Fatal("new.txt is still there")
	}

	// Ignoring writes an anchored line, once.
	write(t, root, "build/out.bin", "x")
	op(&protocol.GitRun{Op: protocol.GitOpIgnore, Paths: []string{"build"}})
	op(&protocol.GitRun{Op: protocol.GitOpIgnore, Paths: []string{"build"}})
	if b, _ := os.ReadFile(filepath.Join(root, ".gitignore")); string(b) != "/build\n" {
		t.Fatalf(".gitignore %q", b)
	}
	if _, err := Run(ctx, &protocol.GitRun{Root: root, Op: protocol.GitOpDiscardFiles, Paths: []string{"../x"}}); err == nil {
		t.Fatal("discarded outside the work tree")
	}
}

func TestBranchesCommitsAndAConflict(t *testing.T) {
	t.Parallel()
	root, git := cliRepo(t)
	ctx := context.Background()
	write(t, root, "a.txt", "base\n")
	git("add", ".")
	git("commit", "-qm", "base")
	base := strings.TrimSpace(git("rev-parse", "HEAD"))
	op := func(r *protocol.GitRun) (string, error) {
		r.Root = root
		return Run(ctx, r)
	}
	must := func(r *protocol.GitRun) {
		t.Helper()
		if _, err := op(r); err != nil {
			t.Fatalf("%s: %v", r.GetOp(), err)
		}
	}

	// A branch from a commit, a commit on it, merged into main.
	must(&protocol.GitRun{Op: protocol.GitOpBranch, Branch: "side", Commit: base})
	write(t, root, "a.txt", "side\n")
	git("commit", "-qam", "side change")
	git("switch", "-q", "main")
	write(t, root, "a.txt", "main\n")
	git("commit", "-qam", "main change")
	if _, err := op(&protocol.GitRun{Op: protocol.GitOpMergeBranch, Branch: "side"}); err == nil {
		t.Fatal("a conflicting merge succeeded")
	}
	st, _ := Status(t.Context(), root)
	if st.GetOperation() != "merge" || len(st.GetFiles()) != 1 || st.GetFiles()[0].GetStatus() != protocol.GitConflicted {
		t.Fatalf("mid-merge status: %v", st)
	}
	must(&protocol.GitRun{Op: protocol.GitOpAbort})
	if st, _ = Status(t.Context(), root); st.GetOperation() != "" || len(st.GetFiles()) != 0 {
		t.Fatalf("after abort: %v", st)
	}

	// Resolved, a merge goes on as a commit.
	_, _ = op(&protocol.GitRun{Op: protocol.GitOpMergeBranch, Branch: "side"})
	write(t, root, "a.txt", "both\n")
	must(&protocol.GitRun{Op: protocol.GitOpContinue})
	if st, _ = Status(t.Context(), root); st.GetOperation() != "" || !strings.Contains(git("log", "-1", "--format=%s"), "Merge") {
		t.Fatalf("after continue: %v", st)
	}

	// A tag, a revert, a detached checkout, and deleting the branch.
	head := strings.TrimSpace(git("rev-parse", "HEAD"))
	must(&protocol.GitRun{Op: protocol.GitOpTag, Tag: "v1", Commit: head, Message: "first"})
	if strings.TrimSpace(git("tag")) != "v1" {
		t.Fatal("no tag")
	}
	write(t, root, "b.txt", "extra\n")
	git("add", "b.txt")
	git("commit", "-qm", "extra")
	must(&protocol.GitRun{Op: protocol.GitOpRevert, Commit: strings.TrimSpace(git("rev-parse", "--short", "HEAD"))})
	if _, err := os.Stat(filepath.Join(root, "b.txt")); !os.IsNotExist(err) {
		t.Fatal("the revert left b.txt")
	}
	must(&protocol.GitRun{Op: protocol.GitOpDetach, Commit: base})
	if b, _ := os.ReadFile(filepath.Join(root, "a.txt")); string(b) != "base\n" {
		t.Fatalf("detached a.txt %q", b)
	}
	git("switch", "-q", "main")
	must(&protocol.GitRun{Op: protocol.GitOpDeleteBranch, Branch: "side"})
	if strings.Contains(git("branch"), "side") {
		t.Fatal("side is still there")
	}
	if _, err := op(&protocol.GitRun{Op: protocol.GitOpDetach, Commit: "--help"}); err == nil {
		t.Fatal("an option passed for a commit")
	}
}

func TestDiscardFilesPreservesOnCanceledCtxAndGitErrors(t *testing.T) {
	root, git := cliRepo(t)
	write(t, root, "a.txt", "one\n")
	git("add", "a.txt")
	git("commit", "-qm", "first")
	write(t, root, "a.txt", "two\n")

	// Canceled context must fail and preserve modified tracked file.
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Run(canceled, &protocol.GitRun{Root: root, Op: protocol.GitOpDiscardFiles, Paths: []string{"a.txt"}}); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ctx err = %v, want context.Canceled", err)
	}
	if b, err := os.ReadFile(filepath.Join(root, "a.txt")); err != nil || string(b) != "two\n" {
		t.Fatalf("a.txt altered on canceled ctx: %q, %v", b, err)
	}

	// Non-repository directory must error and preserve files.
	nonRepo := t.TempDir()
	write(t, nonRepo, "keep.txt", "keep\n")
	if _, err := Run(context.Background(), &protocol.GitRun{Root: nonRepo, Op: protocol.GitOpDiscardFiles, Paths: []string{"keep.txt"}}); err == nil {
		t.Fatal("expected error for non-git directory")
	}
	if b, err := os.ReadFile(filepath.Join(nonRepo, "keep.txt")); err != nil || string(b) != "keep\n" {
		t.Fatalf("keep.txt altered in non-repo: %q, %v", b, err)
	}

	// Failing git ls-tree must NOT fall through to os.RemoveAll on tracked files.
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	binDir := t.TempDir()
	wrapper := filepath.Join(binDir, "git")
	script := "#!/bin/sh\nfor arg in \"$@\"; do\n  if [ \"$arg\" = \"ls-tree\" ]; then\n    echo \"fatal: simulated ls-tree failure\" >&2\n    exit 128\n  fi\ndone\nexec \"" + realGit + "\" \"$@\"\n"
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if _, err := Run(context.Background(), &protocol.GitRun{Root: root, Op: protocol.GitOpDiscardFiles, Paths: []string{"a.txt"}}); err == nil {
		t.Fatal("expected error when ls-tree fails")
	}
	if b, err := os.ReadFile(filepath.Join(root, "a.txt")); err != nil || string(b) != "two\n" {
		t.Fatalf("tracked file deleted/altered on ls-tree error: %q, %v", b, err)
	}
}

func TestDiscardFilesUnbornHead(t *testing.T) {
	t.Parallel()
	root, git := cliRepo(t)
	write(t, root, "staged.txt", "staged\n")
	git("add", "staged.txt")
	write(t, root, "untracked.txt", "untracked\n")

	if _, err := Run(context.Background(), &protocol.GitRun{
		Root:  root,
		Op:    protocol.GitOpDiscardFiles,
		Paths: []string{"staged.txt", "untracked.txt"},
	}); err != nil {
		t.Fatalf("unborn HEAD discardFiles failed: %v", err)
	}
	for _, name := range []string{"staged.txt", "untracked.txt"} {
		if _, err := os.Stat(filepath.Join(root, name)); !os.IsNotExist(err) {
			t.Fatalf("%s still exists after discard on unborn HEAD: %v", name, err)
		}
	}
	if cached := strings.TrimSpace(git("ls-files")); cached != "" {
		t.Fatalf("index not cleared on unborn HEAD: %q", cached)
	}
}

func TestDiscardFilesRejectsSymlinkTraversalAndDotGit(t *testing.T) {
	t.Parallel()
	root, git := cliRepo(t)
	write(t, root, "a.txt", "one\n")
	git("add", "a.txt")
	git("commit", "-qm", "first")
	write(t, root, "a.txt", "modified\n")

	outside := t.TempDir()
	victim := filepath.Join(outside, "victim.txt")
	if err := os.WriteFile(victim, []byte("keep\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Intermediate symlink pointing outside root must be rejected without touching victim or tracked files.
	if err := os.Symlink(outside, filepath.Join(root, "sub")); err != nil {
		t.Fatal(err)
	}
	if _, err := Run(context.Background(), &protocol.GitRun{
		Root:  root,
		Op:    protocol.GitOpDiscardFiles,
		Paths: []string{"a.txt", "sub/victim.txt"},
	}); err == nil {
		t.Fatal("expected error when discarding through an intermediate symlink")
	}
	if b, err := os.ReadFile(victim); err != nil || string(b) != "keep\n" {
		t.Fatalf("outside victim altered via symlink traversal: %q, %v", b, err)
	}
	if b, err := os.ReadFile(filepath.Join(root, "a.txt")); err != nil || string(b) != "modified\n" {
		t.Fatalf("tracked file altered when batch rejected: %q, %v", b, err)
	}

	// Nested intermediate symlink must also be rejected.
	if err := os.MkdirAll(filepath.Join(root, "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "nested", "sub")); err != nil {
		t.Fatal(err)
	}
	if _, err := Run(context.Background(), &protocol.GitRun{
		Root:  root,
		Op:    protocol.GitOpDiscardFiles,
		Paths: []string{"nested/sub/victim.txt"},
	}); err == nil {
		t.Fatal("expected error when discarding through nested intermediate symlink")
	}
	if b, err := os.ReadFile(victim); err != nil || string(b) != "keep\n" {
		t.Fatalf("outside victim altered via nested symlink traversal: %q, %v", b, err)
	}

	// .git metadata paths must be rejected and .git/HEAD left intact.
	headBefore, err := os.ReadFile(filepath.Join(root, ".git", "HEAD"))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{".git", ".git/HEAD", "./.git/config", "sub/.git/HEAD", ".GIT", ".GIT/HEAD", "./.Git/config", "sub/.GIT/HEAD"} {
		if _, err := Run(context.Background(), &protocol.GitRun{
			Root:  root,
			Op:    protocol.GitOpDiscardFiles,
			Paths: []string{p},
		}); err == nil {
			t.Fatalf("expected error for .git metadata path %q", p)
		}
	}
	if headAfter, err := os.ReadFile(filepath.Join(root, ".git", "HEAD")); err != nil || string(headAfter) != string(headBefore) {
		t.Fatalf(".git/HEAD altered: got %q (%v), want %q", headAfter, err, headBefore)
	}

	// Discarding an untracked symlink leaf itself removes only the link, leaving target intact.
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	if _, err := Run(context.Background(), &protocol.GitRun{
		Root:  root,
		Op:    protocol.GitOpDiscardFiles,
		Paths: []string{"link"},
	}); err != nil {
		t.Fatalf("discarding symlink leaf failed: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(root, "link")); !os.IsNotExist(err) {
		t.Fatalf("symlink leaf still exists: %v", err)
	}
	if b, err := os.ReadFile(victim); err != nil || string(b) != "keep\n" {
		t.Fatalf("outside victim altered when discarding symlink leaf: %q, %v", b, err)
	}

	// Nonexistent nested untracked path behaves cleanly without error.
	if _, err := Run(context.Background(), &protocol.GitRun{
		Root:  root,
		Op:    protocol.GitOpDiscardFiles,
		Paths: []string{"missing_dir/file.txt"},
	}); err != nil {
		t.Fatalf("discarding nonexistent nested path failed: %v", err)
	}
}

func TestDiscardFilesLiteralPathspecs(t *testing.T) {
	t.Parallel()
	root, git := cliRepo(t)
	write(t, root, "a.txt", "one\n")
	git("add", "a.txt")
	git("commit", "-qm", "first")
	write(t, root, "a.txt", "modified\n")

	write(t, root, "c.txt", "staged\n")
	git("add", "c.txt")

	// "*" must be treated literally and must NOT unstage c.txt.
	if _, err := Run(context.Background(), &protocol.GitRun{
		Root:  root,
		Op:    protocol.GitOpDiscardFiles,
		Paths: []string{"*"},
	}); err != nil {
		t.Fatalf("discardFiles([*]) failed: %v", err)
	}
	if staged := strings.TrimSpace(git("diff", "--cached", "--name-only")); staged != "c.txt" {
		t.Fatalf("staged files = %q, want %q", staged, "c.txt")
	}
	if b, err := os.ReadFile(filepath.Join(root, "c.txt")); err != nil || string(b) != "staged\n" {
		t.Fatalf("c.txt altered: %q, %v", b, err)
	}

	// ":(top)a.txt" must be treated literally and must NOT revert a.txt.
	if _, err := Run(context.Background(), &protocol.GitRun{
		Root:  root,
		Op:    protocol.GitOpDiscardFiles,
		Paths: []string{":(top)a.txt"},
	}); err != nil {
		t.Fatalf("discardFiles([:(top)a.txt]) failed: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(root, "a.txt")); err != nil || string(b) != "modified\n" {
		t.Fatalf("a.txt reverted via pathspec magic: %q, %v", b, err)
	}
}

func TestDiscardFilesRejectsNonDirectoryParent(t *testing.T) {
	t.Parallel()
	root, git := cliRepo(t)
	write(t, root, "a.txt", "one\n")
	git("add", "a.txt")
	git("commit", "-qm", "first")
	write(t, root, "a.txt", "modified\n")
	write(t, root, "regularfile", "keep\n")

	if _, err := Run(context.Background(), &protocol.GitRun{
		Root:  root,
		Op:    protocol.GitOpDiscardFiles,
		Paths: []string{"a.txt", "regularfile/child"},
	}); err == nil {
		t.Fatal("expected error when discarding path through non-directory parent")
	}
	if b, err := os.ReadFile(filepath.Join(root, "a.txt")); err != nil || string(b) != "modified\n" {
		t.Fatalf("a.txt altered when batch rejected: %q, %v", b, err)
	}
	if b, err := os.ReadFile(filepath.Join(root, "regularfile")); err != nil || string(b) != "keep\n" {
		t.Fatalf("regularfile altered when batch rejected: %q, %v", b, err)
	}
}

func TestContinueRejectsUnresolvedConflictMarkers(t *testing.T) {
	t.Parallel()
	root, git := cliRepo(t)
	ctx := context.Background()
	write(t, root, "a.txt", "base\n")
	git("add", "a.txt")
	git("commit", "-qm", "base")
	base := strings.TrimSpace(git("rev-parse", "HEAD"))

	if _, err := Run(ctx, &protocol.GitRun{Root: root, Op: protocol.GitOpBranch, Branch: "side", Commit: base}); err != nil {
		t.Fatal(err)
	}
	write(t, root, "a.txt", "side\n")
	git("commit", "-qam", "side")
	git("switch", "-q", "main")
	write(t, root, "a.txt", "main\n")
	git("commit", "-qam", "main")

	if _, err := Run(ctx, &protocol.GitRun{Root: root, Op: protocol.GitOpMergeBranch, Branch: "side"}); err == nil {
		t.Fatal("expected merge conflict")
	}

	// Unresolved conflict markers must block continue and keep the file unmerged.
	_, err := Run(ctx, &protocol.GitRun{Root: root, Op: protocol.GitOpContinue})
	if err == nil || !strings.Contains(err.Error(), "a.txt") {
		t.Fatalf("continue with conflict markers err = %v, want error naming a.txt", err)
	}
	if got := Operation(ctx, root); got != "merge" {
		t.Fatalf("operation = %q, want merge", got)
	}
	if !conflicted(ctx, root)["a.txt"] {
		t.Fatal("a.txt was staged despite unresolved conflict markers")
	}

	// A leftover divider marker must also block continue.
	write(t, root, "a.txt", "main\n=======\nside\n")
	_, err = Run(ctx, &protocol.GitRun{Root: root, Op: protocol.GitOpContinue})
	if err == nil || !strings.Contains(err.Error(), "a.txt") {
		t.Fatalf("continue with leftover divider err = %v, want error naming a.txt", err)
	}
	if !conflicted(ctx, root)["a.txt"] {
		t.Fatal("a.txt was staged despite leftover divider marker")
	}

	// Clean resolution with trailing spaces must pass diff check and complete the merge.
	write(t, root, "a.txt", "both   \n")
	if _, err := Run(ctx, &protocol.GitRun{Root: root, Op: protocol.GitOpContinue}); err != nil {
		t.Fatalf("continue after resolution: %v", err)
	}
	if got := Operation(ctx, root); got != "" {
		t.Fatalf("operation after continue = %q, want empty", got)
	}
	if got := git("show", "HEAD:a.txt"); got != "both   \n" {
		t.Fatalf("HEAD:a.txt = %q, want %q", got, "both   \n")
	}
}

func TestContinueStagesOnlyConflictedFiles(t *testing.T) {
	t.Parallel()
	root, git := cliRepo(t)
	ctx := context.Background()
	write(t, root, "a.txt", "base\n")
	write(t, root, "sub/nested.txt", "nested-base\n")
	write(t, root, "unrelated.txt", "clean\n")
	git("add", ".")
	git("commit", "-qm", "base")
	base := strings.TrimSpace(git("rev-parse", "HEAD"))

	if _, err := Run(ctx, &protocol.GitRun{Root: root, Op: protocol.GitOpBranch, Branch: "side", Commit: base}); err != nil {
		t.Fatal(err)
	}
	write(t, root, "a.txt", "side\n")
	write(t, root, "sub/nested.txt", "nested-side\n")
	git("commit", "-qam", "side")
	sideCommit := strings.TrimSpace(git("rev-parse", "HEAD"))

	git("switch", "-q", "main")
	write(t, root, "a.txt", "main\n")
	write(t, root, "sub/nested.txt", "nested-main\n")
	git("commit", "-qam", "main")

	// 1. Merge conflict resolved on disk (unstaged) from a scoped subdirectory while unrelated.txt has unstaged edits.
	if _, err := Run(ctx, &protocol.GitRun{Root: root, Op: protocol.GitOpMergeBranch, Branch: "side"}); err == nil {
		t.Fatal("expected merge conflict")
	}
	write(t, root, "a.txt", "merged-a\n")
	write(t, root, "sub/nested.txt", "merged-nested\n")
	write(t, root, "unrelated.txt", "work in progress\n")

	if _, err := Run(ctx, &protocol.GitRun{Root: filepath.Join(root, "sub"), Op: protocol.GitOpContinue}); err != nil {
		t.Fatalf("continue from subdirectory: %v", err)
	}
	if got := git("show", "HEAD:a.txt"); got != "merged-a\n" {
		t.Fatalf("HEAD:a.txt = %q, want merged-a", got)
	}
	if got := git("show", "HEAD:sub/nested.txt"); got != "merged-nested\n" {
		t.Fatalf("HEAD:sub/nested.txt = %q, want merged-nested", got)
	}
	if got := git("show", "HEAD:unrelated.txt"); got != "clean\n" {
		t.Fatalf("unrelated.txt was committed into merge: %q", got)
	}
	if b, err := os.ReadFile(filepath.Join(root, "unrelated.txt")); err != nil || string(b) != "work in progress\n" {
		t.Fatalf("unrelated.txt on disk = %q, %v", b, err)
	}

	// 2. Cherry-pick conflict where user already staged resolution (len(conflicted) == 0) and unrelated.txt remains unstaged.
	write(t, root, "a.txt", "after-merge\n")
	git("add", "a.txt")
	git("commit", "-qm", "advance a.txt")
	if _, err := Run(ctx, &protocol.GitRun{Root: root, Op: protocol.GitOpCherryPick, Commit: sideCommit}); err == nil {
		t.Fatal("expected cherry-pick conflict")
	}
	write(t, root, "a.txt", "picked-a\n")
	write(t, root, "sub/nested.txt", "picked-nested\n")
	git("add", "--", "a.txt", "sub/nested.txt")

	if _, err := Run(ctx, &protocol.GitRun{Root: root, Op: protocol.GitOpContinue}); err != nil {
		t.Fatalf("continue cherry-pick with pre-staged resolution: %v", err)
	}
	if got := git("show", "HEAD:unrelated.txt"); got != "clean\n" {
		t.Fatalf("unrelated.txt was committed into cherry-pick: %q", got)
	}
	if st := strings.TrimSpace(git("status", "--porcelain")); st != "M unrelated.txt" {
		t.Fatalf("status after cherry-pick continue = %q, want %q", st, "M unrelated.txt")
	}
}

func TestLightweightTagIgnoresTagGPGSign(t *testing.T) {
	t.Parallel()
	root, git := cliRepo(t)
	ctx := context.Background()
	write(t, root, "a.txt", "one\n")
	git("add", "a.txt")
	git("commit", "-qm", "first")
	head := strings.TrimSpace(git("rev-parse", "HEAD"))

	git("config", "tag.gpgsign", "true")
	git("config", "tag.forceSignAnnotated", "true")
	git("config", "gpg.program", "/usr/bin/false")

	if _, err := Run(ctx, &protocol.GitRun{Root: root, Op: protocol.GitOpTag, Tag: "v0.1.0", Commit: head}); err != nil {
		t.Fatalf("lightweight tag failed with tag.gpgsign=true: %v", err)
	}
	if kind := strings.TrimSpace(git("cat-file", "-t", "refs/tags/v0.1.0")); kind != "commit" {
		t.Fatalf("tag object type = %q, want commit", kind)
	}
	if target := strings.TrimSpace(git("rev-parse", "refs/tags/v0.1.0")); target != head {
		t.Fatalf("tag target = %q, want %q", target, head)
	}
}

func TestIgnoreRefusesSymlinkedGitignore(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("symlink creation requires elevated privileges on Windows")
	}
	root, _ := cliRepo(t)
	ctx := context.Background()

	gitConfigPath := filepath.Join(root, ".git", "config")
	origConfig, err := os.ReadFile(gitConfigPath)
	if err != nil {
		t.Fatal(err)
	}

	gitignorePath := filepath.Join(root, ".gitignore")
	if err := os.Symlink(filepath.Join(".git", "config"), gitignorePath); err != nil {
		t.Fatal(err)
	}

	if _, err := Run(ctx, &protocol.GitRun{
		Root:  root,
		Op:    protocol.GitOpIgnore,
		Paths: []string{"build"},
	}); !errors.Is(err, sandbox.ErrSymlink) {
		t.Fatalf("Ignore on symlinked .gitignore -> .git/config err = %v, want sandbox.ErrSymlink", err)
	}

	afterConfig, err := os.ReadFile(gitConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(afterConfig) != string(origConfig) {
		t.Fatalf(".git/config was modified through symlinked .gitignore:\nwant:\n%s\ngot:\n%s", origConfig, afterConfig)
	}

	// Also refuse a directory at .gitignore.
	if err := os.Remove(gitignorePath); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(gitignorePath, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := Run(ctx, &protocol.GitRun{
		Root:  root,
		Op:    protocol.GitOpIgnore,
		Paths: []string{"build"},
	}); err == nil {
		t.Fatal("Ignore succeeded when .gitignore is a directory")
	}
}

// A file one side changed and the other deleted is resolved to either side:
// to the change, or to there being no file; along with a file both changed.
func TestResolveConflictWithADeletedSide(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		side string
		want map[string]string // "" for no file
	}{
		{protocol.GitConflictOurs, map[string]string{"theirs-deleted.txt": "ours\n", "ours-deleted.txt": "", "both.txt": "ours\n"}},
		{protocol.GitConflictTheirs, map[string]string{"theirs-deleted.txt": "", "ours-deleted.txt": "theirs\n", "both.txt": "theirs\n"}},
	} {
		t.Run(tc.side, func(t *testing.T) {
			root, git := cliRepo(t)
			var paths []string
			for p := range tc.want {
				paths = append(paths, p)
				write(t, root, p, "base\n")
			}
			git("add", ".")
			git("commit", "-qm", "base")
			git("switch", "-qc", "other")
			git("rm", "-q", "theirs-deleted.txt")
			write(t, root, "ours-deleted.txt", "theirs\n")
			write(t, root, "both.txt", "theirs\n")
			git("commit", "-qam", "theirs")
			git("switch", "-q", "main")
			git("rm", "-q", "ours-deleted.txt")
			write(t, root, "theirs-deleted.txt", "ours\n")
			write(t, root, "both.txt", "ours\n")
			git("commit", "-qam", "ours")
			if _, err := Run(t.Context(), &protocol.GitRun{Root: root, Op: protocol.GitOpMergeBranch, Branch: "other"}); err == nil {
				t.Fatal("no conflict")
			}
			if _, err := Run(t.Context(), &protocol.GitRun{Root: root, Op: protocol.GitOpResolveConflict, Paths: paths, ConflictSide: tc.side}); err != nil {
				t.Fatal(err)
			}
			if left := git("ls-files", "-u"); left != "" {
				t.Errorf("left unmerged:\n%s", left)
			}
			for p, want := range tc.want {
				got, err := os.ReadFile(filepath.Join(root, p))
				if string(got) != want || (want == "") != os.IsNotExist(err) {
					t.Errorf("%s: %q, %v; want %q", p, got, err, want)
				}
			}
			if diff := git("diff", "--name-only"); diff != "" {
				t.Errorf("not staged:\n%s", diff)
			}
		})
	}
}

// Discarding many files, changed, new and staged, takes a few gits, not some
// for each, and leaves what was not named.
func TestDiscardManyFiles(t *testing.T) {
	t.Parallel()
	root, git := cliRepo(t)
	const n = 120
	var paths []string
	for i := range n {
		p := fmt.Sprintf("dir %d/tracked-%s-%d.txt", i%7, strings.Repeat("x", 100), i)
		write(t, root, p, "one\n")
		paths = append(paths, p)
	}
	write(t, root, "gone/a.txt", "one\n")
	write(t, root, "keep.txt", "one\n")
	git("add", ".")
	git("commit", "-qm", "first")
	for i, p := range paths[:n] {
		write(t, root, p, "two\n")
		if i%2 == 0 {
			git("add", "--", p)
		}
		added := fmt.Sprintf("dir %d/new-%d.txt", i%7, i)
		write(t, root, added, "new\n")
		if i%20 == 0 {
			git("add", "--", added)
		}
		paths = append(paths, added)
	}
	git("rm", "-rq", "gone")
	write(t, root, "keep.txt", "two\n")
	write(t, root, "new dir/a.txt", "new\n")
	git("add", "new dir")
	paths = append(paths, "gone", "new dir")

	gits := 0
	ctx := WithGitCommandObserver(t.Context(), func(string, []string) { gits++ })
	if _, err := Run(ctx, &protocol.GitRun{Root: root, Op: protocol.GitOpDiscardFiles, Paths: paths}); err != nil {
		t.Fatal(err)
	}
	if got := git("status", "--porcelain"); got != " M keep.txt\n" {
		t.Errorf("left:\n%s", got)
	}
	if gits > 6 {
		t.Errorf("%d gits for %d paths", gits, len(paths))
	}
}

func BenchmarkDiscardNewFiles(b *testing.B) {
	root := b.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"-c", "user.name=T", "-c", "user.email=t@example.com", "commit", "-q", "--allow-empty", "-m", "first"}} {
		if out, err := exec.Command("git", append([]string{"-C", root}, args...)...).CombinedOutput(); err != nil {
			b.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	var paths []string
	for i := range 200 {
		paths = append(paths, fmt.Sprintf("%d.txt", i))
	}
	for b.Loop() {
		b.StopTimer()
		for _, p := range paths {
			if err := os.WriteFile(filepath.Join(root, p), []byte("new\n"), 0o600); err != nil {
				b.Fatal(err)
			}
		}
		b.StartTimer()
		if _, err := Run(b.Context(), &protocol.GitRun{Root: root, Op: protocol.GitOpDiscardFiles, Paths: paths}); err != nil {
			b.Fatal(err)
		}
	}
}
