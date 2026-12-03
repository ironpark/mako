package daemon

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/sys/repotrust"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func initDaemonGitRepo(t *testing.T, tomlContent string) (string, []byte) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	repo := t.TempDir()
	t.Cleanup(func() { _ = os.RemoveAll(repo + ".worktrees") })
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=T", "-c", "user.email=t@example.com"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "app.txt"), []byte("v1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("*.marker\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var cfgBytes []byte
	if tomlContent != "" {
		cfgBytes = []byte(tomlContent)
		if err := os.MkdirAll(filepath.Join(repo, ".mako"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, ".mako", "worktree.toml"), cfgBytes, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	git("add", "-A")
	git("commit", "-q", "-m", "init")
	return repo, cfgBytes
}

func waitForCond(t *testing.T, timeout time.Duration, fn func() bool, desc string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func TestSandboxedWorktreesPersistedAcrossRestart(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell hook test")
	}
	cfgDir := t.TempDir()
	toml := `
teardown_cmd = "touch \"$MAKO_WORKTREE_REPO/teardown.marker\""
session_close_cmd = "touch \"$MAKO_WORKTREE_REPO/close.marker\""
`
	repo, cfgBytes := initDaemonGitRepo(t, toml)
	made, err := gitops.AddWorktree(t.Context(), repo, gitops.NewWorktree{Branch: "boxed-wt"})
	if err != nil {
		t.Fatal(err)
	}

	d1 := New(&config.Config{NodeID: "n1"}, nil)
	d1.repoTrust = repotrust.Open(cfgDir)
	if _, err := d1.repoTrust.Trust(repo, gitops.WorktreeConfigFile, repotrust.Hash(cfgBytes)); err != nil {
		t.Fatal(err)
	}
	d1.loadSandboxedWorktrees(cfgDir)
	d1.sessionMu.Lock()
	d1.noteSandboxedWorktreeLocked(made.Path)
	d1.sessionMu.Unlock()

	if _, err := os.Stat(filepath.Join(cfgDir, sandboxedWorktreesFile)); err != nil {
		t.Fatalf("sandboxed-worktrees.json not written: %v", err)
	}

	// Simulate daemon restart: brand new Daemon loads persisted taint.
	d2 := New(&config.Config{NodeID: "n1"}, nil)
	d2.repoTrust = repotrust.Open(cfgDir)
	d2.loadSandboxedWorktrees(cfgDir)
	if !d2.worktreeSandboxed(made.Path) {
		t.Fatal("sandboxed worktree taint was lost across daemon restart")
	}

	// Removing worktree on d2 must NOT run teardown_cmd because taint survived restart.
	w := &protocol.Worktree{Repo: made.Repo, Path: made.Path, Branch: made.Branch, Base: made.Base}
	if _, err := d2.gitRunLocal(t.Context(), &protocol.GitRun{Root: made.Path, Op: protocol.GitOpRemoveWT, Worktree: w}); err != nil {
		t.Fatalf("removeWorktreeLocal: %v", err)
	}
	if _, err := os.Stat(filepath.Join(repo, "teardown.marker")); err == nil {
		t.Fatal("teardown_cmd ran in a sandboxed worktree after daemon restart")
	}
	if d2.worktreeSandboxed(made.Path) {
		t.Fatal("sandboxed worktree taint was not cleared after worktree removal")
	}
}

func TestAsyncWorktreeSetupLifecycleAndRestartSweep(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell hook test")
	}
	cfgDir := t.TempDir()
	toml := `
setup_async = true
setup_cmd = "echo line1; echo line2; echo final-boom; exit 1"
`
	repo, cfgBytes := initDaemonGitRepo(t, toml)

	d := New(&config.Config{NodeID: "n1"}, nil)
	d.repoTrust = repotrust.Open(cfgDir)
	if _, err := d.repoTrust.Trust(repo, gitops.WorktreeConfigFile, repotrust.Hash(cfgBytes)); err != nil {
		t.Fatal(err)
	}
	d.worktreeHooks.load(cfgDir)

	made, err := gitops.AddWorktree(t.Context(), repo, gitops.NewWorktree{Branch: "fail-async", Trusted: d.repoTrust.Trusted})
	if err != nil {
		t.Fatal(err)
	}
	if made.PendingSetup == nil {
		t.Fatal("expected PendingSetup")
	}
	d.worktreeHooks.startSetup(d, *made.PendingSetup)

	waitForCond(t, 5*time.Second, func() bool {
		st := d.worktreeHooks.status(made.Path)
		return st != nil && st.GetState() == protocol.WorktreeSetupFailed
	}, "async setup failure")

	st := d.worktreeHooks.status(made.Path)
	if strings.Contains(st.GetError(), "\n") || st.GetError() != "final-boom" {
		t.Fatalf("expected concise single-line error 'final-boom', got %q", st.GetError())
	}

	// Verify withHead attaches WorktreeSetupStatus to SessionInfo.
	info := d.withHead(&protocol.SessionInfo{
		Id:       "s1",
		Project:  made.Path,
		Worktree: &protocol.Worktree{Repo: made.Repo, Path: made.Path, Branch: made.Branch},
	})
	if info.GetWorktreeSetup().GetState() != protocol.WorktreeSetupFailed {
		t.Fatalf("withHead WorktreeSetup = %+v, want failed", info.GetWorktreeSetup())
	}

	// Verify restart sweep transitions persisted queued/running -> interrupted.
	stalePath := filepath.Join(cfgDir, worktreeSetupStatusFile)
	raw, _ := json.Marshal(worktreeSetupFile{
		Statuses: map[string]worktreeSetupRecord{
			made.Path: {State: protocol.WorktreeSetupRunning},
		},
	})
	if err := os.WriteFile(stalePath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	d2 := New(&config.Config{NodeID: "n1"}, nil)
	d2.worktreeHooks.load(cfgDir)
	swept := d2.worktreeHooks.status(made.Path)
	if swept.GetState() != protocol.WorktreeSetupInterrupted {
		t.Fatalf("swept state = %q, want interrupted", swept.GetState())
	}
}

func TestAsyncSetupNotCanceledOnCloseSessionButCanceledOnRemoveWorktree(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell hook test")
	}
	cfgDir := t.TempDir()
	toml := `
setup_async = true
setup_cmd = "touch \"$MAKO_WORKTREE_PATH/setup.started\"; sleep 30; touch \"$MAKO_WORKTREE_PATH/setup.finished\""
`
	repo, cfgBytes := initDaemonGitRepo(t, toml)

	d := New(&config.Config{NodeID: "n1"}, nil)
	d.repoTrust = repotrust.Open(cfgDir)
	if _, err := d.repoTrust.Trust(repo, gitops.WorktreeConfigFile, repotrust.Hash(cfgBytes)); err != nil {
		t.Fatal(err)
	}
	if err := d.loadSessions(cfgDir); err != nil {
		t.Fatal(err)
	}
	d.worktreeHooks.load(cfgDir)
	t.Cleanup(d.worktreeHooks.closeAndWait)

	made, err := gitops.AddWorktree(t.Context(), repo, gitops.NewWorktree{Branch: "long-setup", Trusted: d.repoTrust.Trusted})
	if err != nil {
		t.Fatal(err)
	}
	wtProto := &protocol.Worktree{Repo: made.Repo, Path: made.Path, Branch: made.Branch, Base: made.Base}
	d.worktreeHooks.startSetup(d, *made.PendingSetup)

	waitForCond(t, 5*time.Second, func() bool {
		_, err := os.Stat(filepath.Join(made.Path, "setup.started"))
		return err == nil
	}, "setup.started marker")

	// Register a saved session in the worktree and permanently close it:
	// closeSession must NOT cancel the worktree's setup_cmd.
	d.sessionMu.Lock()
	d.saved["s-close"] = savedSession{
		Info:    &protocol.SessionInfo{Id: "s-close", Project: made.Path, Worktree: wtProto, State: protocol.StateStopped},
		Request: &protocol.OpenSession{Agent: "shell", Project: made.Path, Worktree: wtProto},
	}
	d.sessionMu.Unlock()
	if err := d.closeSession("s-close"); err != nil {
		t.Fatalf("closeSession: %v", err)
	}
	if st := d.worktreeHooks.status(made.Path).GetState(); st != protocol.WorktreeSetupRunning {
		t.Fatalf("closeSession canceled running setup_cmd: state=%q", st)
	}

	// RemoveWorktree MUST cancel and reap the running setup_cmd promptly.
	t0 := time.Now()
	if _, err := d.gitRunLocal(t.Context(), &protocol.GitRun{
		Root:     made.Path,
		Op:       protocol.GitOpRemoveWT,
		Worktree: wtProto,
		Force:    true,
	}); err != nil {
		t.Fatalf("removeWorktreeLocal: %v", err)
	}
	if elapsed := time.Since(t0); elapsed > 10*time.Second {
		t.Fatalf("RemoveWorktree took %v; did not cancel running setup_cmd promptly", elapsed)
	}
	if d.worktreeHooks.status(made.Path) != nil {
		t.Fatal("WorktreeSetupStatus should be forgotten after worktree removal")
	}
}

func TestSessionCloseCmdLastSessionOutOnly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell hook test")
	}
	cfgDir := t.TempDir()
	toml := `
session_close_cmd = "printf '%s' \"$MAKO_SESSION_ID\" > \"$MAKO_WORKTREE_REPO/session-close.marker\""
`
	repo, cfgBytes := initDaemonGitRepo(t, toml)
	made, err := gitops.AddWorktree(t.Context(), repo, gitops.NewWorktree{Branch: "close-hook"})
	if err != nil {
		t.Fatal(err)
	}
	wtProto := &protocol.Worktree{Repo: made.Repo, Path: made.Path, Branch: made.Branch, Base: made.Base}

	d := New(&config.Config{NodeID: "n1"}, nil)
	d.repoTrust = repotrust.Open(cfgDir)
	if _, err := d.repoTrust.Trust(repo, gitops.WorktreeConfigFile, repotrust.Hash(cfgBytes)); err != nil {
		t.Fatal(err)
	}
	if err := d.loadSessions(cfgDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.worktreeHooks.closeAndWait)

	// Two sessions share the worktree (second one only via Project inside wtPath, Worktree == nil).
	d.sessionMu.Lock()
	d.saved["s1"] = savedSession{
		Info:    &protocol.SessionInfo{Id: "s1", Project: made.Path, Worktree: wtProto, State: protocol.StateStopped},
		Request: &protocol.OpenSession{Agent: "shell", Project: made.Path, Worktree: wtProto},
	}
	d.saved["s2"] = savedSession{
		Info:    &protocol.SessionInfo{Id: "s2", Project: filepath.Join(made.Path, "sub"), State: protocol.StateStopped},
		Request: &protocol.OpenSession{Agent: "shell", Project: filepath.Join(made.Path, "sub")},
	}
	d.sessionMu.Unlock()

	// Closing s1 leaves s2 in the worktree -> session_close_cmd must NOT fire.
	if err := d.closeSession("s1"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	if _, err := os.Stat(filepath.Join(repo, "session-close.marker")); err == nil {
		t.Fatal("session_close_cmd fired while another session still occupied the worktree")
	}

	// Re-add s1 with Worktree set and close s2 first, then s1 (last-session-out).
	d.sessionMu.Lock()
	d.saved["s1"] = savedSession{
		Info:    &protocol.SessionInfo{Id: "s1", Project: made.Path, Worktree: wtProto, State: protocol.StateStopped},
		Request: &protocol.OpenSession{Agent: "shell", Project: made.Path, Worktree: wtProto},
	}
	d.sessionMu.Unlock()
	if err := d.closeSession("s2"); err != nil {
		t.Fatal(err)
	}
	if err := d.closeSession("s1"); err != nil {
		t.Fatal(err)
	}
	waitForCond(t, 5*time.Second, func() bool {
		got, err := os.ReadFile(filepath.Join(repo, "session-close.marker"))
		return err == nil && string(got) == "s1"
	}, "session_close_cmd marker on last-session-out")
}

func TestPromoteSessionToWorktreeUnitAndEndToEnd(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test")
	}

	t.Run("stripFlagWithValue_codex_and_pi", func(t *testing.T) {
		got := stripFlagWithValue([]string{"-C", "/old/main", "--model", "o3", "--cd=/other", "--", "-C", "keep"}, "-C", "--cd")
		want := []string{"--model", "o3", "--", "-C", "keep"}
		if strings.Join(got, "|") != strings.Join(want, "|") {
			t.Fatalf("strip codex flags = %v, want %v", got, want)
		}
		gotPi := stripFlagWithValue([]string{"--cwd", "/old/main", "--cwd=/x", "--model", "sonnet"}, "--cwd", "-C")
		wantPi := []string{"--model", "sonnet"}
		if strings.Join(gotPi, "|") != strings.Join(wantPi, "|") {
			t.Fatalf("strip pi flags = %v, want %v", gotPi, wantPi)
		}
	})

	t.Run("classifyPromotionContinuity", func(t *testing.T) {
		if got := classifyPromotionContinuity("shell", &agentspec.Launch{Command: []string{"/bin/sh"}}, ""); got != protocol.PromoteModeFresh {
			t.Fatalf("shell = %q, want fresh", got)
		}
		if got := classifyPromotionContinuity("claude", &agentspec.Launch{Command: []string{"claude"}}, "c1"); got != protocol.PromoteModeHandoff {
			t.Fatalf("claude = %q, want handoff", got)
		}
		if got := classifyPromotionContinuity("pi", &agentspec.Launch{Command: []string{"pi"}}, "p1"); got != protocol.PromoteModeHandoff {
			t.Fatalf("pi = %q, want handoff", got)
		}
		if got := classifyPromotionContinuity("opencode", &agentspec.Launch{Command: []string{"opencode"}}, "o1"); got != protocol.PromoteModeHandoff {
			t.Fatalf("opencode = %q, want handoff", got)
		}
		if got := classifyPromotionContinuity("codex", &agentspec.Launch{Command: []string{"codex"}}, "t1"); got != protocol.PromoteModeNative {
			t.Fatalf("codex = %q, want native", got)
		}
		if got := classifyPromotionContinuity("agy", &agentspec.Launch{Command: []string{"agy"}}, "a1"); got != protocol.PromoteModeNative {
			t.Fatalf("agy = %q, want native", got)
		}
		if got := classifyPromotionContinuity("codex", &agentspec.Launch{Protocol: agentspec.ProtocolACP}, "t1"); got != protocol.PromoteModeHandoff {
			t.Fatalf("acp = %q, want handoff", got)
		}
	})

	t.Run("refuses_sandboxed_and_converts_stopped_claude_eagerly", func(t *testing.T) {
		cfgDir := t.TempDir()
		repo, _ := initDaemonGitRepo(t, `copy_paths = [".env"]`+"\n")
		if err := os.WriteFile(filepath.Join(repo, ".env"), []byte("KEEP=1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, "app.txt"), []byte("dirty\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		d := New(&config.Config{NodeID: "n1"}, nil)
		d.repoTrust = repotrust.Open(cfgDir)
		if err := d.loadSessions(cfgDir); err != nil {
			t.Fatal(err)
		}

		// 1. Sandboxed session MUST be refused with CodeUnsupported.
		d.sessionMu.Lock()
		d.saved["s-box"] = savedSession{
			Info:    &protocol.SessionInfo{Id: "s-box", Agent: "claude", Project: repo, State: protocol.StateStopped},
			Request: &protocol.OpenSession{Agent: "claude", Project: repo},
			Sandbox: agentspec.SandboxWorkspace,
		}
		// 2. Stopped cwd-keyed session (claude) with existing conversation ID.
		d.saved["s-claude"] = savedSession{
			Info:    &protocol.SessionInfo{Id: "s-claude", Agent: "claude", Project: repo, ConversationId: "conv-old-1", State: protocol.StateStopped},
			Request: &protocol.OpenSession{Agent: "claude", Project: repo},
		}
		// 3. Child session remaining in main triggers warning.
		d.saved["s-child"] = savedSession{
			Info:     &protocol.SessionInfo{Id: "s-child", Agent: "shell", Project: repo, State: protocol.StateStopped},
			Request:  &protocol.OpenSession{Agent: "shell", Project: repo},
			ParentID: "s-claude",
		}
		d.sessionMu.Unlock()

		_, err := d.promoteSessionToWorktree(t.Context(), &protocol.PromoteToWorktree{SessionId: "s-box"})
		if !protocol.HasCode(err, protocol.CodeUnsupported) {
			t.Fatalf("sandboxed promotion err = %v, want CodeUnsupported", err)
		}

		res, err := d.promoteSessionToWorktree(t.Context(), &protocol.PromoteToWorktree{
			SessionId: "s-claude",
			Branch:    "feat/claude-stopped",
		})
		if err != nil {
			t.Fatalf("promote stopped claude: %v", err)
		}
		if res.GetMode() != protocol.PromoteModeStopped {
			t.Fatalf("mode = %q, want stopped", res.GetMode())
		}
		if res.GetSession().GetId() != "s-claude" {
			t.Fatalf("session ID changed: %q", res.GetSession().GetId())
		}
		if res.GetSession().GetWorktree().GetBranch() != "feat/claude-stopped" {
			t.Fatalf("worktree = %+v", res.GetSession().GetWorktree())
		}
		if !strings.Contains(strings.Join(res.GetWarnings(), " "), "child sessions remain") {
			t.Fatalf("expected child session warning, got %v", res.GetWarnings())
		}

		saved, ok := d.savedSession("s-claude")
		if !ok {
			t.Fatal("s-claude missing from saved")
		}
		if saved.Info.GetConversationId() != "" {
			t.Fatalf("stopped cwd-keyed session should have ConversationId cleared eagerly, got %q", saved.Info.GetConversationId())
		}
		if len(saved.Segments) != 1 || saved.Segments[0].ConversationID != "conv-old-1" || saved.Segments[0].Project != repo {
			t.Fatalf("archived segment = %+v", saved.Segments)
		}
		if !strings.Contains(saved.PendingHandoff, "Mako worktree promotion") {
			t.Fatalf("expected universal promotion notice in PendingHandoff, got %q", saved.PendingHandoff)
		}
		if saved.PendingPromotion != nil {
			t.Fatalf("PendingPromotion not cleared: %+v", saved.PendingPromotion)
		}
		// Main checkout was cleaned, .env bootstrap source preserved, worktree has dirty app.txt.
		if got, _ := os.ReadFile(filepath.Join(repo, "app.txt")); string(got) != "v1\n" {
			t.Fatalf("main app.txt = %q, want v1", got)
		}
		if got, _ := os.ReadFile(filepath.Join(repo, ".env")); string(got) != "KEEP=1\n" {
			t.Fatalf("main .env = %q, want KEEP=1", got)
		}
		if got, _ := os.ReadFile(filepath.Join(saved.Info.GetWorktree().GetPath(), "app.txt")); string(got) != "dirty\n" {
			t.Fatalf("worktree app.txt = %q, want dirty", got)
		}
	})

	t.Run("rpc_live_shell_promotion_and_concurrent_session_keeps_main", func(t *testing.T) {
		cfgDir := t.TempDir()
		repo, _ := initDaemonGitRepo(t, "")
		if err := os.WriteFile(filepath.Join(repo, "app.txt"), []byte("live-edit\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		cfg := config.Default()
		cfg.NodeID = "node-promote"
		cfg.P2P.Disabled = true
		d := New(cfg, nil)
		d.dir = cfgDir
		runCtx, cancel := context.WithCancel(t.Context())
		errCh := make(chan error, 1)
		go func() { errCh <- d.Run(runCtx) }()
		<-d.Ready()
		t.Cleanup(func() {
			cancel()
			<-errCh
		})

		c, err := client.Dial(t.Context(), d.Socket())
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()

		s1, err := c.Open(t.Context(), &protocol.OpenSession{Agent: "shell", Project: repo, Cols: 80, Rows: 24})
		if err != nil {
			t.Fatalf("open s1: %v", err)
		}
		// Open a second live session in main to trigger automatic keep_main_changes.
		s2, err := c.Open(t.Context(), &protocol.OpenSession{Agent: "shell", Project: repo, Cols: 80, Rows: 24})
		if err != nil {
			t.Fatalf("open s2: %v", err)
		}
		t.Cleanup(func() {
			_ = c.Kill(context.Background(), &protocol.CloseSession{SessionId: s1.GetId()})
			_ = c.Kill(context.Background(), &protocol.CloseSession{SessionId: s2.GetId()})
		})

		res, err := c.PromoteToWorktree(t.Context(), &protocol.PromoteToWorktree{
			SessionId: s1.GetId(),
			Branch:    "feat/live-shell",
		})
		if err != nil {
			t.Fatalf("PromoteToWorktree RPC: %v", err)
		}
		if res.GetSession().GetId() != s1.GetId() {
			t.Fatalf("session ID changed: %q != %q", res.GetSession().GetId(), s1.GetId())
		}
		if res.GetMode() != protocol.PromoteModeFresh {
			t.Fatalf("mode = %q, want fresh", res.GetMode())
		}
		if !strings.Contains(strings.Join(res.GetWarnings(), " "), "Another live session") {
			t.Fatalf("expected concurrent-session warning, got %v", res.GetWarnings())
		}
		// Both worktree and main should have live-edit because another live session shared main.
		if got, _ := os.ReadFile(filepath.Join(repo, "app.txt")); string(got) != "live-edit\n" {
			t.Fatalf("main app.txt was cleared despite concurrent live session: %q", got)
		}
		if got, _ := os.ReadFile(filepath.Join(res.GetSession().GetWorktree().GetPath(), "app.txt")); string(got) != "live-edit\n" {
			t.Fatalf("worktree app.txt = %q, want live-edit", got)
		}
	})
}
