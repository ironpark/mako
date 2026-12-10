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

func TestResetSoftAndMixedAndRejectsHard(t *testing.T) {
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
			if !slices.Contains(args, "--force-with-lease") {
				t.Fatalf("push args missing --force-with-lease: %v", args)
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

	// 5. Lease safety: a concurrent commit pushed by another clone makes --force-with-lease fail.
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

func TestListWorktreesAndStatus(t *testing.T) {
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
	git("worktree", "lock", "--reason", "keep", wtLocked)

	wtPrunable := filepath.Join(t.TempDir(), "wt-prunable")
	git("worktree", "add", "-q", "-b", "feat/prunable", wtPrunable, "main")
	if err := os.RemoveAll(wtPrunable); err != nil {
		t.Fatal(err)
	}

	list, err := ListWorktrees(ctx, root)
	if err != nil {
		t.Fatalf("ListWorktrees: %v", err)
	}
	if len(list) != 4 {
		t.Fatalf("len(ListWorktrees) = %d, want 4: %+v", len(list), list)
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

	// Status also includes Worktrees.
	st, err := Status(ctx, root)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if len(st.GetWorktrees()) != 4 {
		t.Fatalf("Status().Worktrees len = %d, want 4", len(st.GetWorktrees()))
	}

	// Parser unit test: bare, detached, spaces in path, CRLF, and 64-entry cap.
	var sb strings.Builder
	sb.WriteString("worktree /tmp/repo bare\r\nHEAD 1111111111111111111111111111111111111111\r\nbare\r\n\r\n")
	sb.WriteString("worktree /tmp/wt detached\r\nHEAD 2222222222222222222222222222222222222222\r\ndetached\r\nlocked reason text\r\n\r\n")
	for i := range 70 {
		sb.WriteString("worktree /tmp/wt-")
		sb.WriteString(string(rune('a' + i%26)))
		sb.WriteString("\nHEAD 3333333333333333333333333333333333333333\nbranch refs/heads/b\n\n")
	}
	parsed := parseWorktreeListPorcelain(sb.String(), maxWorktreeList)
	if len(parsed) != maxWorktreeList {
		t.Fatalf("parsed len = %d, want %d", len(parsed), maxWorktreeList)
	}
	if !parsed[0].GetMain() || !parsed[0].GetBare() || parsed[0].GetPath() != "/tmp/repo bare" {
		t.Fatalf("parsed[0] = %+v", parsed[0])
	}
	if parsed[1].GetMain() || parsed[1].GetBranch() != "" || !parsed[1].GetLocked() || parsed[1].GetPath() != "/tmp/wt detached" {
		t.Fatalf("parsed[1] = %+v", parsed[1])
	}
}

func FuzzParseWorktreeListPorcelain(f *testing.F) {
	f.Add("worktree /repo\nHEAD abcdef1234567890\nbranch refs/heads/main\n\nworktree /repo-wt\nHEAD abcdef1234567890\ndetached\nlocked reason\nprunable gone\n")
	f.Add("")
	f.Add("bare\nworktree /x\r\n")
	f.Fuzz(func(t *testing.T, input string) {
		entries := parseWorktreeListPorcelain(input, maxWorktreeList)
		if len(entries) > maxWorktreeList {
			t.Fatalf("exceeded cap: %d > %d", len(entries), maxWorktreeList)
		}
		for i, e := range entries {
			if e.GetPath() == "" {
				t.Fatalf("entry %d has empty path", i)
			}
			if (i == 0) != e.GetMain() {
				t.Fatalf("entry %d main=%v, want %v", i, e.GetMain(), i == 0)
			}
		}
	})
}

// Keep context import used across Go versions.
var _ context.Context
