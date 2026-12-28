package builtin_test

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/plugin"
	"github.com/ironpark/mako/internal/plugin/builtin"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// countingGit counts the work tree's reads.
type countingGit struct {
	plugin.LocalGit
	status atomic.Int32
}

func (g *countingGit) Status(ctx context.Context, t plugin.GitTarget, base string) (*protocol.GitChanges, error) {
	g.status.Add(1)
	return g.LocalGit.Status(ctx, t, base)
}

// Picking another of the panel's tabs, or a commit, shows it without the
// work tree read again: the watch reads it again when it changes.
func TestMakoGitTabsDoNotReadTheWorkTreeAgain(t *testing.T) {
	t.Parallel()
	repo, _ := initTestRepo(t)
	base := t.TempDir()
	if err := os.MkdirAll(filepath.Join(base, "plugins"), 0o755); err != nil {
		t.Fatal(err)
	}
	g := &countingGit{}
	m := plugin.New(plugin.Config{
		Dir: filepath.Join(base, "plugins"), DataDir: filepath.Join(base, "data"), Poll: 50 * time.Millisecond,
		Log:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		Limits:  plugin.Limits{CPU: 10 * time.Second, Wall: 20 * time.Second, Memory: 32 << 20, Updates: 20 * time.Millisecond},
		Bundled: builtin.FS, Git: g,
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); m.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	r := &testRig{t: t, m: m, cancel: cancel, done: done, logs: &syncBuffer{}}
	r.waitPlugin("mako-git", func(p *protocol.PluginInfo) bool { return p.GetBundled() })

	scope := protocol.FolderScope(protocol.LocalScopeNode, repo)
	w := r.watch(scope, "en", plugin.View{Standalone: false})
	tree := w.until("the changes", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool { return changeRow(n, "notes.txt") != nil })
	read := g.status.Load()

	r.showView(scope, tree, "History")
	tree = w.until("the history", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "history-dag") != nil && findByKeySuffix(n, "nav").GetValue() == "History"
	})
	dag := findByKeySuffix(tree, "history-dag")
	r.sendEvent(scope, dag.GetId(), protocol.UiChange, dag.GetRows()[1].GetId(), nil)
	tree = w.until("the commit's files", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "cd-files") != nil
	})
	r.showView(scope, tree, "Changes")
	w.until("the changes again", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool { return changeRow(n, "notes.txt") != nil })
	if n := g.status.Load() - read; n != 0 {
		t.Fatalf("the work tree was read %d more times for tabs and a commit; want none", n)
	}

	// Refreshed by hand, it is read again.
	tree = w.until("the refresh item", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool { return findByKeySuffix(n, "op-refresh") != nil })
	r.sendEvent(scope, findByKeySuffix(tree, "op-refresh").GetId(), protocol.UiTap, "", nil)
	if g.status.Load() == read {
		t.Fatal("a refresh did not read the work tree")
	}
}
