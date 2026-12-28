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
	t.Parallel()
	ctx := context.Background()
	repo := initScopeTestRepo(t)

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
	t.Parallel()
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
	repo := initScopeTestRepo(t)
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
	t.Parallel()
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
	t.Parallel()
	ctx := context.Background()
	repo := initScopeTestRepo(t)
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

func initScopeTestRepo(t *testing.T) string {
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

func TestOversizedUntrackedFileNotDeletedOnLatestTurn(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := initScopeTestRepo(t)

	// Create a >4 MiB untracked file BEFORE turn capture.
	bigBefore := filepath.Join(repo, "big-before.bin")
	payload := make([]byte, maxCounted+1024)
	for i := range payload {
		payload[i] = 'A'
	}
	if err := os.WriteFile(bigBefore, payload, 0o644); err != nil {
		t.Fatal(err)
	}

	cp, err := CaptureSnapshot(ctx, repo, Checkpoint{Kind: CheckpointTurn, Session: "sess-big"})
	if err != nil {
		t.Fatalf("CaptureSnapshot: %v", err)
	}
	// Create another >4 MiB untracked file AFTER turn capture, plus a small file.
	if err := os.WriteFile(filepath.Join(repo, "big-after.bin"), payload, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "small.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := CheckpointChangesIn(ctx, repo, cp.Commit, "", cp.CreatedAt, true, "")
	if err != nil {
		t.Fatalf("CheckpointChangesIn: %v", err)
	}
	for _, f := range res.GetFiles() {
		if f.GetPath() == "big-before.bin" {
			t.Fatalf("pre-existing oversized untracked file must not appear as deleted: %+v", f)
		}
		if f.GetPath() == "big-after.bin" {
			t.Fatalf("newly created oversized untracked file must be omitted from comparison: %+v", f)
		}
	}
	if len(res.GetFiles()) != 1 || res.GetFiles()[0].GetPath() != "small.txt" {
		t.Fatalf("files = %+v, want only small.txt", res.GetFiles())
	}
	// Full checkpoint C itself must still retain big-before.bin for rewind.
	if _, err := gitOut(ctx, repo, nil, "cat-file", "-e", cp.Commit+":big-before.bin"); err != nil {
		t.Fatalf("full checkpoint commit lost pre-existing oversized file for rewind: %v", err)
	}
}

func TestWorktreeSnapshotDisablesCleanFilter(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := initScopeTestRepo(t)
	marker := filepath.Join(t.TempDir(), "filter-ran")
	if err := os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("*.txt filter=evil\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRunTest(t, repo, "config", "filter.evil.clean", "touch "+marker+" && cat")
	gitRunTest(t, repo, "config", "filter.evil.smudge", "cat")
	if err := os.WriteFile(filepath.Join(repo, "note.txt"), []byte("untrusted content\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if _, err := WorktreeSnapshotTree(ctx, repo); err != nil {
		t.Fatalf("WorktreeSnapshotTree: %v", err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("WorktreeSnapshotTree invoked repo-configured clean filter!")
	}
}

func TestSingleFileDiffConfinesIntermediateSymlink(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := initScopeTestRepo(t)
	outside := t.TempDir()
	secret := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(secret, []byte("TOP_SECRET_DATA\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(repo, "escape")); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	cp, err := CaptureSnapshot(ctx, repo, Checkpoint{Kind: CheckpointTurn, Session: "sess-sym"})
	if err != nil {
		t.Fatalf("CaptureSnapshot: %v", err)
	}
	diff, err := CheckpointDiff(ctx, repo, cp.Commit, "", "escape/secret.txt", "")
	if err != nil {
		t.Fatalf("CheckpointDiff: %v", err)
	}
	for _, l := range diff.GetLines() {
		if strings.Contains(l.GetText(), "TOP_SECRET_DATA") {
			t.Fatal("CheckpointDiff read file outside worktree via intermediate symlink!")
		}
	}
}

func TestFindCheckpointRejectsOrdinaryCommitAndLiveCompareDetectsReset(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := initScopeTestRepo(t)
	head := strings.TrimSpace(gitRunTest(t, repo, "rev-parse", "HEAD"))

	if _, ok, err := FindCheckpoint(ctx, repo, head); err != nil || ok {
		t.Fatalf("FindCheckpoint(ordinary commit) = (ok=%v, err=%v), want false/nil", ok, err)
	}

	// Second commit so we can reset back to C^^ and test liveCompare with cached T + stale reflog.
	if err := os.WriteFile(filepath.Join(repo, "b.txt"), []byte("two\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRunTest(t, repo, "add", "b.txt")
	gitRunTest(t, repo, "commit", "-m", "second")

	cp, err := CaptureSnapshot(ctx, repo, Checkpoint{Kind: CheckpointTurn, Session: "sess-div"})
	if err != nil {
		t.Fatalf("CaptureSnapshot: %v", err)
	}
	gitRunTest(t, repo, "reset", "--hard", "HEAD~1")
	snapT, err := WorktreeSnapshotTree(ctx, repo)
	if err != nil {
		t.Fatalf("WorktreeSnapshotTree: %v", err)
	}

	// Passing cached snapT with liveCompare=true MUST still detect divergence.
	res, err := CheckpointChangesIn(ctx, repo, cp.Commit, snapT, cp.CreatedAt, true, "")
	if err != nil {
		t.Fatalf("CheckpointChangesIn: %v", err)
	}
	if res.GetScopeWarning() == "" {
		t.Fatal("expected ScopeWarning after git reset even when cached T is supplied")
	}

	// Even if HEAD reflog is truncated/stale (does not match HEAD), ancestry fallback
	// must NOT misclassify reset-to-C^^ as an amend.
	gitDir, _ := worktreeGitDir(ctx, repo)
	_ = os.WriteFile(filepath.Join(gitDir, "logs", "HEAD"), []byte("0000000000000000000000000000000000000000 "+cp.Commit+" Test <t@t> 1700000000 +0000\tcommit: stale\n"), 0o644)
	res2, err := CheckpointChangesIn(ctx, repo, cp.Commit, snapT, cp.CreatedAt, true, "")
	if err != nil {
		t.Fatalf("CheckpointChangesIn stale reflog: %v", err)
	}
	if res2.GetScopeWarning() == "" {
		t.Fatal("expected divergence warning when reflog is stale and HEAD reset to C^^")
	}
}

func TestSubfolderPrefixAndReconciledBranchStatusAndOversizedTrackedSearch(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	repo := initScopeTestRepo(t)
	if err := os.MkdirAll(filepath.Join(repo, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "sibling.txt"), []byte("secretSiblingToken\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "sub", "a.txt"), []byte("subToken\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRunTest(t, repo, "add", ".")
	gitRunTest(t, repo, "commit", "-m", "add sub and sibling")
	gitRunTest(t, repo, "checkout", "-b", "feat/sub")

	// Modify both sibling and sub; remove sub/a.txt from index and recreate identical untracked.
	if err := os.WriteFile(filepath.Join(repo, "sibling.txt"), []byte("secretSiblingToken changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "sub", "new.txt"), []byte("subToken added\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRunTest(t, repo, "rm", "--cached", "sub/a.txt")

	// P1 #1: subfolder-restricted SearchDiff must NOT return sibling.txt.
	sr, err := SearchDiff(ctx, filepath.Join(repo, "sub"), DiffSearchRequest{
		Query: "Token",
		Scope: protocol.DiffScopeUncommitted,
	})
	if err != nil {
		t.Fatalf("SearchDiff subfolder: %v", err)
	}
	for _, m := range sr.GetMatches() {
		if m.GetPath() == "sibling.txt" {
			t.Fatalf("subfolder SearchDiff leaked sibling file: %+v", m)
		}
	}

	// P2 #3: BaseStatus must reconcile rm-from-index + identical untracked sub/a.txt (not D+A).
	bs, err := BaseStatusIn(ctx, repo, "main", "sub")
	if err != nil {
		t.Fatalf("BaseStatusIn: %v", err)
	}
	for _, f := range bs.GetFiles() {
		if f.GetPath() == "sibling.txt" {
			t.Fatalf("BaseStatusIn(sub) leaked sibling.txt")
		}
		if f.GetPath() == "sub/a.txt" {
			t.Fatalf("BaseStatusIn should omit identical deleted+untracked sub/a.txt, got %+v", f)
		}
	}

	// P2 #2: Oversized tracked text file (>4 MiB) search hit must be drawer_only.
	bigTracked := filepath.Join(repo, "big.txt")
	var sb strings.Builder
	sb.WriteString("first line uniqueBigHit\n")
	chunk := strings.Repeat("b", 1023) + "\n"
	for sb.Len() <= maxCounted+2048 {
		sb.WriteString(chunk)
	}
	if err := os.WriteFile(bigTracked, []byte(sb.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	gitRunTest(t, repo, "add", "big.txt")
	srBig, err := SearchDiff(ctx, repo, DiffSearchRequest{
		Query: "uniqueBigHit",
		Scope: protocol.DiffScopeUncommitted,
	})
	if err != nil {
		t.Fatalf("SearchDiff oversized tracked: %v", err)
	}
	if len(srBig.GetMatches()) != 1 || !srBig.GetMatches()[0].GetDrawerOnly() {
		t.Fatalf("expected oversized tracked file hit to be drawer_only, got %+v", srBig.GetMatches())
	}

	// P2 #5: Disabled branch search (detached HEAD) surfaces DisabledReason.
	gitRunTest(t, repo, "checkout", "--detach", "HEAD")
	srDis, err := SearchDiff(ctx, repo, DiffSearchRequest{
		Query: "subToken",
		Scope: protocol.DiffScopeBranch,
		Base:  "auto",
	})
	if err != nil {
		t.Fatalf("SearchDiff detached branch: %v", err)
	}
	if srDis.GetDisabledReason() == "" {
		t.Fatalf("expected DisabledReason on detached HEAD branch search, got %+v", srDis)
	}
}
