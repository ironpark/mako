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
	for _, key := range []string{"scope-uncommitted", "scope-latest_turn", "scope-commits", "scope-branch", "changes-search"} {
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
	turnBtn := findByKeySuffix(tree, "scope-latest_turn")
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

	// Emit search_diff intent from latest_turn scope.
	searchBtn := findByKeySuffix(tree, "changes-search")
	done := r.sendEvent(scope, searchBtn.GetId(), protocol.UiTap, "", nil)
	if len(done.GetOpen()) != 1 || done.GetOpen()[0].GetKind() != "search_diff" ||
		done.GetOpen()[0].GetDiffScope() != protocol.DiffScopeLatestTurn ||
		done.GetOpen()[0].GetSessionId() != "s1" ||
		done.GetOpen()[0].GetCheckpoint() != "1111111111111111111111111111111111111111" {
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
