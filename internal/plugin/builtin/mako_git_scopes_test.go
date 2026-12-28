package builtin_test

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/ironpark/mako/internal/plugin"
	"github.com/ironpark/mako/internal/plugin/builtin"
	"github.com/ironpark/mako/internal/wire/protocol"
)

type scopedFakeGitHost struct {
	status      *protocol.GitChanges
	history     *protocol.GitHistory
	scopedByKey map[string]*protocol.GitScopedChangesResult
	branchLog   *protocol.GitHistory
	commitShow  map[string]*protocol.GitCommitInfo
}

func (f *scopedFakeGitHost) Allowed(plugin.GitTarget) bool { return true }

func (f *scopedFakeGitHost) Status(context.Context, plugin.GitTarget, string) (*protocol.GitChanges, error) {
	return f.status, nil
}

func (f *scopedFakeGitHost) Log(context.Context, plugin.GitTarget, int, string) (*protocol.GitHistory, error) {
	if f.history != nil {
		return f.history, nil
	}
	return &protocol.GitHistory{Current: "feat/diff", Fingerprint: "fp-1"}, nil
}

func (f *scopedFakeGitHost) LogWithBase(_ context.Context, _ plugin.GitTarget, _ int, _ string, base string) (*protocol.GitHistory, error) {
	if base != "" && f.branchLog != nil {
		return f.branchLog, nil
	}
	return f.Log(context.Background(), plugin.GitTarget{}, 100, "")
}

func (f *scopedFakeGitHost) ScopedChanges(_ context.Context, _ plugin.GitTarget, req *protocol.GitScopedChanges) (*protocol.GitScopedChangesResult, error) {
	key := req.GetDiffScope() + ":" + req.GetSessionId() + ":" + req.GetBase()
	if res, ok := f.scopedByKey[key]; ok {
		return res, nil
	}
	if res, ok := f.scopedByKey[req.GetDiffScope()]; ok {
		return res, nil
	}
	return &protocol.GitScopedChangesResult{DiffScope: req.GetDiffScope()}, nil
}

func (f *scopedFakeGitHost) Show(_ context.Context, _ plugin.GitTarget, hash string) (*protocol.GitCommitInfo, error) {
	if info, ok := f.commitShow[hash]; ok {
		return info, nil
	}
	return &protocol.GitCommitInfo{Commit: &protocol.GitCommit{Hash: hash}}, nil
}

func (f *scopedFakeGitHost) Run(context.Context, plugin.GitTarget, *protocol.GitRun, bool) (string, error) {
	return "", nil
}

func (f *scopedFakeGitHost) Watch(ctx context.Context, _ plugin.GitTarget, _ func()) error {
	<-ctx.Done()
	return nil
}

func treeContainsText(n *protocol.UiNode, want string) bool {
	if n == nil {
		return false
	}
	if strings.Contains(n.GetText(), want) || strings.Contains(n.GetValue(), want) {
		return true
	}
	for _, c := range n.GetChildren() {
		if treeContainsText(c, want) {
			return true
		}
	}
	return false
}

func TestMakoGitFourWayDiffScopesMultiSessionAndSearchIntent(t *testing.T) {
	t.Parallel()
	const repo = "/tmp/mako-git-scopes"
	scope := protocol.FolderScope("local", repo)

	fg := &scopedFakeGitHost{
		status: &protocol.GitChanges{
			Root:     repo,
			Branch:   "feat/diff",
			Upstream: "origin/feat/diff",
			Ahead:    2,
			Branches: []string{"main", "feat/diff"},
			Files: []*protocol.GitFile{
				{Path: "uncommitted.go", Status: protocol.GitModified, Added: 3, Removed: 1},
			},
		},
		scopedByKey: map[string]*protocol.GitScopedChangesResult{
			"latest_turn:s1:": {
				Root:              repo,
				Branch:            "feat/diff",
				DiffScope:         protocol.DiffScopeLatestTurn,
				Checkpoint:        "1111111111111111111111111111111111111111",
				CheckpointTime:    timestamppb.New(time.Now().Add(-2 * time.Minute)),
				HasTurnCheckpoint: true,
				ScopeWarning:      "History changed (rebase) since this turn started; diff may include unrelated changes.",
				Files: []*protocol.GitFile{
					{Path: "turn_s1.go", Status: protocol.GitModified, Added: 5, Removed: 2},
				},
			},
			"latest_turn:s2:": {
				Root:              repo,
				Branch:            "feat/diff",
				DiffScope:         protocol.DiffScopeLatestTurn,
				Checkpoint:        "2222222222222222222222222222222222222222",
				CheckpointTime:    timestamppb.New(time.Now().Add(-1 * time.Minute)),
				HasTurnCheckpoint: true,
				Files: []*protocol.GitFile{
					{Path: "turn_s2.go", Status: protocol.GitAdded, Added: 10},
				},
			},
			"branch::auto": {
				Root:         repo,
				Branch:       "feat/diff",
				DiffScope:    protocol.DiffScopeBranch,
				ResolvedBase: "origin/main",
				Files: []*protocol.GitFile{
					{Path: "branch_file.go", Status: protocol.GitAdded, Added: 20},
				},
			},
		},
		branchLog: &protocol.GitHistory{
			Current:      "feat/diff",
			ResolvedBase: "origin/main",
			Commits: []*protocol.GitCommit{
				{Hash: "aaaaaaa111111111111111111111111111111111", Subject: "add feature", Author: "Dev"},
			},
		},
		commitShow: map[string]*protocol.GitCommitInfo{
			"aaaaaaa111111111111111111111111111111111": {
				Commit: &protocol.GitCommit{Hash: "aaaaaaa111111111111111111111111111111111", Subject: "add feature"},
				Files: []*protocol.GitFile{
					{Path: "commit_file.go", Status: protocol.GitModified, Added: 7, Removed: 1},
				},
			},
		},
	}

	baseDir := t.TempDir()
	pluginsDir := filepath.Join(baseDir, "plugins")
	dataDir := filepath.Join(baseDir, "data")
	if err := os.MkdirAll(pluginsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	logs := &syncBuffer{}
	m := plugin.New(plugin.Config{
		Dir:     pluginsDir,
		DataDir: dataDir,
		Poll:    50 * time.Millisecond,
		Log:     slog.New(slog.NewTextHandler(io.MultiWriter(logs), &slog.HandlerOptions{Level: slog.LevelDebug})),
		Limits: plugin.Limits{
			CPU:     10 * time.Second,
			Wall:    20 * time.Second,
			Memory:  32 << 20,
			Updates: 20 * time.Millisecond,
		},
		Bundled: builtin.FS,
		Git:     fg,
		ResolveScope: func(sk string) plugin.ScopeContext {
			return plugin.ScopeContext{
				Scope:     protocol.ScopeFolder,
				ScopeKey:  sk,
				Node:      "local",
				Folder:    repo,
				Roots:     []string{repo},
				SessionID: "s1",
				Sessions: []plugin.FolderSession{
					{ID: "s1", Name: "Claude #1", Agent: "claude", Status: "working", HasCheckpoint: true},
					{ID: "s2", Name: "Codex #2", Agent: "codex", Status: "idle", HasCheckpoint: true},
				},
			}
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	doneCh := make(chan struct{})
	go func() { defer close(doneCh); m.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-doneCh
		if t.Failed() {
			t.Logf("plugin log:\n%s", logs.String())
		}
	})
	r := &testRig{t: t, m: m, cancel: cancel, done: doneCh, logs: logs}
	r.waitPlugin("mako-git", func(p *protocol.PluginInfo) bool {
		return p.GetBundled() && (p.GetState() == protocol.PluginReady || p.GetState() == protocol.PluginRunning)
	})

	w := r.watch(scope, "en", plugin.View{})
	tree := w.until("initial uncommitted scope", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "scope-uncommitted") != nil && findByKeySuffix(n, "commit-msg") != nil
	})

	// All 4 scope buttons and search button exist.
	for _, key := range []string{"scope-uncommitted", "scope-latest-turn", "scope-commits", "scope-branch", "changes-search"} {
		if findByKeySuffix(tree, key) == nil {
			t.Fatalf("missing %q in Changes scope bar", key)
		}
	}

	// Type a commit message in Uncommitted scope.
	msgNode := findByKeySuffix(tree, "commit-msg")
	r.sendEvent(scope, msgNode.GetId(), protocol.UiChange, "WIP: keep my commit message", nil)
	tree = w.until("commit message set", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		m := findByKeySuffix(n, "commit-msg")
		return m != nil && m.GetValue() == "WIP: keep my commit message"
	})

	// Switch to Latest turn -> commit box hidden, divergence warning + session picker shown, toolbar branch retained.
	turnBtn := findByKeySuffix(tree, "scope-latest-turn")
	r.sendEvent(scope, turnBtn.GetId(), protocol.UiTap, "", nil)
	tree = w.until("latest_turn rendered", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "turn-warning") != nil && findByKeySuffix(n, "turn-session-menu") != nil && treeContainsText(n, "turn_s1.go")
	})
	if findByKeySuffix(tree, "commit-box") != nil {
		t.Fatal("commit box must be hidden in latest_turn scope")
	}
	if findByKeySuffix(tree, "branch-menu") == nil {
		t.Fatal("toolbar branch-menu disappeared in latest_turn scope")
	}

	// Emit search_diff intent from latest_turn scope (symbolic: sessionId set, checkpoint empty).
	searchBtn := findByKeySuffix(tree, "changes-search")
	done := r.sendEvent(scope, searchBtn.GetId(), protocol.UiTap, "", nil)
	if len(done.GetOpen()) != 1 || done.GetOpen()[0].GetKind() != "search_diff" ||
		done.GetOpen()[0].GetDiffScope() != protocol.DiffScopeLatestTurn ||
		done.GetOpen()[0].GetSessionId() != "s1" ||
		done.GetOpen()[0].GetCheckpoint() != "" {
		t.Fatalf("unexpected search_diff intent: %+v", done.GetOpen())
	}

	// Switch session via compact session picker without remounting/wiping commit message.
	sessionItem := findByKeySuffix(tree, "ts_s2")
	if sessionItem == nil {
		// safeKey encodes s2; find menu item under turn-session-menu.
		menu := findByKeySuffix(tree, "turn-session-menu")
		for _, ch := range menu.GetChildren() {
			if strings.Contains(ch.GetText(), "Codex") {
				sessionItem = ch
				break
			}
		}
	}
	if sessionItem == nil {
		t.Fatal("missing session picker menu item for Codex #2")
	}
	r.sendEvent(scope, sessionItem.GetId(), protocol.UiTap, "", nil)
	tree = w.until("session s2 turn files", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return treeContainsText(n, "turn_s2.go")
	})

	// Switch to Commits scope -> commit selector + commit_file.go shown.
	commitsBtn := findByKeySuffix(tree, "scope-commits")
	r.sendEvent(scope, commitsBtn.GetId(), protocol.UiTap, "", nil)
	tree = w.until("commits scope", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "scope-commit-menu") != nil && treeContainsText(n, "commit_file.go")
	})

	// Switch to Branch scope -> vs origin/main + branch_file.go shown.
	branchBtn := findByKeySuffix(tree, "scope-branch")
	r.sendEvent(scope, branchBtn.GetId(), protocol.UiTap, "", nil)
	tree = w.until("branch scope", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "branch-scope-label") != nil && treeContainsText(n, "branch_file.go")
	})

	// Switch back to Uncommitted -> typed commit message must STILL be intact!
	uncomBtn := findByKeySuffix(tree, "scope-uncommitted")
	r.sendEvent(scope, uncomBtn.GetId(), protocol.UiTap, "", nil)
	tree = w.until("uncommitted restored with commit msg", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		msg := findByKeySuffix(n, "commit-msg")
		return msg != nil && msg.GetValue() == "WIP: keep my commit message"
	})
	if findByKeySuffix(tree, "commit-msg").GetValue() != "WIP: keep my commit message" {
		t.Fatal("commit message was wiped on scope switch")
	}
}

func TestMakoGitConcurrentViewersToggleBaseAndSessionsGrant(t *testing.T) {
	t.Parallel()
	repo := t.TempDir()
	scope := protocol.FolderScope("local", repo)

	fg := &scopedFakeGitHost{
		status: &protocol.GitChanges{
			Root:   repo,
			Branch: "feat/scopes",
			Worktree: &protocol.Worktree{
				Repo:   repo,
				Path:   repo,
				Branch: "feat/scopes",
				Base:   "main",
			},
			Files: []*protocol.GitFile{
				{Path: "uncommitted.go", Status: protocol.GitModified, Added: 2, Removed: 1},
			},
		},
		scopedByKey: map[string]*protocol.GitScopedChangesResult{
			"latest_turn:s1:": {
				Root:              repo,
				Branch:            "feat/scopes",
				DiffScope:         protocol.DiffScopeLatestTurn,
				Checkpoint:        "1111111111111111111111111111111111111111",
				HasTurnCheckpoint: true,
				Files:             []*protocol.GitFile{{Path: "turn_s1.go", Status: protocol.GitAdded, Added: 5}},
			},
			"latest_turn:s2:": {
				Root:              repo,
				Branch:            "feat/scopes",
				DiffScope:         protocol.DiffScopeLatestTurn,
				Checkpoint:        "2222222222222222222222222222222222222222",
				HasTurnCheckpoint: true,
				Files:             []*protocol.GitFile{{Path: "turn_s2.go", Status: protocol.GitAdded, Added: 3}},
			},
			"branch": {
				Root:         repo,
				Branch:       "feat/scopes",
				DiffScope:    protocol.DiffScopeBranch,
				ResolvedBase: "main",
				Files:        []*protocol.GitFile{{Path: "branch_file.go", Status: protocol.GitModified, Added: 4}},
			},
		},
		branchLog: &protocol.GitHistory{
			Current:      "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
			ResolvedBase: "main",
			Commits:      nil, // empty commit list to test disabled search button
		},
	}

	pluginsDir := t.TempDir()
	dataDir := t.TempDir()
	// Also write a third-party plugin WITHOUT sessions:read to verify P1 #12 filtering.
	noReadDir := filepath.Join(pluginsDir, "no-sess-read")
	if err := os.MkdirAll(noReadDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(noReadDir, "plugin.toml"), []byte(`id = "no-sess-read"
version = "0.1.0"
publisher = "test"
api = 2
entry = "main.js"
permissions = []
[[contributes.block]]
id = "panel"
title = "No Session Read"
scope = "folder"
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(noReadDir, "main.js"), []byte(`export default {
  activate(mako) {
    mako.blocks.register("panel", {
      state: { count: 0 },
      load(s, ctx) { s.count = Array.isArray(ctx.sessions) ? ctx.sessions.length : 0; },
      render(s, ui, ctx) {
        const n = Array.isArray(ctx.sessions) ? ctx.sessions.length : 0;
        return ui.text("sessions=" + n + "/" + s.count, { key: "cnt" });
      },
    });
  },
};
`), 0o644); err != nil {
		t.Fatal(err)
	}

	logs := &syncBuffer{}
	m := plugin.New(plugin.Config{
		Dir:     pluginsDir,
		DataDir: dataDir,
		Poll:    50 * time.Millisecond,
		Log:     slog.New(slog.NewTextHandler(io.MultiWriter(logs), &slog.HandlerOptions{Level: slog.LevelDebug})),
		Limits: plugin.Limits{
			CPU:     10 * time.Second,
			Wall:    20 * time.Second,
			Memory:  32 << 20,
			Updates: 20 * time.Millisecond,
		},
		Bundled: builtin.FS,
		Git:     fg,
		ResolveScope: func(sk string) plugin.ScopeContext {
			return plugin.ScopeContext{
				Scope:     protocol.ScopeFolder,
				ScopeKey:  sk,
				Node:      "local",
				Folder:    repo,
				Roots:     []string{repo},
				SessionID: "s1",
				Sessions: []plugin.FolderSession{
					{ID: "s1", Name: "Claude #1", Agent: "claude", Status: "working", HasCheckpoint: true},
					{ID: "s2", Name: "Codex #2", Agent: "codex", Status: "idle", HasCheckpoint: true},
				},
			}
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	doneCh := make(chan struct{})
	go func() { defer close(doneCh); m.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-doneCh })
	r := &testRig{t: t, m: m, cancel: cancel, done: doneCh, logs: logs}
	r.waitPlugin("mako-git", func(p *protocol.PluginInfo) bool {
		return p.GetBundled() && (p.GetState() == protocol.PluginReady || p.GetState() == protocol.PluginRunning)
	})

	// P1 #12: Plugin without sessions:read receives empty ctx.sessions.
	noReadInfo := r.waitPlugin("no-sess-read", func(p *protocol.PluginInfo) bool {
		return p.GetState() == protocol.PluginWaiting || p.GetState() == protocol.PluginReady || p.GetState() == protocol.PluginRunning
	})
	if noReadInfo.GetState() == protocol.PluginWaiting {
		if _, err := m.Act(ctx, &protocol.PluginAction{PluginId: "no-sess-read", Op: protocol.PluginGrant}); err != nil {
			t.Fatalf("grant no-sess-read: %v", err)
		}
	}
	wNoRead := make(chan *protocol.BlockUpdate, 8)
	noReadCtx, noReadCancel := context.WithCancel(ctx)
	go func() {
		_ = m.WatchScoped(noReadCtx, "plugin:no-sess-read/panel", scope, func(u *protocol.BlockUpdate) error {
			select {
			case wNoRead <- u:
			default:
			}
			return nil
		})
	}()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case u := <-wNoRead:
			if u.GetTree() != nil && treeContainsText(u.GetTree(), "sessions=0/0") {
				goto sessionsFilteredOK
			}
			if u.GetTree() != nil && treeContainsText(u.GetTree(), "sessions=2") {
				t.Fatal("plugin without sessions:read received ctx.sessions metadata!")
			}
		case <-deadline:
			t.Fatalf("timed out waiting for no-sess-read render; logs:\n%s", logs.String())
		}
	}
sessionsFilteredOK:
	noReadCancel()

	// P1 #13: Two concurrent viewers on the same folder select independent turn sessions
	// while keeping their shared commit draft.
	w1 := r.watch(scope, "en", plugin.View{Instance: "", Params: `{"activeSession":"s1"}`})
	w2 := r.watch(scope, "en", plugin.View{Instance: "sw:space-2", Params: `{"activeSession":"s2"}`})

	tree1 := w1.until("viewer1 uncommitted", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "commit-msg") != nil
	})
	tree2 := w2.until("viewer2 uncommitted", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "scope-latest-turn") != nil
	})

	// Viewer 1 types a commit draft.
	r.sendEvent(scope, findByKeySuffix(tree1, "commit-msg").GetId(), protocol.UiChange, "shared draft", nil)
	w1.until("draft saved", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		m := findByKeySuffix(n, "commit-msg")
		return m != nil && m.GetValue() == "shared draft"
	})

	// Both viewers switch to Latest turn: viewer 1 sees s1, viewer 2 sees s2!
	r.sendEvent(scope, findByKeySuffix(tree1, "scope-latest-turn").GetId(), protocol.UiTap, "", nil)
	if _, err := m.Event(ctx, &protocol.BlockEvent{
		Block:    gitBlockName,
		Scope:    scope,
		Instance: "sw:space-2",
		Node:     findByKeySuffix(tree2, "scope-latest-turn").GetId(),
		Kind:     protocol.UiTap,
	}); err != nil {
		t.Fatalf("viewer2 tap latest_turn: %v", err)
	}
	tree1 = w1.until("viewer1 sees s1", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return treeContainsText(n, "turn_s1.go")
	})
	tree2 = w2.until("viewer2 sees s2", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return treeContainsText(n, "turn_s2.go")
	})
	if treeContainsText(tree1, "turn_s2.go") || treeContainsText(tree2, "turn_s1.go") {
		t.Fatal("concurrent viewers fought over shared turn session state!")
	}

	// P1 #18: Worktree toggleBase maps cleanly to Branch and returning to Uncommitted
	// restores uncommitted files + commit box + shared draft.
	r.sendEvent(scope, findByKeySuffix(tree1, "scope-uncommitted").GetId(), protocol.UiTap, "", nil)
	tree1 = w1.until("viewer1 back to uncommitted", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "base-toggle") != nil && findByKeySuffix(n, "commit-box") != nil
	})
	r.sendEvent(scope, findByKeySuffix(tree1, "base-toggle").GetId(), protocol.UiTap, "", nil)
	tree1 = w1.until("toggleBase switches to branch", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		btn := findByKeySuffix(n, "base-toggle")
		return btn != nil && btn.GetText() == "since main" && treeContainsText(n, "branch_file.go") && findByKeySuffix(n, "commit-box") == nil
	})
	r.sendEvent(scope, findByKeySuffix(tree1, "scope-uncommitted").GetId(), protocol.UiTap, "", nil)
	tree1 = w1.until("returning to uncommitted clears base and restores commit box", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		btn := findByKeySuffix(n, "base-toggle")
		msg := findByKeySuffix(n, "commit-msg")
		return btn != nil && btn.GetText() == "vs HEAD" && treeContainsText(n, "uncommitted.go") && msg != nil && msg.GetValue() == "shared draft"
	})

	// P2 #5: In Commits scope with 0 commits, search button is disabled.
	r.sendEvent(scope, findByKeySuffix(tree1, "scope-commits").GetId(), protocol.UiTap, "", nil)
	tree1 = w1.until("commits scope with disabled search", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		sb := findByKeySuffix(n, "changes-search")
		return sb != nil && sb.GetDisabled()
	})
	if !findByKeySuffix(tree1, "changes-search").GetDisabled() {
		t.Fatal("expected changes-search button to be disabled when no commit is selected")
	}
}
