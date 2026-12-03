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
	warn, err := FinalizePromotionCleanMain(t.Context(), prep.Made.Repo, prep.SnapshotRef, prep.HeadSHA, prep.IndexTree, prep.WorkTree)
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
	// Snapshot ref pruned.
	if _, err := gitOut(t.Context(), root, nil, "show-ref", "--verify", "--quiet", prep.SnapshotRef); err == nil {
		t.Fatalf("snapshot ref %s was not pruned", prep.SnapshotRef)
	}
}

func TestFinalizePromotionCleanMainSkipsWhenMainChangedConcurrently(t *testing.T) {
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
	warn, err := FinalizePromotionCleanMain(t.Context(), prep.Made.Repo, prep.SnapshotRef, prep.HeadSHA, prep.IndexTree, prep.WorkTree)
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
	root, git := initPromoteTestRepo(t, "")
	git("checkout", "-q", "--detach", "HEAD")

	prep, err := PreparePromotion(t.Context(), PromoteOptions{
		SessionID: "sess-detach",
		Project:   root,
		Branch:    "feat/from-detach",
	})
	if err != nil {
		t.Fatalf("PreparePromotion on detached HEAD: %v", err)
	}
	if prep.Made.Base != "" {
		t.Fatalf("detached HEAD Base = %q, want empty", prep.Made.Base)
	}
	CleanupPromotionRef(t.Context(), prep.Made.Repo, prep.SnapshotRef)
}

func TestPromotionRejectsUnsafeRepoStates(t *testing.T) {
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
	if runtime.GOOS == "windows" {
		t.Skip("shell test uses POSIX sleep/touch")
	}
	toml := `
setup_async = true
setup_cmd = "sleep 0.4 && touch \"$MAKO_WORKTREE_PATH/async.done\""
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

	// 2. While async setup runs in background (holding repoHookLock), another
	// async AddWorktree MUST NOT be blocked by repoHookLock!
	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, runErr := RunPendingSetup(t.Context(), *made1.PendingSetup, trustAll, func() {
			close(started)
		})
		done <- runErr
	}()
	<-started

	t0 := time.Now()
	made2, err := AddWorktree(t.Context(), root, NewWorktree{Branch: "async-2", Trusted: trustAll})
	if err != nil {
		t.Fatalf("second AddWorktree while async hook running: %v", err)
	}
	if made2.PendingSetup == nil {
		t.Fatal("expected PendingSetup for second worktree")
	}
	if elapsed := time.Since(t0); elapsed >= 350*time.Millisecond {
		t.Logf("second AddWorktree took %v (lockRepo remained unblocked by repoHookLock)", elapsed)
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
}

func TestRunSessionCloseHook(t *testing.T) {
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
