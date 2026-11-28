package plugin

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/plugin/hostapi"
	"github.com/ironpark/mako/internal/protocol"
)

func TestBackgroundScheduleRejectsPeerScopesAndPersistsLocal(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "background.json")
	bg := &backgroundSchedule{path: path}

	localRepo := t.TempDir()
	localScope := protocol.FolderScope(protocol.LocalScopeNode, localRepo)
	peerScope := protocol.FolderScope("peer-node", localRepo)

	changed, err := bg.update(20, []string{localScope})
	if err != nil || !changed {
		t.Fatalf("update failed: changed=%v err=%v", changed, err)
	}
	if !bg.active() || !bg.hasFolder(protocol.LocalScopeNode, localRepo) {
		t.Fatal("expected local scope to be active")
	}

	// Reload from disk with an injected peer scope: peer scope must be ignored.
	raw := `{"interval":20,"scopes":["` + localScope + `","` + peerScope + `"]}`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	reloaded := &backgroundSchedule{path: path}
	if !reloaded.hasFolder(protocol.LocalScopeNode, localRepo) {
		t.Fatal("reloaded schedule lost local folder scope")
	}
	if reloaded.hasFolder("peer-node", localRepo) {
		t.Fatal("reloaded schedule accepted non-local peer scope")
	}

	// Clearing removes the persisted file.
	changed, err = reloaded.update(0, nil)
	if err != nil || !changed {
		t.Fatalf("clear failed: changed=%v err=%v", changed, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("expected background.json removed, err=%v", err)
	}
}

func TestBundledPluginBackgroundFolderStartEnforcesSymlinkBounds(t *testing.T) {
	repo := t.TempDir()
	sub := filepath.Join(repo, "wt")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(repo, "escape")); err != nil {
		t.Fatal(err)
	}

	agents := &fakeAgents{}
	m := New(Config{DataDir: t.TempDir(), Git: allowAllGit{newFakeGitHost()}, Agents: agents})
	t.Cleanup(m.shutdown)
	p := newPlugin(m, "mako-git")
	p.bundled = true
	// No watched blocks at all, only a persisted background local folder scope.
	if _, err := p.bg.update(20, []string{protocol.FolderScope(protocol.LocalScopeNode, repo)}); err != nil {
		t.Fatal(err)
	}
	h := &host{p: p}

	// Valid worktree within the background folder scope is allowed (still asks user).
	res, err := h.MessagesStartAgent(context.Background(), &hostapi.StartAgentRequest{
		Agent: "claude", Project: "p1", Root: sub, Prompt: "fix ci", NoYolo: true,
	})
	if err != nil || !res.GetAsked() {
		t.Fatalf("expected background start ask in %q: res=%+v err=%v", sub, res, err)
	}
	p.asks.take(res.GetRequestId())

	// Symlink escape and outside directories are strictly refused.
	for _, bad := range []string{filepath.Join(repo, "escape"), outside} {
		if _, err := h.MessagesStartAgent(context.Background(), &hostapi.StartAgentRequest{
			Agent: "claude", Project: "p1", Root: bad, Prompt: "fix ci",
		}); err == nil {
			t.Errorf("background start unexpectedly allowed for %q", bad)
		}
	}

	// Cancelled manager context refuses starting or sending anything.
	m.stop()
	if _, err := h.MessagesStartAgent(context.Background(), &hostapi.StartAgentRequest{
		Agent: "claude", Project: "p1", Root: sub, Prompt: "fix ci",
	}); err == nil {
		t.Fatal("MessagesStartAgent succeeded after manager shutdown")
	}
	if _, err := h.MessagesSendMessage(context.Background(), &hostapi.SendMessageRequest{
		SessionId: "s1", Text: "hi",
	}); err == nil {
		t.Fatal("MessagesSendMessage succeeded after manager shutdown")
	}
}

func TestCallForgeWithCancelReturnsImmediatelyOnContextCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	release := make(chan struct{})
	defer close(release)

	go func() {
		time.Sleep(30 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	_, err := callForgeWithCancel(ctx, func(context.Context) (string, error) {
		<-release
		return "late", nil
	})
	if err == nil {
		t.Fatal("expected context error")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("callForgeWithCancel waited %v after cancel", elapsed)
	}
}
