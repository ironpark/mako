package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/sys/repotrust"
	"github.com/ironpark/mako/internal/sys/sandbox"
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

// plainShell makes the shell sessions t opens run /bin/sh with no startup
// file. The user's own shell runs the commands of its startup files in the
// foreground and is idle between two of them: seen idle once, it is refused
// a moment later as running a foreground command.
func plainShell(t *testing.T) {
	t.Helper()
	t.Setenv("SHELL", "/bin/sh")
	t.Setenv("ENV", "")
}

// idleShell returns d's live shell session id once it is at its prompt: one
// that is not is refused promotion as running a foreground command.
func idleShell(t *testing.T, d *Daemon, id string) *session.Session {
	t.Helper()
	s, ok := d.sessions.get(id)
	if !ok {
		t.Fatalf("session %s is not live", id)
	}
	waitForCond(t, 5*time.Second, func() bool { return s.Info().GetIdle() }, "shell idle at its prompt")
	return s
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
	d1.auxMu.Lock()
	err = d1.noteSandboxedWorktreeLocked(made.Path)
	d1.auxMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}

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
setup_cmd = "echo SECRET_SENTINEL_999; echo final-boom; exit 1"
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
	if strings.Contains(st.GetError(), "\n") {
		t.Fatalf("expected single-line error, got %q", st.GetError())
	}
	if strings.Contains(st.GetError(), "SECRET_SENTINEL_999") || strings.Contains(st.GetError(), "final-boom") {
		t.Fatalf("raw hook output leaked into WorktreeSetupStatus.Error: %q", st.GetError())
	}
	if !strings.Contains(st.GetError(), "exited with status 1") {
		t.Fatalf("expected fixed exit code class in WorktreeSetupStatus.Error, got %q", st.GetError())
	}

	// Verify withHead attaches WorktreeSetupStatus to both explicit-worktree
	// sessions AND project-only sessions opened inside the worktree.
	info := d.withHead(&protocol.SessionInfo{
		Id:       "s1",
		Project:  made.Path,
		Worktree: &protocol.Worktree{Repo: made.Repo, Path: made.Path, Branch: made.Branch},
	})
	if info.GetWorktreeSetup().GetState() != protocol.WorktreeSetupFailed {
		t.Fatalf("withHead WorktreeSetup = %+v, want failed", info.GetWorktreeSetup())
	}
	projOnlyInfo := d.withHead(&protocol.SessionInfo{
		Id:      "s2",
		Project: filepath.Join(made.Path, "sub"),
	})
	if projOnlyInfo.GetWorktreeSetup().GetState() != protocol.WorktreeSetupFailed {
		t.Fatalf("project-only withHead WorktreeSetup = %+v, want failed", projOnlyInfo.GetWorktreeSetup())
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
	seedTestRecord(t, d, sessionstore.Record{
		ID: "s-close",
		Def: sessionstore.Definition{
			Agent:   "shell",
			Request: &protocol.OpenSession{Agent: "shell", Project: made.Path, Worktree: wtProto},
		},
		Place: sessionstore.Place{Project: made.Path, Worktree: wtProto},
	})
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
	seedTestRecord(t, d, sessionstore.Record{
		ID: "s1",
		Def: sessionstore.Definition{
			Agent:   "shell",
			Request: &protocol.OpenSession{Agent: "shell", Project: made.Path, Worktree: wtProto},
		},
		Place: sessionstore.Place{Project: made.Path, Worktree: wtProto},
	})
	seedTestRecord(t, d, sessionstore.Record{
		ID: "s2",
		Def: sessionstore.Definition{
			Agent:   "shell",
			Request: &protocol.OpenSession{Agent: "shell", Project: filepath.Join(made.Path, "sub")},
		},
		Place: sessionstore.Place{Project: filepath.Join(made.Path, "sub")},
	})

	// Closing s1 (explicit worktree owner) leaves s2 (project-only sibling)
	// in the worktree -> session_close_cmd must NOT fire yet.
	if err := d.closeSession("s1"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	if _, err := os.Stat(filepath.Join(repo, "session-close.marker")); err == nil {
		t.Fatal("session_close_cmd fired while another session still occupied the worktree")
	}

	// Now closing s2 (the final project-only occupant, with Worktree == nil!)
	// MUST resolve the registered linked worktree and fire session_close_cmd
	// once with MAKO_SESSION_ID=s2.
	if err := d.closeSession("s2"); err != nil {
		t.Fatal(err)
	}
	waitForCond(t, 5*time.Second, func() bool {
		got, err := os.ReadFile(filepath.Join(repo, "session-close.marker"))
		return err == nil && string(got) == "s2"
	}, "session_close_cmd marker on final project-only occupant")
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
		if got := classifyPromotionContinuity("shell", &agentspec.Launch{Command: []string{"/bin/sh"}}, false, ""); got != protocol.PromoteModeFresh {
			t.Fatalf("shell = %q, want fresh", got)
		}
		if got := classifyPromotionContinuity("claude", &agentspec.Launch{Command: []string{"claude"}}, false, "c1"); got != protocol.PromoteModeHandoff {
			t.Fatalf("claude = %q, want handoff", got)
		}
		if got := classifyPromotionContinuity("pi", &agentspec.Launch{Command: []string{"pi"}}, false, "p1"); got != protocol.PromoteModeHandoff {
			t.Fatalf("pi = %q, want handoff", got)
		}
		if got := classifyPromotionContinuity("opencode", &agentspec.Launch{Command: []string{"opencode"}}, false, "o1"); got != protocol.PromoteModeHandoff {
			t.Fatalf("opencode = %q, want handoff", got)
		}
		if got := classifyPromotionContinuity("codex", &agentspec.Launch{Command: []string{"codex"}}, false, "t1"); got != protocol.PromoteModeNative {
			t.Fatalf("codex = %q, want native", got)
		}
		if got := classifyPromotionContinuity("agy", &agentspec.Launch{Command: []string{"agy"}}, false, "a1"); got != protocol.PromoteModeNative {
			t.Fatalf("agy = %q, want native", got)
		}
		if got := classifyPromotionContinuity("codex", &agentspec.Launch{Protocol: agentspec.ProtocolACP}, true, "t1"); got != protocol.PromoteModeHandoff {
			t.Fatalf("acp = %q, want handoff", got)
		}
	})

	t.Run("refuses_sandboxed_and_converts_stopped_claude_eagerly_without_local_binary", func(t *testing.T) {
		cfgDir := t.TempDir()
		repo, _ := initDaemonGitRepo(t, `copy_paths = [".env"]`+"\n")
		if err := os.WriteFile(filepath.Join(repo, ".env"), []byte("KEEP=1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(repo, "app.txt"), []byte("dirty\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		// Point claude at a non-existent binary to prove stopped-only promotion
		// does NOT require the agent binary to be installed on PATH!
		cfg := config.Default()
		cfg.NodeID = "n1"
		cfg.Agents = map[string]agentspec.Agent{
			"claude": {Command: []string{filepath.Join(t.TempDir(), "missing-claude")}},
		}
		d := New(cfg, nil)
		d.repoTrust = repotrust.Open(cfgDir)
		if err := d.loadSessions(cfgDir); err != nil {
			t.Fatal(err)
		}

		// 1. Sandboxed session MUST be refused with CodeUnsupported.
		seedTestRecord(t, d, sessionstore.Record{
			ID: "s-box",
			Def: sessionstore.Definition{
				Agent:   "claude",
				Request: &protocol.OpenSession{Agent: "claude", Project: repo},
				Sandbox: agentspec.SandboxWorkspace,
			},
			Place: sessionstore.Place{Project: repo},
		})
		// 2. Stopped cwd-keyed session (claude) with existing conversation ID.
		seedTestRecord(t, d, sessionstore.Record{
			ID: "s-claude",
			Def: sessionstore.Definition{
				Agent:   "claude",
				Request: &protocol.OpenSession{Agent: "claude", Project: repo},
			},
			Place: sessionstore.Place{Project: repo},
			Conv:  sessionstore.Conversation{ConversationID: "conv-old-1"},
		})
		// 3. Child session remaining in main triggers warning.
		seedTestRecord(t, d, sessionstore.Record{
			ID: "s-child",
			Def: sessionstore.Definition{
				Agent:    "shell",
				Request:  &protocol.OpenSession{Agent: "shell", Project: repo},
				ParentID: "s-claude",
			},
			Place: sessionstore.Place{Project: repo},
		})

		_, err := d.promoteSessionToWorktree(t.Context(), &protocol.PromoteToWorktree{SessionId: "s-box"})
		if !protocol.HasCode(err, protocol.CodeUnsupported) {
			t.Fatalf("sandboxed promotion err = %v, want CodeUnsupported", err)
		}

		// Clear s-box so main is no longer sandbox-tainted for s-claude's promotion.
		deleteTestRecord(t, d, "s-box")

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

		saved, ok := d.savedRecord("s-claude")
		if !ok {
			t.Fatal("s-claude missing from saved")
		}
		if saved.Conv.ConversationID != "" {
			t.Fatalf("stopped cwd-keyed session should have ConversationId cleared eagerly, got %q", saved.Conv.ConversationID)
		}
		if !saved.Outbox.ForceFresh {
			t.Fatal("expected ForceFresh=true on stopped cwd-keyed promoted session")
		}
		if len(saved.Conv.Segments) != 1 || saved.Conv.Segments[0].ConversationID != "conv-old-1" || saved.Conv.Segments[0].Project != repo {
			t.Fatalf("archived segment = %+v", saved.Conv.Segments)
		}
		if !strings.Contains(saved.Outbox.PendingHandoff, "Mako worktree promotion") {
			t.Fatalf("expected universal promotion notice in PendingHandoff, got %q", saved.Outbox.PendingHandoff)
		}
		if entries := d.promotions.List(); len(entries) != 0 {
			t.Fatalf("promotion ledger not cleared after completion: %+v", entries)
		}
		// Main checkout was cleaned, .env bootstrap source preserved, worktree has dirty app.txt.
		if got, _ := os.ReadFile(filepath.Join(repo, "app.txt")); string(got) != "v1\n" {
			t.Fatalf("main app.txt = %q, want v1", got)
		}
		if got, _ := os.ReadFile(filepath.Join(repo, ".env")); string(got) != "KEEP=1\n" {
			t.Fatalf("main .env = %q, want KEEP=1", got)
		}
		if got, _ := os.ReadFile(filepath.Join(saved.Place.Worktree.GetPath(), "app.txt")); string(got) != "dirty\n" {
			t.Fatalf("worktree app.txt = %q, want dirty", got)
		}
	})

	t.Run("rpc_live_shell_promotion_and_concurrent_session_keeps_main", func(t *testing.T) {
		plainShell(t)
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

		idleShell(t, d, s1.GetId())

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

func writeFakeAgentScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// Regression test for #1 (P0): resuming a stopped MCP-capable PTY session with
// PendingHandoff while plugin.Manager is active MUST NOT deadlock on sessionMu
// (deliverSessionNotice -> projectAgents.messages.note -> pluginMessage ->
// listSessions -> sessionMu) and concurrent ListSessions RPCs must complete.
func TestStoppedMCPResumeWithPendingHandoffNoSessionMuDeadlock(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fake agent test")
	}
	cfgDir := t.TempDir()
	binDir := t.TempDir()
	argsFile := filepath.Join(t.TempDir(), "args.txt")
	fakeClaude := writeFakeAgentScript(t, binDir, "claude",
		`for a in "$@"; do case "$a" in --help|-h|--version|-v) echo "--mcp-config --session-id --resume --add-dir --settings"; exit 0;; esac; done
printf '%s\n' "$@" > '`+argsFile+`'; trap 'exit 0' TERM INT; while true; do sleep 1; done`)
	repo, _ := initDaemonGitRepo(t, "")

	cfg := config.Default()
	cfg.NodeID = "node-p0-deadlock"
	cfg.P2P.Disabled = true
	cfg.Agents = map[string]agentspec.Agent{
		"claude": {Command: []string{fakeClaude}},
	}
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

	// Sanity check that pluginMessage callback is wired on the real daemon.
	if d.projectAgents.messages.added == nil {
		t.Fatal("expected d.projectAgents.messages.added (pluginMessage) to be wired")
	}

	// Seed a stopped claude session with PendingHandoff and ForceFresh.
	seedTestRecord(t, d, sessionstore.Record{
		ID: "s-mcp-resume",
		Def: sessionstore.Definition{
			Agent: "claude",
			Request: &protocol.OpenSession{
				Agent:   "claude",
				Project: repo,
				Cols:    80,
				Rows:    24,
			},
		},
		Place: sessionstore.Place{Project: repo},
		Outbox: sessionstore.Outbox{
			PendingHandoff: "Mako worktree promotion notice for resumed MCP agent.",
			ForceFresh:     true,
		},
	})

	c, err := client.Dial(t.Context(), d.Socket())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// Run resumeSession and concurrent ListSessions with a tight deadline to
	// prove zero store lock deadlock.
	ctx, callCancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer callCancel()

	var wg sync.WaitGroup
	listErrCh := make(chan error, 1)
	wg.Go(func() {
		for range 5 {
			if _, err := c.Sessions(ctx); err != nil {
				listErrCh <- err
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		listErrCh <- nil
	})

	resumed, err := d.resumeSession(ctx, "s-mcp-resume")
	if err != nil {
		t.Fatalf("resumeSession: %v", err)
	}
	t.Cleanup(func() { _ = d.closeSession(resumed.ID()) })
	wg.Wait()
	if err := <-listErrCh; err != nil {
		t.Fatalf("concurrent ListSessions during resume failed/deadlocked: %v", err)
	}

	// PendingHandoff must have been queued into the agent's MCP inbox and cleared.
	inbox, _ := d.projectAgents.messages.pending("s-mcp-resume")
	if len(inbox) == 0 || !strings.Contains(inbox[0].Text, "Mako worktree promotion") {
		t.Fatalf("expected promotion notice in MCP inbox, got %+v", inbox)
	}
	saved, ok := d.savedRecord("s-mcp-resume")
	if !ok || saved.Outbox.PendingHandoff != "" {
		t.Fatalf("PendingHandoff was not cleared after delivery: %q", saved.Outbox.PendingHandoff)
	}
	if saved.Outbox.ForceFresh {
		t.Fatal("ForceFresh should be cleared after successful fresh start")
	}
}

// Regression test for #2 (P0): sandboxed PTY & ACP launches must NEVER run or
// schedule unconfined setup_cmd, and attaching a sandboxed session to an
// existing worktree must cancel & drain any queued/running unconfined hook.
func TestSandboxedLaunchesNeverRunUnconfinedSetupAndCancelExistingHook(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell hook test")
	}
	if err := sandbox.Supported(); err != nil {
		t.Skip(err)
	}
	cfgDir := t.TempDir()
	binDir := t.TempDir()
	fakeBin := writeFakeAgentScript(t, binDir, "fake-agent",
		`case "$1" in --help|-h|--version|-v) echo "--mcp-config"; exit 0;; esac
trap 'exit 0' TERM INT; sleep 10`)
	fakeACP := writeFakeAgentScript(t, binDir, "fake-acp", `exit 1`)
	setupMarker := filepath.Join(t.TempDir(), "unconfined-setup.ran")
	toml := `
setup_async = true
setup_cmd = "touch '` + setupMarker + `'"
`
	repo, cfgBytes := initDaemonGitRepo(t, toml)

	cfg := config.Default()
	cfg.NodeID = "n1"
	cfg.Agents = map[string]agentspec.Agent{
		"claude": {Command: []string{fakeBin}, Sandbox: agentspec.SandboxWorkspace},
		"acpbox": {Command: []string{fakeACP}, Protocol: agentspec.ProtocolACP, Sandbox: agentspec.SandboxWorkspace},
	}
	d := New(cfg, nil)
	d.dir = cfgDir
	d.repoTrust = repotrust.Open(cfgDir)
	if _, err := d.repoTrust.Trust(repo, gitops.WorktreeConfigFile, repotrust.Hash(cfgBytes)); err != nil {
		t.Fatal(err)
	}
	if err := d.loadSessions(cfgDir); err != nil {
		t.Fatal(err)
	}
	d.loadSandboxedWorktrees(cfgDir)
	d.worktreeHooks.load(cfgDir)
	t.Cleanup(d.worktreeHooks.closeAndWait)

	// 1. Sandboxed PTY launch into a new worktree must NOT run/schedule setup_cmd.
	sPty, err := d.startSessionWithParent(t.Context(), "s-box-pty", &protocol.OpenSession{
		Agent:    "claude",
		Project:  repo,
		Worktree: &protocol.Worktree{Branch: "box-pty"},
		Cols:     80,
		Rows:     24,
	}, "", "")
	if err == nil && sPty != nil {
		t.Cleanup(func() { _ = d.closeSession(sPty.ID()) })
	}
	time.Sleep(150 * time.Millisecond)
	if _, statErr := os.Stat(setupMarker); statErr == nil {
		t.Fatal("unconfined setup_cmd ran for sandboxed PTY launch!")
	}

	// 2. Sandboxed ACP launch into a new worktree must NOT run/schedule setup_cmd.
	acpCtx, acpCancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer acpCancel()
	sACP, err := d.startSessionWithParent(acpCtx, "s-box-acp", &protocol.OpenSession{
		Agent:    "acpbox",
		Project:  repo,
		Worktree: &protocol.Worktree{Branch: "box-acp"},
		Cols:     80,
		Rows:     24,
	}, "", "")
	if err == nil && sACP != nil {
		t.Cleanup(func() { _ = d.closeSession(sACP.ID()) })
	}
	time.Sleep(150 * time.Millisecond)
	if _, statErr := os.Stat(setupMarker); statErr == nil {
		t.Fatal("unconfined setup_cmd ran for sandboxed ACP launch!")
	}

	// 3. Existing running unconfined setup_cmd on a worktree must be canceled
	// and drained when a sandboxed session later attaches to that worktree.
	longRepo, longCfg := initDaemonGitRepo(t, `
setup_async = true
setup_cmd = "touch \"$MAKO_WORKTREE_PATH/hook.started\"; sleep 30"
`)
	if _, err := d.repoTrust.Trust(longRepo, gitops.WorktreeConfigFile, repotrust.Hash(longCfg)); err != nil {
		t.Fatal(err)
	}
	made, err := gitops.AddWorktree(t.Context(), longRepo, gitops.NewWorktree{
		Branch:  "existing-wt",
		Trusted: d.repoTrust.Trusted,
	})
	if err != nil {
		t.Fatal(err)
	}
	d.worktreeHooks.startSetup(d, *made.PendingSetup)
	waitForCond(t, 5*time.Second, func() bool {
		_, err := os.Stat(filepath.Join(made.Path, "hook.started"))
		return err == nil
	}, "existing unconfined hook started")

	wtProto := &protocol.Worktree{Repo: made.Repo, Path: made.Path, Branch: made.Branch, Base: made.Base}
	sAttach, err := d.startSessionWithParent(t.Context(), "s-box-attach", &protocol.OpenSession{
		Agent:    "claude",
		Project:  made.Path,
		Worktree: wtProto,
		Cols:     80,
		Rows:     24,
	}, "", "")
	if err == nil && sAttach != nil {
		t.Cleanup(func() { _ = d.closeSession(sAttach.ID()) })
	}
	if !d.worktreeSandboxed(made.Path) {
		t.Fatal("existing worktree should be marked sandboxed before launch")
	}
	if st := d.worktreeHooks.status(made.Path); st != nil && (st.GetState() == protocol.WorktreeSetupRunning || st.GetState() == protocol.WorktreeSetupQueued) {
		t.Fatalf("unconfined hook still active after sandboxed attachment: %+v", st)
	}
}

// Regression test for #5: destination worktree reservation blocks concurrent
// RemoveWorktree, and a setup_cmd that rewrites a promoted file causes copy-only
// fallback with warning and preserved recovery refs.
func TestPromotionReservesWorktreeAndDetectsSetupMutation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell hook test")
	}
	cfgDir := t.TempDir()
	toml := `
setup_cmd = "printf 'overwritten\n' > \"$MAKO_WORKTREE_PATH/app.txt\""
`
	repo, cfgBytes := initDaemonGitRepo(t, toml)
	if err := os.WriteFile(filepath.Join(repo, "app.txt"), []byte("user-edit\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	d := New(&config.Config{NodeID: "n1"}, nil)
	d.repoTrust = repotrust.Open(cfgDir)
	if _, err := d.repoTrust.Trust(repo, gitops.WorktreeConfigFile, repotrust.Hash(cfgBytes)); err != nil {
		t.Fatal(err)
	}
	if err := d.loadSessions(cfgDir); err != nil {
		t.Fatal(err)
	}

	// 1. Reservation blocks concurrent RemoveWorktree.
	made, err := gitops.AddWorktree(t.Context(), repo, gitops.NewWorktree{Branch: "reserved-wt"})
	if err != nil {
		t.Fatal(err)
	}
	releasePromo := d.worktreeHooks.reservePromotion(made.Path)
	_, remErr := d.gitRunLocal(t.Context(), &protocol.GitRun{
		Root:     made.Path,
		Op:       protocol.GitOpRemoveWT,
		Worktree: &protocol.Worktree{Repo: made.Repo, Path: made.Path, Branch: made.Branch},
		Force:    true,
	})
	releasePromo()
	if remErr == nil || !strings.Contains(remErr.Error(), "promoted") {
		t.Fatalf("expected RemoveWorktree rejection during promotion reservation, got %v", remErr)
	}

	// 2. setup_cmd mutating promoted file keeps main intact + warns + preserves refs.
	seedTestRecord(t, d, sessionstore.Record{
		ID: "s-mut",
		Def: sessionstore.Definition{
			Agent:   "shell",
			Request: &protocol.OpenSession{Agent: "shell", Project: repo},
		},
		Place: sessionstore.Place{Project: repo},
	})

	res, err := d.promoteSessionToWorktree(t.Context(), &protocol.PromoteToWorktree{
		SessionId: "s-mut",
		Branch:    "feat/setup-mut",
	})
	if err != nil {
		t.Fatalf("promoteSessionToWorktree: %v", err)
	}
	if !strings.Contains(strings.Join(res.GetWarnings(), " "), "destination files changed during setup") {
		t.Fatalf("expected setup mutation warning, got %v", res.GetWarnings())
	}
	if got, _ := os.ReadFile(filepath.Join(repo, "app.txt")); string(got) != "user-edit\n" {
		t.Fatalf("main app.txt was cleared despite setup mutation: %q", got)
	}
}

// Non-destructive crash recovery reconciliation (Invariant I5): unapplied
// intended/made promotions are NEVER deleted; their snapshot refs are cleaned
// and they transition to PromoOrphaned so users can adopt, keep, or retire.
// Applied promotions clear only internal snapshot refs and their ledger entry.
func TestPendingPromotionCrashRecoverySweep(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX git test")
	}
	cfgDir := t.TempDir()
	repo, _ := initDaemonGitRepo(t, "")
	if err := os.WriteFile(filepath.Join(repo, "app.txt"), []byte("dirty\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	prep1, err := gitops.PreparePromotion(t.Context(), gitops.PromoteOptions{
		SessionID: "s-crash-prep",
		Project:   repo,
		Branch:    "feat/crash-prep",
	})
	if err != nil {
		t.Fatal(err)
	}
	prep2, err := gitops.PreparePromotion(t.Context(), gitops.PromoteOptions{
		SessionID: "s-crash-persisted",
		Project:   repo,
		Branch:    "feat/crash-persisted",
	})
	if err != nil {
		t.Fatal(err)
	}

	d := New(&config.Config{NodeID: "n1"}, nil)
	if err := d.loadSessions(cfgDir); err != nil {
		t.Fatal(err)
	}
	seedTestRecord(t, d, sessionstore.Record{
		ID: "s-crash-prep",
		Def: sessionstore.Definition{
			Agent:   "shell",
			Request: &protocol.OpenSession{Agent: "shell", Project: repo},
		},
		Place: sessionstore.Place{Project: repo},
	})
	seedTestRecord(t, d, sessionstore.Record{
		ID: "s-crash-persisted",
		Def: sessionstore.Definition{
			Agent:   "shell",
			Request: &protocol.OpenSession{Agent: "shell", Project: prep2.NewProject},
		},
		Place: sessionstore.Place{
			Project:        prep2.NewProject,
			Worktree:       &protocol.Worktree{Repo: prep2.Made.Repo, Path: prep2.Made.Path, Branch: prep2.Made.Branch},
			PromotionToken: prep2.Mark.Token,
		},
	})

	if err := d.promotions.Put(PromotionEntry{
		Token:          prep1.Mark.Token,
		SessionID:      "s-crash-prep",
		Repo:           prep1.Made.Repo,
		SourceProject:  repo,
		WorktreePath:   prep1.Made.Path,
		DestProject:    prep1.NewProject,
		Branch:         prep1.Made.Branch,
		BaseOID:        prep1.Mark.BaseOID,
		SnapshotPrefix: prep1.SnapshotPrefix,
		BootstrapFiles: prep1.BootstrapFiles,
		Phase:          PromoMade,
	}); err != nil {
		t.Fatal(err)
	}
	if err := d.promotions.Put(PromotionEntry{
		Token:          prep2.Mark.Token,
		SessionID:      "s-crash-persisted",
		Repo:           prep2.Made.Repo,
		SourceProject:  repo,
		WorktreePath:   prep2.Made.Path,
		DestProject:    prep2.NewProject,
		Branch:         prep2.Made.Branch,
		BaseOID:        prep2.Mark.BaseOID,
		SnapshotPrefix: prep2.SnapshotPrefix,
		BootstrapFiles: prep2.BootstrapFiles,
		Phase:          PromoMoved,
	}); err != nil {
		t.Fatal(err)
	}

	var destructive []string
	recCtx := gitops.WithGitCommandObserver(t.Context(), func(_ string, args []string) {
		if gitops.IsDestructiveGitCommand(args) {
			destructive = append(destructive, strings.Join(args, " "))
		}
	})
	d.reconcilePromotions(recCtx)

	if len(destructive) > 0 {
		t.Fatalf("reconcilePromotions invoked destructive git commands: %v", destructive)
	}

	// Unapplied worktree MUST remain intact on disk and transition to PromoOrphaned.
	if _, err := os.Stat(prep1.Made.Path); err != nil {
		t.Fatalf("unapplied worktree %s was unexpectedly removed: err=%v", prep1.Made.Path, err)
	}
	e1, ok := d.promotions.Get(prep1.Mark.Token)
	if !ok || e1.Phase != PromoOrphaned {
		t.Fatalf("s-crash-prep ledger entry = %+v (ok=%v), want PromoOrphaned", e1, ok)
	}

	// Applied worktree must remain on disk while snapshot refs and ledger entry are cleared.
	if _, err := os.Stat(prep2.Made.Path); err != nil {
		t.Fatalf("applied worktree %s was unexpectedly removed: %v", prep2.Made.Path, err)
	}
	if e2, ok := d.promotions.Get(prep2.Mark.Token); ok {
		t.Fatalf("s-crash-persisted ledger entry not cleared: %+v", e2)
	}
}

// Regression test for #7: attach, resume, close, and sleep serialize with an
// in-flight promotion via sessionstore.Lease.
func TestPromotionSerializesConcurrentAttachResumeClose(t *testing.T) {
	d := New(&config.Config{NodeID: "n1"}, nil)
	lease, ok, err := d.storeSessions().TryAcquireLease("s-busy-guard", sessionstore.LeasePromote)
	if err != nil || !ok {
		t.Fatalf("failed to acquire promote lease: ok=%v err=%v", ok, err)
	}
	release := lease.Release
	defer release()

	shortCtx, cancel := context.WithTimeout(t.Context(), 80*time.Millisecond)
	defer cancel()
	if _, err := d.resumeSession(shortCtx, "s-busy-guard"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("resumeSession while guard held = %v, want DeadlineExceeded", err)
	}

	// sleepSession and closeSession block until release() is called.
	sleepDone := make(chan error, 1)
	go func() {
		_, err := d.sleepSession("s-busy-guard")
		sleepDone <- err
	}()
	closeDone := make(chan error, 1)
	go func() { closeDone <- d.closeSession("s-busy-guard") }()
	select {
	case err := <-sleepDone:
		t.Fatalf("sleepSession returned early while switchGuard held: %v", err)
	case err := <-closeDone:
		t.Fatalf("closeSession returned early while switchGuard held: %v", err)
	case <-time.After(80 * time.Millisecond):
	}
	release()
	for name, ch := range map[string]chan error{"sleepSession": sleepDone, "closeSession": closeDone} {
		select {
		case <-ch:
		case <-time.After(2 * time.Second):
			t.Fatalf("%s did not unblock after switchGuard release", name)
		}
	}
}

// Regression test for #8: live plain shell running a foreground command is
// refused as busy, and a second live session arriving in main during setup
// forces copy-only fallback.
func TestPromotionRefusesBusyShellAndRechecksMainOccupancy(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test")
	}
	plainShell(t)
	cfgDir := t.TempDir()
	barrierDir := t.TempDir()
	enterFile := filepath.Join(barrierDir, "entered")
	releaseFile := filepath.Join(barrierDir, "release")
	toml := `
setup_cmd = "touch '` + enterFile + `'; while [ ! -f '` + releaseFile + `' ]; do sleep 0.02; done"
`
	repo, cfgBytes := initDaemonGitRepo(t, toml)
	if err := os.WriteFile(filepath.Join(repo, "app.txt"), []byte("keep-on-race\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.NodeID = "node-busy"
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
	if _, err := d.repoTrust.Trust(repo, gitops.WorktreeConfigFile, repotrust.Hash(cfgBytes)); err != nil {
		t.Fatal(err)
	}

	c, err := client.Dial(t.Context(), d.Socket())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	// 1. Plain shell running foreground `sleep 30` must be refused as busy.
	sBusy, err := c.Open(t.Context(), &protocol.OpenSession{Agent: "shell", Project: repo, Cols: 80, Rows: 24})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Kill(context.Background(), &protocol.CloseSession{SessionId: sBusy.GetId()}) })
	liveBusy := idleShell(t, d, sBusy.GetId())
	sleepFile := filepath.Join(barrierDir, "sleeping")
	_, _ = liveBusy.Write([]byte("sh -c 'touch \"" + sleepFile + "\"; exec sleep 30'\n"))
	waitForCond(t, 5*time.Second, func() bool {
		_, err := os.Stat(sleepFile)
		return err == nil && !liveBusy.Info().GetIdle()
	}, "shell foreground sleep becomes active")

	if _, err := c.PromoteToWorktree(t.Context(), &protocol.PromoteToWorktree{SessionId: sBusy.GetId()}); err == nil || !strings.Contains(err.Error(), "foreground command") {
		t.Fatalf("expected foreground command refusal, got %v", err)
	}
	_ = c.Kill(t.Context(), &protocol.CloseSession{SessionId: sBusy.GetId()})

	// 2. Start promotion of a stopped session; while setup_cmd is paused on the
	// barrier, open a new live shell in main; release barrier -> main must stay
	// intact with a copy-only warning!
	seedTestRecord(t, d, sessionstore.Record{
		ID: "s-recheck",
		Def: sessionstore.Definition{
			Agent:   "shell",
			Request: &protocol.OpenSession{Agent: "shell", Project: repo},
		},
		Place: sessionstore.Place{Project: repo},
	})

	type promoRes struct {
		res *protocol.PromoteToWorktreeResult
		err error
	}
	promoCh := make(chan promoRes, 1)
	go func() {
		res, err := d.promoteSessionToWorktree(t.Context(), &protocol.PromoteToWorktree{
			SessionId: "s-recheck",
			Branch:    "feat/recheck-occ",
		})
		promoCh <- promoRes{res, err}
	}()
	waitForCond(t, 5*time.Second, func() bool {
		_, err := os.Stat(enterFile)
		return err == nil
	}, "setup_cmd entered barrier")

	sLate, err := c.Open(t.Context(), &protocol.OpenSession{Agent: "shell", Project: repo, Cols: 80, Rows: 24})
	if err != nil {
		_ = os.WriteFile(releaseFile, []byte("go"), 0o600)
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Kill(context.Background(), &protocol.CloseSession{SessionId: sLate.GetId()}) })
	if err := os.WriteFile(releaseFile, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}
	got := <-promoCh
	if got.err != nil {
		t.Fatalf("promoteSessionToWorktree: %v", got.err)
	}
	if !strings.Contains(strings.Join(got.res.GetWarnings(), " "), "Another live session") {
		t.Fatalf("expected late-occupancy warning, got %v", got.res.GetWarnings())
	}
	if content, _ := os.ReadFile(filepath.Join(repo, "app.txt")); string(content) != "keep-on-race\n" {
		t.Fatalf("main app.txt cleared despite late live occupant: %q", content)
	}
}

// Regression test for #9: promoting a clean target session that shares a main
// checkout with an active OR already-closed sandboxed sibling session must be
// refused with CodeUnsupported before any git preflight.
func TestPromotionRefusesSandboxTaintedMain(t *testing.T) {
	cfgDir := t.TempDir()
	repo, _ := initDaemonGitRepo(t, "")

	d := New(&config.Config{NodeID: "n1"}, nil)
	if err := d.loadSessions(cfgDir); err != nil {
		t.Fatal(err)
	}
	d.loadSandboxedWorktrees(cfgDir)

	// Case 1: Active/saved sandboxed sibling in the same main checkout.
	seedTestRecord(t, d, sessionstore.Record{
		ID: "s-clean",
		Def: sessionstore.Definition{
			Agent:   "shell",
			Request: &protocol.OpenSession{Agent: "shell", Project: repo},
		},
		Place: sessionstore.Place{Project: repo},
	})
	seedTestRecord(t, d, sessionstore.Record{
		ID: "s-boxed-sibling",
		Def: sessionstore.Definition{
			Agent:   "claude",
			Request: &protocol.OpenSession{Agent: "claude", Project: repo},
			Sandbox: agentspec.SandboxWorkspace,
		},
		Place: sessionstore.Place{Project: repo},
	})

	if _, err := d.promoteSessionToWorktree(t.Context(), &protocol.PromoteToWorktree{SessionId: "s-clean"}); !protocol.HasCode(err, protocol.CodeUnsupported) {
		t.Fatalf("active sandboxed sibling err = %v, want CodeUnsupported", err)
	}

	// Case 2: Sibling closed (persisted into sandboxed-worktrees.json) -> STILL refused!
	if err := d.closeSession("s-boxed-sibling"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.promoteSessionToWorktree(t.Context(), &protocol.PromoteToWorktree{SessionId: "s-clean"}); !protocol.HasCode(err, protocol.CodeUnsupported) {
		t.Fatalf("closed sandboxed sibling err = %v, want CodeUnsupported", err)
	}
}

// Regression test for #10: corrupt sandboxed-worktrees.json fails closed,
// persistence I/O errors propagate, and project-only sandboxed sessions taint
// their checkout path.
func TestSandboxedWorktreesFailClosedAndProjectOnlyTaint(t *testing.T) {
	t.Run("corrupt_ledger_fails_closed", func(t *testing.T) {
		cfgDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(cfgDir, sandboxedWorktreesFile), []byte("{corrupt json"), 0o600); err != nil {
			t.Fatal(err)
		}
		d := New(&config.Config{NodeID: "n1"}, nil)
		d.loadSandboxedWorktrees(cfgDir)
		if !d.worktreeSandboxed("/any/worktree/path") {
			t.Fatal("corrupt sandboxed-worktrees.json must fail closed (return true for all paths)")
		}
	})

	t.Run("write_error_propagates", func(t *testing.T) {
		// Point dir at a regular file so MkdirAll / atomic write fails.
		blockingFile := filepath.Join(t.TempDir(), "not-a-dir")
		if err := os.WriteFile(blockingFile, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		d := New(&config.Config{NodeID: "n1"}, nil)
		d.sandboxedWorktreesPath = filepath.Join(blockingFile, sandboxedWorktreesFile)
		if err := d.persistSandboxedCheckout("", "/some/project"); err == nil {
			t.Fatal("expected persistence error when ledger path is unwritable")
		}
	})

	t.Run("project_only_taint_persisted_on_close", func(t *testing.T) {
		cfgDir := t.TempDir()
		proj := t.TempDir()
		d := New(&config.Config{NodeID: "n1"}, nil)
		if err := d.loadSessions(cfgDir); err != nil {
			t.Fatal(err)
		}
		d.loadSandboxedWorktrees(cfgDir)
		seedTestRecord(t, d, sessionstore.Record{
			ID: "s-proj-box",
			Def: sessionstore.Definition{
				Agent:   "claude",
				Request: &protocol.OpenSession{Agent: "claude", Project: proj},
				Sandbox: agentspec.SandboxWorkspace,
			},
			Place: sessionstore.Place{Project: proj},
		})
		if err := d.closeSession("s-proj-box"); err != nil {
			t.Fatal(err)
		}
		d2 := New(&config.Config{NodeID: "n1"}, nil)
		d2.loadSandboxedWorktrees(cfgDir)
		if !d2.worktreeSandboxed(proj) {
			t.Fatal("project-only sandbox taint was not persisted across close and restart")
		}
	})
}

// Regression test for #12: non-force dirty RemoveWorktree preflight rejects
// BEFORE canceling a healthy running async setup_cmd, and an active removal
// reservation blocks late hook enqueues.
func TestRemoveWorktreePreflightBeforeCancelAndRemovalReservation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell hook test")
	}
	cfgDir := t.TempDir()
	toml := `
setup_async = true
setup_cmd = "touch \"$MAKO_WORKTREE_PATH/setup.started\"; sleep 30"
`
	repo, cfgBytes := initDaemonGitRepo(t, toml)

	d := New(&config.Config{NodeID: "n1"}, nil)
	d.repoTrust = repotrust.Open(cfgDir)
	if _, err := d.repoTrust.Trust(repo, gitops.WorktreeConfigFile, repotrust.Hash(cfgBytes)); err != nil {
		t.Fatal(err)
	}
	d.worktreeHooks.load(cfgDir)
	t.Cleanup(d.worktreeHooks.closeAndWait)

	made, err := gitops.AddWorktree(t.Context(), repo, gitops.NewWorktree{Branch: "dirty-preflight", Trusted: d.repoTrust.Trusted})
	if err != nil {
		t.Fatal(err)
	}
	wtProto := &protocol.Worktree{Repo: made.Repo, Path: made.Path, Branch: made.Branch, Base: made.Base}
	d.worktreeHooks.startSetup(d, *made.PendingSetup)
	waitForCond(t, 5*time.Second, func() bool {
		_, err := os.Stat(filepath.Join(made.Path, "setup.started"))
		return err == nil
	}, "setup.started")

	// Dirty the worktree so non-force RemoveWorktree must fail preflight.
	if err := os.WriteFile(filepath.Join(made.Path, "app.txt"), []byte("uncommitted\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := d.gitRunLocal(t.Context(), &protocol.GitRun{
		Root:     made.Path,
		Op:       protocol.GitOpRemoveWT,
		Worktree: wtProto,
		Force:    false,
	}); err == nil {
		t.Fatal("expected non-force RemoveWorktree on dirty worktree to fail")
	}
	// Running setup_cmd MUST still be running (not canceled by failed preflight)!
	if st := d.worktreeHooks.status(made.Path).GetState(); st != protocol.WorktreeSetupRunning {
		t.Fatalf("failed non-force preflight canceled running setup_cmd: state=%q", st)
	}

	// Verify removal reservation blocks late setup enqueues until released.
	releaseRem, err := d.worktreeHooks.reserveRemoval(t.Context(), made.Path)
	if err != nil {
		t.Fatal(err)
	}
	d.worktreeHooks.startSetup(d, *made.PendingSetup)
	if st := d.worktreeHooks.status(made.Path); st != nil && (st.GetState() == protocol.WorktreeSetupQueued || st.GetState() == protocol.WorktreeSetupRunning) {
		t.Fatalf("late setup enqueue admitted during removal reservation: %+v", st)
	}
	releaseRem(false)
}

// Regression test for #14: close -> reopen -> close invalidates stale close
// jobs via occupancyGen, and session_close_cmd waits for a blocked SessionEnd
// hook lane before running.
func TestSessionCloseCmdOccupancyGenerationAndSessionEndOrdering(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell hook test")
	}
	cfgDir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "close-count.log")
	toml := `
session_close_cmd = "printf '%s\n' \"$MAKO_SESSION_ID\" >> '` + marker + `'"
`
	repo, cfgBytes := initDaemonGitRepo(t, toml)
	made, err := gitops.AddWorktree(t.Context(), repo, gitops.NewWorktree{Branch: "occ-gen"})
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

	// Block the SessionEnd hook lane for s1.
	laneUnblock := make(chan struct{})
	d.hookRuns.start("s1", func() {
		<-laneUnblock
	})

	// Schedule close hook for s1 with occGen captured before reopen.
	occGen := d.worktreeHooks.occupancyGen(made.Path)
	d.worktreeHooks.startSessionClose(d, wtProto, "s1", occGen, func(ctx context.Context) error {
		return d.hookRuns.waitSession(ctx, "s1")
	})

	// While s1's SessionEnd lane is still blocked, session_close_cmd must NOT run.
	time.Sleep(150 * time.Millisecond)
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("session_close_cmd ran before SessionEnd hook lane completed")
	}

	// Reopen a session in the worktree (bumping occupancyGen) BEFORE unblocking
	// SessionEnd: stale close job s1 must be invalidated and never run!
	d.worktreeHooks.noteOccupied(made.Path)
	close(laneUnblock)
	time.Sleep(200 * time.Millisecond)
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("stale session_close_cmd ran after worktree was reoccupied (occupancyGen bumped)")
	}

	// Now with matching occupancyGen and no blocker, session_close_cmd runs once.
	occGen2 := d.worktreeHooks.occupancyGen(made.Path)
	d.worktreeHooks.startSessionClose(d, wtProto, "s2", occGen2, nil)
	waitForCond(t, 5*time.Second, func() bool {
		got, err := os.ReadFile(marker)
		return err == nil && strings.TrimSpace(string(got)) == "s2"
	}, "valid session_close_cmd after occupancyGen match")
}

// Regression test for #16 and #17: Flags.Fresh strips stale resume/continue
// flags and positional prompts on handoff, and ambiguous legacy codex sessions
// fail preflight before stopping.
func TestPromotionNormalizesResolvedFlagsAndForceFresh(t *testing.T) {
	t.Run("flags_fresh_strips_resume_and_prompt", func(t *testing.T) {
		fl, ok := agentreg.As[agent.FreshLauncher]("claude")
		if !ok {
			t.Fatal("claude driver does not implement FreshLauncher")
		}
		got := fl.Fresh([]string{"claude", "--model", "opus", "--resume", "old-id", "--continue", "old prompt"})
		want := []string{"claude", "--model", "opus"}
		if strings.Join(got, "|") != strings.Join(want, "|") {
			t.Fatalf("claude Fresh = %v, want %v", got, want)
		}

		cfl, ok := agentreg.As[agent.FreshLauncher]("codex")
		if !ok {
			t.Fatal("codex driver does not implement FreshLauncher")
		}
		gotCx := cfl.Fresh([]string{"codex", "--model", "o3", "resume", "thread-9", "initial task"})
		wantCx := []string{"codex", "--model", "o3"}
		if strings.Join(gotCx, "|") != strings.Join(wantCx, "|") {
			t.Fatalf("codex Fresh = %v, want %v", gotCx, wantCx)
		}
	})

	t.Run("stripFlagWithValue_handles_profile_supplied_dir_flags", func(t *testing.T) {
		cmd := []string{"/usr/bin/codex", "-C", "/old/main", "--cd=/old/main2", "--full-auto"}
		stripped := append([]string{cmd[0]}, stripFlagWithValue(cmd[1:], "-C", "--cd", "--cwd")...)
		if strings.Join(stripped, "|") != "/usr/bin/codex|--full-auto" {
			t.Fatalf("stripped = %v", stripped)
		}
	})
}

// Regression test for #18: existing branch conflict is rejected BEFORE stopping
// a live session so the live session stays running uninterrupted.
func TestPromotionPreflightBranchConflictLeavesLiveSessionRunning(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test")
	}
	plainShell(t)
	cfgDir := t.TempDir()
	repo, _ := initDaemonGitRepo(t, "")

	cfg := config.Default()
	cfg.NodeID = "node-preflight"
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
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Kill(context.Background(), &protocol.CloseSession{SessionId: s1.GetId()}) })
	idleShell(t, d, s1.GetId())

	// Branch "main" already exists -> must fail preflight BEFORE stopping s1!
	if _, err := c.PromoteToWorktree(t.Context(), &protocol.PromoteToWorktree{
		SessionId: s1.GetId(),
		Branch:    "main",
	}); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("expected existing branch preflight error, got %v", err)
	}
	stillLive, ok := d.sessions.get(s1.GetId())
	if !ok || stillLive.Info().GetState() != protocol.StateRunning {
		t.Fatalf("live session was stopped despite preflight branch conflict: ok=%v", ok)
	}
}
