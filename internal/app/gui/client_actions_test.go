package gui

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestRemoteControlDefaultFalseAndPersistence(t *testing.T) {
	home := t.TempDir()
	t.Setenv("MAKO_HOME", home)

	// Missing gui.json defaults AllowRemoteControl to false.
	p := loadPrefs()
	if p.AllowRemoteControl {
		t.Fatal("default AllowRemoteControl must be false when gui.json is missing")
	}

	// Legacy gui.json without allow_remote_control also loads as false and omits it when false.
	guiPath := filepath.Join(home, "gui.json")
	if err := os.WriteFile(guiPath, []byte(`{"theme":"dark"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if p := loadPrefs(); p.AllowRemoteControl {
		t.Fatal("legacy gui.json without allow_remote_control must load as false")
	}
	_, rawDefault, err := prefsFile(defaultPrefs())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawDefault), "allow_remote_control") {
		t.Fatalf("default prefs should omit allow_remote_control, got:\n%s", string(rawDefault))
	}

	// Enabling AllowRemoteControl persists and reloads as true.
	p.AllowRemoteControl = true
	if err := savePrefs(p); err != nil {
		t.Fatal(err)
	}
	reloaded := loadPrefs()
	if !reloaded.AllowRemoteControl {
		t.Fatal("expected AllowRemoteControl=true after reload")
	}
}

func TestClientActionsOptInAndExecution(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())

	m := newModel(config.Default(), filepath.Join(t.TempDir(), "daemon.sock"))
	m.sessions.Sessions.Set([]*protocol.SessionInfo{
		{Id: "sess-alpha", Name: "backend", Agent: "shell", State: protocol.StateRunning, Project: "/repo/a"},
		{Id: "sess-beta", Name: "frontend", Agent: "shell", State: protocol.StateRunning, Project: "/repo/b"},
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

	// 1. Default opt-out refuses remote actions with CodeRemoteControlDisabled.
	rep := m.dispatchRemoteClientAction(context.Background(), &protocol.ClientActionRequest{
		RequestId: "r1",
		Action:    protocol.ClientActionZoomPane,
	})
	if rep.GetOk() || rep.GetErrorCode() != protocol.CodeRemoteControlDisabled {
		t.Fatalf("expected remote_control_disabled when AllowRemoteControl=false, got %+v", rep)
	}
	if m.isPaneZoomed() {
		t.Fatal("zoom_pane executed despite AllowRemoteControl=false")
	}

	// 2. Opt in to remote control.
	m.Prefs.Update(func(p prefs) prefs {
		p.AllowRemoteControl = true
		return p
	})
	m.syncClientActionsState()
	if !m.clientActions.snapshot().GetRemoteControlEnabled() {
		t.Fatal("expected snapshot RemoteControlEnabled=true")
	}

	// 3. zoom_pane collapses view-only layout without mutating underlying 2-pane split.
	rep = m.dispatchRemoteClientAction(context.Background(), &protocol.ClientActionRequest{
		RequestId: "r2",
		Action:    protocol.ClientActionZoomPane,
	})
	if !rep.GetOk() || !rep.GetClient().GetZoomed() || !m.isPaneZoomed() {
		t.Fatalf("zoom_pane failed: %+v", rep)
	}
	if len(m.layout.peekTree().groups()) != 2 {
		t.Fatalf("underlying split tree mutated: groups=%d, want 2", len(m.layout.peekTree().groups()))
	}
	vis := visibleLayoutNode(m.layout.peekTree(), ggui.Peek(m.layout.DetachedPanes), m.ws.layoutKey)
	zvis := zoomedLayoutNode(vis, ggui.Peek(m.layout.ZoomedPanes), m.ws.layoutKey)
	if zvis == nil || zvis.Group == nil {
		t.Fatalf("zoomedLayoutNode did not collapse to single leaf: %+v", zvis)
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
	if m.isPaneZoomed() {
		t.Fatal("expected cross-pane focus_session to unzoom")
	}

	// 5. toggle_zoom and unzoom_pane.
	rep = m.dispatchRemoteClientAction(context.Background(), &protocol.ClientActionRequest{
		RequestId: "r4",
		Action:    protocol.ClientActionToggleZoom,
	})
	if !rep.GetOk() || !m.isPaneZoomed() {
		t.Fatalf("toggle_zoom (on) failed: %+v", rep)
	}
	rep = m.dispatchRemoteClientAction(context.Background(), &protocol.ClientActionRequest{
		RequestId: "r5",
		Action:    protocol.ClientActionUnzoomPane,
	})
	if !rep.GetOk() || m.isPaneZoomed() {
		t.Fatalf("unzoom_pane failed: %+v", rep)
	}

	// 6. switch_space by name, index, and "all".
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

	// 7. open_settings and open_palette and focus_window.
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

	m.chrome.markHidden()
	rep = m.dispatchRemoteClientAction(context.Background(), &protocol.ClientActionRequest{
		RequestId: "r10",
		Action:    protocol.ClientActionFocusWindow,
	})
	if !rep.GetOk() || m.chrome.isWindowHidden() {
		t.Fatalf("focus_window failed: %+v", rep)
	}
}
