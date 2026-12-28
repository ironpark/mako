package gitops

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestResetSoftAndMixedAndRejectsHard(t *testing.T) {
	t.Parallel()
	root, git := cliRepo(t)
	ctx := t.Context()

	write(t, root, "a.txt", "one\n")
	git("add", "a.txt")
	git("commit", "-qm", "first")
	firstSHA := strings.TrimSpace(git("rev-parse", "HEAD"))

	write(t, root, "a.txt", "two\n")
	write(t, root, "b.txt", "b\n")
	git("add", ".")
	git("commit", "-qm", "second")
	secondSHA := strings.TrimSpace(git("rev-parse", "HEAD"))

	// Reject hard reset, empty mode, unknown modes, and unsafe targets.
	for _, tc := range []struct {
		name   string
		commit string
		mode   string
	}{
		{"hard", "HEAD~1", "hard"},
		{"hard-sha", firstSHA, "hard"},
		{"empty-mode", "HEAD~1", ""},
		{"keep", "HEAD~1", "keep"},
		{"merge", "HEAD~1", "merge"},
		{"head-tilde-2", "HEAD~2", protocol.GitResetSoft},
		{"branch-name", "main", protocol.GitResetSoft},
		{"flag-injection", "--hard", protocol.GitResetSoft},
		{"empty-target", "", protocol.GitResetSoft},
	} {
		t.Run("reject-"+tc.name, func(t *testing.T) {
			if _, err := Run(ctx, &protocol.GitRun{
				Root:      root,
				Op:        protocol.GitOpReset,
				Commit:    tc.commit,
				ResetMode: tc.mode,
			}); err == nil {
				t.Fatalf("expected error for reset target=%q mode=%q", tc.commit, tc.mode)
			}
			if got := strings.TrimSpace(git("rev-parse", "HEAD")); got != secondSHA {
				t.Fatalf("HEAD moved on rejected reset: got %s, want %s", got, secondSHA)
			}
		})
	}

	// Soft reset HEAD~1 moves HEAD back and keeps changes staged in index.
	if _, err := Run(ctx, &protocol.GitRun{
		Root:      root,
		Op:        protocol.GitOpReset,
		Commit:    "HEAD~1",
		ResetMode: protocol.GitResetSoft,
	}); err != nil {
		t.Fatalf("soft reset HEAD~1: %v", err)
	}
	if got := strings.TrimSpace(git("rev-parse", "HEAD")); got != firstSHA {
		t.Fatalf("HEAD after soft reset = %s, want %s", got, firstSHA)
	}
	staged := strings.TrimSpace(git("diff", "--cached", "--name-only"))
	if !strings.Contains(staged, "a.txt") || !strings.Contains(staged, "b.txt") {
		t.Fatalf("soft reset did not preserve staged changes: %q", staged)
	}

	// Commit again and test mixed reset by explicit SHA.
	git("commit", "-qm", "second again")
	if _, err := Run(ctx, &protocol.GitRun{
		Root:      root,
		Op:        protocol.GitOpReset,
		Commit:    firstSHA,
		ResetMode: protocol.GitResetMixed,
	}); err != nil {
		t.Fatalf("mixed reset by SHA: %v", err)
	}
	if got := strings.TrimSpace(git("rev-parse", "HEAD")); got != firstSHA {
		t.Fatalf("HEAD after mixed reset = %s, want %s", got, firstSHA)
	}
	if staged := strings.TrimSpace(git("diff", "--cached", "--name-only")); staged != "" {
		t.Fatalf("mixed reset left staged changes: %q", staged)
	}
	if b, err := os.ReadFile(filepath.Join(root, "a.txt")); err != nil || string(b) != "two\n" {
		t.Fatalf("mixed reset lost working tree change: %q, %v", b, err)
	}
}

func TestResolveConflictOursAndTheirs(t *testing.T) {
	t.Parallel()
	root, git := cliRepo(t)
	ctx := t.Context()

	write(t, root, "a.txt", "base-a\n")
	write(t, root, "sub/b.txt", "base-b\n")
	write(t, root, "clean.txt", "clean\n")
	git("add", ".")
	git("commit", "-qm", "base")

	git("switch", "-qc", "side")
	write(t, root, "a.txt", "theirs-a\n")
	write(t, root, "sub/b.txt", "theirs-b\n")
	git("commit", "-qam", "side changes")

	git("switch", "-q", "main")
	write(t, root, "a.txt", "ours-a\n")
	write(t, root, "sub/b.txt", "ours-b\n")
	git("commit", "-qam", "main changes")

	if _, err := Run(ctx, &protocol.GitRun{Root: root, Op: protocol.GitOpMergeBranch, Branch: "side"}); err == nil {
		t.Fatal("expected merge conflict")
	}

	// Validation errors: bad side, empty paths, non-conflicted file, traversal, .git, symlink.
	outside := t.TempDir()
	write(t, outside, "ext.txt", "ext\n")
	if err := os.Symlink(outside, filepath.Join(root, "symdir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "ext.txt"), filepath.Join(root, "symleaf.txt")); err != nil {
		t.Fatal(err)
	}

	for _, r := range []*protocol.GitRun{
		{Root: root, Op: protocol.GitOpResolveConflict, Paths: []string{"a.txt"}, ConflictSide: ""},
		{Root: root, Op: protocol.GitOpResolveConflict, Paths: []string{"a.txt"}, ConflictSide: "both"},
		{Root: root, Op: protocol.GitOpResolveConflict, Paths: nil, ConflictSide: protocol.GitConflictOurs},
		{Root: root, Op: protocol.GitOpResolveConflict, Paths: []string{"clean.txt"}, ConflictSide: protocol.GitConflictOurs},
		{Root: root, Op: protocol.GitOpResolveConflict, Paths: []string{"../escape.txt"}, ConflictSide: protocol.GitConflictOurs},
		{Root: root, Op: protocol.GitOpResolveConflict, Paths: []string{".git/HEAD"}, ConflictSide: protocol.GitConflictOurs},
		{Root: root, Op: protocol.GitOpResolveConflict, Paths: []string{"symdir/ext.txt"}, ConflictSide: protocol.GitConflictOurs},
		{Root: root, Op: protocol.GitOpResolveConflict, Paths: []string{"symleaf.txt"}, ConflictSide: protocol.GitConflictOurs},
	} {
		if _, err := Run(ctx, r); err == nil {
			t.Fatalf("resolve_conflict accepted invalid request: %+v", r)
		}
	}

	// Resolve a.txt with ours from repo root.
	if _, err := Run(ctx, &protocol.GitRun{
		Root:         root,
		Op:           protocol.GitOpResolveConflict,
		Paths:        []string{"a.txt"},
		ConflictSide: protocol.GitConflictOurs,
	}); err != nil {
		t.Fatalf("resolve a.txt ours: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(root, "a.txt")); err != nil || string(b) != "ours-a\n" {
		t.Fatalf("a.txt after ours = %q, %v", b, err)
	}
	// Calling resolve_conflict again on already-resolved a.txt must fail (not unmerged anymore).
	if _, err := Run(ctx, &protocol.GitRun{
		Root:         root,
		Op:           protocol.GitOpResolveConflict,
		Paths:        []string{"a.txt"},
		ConflictSide: protocol.GitConflictTheirs,
	}); err == nil {
		t.Fatal("resolve_conflict accepted already-resolved file")
	}

	// Resolve sub/b.txt with theirs invoked from the subfolder root.
	if _, err := Run(ctx, &protocol.GitRun{
		Root:         filepath.Join(root, "sub"),
		Op:           protocol.GitOpResolveConflict,
		Paths:        []string{"b.txt"},
		ConflictSide: protocol.GitConflictTheirs,
	}); err != nil {
		t.Fatalf("resolve sub/b.txt theirs from subfolder: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(root, "sub", "b.txt")); err != nil || string(b) != "theirs-b\n" {
		t.Fatalf("sub/b.txt after theirs = %q, %v", b, err)
	}

	// Remove test symlinks before finishing merge cleanly.
	_ = os.Remove(filepath.Join(root, "symdir"))
	_ = os.Remove(filepath.Join(root, "symleaf.txt"))

	if _, err := Run(ctx, &protocol.GitRun{Root: root, Op: protocol.GitOpContinue}); err != nil {
		t.Fatalf("continue after resolve_conflict: %v", err)
	}
	st, err := Status(ctx, root)
	if err != nil || st.GetOperation() != "" {
		t.Fatalf("status after continue = %+v, %v", st, err)
	}
}

func TestForcePushWithLeaseAndDefaultBranchProtection(t *testing.T) {
	t.Parallel()
	root, git := cliRepo(t)
	ctx := t.Context()

	remote := filepath.Join(t.TempDir(), "remote.git")
	if out, err := exec.Command("git", "init", "-q", "--bare", remote).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	git("remote", "add", "origin", remote)

	write(t, root, "a.txt", "one\n")
	git("add", "a.txt")
	git("commit", "-qm", "init")
	if _, err := Run(ctx, &protocol.GitRun{Root: root, Op: protocol.GitOpPush}); err != nil {
		t.Fatalf("initial push main: %v", err)
	}

	// 1. Refuse force-pushing main.
	if _, err := Run(ctx, &protocol.GitRun{Root: root, Op: protocol.GitOpPush, Force: true}); err == nil || !strings.Contains(err.Error(), "default branch") {
		t.Fatalf("force push main = %v, want default branch refusal", err)
	}

	// 2. Refuse force-pushing custom default branch recorded in refs/remotes/origin/HEAD.
	git("switch", "-qc", "trunk")
	if _, err := Run(ctx, &protocol.GitRun{Root: root, Op: protocol.GitOpPush}); err != nil {
		t.Fatalf("push trunk: %v", err)
	}
	git("symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/trunk")
	if _, err := Run(ctx, &protocol.GitRun{Root: root, Op: protocol.GitOpPush, Force: true}); err == nil || !strings.Contains(err.Error(), "default branch") {
		t.Fatalf("force push trunk = %v, want default branch refusal", err)
	}

	// 3. Refuse force-pushing from detached HEAD.
	headSHA := strings.TrimSpace(git("rev-parse", "HEAD"))
	git("switch", "-q", "--detach", headSHA)
	if _, err := Run(ctx, &protocol.GitRun{Root: root, Op: protocol.GitOpPush, Force: true}); err == nil || !strings.Contains(err.Error(), "detached") {
		t.Fatalf("force push detached = %v, want detached refusal", err)
	}

	// 4. Non-default feature branch force-push uses --force-with-lease (NEVER bare --force/-f).
	git("switch", "-qc", "feat/force-test")
	write(t, root, "a.txt", "feat-1\n")
	git("commit", "-qam", "feat 1")
	if _, err := Run(ctx, &protocol.GitRun{Root: root, Op: protocol.GitOpPush}); err != nil {
		t.Fatalf("push feat: %v", err)
	}

	write(t, root, "a.txt", "feat-amended\n")
	git("commit", "-qa", "--amend", "-m", "feat 1 amended")

	var observed [][]string
	obsCtx := WithGitCommandObserver(ctx, func(_ string, args []string) {
		observed = append(observed, args)
	})
	if _, err := Run(obsCtx, &protocol.GitRun{Root: root, Op: protocol.GitOpPush, Force: true}); err != nil {
		t.Fatalf("force push feat: %v", err)
	}
	sawPush := false
	for _, args := range observed {
		if len(args) > 0 && args[0] == "push" {
			sawPush = true
			if !slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, "--force-with-lease=refs/heads/feat/force-test:") }) {
				t.Fatalf("push args missing an explicit lease on the branch: %v", args)
			}
			if args[len(args)-1] != "HEAD:refs/heads/feat/force-test" {
				t.Fatalf("push args missing the explicit refspec: %v", args)
			}
			if slices.Contains(args, "--force") || slices.Contains(args, "-f") {
				t.Fatalf("push args used bare force flag: %v", args)
			}
			if !isRemoteGitCommand(args) {
				t.Fatalf("push args would bypass HTTPS auth helper injection: %v", args)
			}
		}
	}
	if !sawPush {
		t.Fatalf("no git push command observed: %v", observed)
	}

	// 5. Only the branch is pushed, whatever push.default says: under
	// matching a bare push would also rewind the remote's main to the
	// local main, left behind it.
	git("switch", "-q", "main")
	write(t, root, "m.txt", "main moves on\n")
	git("add", "m.txt")
	git("commit", "-qm", "main moves on")
	git("push", "-q", "origin", "main")
	remoteMain := strings.TrimSpace(git("rev-parse", "HEAD"))
	git("reset", "-q", "--hard", "HEAD~1")
	git("fetch", "-q", "origin")
	git("switch", "-q", "feat/force-test")
	git("config", "push.default", "matching")
	write(t, root, "a.txt", "feat-amended-again\n")
	git("commit", "-qa", "--amend", "-m", "feat 1 amended again")
	if _, err := Run(ctx, &protocol.GitRun{Root: root, Op: protocol.GitOpPush, Force: true}); err != nil {
		t.Fatalf("force push under push.default=matching: %v", err)
	}
	if got, err := exec.Command("git", "--git-dir", remote, "rev-parse", "refs/heads/main").Output(); err != nil || strings.TrimSpace(string(got)) != remoteMain {
		t.Fatalf("remote main = %q, %v; want it left at %s", got, err, remoteMain)
	}
	if got, _ := exec.Command("git", "--git-dir", remote, "rev-parse", "refs/heads/feat/force-test").Output(); strings.TrimSpace(string(got)) != strings.TrimSpace(git("rev-parse", "HEAD")) {
		t.Fatalf("remote feat/force-test = %q, want the local branch", got)
	}
	git("config", "--unset", "push.default")

	// 6. Lease safety: a concurrent commit pushed by another clone makes --force-with-lease fail.
	other := filepath.Join(t.TempDir(), "other")
	if out, err := exec.Command("git", "clone", "-q", "-b", "feat/force-test", remote, other).CombinedOutput(); err != nil {
		t.Fatalf("clone other: %v %s", err, out)
	}
	runOther := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", other}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=Other", "GIT_AUTHOR_EMAIL=other@example.com", "GIT_COMMITTER_NAME=Other", "GIT_COMMITTER_EMAIL=other@example.com")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("other git %v: %v %s", args, err, out)
		}
	}
	write(t, other, "other.txt", "remote commit\n")
	runOther("add", "other.txt")
	runOther("commit", "-qm", "concurrent remote commit")
	runOther("push", "-q")

	write(t, root, "a.txt", "local rewrite\n")
	git("commit", "-qa", "--amend", "-m", "local rewrite")
	if _, err := Run(ctx, &protocol.GitRun{Root: root, Op: protocol.GitOpPush, Force: true}); err == nil {
		t.Fatal("force-with-lease overwrote unseen remote commit")
	}
}

func TestStashWithPathsAndShowCommitStashRef(t *testing.T) {
	t.Parallel()
	root, git := cliRepo(t)
	ctx := t.Context()

	write(t, root, "a.txt", "one\n")
	write(t, root, "b.txt", "b-one\n")
	write(t, root, "del.txt", "delete me\n")
	git("add", ".")
	git("commit", "-qm", "init")

	// Reject invalid stash paths.
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "sym")); err != nil {
		t.Fatal(err)
	}
	for _, bad := range [][]string{{"../escape"}, {".git/config"}, {"sym/x"}} {
		if _, err := Run(ctx, &protocol.GitRun{Root: root, Op: protocol.GitOpStash, Paths: bad}); err == nil {
			t.Fatalf("stash accepted invalid paths %v", bad)
		}
	}
	_ = os.Remove(filepath.Join(root, "sym"))

	write(t, root, "a.txt", "two\nthree\n")
	write(t, root, "b.txt", "b-keep\n")
	if err := os.Remove(filepath.Join(root, "del.txt")); err != nil {
		t.Fatal(err)
	}
	write(t, root, "new.txt", "u1\nu2\n")
	write(t, root, "keep.txt", "stay\n")

	// Stash only a.txt, del.txt, and untracked new.txt.
	if _, err := Run(ctx, &protocol.GitRun{
		Root:    root,
		Op:      protocol.GitOpStash,
		Message: "selected stash",
		Paths:   []string{"a.txt", "del.txt", "new.txt"},
	}); err != nil {
		t.Fatalf("stash with paths: %v", err)
	}

	// b.txt and keep.txt must remain untouched in working tree; stashed files reverted.
	if b, _ := os.ReadFile(filepath.Join(root, "a.txt")); string(b) != "one\n" {
		t.Fatalf("a.txt = %q, want one\\n", b)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "b.txt")); string(b) != "b-keep\n" {
		t.Fatalf("b.txt = %q, want b-keep\\n", b)
	}
	if _, err := os.Stat(filepath.Join(root, "new.txt")); !os.IsNotExist(err) {
		t.Fatalf("new.txt still exists after path stash")
	}
	if b, _ := os.ReadFile(filepath.Join(root, "keep.txt")); string(b) != "stay\n" {
		t.Fatalf("keep.txt = %q, want stay\\n", b)
	}

	// Show("stash@{0}") returns metadata and all 3 stashed files including untracked new.txt.
	info, err := Show(ctx, root, "stash@{0}")
	if err != nil {
		t.Fatalf("Show(stash@{0}): %v", err)
	}
	if !strings.Contains(info.GetCommit().GetSubject(), "selected stash") {
		t.Fatalf("stash subject = %q, want 'selected stash'", info.GetCommit().GetSubject())
	}
	if protocol.TimeOf(info.GetCommit().GetTime()).IsZero() {
		t.Fatal("stash commit time is zero")
	}
	byPath := map[string]*protocol.GitFile{}
	for _, f := range info.GetFiles() {
		byPath[f.GetPath()] = f
	}
	if len(byPath) != 3 {
		t.Fatalf("stash files = %+v, want 3 (a.txt, del.txt, new.txt)", info.GetFiles())
	}
	if f := byPath["a.txt"]; f == nil || f.GetStatus() != protocol.GitModified || f.GetAdded() != 2 || f.GetRemoved() != 1 {
		t.Fatalf("a.txt entry = %+v", f)
	}
	if f := byPath["del.txt"]; f == nil || f.GetStatus() != protocol.GitDeleted || f.GetRemoved() != 1 {
		t.Fatalf("del.txt entry = %+v", f)
	}
	if f := byPath["new.txt"]; f == nil || f.GetStatus() != protocol.GitAdded || f.GetAdded() != 2 {
		t.Fatalf("new.txt entry = %+v", f)
	}

	// CommitDiff works for both tracked and untracked files in stash@{0} (and by stash commit hash).
	diffA, err := CommitDiff(ctx, root, "stash@{0}", "a.txt", "")
	if err != nil || len(diffA.GetLines()) == 0 {
		t.Fatalf("CommitDiff(stash@{0}, a.txt) = %+v, %v", diffA, err)
	}
	for _, ref := range []string{"stash@{0}", info.GetCommit().GetHash()} {
		diffU, err := CommitDiff(ctx, root, ref, "new.txt", "")
		if err != nil {
			t.Fatalf("CommitDiff(%s, new.txt): %v", ref, err)
		}
		var addedLines []string
		for _, l := range diffU.GetLines() {
			if l.GetOp() == "+" {
				addedLines = append(addedLines, l.GetText())
			}
		}
		if !slices.Equal(addedLines, []string{"u1", "u2"}) {
			t.Fatalf("CommitDiff(%s, new.txt) added = %v, want [u1 u2]", ref, addedLines)
		}
	}

	// Reject malformed stash refs.
	for _, badRef := range []string{"stash@{-1}", "stash@{abc}", "stash@{0}^1", "stash@{0};id", "stash@{}"} {
		if _, err := Show(ctx, root, badRef); err == nil {
			t.Fatalf("Show accepted malformed ref %q", badRef)
		}
	}
}

func TestListWorktrees(t *testing.T) {
	t.Parallel()
	root, git := cliRepo(t)
	ctx := t.Context()

	write(t, root, "a.txt", "init\n")
	git("add", "a.txt")
	git("commit", "-qm", "init")

	wtDirty := filepath.Join(t.TempDir(), "wt-dirty")
	git("worktree", "add", "-q", "-b", "feat/dirty", wtDirty, "main")
	write(t, wtDirty, "dirty.txt", "untracked\n")

	wtLocked := filepath.Join(t.TempDir(), "wt-locked")
	git("worktree", "add", "-q", "-b", "feat/locked", wtLocked, "main")
	git("worktree", "lock", "--reason", "keep\nworktree /etc", wtLocked)

	wtPrunable := filepath.Join(t.TempDir(), "wt-prunable")
	git("worktree", "add", "-q", "-b", "feat/prunable", wtPrunable, "main")
	if err := os.RemoveAll(wtPrunable); err != nil {
		t.Fatal(err)
	}

	// A path holding a newline and what looks like another record is one
	// worktree, not two, and git status never runs outside the repository.
	wtTricky := filepath.Join(t.TempDir(), "a b\nworktree /etc")
	git("worktree", "add", "-q", "-b", "feat/tricky", wtTricky, "main")

	var (
		mu  sync.Mutex
		ran []string
	)
	obs := WithGitCommandObserver(ctx, func(dir string, args []string) {
		if slices.Contains(args, "status") {
			mu.Lock()
			ran = append(ran, dir)
			mu.Unlock()
		}
	})
	list, err := ListWorktrees(obs, root)
	if err != nil {
		t.Fatalf("ListWorktrees: %v", err)
	}
	if len(list) != 5 {
		t.Fatalf("len(ListWorktrees) = %d, want 5: %+v", len(list), list)
	}
	for _, dir := range ran {
		if dir == "/etc" {
			t.Fatal("git status ran in /etc, a path injected through a worktree's name")
		}
	}
	if !list[0].GetMain() || list[0].GetBranch() != "main" || list[0].GetDirty() || list[0].GetBare() {
		t.Fatalf("main worktree = %+v", list[0])
	}
	byBranch := map[string]*protocol.GitWorktreeListEntry{}
	for _, e := range list {
		byBranch[e.GetBranch()] = e
	}
	if e := byBranch["feat/dirty"]; e == nil || !e.GetDirty() || e.GetMain() || e.GetLocked() || e.GetPrunable() {
		t.Fatalf("dirty worktree = %+v", e)
	}
	if e := byBranch["feat/locked"]; e == nil || !e.GetLocked() || e.GetDirty() || e.GetMain() {
		t.Fatalf("locked worktree = %+v", e)
	}
	if e := byBranch["feat/prunable"]; e == nil || !e.GetPrunable() || e.GetDirty() || e.GetMain() {
		t.Fatalf("prunable worktree = %+v", e)
	}
	if e := byBranch["feat/tricky"]; e == nil || !strings.HasSuffix(e.GetPath(), "/a b\nworktree /etc") {
		t.Fatalf("worktree with a newline in its path = %+v", e)
	}

	// Removing that worktree, and restacking past it, read the same list.
	if err := checkRegistered(ctx, root, wtTricky); err != nil {
		t.Fatalf("checkRegistered(tricky): %v", err)
	}
	if err := checkRegistered(ctx, root, "/etc"); err == nil {
		t.Fatal("checkRegistered took /etc, injected through a worktree's name, for a worktree")
	}
	if err := checkStackFree(ctx, root, []string{"feat/tricky"}); err == nil || !strings.Contains(err.Error(), "checked out") {
		t.Fatalf("checkStackFree(feat/tricky) = %v, want checked out elsewhere", err)
	}
}

// A git before 2.36 has no -z for its worktree list: what its line form
// lists is checked against the repository before anything runs in it, so a
// path holding a newline neither hides nor invents a worktree to act in.
func TestWorktreeListingOnGitWithoutZ(t *testing.T) {
	root, git := cliRepo(t)
	ctx := t.Context()
	write(t, root, "a.txt", "init\n")
	git("add", "a.txt")
	git("commit", "-qm", "init")
	wt := filepath.Join(t.TempDir(), "wt")
	git("worktree", "add", "-q", "-b", "feat/wt", wt, "main")
	write(t, wt, "dirty.txt", "x\n")
	tricky := filepath.Join(t.TempDir(), "a b\nworktree /etc")
	git("worktree", "add", "-q", "-b", "feat/tricky", tricky, "main")

	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	script := "#!/bin/sh\nfor a in \"$@\"; do [ \"$a\" = -z ] && seen=1; [ \"$a\" = worktree ] && wl=1; done\n" +
		"if [ -n \"$seen\" ] && [ -n \"$wl\" ]; then echo \"error: unknown switch \\`z'\" >&2; exit 129; fi\nexec \"" + realGit + "\" \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	var (
		mu  sync.Mutex
		ran []string
	)
	obs := WithGitCommandObserver(ctx, func(dir string, args []string) {
		if slices.Contains(args, "status") {
			mu.Lock()
			ran = append(ran, dir)
			mu.Unlock()
		}
	})
	list, err := ListWorktrees(obs, root)
	if err != nil {
		t.Fatalf("ListWorktrees without -z: %v", err)
	}
	byBranch := map[string]*protocol.GitWorktreeListEntry{}
	for _, e := range list {
		if e.GetPath() == "/etc" {
			t.Fatalf("listed /etc, injected through a worktree's name: %+v", list)
		}
		byBranch[e.GetBranch()] = e
	}
	if e := byBranch["main"]; e == nil || !e.GetMain() {
		t.Fatalf("main worktree missing: %+v", list)
	}
	if e := byBranch["feat/wt"]; e == nil || !e.GetDirty() {
		t.Fatalf("feat/wt = %+v, want listed dirty", e)
	}
	for _, dir := range ran {
		if dir == "/etc" {
			t.Fatal("git status ran in /etc")
		}
	}
	if err := checkRegistered(ctx, root, wt); err != nil {
		t.Fatalf("checkRegistered(wt) without -z: %v", err)
	}
	if err := checkRegistered(ctx, root, "/etc"); err == nil {
		t.Fatal("checkRegistered took /etc for a worktree without -z")
	}
	if err := checkStackFree(ctx, root, []string{"feat/wt"}); err == nil || !strings.Contains(err.Error(), "checked out") {
		t.Fatalf("checkStackFree(feat/wt) without -z = %v, want checked out elsewhere", err)
	}
}

// A branch a tag shares its name with is pushed as itself, not as heads/<b>.
func TestForcePushBranchSharingATagsName(t *testing.T) {
	t.Parallel()
	root, git := cliRepo(t)
	ctx := t.Context()
	remote := filepath.Join(t.TempDir(), "remote.git")
	if out, err := exec.Command("git", "init", "-q", "--bare", remote).CombinedOutput(); err != nil {
		t.Fatalf("%v %s", err, out)
	}
	git("remote", "add", "origin", remote)
	write(t, root, "a.txt", "one\n")
	git("add", "a.txt")
	git("commit", "-qm", "init")
	git("push", "-q", "origin", "main")
	git("switch", "-qc", "release")
	git("tag", "release")
	git("push", "-q", "origin", "refs/heads/release:refs/heads/release")
	git("branch", "-q", "--set-upstream-to=origin/release", "release")
	write(t, root, "a.txt", "two\n")
	git("commit", "-qa", "--amend", "-m", "rewritten")
	if _, err := Run(ctx, &protocol.GitRun{Root: root, Op: protocol.GitOpPush, Force: true}); err != nil {
		t.Fatalf("force push release: %v", err)
	}
	heads, _ := exec.Command("git", "--git-dir", remote, "for-each-ref", "--format=%(refname)", "refs/heads").Output()
	if strings.Contains(string(heads), "heads/heads/") {
		t.Fatalf("pushed a junk branch: %s", heads)
	}
	got, _ := exec.Command("git", "--git-dir", remote, "rev-parse", "refs/heads/release").Output()
	if strings.TrimSpace(string(got)) != strings.TrimSpace(git("rev-parse", "HEAD")) {
		t.Fatalf("remote release = %q, want the rewritten branch", got)
	}
}

// formatWorktreeList writes entries as `git worktree list --porcelain -z`
// does.
func formatWorktreeList(entries []*protocol.GitWorktreeListEntry) []byte {
	var b strings.Builder
	for _, e := range entries {
		b.WriteString("worktree " + e.GetPath() + "\x00")
		if e.GetBare() {
			b.WriteString("bare\x00")
		} else {
			b.WriteString("HEAD " + e.GetHead() + "\x00")
			if e.GetBranch() != "" {
				b.WriteString("branch refs/heads/" + e.GetBranch() + "\x00")
			} else {
				b.WriteString("detached\x00")
			}
		}
		if e.GetLocked() {
			b.WriteString("locked\x00")
		}
		if e.GetPrunable() {
			b.WriteString("prunable gitdir file points to non-existent location\x00")
		}
		b.WriteString("\x00")
	}
	return []byte(b.String())
}

func TestParseWorktreeListCapsAndMarksMain(t *testing.T) {
	t.Parallel()
	var entries []*protocol.GitWorktreeListEntry
	for i := range MaxWorktreeList + 6 {
		entries = append(entries, &protocol.GitWorktreeListEntry{Path: "/wt/" + strings.Repeat("x", i+1), Head: "abc1234", Branch: "b"})
	}
	got := ParseWorktreeList(formatWorktreeList(entries), MaxWorktreeList)
	if len(got) != MaxWorktreeList || !got[0].GetMain() || got[1].GetMain() {
		t.Fatalf("parsed %d entries, main=%v/%v; want %d, true/false", len(got), got[0].GetMain(), got[1].GetMain(), MaxWorktreeList)
	}
	if all := ParseWorktreeList(formatWorktreeList(entries), 0); len(all) != len(entries) {
		t.Fatalf("unbounded parse = %d entries, want %d", len(all), len(entries))
	}
}

// FuzzParseWorktreeList writes worktrees as git does and reads them back:
// whatever their paths and branches hold but NUL, each is read as it was
// written, and none more.
func FuzzParseWorktreeList(f *testing.F) {
	f.Add("/repo", "main", "/repo wt\nworktree /etc", "feat", true, false)
	f.Add("/r", "", "/r2", "x/y", false, true)
	f.Fuzz(func(t *testing.T, p1, b1, p2, b2 string, locked, prunable bool) {
		clean := func(s string) string { return strings.ReplaceAll(s, "\x00", "") }
		p1, b1, p2, b2 = clean(p1), clean(b1), clean(p2), clean(b2)
		if p1 == "" || p2 == "" {
			t.Skip()
		}
		want := []*protocol.GitWorktreeListEntry{
			{Path: p1, Head: "1111111", Branch: b1, Main: true},
			{Path: p2, Head: "2222222", Branch: b2, Locked: locked, Prunable: prunable},
		}
		got := ParseWorktreeList(formatWorktreeList(want), MaxWorktreeList)
		if len(got) != len(want) {
			t.Fatalf("read %d worktrees, want %d: %+v", len(got), len(want), got)
		}
		for i := range want {
			if !proto.Equal(got[i], want[i]) {
				t.Fatalf("worktree %d = %+v, want %+v", i, got[i], want[i])
			}
		}
	})
}
