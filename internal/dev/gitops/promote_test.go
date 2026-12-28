package gitops

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/wire/protocol"
)

func initPromoteTestRepo(t *testing.T, tomlContent string) (string, func(...string)) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	root := t.TempDir()
	t.Cleanup(func() { _ = os.RemoveAll(root + ".worktrees") })
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", root, "-c", "user.name=Test", "-c", "user.email=test@example.com"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(root, "tracked.txt"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "to-delete.txt"), []byte("bye\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "sub", "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "sub", "dir", "keep.txt"), []byte("sub\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if tomlContent != "" {
		if err := os.MkdirAll(filepath.Join(root, ".mako"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, ".mako", "worktree.toml"), []byte(tomlContent), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	git("add", "-A")
	git("commit", "-q", "-m", "init")
	return root, git
}

func TestPrepareAndFinalizePromotionTransfersStateAndPreservesBootstrapSources(t *testing.T) {
	t.Parallel()
	toml := `
copy_paths = [".env"]
shared_paths = ["shared-cache"]
`
	root, git := initPromoteTestRepo(t, toml)

	// Bootstrap sources in main (untracked) must be preserved when cleaning main.
	if err := os.WriteFile(filepath.Join(root, ".env"), []byte("ENV=main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "shared-cache"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "shared-cache", "item.bin"), []byte("cached\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Create mixed dirty state:
	// 1. Staged AND further unstaged modification to tracked.txt.
	if err := os.WriteFile(filepath.Join(root, "tracked.txt"), []byte("staged\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "tracked.txt")
	if err := os.WriteFile(filepath.Join(root, "tracked.txt"), []byte("staged-and-unstaged\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// 2. Deleted tracked file.
	if err := os.Remove(filepath.Join(root, "to-delete.txt")); err != nil {
		t.Fatal(err)
	}
	// 3. Untracked file in nested directory.
	if err := os.MkdirAll(filepath.Join(root, "notes"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "notes", "wip.md"), []byte("draft\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// 4. Staged new file.
	if err := os.WriteFile(filepath.Join(root, "added.txt"), []byte("new-staged\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "added.txt")
	// 5. Untracked symlink (on unix).
	if runtime.GOOS != "windows" {
		if err := os.Symlink("tracked.txt", filepath.Join(root, "link.txt")); err != nil {
			t.Fatal(err)
		}
	}

	// Promote from a subdirectory to verify relSubdir preservation.
	subProj := filepath.Join(root, "sub", "dir")
	prep, err := PreparePromotion(t.Context(), PromoteOptions{
		SessionID: "sess-1234",
		Project:   subProj,
		Branch:    "feat/promoted",
	})
	if err != nil {
		t.Fatalf("PreparePromotion: %v", err)
	}
	if prep.Made.Branch != "feat/promoted" || prep.Made.Base != "main" {
		t.Fatalf("Made = %+v", prep.Made)
	}
	wantSub := filepath.Join(prep.Made.Path, "sub", "dir")
	if !samePath(prep.NewProject, wantSub) {
		t.Fatalf("NewProject = %q, want %q", prep.NewProject, wantSub)
	}
	if !prep.HasChanges || prep.MovedFiles == 0 {
		t.Fatalf("expected changes, got HasChanges=%v MovedFiles=%d", prep.HasChanges, prep.MovedFiles)
	}

	// Verify exact staged + unstaged + untracked + deleted state in new worktree.
	gotTracked, err := os.ReadFile(filepath.Join(prep.Made.Path, "tracked.txt"))
	if err != nil || string(gotTracked) != "staged-and-unstaged\n" {
		t.Fatalf("wt tracked.txt = %q, %v", gotTracked, err)
	}
	stagedTracked, err := gitOut(t.Context(), prep.Made.Path, nil, "show", ":tracked.txt")
	if err != nil || string(stagedTracked) != "staged\n" {
		t.Fatalf("wt staged :tracked.txt = %q, %v", stagedTracked, err)
	}
	if _, err := os.Stat(filepath.Join(prep.Made.Path, "to-delete.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("to-delete.txt should be deleted in worktree, err=%v", err)
	}
	gotNotes, err := os.ReadFile(filepath.Join(prep.Made.Path, "notes", "wip.md"))
	if err != nil || string(gotNotes) != "draft\n" {
		t.Fatalf("wt notes/wip.md = %q, %v", gotNotes, err)
	}
	stagedAdded, err := gitOut(t.Context(), prep.Made.Path, nil, "show", ":added.txt")
	if err != nil || string(stagedAdded) != "new-staged\n" {
		t.Fatalf("wt staged :added.txt = %q, %v", stagedAdded, err)
	}
	if runtime.GOOS != "windows" {
		target, err := os.Readlink(filepath.Join(prep.Made.Path, "link.txt"))
		if err != nil || target != "tracked.txt" {
			t.Fatalf("wt link.txt = %q, %v", target, err)
		}
	}
	// Main must NOT be cleaned yet (before FinalizePromotionCleanMain).
	if gotMain, _ := os.ReadFile(filepath.Join(root, "tracked.txt")); string(gotMain) != "staged-and-unstaged\n" {
		t.Fatalf("main was cleaned prematurely: %q", gotMain)
	}

	// Now finalize clean main.
	warn, err := FinalizePromotionCleanMain(t.Context(), prep.Made.Repo, prep.SnapshotPrefix, prep.HeadSHA, prep.HeadSymRef, prep.HeadTree, prep.IndexTree, prep.WorkTree, prep.WorkCommit)
	if err != nil || warn != "" {
		t.Fatalf("FinalizePromotionCleanMain: warn=%q err=%v", warn, err)
	}

	// Main tracked files restored to HEAD, promoted untracked files removed,
	// AND bootstrap sources (.env, shared-cache/item.bin) preserved!
	if gotMain, _ := os.ReadFile(filepath.Join(root, "tracked.txt")); string(gotMain) != "base\n" {
		t.Fatalf("main tracked.txt after clean = %q, want base", gotMain)
	}
	if _, err := os.Stat(filepath.Join(root, "notes", "wip.md")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("main notes/wip.md should be removed, err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "added.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("main added.txt should be removed, err=%v", err)
	}
	if gotEnv, err := os.ReadFile(filepath.Join(root, ".env")); err != nil || string(gotEnv) != "ENV=main\n" {
		t.Fatalf("copy_paths source .env was not preserved in main: %q, %v", gotEnv, err)
	}
	if gotShared, err := os.ReadFile(filepath.Join(root, "shared-cache", "item.bin")); err != nil || string(gotShared) != "cached\n" {
		t.Fatalf("shared_paths source was not preserved in main: %q, %v", gotShared, err)
	}
	// Both snapshot refs (/work and /index) pruned.
	for _, ref := range []string{prep.SnapshotPrefix + "/work", prep.SnapshotPrefix + "/index"} {
		if _, err := gitOut(t.Context(), root, nil, "show-ref", "--verify", "--quiet", ref); err == nil {
			t.Fatalf("snapshot ref %s was not pruned", ref)
		}
	}
}

func TestFinalizePromotionCleanMainSkipsWhenMainChangedConcurrently(t *testing.T) {
	t.Parallel()
	root, _ := initPromoteTestRepo(t, "")
	if err := os.WriteFile(filepath.Join(root, "tracked.txt"), []byte("before\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	prep, err := PreparePromotion(t.Context(), PromoteOptions{
		SessionID: "sess-race",
		Project:   root,
		Branch:    "feat/race",
	})
	if err != nil {
		t.Fatalf("PreparePromotion: %v", err)
	}
	// Concurrent edit in main after PreparePromotion.
	if err := os.WriteFile(filepath.Join(root, "tracked.txt"), []byte("concurrent-edit\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	warn, err := FinalizePromotionCleanMain(t.Context(), prep.Made.Repo, prep.SnapshotPrefix, prep.HeadSHA, prep.HeadSymRef, prep.HeadTree, prep.IndexTree, prep.WorkTree, prep.WorkCommit)
	if err != nil {
		t.Fatalf("FinalizePromotionCleanMain: %v", err)
	}
	if !strings.Contains(warn, "changed concurrently") {
		t.Fatalf("expected concurrent-change warning, got %q", warn)
	}
	// Main's concurrent edit must stay untouched.
	if got, _ := os.ReadFile(filepath.Join(root, "tracked.txt")); string(got) != "concurrent-edit\n" {
		t.Fatalf("main tracked.txt = %q, want concurrent-edit", got)
	}
}

func TestPromotionDetachedHeadSetsEmptyBase(t *testing.T) {
	t.Parallel()
	root, git := initPromoteTestRepo(t, "")
	git("checkout", "-q", "--detach", "HEAD")

	prep, err := PreparePromotion(t.Context(), PromoteOptions{
		SessionID: "sess-detach",
		Project:   root,
		Branch:    "feat/from-detach",
		Base:      "main",
	})
	if err != nil {
		t.Fatalf("PreparePromotion on detached HEAD: %v", err)
	}
	if prep.Made.Base != "" {
		t.Fatalf("detached HEAD Base = %q, want empty even with explicit Base", prep.Made.Base)
	}
	if err := CleanupPromotionRef(t.Context(), prep.Made.Repo, prep.SnapshotPrefix); err != nil {
		t.Fatalf("CleanupPromotionRef: %v", err)
	}
}

func TestPromotionRejectsUnsafeRepoStates(t *testing.T) {
	t.Parallel()
	t.Run("unborn_head", func(t *testing.T) {
		if _, err := exec.LookPath("git"); err != nil {
			t.Skip("git is not installed")
		}
		dir := t.TempDir()
		if out, err := exec.Command("git", "-C", dir, "init", "-q", "-b", "main").CombinedOutput(); err != nil {
			t.Fatalf("git init: %v\n%s", err, out)
		}
		err := ValidatePromotion(t.Context(), dir, "", "")
		if err == nil || !strings.Contains(err.Error(), "unborn HEAD") {
			t.Fatalf("unborn HEAD err = %v", err)
		}
	})

	t.Run("active_merge", func(t *testing.T) {
		root, _ := initPromoteTestRepo(t, "")
		if err := os.WriteFile(filepath.Join(root, ".git", "MERGE_HEAD"), []byte("deadbeef\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		err := ValidatePromotion(t.Context(), root, "", "")
		if err == nil || !strings.Contains(err.Error(), "MERGE_HEAD") {
			t.Fatalf("active merge err = %v", err)
		}
	})

	t.Run("sparse_checkout", func(t *testing.T) {
		root, git := initPromoteTestRepo(t, "")
		git("config", "core.sparseCheckout", "true")
		err := ValidatePromotion(t.Context(), root, "", "")
		if err == nil || !strings.Contains(err.Error(), "sparse-checkout") {
			t.Fatalf("sparse checkout err = %v", err)
		}
	})

	t.Run("skip_worktree", func(t *testing.T) {
		root, git := initPromoteTestRepo(t, "")
		git("update-index", "--skip-worktree", "tracked.txt")
		err := ValidatePromotion(t.Context(), root, "", "")
		if err == nil || !strings.Contains(err.Error(), "skip-worktree") {
			t.Fatalf("skip-worktree err = %v", err)
		}
	})

	t.Run("untracked_nested_git", func(t *testing.T) {
		root, _ := initPromoteTestRepo(t, "")
		nested := filepath.Join(root, "nested-repo")
		if err := os.MkdirAll(nested, 0o755); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("git", "-C", nested, "init", "-q", "-b", "main").CombinedOutput(); err != nil {
			t.Fatalf("git init nested: %v\n%s", err, out)
		}
		err := ValidatePromotion(t.Context(), root, "", "")
		if err == nil || !strings.Contains(err.Error(), "nested git repository") {
			t.Fatalf("nested git err = %v", err)
		}
	})

	t.Run("linked_worktree_rejected", func(t *testing.T) {
		root, _ := initPromoteTestRepo(t, "")
		made, err := AddWorktree(t.Context(), root, NewWorktree{Branch: "already-wt"})
		if err != nil {
			t.Fatal(err)
		}
		err = ValidatePromotion(t.Context(), made.Path, "", "")
		if err == nil || !strings.Contains(err.Error(), "linked worktree") {
			t.Fatalf("linked worktree err = %v", err)
		}
	})
}

func TestAsyncSetupCmdAndRepoHookLockDoesNotBlockAddWorktree(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("shell test uses POSIX barrier")
	}
	barrierDir := t.TempDir()
	enterFile := filepath.Join(barrierDir, "entered")
	releaseFile := filepath.Join(barrierDir, "release")
	toml := `
setup_async = true
setup_cmd = "touch '` + enterFile + `'; while [ ! -f '` + releaseFile + `' ]; do sleep 0.02; done; touch \"$MAKO_WORKTREE_PATH/async.done\""
`
	root, _ := initPromoteTestRepo(t, toml)
	trustAll := func(repo, file string, data []byte) bool { return true }

	// 1. Default honors setup_async = true -> returns PendingSetup immediately.
	made1, err := AddWorktree(t.Context(), root, NewWorktree{Branch: "async-1", Trusted: trustAll})
	if err != nil {
		t.Fatalf("AddWorktree async: %v", err)
	}
	if made1.PendingSetup == nil {
		t.Fatal("expected PendingSetup when setup_async = true")
	}
	if _, err := os.Stat(filepath.Join(made1.Path, "async.done")); err == nil {
		t.Fatal("setup_cmd ran synchronously despite setup_async = true")
	}

	// 2. While async setup is deterministically blocked on a barrier while holding
	// repoHookLock, another async AddWorktree MUST complete without waiting for
	// releaseFile!
	done := make(chan error, 1)
	go func() {
		_, runErr := RunPendingSetup(t.Context(), *made1.PendingSetup, trustAll, nil)
		done <- runErr
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(enterFile); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for async setup_cmd to enter barrier")
		}
		time.Sleep(15 * time.Millisecond)
	}

	addDone := make(chan error, 1)
	var made2 MadeWorktree
	go func() {
		var addErr error
		made2, addErr = AddWorktree(t.Context(), root, NewWorktree{Branch: "async-2", Trusted: trustAll})
		addDone <- addErr
	}()
	select {
	case err := <-addDone:
		if err != nil {
			t.Fatalf("second AddWorktree while async hook blocked: %v", err)
		}
	case <-time.After(5 * time.Second):
		_ = os.WriteFile(releaseFile, []byte("go"), 0o600)
		t.Fatal("second AddWorktree deadlocked/blocked on repoHookLock while async hook held barrier")
	}
	if made2.PendingSetup == nil {
		t.Fatal("expected PendingSetup for second worktree")
	}

	// Release barrier so setup_cmd #1 finishes cleanly.
	if err := os.WriteFile(releaseFile, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatalf("RunPendingSetup: %v", err)
	}
	if _, err := os.Stat(filepath.Join(made1.Path, "async.done")); err != nil {
		t.Fatalf("async.done missing after RunPendingSetup: %v", err)
	}

	// 3. Tri-state override SetupAsync: new(false) forces synchronous execution.
	syncFalse := false
	made3, err := AddWorktree(t.Context(), root, NewWorktree{Branch: "sync-override", Trusted: trustAll, SetupAsync: &syncFalse})
	if err != nil {
		t.Fatalf("AddWorktree sync override: %v", err)
	}
	if made3.PendingSetup != nil {
		t.Fatal("SetupAsync=false should run synchronously with nil PendingSetup")
	}
	if _, err := os.Stat(filepath.Join(made3.Path, "async.done")); err != nil {
		t.Fatalf("sync override setup_cmd did not run before return: %v", err)
	}

	// 4. Revoked trust at dequeue returns ErrHookUntrusted.
	trustRevoked := func(repo, file string, data []byte) bool { return false }
	if _, err := RunPendingSetup(t.Context(), *made2.PendingSetup, trustRevoked, nil); !errors.Is(err, ErrHookUntrusted) {
		t.Fatalf("revoked trust err = %v, want ErrHookUntrusted", err)
	}

	// 5. Editing .mako/worktree.toml while queued causes dequeue rejection even if
	// the trust predicate would otherwise approve the new content.
	if err := os.WriteFile(filepath.Join(root, ".mako", "worktree.toml"), []byte("setup_async = true\nsetup_cmd = \"echo tampered\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := RunPendingSetup(t.Context(), *made2.PendingSetup, trustAll, nil); !errors.Is(err, ErrHookUntrusted) {
		t.Fatalf("edited worktree.toml err = %v, want ErrHookUntrusted", err)
	}
}

func TestRunSessionCloseHook(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("shell test uses POSIX printf")
	}
	toml := `
session_close_cmd = "printf '%s|%s|%s' \"$MAKO_SESSION_ID\" \"$MAKO_WORKTREE_BRANCH\" \"$MAKO_WORKTREE_BASE\" > \"$MAKO_WORKTREE_REPO/close.marker\""
`
	root, _ := initPromoteTestRepo(t, toml)
	trustAll := func(repo, file string, data []byte) bool { return true }

	made, err := AddWorktree(t.Context(), root, NewWorktree{Branch: "close-test", Trusted: trustAll})
	if err != nil {
		t.Fatalf("AddWorktree: %v", err)
	}
	w := &protocol.Worktree{Repo: made.Repo, Path: made.Path, Branch: made.Branch, Base: made.Base}

	// onBeforeRun returning false aborts execution.
	var checked atomic.Bool
	if _, err := RunSessionCloseHook(t.Context(), w, "sid-1", trustAll, func() bool {
		checked.Store(true)
		return false
	}); err != nil {
		t.Fatalf("RunSessionCloseHook aborted: %v", err)
	}
	if !checked.Load() {
		t.Fatal("expected onBeforeRun callback")
	}
	if _, err := os.Stat(filepath.Join(root, "close.marker")); err == nil {
		t.Fatal("session_close_cmd ran despite onBeforeRun=false")
	}

	// Untrusted runs nothing.
	if _, err := RunSessionCloseHook(t.Context(), w, "sid-1", nil, func() bool { return true }); err != nil {
		t.Fatalf("RunSessionCloseHook untrusted: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "close.marker")); err == nil {
		t.Fatal("session_close_cmd ran untrusted")
	}

	// Trusted runs and receives MAKO_SESSION_ID + worktree vars.
	if _, err := RunSessionCloseHook(t.Context(), w, "sid-42", trustAll, func() bool { return true }); err != nil {
		t.Fatalf("RunSessionCloseHook trusted: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(root, "close.marker"))
	if err != nil || string(got) != "sid-42|close-test|main" {
		t.Fatalf("close.marker = %q, %v", got, err)
	}

	// Context canceled skips cleanly.
	cctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := RunSessionCloseHook(cctx, w, "sid-99", trustAll, func() bool { return true }); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled err = %v", err)
	}
}

func TestFinalizePromotionCleanMainPreservesObstructedIgnoredFiles(t *testing.T) {
	t.Parallel()
	root, git := initPromoteTestRepo(t, "")
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte("*.secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", ".gitignore")
	git("commit", "-q", "-m", "ignore secrets")

	// Replace tracked file `tracked.txt` with a directory containing an ignored file!
	if err := os.Remove(filepath.Join(root, "tracked.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "tracked.txt"), 0o755); err != nil {
		t.Fatal(err)
	}
	ignoredPath := filepath.Join(root, "tracked.txt", "keep.secret")
	if err := os.WriteFile(ignoredPath, []byte("precious\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	prep, err := PreparePromotion(t.Context(), PromoteOptions{
		SessionID: "sess-obstruct",
		Project:   root,
		Branch:    "feat/obstruct",
	})
	if err != nil {
		t.Fatalf("PreparePromotion: %v", err)
	}

	warn, err := FinalizePromotionCleanMain(t.Context(), prep.Made.Repo, prep.SnapshotPrefix, prep.HeadSHA, prep.HeadSymRef, prep.HeadTree, prep.IndexTree, prep.WorkTree, prep.WorkCommit)
	if err != nil {
		t.Fatalf("FinalizePromotionCleanMain: %v", err)
	}
	if warn == "" {
		t.Fatal("expected copy-only warning when ignored file obstructs tracked path")
	}
	got, err := os.ReadFile(ignoredPath)
	if err != nil || string(got) != "precious\n" {
		t.Fatalf("obstructed ignored file was destroyed or altered: %q, %v", got, err)
	}
}

func TestFinalizePromotionCleanMainDetectsIndexBranchAndMergeConcurrency(t *testing.T) {
	t.Parallel()
	t.Run("index_changed_with_same_worktree", func(t *testing.T) {
		root, git := initPromoteTestRepo(t, "")
		if err := os.WriteFile(filepath.Join(root, "tracked.txt"), []byte("dirty\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		prep, err := PreparePromotion(t.Context(), PromoteOptions{
			SessionID: "sess-idx",
			Project:   root,
			Branch:    "feat/idx",
		})
		if err != nil {
			t.Fatal(err)
		}
		// Stage tracked.txt in main: working tree W is identical, but real index I changed!
		git("add", "tracked.txt")
		warn, err := FinalizePromotionCleanMain(t.Context(), prep.Made.Repo, prep.SnapshotPrefix, prep.HeadSHA, prep.HeadSymRef, prep.HeadTree, prep.IndexTree, prep.WorkTree, prep.WorkCommit)
		if err != nil {
			t.Fatal(err)
		}
		if warn == "" {
			t.Fatal("expected warning when real index I changed concurrently")
		}
		staged, err := gitOut(t.Context(), root, nil, "show", ":tracked.txt")
		if err != nil || string(staged) != "dirty\n" {
			t.Fatalf("main staged change was clobbered: %q, %v", staged, err)
		}
	})

	t.Run("branch_switched_at_same_commit", func(t *testing.T) {
		root, git := initPromoteTestRepo(t, "")
		if err := os.WriteFile(filepath.Join(root, "tracked.txt"), []byte("dirty\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		prep, err := PreparePromotion(t.Context(), PromoteOptions{
			SessionID: "sess-symref",
			Project:   root,
			Branch:    "feat/symref",
		})
		if err != nil {
			t.Fatal(err)
		}
		// Switch branch at same commit SHA!
		git("checkout", "-q", "-b", "other-branch")
		warn, err := FinalizePromotionCleanMain(t.Context(), prep.Made.Repo, prep.SnapshotPrefix, prep.HeadSHA, prep.HeadSymRef, prep.HeadTree, prep.IndexTree, prep.WorkTree, prep.WorkCommit)
		if err != nil {
			t.Fatal(err)
		}
		if warn == "" {
			t.Fatal("expected warning when symbolic HEAD switched at same commit")
		}
	})

	t.Run("merge_head_appeared_before_cleanup", func(t *testing.T) {
		root, _ := initPromoteTestRepo(t, "")
		if err := os.WriteFile(filepath.Join(root, "tracked.txt"), []byte("dirty\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		prep, err := PreparePromotion(t.Context(), PromoteOptions{
			SessionID: "sess-merge",
			Project:   root,
			Branch:    "feat/merge",
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, ".git", "MERGE_HEAD"), []byte("deadbeef\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		warn, err := FinalizePromotionCleanMain(t.Context(), prep.Made.Repo, prep.SnapshotPrefix, prep.HeadSHA, prep.HeadSymRef, prep.HeadTree, prep.IndexTree, prep.WorkTree, prep.WorkCommit)
		if err != nil {
			t.Fatal(err)
		}
		if warn == "" {
			t.Fatal("expected warning when MERGE_HEAD exists")
		}
	})
}

func TestVerifyPromotionDestinationDetectsSetupMutation(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell hook test")
	}
	toml := `
setup_cmd = "printf 'clobbered-by-setup\n' > \"$MAKO_WORKTREE_PATH/tracked.txt\""
`
	root, _ := initPromoteTestRepo(t, toml)
	if err := os.WriteFile(filepath.Join(root, "tracked.txt"), []byte("user-work\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	trustAll := func(repo, file string, data []byte) bool { return true }
	prep, err := PreparePromotion(t.Context(), PromoteOptions{
		SessionID: "sess-mutate",
		Project:   root,
		Branch:    "feat/mutate",
		Trusted:   trustAll,
	})
	if err != nil {
		t.Fatalf("PreparePromotion: %v", err)
	}
	if err := VerifyPromotionDestination(t.Context(), prep.Made.Repo, prep.Made.Path, prep.HeadTree, prep.IndexTree, prep.WorkTree); err == nil {
		t.Fatal("expected VerifyPromotionDestination to detect setup_cmd overwriting promoted file")
	}
}

func TestPromotionValidationEdgeCases(t *testing.T) {
	t.Parallel()
	t.Run("assume_unchanged_rejected", func(t *testing.T) {
		root, git := initPromoteTestRepo(t, "")
		git("update-index", "--assume-unchanged", "tracked.txt")
		err := ValidatePromotion(t.Context(), root, "", "")
		if err == nil || !strings.Contains(err.Error(), "assume-unchanged") {
			t.Fatalf("assume-unchanged err = %v", err)
		}
	})

	t.Run("existing_branch_and_invalid_base_rejected_preflight", func(t *testing.T) {
		root, _ := initPromoteTestRepo(t, "")
		if err := ValidatePromotion(t.Context(), root, "main", ""); err == nil || !strings.Contains(err.Error(), "already exists") {
			t.Fatalf("existing branch err = %v", err)
		}
		if err := ValidatePromotion(t.Context(), root, "feat/ok", "../bad"); err == nil {
			t.Fatal("expected error for invalid base ref")
		}
	})

	t.Run("staged_rename_does_not_mask_staged_gitlink", func(t *testing.T) {
		root, git := initPromoteTestRepo(t, "")
		// Stage a rename of tracked.txt -> renamed.txt, AND add a staged gitlink!
		git("mv", "tracked.txt", "renamed.txt")
		headSHA, err := gitOut(t.Context(), root, nil, "rev-parse", "HEAD")
		if err != nil {
			t.Fatal(err)
		}
		git("update-index", "--add", "--cacheinfo", "160000,"+strings.TrimSpace(string(headSHA))+",submod")
		err = ValidatePromotion(t.Context(), root, "", "")
		if err == nil || !strings.Contains(err.Error(), "submodule") {
			t.Fatalf("staged gitlink after rename err = %v, want submodule rejection", err)
		}
	})

	t.Run("onBeforeCreate_fires_before_refs_and_pins_both_refs", func(t *testing.T) {
		root, _ := initPromoteTestRepo(t, "")
		if err := os.WriteFile(filepath.Join(root, "tracked.txt"), []byte("snap\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		var beforeCalled bool
		var gotPrefix string
		prep, err := PreparePromotion(t.Context(), PromoteOptions{
			SessionID: "sess-journal",
			Project:   root,
			Branch:    "feat/journal",
			OnBeforeCreate: func(mark PromotionMark) error {
				beforeCalled = true
				gotPrefix = mark.SnapshotPrefix
				// Refs and worktree must NOT exist yet!
				if _, err := os.Stat(mark.WorktreePath); err == nil {
					t.Errorf("worktree %s already existed in OnBeforeCreate", mark.WorktreePath)
				}
				if _, err := gitOut(t.Context(), mark.Repo, nil, "show-ref", "--verify", "--quiet", mark.SnapshotPrefix+"/work"); err == nil {
					t.Errorf("work ref already existed in OnBeforeCreate")
				}
				return nil
			},
		})
		if err != nil {
			t.Fatalf("PreparePromotion: %v", err)
		}
		if !beforeCalled || gotPrefix != prep.SnapshotPrefix {
			t.Fatalf("OnBeforeCreate called=%v prefix=%q want %q", beforeCalled, gotPrefix, prep.SnapshotPrefix)
		}
		// Both /work and /index refs MUST be pinned after PreparePromotion.
		for _, suffix := range []string{"/work", "/index"} {
			if _, err := gitOut(t.Context(), root, nil, "show-ref", "--verify", "--quiet", prep.SnapshotPrefix+suffix); err != nil {
				t.Fatalf("missing pinned ref %s%s: %v", prep.SnapshotPrefix, suffix, err)
			}
		}
		if err := CleanupPromotionRef(t.Context(), prep.Made.Repo, prep.SnapshotPrefix); err != nil {
			t.Fatalf("CleanupPromotionRef: %v", err)
		}
	})
}

func TestBoundedTailWriterCapsMemory(t *testing.T) {
	t.Parallel()
	w := &boundedTailWriter{limit: 16}
	_, _ = w.Write([]byte("0123456789"))
	_, _ = w.Write([]byte("abcdefghij"))
	if got := w.String(); got != "456789abcdefghij" {
		t.Fatalf("tail = %q, want %q", got, "456789abcdefghij")
	}
	_, _ = w.Write([]byte("ABCDEFGHIJKLMNOPQRSTUVWXYZ"))
	if got := w.String(); got != "KLMNOPQRSTUVWXYZ" {
		t.Fatalf("tail after big write = %q, want %q", got, "KLMNOPQRSTUVWXYZ")
	}
}
