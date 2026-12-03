package daemon

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/plugin"
	"github.com/ironpark/mako/internal/wire/config"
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

func TestDaemonCheckpointProvenanceResetPersistenceAndCacheGen(t *testing.T) {
	ctx := context.Background()
	repo := t.TempDir()
	runGit := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	runGit(repo, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(repo, "add", "a.txt")
	runGit(repo, "commit", "-m", "c1")
	c1 := runGit(repo, "rev-parse", "HEAD")

	if err := os.WriteFile(filepath.Join(repo, "b.txt"), []byte("two\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(repo, "add", "b.txt")
	runGit(repo, "commit", "-m", "c2")

	// Linked worktree to test cross-worktree checkpoint_to rejection.
	wtDir := filepath.Join(t.TempDir(), "wt2")
	runGit(repo, "worktree", "add", "-b", "other", wtDir)
	cpOther, err := gitops.CaptureSnapshot(ctx, wtDir, gitops.Checkpoint{Kind: gitops.CheckpointTurn, Session: "sess-other"})
	if err != nil {
		t.Fatalf("CaptureSnapshot(wt2): %v", err)
	}

	d := meshDaemon(t, "provenance")
	c := dialDaemon(t, d)

	cp1, err := gitops.CaptureSnapshot(ctx, repo, gitops.Checkpoint{Kind: gitops.CheckpointTurn, Session: "sess-a"})
	if err != nil {
		t.Fatalf("CaptureSnapshot(repo): %v", err)
	}
	d.turns.record("sess-a", cp1, true)

	// P1 #3: Reject ordinary commit as checkpoint or checkpoint_to.
	if _, err := c.GitDiff(ctx, &protocol.GitDiff{Root: repo, Path: "a.txt", Checkpoint: c1}); err == nil {
		t.Fatal("expected GitDiff to reject ordinary non-checkpoint commit as checkpoint")
	}
	if _, err := c.GitDiff(ctx, &protocol.GitDiff{Root: repo, Path: "a.txt", Checkpoint: cp1.Commit, CheckpointTo: c1}); err == nil {
		t.Fatal("expected GitDiff to reject ordinary non-checkpoint commit as checkpoint_to")
	}
	if _, err := c.GitScopedChanges(ctx, &protocol.GitScopedChanges{
		Path:         repo,
		DiffScope:    protocol.DiffScopeLatestTurn,
		Checkpoint:   cp1.Commit,
		CheckpointTo: cpOther.Commit,
	}); err == nil {
		t.Fatal("expected GitScopedChanges to reject another worktree's checkpoint as checkpoint_to")
	}
	if _, err := c.GitDiff(ctx, &protocol.GitDiff{
		Root:       repo,
		Path:       "a.txt",
		SessionId:  "sess-b",
		Checkpoint: cp1.Commit,
	}); err == nil {
		t.Fatal("expected GitDiff to reject mismatched session_id + checkpoint pair")
	}

	// P1 #5: Real daemon GitScopedChanges RPC after git reset MUST report ScopeWarning even with cached T.
	if _, err := c.GitScopedChanges(ctx, &protocol.GitScopedChanges{
		Path:      repo,
		DiffScope: protocol.DiffScopeLatestTurn,
		SessionId: "sess-a",
	}); err != nil {
		t.Fatalf("initial GitScopedChanges: %v", err)
	}
	runGit(repo, "reset", "--hard", "HEAD~1")
	d.snapCache.invalidate(repo)
	scReset, err := c.GitScopedChanges(ctx, &protocol.GitScopedChanges{
		Path:      repo,
		DiffScope: protocol.DiffScopeLatestTurn,
		SessionId: "sess-a",
	})
	if err != nil {
		t.Fatalf("GitScopedChanges after reset: %v", err)
	}
	if scReset.GetScopeWarning() == "" {
		t.Fatal("expected daemon GitScopedChanges RPC to return ScopeWarning after git reset")
	}

	// P1 #7: snapshotTreeCache refuses storing a snapshot built before invalidation.
	key, gen := d.snapCache.begin(repo)
	d.snapCache.invalidate(repo)
	d.snapCache.put(key, gen, gitops.Stamp(repo), "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	if _, ok := d.snapCache.get(key, gitops.Stamp(repo)); ok {
		t.Fatal("snapshotTreeCache stored stale snapshot from superseded generation")
	}

	// P2 #16: Whitespace-only / leading-space search queries are preserved literally.
	if err := os.WriteFile(filepath.Join(repo, "a.txt"), []byte("one\n    indented line\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wsRes, err := c.GitDiffSearch(ctx, &protocol.GitDiffSearch{
		Root:      repo,
		Query:     "    ",
		DiffScope: protocol.DiffScopeUncommitted,
	})
	if err != nil {
		t.Fatalf("GitDiffSearch whitespace query: %v", err)
	}
	if len(wsRes.GetMatches()) != 1 {
		t.Fatalf("expected 1 match for literal 4-space query, got %+v", wsRes.GetMatches())
	}

	// P1 #4: Persist capture failure across daemon restart so older ref is NOT resurrected.
	stateDir := t.TempDir()
	d.sessionMu.Lock()
	d.sessionPath = filepath.Join(stateDir, "sessions.json")
	if d.saved == nil {
		d.saved = map[string]savedSession{}
	}
	d.saved["sess-a"] = savedSession{
		Info:    &protocol.SessionInfo{Id: "sess-a", Project: repo},
		Request: &protocol.OpenSession{},
	}
	d.sessionMu.Unlock()
	rec := d.turns.recordOutcome("sess-a", gitops.CheckpointEntry{}, false, "No checkpoint was captured for the current turn.")
	d.persistTurnCheckpoint("sess-a", rec)

	nodeID := d.config().NodeID
	d2 := meshDaemonWith(t, "restarted", func(cfg *config.Config) {
		cfg.NodeID = nodeID
	})
	if err := d2.loadSessions(stateDir); err != nil {
		t.Fatalf("loadSessions on restart: %v", err)
	}
	c2 := dialDaemon(t, d2)
	scAfterRestart, err := c2.GitScopedChanges(ctx, &protocol.GitScopedChanges{
		Path:      repo,
		DiffScope: protocol.DiffScopeLatestTurn,
		SessionId: "sess-a",
	})
	if err != nil {
		t.Fatalf("GitScopedChanges after restart: %v", err)
	}
	if scAfterRestart.GetHasTurnCheckpoint() || scAfterRestart.GetDisabledReason() == "" {
		t.Fatalf("expected persisted capture failure after daemon restart, got %+v", scAfterRestart)
	}

	// P1 #1: Folder-scoped plugin read when ONLY subfolder is authorized must NOT widen to sibling files.
	subDir := filepath.Join(repo, "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "sibling.txt"), []byte("sibling\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(subDir, "inside.txt"), []byte("inside\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Register only subDir as an allowed project scope on a fresh daemon (not repo top).
	d3 := meshDaemon(t, "subonly")
	d3Node := d3.config().NodeID
	d3.sessionMu.Lock()
	if d3.saved == nil {
		d3.saved = map[string]savedSession{}
	}
	d3.saved["sub-only"] = savedSession{
		Info:    &protocol.SessionInfo{Id: "sub-only", NodeId: d3Node, Project: subDir},
		Request: &protocol.OpenSession{},
	}
	d3.sessionMu.Unlock()
	gh := daemonGitHost{d: d3}
	subScoped, err := gh.ScopedChanges(ctx, plugin.GitTarget{Node: d3Node, Path: subDir}, &protocol.GitScopedChanges{
		DiffScope: protocol.DiffScopeBranch,
		Base:      "main",
	})
	if err != nil {
		t.Fatalf("daemonGitHost.ScopedChanges(subDir): %v", err)
	}
	for _, f := range subScoped.GetFiles() {
		if !strings.HasPrefix(f.GetPath(), "sub/") {
			t.Fatalf("subfolder-only ScopedChanges leaked sibling path %q (files=%+v)", f.GetPath(), subScoped.GetFiles())
		}
	}
	if subScoped.GetRoot() != realPath(subDir) {
		t.Fatalf("subfolder-only ScopedChanges widened Root to %q, want %q", subScoped.GetRoot(), realPath(subDir))
	}
}
