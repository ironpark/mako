package gui

import (
	"testing"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/gui/i18n"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestCanPromoteToWorktreeGating(t *testing.T) {
	cfg := config.Default()
	cfg.NodeID = "n1"
	cfg.Agents = map[string]agentspec.Agent{
		"claude": {Sandbox: agentspec.SandboxWorkspace},
		"codex":  {},
	}
	m := newModel(cfg, "")
	self := &protocol.Node{Id: "n1", Source: "self", Revision: protocol.RevisionWorktreeLifecycle}
	signal.Set(m.sessions.Conn, connState{OK: true, Self: self})
	signal.Set(m.sessions.Nodes, []*protocol.Node{
		self,
		{Id: "n-old", Revision: protocol.RevisionDaemonTools},
	})
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{
		{Id: "s-ok", NodeId: "n1", Agent: "codex", Project: "/repo", Repo: "/repo", State: protocol.StateRunning},
		{Id: "s-wt", NodeId: "n1", Agent: "codex", Project: "/repo.worktrees/b", Repo: "/repo", Worktree: &protocol.Worktree{Repo: "/repo", Path: "/repo.worktrees/b"}},
		{Id: "s-nogit", NodeId: "n1", Agent: "codex", Project: "/tmp"},
		{Id: "s-box", NodeId: "n1", Agent: "claude", Project: "/repo", Repo: "/repo"},
		{Id: "s-ssh", NodeId: "ssh:host1", Agent: "codex", Project: "/repo", Repo: "/repo"},
		{Id: "s-old", NodeId: "n-old", Agent: "codex", Project: "/repo", Repo: "/repo"},
		{Id: "s-linked-by-path", NodeId: "n1", Agent: "codex", Project: "/repo.worktrees/other", Repo: "/repo"},
	})

	if ok, reason := m.canPromoteToWorktree("s-ok"); !ok || reason != "" {
		t.Fatalf("s-ok: ok=%v reason=%q", ok, reason)
	}
	if ok, _ := m.canPromoteToWorktree("s-wt"); ok {
		t.Fatal("worktree session should not be promotable")
	}
	if ok, _ := m.canPromoteToWorktree("s-nogit"); ok {
		t.Fatal("non-git session should not be promotable")
	}
	if ok, reason := m.canPromoteToWorktree("s-box"); ok || reason == "" {
		t.Fatalf("sandboxed session should be refused: ok=%v reason=%q", ok, reason)
	}
	if ok, reason := m.canPromoteToWorktree("s-ssh"); ok || reason == "" {
		t.Fatalf("direct SSH session should be refused: ok=%v reason=%q", ok, reason)
	}
	if ok, reason := m.canPromoteToWorktree("s-old"); ok || reason == "" {
		t.Fatalf("old daemon should be refused: ok=%v reason=%q", ok, reason)
	}
	if ok, _ := m.canPromoteToWorktree("s-linked-by-path"); ok {
		t.Fatal("linked worktree opened by path should not be promotable")
	}

	// Even when m.Nodes is empty, an outdated local Conn.Self must refuse promotion.
	m2 := newModel(cfg, "")
	signal.Set(m2.sessions.Conn, connState{OK: true, Self: &protocol.Node{Id: "n1", Source: "self", Revision: protocol.RevisionDaemonTools}})
	signal.Set(m2.sessions.Sessions, []*protocol.SessionInfo{
		{Id: "s-local-old", NodeId: "n1", Agent: "codex", Project: "/repo", Repo: "/repo"},
	})
	if ok, reason := m2.canPromoteToWorktree("s-local-old"); ok || reason == "" {
		t.Fatalf("outdated local daemon with empty Nodes should be refused: ok=%v reason=%q", ok, reason)
	}
}

func TestAskPromoteWorktreeLocksKeepMainWhenShared(t *testing.T) {
	cfg := config.Default()
	cfg.NodeID = "n1"
	m := newModel(cfg, "")
	self := &protocol.Node{Id: "n1", Source: "self", Revision: protocol.RevisionWorktreeLifecycle}
	signal.Set(m.sessions.Conn, connState{OK: true, Self: self})
	signal.Set(m.sessions.Nodes, []*protocol.Node{self})
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{
		{Id: "s1", NodeId: "n1", Agent: "codex", Project: "/repo", Repo: "/repo", State: protocol.StateRunning},
		{Id: "s2", NodeId: "n1", Agent: "shell", Project: "/repo/sub", Repo: "/repo", State: protocol.StateRunning},
	})

	m.askPromoteWorktree("s1")
	if !signal.Peek(m.overlays.PromoteWorktree.Open) {
		t.Fatal("expected PromoteWorktree modal to open")
	}
	if !signal.Peek(m.overlays.PromoteWorktree.KeepMain) || !signal.Peek(m.overlays.PromoteWorktree.KeepMainLocked) {
		t.Fatalf("expected KeepMain auto-checked & locked when another live session shares main: keep=%v locked=%v",
			signal.Peek(m.overlays.PromoteWorktree.KeepMain), signal.Peek(m.overlays.PromoteWorktree.KeepMainLocked))
	}

	// Applying result updates session fields in place.
	m.applyPromoteWorktreeResult("s1", "", &protocol.PromoteToWorktreeResult{
		Session: &protocol.SessionInfo{
			Id:       "s1",
			NodeId:   "n1",
			Agent:    "codex",
			Project:  "/repo.worktrees/feat-x",
			Repo:     "/repo",
			Branch:   "feat-x",
			State:    protocol.StateRunning,
			Worktree: &protocol.Worktree{Repo: "/repo", Path: "/repo.worktrees/feat-x", Branch: "feat-x", Base: "main"},
			WorktreeSetup: &protocol.WorktreeSetupStatus{
				State: protocol.WorktreeSetupQueued,
			},
		},
		Mode:       protocol.PromoteModeNative,
		MovedFiles: 3,
	})
	got, ok := m.session("s1")
	if !ok || got.GetWorktree().GetBranch() != "feat-x" || got.GetWorktreeSetup().GetState() != protocol.WorktreeSetupQueued {
		t.Fatalf("updated session = %+v", got)
	}
}

func TestWorktreeSetupChipAndFailureToast(t *testing.T) {
	for _, tc := range []struct {
		state   string
		wantNil bool
	}{
		{"", true},
		{protocol.WorktreeSetupDone, true},
		{protocol.WorktreeSetupCanceled, true},
		{protocol.WorktreeSetupSkipped, true},
		{protocol.WorktreeSetupQueued, false},
		{protocol.WorktreeSetupRunning, false},
		{protocol.WorktreeSetupFailed, false},
		{protocol.WorktreeSetupInterrupted, false},
	} {
		var ws *protocol.WorktreeSetupStatus
		if tc.state != "" {
			ws = &protocol.WorktreeSetupStatus{State: tc.state, Error: "boom"}
		}
		got := worktreeSetupChip(&protocol.SessionInfo{WorktreeSetup: ws})
		if (got == nil) != tc.wantNil {
			t.Errorf("state %q: chip nil=%v, want %v", tc.state, got == nil, tc.wantNil)
		}
	}

	m := newModel(config.Default(), "")
	s := &protocol.SessionInfo{
		Id:            "s1",
		NodeId:        "n1",
		Project:       "/repo.worktrees/b",
		Worktree:      &protocol.Worktree{Path: "/repo.worktrees/b"},
		WorktreeSetup: &protocol.WorktreeSetupStatus{State: protocol.WorktreeSetupFailed, Error: "npm failed"},
	}
	m.noteWorktreeSetupStatuses([]*protocol.SessionInfo{s})
	m.noteWorktreeSetupStatuses([]*protocol.SessionInfo{s}) // deduplicated
	if len(m.sessions.hooksNoted) != 1 {
		t.Fatalf("hooksNoted len = %d, want 1", len(m.sessions.hooksNoted))
	}
}

func TestWorktreeLeftoversBannerAndSummary(t *testing.T) {
	prevLang := i18n.Current()
	i18n.Set("en")
	t.Cleanup(func() { i18n.Set(prevLang) })

	if got := leftoverFilesSummary(nil, nil, nil); got != "" {
		t.Fatalf("empty summary = %q", got)
	}
	got := leftoverFilesSummary([]string{"a.go"}, []string{"b.txt", "c.txt"}, []string{".env"})
	if got != "1 modified, 2 untracked, 1 ignored" {
		t.Fatalf("summary = %q", got)
	}

	m := newModel(config.Default(), "")
	signal.Set(m.overlays.PromoteWorktree.Leftovers, []*protocol.WorktreeLeftover{
		{
			Token:        "prm_0123456789abcdef",
			Branch:       "feat/orphaned",
			WorktreePath: "/repo.worktrees/feat-orphaned",
			OrphanReason: "daemon restarted before session moved to worktree",
			IgnoredFiles: []string{".env"},
		},
	})
	if w := worktreeLeftoversBanner(m); w == nil {
		t.Fatal("expected non-nil worktreeLeftoversBanner widget")
	}
}
