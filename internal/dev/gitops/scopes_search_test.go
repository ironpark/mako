package gitops

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestLatestTurnSnapshotHandlesUntrackedCommitsAndLargeFiles(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)

	// Pre-existing untracked files BEFORE the turn starts.
	mustWrite(t, filepath.Join(repo, "keep_untracked.txt"), "preexisting untracked\n")
	mustWrite(t, filepath.Join(repo, "edit_untracked.txt"), "before edit\n")
	mustWrite(t, filepath.Join(repo, "delete_untracked.txt"), "will be deleted\n")
	mustWrite(t, filepath.Join(repo, "tracked.go"), "package main\nfunc keep() {}\n")
	gitRunTest(t, repo, "add", "tracked.go")
	gitRunTest(t, repo, "commit", "-m", "add tracked.go")

	// Capture turn checkpoint C.
	cp, err := CaptureSnapshot(ctx, repo, Checkpoint{Kind: CheckpointTurn, Session: "s-turn-1", Prompt: "p1"})
	if err != nil {
		t.Fatalf("CaptureSnapshot: %v", err)
	}
	if cp.WorktreeKey == "" {
		t.Fatal("expected CheckpointEntry.WorktreeKey to be populated")
	}
	if err := ValidateCheckpointWorktree(ctx, repo, cp); err != nil {
		t.Fatalf("ValidateCheckpointWorktree on same worktree failed: %v", err)
	}

	// Mutate work tree during the turn:
	// 1. keep_untracked.txt stays UNCHANGED -> must NOT show as phantom Deletion!
	// 2. edit_untracked.txt edited.
	// 3. delete_untracked.txt deleted.
	// 4. new_untracked.txt created.
	// 5. tracked.go edited and COMMITTED mid-turn.
	// 6. huge_artifact.bin (> 4 MiB untracked) created -> skipped from snapshot T.
	mustWrite(t, filepath.Join(repo, "edit_untracked.txt"), "after edit\n")
	if err := os.Remove(filepath.Join(repo, "delete_untracked.txt")); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(repo, "new_untracked.txt"), "brand new turn file\n")
	mustWrite(t, filepath.Join(repo, "tracked.go"), "package main\nfunc changedInTurn() {}\n")
	gitRunTest(t, repo, "add", "tracked.go")
	gitRunTest(t, repo, "commit", "-m", "mid-turn commit")
	mustWrite(t, filepath.Join(repo, "huge_artifact.bin"), strings.Repeat("Z", maxCounted+1024))

	res, err := CheckpointChanges(ctx, repo, cp.Commit, "", cp.CreatedAt)
	if err != nil {
		t.Fatalf("CheckpointChanges: %v", err)
	}
	if res.GetScopeWarning() != "" {
		t.Fatalf("unexpected divergence warning on normal mid-turn commit: %q", res.GetScopeWarning())
	}

	byPath := map[string]*protocol.GitFile{}
	for _, f := range res.GetFiles() {
		byPath[f.GetPath()] = f
	}
	if _, phantom := byPath["keep_untracked.txt"]; phantom {
		t.Fatalf("keep_untracked.txt falsely reported as changed/deleted: %+v", byPath["keep_untracked.txt"])
	}
	if _, huge := byPath["huge_artifact.bin"]; huge {
		t.Fatalf("untracked >4 MiB file should be skipped from snapshot T: %+v", byPath["huge_artifact.bin"])
	}
	if f := byPath["edit_untracked.txt"]; f == nil || f.GetStatus() != protocol.GitModified {
		t.Fatalf("edit_untracked.txt = %+v, want modified", f)
	}
	if f := byPath["delete_untracked.txt"]; f == nil || f.GetStatus() != protocol.GitDeleted {
		t.Fatalf("delete_untracked.txt = %+v, want deleted", f)
	}
	if f := byPath["new_untracked.txt"]; f == nil || f.GetStatus() != protocol.GitAdded {
		t.Fatalf("new_untracked.txt = %+v, want added", f)
	}
	if f := byPath["tracked.go"]; f == nil || f.GetStatus() != protocol.GitModified {
		t.Fatalf("tracked.go = %+v, want modified (mid-turn commit)", f)
	}

	// CheckpointDiff reads blob(C) vs diskContent cleanly.
	d, err := CheckpointDiff(ctx, repo, cp.Commit, "", "tracked.go", "")
	if err != nil {
		t.Fatalf("CheckpointDiff: %v", err)
	}
	if d.GetDiffScope() != protocol.DiffScopeLatestTurn || d.GetCheckpoint() != cp.Commit {
		t.Fatalf("CheckpointDiff meta = scope=%q cp=%q", d.GetDiffScope(), d.GetCheckpoint())
	}
	foundLine := false
	for _, l := range d.GetLines() {
		if l.GetOp() == "+" && strings.Contains(l.GetText(), "changedInTurn") {
			foundLine = true
		}
	}
	if !foundLine {
		t.Fatalf("CheckpointDiff missing changedInTurn line: %+v", d.GetLines())
	}

	// Linked worktree validation must reject cp from main repo.
	wt, err := AddWorktree(ctx, repo, NewWorktree{Branch: "wt-check"})
	if err != nil {
		t.Fatalf("AddWorktree: %v", err)
	}
	if err := ValidateCheckpointWorktree(ctx, wt.Path, cp); err == nil {
		t.Fatal("expected ValidateCheckpointWorktree to reject main worktree checkpoint on linked worktree")
	}
}

func TestCheckpointDivergenceDetectionAndUnbornRoot(t *testing.T) {
	ctx := context.Background()

	// 1. Unborn repo (parentless root checkpoint C) must NOT error or falsely warn.
	unborn := t.TempDir()
	gitRunTest(t, unborn, "init", "-b", "main")
	gitRunTest(t, unborn, "config", "user.name", "Test")
	gitRunTest(t, unborn, "config", "user.email", "test@example.com")
	mustWrite(t, filepath.Join(unborn, "a.txt"), "v1\n")
	cpUnborn, err := CaptureSnapshot(ctx, unborn, Checkpoint{Kind: CheckpointTurn, Session: "s-unborn"})
	if err != nil {
		t.Fatalf("CaptureSnapshot unborn: %v", err)
	}
	mustWrite(t, filepath.Join(unborn, "a.txt"), "v2\n")
	resUnborn, err := CheckpointChanges(ctx, unborn, cpUnborn.Commit, "", cpUnborn.CreatedAt)
	if err != nil {
		t.Fatalf("CheckpointChanges unborn: %v", err)
	}
	if resUnborn.GetScopeWarning() != "" {
		t.Fatalf("unborn root checkpoint warned: %q", resUnborn.GetScopeWarning())
	}

	// 2. Normal repo: checkout -b right before capture in same second must NOT warn,
	// commit --amend must NOT warn, and git reset --hard HEAD~1 MUST warn naming "reset".
	repo := initTestRepo(t)
	mustWrite(t, filepath.Join(repo, "f.txt"), "c1\n")
	gitRunTest(t, repo, "add", "f.txt")
	gitRunTest(t, repo, "commit", "-m", "c1")
	gitRunTest(t, repo, "checkout", "-b", "feat-turn")

	cp, err := CaptureSnapshot(ctx, repo, Checkpoint{Kind: CheckpointTurn, Session: "s-div"})
	if err != nil {
		t.Fatalf("CaptureSnapshot: %v", err)
	}
	mustWrite(t, filepath.Join(repo, "f.txt"), "c2\n")
	gitRunTest(t, repo, "add", "f.txt")
	gitRunTest(t, repo, "commit", "-m", "c2")
	mustWrite(t, filepath.Join(repo, "f.txt"), "c2-amended\n")
	gitRunTest(t, repo, "add", "f.txt")
	gitRunTest(t, repo, "commit", "--amend", "-m", "c2 amended")

	resAmend, err := CheckpointChanges(ctx, repo, cp.Commit, "", cp.CreatedAt)
	if err != nil {
		t.Fatalf("CheckpointChanges after amend: %v", err)
	}
	if resAmend.GetScopeWarning() != "" {
		t.Fatalf("expected no warning after commit+amend, got %q", resAmend.GetScopeWarning())
	}

	// Reset backwards -> reflog detects "reset".
	gitRunTest(t, repo, "reset", "--hard", "HEAD~1")
	resReset, err := CheckpointChanges(ctx, repo, cp.Commit, "", cp.CreatedAt)
	if err != nil {
		t.Fatalf("CheckpointChanges after reset: %v", err)
	}
	if !strings.Contains(strings.ToLower(resReset.GetScopeWarning()), "reset") {
		t.Fatalf("expected reset warning, got %q", resReset.GetScopeWarning())
	}
}

func TestResolveBaseBranchPrefersOriginDefaultAndSubfolderBaseStatus(t *testing.T) {
	ctx := context.Background()
	remote := t.TempDir()
	gitRunTest(t, remote, "init", "--bare", "-b", "main")

	seed := t.TempDir()
	gitRunTest(t, seed, "clone", remote, ".")
	gitRunTest(t, seed, "config", "user.name", "Test")
	gitRunTest(t, seed, "config", "user.email", "test@example.com")
	mustWrite(t, filepath.Join(seed, "base.txt"), "base1\n")
	gitRunTest(t, seed, "add", "base.txt")
	gitRunTest(t, seed, "commit", "-m", "base1")
	gitRunTest(t, seed, "push", "-u", "origin", "main")

	// Clone repo so refs/remotes/origin/HEAD -> origin/main.
	work := t.TempDir()
	gitRunTest(t, work, "clone", remote, ".")
	gitRunTest(t, work, "config", "user.name", "Test")
	gitRunTest(t, work, "config", "user.email", "test@example.com")

	// Advance origin/main via seed while leaving work's local main stale!
	mustWrite(t, filepath.Join(seed, "upstream.txt"), "from origin\n")
	gitRunTest(t, seed, "add", "upstream.txt")
	gitRunTest(t, seed, "commit", "-m", "upstream advance")
	gitRunTest(t, seed, "push", "origin", "main")
	gitRunTest(t, work, "fetch", "origin")

	// Branch off origin/main (local main is stale behind origin/main).
	gitRunTest(t, work, "checkout", "-b", "feat/pr", "origin/main")
	if err := os.MkdirAll(filepath.Join(work, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(work, "sub", "feat.go"), "package sub\n")
	gitRunTest(t, work, "add", "sub/feat.go")
	gitRunTest(t, work, "commit", "-m", "feat commit")
	mustWrite(t, filepath.Join(work, "sub", "untracked.go"), "package sub // untracked\n")

	res := ResolveBaseBranch(ctx, work, "")
	if res.DisabledReason != "" {
		t.Fatalf("ResolveBaseBranch disabled: %q", res.DisabledReason)
	}
	if res.Base != "origin/main" {
		t.Fatalf("ResolveBaseBranch = %q, want origin/main (preferred over stale local main)", res.Base)
	}

	// Subfolder BaseStatus must return repo-relative paths ("sub/untracked.go", NOT "untracked.go").
	bs, err := BaseStatus(ctx, filepath.Join(work, "sub"), res.CompareRef)
	if err != nil {
		t.Fatalf("BaseStatus from subfolder: %v", err)
	}
	var paths []string
	for _, f := range bs.GetFiles() {
		paths = append(paths, f.GetPath())
	}
	// Because origin/main was preferred, upstream.txt is NOT in the diff; only sub/feat.go and sub/untracked.go!
	if len(paths) != 2 || paths[0] != "sub/feat.go" || paths[1] != "sub/untracked.go" {
		t.Fatalf("subfolder BaseStatus paths = %v, want [sub/feat.go sub/untracked.go]", paths)
	}

	// LogWithBase("auto") returns --first-parent commits since merge-base.
	hist, err := LogWithBase(ctx, work, 50, "", "auto", "")
	if err != nil {
		t.Fatalf("LogWithBase: %v", err)
	}
	if hist.GetResolvedBase() != "origin/main" || hist.GetOnBaseBranch() {
		t.Fatalf("LogWithBase meta = base=%q onBase=%v", hist.GetResolvedBase(), hist.GetOnBaseBranch())
	}
	if len(hist.GetCommits()) != 1 || hist.GetCommits()[0].GetSubject() != "feat commit" {
		t.Fatalf("LogWithBase commits = %+v, want [feat commit]", hist.GetCommits())
	}

	// Detached HEAD returns a clean DisabledReason without error.
	gitRunTest(t, work, "checkout", "--detach", "HEAD")
	det := ResolveBaseBranch(ctx, work, "")
	if det.DisabledReason == "" {
		t.Fatal("expected DisabledReason on detached HEAD")
	}
}

func TestSearchDiffAllFourScopes(t *testing.T) {
	ctx := context.Background()
	repo := initTestRepo(t)
	mustWrite(t, filepath.Join(repo, "a.go"), "package a\nfunc original() {}\n")
	gitRunTest(t, repo, "add", "a.go")
	gitRunTest(t, repo, "commit", "-m", "initial")

	gitRunTest(t, repo, "checkout", "-b", "feature")
	mustWrite(t, filepath.Join(repo, "a.go"), "package a\nfunc branchToken() {}\n")
	gitRunTest(t, repo, "add", "a.go")
	gitRunTest(t, repo, "commit", "-m", "feature commit")
	commitHash := strings.TrimSpace(gitRunTest(t, repo, "rev-parse", "HEAD"))

	cp, err := CaptureSnapshot(ctx, repo, Checkpoint{Kind: CheckpointTurn, Session: "s-search"})
	if err != nil {
		t.Fatalf("CaptureSnapshot: %v", err)
	}
	mustWrite(t, filepath.Join(repo, "a.go"), "package a\nfunc branchToken() {}\nfunc turnToken() {}\n")
	mustWrite(t, filepath.Join(repo, "untracked.go"), "package a\n// untrackedToken\n")

	// 1. uncommitted: finds turnToken in tracked a.go AND untrackedToken in untracked.go.
	r1, err := SearchDiff(ctx, repo, DiffSearchRequest{Query: "token", Scope: protocol.DiffScopeUncommitted})
	if err != nil {
		t.Fatalf("SearchDiff uncommitted: %v", err)
	}
	if r1.GetTotalFiles() != 2 {
		t.Fatalf("uncommitted TotalFiles = %d, want 2 (matches=%+v)", r1.GetTotalFiles(), r1.GetMatches())
	}

	// 2. latest_turn: finds turnToken + untrackedToken via C..T.
	r2, err := SearchDiff(ctx, repo, DiffSearchRequest{Query: "token", Scope: protocol.DiffScopeLatestTurn, Checkpoint: cp.Commit})
	if err != nil {
		t.Fatalf("SearchDiff latest_turn: %v", err)
	}
	if r2.GetTotalFiles() != 2 || r2.GetCheckpoint() != cp.Commit {
		t.Fatalf("latest_turn result = files=%d cp=%q matches=%+v", r2.GetTotalFiles(), r2.GetCheckpoint(), r2.GetMatches())
	}

	// 3. commit: finds branchToken in commitHash.
	r3, err := SearchDiff(ctx, repo, DiffSearchRequest{Query: "branchToken", Scope: protocol.DiffScopeCommit, Commit: commitHash})
	if err != nil {
		t.Fatalf("SearchDiff commit: %v", err)
	}
	if len(r3.GetMatches()) != 1 || r3.GetMatches()[0].GetPath() != "a.go" {
		t.Fatalf("commit search matches = %+v", r3.GetMatches())
	}

	// 4. branch: finds branchToken, turnToken, and untrackedToken against main.
	r4, err := SearchDiff(ctx, repo, DiffSearchRequest{Query: "token", Scope: protocol.DiffScopeBranch, Base: "auto"})
	if err != nil {
		t.Fatalf("SearchDiff branch: %v", err)
	}
	if r4.GetTotalFiles() != 2 {
		t.Fatalf("branch TotalFiles = %d, want 2 (matches=%+v)", r4.GetTotalFiles(), r4.GetMatches())
	}
}

func initTestRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	gitRunTest(t, dir, "init", "-b", "main")
	gitRunTest(t, dir, "config", "user.name", "Test")
	gitRunTest(t, dir, "config", "user.email", "test@example.com")
	mustWrite(t, filepath.Join(dir, "README.md"), "init\n")
	gitRunTest(t, dir, "add", "README.md")
	gitRunTest(t, dir, "commit", "-m", "root")
	return dir
}

func gitRunTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := gitOut(context.Background(), dir, nil, args...)
	if err != nil {
		t.Fatalf("git %v in %s: %v", args, dir, err)
	}
	return string(out)
}

func mustWrite(t *testing.T, p, content string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}
