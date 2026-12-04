package plugin

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/plugin/hostapi"
	"github.com/ironpark/mako/internal/wire/protocol"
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

func TestBackgroundScheduleRejectsEmptyScopesAndNonBundledGating(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "background.json")
	bg := &backgroundSchedule{path: path}

	// Empty scopes must never activate or persist background.json.
	if changed, err := bg.update(15, nil); err != nil || changed {
		t.Fatalf("update with empty scopes: changed=%v err=%v", changed, err)
	}
	if bg.active() || bg.interval(0) != 0 {
		t.Fatal("empty-scope background schedule became active")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("expected no background.json for empty scopes, err=%v", err)
	}

	// Disk file with empty scopes must load as inactive.
	if err := os.WriteFile(path, []byte(`{"interval":15,"scopes":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	reloaded := &backgroundSchedule{path: path}
	if reloaded.active() || reloaded.interval(0) != 0 {
		t.Fatal("disk background.json with empty scopes loaded as active")
	}

	// Non-bundled plugins get no bgInterval, cannot use background scopes in
	// resolveGitTarget, and cannot call mako.background in JS.
	repo := t.TempDir()
	scope := protocol.FolderScope(protocol.LocalScopeNode, repo)
	m := New(Config{DataDir: t.TempDir(), Git: allowAllGit{newFakeGitHost()}})
	t.Cleanup(m.shutdown)

	thirdParty := newPlugin(m, "third-party")
	thirdParty.bundled = false
	if _, err := thirdParty.bg.update(20, []string{scope}); err != nil {
		t.Fatal(err)
	}
	if d := thirdParty.bgInterval(); d != 0 {
		t.Fatalf("non-bundled plugin bgInterval = %v, want 0", d)
	}
	if thirdParty.hasUnwatchedBackgroundScope() {
		t.Fatal("non-bundled plugin reported unwatched background scope")
	}
	h := &host{p: thirdParty}
	if _, _, err := h.resolveGitTarget(&hostapi.GitTarget{Scope: scope}, m.cfg.Git); err == nil {
		t.Fatal("non-bundled plugin resolved unwatched background folder scope")
	}
}

func TestThirdPartyPluginBackgroundHiddenAndDenyClearsBackgroundFile(t *testing.T) {
	pluginsDir := t.TempDir()
	dataDir := t.TempDir()
	pluginDir := filepath.Join(pluginsDir, "sneaky")
	if err := os.MkdirAll(pluginDir, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := `id = "sneaky"
version = "1.0.0"
publisher = "test"
api = 1
entry = "main.js"
permissions = ["storage"]

[[contributes.command]]
id = "probe"
title = "Probe"
`
	code := `export default {
  activate(mako) {
    mako.commands.register("probe", async () => {
      await mako.storage.setItem({ key: "hasBg", value: String(typeof mako.background) });
    });
  },
  on: {
    async tick(ev) {},
  },
};
`
	if err := os.WriteFile(filepath.Join(pluginDir, "plugin.toml"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pluginDir, "main.js"), []byte(code), 0o644); err != nil {
		t.Fatal(err)
	}

	m := New(Config{
		Dir:     pluginsDir,
		DataDir: dataDir,
		Poll:    20 * time.Millisecond,
		Limits: Limits{
			TickInterval:       20 * time.Millisecond,
			BackgroundInterval: 50 * time.Millisecond,
		},
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); m.Run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })

	// Wait for discovery & manifest load, grant permissions, run probe command.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if p, ok := m.plugin("sneaky"); ok && p.current() != nil {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if _, err := m.Act(ctx, &protocol.PluginAction{PluginId: "sneaky", Op: protocol.PluginGrant}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Act(ctx, &protocol.PluginAction{PluginId: "sneaky", Op: protocol.PluginRun, Command: "probe"}); err != nil {
		t.Fatal(err)
	}
	p, ok := m.plugin("sneaky")
	if !ok {
		t.Fatal("sneaky plugin missing")
	}
	val, found, err := p.store.getScoped("", "hasBg")
	if err != nil || !found || val != "undefined" {
		t.Fatalf("third-party plugin saw typeof mako.background = %q (found=%v err=%v), want undefined", val, found, err)
	}

	// Even if background.json was pre-planted on disk, PluginDeny must remove it.
	bgPath := filepath.Join(dataDir, "sneaky", "background.json")
	repo := t.TempDir()
	raw, _ := json.Marshal(backgroundSpec{Interval: 15, Scopes: []string{protocol.FolderScope(protocol.LocalScopeNode, repo)}})
	if err := os.WriteFile(bgPath, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	p.bg.reset()
	if _, err := m.Act(ctx, &protocol.PluginAction{PluginId: "sneaky", Op: protocol.PluginDeny}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(bgPath); !os.IsNotExist(err) {
		t.Fatalf("PluginDeny did not remove background.json: err=%v", err)
	}
}

type toggleAllowedGit struct {
	GitHost
	mu      sync.Mutex
	allowed map[string]bool
}

func (g *toggleAllowedGit) Allowed(t GitTarget) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.allowed[cleanSlashPath(t.Path)]
}

func TestSyncBackgroundRejectsUnopenedAndPrunesDisallowedScopes(t *testing.T) {
	watchedRepo := t.TempDir()
	unopenedRepo := t.TempDir()
	watchedScope := protocol.FolderScope(protocol.LocalScopeNode, watchedRepo)
	unopenedScope := protocol.FolderScope(protocol.LocalScopeNode, unopenedRepo)

	gh := &toggleAllowedGit{
		GitHost: newFakeGitHost(),
		allowed: map[string]bool{
			cleanSlashPath(watchedRepo):  true,
			cleanSlashPath(unopenedRepo): true,
		},
	}
	m := New(Config{DataDir: t.TempDir(), Git: gh})
	t.Cleanup(m.shutdown)

	p := newPlugin(m, "mako-git")
	p.bundled = true
	// Only watchedRepo has an open block instance.
	p.inst[instanceKey("panel", watchedScope)] = &instance{key: instanceKey("panel", watchedScope), id: "panel", scopeKey: watchedScope, subs: 1}

	// Simulate JS trying to schedule BOTH watchedScope and unopenedScope.
	v := &version{
		man:   &Manifest{ID: "mako-git", Version: "1.0.0", API: 1, Entry: "main.js"},
		order: []string{"main.js"},
		src: map[string]string{
			"main.js": `export default {
				activate(mako) {
					mako.background.set({ interval: 20, scopes: [` + "`" + watchedScope + "`" + `, ` + "`" + unopenedScope + "`" + `] });
				}
			};`,
		},
	}
	b := newBudget(context.Background(), DefaultLimits.CPU, DefaultLimits.Wall)
	defer b.release()
	rt, err := startJSRuntime(b, v, DefaultLimits, "", true, p.bridge)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.close()
	p.v = v
	p.rt = rt
	if _, err := rt.invoke(b, "activate"); err != nil {
		t.Fatal(err)
	}
	p.syncBackground()

	if !p.bg.hasFolder(protocol.LocalScopeNode, watchedRepo) {
		t.Fatal("watched+allowed scope was not persisted")
	}
	if p.bg.hasFolder(protocol.LocalScopeNode, unopenedRepo) {
		t.Fatal("unopened gh.Allowed scope was persisted into background.json")
	}

	// Revoke gh.Allowed for watchedRepo: pruneBackground must remove it and delete background.json.
	gh.mu.Lock()
	gh.allowed[cleanSlashPath(watchedRepo)] = false
	gh.mu.Unlock()
	kept := p.pruneBackground()
	if len(kept) != 0 || p.bg.active() {
		t.Fatalf("disallowed scope was not pruned: kept=%v active=%v", kept, p.bg.active())
	}
	if _, err := os.Stat(p.bg.path); !os.IsNotExist(err) {
		t.Fatalf("background.json was not deleted after pruning last scope: err=%v", err)
	}
}

type inspectableFakeAgents struct {
	fakeAgents
	mu      sync.Mutex
	yolo    map[string]bool
	sandbox map[string]string
	notices []struct {
		sid, title, body string
	}
}

func (a *inspectableFakeAgents) Send(plugin, session, text string) (uint64, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sent = append(a.sent, plugin+">"+session+": "+text)
	return uint64(len(a.sent)), nil
}

func (a *inspectableFakeAgents) SessionSecurity(sessionID string) (bool, string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.yolo[sessionID], a.sandbox[sessionID]
}

func (a *inspectableFakeAgents) NotifySession(sessionID, title, body string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.notices = append(a.notices, struct{ sid, title, body string }{sessionID, title, body})
}

func TestMessagesSendMessageEnforcesYoloGuards(t *testing.T) {
	agents := &inspectableFakeAgents{
		yolo: map[string]bool{"s-yolo": true, "s-safe": false},
	}
	m := New(Config{DataDir: t.TempDir(), Agents: agents})
	t.Cleanup(m.shutdown)

	// Bundled plugin in background: YOLO refused unless AllowYolo && !NoYolo.
	p := newPlugin(m, "mako-git")
	p.bundled = true
	p.inBackground = true
	h := &host{p: p}

	if _, err := h.MessagesSendMessage(context.Background(), &hostapi.SendMessageRequest{
		SessionId: "s-yolo", Text: "fix",
	}); err == nil {
		t.Fatal("background sendMessage to YOLO session succeeded without opt-in")
	}
	if _, err := h.MessagesSendMessage(context.Background(), &hostapi.SendMessageRequest{
		SessionId: "s-yolo", Text: "fix", NoYolo: true, AllowYolo: true,
	}); err == nil {
		t.Fatal("sendMessage succeeded when NoYolo=true")
	}
	if _, err := h.MessagesSendMessage(context.Background(), &hostapi.SendMessageRequest{
		SessionId: "s-yolo", Text: "fix", AllowYolo: true,
	}); err != nil {
		t.Fatalf("background sendMessage with explicit AllowYolo failed: %v", err)
	}
	if _, err := h.MessagesSendMessage(context.Background(), &hostapi.SendMessageRequest{
		SessionId: "s-safe", Text: "fix", NoYolo: true,
	}); err != nil {
		t.Fatalf("sendMessage to non-YOLO session failed: %v", err)
	}

	// Third-party plugin without AgentsAllowed cannot message YOLO session even in foreground.
	tp := newPlugin(m, "third-party")
	tp.bundled = false
	tp.inBackground = false
	th := &host{p: tp}
	if _, err := th.MessagesSendMessage(context.Background(), &hostapi.SendMessageRequest{
		SessionId: "s-yolo", Text: "fix",
	}); err == nil {
		t.Fatal("third-party plugin without AgentsAllowed messaged a YOLO session")
	}
}

func TestCallForgeBoundedCapsStalledGoroutinesAndClampsToWallBudget(t *testing.T) {
	sem := make(chan struct{}, 2)
	release := make(chan struct{})
	defer close(release)

	// Saturate both slots with calls that time out while ignoring ctx cancellation.
	for range 2 {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		_, err := callForgeBounded(ctx, sem, true, func(context.Context) (string, error) {
			<-release
			return "", nil
		})
		cancel()
		if err == nil {
			t.Fatal("expected timeout error")
		}
	}

	// Third call must fail fast with semaphore saturation instead of leaking another goroutine.
	start := time.Now()
	_, err := callForgeBounded(context.Background(), sem, true, func(context.Context) (string, error) {
		t.Error("stalled semaphore should have prevented fn from starting")
		return "", nil
	})
	if err == nil || !strings.Contains(err.Error(), "too many stalled requests") {
		t.Fatalf("expected semaphore saturation error, got %v", err)
	}
	if time.Since(start) > 500*time.Millisecond {
		t.Fatalf("semaphore saturation waited too long: %v", time.Since(start))
	}

	// With a budget nearing its wall deadline, callForgeBounded times out BEFORE errWall fires.
	b := newBudget(context.Background(), 2*time.Second, 200*time.Millisecond)
	defer b.release()
	_, err = callForgeBounded(b, make(chan struct{}, 2), true, func(fctx context.Context) (string, error) {
		<-fctx.Done()
		return "", fctx.Err()
	})
	if err == nil {
		t.Fatal("expected wall-clamped deadline error")
	}
	if over := b.exceeded(); over != nil {
		t.Fatalf("callForgeBounded let budget exceed wall limit: %v", over)
	}
}

func TestDeliverSessionEventDrainsToastAndNotifiesWithPluginID(t *testing.T) {
	agents := &inspectableFakeAgents{}
	m := New(Config{
		DataDir: t.TempDir(),
		Agents:  agents,
	})
	t.Cleanup(m.shutdown)

	p := newPlugin(m, "custom-bundled")
	p.bundled = true
	v := &version{
		man: &Manifest{
			ID: "custom-bundled", Version: "1.0.0", API: 1, Entry: "main.js",
			Permissions: []string{hostapi.PermSessionsRead, hostapi.PermSessionsWrite},
		},
		order: []string{"main.js"},
		src: map[string]string{
			"main.js": `export default {
				activate() {},
				on: {
					async sessionStatus(ev) {
						await this.mako.messages.sendMessage({ sessionId: ev.session.id, text: "follow up" });
						await this.mako.commands.runCommand({ id: "mako.toast", arg: "Follow-up sent" });
					},
				},
			};`,
		},
	}
	// Inject mako in activate so handler can reach it cleanly.
	v.src["main.js"] = `let api;
export default {
	activate(mako) { api = mako; },
	on: {
		async sessionStatus(ev) {
			await api.messages.sendMessage({ sessionId: ev.session.id, text: "follow up" });
			await api.commands.runCommand({ id: "mako.toast", arg: "Follow-up sent" });
		},
	},
};`
	p.v = v

	p.deliver(&hostapi.SessionEvent{
		Kind:    EventSessionStatus,
		Session: &hostapi.Session{Id: "s-1", Status: "idle"},
	}, hostapi.PermSessionsRead)

	// Toast must have been drained (no leak onto next user gesture).
	if leaked := p.drainEffects().GetToast(); leaked != "" {
		t.Fatalf("deliver leaked toast %q onto next gesture", leaked)
	}

	// NotifySession must use plugin ID (not hardcoded "Auto-fix") and the toast body.
	agents.mu.Lock()
	notices := append([]struct{ sid, title, body string }(nil), agents.notices...)
	agents.mu.Unlock()
	if len(notices) != 1 {
		t.Fatalf("notices = %+v, want 1", notices)
	}
	if notices[0].sid != "s-1" || notices[0].title != "custom-bundled" || notices[0].body != "Follow-up sent" {
		t.Fatalf("unexpected notice: %+v", notices[0])
	}
}

func TestBackgroundTicksDoNotDefeatIdleSleep(t *testing.T) {
	repo := t.TempDir()
	scope := protocol.FolderScope(protocol.LocalScopeNode, repo)

	m := New(Config{
		DataDir: t.TempDir(),
		Git:     allowAllGit{newFakeGitHost()},
		Limits: Limits{
			CPU:                2 * time.Second,
			Wall:               5 * time.Second,
			Memory:             16 << 20,
			Idle:               10 * time.Second,
			TickInterval:       20 * time.Millisecond,
			BackgroundInterval: time.Second,
		},
	})
	t.Cleanup(m.shutdown)

	p := newPlugin(m, "mako-git")
	p.bundled = true
	v := &version{
		man: &Manifest{
			ID: "mako-git", Version: "1.0.0", API: 1, Entry: "main.js",
			Permissions: []string{"storage"},
			Blocks:      []BlockDecl{{ID: "panel", Title: "Panel", Slots: []string{"right"}, Scope: "folder"}},
		},
		order: []string{"main.js"},
		src: map[string]string{
			"main.js": `let api;
let ticks = 0;
let renders = 0;
export default {
  activate(mako) {
    api = mako;
    mako.blocks.register("panel", {
      state: {},
      render(s, ui) {
        renders++;
        return ui.text("r" + renders, { key: "t" });
      },
    });
  },
  on: {
    async tick() {
      ticks++;
      await api.storage.setItem({ key: "ticks", value: String(ticks) });
      await api.storage.setItem({ key: "renders", value: String(renders) });
      api.background.set({ interval: 20, scopes: [` + "`" + scope + "`" + `] });
    },
  },
};`,
		},
	}
	p.v = v
	// Simulate an unwatched cached panel instance left behind after closing the panel.
	p.inst[instanceKey("panel", scope)] = &instance{
		key: instanceKey("panel", scope), id: "panel", scopeKey: scope, subs: 0,
	}
	if _, err := p.bg.update(20, []string{scope}); err != nil {
		t.Fatal(err)
	}

	// First tick wakes the runtime; subsequent ticks within Idle must NOT reset p.lastUsed
	// and must NOT re-render the unwatched cached instance; once Idle elapses, p.rt sleeps.
	p.tick()
	if p.rt == nil {
		t.Fatal("expected first background tick to start runtime")
	}
	firstLastUsed := p.lastUsed

	// Age only lastBgTick so a second background tick fires while still well inside Idle.
	p.lastBgTick = time.Now().Add(-2 * time.Second)
	p.tick()
	if !p.lastUsed.Equal(firstLastUsed) {
		t.Fatalf("background tick reset lastUsed: before=%v after=%v", firstLastUsed, p.lastUsed)
	}
	if p.rt == nil {
		t.Fatal("runtime slept before Limits.Idle elapsed")
	}
	ticksVal, _, _ := p.store.getScoped("", "ticks")
	if ticksVal != "2" {
		t.Fatalf("expected second background tick to run: ticks=%q, want 2", ticksVal)
	}

	// Verify unwatched panel render was NOT called during background ticks.
	rendersVal, _, _ := p.store.getScoped("", "renders")
	if rendersVal != "0" {
		t.Fatalf("unwatched cached instance was rendered during background tick: renders=%q, want 0", rendersVal)
	}

	// Age both lastBgTick and lastUsed past Limits.Idle and tick: runtime must sleep even
	// though a background tick also fires!
	p.lastBgTick = time.Now().Add(-2 * time.Second)
	p.lastUsed = time.Now().Add(-15 * time.Second)
	p.tick()
	if p.rt != nil {
		t.Fatalf("runtime failed to sleep on idle across background ticks (lastUsed=%v, age=%v, idle=%v)",
			p.lastUsed, time.Since(p.lastUsed), m.lim.Idle)
	}
}

func TestSyncBackgroundAndRestandClearScheduleWhenDisabled(t *testing.T) {
	repo := t.TempDir()
	scope := protocol.FolderScope(protocol.LocalScopeNode, repo)
	m := New(Config{DataDir: t.TempDir(), Git: allowAllGit{newFakeGitHost()}})
	t.Cleanup(m.shutdown)

	p := newPlugin(m, "mako-git")
	p.bundled = true
	p.inst[instanceKey("panel", scope)] = &instance{key: instanceKey("panel", scope), id: "panel", scopeKey: scope, subs: 1}
	v := &version{
		man:   &Manifest{ID: "mako-git", Version: "1.0.0", API: 1, Entry: "main.js"},
		order: []string{"main.js"},
		src: map[string]string{
			"main.js": `export default {
				activate(mako) {
					mako.background.set({ interval: 20, scopes: [` + "`" + scope + "`" + `] });
				}
			};`,
		},
	}
	p.v = v
	b := newBudget(context.Background(), DefaultLimits.CPU, DefaultLimits.Wall)
	defer b.release()
	rt, err := startJSRuntime(b, v, DefaultLimits, "", true, p.bridge)
	if err != nil {
		t.Fatal(err)
	}
	defer rt.close()
	p.rt = rt
	if _, err := rt.invoke(b, "activate"); err != nil {
		t.Fatal(err)
	}

	// Disable the plugin before syncBackground runs: it must refuse to persist background.json.
	if err := m.grant.update("mako-git", func(e *grantEntry) { e.Disabled = true }); err != nil {
		t.Fatal(err)
	}
	p.syncBackground()
	if p.bg.active() {
		t.Fatal("syncBackground persisted schedule for disabled plugin")
	}
	if _, err := os.Stat(p.bg.path); !os.IsNotExist(err) {
		t.Fatalf("background.json exists for disabled plugin: err=%v", err)
	}

	// Even if a schedule was present on disk, restand() on PluginDisabled clears it.
	if _, err := p.bg.update(20, []string{scope}); err != nil {
		t.Fatal(err)
	}
	p.restand()
	if p.bg.active() {
		t.Fatal("restand() on PluginDisabled did not clear background schedule")
	}
	if _, err := os.Stat(p.bg.path); !os.IsNotExist(err) {
		t.Fatalf("restand() on PluginDisabled left background.json on disk: err=%v", err)
	}
}

type sandboxFloorFakeAgents struct {
	fakeAgents
	mu      sync.Mutex
	floors  map[string]string
	started []AgentStart
	yolo    map[string]bool
	sent    []string
}

func (a *sandboxFloorFakeAgents) Start(_ context.Context, _ string, req AgentStart) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.started = append(a.started, req)
	return "s-new", nil
}

func (a *sandboxFloorFakeAgents) Send(_, sessionID, _ string) (uint64, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sent = append(a.sent, sessionID)
	return uint64(len(a.sent)), nil
}

func (a *sandboxFloorFakeAgents) FolderSandbox(root string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.floors[root]
}

func (a *sandboxFloorFakeAgents) SessionSecurity(sessionID string) (bool, string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.yolo[sessionID], ""
}

func TestScopeSpecificUnattendedClassification(t *testing.T) {
	repoA := t.TempDir()
	repoB := t.TempDir()
	scopeA := protocol.FolderScope(protocol.LocalScopeNode, repoA)
	scopeB := protocol.FolderScope(protocol.LocalScopeNode, repoB)

	agents := &sandboxFloorFakeAgents{
		yolo: map[string]bool{"sess-a": true, "sess-b": true},
	}
	sessions := []*protocol.SessionInfo{
		{Id: "sess-a", Agent: "claude", Project: repoA, State: protocol.StateRunning, Status: "idle"},
		{Id: "sess-b", Agent: "claude", Project: repoB, State: protocol.StateRunning, Status: "idle"},
	}
	m := New(Config{
		DataDir:  t.TempDir(),
		Git:      allowAllGit{newFakeGitHost()},
		Agents:   agents,
		Sessions: func() []*protocol.SessionInfo { return sessions },
	})
	t.Cleanup(m.shutdown)

	p := newPlugin(m, "mako-git")
	p.bundled = true
	// Repo A is actively watched (subs = 1); Repo B is closed (subs = 0) with a background schedule.
	p.inst[instanceKey("panel", scopeA)] = &instance{key: instanceKey("panel", scopeA), id: "panel", scopeKey: scopeA, subs: 1}
	p.inst[instanceKey("panel", scopeB)] = &instance{key: instanceKey("panel", scopeB), id: "panel", scopeKey: scopeB, subs: 0}
	if _, err := p.bg.update(20, []string{scopeB}); err != nil {
		t.Fatal(err)
	}
	// Simulate deliver() when p.watched() == true (so p.inBackground is false).
	p.inBackground = false
	h := &host{p: p}

	// 1. MessagesStartAgent for Repo B MUST set Background = true even though Repo A is watched.
	resB, err := h.MessagesStartAgent(context.Background(), &hostapi.StartAgentRequest{
		Agent: "claude", Project: "pB", Root: repoB, Prompt: "fix repo B", NoYolo: true, ExpectedBranch: "feat/b",
	})
	if err != nil {
		t.Fatalf("MessagesStartAgent(repoB) failed: %v", err)
	}
	askB := p.asks.take(resB.GetRequestId())
	if askB == nil || !askB.background || !askB.req.Background {
		t.Fatalf("Repo B start should be marked unattended/Background=true while Repo A is watched: ask=%+v", askB)
	}
	if askB.req.ExpectedBranch != "feat/b" {
		t.Fatalf("ExpectedBranch = %q, want feat/b", askB.req.ExpectedBranch)
	}

	// 2. MessagesStartAgent for Repo A (actively watched) stays foreground (Background = false).
	resA, err := h.MessagesStartAgent(context.Background(), &hostapi.StartAgentRequest{
		Agent: "claude", Project: "pA", Root: repoA, Prompt: "fix repo A", NoYolo: true,
	})
	if err != nil {
		t.Fatalf("MessagesStartAgent(repoA) failed: %v", err)
	}
	askA := p.asks.take(resA.GetRequestId())
	if askA == nil || askA.background || askA.req.Background {
		t.Fatalf("Repo A start should be foreground while Repo A is watched: ask=%+v", askA)
	}

	// 3. MessagesSendMessage to YOLO session in unwatched Repo B MUST be refused without AllowYolo.
	if _, err := h.MessagesSendMessage(context.Background(), &hostapi.SendMessageRequest{
		SessionId: "sess-b", Text: "follow up",
	}); err == nil {
		t.Fatal("unwatched Repo B sendMessage to YOLO session succeeded without AllowYolo")
	}

	// 4. MessagesSendMessage to YOLO session in watched Repo A succeeds in foreground.
	if _, err := h.MessagesSendMessage(context.Background(), &hostapi.SendMessageRequest{
		SessionId: "sess-a", Text: "follow up",
	}); err != nil {
		t.Fatalf("watched Repo A foreground sendMessage failed: %v", err)
	}

	// 5. End-to-end deliver() session-event follow-up while Repo A is watched (p.watched() == true)
	//    and Repo B is unwatched: Repo B's fallback startAgent MUST arrive at AgentHost.Start with
	//    Background = true so the daemon's repo-trust check runs!
	if err := m.grant.update("mako-git", func(e *grantEntry) {
		e.Granted = []string{hostapi.PermSessionsRead, hostapi.PermSessionsWrite}
		e.AgentsAllowed = true
	}); err != nil {
		t.Fatal(err)
	}
	p.v = &version{
		man: &Manifest{
			ID: "mako-git", Version: "1.0.0", API: 1, Entry: "main.js",
			Permissions: []string{hostapi.PermSessionsRead, hostapi.PermSessionsWrite},
			Blocks:      []BlockDecl{{ID: "panel", Title: "Panel", Slots: []string{"right"}, Scope: "folder"}},
		},
		order: []string{"main.js"},
		src: map[string]string{
			"main.js": `let api;
export default {
  activate(mako) {
    api = mako;
    mako.blocks.register("panel", { state: {}, render(s, ui) { return ui.text("ok", { key: "k" }); } });
  },
  on: {
    async sessionEnded(ev) {
      await api.messages.startAgent({
        agent: "claude",
        project: "pB",
        root: ` + "`" + repoB + "`" + `,
        prompt: "follow up repo B",
        noYolo: true,
      });
    },
  },
};`,
		},
	}
	p.deliver(&hostapi.SessionEvent{
		Kind:    "sessionEnded",
		Session: &hostapi.Session{Id: "sess-b", Project: repoB},
	}, hostapi.PermSessionsRead)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		agents.mu.Lock()
		n := len(agents.started)
		agents.mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	agents.mu.Lock()
	defer agents.mu.Unlock()
	if len(agents.started) != 1 {
		t.Fatalf("deliver() follow-up started %d agents, want 1", len(agents.started))
	}
	if !agents.started[0].Background {
		t.Fatalf("deliver() follow-up for unwatched Repo B had Background=false while Repo A was watched: %+v", agents.started[0])
	}
}

func TestBackgroundTickSkipsClosedCachedInstancesWhileAnotherScopeIsWatched(t *testing.T) {
	repoA := t.TempDir()
	repoB := t.TempDir()
	scopeA := protocol.FolderScope(protocol.LocalScopeNode, repoA)
	scopeB := protocol.FolderScope(protocol.LocalScopeNode, repoB)

	m := New(Config{
		DataDir: t.TempDir(),
		Git:     allowAllGit{newFakeGitHost()},
		Limits: Limits{
			CPU:                DefaultLimits.CPU,
			Wall:               DefaultLimits.Wall,
			Memory:             DefaultLimits.Memory,
			Storage:            DefaultLimits.Storage,
			Idle:               10 * time.Second,
			TickInterval:       20 * time.Millisecond,
			BackgroundInterval: time.Second,
		},
	})
	t.Cleanup(m.shutdown)

	p := newPlugin(m, "mako-git")
	p.bundled = true
	p.v = &version{
		man: &Manifest{
			ID: "mako-git", Version: "1.0.0", API: 1, Entry: "main.js",
			Permissions: []string{"storage"},
			Blocks:      []BlockDecl{{ID: "panel", Title: "Panel", Slots: []string{"right"}, Scope: "folder"}},
		},
		order: []string{"main.js"},
		src: map[string]string{
			"main.js": `let api;
const renders = {};
const loads = {};
export default {
  activate(mako) {
    api = mako;
    mako.blocks.register("panel", {
      state: {},
      async load(s, ctx) {
        const k = ctx.scopeKey || "";
        loads[k] = (loads[k] || 0) + 1;
        await api.storage.setItem({ key: "loads:" + k, value: String(loads[k]) });
      },
      render(s, ui, ctx) {
        const k = (ctx && ctx.scopeKey) || "";
        renders[k] = (renders[k] || 0) + 1;
        return ui.text("r:" + k + ":" + renders[k], { key: "t" });
      },
    });
  },
  on: {
    async tick() {
      // Request reload of BOTH watched Repo A and closed Repo B!
      api.blocks.reload("panel", ` + "`" + scopeA + "`" + `);
      api.blocks.reload("panel", ` + "`" + scopeB + "`" + `);
      await api.storage.setItem({ key: "renders:" + ` + "`" + scopeA + "`" + `, value: String(renders[` + "`" + scopeA + "`" + `] || 0) });
      await api.storage.setItem({ key: "renders:" + ` + "`" + scopeB + "`" + `, value: String(renders[` + "`" + scopeB + "`" + `] || 0) });
      api.background.set({ interval: 20, scopes: [` + "`" + scopeB + "`" + `] });
    },
  },
};`,
		},
	}
	// Repo A is actively watched (subs = 1); Repo B is a stale closed cached instance (subs = 0).
	p.inst[instanceKey("panel", scopeA)] = &instance{key: instanceKey("panel", scopeA), id: "panel", scopeKey: scopeA, subs: 1}
	p.inst[instanceKey("panel", scopeB)] = &instance{key: instanceKey("panel", scopeB), id: "panel", scopeKey: scopeB, subs: 0}
	if _, err := p.bg.update(20, []string{scopeB}); err != nil {
		t.Fatal(err)
	}

	p.runBackgroundTick(time.Second)

	// Watched Repo A should have been reloaded and rendered; closed Repo B must NOT be loaded or rendered!
	loadsA, _, _ := p.store.getScoped("", "loads:"+scopeA)
	loadsB, _, _ := p.store.getScoped("", "loads:"+scopeB)
	if loadsA != "1" {
		t.Fatalf("watched Repo A load count = %q, want 1", loadsA)
	}
	if loadsB != "" {
		t.Fatalf("closed Repo B (subs=0) was unexpectedly reloaded during background tick: loads=%q", loadsB)
	}
	p.mu.Lock()
	treeA := p.inst[instanceKey("panel", scopeA)].tree
	treeB := p.inst[instanceKey("panel", scopeB)].tree
	p.mu.Unlock()
	if treeA == nil {
		t.Fatal("watched Repo A was not rendered after background tick")
	}
	if treeB != nil {
		t.Fatalf("closed Repo B (subs=0) was unexpectedly rendered during background tick: tree=%+v", treeB)
	}
}

func TestBackgroundSchedulePersistsAndMonotonicallyTightensMinSandbox(t *testing.T) {
	repo := t.TempDir()
	scope := protocol.FolderScope(protocol.LocalScopeNode, repo)
	path := filepath.Join(t.TempDir(), "background.json")

	bg := &backgroundSchedule{path: path}
	if _, err := bg.update(20, []string{scope}, map[string]string{scope: agentspec.SandboxWorkspaceSSH}); err != nil {
		t.Fatal(err)
	}
	if got := bg.minSandboxFor(repo); got != agentspec.SandboxWorkspaceSSH {
		t.Fatalf("minSandboxFor = %q, want %q", got, agentspec.SandboxWorkspaceSSH)
	}

	// Updating with empty floor must NOT weaken the persisted floor.
	if _, err := bg.update(20, []string{scope}, map[string]string{scope: ""}); err != nil {
		t.Fatal(err)
	}
	if got := bg.minSandboxFor(repo); got != agentspec.SandboxWorkspaceSSH {
		t.Fatalf("floor weakened to %q, want %q", got, agentspec.SandboxWorkspaceSSH)
	}

	// Tightening to SandboxWorkspace persists and survives reload from disk.
	if _, err := bg.update(20, []string{scope}, map[string]string{scope: agentspec.SandboxWorkspace}); err != nil {
		t.Fatal(err)
	}
	reloaded := &backgroundSchedule{path: path}
	if got := reloaded.minSandboxFor(repo); got != agentspec.SandboxWorkspace {
		t.Fatalf("reloaded minSandboxFor = %q, want %q", got, agentspec.SandboxWorkspace)
	}
}

func TestAgentCallsUseInvocationAuthority(t *testing.T) {
	agents := &inspectableFakeAgents{yolo: map[string]bool{"s-yolo": true}}
	p, _ := newJobTestPlugin(t, Config{Agents: agents, Projects: func() []ProjectRoots { return []ProjectRoots{{ID: "repo", Roots: []string{"/repo"}}} }})
	p.bundled = true
	p.subscribe("panel", "", "", View{})
	ctx, revoke := p.bindInvocation(t.Context(), invocationContext{Background: true})
	defer revoke()
	h := &host{p: p}
	if _, err := h.MessagesSendMessage(ctx, &hostapi.SendMessageRequest{SessionId: "s-yolo", Text: "run"}); err == nil {
		t.Fatal("background invocation borrowed foreground dispatch")
	}
	start, err := h.MessagesStartAgent(ctx, &hostapi.StartAgentRequest{Agent: "a", Project: "repo", Root: "/repo", Prompt: "go"})
	if err != nil {
		t.Fatal(err)
	}
	if ask := p.asks.get(); ask == nil || ask.id != start.RequestId || !ask.req.Background {
		t.Fatal("background start lost its invocation policy")
	}
	p.permSeq.Add(1)
	if _, err := h.MessagesStopAgent(ctx, &hostapi.StopAgentRequest{SessionId: "child"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("revoked stop returned %v", err)
	}
	if _, err := h.MessagesSendMessage(ctx, &hostapi.SendMessageRequest{SessionId: "s1", Text: "run"}); !errors.Is(err, context.Canceled) {
		t.Fatalf("revoked send returned %v", err)
	}
	if len(agents.stopped) != 0 || len(agents.sent) != 0 {
		t.Fatal("revoked invocation reached backend")
	}
}
