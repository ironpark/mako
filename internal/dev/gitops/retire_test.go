package gitops

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// TestRetireB1IgnoredEnvSurvival verifies that a worktree containing only a
// .gitignore-matched .env file is NEVER deleted without explicit Ignored
// authorization (closing B1 in both Retire and RemoveWorktree).
func TestRetireB1IgnoredEnvSurvival(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX git test")
	}
	root, git := initPromoteTestRepo(t, "copy_paths = [\"copied.conf\"]\n")
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte(".env\ncopied.conf\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "copied.conf"), []byte("boot=1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", ".gitignore")
	git("commit", "-q", "-m", "add gitignore")

	prep, err := PreparePromotion(t.Context(), PromoteOptions{
		SessionID: "s-b1",
		Project:   root,
		Branch:    "feat/b1-env",
	})
	if err != nil {
		t.Fatalf("PreparePromotion: %v", err)
	}

	// Place a user-created gitignored .env in the worktree (NOT in BootstrapFiles).
	envPath := filepath.Join(prep.Made.Path, ".env")
	const envSecret = "API_SECRET=do-not-delete\n"
	if err := os.WriteFile(envPath, []byte(envSecret), 0o600); err != nil {
		t.Fatal(err)
	}

	target := RetireTarget{
		Repo:           prep.Made.Repo,
		WorktreePath:   prep.Made.Path,
		Branch:         prep.Made.Branch,
		BaseOID:        prep.Mark.BaseOID,
		Token:          prep.Mark.Token,
		BootstrapFiles: prep.BootstrapFiles,
	}

	// 1. Retire with Ignored=false MUST refuse, restore worktree, and keep .env intact.
	res, err := Retire(t.Context(), target, RetireAllow{})
	var refused *RetireRefusedError
	if !errors.As(err, &refused) {
		t.Fatalf("Retire(allow={}) err = %v, want *RetireRefusedError", err)
	}
	if !slices.Contains(refused.Files.Ignored, ".env") {
		t.Fatalf("refused ignored files = %v (res=%+v), want .env", refused.Files.Ignored, res.Files)
	}
	// Unmodified bootstrap copy (copied.conf) MUST NOT be flagged as dirty.
	if slices.Contains(refused.Files.Ignored, "copied.conf") {
		t.Fatalf("unmodified bootstrap copy_paths file copied.conf wrongly flagged: %v", refused.Files.Ignored)
	}
	if got, rerr := os.ReadFile(envPath); rerr != nil || string(got) != envSecret {
		t.Fatalf(".env after refused Retire = %q, err=%v", got, rerr)
	}

	// 2. RemoveWorktree without Force MUST ALSO refuse and surface .env.
	w := &protocol.Worktree{Repo: prep.Made.Repo, Path: prep.Made.Path, Branch: prep.Made.Branch}
	if _, rmErr := RemoveWorktree(t.Context(), w, RemoveWorktreeOptions{}); rmErr == nil || !strings.Contains(rmErr.Error(), ".env") {
		t.Fatalf("RemoveWorktree(Force=false) err = %v, want .env refusal", rmErr)
	}
	if got, rerr := os.ReadFile(envPath); rerr != nil || string(got) != envSecret {
		t.Fatalf(".env after refused RemoveWorktree = %q, err=%v", got, rerr)
	}

	// 3. Modifying the bootstrap copy causes copied.conf to also be flagged.
	if err := os.WriteFile(filepath.Join(prep.Made.Path, "copied.conf"), []byte("boot=edited\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = Retire(t.Context(), target, RetireAllow{})
	if !errors.As(err, &refused) || !slices.Contains(refused.Files.Ignored, "copied.conf") {
		t.Fatalf("modified bootstrap copy err = %v, files = %+v", err, refused)
	}

	// 4. Explicit Retire(allow={Ignored: true, Branch: true}) succeeds cleanly.
	res, err = Retire(t.Context(), target, RetireAllow{Ignored: true, Branch: true})
	if err != nil {
		t.Fatalf("Retire(Ignored=true, Branch=true): %v", err)
	}
	if !res.Removed || !res.BranchDeleted {
		t.Fatalf("Retire result = %+v, want Removed=true BranchDeleted=true", res)
	}
	if _, statErr := os.Stat(prep.Made.Path); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("retired worktree still exists: %v", statErr)
	}
	if exists, berr := BranchExists(t.Context(), root, prep.Made.Branch); berr != nil || exists {
		t.Fatalf("branch %s still exists=%v err=%v", prep.Made.Branch, exists, berr)
	}
}

// TestRetireB2ExternalReplacementAndLockedWorktree verifies that Retire never
// deletes a locked worktree or a path replaced by an external Git checkout.
func TestRetireB2ExternalReplacementAndLockedWorktree(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX git test")
	}
	t.Run("locked_worktree_fails_before_touching_files", func(t *testing.T) {
		root, git := initPromoteTestRepo(t, "")
		prep, err := PreparePromotion(t.Context(), PromoteOptions{
			SessionID: "s-b2-lock",
			Project:   root,
			Branch:    "feat/b2-lock",
		})
		if err != nil {
			t.Fatal(err)
		}
		git("worktree", "lock", prep.Made.Path)

		target := RetireTarget{
			Repo:           prep.Made.Repo,
			WorktreePath:   prep.Made.Path,
			Branch:         prep.Made.Branch,
			BaseOID:        prep.Mark.BaseOID,
			Token:          prep.Mark.Token,
			BootstrapFiles: prep.BootstrapFiles,
		}
		if _, err := Retire(t.Context(), target, RetireAllow{Modified: true, Untracked: true, Ignored: true, Branch: true}); err == nil {
			t.Fatal("expected Retire on locked worktree to fail")
		}
		if _, statErr := os.Stat(filepath.Join(prep.Made.Path, "tracked.txt")); statErr != nil {
			t.Fatalf("locked worktree files were damaged: %v", statErr)
		}
		git("worktree", "unlock", prep.Made.Path)
	})

	t.Run("external_checkout_replacement_refused_by_token", func(t *testing.T) {
		root, git := initPromoteTestRepo(t, "")
		prep, err := PreparePromotion(t.Context(), PromoteOptions{
			SessionID: "s-b2-replace",
			Project:   root,
			Branch:    "feat/b2-replace",
		})
		if err != nil {
			t.Fatal(err)
		}
		// Simulate external Git client removing the original worktree and
		// creating a completely different checkout at the exact same path.
		git("worktree", "remove", "--force", prep.Made.Path)
		git("worktree", "add", "-b", "external-user-branch", prep.Made.Path, "HEAD")
		userFile := filepath.Join(prep.Made.Path, "precious.txt")
		if err := os.WriteFile(userFile, []byte("precious\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		target := RetireTarget{
			Repo:           prep.Made.Repo,
			WorktreePath:   prep.Made.Path,
			Branch:         prep.Made.Branch,
			BaseOID:        prep.Mark.BaseOID,
			Token:          prep.Mark.Token,
			BootstrapFiles: prep.BootstrapFiles,
		}
		if _, err := Retire(t.Context(), target, RetireAllow{Modified: true, Untracked: true, Ignored: true, Branch: true}); err == nil {
			t.Fatal("expected Retire to refuse externally replaced worktree")
		}
		if got, rerr := os.ReadFile(userFile); rerr != nil || string(got) != "precious\n" {
			t.Fatalf("external checkout file lost: got=%q err=%v", got, rerr)
		}
	})
}

// TestRetireB3BranchRecreationAndAdvance verifies that Retire(Branch=true)
// deletes a branch ONLY when its single-entry creation reflog matches Token
// at BaseOID while held by the quarantined worktree registration.
func TestRetireB3BranchRecreationAndAdvance(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX git test")
	}
	t.Run("recreated_branch_at_same_base_is_preserved", func(t *testing.T) {
		root, git := initPromoteTestRepo(t, "")
		prep, err := PreparePromotion(t.Context(), PromoteOptions{
			SessionID: "s-b3-recreate",
			Project:   root,
			Branch:    "feat/b3-recreate",
		})
		if err != nil {
			t.Fatal(err)
		}
		// Simulate recreating the branch at the exact same baseOID with a new reflog.
		git("update-ref", "-d", "refs/heads/"+prep.Made.Branch)
		git("update-ref", "--create-reflog", "-m", "branch: Created from HEAD", "refs/heads/"+prep.Made.Branch, prep.Mark.BaseOID, "")

		target := RetireTarget{
			Repo:           prep.Made.Repo,
			WorktreePath:   prep.Made.Path,
			Branch:         prep.Made.Branch,
			BaseOID:        prep.Mark.BaseOID,
			Token:          prep.Mark.Token,
			BootstrapFiles: prep.BootstrapFiles,
		}
		if _, err := Retire(t.Context(), target, RetireAllow{Branch: true}); err == nil {
			t.Fatal("expected Retire(Branch=true) to refuse recreated branch")
		}
		if exists, _ := BranchExists(t.Context(), root, prep.Made.Branch); !exists {
			t.Fatal("recreated branch was wrongly deleted")
		}
		if _, statErr := os.Stat(prep.Made.Path); statErr != nil {
			t.Fatalf("worktree was not restored after branch refusal: %v", statErr)
		}
	})

	t.Run("advanced_branch_with_new_commit_is_preserved", func(t *testing.T) {
		root, _ := initPromoteTestRepo(t, "")
		prep, err := PreparePromotion(t.Context(), PromoteOptions{
			SessionID: "s-b3-advance",
			Project:   root,
			Branch:    "feat/b3-advance",
		})
		if err != nil {
			t.Fatal(err)
		}
		// Make a real user commit on the promoted branch.
		if err := os.WriteFile(filepath.Join(prep.Made.Path, "tracked.txt"), []byte("committed work\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := gitOut(t.Context(), prep.Made.Path, nil, "add", "tracked.txt"); err != nil {
			t.Fatal(err)
		}
		if _, err := gitOut(t.Context(), prep.Made.Path, nil, "-c", "user.name=T", "-c", "user.email=t@t", "commit", "-m", "user work"); err != nil {
			t.Fatal(err)
		}

		target := RetireTarget{
			Repo:           prep.Made.Repo,
			WorktreePath:   prep.Made.Path,
			Branch:         prep.Made.Branch,
			BaseOID:        prep.Mark.BaseOID,
			Token:          prep.Mark.Token,
			BootstrapFiles: prep.BootstrapFiles,
		}
		if _, err := Retire(t.Context(), target, RetireAllow{Branch: true}); err == nil {
			t.Fatal("expected Retire(Branch=true) to refuse advanced branch")
		}
		if exists, _ := BranchExists(t.Context(), root, prep.Made.Branch); !exists {
			t.Fatal("advanced branch with user commit was deleted")
		}
	})
}

// TestRetireB4RefLockAndTokenReadErrorsNeverSwallowed verifies that ref-lock
// contention and unreadable/missing admin tokens always return errors and
// never silently report success.
func TestRetireB4RefLockAndTokenReadErrorsNeverSwallowed(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX git test")
	}
	root, _ := initPromoteTestRepo(t, "")
	prep, err := PreparePromotion(t.Context(), PromoteOptions{
		SessionID: "s-b4",
		Project:   root,
		Branch:    "feat/b4-lock",
	})
	if err != nil {
		t.Fatal(err)
	}
	target := RetireTarget{
		Repo:           prep.Made.Repo,
		WorktreePath:   prep.Made.Path,
		Branch:         prep.Made.Branch,
		BaseOID:        prep.Mark.BaseOID,
		Token:          prep.Mark.Token,
		BootstrapFiles: prep.BootstrapFiles,
	}

	// Hold a Git ref lock on refs/heads/<branch>.lock.
	refLock := filepath.Join(root, ".git", "refs", "heads", filepath.FromSlash(prep.Made.Branch)+".lock")
	if err := os.MkdirAll(filepath.Dir(refLock), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(refLock, []byte("locked"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := Retire(t.Context(), target, RetireAllow{Branch: true}); err == nil {
		t.Fatal("expected Retire(Branch=true) to return error under ref lock")
	}
	if _, statErr := os.Stat(prep.Made.Path); statErr != nil {
		t.Fatalf("worktree was not restored after ref-lock error: %v", statErr)
	}
	if exists, _ := BranchExists(t.Context(), root, prep.Made.Branch); !exists {
		t.Fatal("branch disappeared under ref lock")
	}
	_ = os.Remove(refLock)

	// Missing/corrupt admin token file must return an error, never swallow.
	wtGitDir, err := worktreeGitDir(t.Context(), prep.Made.Path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(wtGitDir, promotionTokenFile)); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadPromotionToken(t.Context(), prep.Made.Path); err == nil {
		t.Fatal("expected ReadPromotionToken to error when token file is missing")
	}
	if _, err := Retire(t.Context(), target, RetireAllow{Branch: true}); err == nil {
		t.Fatal("expected Retire to error when token file is missing")
	}
	if _, statErr := os.Stat(prep.Made.Path); statErr != nil {
		t.Fatalf("worktree removed despite missing token: %v", statErr)
	}
}

// TestPreparePromotionNonDestructiveAndTokenIsolated verifies Invariant I5 & I6:
// failing PreparePromotion executes 0 destructive Git commands, preserves the
// created worktree/branch/.env, cleans up only refs/mako/promote/<token>/*, and
// isolates snapshot refs per token across back-to-back attempts.
func TestPreparePromotionNonDestructiveAndTokenIsolated(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX git test")
	}
	toml := `setup_cmd = "printf 'SECRET=1\n' > .env; exit 1"` + "\n"
	root, git := initPromoteTestRepo(t, toml)
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte(".env\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", ".gitignore")
	git("commit", "-q", "-m", "ignore env")

	var destructive []string
	recCtx := WithGitCommandObserver(t.Context(), func(_ string, args []string) {
		if IsDestructiveGitCommand(args) {
			destructive = append(destructive, strings.Join(args, " "))
		}
	})
	trustAll := func(repo, file string, data []byte) bool { return true }

	_, err := PreparePromotion(recCtx, PromoteOptions{
		SessionID: "sess-nondestructive",
		Project:   root,
		Branch:    "feat/fail-setup-1",
		Trusted:   trustAll,
	})
	if err == nil {
		t.Fatal("expected setup_cmd failure")
	}
	if len(destructive) > 0 {
		t.Fatalf("PreparePromotion executed destructive git commands on failure: %v", destructive)
	}
	var prepErr *PreparePromotionError
	if !errors.As(err, &prepErr) || !prepErr.WorktreeCreated || !prepErr.BranchCreated {
		t.Fatalf("err = %T (%v), want *PreparePromotionError with WorktreeCreated=true BranchCreated=true", err, err)
	}
	if !strings.HasPrefix(prepErr.Mark.SnapshotPrefix, "refs/mako/promote/prm_") {
		t.Fatalf("SnapshotPrefix = %q, want token-isolated refs/mako/promote/prm_*", prepErr.Mark.SnapshotPrefix)
	}
	// .env written by setup_cmd MUST survive on disk!
	if got, rerr := os.ReadFile(filepath.Join(prepErr.Mark.WorktreePath, ".env")); rerr != nil || string(got) != "SECRET=1\n" {
		t.Fatalf(".env in failed promotion worktree = %q, err=%v", got, rerr)
	}
	// Snapshot refs MUST be cleaned up.
	for _, suf := range []string{"/work", "/index"} {
		if _, err := gitOut(t.Context(), root, nil, "show-ref", "--verify", "--quiet", prepErr.Mark.SnapshotPrefix+suf); err == nil {
			t.Fatalf("snapshot ref %s%s was not cleaned up", prepErr.Mark.SnapshotPrefix, suf)
		}
	}

	// Second promotion on the SAME session gets a brand-new token & ref namespace.
	_, err2 := PreparePromotion(recCtx, PromoteOptions{
		SessionID: "sess-nondestructive",
		Project:   root,
		Branch:    "feat/fail-setup-2",
		Trusted:   trustAll,
	})
	var prepErr2 *PreparePromotionError
	if !errors.As(err2, &prepErr2) {
		t.Fatalf("second failure err = %v, want *PreparePromotionError", err2)
	}
	if prepErr2.Mark.Token == prepErr.Mark.Token || prepErr2.Mark.SnapshotPrefix == prepErr.Mark.SnapshotPrefix {
		t.Fatalf("token/prefix collided across back-to-back promotions: %+v vs %+v", prepErr.Mark, prepErr2.Mark)
	}
	if len(destructive) > 0 {
		t.Fatalf("destructive git commands recorded: %v", destructive)
	}
}

// A forced removal that fails part way leaves the worktree where the session
// has it, so that it can be removed again.
func TestRemoveWorktreeThatFailsCanBeTriedAgain(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("needs a folder that cannot be written")
	}
	root, _ := initPromoteTestRepo(t, "")
	prep, err := PreparePromotion(t.Context(), PromoteOptions{SessionID: "s", Project: root, Branch: "feat/stuck"})
	if err != nil {
		t.Fatal(err)
	}
	ro := filepath.Join(prep.Made.Path, "cache")
	writeFiles(t, ro, map[string]string{"f": "x"})
	if err := os.Chmod(ro, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		left, _ := filepath.Glob(filepath.Join(root+".worktrees", ".mako-retired-*", "cache"))
		for _, p := range append(left, ro) {
			_ = os.Chmod(p, 0o755)
		}
	})
	w := &protocol.Worktree{Repo: prep.Made.Repo, Path: prep.Made.Path, Branch: prep.Made.Branch}
	if _, err := RemoveWorktree(t.Context(), w, RemoveWorktreeOptions{Force: true}); err == nil {
		t.Fatal("removed a worktree with a folder that cannot be emptied")
	}
	if err := os.Chmod(ro, 0o755); err != nil {
		t.Fatalf("the worktree is not back in its place: %v", err)
	}
	if _, err := RemoveWorktree(t.Context(), w, RemoveWorktreeOptions{Force: true}); err != nil {
		t.Fatal(err)
	}
	gone(t, root+".worktrees", "feat-stuck")
}
