package builtin_test

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/plugin"
	"github.com/ironpark/mako/internal/plugin/builtin"
	"github.com/ironpark/mako/internal/wire/protocol"
)

type fakeDraftGitHost struct {
	*fakeGitScenarioHost
	mu      sync.Mutex
	draftFn func(ctx context.Context, t plugin.GitTarget, req plugin.GitDraftRequest) (*plugin.GitDraftResult, error)
	calls   []plugin.GitDraftRequest
}

var _ plugin.GitDrafter = (*fakeDraftGitHost)(nil)

func (g *fakeDraftGitHost) DraftText(ctx context.Context, t plugin.GitTarget, req plugin.GitDraftRequest) (*plugin.GitDraftResult, error) {
	g.mu.Lock()
	g.calls = append(g.calls, req)
	fn := g.draftFn
	g.mu.Unlock()
	if fn != nil {
		return fn(ctx, t, req)
	}
	return &plugin.GitDraftResult{Available: false, Error: "not configured"}, nil
}

func TestMakoGitDraftCommitAndPRWithNonOverwriteGuard(t *testing.T) {
	t.Parallel()
	repoPath := "/tmp/draft-test-repo"
	fg := &fakeDraftGitHost{
		fakeGitScenarioHost: &fakeGitScenarioHost{
			status: &protocol.GitChanges{
				Root:          repoPath,
				Branch:        "feat/drafts",
				DefaultBranch: "main",
				Branches:      []string{"main", "feat/drafts"},
				Files: []*protocol.GitFile{
					{Path: "main.go", Status: "modified", Added: 10, Removed: 2},
				},
			},
			history: &protocol.GitHistory{
				Current:     "abc1234",
				Fingerprint: "fp-draft-1",
				Commits:     []*protocol.GitCommit{{Hash: "abc1234", Author: "Ada", Subject: "feat: initial"}},
			},
		},
		draftFn: func(_ context.Context, _ plugin.GitTarget, req plugin.GitDraftRequest) (*plugin.GitDraftResult, error) {
			if req.Kind == "commit" {
				return &plugin.GitDraftResult{
					Title:     "feat: add draft generation",
					Body:      "- Wire commit message drafting",
					Model:     "gpt-5-nano",
					Available: true,
				}, nil
			}
			return &plugin.GitDraftResult{
				Title:        "feat: lightweight text model",
				Body:         "## Summary\n- Adds PR description drafting",
				Model:        "gpt-5-nano",
				Available:    true,
				ResolvedBase: "main",
			}, nil
		},
	}

	ff := &fakeMultiPRForgeHost{
		branch: &plugin.ForgeBranch{
			Forge: "github",
		},
	}

	base := t.TempDir()
	dir := filepath.Join(base, "plugins")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	logs := &syncBuffer{}
	m := plugin.New(plugin.Config{
		Dir: dir, DataDir: filepath.Join(base, "plugin-data"), Poll: 50 * time.Millisecond,
		Log:     slog.New(slog.NewTextHandler(io.MultiWriter(logs), &slog.HandlerOptions{Level: slog.LevelDebug})),
		Limits:  plugin.Limits{CPU: 10 * time.Second, Wall: 20 * time.Second, Memory: 32 << 20, Updates: 20 * time.Millisecond},
		Bundled: builtin.FS, Git: fg, Forge: ff,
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

	scope := protocol.FolderScope(protocol.LocalScopeNode, repoPath)
	w := r.watch(scope, "en", plugin.View{Standalone: false})

	// 1. Commit box Generate button appears and fills empty commit-msg.
	tree := w.until("commit-generate button", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "commit-generate") != nil
	})
	genBtn := findByKeySuffix(tree, "commit-generate")
	if genBtn.GetDisabled() {
		t.Fatal("commit-generate button should be enabled when files are changed")
	}

	msgID := findByKeySuffix(tree, "commit-msg").GetId()
	r.sendEvent(scope, genBtn.GetId(), protocol.UiTap, "", map[string]string{msgID: ""})
	w.until("commit-msg filled", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		msg := findByKeySuffix(n, "commit-msg")
		return msg != nil && strings.Contains(msg.GetValue(), "feat: add draft generation")
	})

	// 2. Non-empty commit-msg -> clicking Generate MUST NOT silently overwrite; opens confirmation dialog.
	r.sendEvent(scope, genBtn.GetId(), protocol.UiTap, "", map[string]string{msgID: "my manual draft"})
	tree = w.until("replace confirm dialog", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		dlg := findByKeySuffix(n, "git-dialog")
		return dlg != nil && strings.Contains(dlg.GetText(), "Replace commit message?")
	})
	if msg := findByKeySuffix(tree, "commit-msg"); msg == nil || msg.GetValue() != "my manual draft" {
		t.Fatalf("commit-msg was overwritten without confirmation: %v", msg)
	}
	confirmBtn := findByKeySuffix(tree, "dlg-confirm")
	if confirmBtn == nil {
		t.Fatal("missing dlg-confirm in confirm dialog")
	}
	r.sendEvent(scope, confirmBtn.GetId(), protocol.UiTap, "", map[string]string{msgID: "my manual draft"})
	w.until("commit-msg replaced after confirm", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		msg := findByKeySuffix(n, "commit-msg")
		return findByKeySuffix(n, "git-dialog") == nil && msg != nil && strings.Contains(msg.GetValue(), "feat: add draft generation")
	})

	// 3. Open PR dialog -> Generate fills empty title & body; non-empty asks for inline replace confirmation.
	if _, err := m.Act(ctx, &protocol.PluginAction{
		PluginId: "mako-git", Op: protocol.PluginRun, Command: "open",
		Value: "create_pr", Scope: scope, Locale: "en",
	}); err != nil {
		t.Fatalf("open create_pr dialog: %v", err)
	}
	tree = w.until("pr-generate button", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "pr-generate") != nil
	})
	prGen := findByKeySuffix(tree, "pr-generate")
	prTitleID := findByKeySuffix(tree, "pr-title").GetId()
	prBodyID := findByKeySuffix(tree, "pr-body").GetId()
	prBaseID := findByKeySuffix(tree, "pr-base").GetId()

	r.sendEvent(scope, prGen.GetId(), protocol.UiTap, "", map[string]string{prTitleID: "", prBodyID: "", prBaseID: ""})
	w.until("pr-title, pr-body, and resolved pr-base filled", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		title := findByKeySuffix(n, "pr-title")
		body := findByKeySuffix(n, "pr-body")
		base := findByKeySuffix(n, "pr-base")
		return title != nil && title.GetValue() == "feat: lightweight text model" &&
			body != nil && strings.Contains(body.GetValue(), "Adds PR description drafting") &&
			base != nil && base.GetValue() == "main"
	})

	// Verify commit draft request forwarded selected paths.
	fg.mu.Lock()
	var commitCall *plugin.GitDraftRequest
	for i := range fg.calls {
		if fg.calls[i].Kind == "commit" {
			c := fg.calls[i]
			commitCall = &c
			break
		}
	}
	fg.mu.Unlock()
	if commitCall == nil || len(commitCall.Paths) != 1 || commitCall.Paths[0] != "main.go" || commitCall.Amend {
		t.Fatalf("unexpected commit draft call: %+v", commitCall)
	}

	r.sendEvent(scope, prGen.GetId(), protocol.UiTap, "", map[string]string{prTitleID: "User PR title", prBodyID: "User body", prBaseID: "main"})
	tree = w.until("pr inline replace confirmation", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "pr-replace-ok") != nil
	})
	if title := findByKeySuffix(tree, "pr-title"); title == nil || title.GetValue() != "User PR title" {
		t.Fatalf("pr-title was overwritten without confirmation: %v", title)
	}
}
