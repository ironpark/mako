package daemon

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestDaemonGitScopedChangesAndDiffSearchRPC(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "app.go"), []byte("package app\nfunc oldFn() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "app.go")
	runGit("commit", "-m", "initial")
	runGit("checkout", "-b", "feat/scopes")
	if err := os.WriteFile(filepath.Join(repo, "app.go"), []byte("package app\nfunc branchFn() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "app.go")
	runGit("commit", "-m", "branch work")

	// Start a local daemon and connect a client.
	d := meshDaemon(t, "scopes")
	c := dialDaemon(t, d)

	// Capture a turn checkpoint and record it on d.turns as checkpointTurn does.
	cp, err := gitops.CaptureSnapshot(ctx, repo, gitops.Checkpoint{Kind: gitops.CheckpointTurn, Session: "sess-1"})
	if err != nil {
		t.Fatalf("CaptureSnapshot: %v", err)
	}
	d.turns.record("sess-1", cp, true)

	// Verify gitStamp folds the turn checkpoint SHA.
	info := d.withHead(&protocol.SessionInfo{Id: "sess-1", Project: repo})
	if !strings.Contains(info.GetGitStamp(), "+cp:"+cp.Commit[:12]) {
		t.Fatalf("GitStamp = %q, want +cp:%s suffix", info.GetGitStamp(), cp.Commit[:12])
	}

	// Edit tracked file + add untracked file after checkpoint.
	if err := os.WriteFile(filepath.Join(repo, "app.go"), []byte("package app\nfunc branchFn() {}\nfunc turnNeedle() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "extra.txt"), []byte("untracked turnNeedle\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. GitScopedChanges(latest_turn) via Envelope 200->201.
	scTurn, err := c.GitScopedChanges(ctx, &protocol.GitScopedChanges{
		Path:      repo,
		DiffScope: protocol.DiffScopeLatestTurn,
		SessionId: "sess-1",
	})
	if err != nil {
		t.Fatalf("GitScopedChanges(latest_turn): %v", err)
	}
	if !scTurn.GetHasTurnCheckpoint() || scTurn.GetCheckpoint() != cp.Commit || len(scTurn.GetFiles()) != 2 {
		t.Fatalf("scTurn = %+v", scTurn)
	}

	// 2. GitScopedChanges(branch) resolves local main automatically.
	scBranch, err := c.GitScopedChanges(ctx, &protocol.GitScopedChanges{
		Path:      repo,
		DiffScope: protocol.DiffScopeBranch,
		Base:      "auto",
	})
	if err != nil {
		t.Fatalf("GitScopedChanges(branch): %v", err)
	}
	if scBranch.GetResolvedBase() != "main" || len(scBranch.GetFiles()) != 2 {
		t.Fatalf("scBranch = %+v", scBranch)
	}

	// 3. GitDiff with symbolic session_id resolves turn checkpoint and echoes diff_scope + checkpoint.
	diffRes, err := c.GitDiff(ctx, &protocol.GitDiff{
		Root:      repo,
		Path:      "app.go",
		SessionId: "sess-1",
	})
	if err != nil {
		t.Fatalf("GitDiff(session_id): %v", err)
	}
	if diffRes.GetDiffScope() != protocol.DiffScopeLatestTurn || diffRes.GetCheckpoint() != cp.Commit {
		t.Fatalf("diffRes meta = scope=%q cp=%q", diffRes.GetDiffScope(), diffRes.GetCheckpoint())
	}

	// 4. GitDiffSearch via Envelope 202->203.
	searchRes, err := c.GitDiffSearch(ctx, &protocol.GitDiffSearch{
		Root:      repo,
		Query:     "turnNeedle",
		DiffScope: protocol.DiffScopeLatestTurn,
		SessionId: "sess-1",
	})
	if err != nil {
		t.Fatalf("GitDiffSearch(latest_turn): %v", err)
	}
	if searchRes.GetTotalFiles() != 2 || len(searchRes.GetMatches()) != 2 {
		t.Fatalf("searchRes = %+v", searchRes)
	}

	// 5. Conflicting selectors are rejected explicitly on GitDiff, GitScopedChanges, GitDiffSearch.
	if _, err := c.GitDiff(ctx, &protocol.GitDiff{Root: repo, Path: "app.go", Base: "main", Checkpoint: cp.Commit}); err == nil {
		t.Fatal("expected error for conflicting GitDiff selectors (base + checkpoint)")
	}
	if _, err := c.GitScopedChanges(ctx, &protocol.GitScopedChanges{Path: repo, DiffScope: protocol.DiffScopeLatestTurn, Base: "main"}); err == nil {
		t.Fatal("expected error for conflicting GitScopedChanges selectors")
	}
	if _, err := c.GitDiffSearch(ctx, &protocol.GitDiffSearch{Root: repo, Query: "x", DiffScope: protocol.DiffScopeBranch, Commit: "abcdef1"}); err == nil {
		t.Fatal("expected error for conflicting GitDiffSearch selectors")
	}

	// 6. Explicit capture failure records "" so latest_turn does NOT fall back to older ref.
	d.turns.record("sess-1", gitops.CheckpointEntry{}, false)
	scFailed, err := c.GitScopedChanges(ctx, &protocol.GitScopedChanges{
		Path:      repo,
		DiffScope: protocol.DiffScopeLatestTurn,
		SessionId: "sess-1",
	})
	if err != nil {
		t.Fatalf("GitScopedChanges after failed capture: %v", err)
	}
	if scFailed.GetHasTurnCheckpoint() || scFailed.GetDisabledReason() == "" {
		t.Fatalf("expected disabled latest_turn after failed capture, got %+v", scFailed)
	}
}
