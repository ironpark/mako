package gui

import (
	"testing"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/wire/config"
)

func TestTheCloseButtonHidesToTheTrayAndAQuitQuits(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	m.traySupported = func() bool { return true }
	if m.closeToTray() {
		t.Fatal("out of tray mode, the close button kept the window")
	}
	m.Prefs.Update(func(p prefs) prefs { p.Tray = true; return p })
	if !m.closeToTray() {
		t.Fatal("in tray mode, the close button closed the window")
	}
	m.chrome.quitAsked = true
	if m.closeToTray() {
		t.Fatal("in tray mode, a quit kept the window")
	}
	if !m.closeToTray() {
		t.Fatal("after a quit was asked and refused, the close button closed the window")
	}
	// On platforms without system tray support, close must never hide the window.
	m.traySupported = func() bool { return false }
	if m.closeToTray() {
		t.Fatal("on unsupported platform, closeToTray hid the window with no tray icon")
	}
}

func TestTrayIconAndTooltip(t *testing.T) {
	img := trayIcon()
	if img == nil {
		t.Fatal("trayIcon returned nil")
	}
	b := img.Bounds()
	if b.Dx() != trayIconSize || b.Dy() != trayIconSize {
		t.Fatalf("trayIcon bounds = %v, want %dx%d", b, trayIconSize, trayIconSize)
	}
	nonZeroAlpha := 0
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			_, _, _, a := img.At(x, y).RGBA()
			if a > 0 {
				nonZeroAlpha++
			}
		}
	}
	if nonZeroAlpha == 0 {
		t.Fatal("trayIcon has no visible pixels")
	}
	if got := trayTooltip(""); got != "mako" {
		t.Fatalf("trayTooltip(\"\") = %q, want %q", got, "mako")
	}
	if got := trayTooltip("3"); got != "mako (3)" {
		t.Fatalf("trayTooltip(\"3\") = %q, want %q", got, "mako (3)")
	}
}

func TestTrayGlobalToggleShortcutLifecycle(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	t.Setenv("MAKO_GLOBAL_SHORTCUT", "")
	m := newModel(config.Default(), "")
	m.Prefs.Update(func(p prefs) prefs { p.Tray = true; return p })

	var (
		supported  = true
		regErr     error
		registered []string
		removed    int
		lastAction func()
	)
	m.globalShortcutSupported = func() bool { return supported }
	m.globalShortcutRegister = func(chord string, fn func()) (func(), error) {
		if regErr != nil {
			return nil, regErr
		}
		registered = append(registered, chord)
		lastAction = fn
		return func() { removed++ }, nil
	}

	p := ggui.ProbeBuilder(func() ggui.Widget { return widget.Box() }, ggui.Sz(200, 100))
	defer m.shutdown()
	defer p.Close()
	p.Setup(func() { bindGlobalToggleShortcut(nil, m) })
	p.Frame()

	// Unconfigured shortcut must not grab any OS hotkey.
	if len(registered) != 0 {
		t.Fatalf("unexpected global shortcut registered by default: %v", registered)
	}

	// Invalid chord is rejected.
	if err := m.setGlobalToggleShortcut("a"); err == nil {
		t.Fatal("bare letter global shortcut unexpectedly accepted")
	}

	// Configuring a valid chord registers it and toggles window visibility in tray mode.
	if err := m.setGlobalToggleShortcut("cmd+shift+m"); err != nil {
		t.Fatalf("setGlobalToggleShortcut: %v", err)
	}
	p.Frame()
	if len(registered) != 1 {
		t.Fatalf("registered = %v, want 1 entry", registered)
	}
	if lastAction == nil {
		t.Fatal("missing toggle callback")
	}
	lastAction()
	if !m.chrome.windowHidden {
		t.Fatal("toggleWindow did not hide window in tray mode")
	}
	lastAction()
	if m.chrome.windowHidden {
		t.Fatal("toggleWindow did not restore hidden window")
	}

	// Rebinding removes the previous shortcut before registering the new one.
	if err := m.setGlobalToggleShortcut("cmd+shift+k"); err != nil {
		t.Fatalf("rebind setGlobalToggleShortcut: %v", err)
	}
	p.Frame()
	if removed != 1 || len(registered) != 2 {
		t.Fatalf("after rebind: removed=%d registered=%v", removed, registered)
	}

	// Conflict errors are handled cleanly without crashing.
	regErr = ggui.ErrGlobalShortcutConflict
	if err := m.setGlobalToggleShortcut("cmd+shift+j"); err != nil {
		t.Fatalf("conflict setGlobalToggleShortcut: %v", err)
	}
	p.Frame()
	if removed != 2 {
		t.Fatalf("previous shortcut not removed before conflict: removed=%d", removed)
	}

	// Clearing removes active registration and disables global shortcut.
	regErr = nil
	if err := m.setGlobalToggleShortcut(""); err != nil {
		t.Fatalf("clear setGlobalToggleShortcut: %v", err)
	}
	p.Frame()
	if ggui.Peek(m.chrome.GlobalToggleShortcut) != "" {
		t.Fatalf("GlobalToggleShortcut = %q, want empty", ggui.Peek(m.chrome.GlobalToggleShortcut))
	}

	// Unsupported platform does not attempt registration.
	supported = false
	if err := m.setGlobalToggleShortcut("cmd+shift+m"); err != nil {
		t.Fatalf("unsupported setGlobalToggleShortcut: %v", err)
	}
	p.Frame()
	if len(registered) != 2 {
		t.Fatalf("registered on unsupported platform: %v", registered)
	}
}
