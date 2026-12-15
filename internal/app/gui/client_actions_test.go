package gui

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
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
	if err := savePrefs(ggui.Peek(winA.Prefs)); err != nil {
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

	m.sessions.Sessions.Set([]*protocol.SessionInfo{
		{Id: "sess-alpha", Name: "backend", Agent: "shell", State: protocol.StateRunning, Project: "/repo/a"},
		{Id: "sess-beta", Name: "frontend", Agent: "shell", State: protocol.StateRunning, Project: "/repo/b"},
		{Id: "sess-gamma", Name: "worker", Agent: "shell", State: protocol.StateRunning, Project: "/repo/c"},
	})
	m.Spaces.Set(spaceList{
		Spaces: []space{
			{ID: "sp-work", Name: "Work"},
			{ID: "sp-play", Name: "Personal"},
		},
	})
	m.showTab("sess-alpha")
	firstGroup := m.layout.peekFocusGroup()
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
	vis := visibleLayoutNode(m.layout.peekTree(), ggui.Peek(m.layout.DetachedPanes), m.ws.layoutKey)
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
	if !rep.GetOk() || ggui.Peek(m.settings.Page) != "settings" || ggui.Peek(m.settings.Section) != "general" {
		t.Fatalf("open_settings(general) failed: %+v (page=%q section=%q)", rep, ggui.Peek(m.settings.Page), ggui.Peek(m.settings.Section))
	}

	rep = m.dispatchRemoteClientAction(context.Background(), &protocol.ClientActionRequest{
		RequestId: "r9",
		Action:    protocol.ClientActionOpenPalette,
		Args:      []string{"theme"},
	})
	if !rep.GetOk() || !ggui.Peek(m.pickers.PaletteOpen) || ggui.Peek(m.pickers.PaletteQuery) != "theme" {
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
	m.sessions.Sessions.Set([]*protocol.SessionInfo{
		{Id: "s1", Agent: "shell", State: protocol.StateRunning},
		{Id: "s2", Agent: "shell", State: protocol.StateRunning},
	})
	m.showTab("s1")
	first := m.layout.peekFocusGroup()
	m.showTab("s2")
	m.splitTab("s2", first, dropRight)

	// Queue UI callbacks manually to simulate a stalled UI goroutine that unblocks
	// AFTER the first toggle_zoom times out and a retry toggle_zoom arrives.
	var queued []func()
	m.post = func(fn func()) {
		queued = append(queued, fn)
	}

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
	for len(queued) < 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if len(queued) != 2 {
		t.Fatalf("queued UI callbacks = %d, want 2", len(queued))
	}
	for _, fn := range queued {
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
