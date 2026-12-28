package gitops

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// cliRepo makes an empty repository with the git program, which the
// history and its operations need.
func cliRepo(t *testing.T) (string, func(args ...string) string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	root := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", root, "-c", "user.name=T", "-c", "user.email=t@example.com"}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GCM_INTERACTIVE=never", "GIT_EDITOR=true")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	run("init", "-q", "-b", "main")
	run("config", "user.name", "T")
	run("config", "user.email", "t@example.com")
	run("config", "commit.gpgsign", "false")
	return root, run
}

func TestLogShowAndCommitDiff(t *testing.T) {
	t.Parallel()
	root, run := cliRepo(t)
	ctx := context.Background()
	if h, err := Log(ctx, root, 0, ""); err != nil || len(h.GetCommits()) != 0 || h.GetCurrent() != "main" {
		t.Fatalf("empty log=%+v %v", h, err)
	}
	write(t, root, "a.txt", "one\ntwo\n")
	write(t, root, "old.txt", "keep\nkeep\nkeep\n")
	run("add", "-A")
	run("commit", "-q", "-m", "first")
	write(t, root, "a.txt", "one\nTWO\nthree\n")
	run("mv", "old.txt", "new.txt")
	write(t, root, "bin.dat", "\x00\x01")
	run("add", "-A")
	run("commit", "-q", "-m", "second\n\nthe body")
	run("tag", "v1")

	h, err := Log(ctx, root, 0, "")
	if err != nil || len(h.GetCommits()) != 2 || h.GetMore() {
		t.Fatalf("log=%+v %v", h, err)
	}
	top := h.GetCommits()[0]
	if top.GetSubject() != "second" || len(top.GetParents()) != 1 || top.GetParents()[0] != h.GetCommits()[1].GetHash() || top.GetAuthor() != "T" || !slices.Contains(top.GetRefs(), "tag: v1") {
		t.Fatalf("top=%+v", top)
	}
	if h, _ := Log(ctx, root, 1, ""); len(h.GetCommits()) != 1 || !h.GetMore() {
		t.Fatalf("capped log=%+v", h)
	}
	if again, _ := Log(ctx, root, 0, h.GetFingerprint()); !again.GetUnchanged() || again.GetCommits() != nil {
		t.Fatalf("an unchanged history read again: %+v", again)
	}

	info, err := Show(ctx, root, top.GetHash())
	if err != nil || info.GetBody() != "the body" || info.GetEmail() != "t@example.com" {
		t.Fatalf("show=%+v %v", info, err)
	}
	want := []*protocol.GitFile{
		{Path: "a.txt", Status: protocol.GitModified, Added: 2, Removed: 1},
		{Path: "bin.dat", Status: protocol.GitAdded, Binary: true},
		{Path: "new.txt", From: "old.txt", Status: protocol.GitRenamed},
	}
	if !protocol.Equal(info.GetFiles(), want) {
		t.Fatalf("files=%+v", info.GetFiles())
	}
	root0, _ := Show(ctx, root, h.GetCommits()[1].GetHash())
	if len(root0.GetFiles()) != 2 || root0.GetFiles()[0].GetStatus() != protocol.GitAdded || root0.GetFiles()[0].GetAdded() != 2 {
		t.Fatalf("root commit files=%+v", root0.GetFiles())
	}

	d, err := CommitDiff(ctx, root, top.GetHash(), "a.txt", "")
	var ops string
	for _, l := range d.GetLines() {
		ops += l.GetOp()
	}
	if err != nil || ops != "@ -++" {
		t.Fatalf("diff=%+v %v", d, err)
	}
	if d, _ := CommitDiff(ctx, root, top.GetHash(), "bin.dat", ""); !d.GetBinary() {
		t.Fatal("binary not told")
	}
	if _, err := Show(ctx, root, "HEAD; rm -rf"); err == nil {
		t.Fatal("not a hash, but shown")
	}
}

func TestRunCommitsBranchesAndPushes(t *testing.T) {
	t.Parallel()
	root, run := cliRepo(t)
	ctx := context.Background()
	write(t, root, "a.txt", "a\n")
	if _, err := Run(ctx, &protocol.GitRun{Root: root, Op: protocol.GitOpCommit, Message: "  "}); err == nil {
		t.Fatal("committed without a message")
	}
	if _, err := Run(ctx, &protocol.GitRun{Root: root, Op: protocol.GitOpCommit, Message: "all"}); err != nil {
		t.Fatal(err)
	}
	// Only the paths named are committed.
	write(t, root, "a.txt", "a2\n")
	write(t, root, "b.txt", "b\n")
	if _, err := Run(ctx, &protocol.GitRun{Root: root, Op: protocol.GitOpCommit, Message: "just b", Paths: []string{"b.txt"}}); err != nil {
		t.Fatal(err)
	}
	if st := strings.TrimSpace(run("status", "--porcelain")); st != "M a.txt" {
		t.Fatalf("status after a partial commit: %q", st)
	}
	if _, err := Run(ctx, &protocol.GitRun{Root: root, Op: protocol.GitOpCommit, Message: "x", Paths: []string{"../escape"}}); err == nil {
		t.Fatal("a path outside the work tree")
	}

	if _, err := Run(ctx, &protocol.GitRun{Root: root, Op: protocol.GitOpBranch, Branch: "feature"}); err != nil {
		t.Fatal(err)
	}
	if _, err := Run(ctx, &protocol.GitRun{Root: root, Op: protocol.GitOpCheckout, Branch: "--orphan"}); err == nil {
		t.Fatal("an option taken as a branch")
	}
	if h, _ := Log(ctx, root, 0, ""); h.GetCurrent() != "feature" {
		t.Fatalf("current=%+v", h)
	}
	if st, _ := Status(t.Context(), root); st.GetBranch() != "feature" || !slices.Equal(st.GetBranches(), []string{"feature", "main"}) {
		t.Fatalf("branches=%+v", st)
	}

	if _, err := Run(ctx, &protocol.GitRun{Root: root, Op: protocol.GitOpPush}); err == nil {
		t.Fatal("pushed with no remote")
	}
	remote := filepath.Join(t.TempDir(), "remote.git")
	if out, err := exec.Command("git", "init", "-q", "--bare", remote).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	run("remote", "add", "origin", remote)
	if _, err := Run(ctx, &protocol.GitRun{Root: root, Op: protocol.GitOpPush}); err != nil {
		t.Fatal(err)
	}
	if _, err := Run(ctx, &protocol.GitRun{Root: root, Op: protocol.GitOpCommit, Message: "ahead", Paths: []string{"a.txt"}}); err != nil {
		t.Fatal(err)
	}
	st, err := Status(t.Context(), root)
	if err != nil || st.GetUpstream() != "origin/feature" || st.GetAhead() != 1 || st.GetBehind() != 0 {
		t.Fatalf("tracking=%+v %v", st, err)
	}
	if _, err := Run(ctx, &protocol.GitRun{Root: root, Op: protocol.GitOpPush}); err != nil {
		t.Fatal(err)
	}
	if _, err := Run(ctx, &protocol.GitRun{Root: root, Op: protocol.GitOpFetch}); err != nil {
		t.Fatal(err)
	}
	if st, _ := Status(t.Context(), root); st.GetAhead() != 0 {
		t.Fatalf("still ahead after push: %+v", st)
	}
}

func TestCheckoutBranchUsedByAnotherWorktree(t *testing.T) {
	t.Parallel()
	root, run := cliRepo(t)
	ctx := context.Background()
	write(t, root, "a.txt", "main\n")
	run("add", "-A")
	run("commit", "-q", "-m", "initial")

	// Create a linked worktree on branch "feat/wt".
	wtPath := filepath.Join(t.TempDir(), "wt-feat")
	run("worktree", "add", "-q", "-b", "feat/wt", wtPath, "main")
	write(t, wtPath, "a.txt", "feat\n")
	run("-C", wtPath, "commit", "-q", "-am", "feat change")

	// 1. Conflicting uncommitted changes in main repo must still block checkout.
	write(t, root, "a.txt", "dirty\n")
	if _, err := Run(ctx, &protocol.GitRun{Root: root, Op: protocol.GitOpCheckout, Branch: "feat/wt"}); err == nil {
		t.Fatal("checkout overwrote conflicting local changes")
	}
	if b, _ := os.ReadFile(filepath.Join(root, "a.txt")); string(b) != "dirty\n" {
		t.Fatalf("local changes altered: %q", b)
	}
	run("checkout", "--", "a.txt")

	// 2. Main repo can switch to a branch already checked out in a linked worktree.
	if _, err := Run(ctx, &protocol.GitRun{Root: root, Op: protocol.GitOpCheckout, Branch: "feat/wt"}); err != nil {
		t.Fatalf("checkout feat/wt from main repo: %v", err)
	}
	if st, err := Status(ctx, root); err != nil || st.GetBranch() != "feat/wt" {
		t.Fatalf("main repo status after checkout = %+v, %v", st, err)
	}

	// Switch main repo back to "main", then switch the linked worktree to "main".
	if _, err := Run(ctx, &protocol.GitRun{Root: root, Op: protocol.GitOpCheckout, Branch: "main"}); err != nil {
		t.Fatalf("checkout main from main repo: %v", err)
	}
	if _, err := Run(ctx, &protocol.GitRun{Root: wtPath, Op: protocol.GitOpCheckout, Branch: "main"}); err != nil {
		t.Fatalf("checkout main from linked worktree: %v", err)
	}
	if st, err := Status(ctx, wtPath); err != nil || st.GetBranch() != "main" {
		t.Fatalf("worktree status after checkout = %+v, %v", st, err)
	}

	// 3. Switching to a branch from a stale/deleted worktree also succeeds.
	staleWT := filepath.Join(t.TempDir(), "wt-stale")
	run("worktree", "add", "-q", "-b", "feat/stale", staleWT, "main")
	if err := os.RemoveAll(staleWT); err != nil {
		t.Fatal(err)
	}
	if _, err := Run(ctx, &protocol.GitRun{Root: root, Op: protocol.GitOpCheckout, Branch: "feat/stale"}); err != nil {
		t.Fatalf("checkout stale worktree branch: %v", err)
	}
	if st, err := Status(ctx, root); err != nil || st.GetBranch() != "feat/stale" {
		t.Fatalf("main repo status after stale checkout = %+v, %v", st, err)
	}
}

// A turn's checkpoint, or a restore's, leaves the history's fingerprint as
// it was: the panel need not read the history again for it.
func TestCheckpointsLeaveTheHistoryFingerprint(t *testing.T) {
	t.Parallel()
	root, run := cliRepo(t)
	ctx := context.Background()
	write(t, root, "a.txt", "one\n")
	run("add", "-A")
	run("commit", "-q", "-m", "init")
	h, err := Log(ctx, root, 0, "")
	if err != nil {
		t.Fatal(err)
	}
	write(t, root, "a.txt", "two\n")
	cp, err := CaptureSnapshot(ctx, root, Checkpoint{Kind: CheckpointTurn, Session: "s"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := RestoreSnapshot(ctx, root, cp.Commit); err != nil {
		t.Fatal(err)
	}
	if again, err := Log(ctx, root, 0, h.GetFingerprint()); err != nil || !again.GetUnchanged() {
		t.Fatalf("checkpoints changed the fingerprint: %+v %v", again, err)
	}
	// A branch still does.
	run("branch", "other")
	if again, err := Log(ctx, root, 0, h.GetFingerprint()); err != nil || again.GetUnchanged() {
		t.Fatalf("a branch left the fingerprint: %+v %v", again, err)
	}
}

func TestAmendOnlyPreservesIndexAndWorkTree(t *testing.T) {
	t.Parallel()
	root, git := cliRepo(t)
	write(t, root, "file", "original\n")
	git("add", ".")
	git("commit", "-m", "initial")
	git("commit", "--allow-empty", "-m", "empty")
	write(t, root, "file", "staged\n")
	git("add", "file")
	write(t, root, "file", "working\n")
	write(t, root, "other", "untracked\n")
	tree := git("rev-parse", "HEAD^{tree}")
	index := git("write-tree")
	diff := git("diff")
	status := git("status", "--porcelain")
	for _, msg := range []string{"new message", ""} {
		if _, err := Run(t.Context(), &protocol.GitRun{Root: root, Op: protocol.GitOpCommit, Amend: true, Message: msg}); err != nil {
			t.Fatal(err)
		}
		if git("log", "-1", "--format=%s") != "new message\n" || git("rev-parse", "HEAD^{tree}") != tree ||
			git("write-tree") != index || git("diff") != diff || git("status", "--porcelain") != status {
			t.Fatalf("amend %q changed more than the message", msg)
		}
	}

	// Both a partial commit and a partial amend leave unrelated staged work alone.
	for _, amend := range []bool{false, true} {
		write(t, root, "other", "selected "+git("rev-parse", "HEAD"))
		if _, err := Run(t.Context(), &protocol.GitRun{Root: root, Op: protocol.GitOpCommit, Paths: []string{"other"}, Message: "selected", Amend: amend}); err != nil {
			t.Fatal(err)
		}
		if git("status", "--porcelain") != "MM file\n" || git("show", "HEAD:file") != "original\n" || git("show", ":file") != "staged\n" {
			t.Fatal("partial commit changed the unselected file")
		}
	}
}

func TestCommitRefusesUnmergedIndex(t *testing.T) {
	t.Parallel()
	root, git := cliRepo(t)
	write(t, root, "file", "base")
	git("add", ".")
	git("commit", "-m", "base")
	git("switch", "-c", "side")
	write(t, root, "file", "side")
	git("commit", "-am", "side")
	git("switch", "main")
	write(t, root, "file", "main")
	git("commit", "-am", "main")
	if err := exec.Command("git", "-C", root, "merge", "side").Run(); err == nil {
		t.Fatal("expected merge conflict")
	}
	write(t, root, "sub/selected", "selected")
	unmerged := git("ls-files", "-u")
	if unmerged == "" {
		t.Fatal("index has no conflict")
	}
	head := git("rev-parse", "HEAD")
	for _, req := range []*protocol.GitRun{
		{Root: root, Message: "all"},
		{Root: filepath.Join(root, "sub"), Message: "partial", Paths: []string{"selected"}},
		{Root: root, Message: "amend", Amend: true},
	} {
		req.Op = protocol.GitOpCommit
		if _, err := Run(t.Context(), req); err == nil || !strings.Contains(err.Error(), "resolve conflicts") {
			t.Fatalf("commit during conflict: %v", err)
		}
		if git("ls-files", "-u") != unmerged || git("rev-parse", "HEAD") != head || git("ls-files", "sub/selected") != "" {
			t.Fatal("refused commit changed the index or HEAD")
		}
	}
}

// A repository whose git shows signatures in its log reads as any other.
func TestLogAndShowWithShownSignatures(t *testing.T) {
	keygen, err := exec.LookPath("ssh-keygen")
	if err != nil {
		t.Skip("no ssh-keygen to sign with")
	}
	t.Setenv("SSH_AUTH_SOCK", "")
	root, git := cliRepo(t)
	key := filepath.Join(t.TempDir(), "key")
	if out, err := exec.Command(keygen, "-q", "-t", "ed25519", "-N", "", "-f", key).CombinedOutput(); err != nil {
		t.Fatalf("ssh-keygen: %v: %s", err, out)
	}
	git("config", "gpg.format", "ssh")
	git("config", "user.signingkey", key)
	git("config", "log.showSignature", "true")
	write(t, root, "a.txt", "one\n")
	git("add", ".")
	git("commit", "-q", "-S", "-m", "signed")
	want := strings.TrimSpace(git("rev-parse", "HEAD"))

	h, err := Log(t.Context(), root, 10, "")
	if err != nil || len(h.GetCommits()) != 1 || h.GetCommits()[0].GetHash() != want || h.GetCommits()[0].GetSubject() != "signed" {
		t.Fatalf("log %v, %v; want %s", h.GetCommits(), err, want)
	}
	info, err := Show(t.Context(), root, want)
	if err != nil || info.GetCommit().GetHash() != want || len(info.GetFiles()) != 1 {
		t.Fatalf("show %v, %v", info, err)
	}
	subject, _, err := gitOutLimited(t.Context(), root, 1024, "show", "-s", "--format=%s", "HEAD")
	if err != nil || strings.TrimSpace(string(subject)) != "signed" {
		t.Fatalf("a draft reads %q, %v", subject, err)
	}
}
