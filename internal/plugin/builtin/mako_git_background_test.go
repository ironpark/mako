package builtin_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/qngg"
	"github.com/ironpark/qngg/typescript"

	"github.com/ironpark/mako/internal/plugin"
	"github.com/ironpark/mako/internal/plugin/builtin"
	"github.com/ironpark/mako/internal/protocol"
)

type bgNotice struct {
	sessionID string
	title     string
	body      string
}

type bgAutoFixAgents struct {
	fakeAutoFixAgents

	noticeMu sync.Mutex
	notices  []bgNotice
	yolo     map[string]bool
	sandbox  map[string]string
}

func (a *bgAutoFixAgents) SessionSecurity(sessionID string) (bool, string) {
	a.noticeMu.Lock()
	defer a.noticeMu.Unlock()
	return a.yolo[sessionID], a.sandbox[sessionID]
}

func (a *bgAutoFixAgents) NotifySession(sessionID, title, body string) {
	a.noticeMu.Lock()
	defer a.noticeMu.Unlock()
	a.notices = append(a.notices, bgNotice{sessionID: sessionID, title: title, body: body})
}

func (a *bgAutoFixAgents) gotNotices() []bgNotice {
	a.noticeMu.Lock()
	defer a.noticeMu.Unlock()
	out := make([]bgNotice, len(a.notices))
	copy(out, a.notices)
	return out
}

type bgForgeHost struct {
	mu          sync.Mutex
	branch      *plugin.ForgeBranch
	detail      *plugin.ForgePRDetail
	logs        *plugin.ForgeFailedLogs
	detailErr   error
	detailCalls int
	onDetail    func(ctx context.Context, call int) (*plugin.ForgePRDetail, error)
}

func (f *bgForgeHost) BranchStatus(_ context.Context, _ plugin.GitTarget, _ string) (*plugin.ForgeBranch, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.branch == nil {
		return &plugin.ForgeBranch{}, nil
	}
	cp := *f.branch
	return &cp, nil
}

func (f *bgForgeHost) PullRequestDetail(ctx context.Context, _ plugin.GitTarget, _ int32) (*plugin.ForgePRDetail, error) {
	f.mu.Lock()
	f.detailCalls++
	call := f.detailCalls
	hook := f.onDetail
	detailErr := f.detailErr
	var cp plugin.ForgePRDetail
	hasDetail := f.detail != nil
	if hasDetail {
		cp = *f.detail
		cp.CheckItems = append([]plugin.ForgeCheck(nil), f.detail.CheckItems...)
		cp.Comments = append([]plugin.ForgeComment(nil), f.detail.Comments...)
	}
	f.mu.Unlock()

	if hook != nil {
		return hook(ctx, call)
	}
	if detailErr != nil {
		return nil, detailErr
	}
	if !hasDetail {
		return &plugin.ForgePRDetail{}, nil
	}
	return &cp, nil
}

func (f *bgForgeHost) FailedLogs(_ context.Context, _ plugin.GitTarget, _ int64, _ int32) (*plugin.ForgeFailedLogs, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.logs == nil {
		return &plugin.ForgeFailedLogs{}, nil
	}
	cp := *f.logs
	return &cp, nil
}

func (f *bgForgeHost) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.detailCalls
}

func startBackgroundRig(t *testing.T, dataDir string, embedded bool, git plugin.GitHost, forge plugin.ForgeHost, agents *bgAutoFixAgents, extraPluginsDir string) *testRig {
	t.Helper()
	return startBackgroundRigWith(t, dataDir, embedded, git, forge, agents, agents.listSessions, fakeAutoFixAsks{choices: []plugin.AgentChoice{
		{Agent: "claude", Installed: true, Askable: true},
	}}, extraPluginsDir)
}

// startBackgroundRigWith is startBackgroundRig with the agent and ask hosts
// of the test's choosing, such as ones that fail.
func startBackgroundRigWith(t *testing.T, dataDir string, embedded bool, git plugin.GitHost, forge plugin.ForgeHost, agents plugin.AgentHost, sessions func() []*protocol.SessionInfo, asks plugin.AskHost, extraPluginsDir string) *testRig {
	t.Helper()
	dir := extraPluginsDir
	if dir == "" {
		dir = filepath.Join(t.TempDir(), "plugins")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	logs := &syncBuffer{}
	m := plugin.New(plugin.Config{
		Dir:      dir,
		DataDir:  dataDir,
		Poll:     30 * time.Millisecond,
		Log:      slog.New(slog.NewTextHandler(io.MultiWriter(logs), &slog.HandlerOptions{Level: slog.LevelDebug})),
		Embedded: embedded,
		Limits: plugin.Limits{
			CPU:                10 * time.Second,
			Wall:               20 * time.Second,
			Memory:             32 << 20,
			Updates:            20 * time.Millisecond,
			TickInterval:       25 * time.Millisecond,
			BackgroundInterval: 80 * time.Millisecond,
		},
		Bundled:  builtin.FS,
		Git:      git,
		Forge:    forge,
		Agents:   agents,
		Sessions: sessions,
		Asks:     asks,
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); m.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-done
		if t.Failed() {
			t.Logf("plugin manager log:\n%s", logs.String())
		}
	})
	r := &testRig{t: t, m: m, cancel: cancel, done: done, logs: logs}
	r.waitPlugin("mako-git", func(p *protocol.PluginInfo) bool {
		return p.GetBundled() && (p.GetState() == protocol.PluginReady || p.GetState() == protocol.PluginRunning)
	})
	return r
}

func waitUntil(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestMakoGitAutoFixBackgroundWithoutWatchedBlockAndRestart(t *testing.T) {
	repoPath := t.TempDir()
	dataDir := filepath.Join(t.TempDir(), "plugin-data")
	fg := &fakeGitScenarioHost{
		status: &protocol.GitChanges{
			Root:     repoPath,
			Branch:   "feat/bg-watch",
			Branches: []string{"main", "feat/bg-watch"},
		},
		history: &protocol.GitHistory{
			Current:     "sha-bg-1",
			Fingerprint: "fp-bg-1",
			Commits:     []*protocol.GitCommit{{Hash: "sha-bg-1", Author: "Ada", Subject: "Initial"}},
		},
	}
	ff := &bgForgeHost{
		branch: &plugin.ForgeBranch{
			Forge:     "github",
			HasPR:     true,
			PRNumber:  41,
			PRTitle:   "Daemon Auto-fix",
			PRState:   "OPEN",
			PRChecks:  "success",
			Runs:      1,
			RunsState: "success",
			RunID:     7001,
			RunHead:   "sha-bg-1",
		},
		detail: &plugin.ForgePRDetail{
			Forge:   "github",
			Number:  41,
			Title:   "Daemon Auto-fix",
			State:   "OPEN",
			URL:     "https://github.com/org/repo/pull/41",
			Head:    "feat/bg-watch",
			Base:    "main",
			HeadOID: "sha-bg-1",
			Viewer:  "ada",
			Author:  "ada",
			Checks:  "success",
			CheckItems: []plugin.ForgeCheck{
				{Name: "unit", Workflow: "CI", Status: "completed", Conclusion: "success"},
			},
		},
		logs: &plugin.ForgeFailedLogs{Logs: "FAIL: TestBackgroundWatch", Workflow: "CI"},
	}
	fa := &bgAutoFixAgents{
		fakeAutoFixAgents: fakeAutoFixAgents{
			sessions: []*protocol.SessionInfo{
				{Id: "sess-bg-1", Name: "Claude BG", Agent: "claude", Project: repoPath, State: protocol.StateRunning, Status: "idle"},
			},
		},
	}

	r := startBackgroundRig(t, dataDir, false, fg, ff, fa, "")
	scope := protocol.FolderScope(protocol.LocalScopeNode, repoPath)

	// 1. Open panel, enable Auto-fix while CI passes, then close the panel completely.
	w := r.watch(scope, "en", plugin.View{Standalone: false})
	tree := w.until("PR rendered", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "forge-autofix") != nil
	})
	r.sendEvent(scope, findByKeySuffix(tree, "forge-autofix").GetId(), protocol.UiTap, "", nil)
	w.until("Auto-fix watching", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		st := findByKeySuffix(n, "af-status")
		return st != nil && strings.Contains(st.GetText(), "watching CI and reviews")
	})

	// Close the Git panel — zero watched blocks remain.
	w.cancel()
	time.Sleep(80 * time.Millisecond)

	// 2. While NO panel is open, CI fails on a new commit -> background watcher dispatches within one poll interval.
	ff.mu.Lock()
	ff.branch.PRChecks = "failure"
	ff.branch.RunsState = "failure"
	ff.branch.RunID = 7002
	ff.branch.RunHead = "sha-bg-2"
	ff.detail.HeadOID = "sha-bg-2"
	ff.detail.Checks = "failure"
	ff.detail.CheckItems = []plugin.ForgeCheck{
		{Name: "unit", Workflow: "CI", Status: "completed", Conclusion: "failure"},
	}
	ff.mu.Unlock()

	waitUntil(t, 5*time.Second, "background CI fix dispatched with no watched block", func() bool {
		return fa.sentCount() >= 1
	})
	msg1 := fa.sentAt(t, 0)
	if !strings.Contains(msg1.text, "CI / unit") || !strings.Contains(msg1.text, "FAIL: TestBackgroundWatch") {
		t.Fatalf("background CI prompt missing failure/logs:\n%s", msg1.text)
	}
	waitUntil(t, 3*time.Second, "background notification delivered", func() bool {
		return len(fa.gotNotices()) >= 1
	})
	notice := fa.gotNotices()[0]
	if notice.sessionID != "sess-bg-1" || !strings.Contains(notice.body, "#41") {
		t.Fatalf("unexpected background notice: %+v", notice)
	}

	// 3. Session finishes its turn with no panel open; a new review comment arrives and triggers a background fix.
	r.m.SessionsChanged(fa.listSessions())
	fa.setStatus("sess-bg-1", "idle")
	r.m.SessionsChanged(fa.listSessions())
	ff.mu.Lock()
	ff.detail.Comments = append(ff.detail.Comments, plugin.ForgeComment{
		Author: "reviewer", Association: "MEMBER", Body: "Please handle empty input.", Time: "2026-11-28T05:00:00Z", Review: "COMMENTED", Path: "main.go", Line: 12,
	})
	ff.mu.Unlock()

	waitUntil(t, 5*time.Second, "background review comment fix dispatched with no watched block", func() bool {
		return fa.sentCount() >= 2
	})
	msg2 := fa.sentAt(t, 1)
	if !strings.Contains(msg2.text, "Please handle empty input.") || strings.Contains(msg2.text, "CI / unit") {
		t.Fatalf("background review prompt unexpected:\n%s", msg2.text)
	}

	// 4. Re-open panel: visibility shows last background check and updated daemon copy, and sends NO duplicate fix.
	w2 := r.watch(scope, "en", plugin.View{Standalone: false})
	tree2 := w2.until("panel shows background check visibility", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		bg := findByKeySuffix(n, "af-bg-check")
		return bg != nil && strings.Contains(bg.GetText(), "Background check")
	})
	r.sendEvent(scope, findByKeySuffix(tree2, "af-settings").GetId(), protocol.UiTap, "", nil)
	w2.until("dialog shows updated non-pausing and daemon copy", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		desc := findByKeySuffix(n, "af-desc")
		note := findByKeySuffix(n, "af-daemon-note")
		return desc != nil && strings.Contains(desc.GetText(), "Closing the Git panel does not pause Auto-fix") &&
			note != nil && strings.Contains(note.GetText(), "embedded daemon")
	})
	w2.cancel()
	if n := fa.sentCount(); n != 2 {
		t.Fatalf("reopening panel caused duplicate dispatch: sent=%d", n)
	}

	// 5. Finish msg2's turn, then simulate full makod restart (fresh Manager on same dataDir)
	// with NO window ever opened!
	r.m.SessionsChanged(fa.listSessions())
	fa.setStatus("sess-bg-1", "idle")
	r.m.SessionsChanged(fa.listSessions())
	time.Sleep(120 * time.Millisecond)

	r.cancel()
	<-r.done

	ff.mu.Lock()
	ff.detail.Comments = append(ff.detail.Comments, plugin.ForgeComment{
		Author: "reviewer", Association: "MEMBER", Body: "Add a doc comment after restart.", Time: "2026-11-28T06:00:00Z", Review: "COMMENTED",
	})
	ff.mu.Unlock()

	r2 := startBackgroundRig(t, dataDir, false, fg, ff, fa, "")
	waitUntil(t, 5*time.Second, "background fix after daemon restart without opening panel", func() bool {
		return fa.sentCount() >= 3
	})
	msg3 := fa.sentAt(t, 2)
	if !strings.Contains(msg3.text, "Add a doc comment after restart.") {
		t.Fatalf("post-restart prompt unexpected:\n%s", msg3.text)
	}

	// 6. Merge the PR -> background poll detects MERGED, turns Auto-fix off, deletes background.json, and stops polling!
	r2.m.SessionsChanged(fa.listSessions())
	fa.setStatus("sess-bg-1", "idle")
	r2.m.SessionsChanged(fa.listSessions())
	ff.mu.Lock()
	ff.branch.PRState = "MERGED"
	ff.detail.State = "MERGED"
	ff.mu.Unlock()

	bgFile := filepath.Join(dataDir, "mako-git", "background.json")
	waitUntil(t, 5*time.Second, "background schedule cleared after PR merge", func() bool {
		_, err := os.Stat(bgFile)
		return os.IsNotExist(err)
	})
	callsAfterMerge := ff.calls()
	time.Sleep(300 * time.Millisecond)
	if after := ff.calls(); after != callsAfterMerge {
		t.Fatalf("background polling continued after PR merged: before=%d after=%d", callsAfterMerge, after)
	}
}

func TestMakoGitAutoFixEmbeddedDaemonRunsWithPanelClosed(t *testing.T) {
	repoPath := t.TempDir()
	dataDir := filepath.Join(t.TempDir(), "plugin-data")
	fg := &fakeGitScenarioHost{
		status: &protocol.GitChanges{
			Root:     repoPath,
			Branch:   "feat/embedded",
			Branches: []string{"main", "feat/embedded"},
		},
		history: &protocol.GitHistory{
			Current:     "emb-1",
			Fingerprint: "fp-emb-1",
			Commits:     []*protocol.GitCommit{{Hash: "emb-1", Author: "Ada", Subject: "Embedded test"}},
		},
	}
	ff := &bgForgeHost{
		branch: &plugin.ForgeBranch{
			Forge:     "github",
			HasPR:     true,
			PRNumber:  52,
			PRTitle:   "Embedded PR",
			PRState:   "OPEN",
			PRChecks:  "success",
			Runs:      1,
			RunsState: "success",
			RunID:     8101,
			RunHead:   "emb-1",
		},
		detail: &plugin.ForgePRDetail{
			Forge:   "github",
			Number:  52,
			Title:   "Embedded PR",
			State:   "OPEN",
			Head:    "feat/embedded",
			Base:    "main",
			HeadOID: "emb-1",
			Viewer:  "ada",
			Author:  "ada",
			Checks:  "success",
			CheckItems: []plugin.ForgeCheck{
				{Name: "test", Workflow: "CI", Status: "completed", Conclusion: "success"},
			},
		},
	}
	fa := &bgAutoFixAgents{
		fakeAutoFixAgents: fakeAutoFixAgents{
			sessions: []*protocol.SessionInfo{
				{Id: "sess-emb", Name: "Claude Emb", Agent: "claude", Project: repoPath, State: protocol.StateRunning, Status: "idle"},
			},
		},
	}

	r := startBackgroundRig(t, dataDir, true, fg, ff, fa, "")
	scope := protocol.FolderScope(protocol.LocalScopeNode, repoPath)

	w := r.watch(scope, "en", plugin.View{Standalone: false})
	tree := w.until("embedded PR loaded", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "forge-autofix") != nil && findByKeySuffix(n, "op-autofix") != nil
	})
	// Verify dialog explicitly tells the user embedded daemon stops with the app.
	r.sendEvent(scope, findByKeySuffix(tree, "op-autofix").GetId(), protocol.UiTap, "", nil)
	tree = w.until("embedded daemon notice rendered", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		note := findByKeySuffix(n, "af-daemon-note")
		return note != nil && strings.Contains(note.GetText(), "This app is using the embedded daemon")
	})
	r.sendEvent(scope, findByKeySuffix(tree, "af-enabled").GetId(), protocol.UiChange, "true", nil)
	r.sendEvent(scope, findByKeySuffix(tree, "dlg-save").GetId(), protocol.UiTap, "", nil)
	w.until("Auto-fix enabled in embedded daemon", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		st := findByKeySuffix(n, "af-status")
		return st != nil && strings.Contains(st.GetText(), "watching CI and reviews")
	})

	// Close the Git panel while the embedded daemon stays running.
	w.cancel()
	time.Sleep(60 * time.Millisecond)

	ff.mu.Lock()
	ff.detail.Comments = append(ff.detail.Comments, plugin.ForgeComment{
		Author: "reviewer", Association: "COLLABORATOR", Body: "Fix typo in README.", Time: "2026-11-28T07:00:00Z", Review: "COMMENTED",
	})
	ff.mu.Unlock()

	waitUntil(t, 5*time.Second, "embedded daemon dispatched Auto-fix with panel closed", func() bool {
		return fa.sentCount() == 1
	})
	if !strings.Contains(fa.sentAt(t, 0).text, "Fix typo in README.") {
		t.Fatalf("unexpected embedded daemon prompt:\n%s", fa.sentAt(t, 0).text)
	}
}

func TestMakoGitAutoFixOlderRecordStaysPanelDrivenUntilOpened(t *testing.T) {
	repoPath := t.TempDir()
	dataDir := filepath.Join(t.TempDir(), "plugin-data")
	scope := protocol.FolderScope(protocol.LocalScopeNode, repoPath)

	// Pre-populate an older v1 record lacking branch/node and with no autofix:index / background.json.
	pluginDataDir := filepath.Join(dataDir, "mako-git")
	if err := os.MkdirAll(pluginDataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	oldRec, _ := json.Marshal(map[string]any{
		"prNumber": 77,
		"scopeKey": scope,
		"enabled":  true,
		"phase":    "watching",
	})
	storeBytes, _ := json.Marshal(map[string]string{
		"@scope/" + scope + "@autofix:pr:77": string(oldRec),
	})
	if err := os.WriteFile(filepath.Join(pluginDataDir, "storage.json"), storeBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	fg := &fakeGitScenarioHost{
		status: &protocol.GitChanges{Root: repoPath, Branch: "legacy/pr", Branches: []string{"main", "legacy/pr"}},
		history: &protocol.GitHistory{
			Current: "leg-1", Fingerprint: "fp-leg-1",
			Commits: []*protocol.GitCommit{{Hash: "leg-1", Author: "Ada", Subject: "Legacy"}},
		},
	}
	ff := &bgForgeHost{
		branch: &plugin.ForgeBranch{Forge: "github", HasPR: true, PRNumber: 77, PRTitle: "Legacy PR", PRState: "OPEN", PRChecks: "success"},
		detail: &plugin.ForgePRDetail{
			Forge: "github", Number: 77, Title: "Legacy PR", State: "OPEN", Head: "legacy/pr", Base: "main", HeadOID: "leg-1", Viewer: "ada", Author: "ada", Checks: "success",
		},
	}
	fa := &bgAutoFixAgents{
		fakeAutoFixAgents: fakeAutoFixAgents{
			sessions: []*protocol.SessionInfo{
				{Id: "sess-leg", Name: "Claude Leg", Agent: "claude", Project: repoPath, State: protocol.StateRunning, Status: "idle"},
			},
		},
	}

	r := startBackgroundRig(t, dataDir, false, fg, ff, fa, "")
	// Before opening the panel, the older record stays panel-driven (zero background forge calls).
	time.Sleep(250 * time.Millisecond)
	if n := ff.calls(); n != 0 {
		t.Fatalf("legacy record without metadata polled in background: calls=%d", n)
	}

	// Opening the panel once upgrades the record with branch/node/root and activates background watching.
	w := r.watch(scope, "en", plugin.View{Standalone: false})
	w.until("legacy record loaded in panel", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		st := findByKeySuffix(n, "af-status")
		return st != nil && strings.Contains(st.GetText(), "watching CI and reviews")
	})
	w.cancel()
	time.Sleep(60 * time.Millisecond)

	ff.mu.Lock()
	ff.detail.Comments = append(ff.detail.Comments, plugin.ForgeComment{
		Author: "reviewer", Association: "MEMBER", Body: "Legacy PR comment after upgrade.", Time: "2026-11-28T08:00:00Z", Review: "COMMENTED",
	})
	ff.mu.Unlock()

	waitUntil(t, 5*time.Second, "upgraded legacy record dispatched in background", func() bool {
		return fa.sentCount() == 1
	})
}

func TestMakoGitAutoFixForgeErrorBackoffAndRecovery(t *testing.T) {
	repoPath := t.TempDir()
	dataDir := filepath.Join(t.TempDir(), "plugin-data")
	fg := &fakeGitScenarioHost{
		status: &protocol.GitChanges{Root: repoPath, Branch: "feat/backoff", Branches: []string{"main", "feat/backoff"}},
		history: &protocol.GitHistory{
			Current: "bo-1", Fingerprint: "fp-bo-1",
			Commits: []*protocol.GitCommit{{Hash: "bo-1", Author: "Ada", Subject: "Backoff"}},
		},
	}
	var callTimesMu sync.Mutex
	var callTimes []time.Time
	ff := &bgForgeHost{
		branch: &plugin.ForgeBranch{Forge: "github", HasPR: true, PRNumber: 63, PRTitle: "Backoff PR", PRState: "OPEN", PRChecks: "success"},
		detail: &plugin.ForgePRDetail{
			Forge: "github", Number: 63, Title: "Backoff PR", State: "OPEN", Head: "feat/backoff", Base: "main", HeadOID: "bo-1", Viewer: "ada", Author: "ada", Checks: "success",
		},
	}
	fa := &bgAutoFixAgents{
		fakeAutoFixAgents: fakeAutoFixAgents{
			sessions: []*protocol.SessionInfo{
				{Id: "sess-bo", Name: "Claude BO", Agent: "claude", Project: repoPath, State: protocol.StateRunning, Status: "idle"},
			},
		},
	}

	r := startBackgroundRig(t, dataDir, false, fg, ff, fa, "")
	scope := protocol.FolderScope(protocol.LocalScopeNode, repoPath)
	w := r.watch(scope, "en", plugin.View{Standalone: false})
	tree := w.until("PR loaded", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "forge-autofix") != nil
	})
	r.sendEvent(scope, findByKeySuffix(tree, "forge-autofix").GetId(), protocol.UiTap, "", nil)
	w.until("Auto-fix on", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		st := findByKeySuffix(n, "af-status")
		return st != nil && strings.Contains(st.GetText(), "watching CI and reviews")
	})
	w.cancel()
	time.Sleep(100 * time.Millisecond)

	// Switch forge to return 429 rate-limit errors for 2 calls, then recover with a failing check.
	var errCalls atomic.Int32
	ff.mu.Lock()
	ff.onDetail = func(_ context.Context, _ int) (*plugin.ForgePRDetail, error) {
		n := errCalls.Add(1)
		callTimesMu.Lock()
		callTimes = append(callTimes, time.Now())
		callTimesMu.Unlock()
		if n <= 2 {
			return nil, errors.New("HTTP 429 rate limit exceeded")
		}
		return &plugin.ForgePRDetail{
			Forge: "github", Number: 63, Title: "Backoff PR", State: "OPEN", Head: "feat/backoff", Base: "main", HeadOID: "bo-2", Viewer: "ada", Author: "ada", Checks: "failure",
			CheckItems: []plugin.ForgeCheck{{Name: "build", Workflow: "CI", Status: "completed", Conclusion: "failure"}},
		}, nil
	}
	ff.mu.Unlock()

	// Wait until recovery call succeeds and dispatches fix.
	waitUntil(t, 6*time.Second, "recovered after forge backoff and dispatched fix", func() bool {
		return fa.sentCount() == 1
	})

	callTimesMu.Lock()
	times := append([]time.Time(nil), callTimes...)
	callTimesMu.Unlock()
	if len(times) < 3 {
		t.Fatalf("expected at least 3 detail calls (2 errors + 1 recovery), got %d", len(times))
	}
	// Rate-limit error #1 backs off by 4x poll (4 * 80ms = 320ms), and error #2 backs off by 8x poll (640ms).
	gap1 := times[1].Sub(times[0])
	gap2 := times[2].Sub(times[1])
	if gap1 < 220*time.Millisecond {
		t.Fatalf("first backoff gap too short: %v (want >= 220ms)", gap1)
	}
	if gap2 < gap1 {
		t.Fatalf("backoff did not grow exponentially: gap1=%v gap2=%v", gap1, gap2)
	}
}

func TestMakoGitAutoFixShutdownDoesNotWaitOnStalledForgeOrBlockOtherPlugins(t *testing.T) {
	repoPath := t.TempDir()
	dataDir := filepath.Join(t.TempDir(), "plugin-data")
	pluginsDir := filepath.Join(t.TempDir(), "plugins")

	// Also install a second plugin to prove a stalled forge call in mako-git never blocks other plugins.
	peerDir := filepath.Join(pluginsDir, "healthy-peer")
	if err := os.MkdirAll(peerDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(peerDir, "plugin.toml"), []byte(`id = "healthy-peer"
version = "1.0.0"
publisher = "tester"
api = 1
entry = "main.js"
permissions = []

[[contributes.block]]
id = "status"
title = "Status"
slots = ["right"]
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(peerDir, "main.js"), []byte(`export default {
  activate(mako) {
    mako.blocks.register("status", {
      state: { ok: true },
      render: (s, ui) => ui.text("peer-alive", { key: "peer-text" }),
    });
  },
};
`), 0o600); err != nil {
		t.Fatal(err)
	}

	fg := &fakeGitScenarioHost{
		status: &protocol.GitChanges{Root: repoPath, Branch: "feat/stall", Branches: []string{"main", "feat/stall"}},
		history: &protocol.GitHistory{
			Current: "st-1", Fingerprint: "fp-st-1",
			Commits: []*protocol.GitCommit{{Hash: "st-1", Author: "Ada", Subject: "Stall"}},
		},
	}
	stalled := make(chan struct{})
	release := make(chan struct{})
	var stallOnce sync.Once
	var stallActive atomic.Bool
	ff := &bgForgeHost{
		branch: &plugin.ForgeBranch{Forge: "github", HasPR: true, PRNumber: 91, PRTitle: "Stall PR", PRState: "OPEN", PRChecks: "success"},
		detail: &plugin.ForgePRDetail{
			Forge: "github", Number: 91, Title: "Stall PR", State: "OPEN", Head: "feat/stall", Base: "main", HeadOID: "st-1", Checks: "success",
		},
	}
	ff.onDetail = func(_ context.Context, _ int) (*plugin.ForgePRDetail, error) {
		if !stallActive.Load() {
			return ff.detail, nil
		}
		stallOnce.Do(func() { close(stalled) })
		// Deliberately ignore ctx to simulate a completely hung network/subprocess call.
		<-release
		return &plugin.ForgePRDetail{
			Forge: "github", Number: 91, Title: "Stall PR", State: "OPEN", Head: "feat/stall", Base: "main", HeadOID: "st-2", Checks: "failure",
			CheckItems: []plugin.ForgeCheck{{Name: "ci", Workflow: "CI", Status: "completed", Conclusion: "failure"}},
		}, nil
	}
	fa := &bgAutoFixAgents{
		fakeAutoFixAgents: fakeAutoFixAgents{
			sessions: []*protocol.SessionInfo{
				{Id: "sess-st", Name: "Claude St", Agent: "claude", Project: repoPath, State: protocol.StateRunning, Status: "idle"},
			},
		},
	}

	r := startBackgroundRig(t, dataDir, false, fg, ff, fa, pluginsDir)
	scope := protocol.FolderScope(protocol.LocalScopeNode, repoPath)
	w := r.watch(scope, "en", plugin.View{Standalone: false})
	tree := w.until("PR loaded", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "forge-autofix") != nil
	})
	r.sendEvent(scope, findByKeySuffix(tree, "forge-autofix").GetId(), protocol.UiTap, "", nil)
	w.until("Auto-fix on", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		st := findByKeySuffix(n, "af-status")
		return st != nil && strings.Contains(st.GetText(), "watching CI and reviews")
	})
	w.cancel()

	// Stall the next background forge call.
	stallActive.Store(true)
	select {
	case <-stalled:
	case <-time.After(5 * time.Second):
		t.Fatal("background poll never entered stalled forge call")
	}

	// While mako-git is stalled on forge, the other plugin remains completely responsive.
	r.waitPlugin("healthy-peer", func(p *protocol.PluginInfo) bool {
		return p.GetState() == protocol.PluginReady || p.GetState() == protocol.PluginRunning
	})
	peerCtx, peerCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer peerCancel()
	peerRendered := make(chan struct{}, 1)
	go func() {
		_ = r.m.Watch(peerCtx, "plugin:healthy-peer/status", func(u *protocol.BlockUpdate) error {
			if u.GetTree() != nil && findByKindAndText(u.GetTree(), "text", "peer-alive") != nil {
				select {
				case peerRendered <- struct{}{}:
				default:
				}
				peerCancel()
			}
			return nil
		})
	}()
	select {
	case <-peerRendered:
	case <-time.After(3 * time.Second):
		t.Fatal("stalled forge call in mako-git blocked healthy-peer plugin")
	}

	// Shut down the daemon while the forge call is still stalled: must return promptly without waiting!
	shutStart := time.Now()
	r.cancel()
	select {
	case <-r.done:
		if elapsed := time.Since(shutStart); elapsed > 2*time.Second {
			t.Fatalf("shutdown took %v while forge stalled; want prompt return", elapsed)
		}
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("daemon shutdown hung waiting on stalled forge call")
	}

	// Release the hung forge goroutine after shutdown: zero fixes may start!
	close(release)
	time.Sleep(100 * time.Millisecond)
	if fa.sentCount() != 0 || fa.startedCount() != 0 {
		t.Fatalf("fix started after shutdown: sent=%d started=%d", fa.sentCount(), fa.startedCount())
	}
}

func TestMakoGitAutoFixMultiHostConcurrencyNoDuplicateProcessing(t *testing.T) {
	// Simulate two distinct hosts (hostA and hostB) in a mesh:
	// - hostB owns repoB locally.
	// - hostA views repoB as a peer folder (folder:host-b/<repoB>) AND has a forged peer
	//   entry injected into hostA's background.json/storage.json.
	// - Multiple concurrent panel watchers (local + relayed), refreshes, git watch events,
	//   session events, and background ticks race on hostB simultaneously.
	// Strictly verify:
	// 1. hostA NEVER polls or dispatches for hostB's repository.
	// 2. hostB dispatches EXACTLY ONCE for the CI failure and EXACTLY ONCE for the review comment.
	repoB := t.TempDir()
	dataA := filepath.Join(t.TempDir(), "data-a")
	dataB := filepath.Join(t.TempDir(), "data-b")
	peerScopeOnA := protocol.FolderScope("host-b", repoB)
	localScopeOnB := protocol.FolderScope(protocol.LocalScopeNode, repoB)

	// Inject a forged peer-node background schedule + storage record onto hostA to verify strict rejection.
	hostADir := filepath.Join(dataA, "mako-git")
	if err := os.MkdirAll(hostADir, 0o700); err != nil {
		t.Fatal(err)
	}
	forgedBg, _ := json.Marshal(map[string]any{"interval": 20, "scopes": []string{peerScopeOnA}})
	if err := os.WriteFile(filepath.Join(hostADir, "background.json"), forgedBg, 0o600); err != nil {
		t.Fatal(err)
	}
	forgedRec, _ := json.Marshal(map[string]any{
		"prNumber": 108, "scopeKey": peerScopeOnA, "node": "host-b", "folder": repoB, "root": repoB, "branch": "feat/race", "enabled": true, "phase": "watching",
	})
	forgedIdx, _ := json.Marshal([]map[string]any{{"scopeKey": peerScopeOnA, "prNumber": 108}})
	forgedStore, _ := json.Marshal(map[string]string{
		"autofix:index": string(forgedIdx),
		"@scope/" + peerScopeOnA + "@autofix:pr:108": string(forgedRec),
	})
	if err := os.WriteFile(filepath.Join(hostADir, "storage.json"), forgedStore, 0o600); err != nil {
		t.Fatal(err)
	}

	fgA := &fakeGitScenarioHost{
		status:  &protocol.GitChanges{Root: repoB, Branch: "feat/race", Branches: []string{"main", "feat/race"}},
		history: &protocol.GitHistory{Current: "rc-1", Fingerprint: "fp-rc-1", Commits: []*protocol.GitCommit{{Hash: "rc-1", Author: "Ada", Subject: "Race"}}},
	}
	ffA := &bgForgeHost{
		branch: &plugin.ForgeBranch{Forge: "github", HasPR: true, PRNumber: 108, PRTitle: "Race PR", PRState: "OPEN", PRChecks: "failure"},
		detail: &plugin.ForgePRDetail{
			Forge: "github", Number: 108, Title: "Race PR", State: "OPEN", Head: "feat/race", Base: "main", HeadOID: "rc-1", Viewer: "ada", Author: "ada", Checks: "failure",
			CheckItems: []plugin.ForgeCheck{{Name: "race-check", Workflow: "CI", Status: "completed", Conclusion: "failure"}},
		},
	}
	faA := &bgAutoFixAgents{
		fakeAutoFixAgents: fakeAutoFixAgents{
			sessions: []*protocol.SessionInfo{
				{Id: "sess-a", Name: "Claude A", Agent: "claude", Project: repoB, State: protocol.StateRunning, Status: "idle"},
			},
		},
	}

	fgB := &fakeGitScenarioHost{
		status:  &protocol.GitChanges{Root: repoB, Branch: "feat/race", Branches: []string{"main", "feat/race"}},
		history: &protocol.GitHistory{Current: "rc-1", Fingerprint: "fp-rc-1", Commits: []*protocol.GitCommit{{Hash: "rc-1", Author: "Ada", Subject: "Race"}}},
	}
	ffB := &bgForgeHost{
		branch: &plugin.ForgeBranch{
			Forge: "github", HasPR: true, PRNumber: 108, PRTitle: "Race PR", PRState: "OPEN",
			PRChecks: "failure", Runs: 1, RunsState: "failure", RunID: 9901, RunHead: "rc-1",
		},
		detail: &plugin.ForgePRDetail{
			Forge: "github", Number: 108, Title: "Race PR", State: "OPEN", Head: "feat/race", Base: "main", HeadOID: "rc-1", Viewer: "ada", Author: "ada", Checks: "failure",
			CheckItems: []plugin.ForgeCheck{{Name: "race-check", Workflow: "CI", Status: "completed", Conclusion: "failure"}},
		},
		logs: &plugin.ForgeFailedLogs{Logs: "DATA RACE detected", Workflow: "CI"},
	}
	faB := &bgAutoFixAgents{
		fakeAutoFixAgents: fakeAutoFixAgents{
			sessions: []*protocol.SessionInfo{
				{Id: "sess-b", Name: "Claude B", Agent: "claude", Project: repoB, State: protocol.StateRunning, Status: "idle"},
			},
		},
	}

	hostA := startBackgroundRig(t, dataA, false, fgA, ffA, faA, "")
	hostB := startBackgroundRig(t, dataB, false, fgB, ffB, faB, "")

	// Open peer panel on hostA too — hostA must still NEVER dispatch Auto-fix for hostB's folder.
	wPeerA := hostA.watch(peerScopeOnA, "en", plugin.View{Standalone: false})
	wPeerA.until("hostA shows peer PR", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "forge-pr") != nil
	})

	// On hostB, open TWO panels concurrently (e.g., local desktop + relayed peer window),
	// enable Auto-fix, and storm rapid panel open/close + refreshes + git watch events while
	// background ticks run.
	wB1 := hostB.watch(localScopeOnB, "en", plugin.View{Standalone: false})
	wB2 := hostB.watch(localScopeOnB, "en", plugin.View{Standalone: true})
	treeB1 := wB1.until("hostB panel 1 ready", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "forge-autofix") != nil
	})
	wB2.until("hostB panel 2 ready", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "forge-autofix") != nil
	})

	hostB.sendEvent(localScopeOnB, findByKeySuffix(treeB1, "forge-autofix").GetId(), protocol.UiTap, "", nil)
	waitUntil(t, 5*time.Second, "hostB dispatched CI fix once", func() bool {
		return faB.sentCount() >= 1
	})

	// Hammer hostB concurrently: open/close transient panels, fire git watch, and send refreshes.
	var stormWG sync.WaitGroup
	for i := range 4 {
		stormWG.Add(1)
		go func(idx int) {
			defer stormWG.Done()
			for range 3 {
				tw := hostB.watch(localScopeOnB, "en", plugin.View{Instance: fmt.Sprintf("tab-%d", idx)})
				time.Sleep(30 * time.Millisecond)
				fgB.fireWatch()
				tw.cancel()
			}
		}(i)
	}
	wB1.cancel()
	wB2.cancel()
	stormWG.Wait()
	time.Sleep(250 * time.Millisecond)

	if n := faB.sentCount(); n != 1 {
		t.Fatalf("hostB duplicate CI dispatches under concurrent panel/background storm: sent=%d (want 1)", n)
	}

	// Finish CI session, inject ONE review comment, and open/close panels concurrently again.
	hostB.m.SessionsChanged(faB.listSessions())
	faB.setStatus("sess-b", "idle")
	hostB.m.SessionsChanged(faB.listSessions())
	ffB.mu.Lock()
	ffB.detail.Comments = append(ffB.detail.Comments, plugin.ForgeComment{
		Author: "reviewer", Association: "MEMBER", Body: "Deduplicate across panel and background.", Time: "2026-11-28T09:00:00Z", Review: "COMMENTED",
	})
	ffB.mu.Unlock()

	var revWG sync.WaitGroup
	for i := range 3 {
		revWG.Add(1)
		go func(idx int) {
			defer revWG.Done()
			tw := hostB.watch(localScopeOnB, "en", plugin.View{Instance: fmt.Sprintf("rev-%d", idx)})
			time.Sleep(60 * time.Millisecond)
			tw.cancel()
		}(i)
	}
	waitUntil(t, 5*time.Second, "hostB dispatched review fix once", func() bool {
		return faB.sentCount() >= 2
	})
	revWG.Wait()
	time.Sleep(250 * time.Millisecond)

	if n := faB.sentCount(); n != 2 {
		t.Fatalf("hostB duplicate review dispatches under concurrent storm: sent=%d (want 2)", n)
	}
	// Strictly assert hostA NEVER polled PR detail or dispatched anything for hostB's folder.
	if ffA.calls() != 0 || faA.sentCount() != 0 || faA.startedCount() != 0 {
		t.Fatalf("hostA processed peer host's PR: detailCalls=%d sent=%d started=%d", ffA.calls(), faA.sentCount(), faA.startedCount())
	}
	wPeerA.cancel()
}

func TestMakoGitAutoFixDisableStopsBackgroundPollAndSameRepoSubdirDedup(t *testing.T) {
	repoPath := t.TempDir()
	subDir := filepath.Join(repoPath, "pkg")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dataDir := filepath.Join(t.TempDir(), "plugin-data")
	fg := &fakeGitScenarioHost{
		status:  &protocol.GitChanges{Root: repoPath, Branch: "feat/sub", Branches: []string{"main", "feat/sub"}},
		history: &protocol.GitHistory{Current: "sub-1", Fingerprint: "fp-sub-1", Commits: []*protocol.GitCommit{{Hash: "sub-1", Author: "Ada", Subject: "Subdir"}}},
	}
	ff := &bgForgeHost{
		branch: &plugin.ForgeBranch{Forge: "github", HasPR: true, PRNumber: 121, PRTitle: "Subdir PR", PRState: "OPEN", PRChecks: "success"},
		detail: &plugin.ForgePRDetail{
			Forge: "github", Number: 121, Title: "Subdir PR", State: "OPEN", Head: "feat/sub", Base: "main", HeadOID: "sub-1", Viewer: "ada", Author: "ada", Checks: "success",
		},
	}
	fa := &bgAutoFixAgents{
		fakeAutoFixAgents: fakeAutoFixAgents{
			sessions: []*protocol.SessionInfo{
				{Id: "sess-sub", Name: "Claude Sub", Agent: "claude", Project: repoPath, State: protocol.StateRunning, Status: "idle"},
			},
		},
	}

	r := startBackgroundRig(t, dataDir, false, fg, ff, fa, "")
	rootScope := protocol.FolderScope(protocol.LocalScopeNode, repoPath)
	subScope := protocol.FolderScope(protocol.LocalScopeNode, subDir)

	// Open panels for BOTH repo root and subdirectory of the same repo, enable Auto-fix on root,
	// then close both and ensure background polling runs cleanly and stops when disabled.
	wRoot := r.watch(rootScope, "en", plugin.View{Standalone: false})
	treeRoot := wRoot.until("root PR loaded", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "forge-autofix") != nil
	})
	wSub := r.watch(subScope, "en", plugin.View{Standalone: false})
	treeSub := wSub.until("sub PR loaded", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "forge-autofix") != nil
	})
	r.sendEvent(rootScope, findByKeySuffix(treeRoot, "forge-autofix").GetId(), protocol.UiTap, "", nil)
	r.sendEvent(subScope, findByKeySuffix(treeSub, "forge-autofix").GetId(), protocol.UiTap, "", nil)
	wRoot.until("root Auto-fix on", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "af-off") != nil
	})
	wSub.until("sub Auto-fix on", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "af-off") != nil
	})
	wRoot.cancel()
	wSub.cancel()
	time.Sleep(60 * time.Millisecond)

	// Trigger a CI failure: even though two folder scopes point to the same repo root & PR #121,
	// background tick deduplicates by repo root + PR and dispatches strictly once.
	ff.mu.Lock()
	ff.detail.HeadOID = "sub-2"
	ff.detail.Checks = "failure"
	ff.detail.CheckItems = []plugin.ForgeCheck{{Name: "vet", Workflow: "CI", Status: "completed", Conclusion: "failure"}}
	ff.mu.Unlock()

	waitUntil(t, 5*time.Second, "single fix dispatched for shared repo root", func() bool {
		return fa.sentCount() >= 1
	})
	time.Sleep(250 * time.Millisecond)
	if n := fa.sentCount(); n != 1 {
		t.Fatalf("duplicate dispatch across root and subdir scopes of same repo: sent=%d (want 1)", n)
	}

	// Reopen the subdir panel while the session is idle/done: sibling propagation must ensure
	// the subdir panel does NOT re-dispatch the already-handled CI failure.
	r.m.SessionsChanged(fa.listSessions())
	fa.setStatus("sess-sub", "idle")
	r.m.SessionsChanged(fa.listSessions())
	wSubCheck := r.watch(subScope, "en", plugin.View{Standalone: false})
	wSubCheck.until("subdir panel reflects no duplicate fix", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "af-off") != nil
	})
	wSubCheck.cancel()
	time.Sleep(150 * time.Millisecond)
	if n := fa.sentCount(); n != 1 {
		t.Fatalf("reopening subdir panel duplicated CI fix: sent=%d (want 1)", n)
	}

	// Reopen root panel and turn Auto-fix OFF -> sibling propagation disables subScope
	// as well, background.json disappears immediately, and background polls stop.
	wRoot2 := r.watch(rootScope, "en", plugin.View{Standalone: false})
	tR2 := wRoot2.until("root af-off", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "af-off") != nil
	})
	r.sendEvent(rootScope, findByKeySuffix(tR2, "af-off").GetId(), protocol.UiTap, "", nil)
	wRoot2.until("root af disabled", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "af-strip") == nil
	})
	wRoot2.cancel()

	bgFile := filepath.Join(dataDir, "mako-git", "background.json")
	waitUntil(t, 3*time.Second, "background.json deleted after disabling root Auto-fix", func() bool {
		_, err := os.Stat(bgFile)
		return os.IsNotExist(err)
	})

	// Reopening subScope confirms the sibling record was disabled too.
	wSub2 := r.watch(subScope, "en", plugin.View{Standalone: false})
	wSub2.until("sub af already disabled via sibling propagation", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "forge-autofix") != nil && findByKeySuffix(n, "af-strip") == nil
	})
	wSub2.cancel()
	before := ff.calls()
	time.Sleep(300 * time.Millisecond)
	if after := ff.calls(); after != before {
		t.Fatalf("background polling continued after turning Auto-fix off: before=%d after=%d", before, after)
	}
}

func TestMakoGitBackgroundVerifiesCheckedOutBranchAndPrunesUnavailableRepo(t *testing.T) {
	repoPath := t.TempDir()
	dataDir := filepath.Join(t.TempDir(), "plugin-data")
	fg := &fakeGitScenarioHost{
		status: &protocol.GitChanges{
			Root:     repoPath,
			Branch:   "feat/pr-41",
			Branches: []string{"main", "feat/pr-41"},
		},
		history: &protocol.GitHistory{
			Current:     "sha-br-1",
			Fingerprint: "fp-br-1",
			Commits:     []*protocol.GitCommit{{Hash: "sha-br-1", Author: "Ada", Subject: "Initial"}},
		},
	}
	ff := &bgForgeHost{
		branch: &plugin.ForgeBranch{
			Forge: "github", HasPR: true, PRNumber: 41, PRTitle: "Branch check", PRState: "OPEN",
			PRChecks: "success", Runs: 1, RunsState: "success", RunID: 9001, RunHead: "sha-br-1",
		},
		detail: &plugin.ForgePRDetail{
			Forge: "github", Number: 41, Title: "Branch check", State: "OPEN",
			Head: "feat/pr-41", Base: "main", HeadOID: "sha-br-1", Viewer: "ada", Author: "ada", Checks: "success",
			CheckItems: []plugin.ForgeCheck{{Name: "unit", Workflow: "CI", Status: "completed", Conclusion: "success"}},
		},
	}
	fa := &bgAutoFixAgents{
		fakeAutoFixAgents: fakeAutoFixAgents{
			sessions: []*protocol.SessionInfo{
				{Id: "sess-br", Name: "Claude", Agent: "claude", Project: repoPath, State: protocol.StateRunning, Status: "idle"},
			},
		},
	}

	r := startBackgroundRig(t, dataDir, false, fg, ff, fa, "")
	scope := protocol.FolderScope(protocol.LocalScopeNode, repoPath)

	// Enable Auto-fix on feat/pr-41, then close the panel.
	w := r.watch(scope, "en", plugin.View{Standalone: false})
	tree := w.until("PR rendered", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "forge-autofix") != nil
	})
	r.sendEvent(scope, findByKeySuffix(tree, "forge-autofix").GetId(), protocol.UiTap, "", nil)
	w.until("Auto-fix on", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "af-off") != nil
	})
	w.cancel()
	time.Sleep(60 * time.Millisecond)

	// Fail CI on PR #41, BUT switch working tree to "main" (wrong branch).
	fg.mu.Lock()
	fg.status.Branch = "main"
	fg.mu.Unlock()
	ff.mu.Lock()
	ff.detail.HeadOID = "sha-br-2"
	ff.detail.Checks = "failure"
	ff.detail.CheckItems = []plugin.ForgeCheck{{Name: "unit", Workflow: "CI", Status: "completed", Conclusion: "failure"}}
	ff.mu.Unlock()

	callsBefore := ff.calls()
	time.Sleep(300 * time.Millisecond)
	if fa.sentCount() != 0 {
		t.Fatalf("background Auto-fix dispatched on wrong branch 'main': sent=%d", fa.sentCount())
	}
	if ff.calls() != callsBefore {
		t.Fatalf("background Auto-fix polled forge while on wrong branch: before=%d after=%d", callsBefore, ff.calls())
	}

	// Detached HEAD (7-char SHA not in Branches) must also be skipped without forge calls or dispatch.
	fg.mu.Lock()
	fg.status.Branch = "deadbee"
	fg.mu.Unlock()
	time.Sleep(250 * time.Millisecond)
	if fa.sentCount() != 0 || ff.calls() != callsBefore {
		t.Fatalf("background Auto-fix ran on detached HEAD: sent=%d forgeCalls=%d/%d", fa.sentCount(), callsBefore, ff.calls())
	}

	// Switching back to feat/pr-41 resumes polling and dispatches the fix.
	fg.mu.Lock()
	fg.status.Branch = "feat/pr-41"
	fg.mu.Unlock()
	waitUntil(t, 5*time.Second, "fix dispatched after switching back to PR branch", func() bool {
		return fa.sentCount() >= 1
	})

	// When the folder ceases to be a git repo, background tick prunes it and removes background.json.
	fg.mu.Lock()
	fg.status.NotRepo = true
	fg.status.Root = ""
	fg.mu.Unlock()
	bgFile := filepath.Join(dataDir, "mako-git", "background.json")
	waitUntil(t, 5*time.Second, "notRepo scope pruned from background.json", func() bool {
		_, err := os.Stat(bgFile)
		return os.IsNotExist(err)
	})
}

func TestMakoGitBackgroundSkipsYoloExternalPrAndRespectsGlobalCap(t *testing.T) {
	// Part 1: YOLO session in folder must never receive background prompts without allowYolo.
	repoYolo := t.TempDir()
	dataDir := filepath.Join(t.TempDir(), "plugin-data")
	fg := &fakeGitScenarioHost{
		status: &protocol.GitChanges{
			Root:     repoYolo,
			Branch:   "feat/yolo-guard",
			Branches: []string{"main", "feat/yolo-guard"},
		},
		history: &protocol.GitHistory{
			Current:     "sha-y1",
			Fingerprint: "fp-y1",
			Commits:     []*protocol.GitCommit{{Hash: "sha-y1", Author: "Ada", Subject: "Initial"}},
		},
	}
	ff := &bgForgeHost{
		branch: &plugin.ForgeBranch{
			Forge: "github", HasPR: true, PRNumber: 55, PRTitle: "YOLO test", PRState: "OPEN",
			PRAuthor: "ada", PRAssociation: "OWNER",
			PRChecks: "success", Runs: 1, RunsState: "success", RunID: 9101, RunHead: "sha-y1",
		},
		detail: &plugin.ForgePRDetail{
			Forge: "github", Number: 55, Title: "YOLO test", State: "OPEN",
			Head: "feat/yolo-guard", Base: "main", HeadOID: "sha-y1",
			Viewer: "ada", Author: "ada", Association: "OWNER", Checks: "success",
			CheckItems: []plugin.ForgeCheck{{Name: "test", Workflow: "CI", Status: "completed", Conclusion: "success"}},
		},
	}
	fa := &bgAutoFixAgents{
		fakeAutoFixAgents: fakeAutoFixAgents{
			sessions: []*protocol.SessionInfo{
				{Id: "sess-yolo", Name: "Claude YOLO", Agent: "claude", Project: repoYolo, State: protocol.StateRunning, Status: "idle"},
			},
		},
		yolo: map[string]bool{"sess-yolo": true},
	}

	r := startBackgroundRig(t, dataDir, false, fg, ff, fa, "")
	scope := protocol.FolderScope(protocol.LocalScopeNode, repoYolo)
	w := r.watch(scope, "en", plugin.View{Standalone: false})
	tree := w.until("PR rendered", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "forge-autofix") != nil
	})
	r.sendEvent(scope, findByKeySuffix(tree, "forge-autofix").GetId(), protocol.UiTap, "", nil)
	w.until("Auto-fix on", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "af-off") != nil
	})
	w.cancel()
	time.Sleep(60 * time.Millisecond)

	ff.mu.Lock()
	ff.detail.HeadOID = "sha-y2"
	ff.detail.Checks = "failure"
	ff.detail.CheckItems = []plugin.ForgeCheck{{Name: "test", Workflow: "CI", Status: "completed", Conclusion: "failure"}}
	ff.mu.Unlock()

	callsBefore := ff.calls()
	waitUntil(t, 4*time.Second, "background tick polled forge", func() bool {
		return ff.calls() > callsBefore
	})
	time.Sleep(200 * time.Millisecond)
	if fa.sentCount() != 0 || fa.startedCount() != 0 {
		t.Fatalf("background Auto-fix dispatched to YOLO session or spawned unexpectedly: sent=%d started=%d", fa.sentCount(), fa.startedCount())
	}

	// Part 2: autofix_default must NOT auto-enable on external/fork PRs.
	repoExt := t.TempDir()
	fgExt := &fakeGitScenarioHost{
		status: &protocol.GitChanges{
			Root:     repoExt,
			Branch:   "feat/ext-pr",
			Branches: []string{"main", "feat/ext-pr"},
		},
		history: &protocol.GitHistory{
			Current:     "sha-e1",
			Fingerprint: "fp-e1",
			Commits:     []*protocol.GitCommit{{Hash: "sha-e1", Author: "Outsider", Subject: "Fork change"}},
		},
	}
	ffExt := &bgForgeHost{
		branch: &plugin.ForgeBranch{
			Forge: "github", HasPR: true, PRNumber: 77, PRTitle: "External fork PR", PRState: "OPEN",
			PRAuthor: "outsider", PRFork: true, PRAssociation: "CONTRIBUTOR",
			PRChecks: "failure", Runs: 1, RunsState: "failure", RunID: 9201, RunHead: "sha-e1",
		},
		detail: &plugin.ForgePRDetail{
			Forge: "github", Number: 77, Title: "External fork PR", State: "OPEN",
			Head: "feat/ext-pr", Base: "main", HeadOID: "sha-e1",
			Viewer: "ada", Author: "outsider", Fork: true, Association: "CONTRIBUTOR", Checks: "failure",
			CheckItems: []plugin.ForgeCheck{{Name: "test", Workflow: "CI", Status: "completed", Conclusion: "failure"}},
		},
	}
	faExt := &bgAutoFixAgents{
		fakeAutoFixAgents: fakeAutoFixAgents{
			sessions: []*protocol.SessionInfo{
				{Id: "sess-ext", Name: "Claude", Agent: "claude", Project: repoExt, State: protocol.StateRunning, Status: "idle"},
			},
		},
	}
	extData := filepath.Join(t.TempDir(), "plugin-data-ext")
	rExt := startBackgroundRig(t, extData, false, fgExt, ffExt, faExt, "")
	if _, err := rExt.m.Act(context.Background(), &protocol.PluginAction{
		PluginId: "mako-git", Op: protocol.PluginSet, Key: "autofix_default", Value: "true",
	}); err != nil {
		t.Fatal(err)
	}
	extScope := protocol.FolderScope(protocol.LocalScopeNode, repoExt)
	wExt := rExt.watch(extScope, "en", plugin.View{Standalone: false})
	treeExt := wExt.until("external PR rendered", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "forge-autofix") != nil
	})
	if findByKeySuffix(treeExt, "af-off") != nil {
		t.Fatal("autofix_default unexpectedly enabled Auto-fix on an external fork PR")
	}
	if faExt.sentCount() != 0 {
		t.Fatalf("external fork PR dispatched prompt: sent=%d", faExt.sentCount())
	}
	wExt.cancel()

	// Part 3: Global PR cap (MAX_BACKGROUND_PRS = 16) blocks enabling a 17th PR.
	capData := filepath.Join(t.TempDir(), "plugin-data-cap")
	capRepo := t.TempDir()
	capScope := protocol.FolderScope(protocol.LocalScopeNode, capRepo)
	// Pre-populate storage.json with 16 active background PR records in autofix:index.
	type indexItem struct {
		ScopeKey string `json:"scopeKey"`
		PrNumber int    `json:"prNumber"`
	}
	idxList := make([]indexItem, 0, 16)
	storageMap := map[string]string{}
	for i := 1; i <= 16; i++ {
		otherRepo := filepath.Join(t.TempDir(), fmt.Sprintf("repo-%d", i))
		otherScope := protocol.FolderScope(protocol.LocalScopeNode, otherRepo)
		idxList = append(idxList, indexItem{ScopeKey: otherScope, PrNumber: i})
		recJSON, _ := json.Marshal(map[string]any{
			"prNumber": i, "scopeKey": otherScope, "node": "local",
			"folder": otherRepo, "root": otherRepo, "branch": "feat/cap",
			"enabled": true, "configured": true,
		})
		storageMap["@scope/"+otherScope+"@autofix:pr:"+fmt.Sprint(i)] = string(recJSON)
	}
	idxRaw, _ := json.Marshal(idxList)
	storageMap["autofix:index"] = string(idxRaw)
	if err := os.MkdirAll(filepath.Join(capData, "mako-git"), 0o700); err != nil {
		t.Fatal(err)
	}
	storageRaw, _ := json.Marshal(storageMap)
	if err := os.WriteFile(filepath.Join(capData, "mako-git", "storage.json"), storageRaw, 0o600); err != nil {
		t.Fatal(err)
	}

	fgCap := &fakeGitScenarioHost{
		status:  &protocol.GitChanges{Root: capRepo, Branch: "feat/pr-17", Branches: []string{"main", "feat/pr-17"}},
		history: &protocol.GitHistory{Current: "sha-c17", Fingerprint: "fp-c17"},
	}
	ffCap := &bgForgeHost{
		branch: &plugin.ForgeBranch{Forge: "github", HasPR: true, PRNumber: 17, PRTitle: "17th PR", PRState: "OPEN"},
		detail: &plugin.ForgePRDetail{Forge: "github", Number: 17, Title: "17th PR", State: "OPEN", Head: "feat/pr-17", HeadOID: "sha-c17"},
	}
	rCap := startBackgroundRig(t, capData, false, fgCap, ffCap, &bgAutoFixAgents{}, "")
	wCap := rCap.watch(capScope, "en", plugin.View{Standalone: false})
	treeCap := wCap.until("17th PR rendered", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "forge-autofix") != nil
	})
	rCap.sendEvent(capScope, findByKeySuffix(treeCap, "forge-autofix").GetId(), protocol.UiTap, "", nil)
	wCap.until("cap limit note shown", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		note := findByKeySuffix(n, "note-text")
		return note != nil && strings.Contains(note.GetText(), "16")
	})
	wCap.cancel()
}

type multiRepoGitHost struct {
	mu    sync.Mutex
	repos map[string]*protocol.GitChanges
}

func (g *multiRepoGitHost) Allowed(t plugin.GitTarget) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	_, ok := g.repos[filepath.Clean(t.Path)]
	return ok
}

func (g *multiRepoGitHost) Status(_ context.Context, t plugin.GitTarget, _ string) (*protocol.GitChanges, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	st, ok := g.repos[filepath.Clean(t.Path)]
	if !ok {
		return &protocol.GitChanges{NotRepo: true}, nil
	}
	return st, nil
}

func (g *multiRepoGitHost) Log(_ context.Context, _ plugin.GitTarget, _ int, _ string) (*protocol.GitHistory, error) {
	return &protocol.GitHistory{Current: "sha-m1", Fingerprint: "fp-m1"}, nil
}
func (g *multiRepoGitHost) Show(_ context.Context, _ plugin.GitTarget, _ string) (*protocol.GitCommitInfo, error) {
	return &protocol.GitCommitInfo{}, nil
}
func (g *multiRepoGitHost) Run(_ context.Context, _ plugin.GitTarget, _ *protocol.GitRun, _ bool) (string, error) {
	return "", nil
}
func (g *multiRepoGitHost) Watch(ctx context.Context, _ plugin.GitTarget, _ func()) error {
	<-ctx.Done()
	return nil
}

type multiRepoForgeHost struct {
	mu      sync.Mutex
	delay   time.Duration
	prByDir map[string]int32
	polled  map[string]int
}

func (f *multiRepoForgeHost) BranchStatus(_ context.Context, t plugin.GitTarget, _ string) (*plugin.ForgeBranch, error) {
	f.mu.Lock()
	pr := f.prByDir[filepath.Clean(t.Path)]
	f.mu.Unlock()
	return &plugin.ForgeBranch{Forge: "github", HasPR: true, PRNumber: pr, PRTitle: fmt.Sprintf("PR #%d", pr), PRState: "OPEN"}, nil
}

func (f *multiRepoForgeHost) PullRequestDetail(ctx context.Context, t plugin.GitTarget, number int32) (*plugin.ForgePRDetail, error) {
	f.mu.Lock()
	delay := f.delay
	dir := filepath.Clean(t.Path)
	f.polled[dir]++
	f.mu.Unlock()
	if delay > 0 {
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return &plugin.ForgePRDetail{
		Forge: "github", Number: number, Title: fmt.Sprintf("PR #%d", number),
		State: "OPEN", Head: fmt.Sprintf("feat/pr-%d", number), Base: "main", HeadOID: "sha-m1", Viewer: "ada", Author: "ada", Checks: "success",
	}, nil
}

func (f *multiRepoForgeHost) FailedLogs(_ context.Context, _ plugin.GitTarget, _ int64, _ int32) (*plugin.ForgeFailedLogs, error) {
	return &plugin.ForgeFailedLogs{}, nil
}

func (f *multiRepoForgeHost) countFor(dir string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.polled[filepath.Clean(dir)]
}

func TestMakoGitBackgroundRoundRobinUnderWallBudgetAndSkipsWatchedScope(t *testing.T) {
	// 1. Open panel on repo0 must NOT be double-polled by background ticks while watched.
	// 2. Five enabled repos with slow forge responses must round-robin across ticks
	//    without exceeding Limits.Wall or killing mako-git.
	mg := &multiRepoGitHost{repos: map[string]*protocol.GitChanges{}}
	mf := &multiRepoForgeHost{delay: 0, prByDir: map[string]int32{}, polled: map[string]int{}}
	dirs := make([]string, 5)
	scopes := make([]string, 5)
	for i := range 5 {
		d := filepath.Join(t.TempDir(), fmt.Sprintf("rr-repo-%d", i))
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		branch := fmt.Sprintf("feat/pr-%d", i+1)
		dirs[i] = d
		scopes[i] = protocol.FolderScope(protocol.LocalScopeNode, d)
		mg.repos[d] = &protocol.GitChanges{Root: d, Branch: branch, Branches: []string{"main", branch}}
		mf.prByDir[d] = int32(i + 1)
	}

	dataDir := filepath.Join(t.TempDir(), "plugin-data")
	pluginsDir := filepath.Join(t.TempDir(), "plugins")
	if err := os.MkdirAll(pluginsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	logs := &syncBuffer{}
	fa := &bgAutoFixAgents{}
	m := plugin.New(plugin.Config{
		Dir:     pluginsDir,
		DataDir: dataDir,
		Poll:    30 * time.Millisecond,
		Log:     slog.New(slog.NewTextHandler(io.MultiWriter(logs), &slog.HandlerOptions{Level: slog.LevelDebug})),
		Limits: plugin.Limits{
			CPU:                10 * time.Second,
			Wall:               1500 * time.Millisecond, // Tight wall limit: round-robin + per-tick budget stay well inside it.
			Memory:             32 << 20,
			Updates:            20 * time.Millisecond,
			TickInterval:       25 * time.Millisecond,
			BackgroundInterval: 200 * time.Millisecond,
		},
		Bundled:  builtin.FS,
		Git:      mg,
		Forge:    mf,
		Agents:   fa,
		Sessions: fa.listSessions,
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); m.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	r := &testRig{t: t, m: m, cancel: cancel, done: done, logs: logs}
	r.waitPlugin("mako-git", func(p *protocol.PluginInfo) bool {
		return p.GetBundled() && (p.GetState() == protocol.PluginReady || p.GetState() == protocol.PluginRunning)
	})

	// Enable Auto-fix on all 5 repos while all 5 panels stay open so background ticks
	// do not race setup, then enable slow forge latency and close panels 1..4 (keeping panel 0 open).
	cancels := make([]func(), 5)
	for i := range 5 {
		w := r.watch(scopes[i], "en", plugin.View{Standalone: false})
		cancels[i] = w.cancel
		tree := w.until("PR rendered", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
			return findByKeySuffix(n, "forge-autofix") != nil
		})
		r.sendEvent(scopes[i], findByKeySuffix(tree, "forge-autofix").GetId(), protocol.UiTap, "", nil)
		w.until("Auto-fix on", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
			return findByKeySuffix(n, "af-off") != nil
		})
	}
	defer cancels[0]()

	// Snapshot counts before closing panels 1..4 and turning on slow forge delay.
	repo0Before := mf.countFor(dirs[0])
	initialCounts := make([]int, 5)
	for i := range 5 {
		initialCounts[i] = mf.countFor(dirs[i])
	}
	mf.mu.Lock()
	mf.delay = 120 * time.Millisecond
	mf.mu.Unlock()
	for i := 1; i < 5; i++ {
		cancels[i]()
	}

	// All 4 unwatched repos (dirs[1..4]) must be polled via round-robin across ticks.
	waitUntil(t, 8*time.Second, "all 4 unwatched repos round-robin polled", func() bool {
		for i := 1; i < 5; i++ {
			if mf.countFor(dirs[i]) <= initialCounts[i] {
				return false
			}
		}
		return true
	})

	// Watched repo 0 must NOT have been double-polled by background ticks while its panel remained open.
	if after := mf.countFor(dirs[0]); after != repo0Before {
		t.Fatalf("watched repo 0 was double-polled by background ticks: before=%d after=%d", repo0Before, after)
	}

	// mako-git must still be alive (never killed by errWall).
	r.waitPlugin("mako-git", func(p *protocol.PluginInfo) bool {
		return p.GetState() == protocol.PluginRunning || p.GetState() == protocol.PluginReady
	})
}

func TestMakoGitSiblingSyncForAgentStartedAndRefused(t *testing.T) {
	repoPath := t.TempDir()
	subDir := filepath.Join(repoPath, "pkg", "api")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dataDir := filepath.Join(t.TempDir(), "plugin-data")
	fg := &fakeGitScenarioHost{
		status: &protocol.GitChanges{
			Root:     repoPath,
			Branch:   "feat/sib-start",
			Branches: []string{"main", "feat/sib-start"},
		},
		history: &protocol.GitHistory{Current: "sha-s1", Fingerprint: "fp-s1"},
	}
	ff := &bgForgeHost{
		branch: &plugin.ForgeBranch{
			Forge: "github", HasPR: true, PRNumber: 122, PRTitle: "Sibling start sync", PRState: "OPEN",
			PRChecks: "failure", Runs: 1, RunsState: "failure", RunID: 9501, RunHead: "sha-s1",
		},
		detail: &plugin.ForgePRDetail{
			Forge: "github", Number: 122, Title: "Sibling start sync", State: "OPEN",
			Head: "feat/sib-start", Base: "main", HeadOID: "sha-s1", Viewer: "ada", Author: "ada", Checks: "failure",
			CheckItems: []plugin.ForgeCheck{{Name: "test", Workflow: "CI", Status: "completed", Conclusion: "failure"}},
		},
	}
	// No existing session so enabling triggers startAgent (which asks the user first).
	fa := &bgAutoFixAgents{}
	r := startBackgroundRig(t, dataDir, false, fg, ff, fa, "")
	rootScope := protocol.FolderScope(protocol.LocalScopeNode, repoPath)
	subScope := protocol.FolderScope(protocol.LocalScopeNode, subDir)

	wRoot := r.watch(rootScope, "en", plugin.View{Standalone: false})
	defer wRoot.cancel()
	wSub := r.watch(subScope, "en", plugin.View{Standalone: false})
	defer wSub.cancel()
	tRoot := wRoot.until("root PR rendered", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "forge-autofix") != nil
	})
	tSub := wSub.until("sub PR rendered", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "forge-autofix") != nil
	})

	// Enable on both scopes: root triggers startAgent ask.
	r.sendEvent(subScope, findByKeySuffix(tSub, "forge-autofix").GetId(), protocol.UiTap, "", nil)
	r.sendEvent(rootScope, findByKeySuffix(tRoot, "forge-autofix").GetId(), protocol.UiTap, "", nil)

	// Wait for the agent start ask to appear on mako-git, then refuse it.
	var askID string
	r.waitPlugin("mako-git", func(p *protocol.PluginInfo) bool {
		if a := p.GetAgentAsk(); a != nil && a.GetId() != "" {
			askID = a.GetId()
			return true
		}
		return false
	})
	if _, err := r.m.Act(context.Background(), &protocol.PluginAction{
		PluginId: "mako-git", Op: protocol.PluginDenyAgent, Key: askID,
	}); err != nil {
		t.Fatal(err)
	}

	// Both root and sub panels must reflect the refused/error state via sibling propagation.
	wRoot.until("root shows error after agentRefused", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		st := findByKeySuffix(n, "af-status")
		return st != nil && strings.Contains(st.GetText(), "needs attention")
	})
	wSub.until("sub shows error after agentRefused", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		st := findByKeySuffix(n, "af-status")
		return st != nil && strings.Contains(st.GetText(), "needs attention")
	})

	// Reset on root and allow the next start -> both root and sub must reflect fixing with active session.
	tRootErr := wRoot.until("root has af-reset", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "af-reset") != nil
	})
	r.sendEvent(rootScope, findByKeySuffix(tRootErr, "af-reset").GetId(), protocol.UiTap, "", nil)
	var askID2 string
	r.waitPlugin("mako-git", func(p *protocol.PluginInfo) bool {
		if a := p.GetAgentAsk(); a != nil && a.GetId() != "" && a.GetId() != askID {
			askID2 = a.GetId()
			return true
		}
		return false
	})
	if _, err := r.m.Act(context.Background(), &protocol.PluginAction{
		PluginId: "mako-git", Op: protocol.PluginAllowAgent, Key: askID2, Value: protocol.AgentOnce,
	}); err != nil {
		t.Fatal(err)
	}
	wRoot.until("root shows active session after agentStarted", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "af-session") != nil
	})
	wSub.until("sub shows active session after agentStarted", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "af-session") != nil
	})
}

func TestMakoGitAutoFixEmptyViewerFailsClosed(t *testing.T) {
	// Part A: autofix_default with empty viewer MUST fail closed: never enable,
	// never arm background.json, and never dispatch.
	repoDefault := t.TempDir()
	dataDefault := filepath.Join(t.TempDir(), "plugin-data-default")
	fgDefault := &fakeGitScenarioHost{
		status: &protocol.GitChanges{
			Root: repoDefault, Branch: "feat/no-viewer", Branches: []string{"main", "feat/no-viewer"},
		},
		history: &protocol.GitHistory{Current: "nv-1", Fingerprint: "fp-nv-1"},
	}
	ffDefault := &bgForgeHost{
		branch: &plugin.ForgeBranch{
			Forge: "gitea", HasPR: true, PRNumber: 81, PRTitle: "No viewer PR", PRState: "OPEN",
			PRAuthor: "ada", PRChecks: "failure", Runs: 1, RunsState: "failure", RunID: 4001, RunHead: "nv-1",
		},
		detail: &plugin.ForgePRDetail{
			Forge: "gitea", Number: 81, Title: "No viewer PR", State: "OPEN",
			Head: "feat/no-viewer", Base: "main", HeadOID: "nv-1",
			Viewer: "", Author: "ada", Checks: "failure",
			CheckItems: []plugin.ForgeCheck{{Name: "test", Workflow: "CI", Status: "completed", Conclusion: "failure"}},
		},
	}
	faDefault := &bgAutoFixAgents{
		fakeAutoFixAgents: fakeAutoFixAgents{
			sessions: []*protocol.SessionInfo{
				{Id: "sess-nv", Name: "Claude", Agent: "claude", Project: repoDefault, State: protocol.StateRunning, Status: "idle"},
			},
		},
	}
	rDef := startBackgroundRig(t, dataDefault, false, fgDefault, ffDefault, faDefault, "")
	if _, err := rDef.m.Act(context.Background(), &protocol.PluginAction{
		PluginId: "mako-git", Op: protocol.PluginSet, Key: "autofix_default", Value: "true",
	}); err != nil {
		t.Fatal(err)
	}
	scopeDef := protocol.FolderScope(protocol.LocalScopeNode, repoDefault)
	wDef := rDef.watch(scopeDef, "en", plugin.View{Standalone: false})
	treeDef := wDef.until("PR #81 rendered", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "forge-autofix") != nil
	})
	if findByKeySuffix(treeDef, "af-off") != nil {
		t.Fatal("autofix_default stayed enabled with empty viewer")
	}
	wDef.cancel()
	time.Sleep(200 * time.Millisecond)
	bgFileDef := filepath.Join(dataDefault, "mako-git", "background.json")
	if _, err := os.Stat(bgFileDef); !os.IsNotExist(err) {
		t.Fatalf("autofix_default armed background.json despite empty viewer: err=%v", err)
	}
	if faDefault.sentCount() != 0 || faDefault.startedCount() != 0 {
		t.Fatalf("autofix_default dispatched with empty viewer: sent=%d started=%d", faDefault.sentCount(), faDefault.startedCount())
	}

	// Part B: Manually enabled Auto-fix (anyAuthor=false) in background MUST fail
	// closed when viewer is empty and never dispatch unattended.
	repoBg := t.TempDir()
	dataBg := filepath.Join(t.TempDir(), "plugin-data-bg")
	fgBg := &fakeGitScenarioHost{
		status: &protocol.GitChanges{
			Root: repoBg, Branch: "feat/bg-no-viewer", Branches: []string{"main", "feat/bg-no-viewer"},
		},
		history: &protocol.GitHistory{Current: "bnv-1", Fingerprint: "fp-bnv-1"},
	}
	ffBg := &bgForgeHost{
		branch: &plugin.ForgeBranch{
			Forge: "gitea", HasPR: true, PRNumber: 82, PRTitle: "BG empty viewer", PRState: "OPEN",
			PRAuthor: "ada", PRChecks: "success", Runs: 1, RunsState: "success", RunID: 4002, RunHead: "bnv-1",
		},
		detail: &plugin.ForgePRDetail{
			Forge: "gitea", Number: 82, Title: "BG empty viewer", State: "OPEN",
			Head: "feat/bg-no-viewer", Base: "main", HeadOID: "bnv-1",
			Viewer: "", Author: "ada", Checks: "success",
			CheckItems: []plugin.ForgeCheck{{Name: "test", Workflow: "CI", Status: "completed", Conclusion: "success"}},
		},
	}
	faBg := &bgAutoFixAgents{
		fakeAutoFixAgents: fakeAutoFixAgents{
			sessions: []*protocol.SessionInfo{
				{Id: "sess-bnv", Name: "Claude", Agent: "claude", Project: repoBg, State: protocol.StateRunning, Status: "idle"},
			},
		},
	}
	rBg := startBackgroundRig(t, dataBg, false, fgBg, ffBg, faBg, "")
	scopeBg := protocol.FolderScope(protocol.LocalScopeNode, repoBg)
	wBg := rBg.watch(scopeBg, "en", plugin.View{Standalone: false})
	treeBg := wBg.until("PR #82 rendered", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "forge-autofix") != nil
	})
	rBg.sendEvent(scopeBg, findByKeySuffix(treeBg, "forge-autofix").GetId(), protocol.UiTap, "", nil)
	wBg.until("PR #82 Auto-fix on", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "af-off") != nil
	})
	wBg.cancel()
	time.Sleep(60 * time.Millisecond)

	ffBg.mu.Lock()
	ffBg.detail.HeadOID = "bnv-2"
	ffBg.detail.Checks = "failure"
	ffBg.detail.CheckItems = []plugin.ForgeCheck{{Name: "test", Workflow: "CI", Status: "completed", Conclusion: "failure"}}
	ffBg.mu.Unlock()

	callsBefore := ffBg.calls()
	waitUntil(t, 4*time.Second, "background tick polled PR #82 with empty viewer", func() bool {
		return ffBg.calls() > callsBefore
	})
	time.Sleep(200 * time.Millisecond)
	if faBg.sentCount() != 0 || faBg.startedCount() != 0 {
		t.Fatalf("unattended background run dispatched with empty viewer: sent=%d started=%d", faBg.sentCount(), faBg.startedCount())
	}
}

func TestMakoGitEvaluateOtherPRsUsesSecondaryPRAuthorship(t *testing.T) {
	ctx := t.Context()
	rt, err := qngg.New(qngg.Config{})
	if err != nil {
		t.Fatalf("qngg.New: %v", err)
	}
	defer rt.Close()

	for _, rel := range []string{"lib/state.js", "lib/autofix.js"} {
		loadMakoGitModule(ctx, t, rt, rel)
	}

	script := `
import { evaluateOtherPRs, loadAutoFixState } from "./lib/autofix.js";

const store = new Map();
const fakeMako = {
  storage: {
    getItem: async ({ scope, key }) => {
      const k = (scope || "") + "|" + key;
      return store.has(k) ? { found: true, value: store.get(k) } : { found: false };
    },
    setItem: async ({ scope, key, value }) => {
      store.set((scope || "") + "|" + key, value);
      return {};
    },
    deleteItem: async ({ scope, key }) => {
      store.delete((scope || "") + "|" + key);
      return {};
    },
  },
  settings: {
    getSetting: async () => ({ setting: { flag: true } }),
  },
  sessions: {
    listSessions: async () => ({ sessions: [] }),
    subscribe: async () => ({}),
    unsubscribe: async () => ({}),
  },
  forge: {
    pullRequestDetail: async ({ number }) => ({
      forge: "github",
      number,
      title: "PR #" + number,
      state: "OPEN",
      head: "feat/multi",
      base: "main",
      headOid: "sha-1",
      viewer: "ada",
      // Deliberately omit author/fork/association on detail so any bug inheriting
      // the primary PR's fields from s.forge would leak through here.
      author: "",
      fork: false,
      association: "",
      checks: "success",
      checkItems: [],
      comments: [],
    }),
  },
};

const scopeCtx = {
  scope: "folder",
  scopeKey: "folder:local/cmVwbw",
  node: "local",
  folder: "/repo",
  projectId: "proj-1",
  storage: {
    getItem: (key) => fakeMako.storage.getItem({ scope: "folder:local/cmVwbw", key }),
  },
  forge: fakeMako.forge,
};

// Primary PR #42 is authored by ada (OWNER, not a fork);
// Secondary PR #45 (which is primaryNumber here to trigger applyDefault on it too)
// is authored by outsider from a fork (CONTRIBUTOR).
const state = {
  status: { root: "/repo", node: "local", branch: "feat/multi", branches: ["main", "feat/multi"] },
  forge: {
    forge: "github",
    hasPr: true,
    prNumber: 42,
    prTitle: "Primary PR by ada",
    prState: "OPEN",
    prChecks: "success",
    prAuthor: "ada",
    prFork: false,
    prAssociation: "OWNER",
    primaryNumber: 45,
    prs: [
      { number: 42, title: "Primary PR by ada", state: "OPEN", checks: "success", author: "ada", fork: false, association: "OWNER" },
      { number: 45, title: "External fork PR", state: "OPEN", checks: "failure", author: "outsider", fork: true, association: "CONTRIBUTOR" },
    ],
  },
  autofix: null,
};

await evaluateOtherPRs(state, scopeCtx, fakeMako, { fresh: true });
const holder45 = { autofix: null };
const rec45 = await loadAutoFixState(holder45, scopeCtx, fakeMako, 45);
export default JSON.stringify({
  enabled: rec45.enabled,
  prAuthor: rec45.prAuthor,
  prFork: rec45.prFork,
  prAssociation: rec45.prAssociation,
});
`
	val, err := rt.Eval(ctx, "eval_other_prs_test.js", script, qngg.AsModule())
	if err != nil {
		t.Fatalf("Eval: %v", err)
	}
	defer val.Free()
	if val.IsPromise() {
		done, err := val.Await(ctx)
		if err != nil {
			t.Fatalf("Await: %v", err)
		}
		defer done.Free()
		val = done
	}
	raw := val.String()
	var got struct {
		Enabled       bool   `json:"enabled"`
		PRAuthor      string `json:"prAuthor"`
		PRFork        bool   `json:"prFork"`
		PRAssociation string `json:"prAssociation"`
	}
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatalf("unmarshal %q: %v", raw, err)
	}
	if got.Enabled {
		t.Fatalf("secondary external fork PR #45 was auto-enabled (inherited primary PR authorship!): %+v", got)
	}
	if got.PRAuthor != "outsider" || !got.PRFork || got.PRAssociation != "CONTRIBUTOR" {
		t.Fatalf("secondary PR #45 got wrong authorship metadata: %+v (want author=outsider fork=true assoc=CONTRIBUTOR)", got)
	}
}

// loadMakoGitModule loads the bundled mako-git module rel (named as its ESM
// imports name it, "lib/state.js") into rt. Its TypeScript source
// ("lib/state.ts") is read when there is one, compiled by qngg/typescript as
// the plugin runtime compiles it, and the JavaScript source otherwise, so the
// harness holds while modules move from .js to .ts. Either way the module is
// loaded under its .js name, so that the ".js" specifiers of the modules that
// import it resolve to it.
func loadMakoGitModule(ctx context.Context, t *testing.T, rt *qngg.Runtime, rel string) {
	t.Helper()
	base := strings.TrimSuffix(rel, ".js")
	for _, name := range []string{base + ".ts", base + ".js"} {
		src, err := fs.ReadFile(builtin.FS, "mako-git/"+name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		code, err := typescript.Transform(name, string(src))
		if err != nil {
			t.Fatalf("compile %s: %v", name, err)
		}
		if err := rt.LoadModule(ctx, rel, code); err != nil {
			t.Fatalf("load %s: %v", name, err)
		}
		return
	}
	t.Fatalf("mako-git has neither %s.ts nor %s.js", base, base)
}

type flakyWorktreeGitHost struct {
	*fakeGitScenarioHost
	errMu     sync.Mutex
	statusErr error
}

func (g *flakyWorktreeGitHost) WatchesWorkTree() bool { return true }

func (g *flakyWorktreeGitHost) Status(ctx context.Context, t plugin.GitTarget, base string) (*protocol.GitChanges, error) {
	g.errMu.Lock()
	err := g.statusErr
	g.errMu.Unlock()
	if err != nil {
		return nil, err
	}
	return g.fakeGitScenarioHost.Status(ctx, t, base)
}

func TestMakoGitBackgroundTransientGitErrorAndMidFetchBranchSwitch(t *testing.T) {
	repoPath := t.TempDir()
	dataDir := filepath.Join(t.TempDir(), "plugin-data")
	baseGit := &fakeGitScenarioHost{
		status: &protocol.GitChanges{
			Root:     repoPath,
			Branch:   "feat/recheck",
			Branches: []string{"main", "feat/recheck"},
		},
		history: &protocol.GitHistory{Current: "rc-1", Fingerprint: "fp-rc-1"},
	}
	fg := &flakyWorktreeGitHost{fakeGitScenarioHost: baseGit}
	ff := &bgForgeHost{
		branch: &plugin.ForgeBranch{
			Forge: "github", HasPR: true, PRNumber: 95, PRTitle: "Recheck PR", PRState: "OPEN",
			PRAuthor: "ada", PRChecks: "success", Runs: 1, RunsState: "success", RunID: 9501, RunHead: "rc-1",
		},
		detail: &plugin.ForgePRDetail{
			Forge: "github", Number: 95, Title: "Recheck PR", State: "OPEN",
			Head: "feat/recheck", Base: "main", HeadOID: "rc-1", Viewer: "ada", Author: "ada", Checks: "success",
			CheckItems: []plugin.ForgeCheck{{Name: "unit", Workflow: "CI", Status: "completed", Conclusion: "success"}},
		},
	}
	fa := &bgAutoFixAgents{
		fakeAutoFixAgents: fakeAutoFixAgents{
			sessions: []*protocol.SessionInfo{
				{Id: "sess-rc", Name: "Claude", Agent: "claude", Project: repoPath, State: protocol.StateRunning, Status: "idle"},
			},
		},
	}

	r := startBackgroundRig(t, dataDir, false, fg, ff, fa, "")
	scope := protocol.FolderScope(protocol.LocalScopeNode, repoPath)
	w := r.watch(scope, "en", plugin.View{Standalone: false})
	tree := w.until("PR #95 rendered", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "forge-autofix") != nil
	})
	r.sendEvent(scope, findByKeySuffix(tree, "forge-autofix").GetId(), protocol.UiTap, "", nil)
	w.until("PR #95 Auto-fix on", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "af-off") != nil
	})
	w.cancel()
	time.Sleep(60 * time.Millisecond)

	// 1. Transient "no such file" error from git.status MUST NOT disable Auto-fix or delete background.json,
	//    and must surface as "git error (...)" rather than "forge error".
	//    Keep statusErr active until after verifying persisted state and panel label so
	//    another background tick cannot race and overwrite lastBgResult before we check.
	fg.errMu.Lock()
	fg.statusErr = errors.New("lstat .git/index.lock: no such file or directory")
	fg.errMu.Unlock()

	storagePath := filepath.Join(dataDir, "mako-git", "storage.json")
	waitUntil(t, 4*time.Second, "storage.json records git_error while keeping enabled=true", func() bool {
		storeBytes, err := os.ReadFile(storagePath)
		if err != nil {
			return false
		}
		var storeMap map[string]string
		if err := json.Unmarshal(storeBytes, &storeMap); err != nil {
			return false
		}
		recRaw := storeMap["@scope/"+scope+"@autofix:pr:95"]
		return strings.Contains(recRaw, `"lastBgResult":"git_error"`) && strings.Contains(recRaw, `"enabled":true`)
	})

	bgFile := filepath.Join(dataDir, "mako-git", "background.json")
	if _, err := os.Stat(bgFile); err != nil {
		t.Fatalf("transient 'no such file' error wiped background.json: %v", err)
	}

	wCheck := r.watch(scope, "en", plugin.View{Standalone: false})
	wCheck.until("panel shows git error label", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		bg := findByKeySuffix(n, "af-bg-check")
		return bg != nil && strings.Contains(bg.GetText(), "git error (") && !strings.Contains(bg.GetText(), "forge error")
	})
	wCheck.cancel()
	time.Sleep(60 * time.Millisecond)

	fg.errMu.Lock()
	fg.statusErr = nil
	fg.errMu.Unlock()

	// 2. Branch switch DURING a multi-second pullRequestDetail forge call MUST abort
	//    before sendMessage/startAgent (and bypass gitCache via fresh: true + inBackground).
	var switched atomic.Bool
	ff.mu.Lock()
	ff.onDetail = func(_ context.Context, _ int) (*plugin.ForgePRDetail, error) {
		if switched.CompareAndSwap(false, true) {
			// User switches branch in the working tree while pullRequestDetail is in flight!
			baseGit.mu.Lock()
			baseGit.status.Branch = "main"
			baseGit.mu.Unlock()
		}
		return &plugin.ForgePRDetail{
			Forge: "github", Number: 95, Title: "Recheck PR", State: "OPEN",
			Head: "feat/recheck", Base: "main", HeadOID: "rc-2", Viewer: "ada", Author: "ada", Checks: "failure",
			CheckItems: []plugin.ForgeCheck{{Name: "unit", Workflow: "CI", Status: "completed", Conclusion: "failure"}},
		}, nil
	}
	ff.mu.Unlock()

	waitUntil(t, 4*time.Second, "mid-fetch branch switch hook ran", func() bool {
		return switched.Load()
	})
	time.Sleep(250 * time.Millisecond)
	if fa.sentCount() != 0 || fa.startedCount() != 0 {
		t.Fatalf("background Auto-fix dispatched despite branch switch during forge fetch: sent=%d started=%d",
			fa.sentCount(), fa.startedCount())
	}
}

func TestMakoGitAnyAuthorDoesNotBypassBackgroundPROwnership(t *testing.T) {
	cases := []struct {
		name   string
		detail plugin.ForgePRDetail
	}{
		{
			name: "fork PR",
			detail: plugin.ForgePRDetail{
				Forge: "github", Number: 111, Title: "Fork PR", State: "OPEN",
				Head: "feat/fork", Base: "main", HeadOID: "fk-2",
				Viewer: "ada", Author: "ada", Fork: true, Checks: "failure",
				CheckItems: []plugin.ForgeCheck{{Name: "test", Workflow: "CI", Status: "completed", Conclusion: "failure"}},
			},
		},
		{
			name: "non-author PR",
			detail: plugin.ForgePRDetail{
				Forge: "github", Number: 112, Title: "Other author PR", State: "OPEN",
				Head: "feat/other", Base: "main", HeadOID: "ot-2",
				Viewer: "ada", Author: "bob", Association: "MEMBER", Checks: "failure",
				CheckItems: []plugin.ForgeCheck{{Name: "test", Workflow: "CI", Status: "completed", Conclusion: "failure"}},
			},
		},
		{
			name: "empty viewer PR",
			detail: plugin.ForgePRDetail{
				Forge: "gitea", Number: 113, Title: "Empty viewer PR", State: "OPEN",
				Head: "feat/no-viewer", Base: "main", HeadOID: "nv-2",
				Viewer: "", Author: "ada", Checks: "failure",
				CheckItems: []plugin.ForgeCheck{{Name: "test", Workflow: "CI", Status: "completed", Conclusion: "failure"}},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := t.TempDir()
			dataDir := filepath.Join(t.TempDir(), "plugin-data")
			scope := protocol.FolderScope(protocol.LocalScopeNode, repo)
			fg := &fakeGitScenarioHost{
				status: &protocol.GitChanges{
					Root: repo, Branch: tc.detail.Head, Branches: []string{"main", tc.detail.Head},
				},
				history: &protocol.GitHistory{Current: "init-1", Fingerprint: "fp-init-1"},
			}
			// Pre-seed storage with Auto-fix enabled AND anyAuthor = true, plus background.json.
			pluginDir := filepath.Join(dataDir, "mako-git")
			if err := os.MkdirAll(pluginDir, 0o700); err != nil {
				t.Fatal(err)
			}
			recJSON, err := json.Marshal(map[string]any{
				"prNumber":    tc.detail.Number,
				"scopeKey":    scope,
				"node":        "local",
				"folder":      repo,
				"root":        repo,
				"branch":      tc.detail.Head,
				"localBranch": tc.detail.Head,
				"prHead":      tc.detail.Head,
				"forge":       tc.detail.Forge,
				"prTitle":     tc.detail.Title,
				"prAuthor":    tc.detail.Author,
				"prFork":      tc.detail.Fork,
				"enabled":     true,
				"configured":  true,
				"fixCi":       true,
				"fixReviews":  true,
				"anyAuthor":   true,
			})
			if err != nil {
				t.Fatal(err)
			}
			idxJSON, _ := json.Marshal([]map[string]any{{"scopeKey": scope, "prNumber": tc.detail.Number}})
			storeRaw, _ := json.Marshal(map[string]string{
				"autofix:index": string(idxJSON),
				fmt.Sprintf("@scope/%s@autofix:pr:%d", scope, tc.detail.Number): string(recJSON),
			})
			if err := os.WriteFile(filepath.Join(pluginDir, "storage.json"), storeRaw, 0o600); err != nil {
				t.Fatal(err)
			}
			bgRaw, _ := json.Marshal(map[string]any{"interval": 20, "scopes": []string{scope}})
			if err := os.WriteFile(filepath.Join(pluginDir, "background.json"), bgRaw, 0o600); err != nil {
				t.Fatal(err)
			}

			det := tc.detail
			ff := &bgForgeHost{
				branch: &plugin.ForgeBranch{
					Forge: det.Forge, HasPR: true, PRNumber: det.Number, PRTitle: det.Title, PRState: "OPEN",
					PRAuthor: det.Author, PRFork: det.Fork, PRChecks: "failure", Runs: 1, RunsState: "failure",
				},
				detail: &det,
			}
			fa := &bgAutoFixAgents{
				fakeAutoFixAgents: fakeAutoFixAgents{
					sessions: []*protocol.SessionInfo{
						{Id: "sess-aa", Name: "Claude", Agent: "claude", Project: repo, State: protocol.StateRunning, Status: "idle"},
					},
				},
			}
			_ = startBackgroundRig(t, dataDir, false, fg, ff, fa, "")

			waitUntil(t, 4*time.Second, "background tick polled PR with anyAuthor=true", func() bool {
				return ff.calls() >= 1
			})
			time.Sleep(200 * time.Millisecond)
			if fa.sentCount() != 0 || fa.startedCount() != 0 {
				t.Fatalf("%s: anyAuthor=true bypassed unattended PR ownership check: sent=%d started=%d",
					tc.name, fa.sentCount(), fa.startedCount())
			}
		})
	}
}

func TestMakoGitRenamedLocalTrackingBranchBackgroundAutoFix(t *testing.T) {
	repo := t.TempDir()
	dataDir := filepath.Join(t.TempDir(), "plugin-data")
	// Local checkout is "local-fix", tracking remote PR head "feat-pr".
	fg := &fakeGitScenarioHost{
		status: &protocol.GitChanges{
			Root: repo, Branch: "local-fix", Upstream: "origin/feat-pr",
			Branches: []string{"main", "local-fix"},
		},
		history: &protocol.GitHistory{Current: "rk-1", Fingerprint: "fp-rk-1"},
	}
	ff := &bgForgeHost{
		branch: &plugin.ForgeBranch{
			Forge: "github", HasPR: true, PRNumber: 121, PRTitle: "Renamed local branch PR", PRState: "OPEN",
			PRAuthor: "ada", PRChecks: "success", Runs: 1, RunsState: "success", RunID: 7101, RunHead: "rk-1",
		},
		detail: &plugin.ForgePRDetail{
			Forge: "github", Number: 121, Title: "Renamed local branch PR", State: "OPEN",
			Head: "feat-pr", Base: "main", HeadOID: "rk-1", Viewer: "ada", Author: "ada", Checks: "success",
			CheckItems: []plugin.ForgeCheck{{Name: "unit", Workflow: "CI", Status: "completed", Conclusion: "success"}},
		},
	}
	fa := &bgAutoFixAgents{
		fakeAutoFixAgents: fakeAutoFixAgents{
			// No live session: forces fallback startAgent so we can also verify ExpectedBranch == "local-fix"!
		},
	}

	r := startBackgroundRig(t, dataDir, false, fg, ff, fa, "")
	scope := protocol.FolderScope(protocol.LocalScopeNode, repo)
	w := r.watch(scope, "en", plugin.View{Standalone: false})
	tree := w.until("PR #121 rendered", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "forge-autofix") != nil
	})
	r.sendEvent(scope, findByKeySuffix(tree, "forge-autofix").GetId(), protocol.UiTap, "", nil)
	w.until("PR #121 Auto-fix on", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "af-off") != nil
	})
	w.cancel()
	time.Sleep(60 * time.Millisecond)

	// Verify stored record retained localBranch="local-fix" separately from prHead="feat-pr".
	storeBytes, err := os.ReadFile(filepath.Join(dataDir, "mako-git", "storage.json"))
	if err != nil {
		t.Fatal(err)
	}
	var storeMap map[string]string
	if err := json.Unmarshal(storeBytes, &storeMap); err != nil {
		t.Fatal(err)
	}
	recRaw := storeMap["@scope/"+scope+"@autofix:pr:121"]
	if !strings.Contains(recRaw, `"localBranch":"local-fix"`) || !strings.Contains(recRaw, `"prHead":"feat-pr"`) {
		t.Fatalf("expected localBranch=local-fix and prHead=feat-pr in record, got:\n%s", recRaw)
	}

	// Trigger a CI failure in background while still checked out on "local-fix" (NOT "feat-pr").
	ff.mu.Lock()
	ff.detail.HeadOID = "rk-2"
	ff.detail.Checks = "failure"
	ff.detail.CheckItems = []plugin.ForgeCheck{{Name: "unit", Workflow: "CI", Status: "completed", Conclusion: "failure"}}
	ff.mu.Unlock()

	var askID string
	waitUntil(t, 4*time.Second, "background Auto-fix asked to start agent for renamed local branch", func() bool {
		for _, p := range r.m.List() {
			if p.GetId() == "mako-git" && p.GetAgentAsk() != nil {
				askID = p.GetAgentAsk().GetId()
				return askID != ""
			}
		}
		return false
	})
	if _, err := r.m.Act(context.Background(), &protocol.PluginAction{
		PluginId: "mako-git", Op: protocol.PluginAllowAgent, Key: askID, Value: protocol.AgentOnce,
	}); err != nil {
		t.Fatal(err)
	}

	waitUntil(t, 4*time.Second, "background Auto-fix dispatched for renamed local branch", func() bool {
		return fa.startedCount() >= 1
	})
	fa.mu.Lock()
	gotStart := fa.started[0]
	fa.mu.Unlock()
	if gotStart.ExpectedBranch != "local-fix" {
		t.Fatalf("AgentStart.ExpectedBranch = %q, want local-fix", gotStart.ExpectedBranch)
	}
	if !gotStart.Background {
		t.Fatal("AgentStart.Background = false, want true")
	}
}

func TestMakoGitTransientEmptyViewerDoesNotSuppressAutoFixDefault(t *testing.T) {
	repo := t.TempDir()
	dataDir := filepath.Join(t.TempDir(), "plugin-data")
	fg := &fakeGitScenarioHost{
		status: &protocol.GitChanges{
			Root: repo, Branch: "feat/recover", Branches: []string{"main", "feat/recover"},
		},
		history: &protocol.GitHistory{Current: "tv-1", Fingerprint: "fp-tv-1"},
	}
	ff := &bgForgeHost{
		branch: &plugin.ForgeBranch{
			Forge: "gitea", HasPR: true, PRNumber: 131, PRTitle: "Transient viewer PR", PRState: "OPEN",
			PRAuthor: "ada", PRChecks: "failure", Runs: 1, RunsState: "failure", RunID: 8101, RunHead: "tv-1",
		},
		detail: &plugin.ForgePRDetail{
			Forge: "gitea", Number: 131, Title: "Transient viewer PR", State: "OPEN",
			Head: "feat/recover", Base: "main", HeadOID: "tv-1",
			Viewer: "", Author: "ada", Checks: "failure",
			CheckItems: []plugin.ForgeCheck{{Name: "unit", Workflow: "CI", Status: "completed", Conclusion: "failure"}},
		},
	}
	fa := &bgAutoFixAgents{
		fakeAutoFixAgents: fakeAutoFixAgents{
			sessions: []*protocol.SessionInfo{
				{Id: "sess-tv", Name: "Claude", Agent: "claude", Project: repo, State: protocol.StateRunning, Status: "idle"},
			},
		},
	}

	r := startBackgroundRig(t, dataDir, false, fg, ff, fa, "")
	if _, err := r.m.Act(context.Background(), &protocol.PluginAction{
		PluginId: "mako-git", Op: protocol.PluginSet, Key: "autofix_default", Value: "true",
	}); err != nil {
		t.Fatal(err)
	}

	// 1. First foreground load with empty viewer: must stay off, not arm background.json, not dispatch.
	scope := protocol.FolderScope(protocol.LocalScopeNode, repo)
	w1 := r.watch(scope, "en", plugin.View{Standalone: false})
	tree1 := w1.until("PR #131 rendered with empty viewer", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "forge-autofix") != nil
	})
	if findByKeySuffix(tree1, "af-off") != nil {
		t.Fatal("autofix_default stayed enabled while viewer was empty")
	}
	w1.cancel()
	time.Sleep(100 * time.Millisecond)
	bgFile := filepath.Join(dataDir, "mako-git", "background.json")
	if _, err := os.Stat(bgFile); !os.IsNotExist(err) {
		t.Fatalf("background.json armed while viewer was empty: err=%v", err)
	}
	if fa.sentCount() != 0 {
		t.Fatalf("dispatched while viewer was empty: sent=%d", fa.sentCount())
	}

	// 2. Identity recovers: viewer is now "ada". Reloads alone back off (no
	//    pullRequestDetail per reload while the viewer is unknown), but the
	//    next load that read the branch again (the user's Refresh here) MUST
	//    enable autofix_default, arm background.json, and dispatch!
	ff.mu.Lock()
	ff.detail.Viewer = "ada"
	ff.mu.Unlock()

	w2 := r.watch(scope, "en", plugin.View{Standalone: false})
	defer w2.cancel()
	tree2 := w2.until("PR #131 shown again", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "op-refresh") != nil
	})
	r.sendEvent(scope, findByKeySuffix(tree2, "op-refresh").GetId(), protocol.UiTap, "", nil)
	w2.until("autofix_default recovers once viewer is known", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "af-off") != nil
	})
	waitUntil(t, 4*time.Second, "background.json armed and fix dispatched after viewer recovery", func() bool {
		_, err := os.Stat(bgFile)
		return err == nil && fa.sentCount() >= 1
	})
}

func TestMakoGitNotRepoRequiresConsecutiveStrikesBeforePruning(t *testing.T) {
	repo := t.TempDir()
	dataDir := filepath.Join(t.TempDir(), "plugin-data")
	baseGit := &fakeGitScenarioHost{
		status: &protocol.GitChanges{
			Root: repo, Branch: "feat/strikes", Branches: []string{"main", "feat/strikes"},
		},
		history: &protocol.GitHistory{Current: "st-1", Fingerprint: "fp-st-1"},
	}

	// Control exact sequence of background git.status calls so we deterministically observe:
	//   call 1: transient notRepo=true  -> strike 1, skips WITHOUT pruning!
	//   call 2: valid repo              -> resets notRepoStrikes to 0!
	//   call 3: notRepo=true            -> strike 1 again, still NOT pruned!
	//   call 4+: notRepo=true           -> strike 2 -> permanently disables and prunes background.json!
	var bgStatusMode atomic.Int32 // 0 = valid, 1 = single transient notRepo, 2 = persistent notRepo
	var notRepoHits atomic.Int32
	var validAfterTransient atomic.Bool
	fg := &countingNotRepoGitHost{
		fakeGitScenarioHost: baseGit,
		onStatus: func(ctx context.Context, target plugin.GitTarget, base string) (*protocol.GitChanges, error) {
			switch bgStatusMode.Load() {
			case 1:
				if notRepoHits.Add(1) == 1 {
					return &protocol.GitChanges{NotRepo: true}, nil
				}
				validAfterTransient.Store(true)
			case 2:
				notRepoHits.Add(1)
				return &protocol.GitChanges{NotRepo: true}, nil
			}
			return baseGit.Status(ctx, target, base)
		},
	}
	ff := &bgForgeHost{
		branch: &plugin.ForgeBranch{
			Forge: "github", HasPR: true, PRNumber: 141, PRTitle: "Strikes PR", PRState: "OPEN",
			PRAuthor: "ada", PRChecks: "success", Runs: 1, RunsState: "success", RunID: 9101, RunHead: "st-1",
		},
		detail: &plugin.ForgePRDetail{
			Forge: "github", Number: 141, Title: "Strikes PR", State: "OPEN",
			Head: "feat/strikes", Base: "main", HeadOID: "st-1", Viewer: "ada", Author: "ada", Checks: "success",
			CheckItems: []plugin.ForgeCheck{{Name: "unit", Workflow: "CI", Status: "completed", Conclusion: "success"}},
		},
	}
	fa := &bgAutoFixAgents{
		fakeAutoFixAgents: fakeAutoFixAgents{
			sessions: []*protocol.SessionInfo{
				{Id: "sess-st", Name: "Claude", Agent: "claude", Project: repo, State: protocol.StateRunning, Status: "idle"},
			},
		},
	}

	r := startBackgroundRig(t, dataDir, false, fg, ff, fa, "")
	scope := protocol.FolderScope(protocol.LocalScopeNode, repo)
	w := r.watch(scope, "en", plugin.View{Standalone: false})
	tree := w.until("PR #141 rendered", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "forge-autofix") != nil
	})
	r.sendEvent(scope, findByKeySuffix(tree, "forge-autofix").GetId(), protocol.UiTap, "", nil)
	w.until("PR #141 Auto-fix on", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "af-off") != nil
	})
	w.cancel()
	time.Sleep(60 * time.Millisecond)

	// Phase 1: Single transient notRepo followed by valid repo status MUST NOT prune!
	bgStatusMode.Store(1)
	waitUntil(t, 4*time.Second, "transient notRepo hit and recovered with valid status", func() bool {
		return notRepoHits.Load() >= 1 && validAfterTransient.Load()
	})
	bgFile := filepath.Join(dataDir, "mako-git", "background.json")
	if _, err := os.Stat(bgFile); err != nil {
		t.Fatalf("single transient notRepo pruned background.json: %v", err)
	}
	if fa.sentCount() != 0 || fa.startedCount() != 0 {
		t.Fatalf("unexpected dispatch during notRepo phase: sent=%d started=%d", fa.sentCount(), fa.startedCount())
	}

	// Phase 2: Consecutive notRepo checks (>= 2) MUST disable and prune background.json cleanly.
	notRepoHits.Store(0)
	bgStatusMode.Store(2)
	waitUntil(t, 5*time.Second, "2 consecutive notRepo checks pruned background.json", func() bool {
		_, err := os.Stat(bgFile)
		return os.IsNotExist(err)
	})
	if n := notRepoHits.Load(); n < 2 {
		t.Fatalf("pruned after only %d notRepo check(s), want >= 2 consecutive strikes", n)
	}
}

type countingNotRepoGitHost struct {
	*fakeGitScenarioHost
	onStatus func(ctx context.Context, target plugin.GitTarget, base string) (*protocol.GitChanges, error)
}

func (g *countingNotRepoGitHost) Status(ctx context.Context, target plugin.GitTarget, base string) (*protocol.GitChanges, error) {
	return g.onStatus(ctx, target, base)
}

// failingAutoFixAgents fails each send with sendErr while it is set, and
// reports running agents so that starts hit the host's cap. It counts the
// sends and starts tried, the start's cap check being where the host asks.
type failingAutoFixAgents struct {
	*bgAutoFixAgents
	fmu        sync.Mutex
	sendErr    error
	running    int
	sendTries  int
	startTries int
}

func (a *failingAutoFixAgents) Send(pluginID, session, text string) (uint64, error) {
	a.fmu.Lock()
	a.sendTries++
	err := a.sendErr
	a.fmu.Unlock()
	if err != nil {
		return 0, err
	}
	return a.bgAutoFixAgents.Send(pluginID, session, text)
}

func (a *failingAutoFixAgents) Running(string) int {
	a.fmu.Lock()
	defer a.fmu.Unlock()
	a.startTries++
	return a.running
}

func (a *failingAutoFixAgents) tries() (sends, starts int) {
	a.fmu.Lock()
	defer a.fmu.Unlock()
	return a.sendTries, a.startTries
}

func (a *failingAutoFixAgents) set(sendErr error, running int) {
	a.fmu.Lock()
	defer a.fmu.Unlock()
	a.sendErr, a.running = sendErr, running
}

func claudeAsks() fakeAutoFixAsks {
	return fakeAutoFixAsks{choices: []plugin.AgentChoice{{Agent: "claude", Installed: true, Askable: true}}}
}

// autoFixFixture is a repository on branch with pull request pr, whose
// checks pass until failCI.
func autoFixFixture(t *testing.T, pr int32, branch string) (string, *fakeGitScenarioHost, *bgForgeHost) {
	t.Helper()
	repo := t.TempDir()
	fg := &fakeGitScenarioHost{
		status:  &protocol.GitChanges{Root: repo, Branch: branch, Branches: []string{"main", branch}},
		history: &protocol.GitHistory{Current: "h-1", Fingerprint: "fp-h-1"},
	}
	ff := &bgForgeHost{
		branch: &plugin.ForgeBranch{
			Forge: "github", HasPR: true, PRNumber: pr, PRTitle: fmt.Sprintf("PR %d", pr), PRState: "OPEN",
			PRAuthor: "ada", PRChecks: "success", Runs: 1, RunsState: "success", RunID: int64(pr) * 100, RunHead: "h-1",
		},
		detail: &plugin.ForgePRDetail{
			Forge: "github", Number: pr, Title: fmt.Sprintf("PR %d", pr), State: "OPEN",
			Head: branch, Base: "main", HeadOID: "h-1", Viewer: "ada", Author: "ada", Checks: "success",
			CheckItems: []plugin.ForgeCheck{{Name: "unit", Workflow: "CI", Status: "completed", Conclusion: "success"}},
		},
	}
	return repo, fg, ff
}

func failCI(ff *bgForgeHost, head string) {
	ff.mu.Lock()
	defer ff.mu.Unlock()
	ff.detail.HeadOID = head
	ff.detail.Checks = "failure"
	ff.detail.CheckItems = []plugin.ForgeCheck{{Name: "unit", Workflow: "CI", Status: "completed", Conclusion: "failure"}}
}

// enableAutoFixAndClose opens the folder's panel, turns Auto-fix on, and
// closes the panel, leaving the pull request to the background.
func enableAutoFixAndClose(t *testing.T, r *testRig, scope string) {
	t.Helper()
	w := r.watch(scope, "en", plugin.View{Standalone: false})
	tree := w.until("PR rendered", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "forge-autofix") != nil
	})
	r.sendEvent(scope, findByKeySuffix(tree, "forge-autofix").GetId(), protocol.UiTap, "", nil)
	w.until("Auto-fix on", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "af-off") != nil
	})
	w.cancel()
	time.Sleep(80 * time.Millisecond)
}

func TestMakoGitAutoFixDispatchFailuresBackOff(t *testing.T) {
	// Background ticks come every 80ms here: without a backoff, a failing send
	// or start would be tried again at each one (a dozen and more a second).
	t.Run("send_failed", func(t *testing.T) {
		repo, fg, ff := autoFixFixture(t, 151, "feat/send-fail")
		fa := &failingAutoFixAgents{bgAutoFixAgents: &bgAutoFixAgents{fakeAutoFixAgents: fakeAutoFixAgents{
			sessions: []*protocol.SessionInfo{{Id: "sess-sf", Name: "Claude", Agent: "claude", Project: repo, State: protocol.StateRunning, Status: "idle"}},
		}}}
		fa.set(errors.New("session queue is full"), 0)
		r := startBackgroundRigWith(t, filepath.Join(t.TempDir(), "data"), false, fg, ff, fa, fa.listSessions, claudeAsks(), "")
		enableAutoFixAndClose(t, r, protocol.FolderScope(protocol.LocalScopeNode, repo))

		failCI(ff, "sf-2")
		waitUntil(t, 5*time.Second, "first failed send", func() bool {
			n, _ := fa.tries()
			return n >= 1
		})
		time.Sleep(1200 * time.Millisecond)
		if n, _ := fa.tries(); n > 5 {
			t.Fatalf("failing send retried %d times in ~1.2s; want an exponential backoff (<= 5)", n)
		}
		// The send works again: the next try after the backoff sends the fix.
		fa.set(nil, 0)
		waitUntil(t, 8*time.Second, "fix sent once the session takes messages", func() bool {
			return fa.sentCount() >= 1
		})
	})

	t.Run("start_failed_cap", func(t *testing.T) {
		repo, fg, ff := autoFixFixture(t, 152, "feat/start-cap")
		fa := &failingAutoFixAgents{bgAutoFixAgents: &bgAutoFixAgents{}}
		fa.set(nil, 99) // "99 agents the plugin started run: stop one first"
		r := startBackgroundRigWith(t, filepath.Join(t.TempDir(), "data"), false, fg, ff, fa, fa.listSessions, claudeAsks(), "")
		enableAutoFixAndClose(t, r, protocol.FolderScope(protocol.LocalScopeNode, repo))

		failCI(ff, "sc-2")
		waitUntil(t, 5*time.Second, "first refused start", func() bool {
			_, n := fa.tries()
			return n >= 1
		})
		time.Sleep(1200 * time.Millisecond)
		if _, n := fa.tries(); n > 4 {
			t.Fatalf("start refused at the host's cap was retried %d times in ~1.2s; want a backoff (<= 4)", n)
		}
		if fa.startedCount() != 0 {
			t.Fatalf("an agent started past the cap: %d", fa.startedCount())
		}
		// Agents stop: a start is asked again after the backoff.
		fa.set(nil, 0)
		r.waitPlugin("mako-git", func(p *protocol.PluginInfo) bool {
			return p.GetAgentAsk() != nil && p.GetAgentAsk().GetId() != ""
		})
	})

	t.Run("no_agent_holds_until_reset", func(t *testing.T) {
		repo, fg, ff := autoFixFixture(t, 153, "feat/no-agent")
		fa := &bgAutoFixAgents{}
		r := startBackgroundRigWith(t, filepath.Join(t.TempDir(), "data"), false, fg, ff, fa, fa.listSessions, fakeAutoFixAsks{}, "")
		scope := protocol.FolderScope(protocol.LocalScopeNode, repo)
		enableAutoFixAndClose(t, r, scope)

		callsBefore := ff.calls()
		failCI(ff, "na-2")
		waitUntil(t, 5*time.Second, "failing PR read in the background", func() bool {
			return ff.calls() > callsBefore
		})
		time.Sleep(200 * time.Millisecond)
		held := ff.calls()
		time.Sleep(700 * time.Millisecond)
		if after := ff.calls(); after != held {
			t.Fatalf("no agent to run Auto-fix, yet the PR was read %d more times; want it held", after-held)
		}

		// Reset lets it try again at once.
		w := r.watch(scope, "en", plugin.View{Standalone: false})
		defer w.cancel()
		tree := w.until("held Auto-fix offers Reset", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
			return findByKeySuffix(n, "af-reset") != nil
		})
		r.sendEvent(scope, findByKeySuffix(tree, "af-reset").GetId(), protocol.UiTap, "", nil)
		waitUntil(t, 3*time.Second, "Reset reads the PR again", func() bool {
			return ff.calls() > held
		})
	})
}

func TestMakoGitAutoFixViewerUnknownKeepsVerifiedDefaultAndBacksOff(t *testing.T) {
	t.Run("verified_default_survives_transient_empty_viewer", func(t *testing.T) {
		repo, fg, ff := autoFixFixture(t, 161, "feat/verified")
		dataDir := filepath.Join(t.TempDir(), "data")
		fa := &bgAutoFixAgents{fakeAutoFixAgents: fakeAutoFixAgents{
			sessions: []*protocol.SessionInfo{{Id: "sess-vv", Name: "Claude", Agent: "claude", Project: repo, State: protocol.StateRunning, Status: "idle"}},
		}}
		r := startBackgroundRig(t, dataDir, false, fg, ff, fa, "")
		if _, err := r.m.Act(context.Background(), &protocol.PluginAction{
			PluginId: "mako-git", Op: protocol.PluginSet, Key: "autofix_default", Value: "true",
		}); err != nil {
			t.Fatal(err)
		}
		scope := protocol.FolderScope(protocol.LocalScopeNode, repo)
		w := r.watch(scope, "en", plugin.View{Standalone: false})
		w.until("autofix_default on and verified", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
			return findByKeySuffix(n, "af-off") != nil
		})
		bgFile := filepath.Join(dataDir, "mako-git", "background.json")
		waitUntil(t, 3*time.Second, "verified default armed background.json", func() bool {
			_, err := os.Stat(bgFile)
			return err == nil
		})
		w.cancel()
		time.Sleep(80 * time.Millisecond)

		// The forge cannot tell who the user is for a while, and meanwhile a
		// reviewer comments.
		ff.mu.Lock()
		ff.detail.Viewer = ""
		ff.detail.Comments = append(ff.detail.Comments, plugin.ForgeComment{
			Author: "reviewer", Association: "MEMBER", Body: "Handle the empty slice.", Time: "2026-11-30T01:00:00Z", Review: "COMMENTED", Path: "x.go", Line: 3,
		})
		ff.mu.Unlock()
		callsBefore := ff.calls()
		time.Sleep(1000 * time.Millisecond)
		if _, err := os.Stat(bgFile); err != nil {
			t.Fatalf("a transient empty viewer disarmed a verified autofix_default record: %v", err)
		}
		if n := ff.calls() - callsBefore; n > 6 {
			t.Fatalf("PR read %d times in ~1s while the viewer was unknown; want a backoff (<= 6)", n)
		}
		if fa.sentCount() != 0 {
			t.Fatalf("dispatched while the viewer was unknown: %d", fa.sentCount())
		}

		// The viewer comes back: the comment made meanwhile is not swallowed
		// by a new baseline, as it would be had Auto-fix been turned on anew.
		ff.mu.Lock()
		ff.detail.Viewer = "ada"
		ff.mu.Unlock()
		waitUntil(t, 6*time.Second, "comment of the outage fixed once the viewer is known", func() bool {
			return fa.sentCount() >= 1
		})
		if msg := fa.sentAt(t, 0); !strings.Contains(msg.text, "Handle the empty slice.") {
			t.Fatalf("prompt after viewer recovery misses the comment:\n%s", msg.text)
		}
	})

	t.Run("unverified_default_backs_off_between_reloads", func(t *testing.T) {
		repo, base, ff := autoFixFixture(t, 162, "feat/unverified")
		ff.detail.Viewer = ""
		var statusCalls atomic.Int32
		fg := &countingNotRepoGitHost{
			fakeGitScenarioHost: base,
			onStatus: func(ctx context.Context, target plugin.GitTarget, b string) (*protocol.GitChanges, error) {
				statusCalls.Add(1)
				return base.Status(ctx, target, b)
			},
		}
		fa := &bgAutoFixAgents{}
		r := startBackgroundRig(t, filepath.Join(t.TempDir(), "data"), false, fg, ff, fa, "")
		if _, err := r.m.Act(context.Background(), &protocol.PluginAction{
			PluginId: "mako-git", Op: protocol.PluginSet, Key: "autofix_default", Value: "true",
		}); err != nil {
			t.Fatal(err)
		}
		scope := protocol.FolderScope(protocol.LocalScopeNode, repo)
		w := r.watch(scope, "en", plugin.View{Standalone: false})
		defer w.cancel()
		tree := w.until("PR rendered, Auto-fix off for the unknown viewer", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
			return findByKeySuffix(n, "forge-autofix") != nil && findByKeySuffix(n, "af-off") == nil
		})
		waitUntil(t, 3*time.Second, "first read of the PR", func() bool { return ff.calls() >= 1 })
		time.Sleep(150 * time.Millisecond)
		reads := ff.calls()
		loads := statusCalls.Load()
		// Git's changes reload the panel (each past the host's 300ms watch
		// debounce).
		for range 4 {
			base.fireWatch()
			time.Sleep(450 * time.Millisecond)
		}
		waitUntil(t, 3*time.Second, "panel reloaded on Git's changes", func() bool {
			return statusCalls.Load() >= loads+3
		})
		if after := ff.calls(); after != reads {
			t.Fatalf("each reload read the PR again while the viewer was unknown: %d more reads", after-reads)
		}
		// The user's Refresh reads the branch again, and so looks again now.
		r.sendEvent(scope, findByKeySuffix(tree, "op-refresh").GetId(), protocol.UiTap, "", nil)
		waitUntil(t, 3*time.Second, "Refresh reads the PR again", func() bool {
			return ff.calls() > reads
		})
	})
}

func TestMakoGitAutoFixOutdatedCommentLineDoesNotRetrigger(t *testing.T) {
	repo, fg, ff := autoFixFixture(t, 171, "feat/outdated")
	fa := &bgAutoFixAgents{fakeAutoFixAgents: fakeAutoFixAgents{
		sessions: []*protocol.SessionInfo{{Id: "sess-od", Name: "Claude", Agent: "claude", Project: repo, State: protocol.StateRunning, Status: "idle"}},
	}}
	r := startBackgroundRig(t, filepath.Join(t.TempDir(), "data"), false, fg, ff, fa, "")
	enableAutoFixAndClose(t, r, protocol.FolderScope(protocol.LocalScopeNode, repo))

	ff.mu.Lock()
	ff.detail.Comments = []plugin.ForgeComment{{
		Author: "reviewer", Association: "MEMBER", Body: "Guard the nil map.", Time: "2026-11-30T02:00:00Z", Review: "COMMENTED", Path: "main.go", Line: 12,
	}}
	ff.mu.Unlock()
	waitUntil(t, 5*time.Second, "review comment fixed", func() bool { return fa.sentCount() >= 1 })

	// The agent pushes: the forge now shows the comment as outdated, its
	// line 0 (GitHub) or moved (Gitea).
	r.m.SessionsChanged(fa.listSessions())
	fa.setStatus("sess-od", "idle")
	r.m.SessionsChanged(fa.listSessions())
	ff.mu.Lock()
	ff.detail.HeadOID = "h-2"
	ff.detail.Comments[0].Line = 0
	ff.mu.Unlock()
	before := ff.calls()
	waitUntil(t, 5*time.Second, "PR read again after the push", func() bool {
		return fa.sentCount() >= 2 || ff.calls() >= before+4
	})
	if n := fa.sentCount(); n != 1 {
		t.Fatalf("the same comment was fixed again once its line changed: sent=%d", n)
	}

	// A new comment still starts a fix, of it alone.
	ff.mu.Lock()
	ff.detail.Comments = append(ff.detail.Comments, plugin.ForgeComment{
		Author: "reviewer", Association: "MEMBER", Body: "Also log the error.", Time: "2026-11-30T03:00:00Z", Review: "COMMENTED", Path: "main.go", Line: 20,
	})
	ff.mu.Unlock()
	waitUntil(t, 5*time.Second, "new comment fixed", func() bool { return fa.sentCount() >= 2 })
	if msg := fa.sentAt(t, 1); strings.Contains(msg.text, "Guard the nil map.") || !strings.Contains(msg.text, "Also log the error.") {
		t.Fatalf("second prompt should carry the new comment alone:\n%s", msg.text)
	}
}

func TestMakoGitAutoFixRestartKeepsSessionSubscriptionForBackgroundIndex(t *testing.T) {
	dirA := filepath.Join(t.TempDir(), "repo-a")
	dirB := filepath.Join(t.TempDir(), "repo-b")
	for _, d := range []string{dirA, dirB} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mg := &multiRepoGitHost{repos: map[string]*protocol.GitChanges{
		dirA: {Root: dirA, Branch: "feat/pr-181", Branches: []string{"main", "feat/pr-181"}},
		dirB: {Root: dirB, Branch: "feat/pr-182", Branches: []string{"main", "feat/pr-182"}},
	}}
	mf := &multiRepoForgeHost{prByDir: map[string]int32{dirA: 181, dirB: 182}, polled: map[string]int{}}
	dataDir := filepath.Join(t.TempDir(), "data")
	fa := &bgAutoFixAgents{}

	r1 := startBackgroundRigWith(t, dataDir, false, mg, mf, fa, fa.listSessions, claudeAsks(), "")
	enableAutoFixAndClose(t, r1, protocol.FolderScope(protocol.LocalScopeNode, dirA))
	subsFile := filepath.Join(dataDir, "mako-git", "subscriptions.json")
	waitUntil(t, 3*time.Second, "subscribed to session events for PR #181", func() bool {
		_, err := os.Stat(subsFile)
		return err == nil
	})
	r1.cancel()
	<-r1.done

	// After the restart, PR #181's record is named only by autofix:index
	// until a background tick reads it: its folder is kept from the tick
	// here, so that the panel of repo B, whose PR has no Auto-fix, loads
	// first, deterministically.
	mg.mu.Lock()
	delete(mg.repos, dirA)
	mg.mu.Unlock()
	r2 := startBackgroundRigWith(t, dataDir, false, mg, mf, fa, fa.listSessions, claudeAsks(), "")
	scopeB := protocol.FolderScope(protocol.LocalScopeNode, dirB)
	w := r2.watch(scopeB, "en", plugin.View{Standalone: false})
	defer w.cancel()
	w.until("PR #182 rendered without Auto-fix", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "forge-autofix") != nil
	})
	time.Sleep(300 * time.Millisecond)
	if _, err := os.Stat(subsFile); err != nil {
		t.Fatalf("loading a PR without Auto-fix after a restart unsubscribed from session events the background record needs: %v", err)
	}
}

func TestMakoGitAutoFixSiblingCountsAndFixNowKeepsSiblingOn(t *testing.T) {
	repo, fg, ff := autoFixFixture(t, 191, "feat/siblings")
	subDir := filepath.Join(repo, "pkg")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	dataDir := filepath.Join(t.TempDir(), "data")
	fa := &bgAutoFixAgents{fakeAutoFixAgents: fakeAutoFixAgents{
		sessions: []*protocol.SessionInfo{{Id: "sess-sib", Name: "Claude", Agent: "claude", Project: repo, State: protocol.StateRunning, Status: "idle"}},
	}}
	r := startBackgroundRig(t, dataDir, false, fg, ff, fa, "")
	rootScope := protocol.FolderScope(protocol.LocalScopeNode, repo)
	subScope := protocol.FolderScope(protocol.LocalScopeNode, subDir)
	wRoot := r.watch(rootScope, "en", plugin.View{Standalone: false})
	defer wRoot.cancel()
	wSub := r.watch(subScope, "en", plugin.View{Standalone: false})
	defer wSub.cancel()
	tRoot := wRoot.until("root PR rendered", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "forge-autofix") != nil
	})
	tSub := wSub.until("sub PR rendered", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "forge-autofix") != nil
	})

	// The subfolder's panel had Auto-fix on, then off: configured, off.
	r.sendEvent(subScope, findByKeySuffix(tSub, "forge-autofix").GetId(), protocol.UiTap, "", nil)
	tSub = wSub.until("sub Auto-fix on", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "af-off") != nil
	})
	r.sendEvent(subScope, findByKeySuffix(tSub, "af-off").GetId(), protocol.UiTap, "", nil)
	wSub.until("sub Auto-fix off", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "af-strip") == nil
	})

	// CI fails and the root's panel turns Auto-fix on: one CI fix, attempt 1.
	failCI(ff, "sib-2")
	r.sendEvent(rootScope, findByKeySuffix(tRoot, "forge-autofix").GetId(), protocol.UiTap, "", nil)
	wRoot.until("root fixing CI, attempt 1 of 3", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		st := findByKeySuffix(n, "af-status")
		return st != nil && strings.Contains(st.GetText(), "(1/3)")
	})
	if n := fa.sentCount(); n != 1 {
		t.Fatalf("sent=%d; want the root's one CI fix", n)
	}

	// The sibling record counts the same attempt: its settings offer to
	// reset it (they do once attempts > 0), so that folders do not each get
	// maxAttempts.
	tSub = wSub.until("sub settings item", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "op-autofix") != nil
	})
	r.sendEvent(subScope, findByKeySuffix(tSub, "op-autofix").GetId(), protocol.UiTap, "", nil)
	tSub = wSub.until("sub settings count the root's attempt", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return findByKeySuffix(n, "af-dlg-now") != nil && findByKeySuffix(n, "af-dlg-reset") != nil
	})

	// Fix now on the subfolder's panel, where Auto-fix is off, runs once and
	// leaves the root's Auto-fix on.
	r.m.SessionsChanged(fa.listSessions())
	fa.setStatus("sess-sib", "idle")
	r.m.SessionsChanged(fa.listSessions())
	r.sendEvent(subScope, findByKeySuffix(tSub, "af-dlg-now").GetId(), protocol.UiTap, "", nil)
	waitUntil(t, 5*time.Second, "Fix now sent from the subfolder", func() bool { return fa.sentCount() >= 2 })
	time.Sleep(300 * time.Millisecond)
	wRoot.until("root Auto-fix still on after the sibling's Fix now", func(n *protocol.UiNode, _ *protocol.BlockUpdate) bool {
		return true
	})
	wRoot.mu.Lock()
	rootTree := wRoot.tree
	wRoot.mu.Unlock()
	if findByKeySuffix(rootTree, "af-off") == nil {
		t.Fatal("Fix now on a panel with Auto-fix off turned off the Auto-fix another panel had on")
	}
	if _, err := os.Stat(filepath.Join(dataDir, "mako-git", "background.json")); err != nil {
		t.Fatalf("root's background schedule dropped after the sibling's Fix now: %v", err)
	}
}
