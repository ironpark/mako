package gui

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	shared "github.com/ironpark/mako/internal/wire/workspace"
	"github.com/ironpark/mako/pkg/crdt"
)

func TestRemoteControlDefaultFalseAndPerWindowIsolation(t *testing.T) {
	home := t.TempDir()
	t.Setenv("MAKO_HOME", home)

	// Even if a legacy gui.json on disk contains allow_remote_control=true,
	// new windows must ignore it and start with RemoteControlEnabled=false.
	guiPath := filepath.Join(home, "gui.json")
	if err := os.WriteFile(guiPath, []byte(`{"theme":"dark","allow_remote_control":true}`), 0o644); err != nil {
		t.Fatal(err)
	}

	winA := newModel(config.Default(), filepath.Join(t.TempDir(), "daemon-a.sock"))
	if winA.isRemoteControlEnabled() || winA.clientActions.snapshot().GetRemoteControlEnabled() {
		t.Fatal("new window must default RemoteControlEnabled to false even when legacy gui.json had true")
	}

	// Enabling remote control on Window A opts in Window A only and never writes allow_remote_control to gui.json.
	winA.setRemoteControl(true)
	if !winA.isRemoteControlEnabled() || !winA.clientActions.snapshot().GetRemoteControlEnabled() {
		t.Fatal("expected Window A RemoteControlEnabled=true after opt-in")
	}
	if err := savePrefs(signal.Peek(winA.Prefs)); err != nil {
		t.Fatal(err)
	}
	savedRaw, err := os.ReadFile(guiPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(savedRaw), "allow_remote_control") {
		t.Fatalf("gui.json must not persist allow_remote_control across windows:\n%s", string(savedRaw))
	}

	// A second window (e.g. connected to a different -daemon) starts opted out.
	winB := newModel(config.Default(), filepath.Join(t.TempDir(), "daemon-b.sock"))
	if winB.isRemoteControlEnabled() || winB.clientActions.snapshot().GetRemoteControlEnabled() {
		t.Fatal("Window B inherited Window A's remote-control opt-in")
	}
	repB := winB.dispatchRemoteClientAction(context.Background(), &protocol.ClientActionRequest{
		RequestId: "r-winb",
		Action:    protocol.ClientActionFocusWindow,
	})
	if repB.GetOk() || repB.GetErrorCode() != protocol.CodeRemoteControlDisabled {
		t.Fatalf("Window B accepted remote action without per-window consent: %+v", repB)
	}
}

func TestClientActionsOptInAndExecution(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())

	m := newModel(config.Default(), filepath.Join(t.TempDir(), "daemon.sock"))
	// Before binding an OS window, Focused must start false rather than claiming focus.
	if m.clientActions.snapshot().GetFocused() {
		t.Fatal("expected initial snapshot Focused=false while m.window == nil")
	}

	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{
		{Id: "sess-alpha", Name: "backend", Agent: "shell", State: protocol.StateRunning, Project: "/repo/a"},
		{Id: "sess-beta", Name: "frontend", Agent: "shell", State: protocol.StateRunning, Project: "/repo/a"},
		{Id: "sess-gamma", Name: "worker", Agent: "shell", State: protocol.StateRunning, Project: "/repo/a"},
	})
	signal.Set(m.Spaces, spaceList{
		Spaces: []space{
			{ID: "sp-work", Name: "Work"},
			{ID: "sp-play", Name: "Personal"},
		},
	})
	m.selectSession("sess-alpha")
	firstGroup := m.layout.peekFocusGroup()

	// Single-pane zoom_pane and toggle_zoom must refuse without setting root.Zoomed.
	m.setRemoteControl(true)
	for _, singleAct := range []string{protocol.ClientActionZoomPane, protocol.ClientActionToggleZoom} {
		repSingle := m.dispatchRemoteClientAction(context.Background(), &protocol.ClientActionRequest{
			RequestId: "single-" + singleAct,
			Action:    singleAct,
		})
		if repSingle.GetOk() || m.layout.peekTree().Zoomed != 0 || m.canZoomCurrentPane() {
			t.Fatalf("1-pane %s should fail without setting Zoomed or enabling Restore button: rep=%+v Zoomed=%d", singleAct, repSingle, m.layout.peekTree().Zoomed)
		}
	}
	m.setRemoteControl(false)

	m.showTab("sess-beta")
	m.splitTab("sess-beta", firstGroup, dropRight)
	secondGroup := m.layout.peekFocusGroup()

	// 1. Default opt-out refuses remote actions with CodeRemoteControlDisabled.
	rep := m.dispatchRemoteClientAction(context.Background(), &protocol.ClientActionRequest{
		RequestId: "r1",
		Action:    protocol.ClientActionZoomPane,
	})
	if rep.GetOk() || rep.GetErrorCode() != protocol.CodeRemoteControlDisabled {
		t.Fatalf("expected remote_control_disabled when opted out, got %+v", rep)
	}
	if m.isPaneZoomed() {
		t.Fatal("zoom_pane executed despite remote control disabled")
	}

	// 2. Opt in to remote control on this window.
	m.setRemoteControl(true)
	if !m.clientActions.snapshot().GetRemoteControlEnabled() {
		t.Fatal("expected snapshot RemoteControlEnabled=true")
	}

	// 3. zoom_pane sets document-backed layoutNode.Zoomed without collapsing underlying split groups.
	rep = m.dispatchRemoteClientAction(context.Background(), &protocol.ClientActionRequest{
		RequestId: "r2",
		Action:    protocol.ClientActionZoomPane,
	})
	if !rep.GetOk() || !rep.GetClient().GetZoomed() || !m.isPaneZoomed() {
		t.Fatalf("zoom_pane failed: %+v", rep)
	}
	if m.layout.peekTree().Zoomed != secondGroup {
		t.Fatalf("layoutNode.Zoomed = %d, want %d", m.layout.peekTree().Zoomed, secondGroup)
	}
	if len(m.layout.peekTree().groups()) != 2 {
		t.Fatalf("underlying split tree mutated: groups=%d, want 2", len(m.layout.peekTree().groups()))
	}
	vis := visibleLayoutNode(m.layout.peekTree(), signal.Peek(m.layout.DetachedPanes), m.ws.layoutKey)
	if vis == nil || vis.Group == nil || vis.Group.ID != secondGroup {
		t.Fatalf("visibleLayoutNode did not collapse to zoomed leaf %d: %+v", secondGroup, vis)
	}

	// 4. focus_session on the other split pane focuses it and automatically unzooms so it is visible.
	rep = m.dispatchRemoteClientAction(context.Background(), &protocol.ClientActionRequest{
		RequestId: "r3",
		Action:    protocol.ClientActionFocusSession,
		Args:      []string{"sess-alpha"},
	})
	if !rep.GetOk() || m.layout.peekActiveTab() != "sess-alpha" {
		t.Fatalf("focus_session failed: %+v (active=%q)", rep, m.layout.peekActiveTab())
	}
	if m.isPaneZoomed() || m.layout.peekTree().Zoomed != 0 {
		t.Fatal("expected cross-pane focus_session to clear layoutNode.Zoomed")
	}

	// 5. toggle_zoom, splitting while zoomed auto-unzooms, and unzoom_pane.
	rep = m.dispatchRemoteClientAction(context.Background(), &protocol.ClientActionRequest{
		RequestId: "r4",
		Action:    protocol.ClientActionToggleZoom,
	})
	if !rep.GetOk() || !m.isPaneZoomed() {
		t.Fatalf("toggle_zoom (on) failed: %+v", rep)
	}
	m.showTab("sess-gamma")
	m.splitTab("sess-gamma", m.layout.peekFocusGroup(), dropBottom)
	if m.isPaneZoomed() || m.layout.peekTree().Zoomed != 0 {
		t.Fatal("expected splitTab while zoomed to clear zoom so new pane is visible")
	}
	_ = m.zoomPane()
	rep = m.dispatchRemoteClientAction(context.Background(), &protocol.ClientActionRequest{
		RequestId: "r5",
		Action:    protocol.ClientActionUnzoomPane,
	})
	if !rep.GetOk() || m.isPaneZoomed() {
		t.Fatalf("unzoom_pane failed: %+v", rep)
	}

	// 6. switch_space by name and "all".
	rep = m.dispatchRemoteClientAction(context.Background(), &protocol.ClientActionRequest{
		RequestId: "r6",
		Action:    protocol.ClientActionSwitchSpace,
		Args:      []string{"Personal"},
	})
	if !rep.GetOk() || rep.GetClient().GetActiveSpace() != "Personal" {
		t.Fatalf("switch_space(Personal) failed: %+v", rep)
	}
	rep = m.dispatchRemoteClientAction(context.Background(), &protocol.ClientActionRequest{
		RequestId: "r7",
		Action:    protocol.ClientActionSwitchSpace,
		Args:      []string{"all"},
	})
	if !rep.GetOk() || rep.GetClient().GetActiveSpace() != "all" {
		t.Fatalf("switch_space(all) failed: %+v", rep)
	}

	// 7. open_settings, open_palette, and focus_window.
	rep = m.dispatchRemoteClientAction(context.Background(), &protocol.ClientActionRequest{
		RequestId: "r8",
		Action:    protocol.ClientActionOpenSettings,
		Args:      []string{"general"},
	})
	if !rep.GetOk() || signal.Peek(m.settings.Page) != "settings" || signal.Peek(m.settings.Section) != "general" {
		t.Fatalf("open_settings(general) failed: %+v (page=%q section=%q)", rep, signal.Peek(m.settings.Page), signal.Peek(m.settings.Section))
	}

	rep = m.dispatchRemoteClientAction(context.Background(), &protocol.ClientActionRequest{
		RequestId: "r9",
		Action:    protocol.ClientActionOpenPalette,
		Args:      []string{"theme"},
	})
	if !rep.GetOk() || !signal.Peek(m.pickers.PaletteOpen) || signal.Peek(m.pickers.PaletteQuery) != "theme" {
		t.Fatalf("open_palette(theme) failed: %+v", rep)
	}

	m.hideWindow()
	if !m.chrome.isWindowHidden() || m.clientActions.snapshot().GetFocused() {
		t.Fatal("expected hideWindow to mark hidden and sync Focused=false")
	}
	rep = m.dispatchRemoteClientAction(context.Background(), &protocol.ClientActionRequest{
		RequestId: "r10",
		Action:    protocol.ClientActionFocusWindow,
	})
	if !rep.GetOk() || m.chrome.isWindowHidden() {
		t.Fatalf("focus_window failed: %+v", rep)
	}
}

func TestExpiredClientActionsAreDroppedBeforeUIExecution(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())

	m := newModel(config.Default(), filepath.Join(t.TempDir(), "daemon.sock"))
	m.setRemoteControl(true)
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{
		{Id: "s1", Agent: "shell", State: protocol.StateRunning},
		{Id: "s2", Agent: "shell", State: protocol.StateRunning},
	})
	m.showTab("s1")
	first := m.layout.peekFocusGroup()
	m.showTab("s2")
	m.splitTab("s2", first, dropRight)

	// Queue UI callbacks manually to simulate a stalled UI goroutine that unblocks
	// AFTER the first toggle_zoom times out and a retry toggle_zoom arrives.
	var mu sync.Mutex
	var queued []func()
	m.post = func(fn func()) {
		mu.Lock()
		queued = append(queued, fn)
		mu.Unlock()
	}
	t.Cleanup(func() {
		if m.ws.timer != nil {
			m.ws.timer.Stop()
		}
	})

	staleCtx, staleCancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer staleCancel()
	staleRep := m.dispatchRemoteClientAction(staleCtx, &protocol.ClientActionRequest{
		RequestId: "stale-1",
		Action:    protocol.ClientActionToggleZoom,
		ExpiresAt: timestamppb.New(time.Now().Add(20 * time.Millisecond)),
	})
	if staleRep.GetOk() {
		t.Fatalf("expected timed-out stale action to return Ok=false, got %+v", staleRep)
	}

	// Retry arrives after stale-1 timed out; UI thread now drains both queued callbacks.
	retryDone := make(chan *protocol.ClientActionReply, 1)
	go func() {
		retryDone <- m.dispatchRemoteClientAction(context.Background(), &protocol.ClientActionRequest{
			RequestId: "retry-2",
			Action:    protocol.ClientActionToggleZoom,
			ExpiresAt: timestamppb.New(time.Now().Add(5 * time.Second)),
		})
	}()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(queued)
		mu.Unlock()
		if n >= 2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	mu.Lock()
	toRun := slices.Clone(queued)
	mu.Unlock()
	if len(toRun) != 2 {
		t.Fatalf("queued UI callbacks = %d, want 2", len(toRun))
	}
	for _, fn := range toRun {
		fn()
	}
	retryRep := <-retryDone
	if !retryRep.GetOk() {
		t.Fatalf("retry toggle_zoom failed: %+v", retryRep)
	}
	// Stale toggle_zoom was dropped; only retry toggle_zoom ran, leaving pane zoomed!
	if !m.isPaneZoomed() {
		t.Fatal("stale toggle_zoom executed late and cancelled out the retry toggle_zoom")
	}
}

func TestWindowFocusProbeAndPowerResumeCancelsClientActionsWatch(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())

	m := newModel(config.Default(), filepath.Join(t.TempDir(), "daemon.sock"))
	defer m.shutdown()
	var once sync.Once
	p := ggui.NewWindowProbe(func() ggui.Widget {
		once.Do(func() { setup(m) })
		return build(m)
	}, ggui.Sz(900, 600))
	defer p.Close()
	p.Step(0)

	// WindowProbe binds a focused window during setup(m), which must sync Focused=true.
	if !m.clientActions.snapshot().GetFocused() {
		t.Fatal("expected setup(m) with focused window to sync Focused=true")
	}

	// OS window unfocus/refocus transitions must sync immediately via followWindowFocus.
	p.SetFocused(false)
	p.Step(16 * time.Millisecond)
	if m.clientActions.snapshot().GetFocused() {
		t.Fatal("expected OS window blur (SetFocused(false)) to sync Focused=false")
	}
	p.SetFocused(true)
	p.Step(16 * time.Millisecond)
	if !m.clientActions.snapshot().GetFocused() {
		t.Fatal("expected OS window focus (SetFocused(true)) to sync Focused=true")
	}

	// Tray hide/show transitions must also sync immediately.
	m.hideWindow()
	if m.clientActions.snapshot().GetFocused() {
		t.Fatal("expected hideWindow to sync Focused=false")
	}
	m.showWindow()
	if !m.clientActions.snapshot().GetFocused() {
		t.Fatal("expected showWindow to restore Focused=true")
	}

	// Verify handlePowerEvent(PowerResume) cancels endClientActionsWatch and signals wakeCh.
	m.link.setLinked(true)
	var watchCanceled atomic.Bool
	cancelFn := context.CancelFunc(func() { watchCanceled.Store(true) })
	m.link.endClientActionsWatch.Store(&cancelFn)

	m.handlePowerEvent(ggui.PowerEvent{Kind: ggui.PowerResume})
	if !watchCanceled.Load() {
		t.Fatal("expected handlePowerEvent(PowerResume) to cancel endClientActionsWatch")
	}
	select {
	case <-m.clientActions.wakeCh:
	default:
		t.Fatal("expected handlePowerEvent(PowerResume) to signal clientActions.wakeCh")
	}
}

func TestPaneZoomWorkspaceRoundTripAndFocusRealignment(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())

	cfg := config.Default()
	cfg.NodeID = "node-1"
	m := newModel(cfg, filepath.Join(t.TempDir(), "daemon.sock"))
	m.setRemoteControl(true)
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{
		{Id: "s1", NodeId: "node-1", Agent: "shell", State: protocol.StateRunning, Project: "/repo/app"},
		{Id: "s2", NodeId: "node-1", Agent: "shell", State: protocol.StateRunning, Project: "/repo/app"},
		{Id: "s3", NodeId: "node-1", Agent: "shell", State: protocol.StateRunning, Project: "/repo/app"},
	})
	m.selectSession("s1")
	pane1 := m.layout.peekFocusGroup()
	m.showTab("s2")
	m.splitTab("s2", pane1, dropRight)
	pane2 := m.layout.peekFocusGroup()

	// Seed a persisted Focused=pane2, move local focus to pane1, and verify both
	// togglePaneZoomInKey and zoomPane realign root.Focused = root.Zoomed.
	seeded := m.layout.peekTree().clone()
	seeded.Focused = pane2
	m.setLayoutFocus(seeded, pane2)
	m.focusGroup(pane1)
	m.togglePaneZoomInKey(m.ws.layoutKey, pane1)
	if tree := m.layout.peekTree(); tree.Zoomed != pane1 || tree.Focused != pane1 {
		t.Fatalf("togglePaneZoomInKey did not realign Focused to Zoomed: Focused=%d Zoomed=%d, want (%d, %d)", tree.Focused, tree.Zoomed, pane1, pane1)
	}
	m.togglePaneZoomInKey(m.ws.layoutKey, pane1) // unzoom

	seeded = m.layout.peekTree().clone()
	seeded.Focused = pane2
	m.setLayoutFocus(seeded, pane2)
	m.focusGroup(pane1)

	clock := crdt.NewClock("node-1", true)
	nowMs := time.Now().UnixMilli()
	st := &protocol.WorkspaceState{}
	baseBeforeZoom := m.docNow()
	dInit, err := shared.Diff(st, nil, baseBeforeZoom)
	if err != nil {
		t.Fatal(err)
	}
	shared.Stamp(dInit, clock, nowMs)
	shared.Merge(st, dInit, clock, nowMs)
	m.ws.state = st
	m.ws.base = baseBeforeZoom

	// Zoom pane1 via remote client action (zoom_pane) and verify Focused realigns and Diff emits Zoomed.
	rep := m.dispatchRemoteClientAction(context.Background(), &protocol.ClientActionRequest{
		RequestId: "zoom-rt",
		Action:    protocol.ClientActionZoomPane,
	})
	if !rep.GetOk() || !m.isPaneZoomed() {
		t.Fatalf("zoom_pane failed: %+v", rep)
	}
	if tree := m.layout.peekTree(); tree.Zoomed != pane1 || tree.Focused != pane1 {
		t.Fatalf("zoomPane did not realign Focused to Zoomed: Focused=%d Zoomed=%d, want (%d, %d)", tree.Focused, tree.Zoomed, pane1, pane1)
	}

	zoomedDocBytes := m.docNow()
	dZoom, err := shared.Diff(st, baseBeforeZoom, zoomedDocBytes)
	if err != nil {
		t.Fatal(err)
	}
	if shared.Empty(dZoom) {
		t.Fatal("shared.Diff dropped Zoomed change and returned an empty delta")
	}
	nowMs++
	shared.Stamp(dZoom, clock, nowMs)
	shared.Merge(st, dZoom, clock, nowMs)
	m.ws.base = zoomedDocBytes

	// Simulate an incoming workspace sync from makod (e.g. another node pinned s3).
	remoteClock := crdt.NewClock("node-2", true)
	nowMs++
	remoteDelta := &protocol.WorkspaceState{
		PinnedSessions: map[string]*protocol.ElementMeta{
			"s3": {AddedAt: &protocol.HLC{Logical: 1}},
		},
	}
	shared.Stamp(remoteDelta, remoteClock, nowMs)
	shared.Merge(st, remoteDelta, clock, nowMs)

	var syncedDoc workspaceDoc
	if err := json.Unmarshal(shared.View(st), &syncedDoc); err != nil {
		t.Fatal(err)
	}
	m.showDoc(syncedDoc)

	if !m.isPaneZoomed() || m.layout.peekTree().Zoomed != pane1 {
		t.Fatalf("incoming workspace sync silently unzoomed pane %d: Zoomed=%d", pane1, m.layout.peekTree().Zoomed)
	}
}

func TestFocusSessionExitsSettingsAndSwitchesProjectContext(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())

	cfg := config.Default()
	cfg.NodeID = "node-1"
	m := newModel(cfg, filepath.Join(t.TempDir(), "daemon.sock"))
	m.setRemoteControl(true)
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{
		{Id: "sess-proj-a", Name: "alpha", NodeId: "node-1", Agent: "shell", State: protocol.StateRunning, Project: "/repo/proj-a"},
		{Id: "sess-proj-b", Name: "beta", NodeId: "node-1", Agent: "shell", State: protocol.StateRunning, Project: "/repo/proj-b"},
	})

	// Open project A's session in project A's context layout, then open Settings.
	m.selectSession("sess-proj-a")
	keyA := m.ws.layoutKey
	m.openSettings("general")
	if got := signal.Peek(m.settings.Page); got != "settings" {
		t.Fatalf("expected Settings open, got page=%q", got)
	}

	// Focus project B's session via remote focus_session.
	rep := m.dispatchRemoteClientAction(context.Background(), &protocol.ClientActionRequest{
		RequestId: "focus-b",
		Action:    protocol.ClientActionFocusSession,
		Args:      []string{"sess-proj-b"},
	})
	if !rep.GetOk() {
		t.Fatalf("focus_session(sess-proj-b) failed: %+v", rep)
	}

	// Must exit Settings back to workspace and switch layout context to project B without polluting project A.
	if got := signal.Peek(m.settings.Page); got != "workspace" {
		t.Fatalf("focus_session left Settings open: page=%q, want workspace", got)
	}
	if m.ws.layoutKey == keyA {
		t.Fatalf("focus_session did not switch project context: layoutKey stayed %q", m.ws.layoutKey)
	}
	if got := m.layout.peekActiveTab(); got != "sess-proj-b" {
		t.Fatalf("active tab = %q, want sess-proj-b", got)
	}
	layoutA := m.ws.layouts[keyA]
	if layoutA == nil || layoutA.groupOf("sess-proj-b") != nil || layoutA.groupOf("sess-proj-a") == nil {
		t.Fatalf("project A layout was polluted by project B's tab: %+v", layoutA)
	}
}
