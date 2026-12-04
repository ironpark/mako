package gui

import (
	"fmt"
	"image"
	"log"
	"strings"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/iconset"
)

// In tray mode the app lives on in the menu bar's status area when its
// window is closed: the window hides, and the app's daemon, with the
// sessions it runs, carries on. The icon's menu, or the Dock's, brings the
// window back; a quit, from the menu or with ⌘Q, quits. With HideDock the
// app also leaves the Dock while its window is hidden. It comes back with
// the window, which without the Dock has no menu bar and no place in ⌘-Tab.

// trayIconSize is the tray icon's side in pixels: 18 points at 2×.
const trayIconSize = 36

// trayMode puts the icon in the tray while the settings ask for it, and
// has the close button hide the window rather than close it. It runs under
// the app's owner, on the UI thread.
func trayMode(app *ggui.App, m *model) {
	app.OnQuitRequest(func() { m.quitAsked = true })
	app.OnReopen(m.showWindow)
	bindGlobalToggleShortcut(app, m)
	on := ggui.Map(m.Prefs, func(p prefs) bool { return p.Tray })
	ggui.Effect(func() ggui.Cleanup {
		if !on.Get() {
			return nil
		}
		m.tray = app.AddTray(ggui.TrayConfig{
			Icon:     trayIcon(),
			Template: true,
			Title:    m.badge,
			Tooltip:  "mako",
			Menu: []ggui.MenuItem{
				ggui.MenuAction(T("Show mako"), "", m.showWindow),
				ggui.MenuAction(T("New session…"), "", func() { m.showWindow(); m.openNew("", "") }),
				ggui.MenuAction(T("Settings…"), "", func() { m.showWindow(); m.openSettings("") }),
				ggui.MenuSeparator(),
				ggui.MenuAction(T("Quit mako"), "", m.quitFromTray),
			},
		})
		return func() {
			m.tray.Remove()
			m.tray = nil
			// Out of tray mode, a hidden window would have no way back;
			// as the app closes, the window goes with it.
			if !ggui.Peek(m.Prefs).Tray {
				m.showWindow()
			}
		}
	})
}

// closeToTray decides a press of the window's close button in tray mode:
// it hides the window and reports true, unless a quit asked for the close.
func (m *model) closeToTray() bool {
	quit := m.quitAsked
	m.quitAsked = false
	if quit || m.quitting || !ggui.Peek(m.Prefs).Tray {
		return false
	}
	m.hideWindow()
	return true
}

// hideWindow hides the window into the tray, and the app out of the Dock
// when the settings ask.
func (m *model) hideWindow() {
	m.windowHidden = true
	if m.window == nil {
		return
	}
	m.window.Hide()
	if ggui.Peek(m.Prefs).HideDock {
		ggui.SetDockIcon(false)
	}
}

// showWindow brings the window back from the tray, and the app to the Dock.
func (m *model) showWindow() {
	m.windowHidden = false
	if m.window == nil {
		return
	}
	ggui.SetDockIcon(true)
	m.window.Show()
	m.window.Focus()
}

// toggleWindow shows and focuses the main window when hidden or unfocused, and
// hides it back to the tray when visible, focused, and tray mode is enabled.
func (m *model) toggleWindow() {
	if m == nil {
		return
	}
	if m.windowHidden || (m.window != nil && !ggui.Peek(m.window.Focused())) {
		m.showWindow()
		return
	}
	if ggui.Peek(m.Prefs).Tray {
		m.hideWindow()
		return
	}
	m.showWindow()
}

func (m *model) globalShortcutSupportedNow() bool {
	if m != nil && m.globalShortcutSupported != nil {
		return m.globalShortcutSupported()
	}
	return ggui.GlobalShortcutSupported()
}

// setGlobalToggleShortcut validates and configures an optional system-wide
// shortcut chord that toggles the main window. Passing "" disables it.
func (m *model) setGlobalToggleShortcut(chord string) error {
	if m == nil || m.GlobalToggleShortcut == nil {
		return nil
	}
	chord = strings.TrimSpace(chord)
	if chord == "" {
		m.GlobalToggleShortcut.Set("")
		return nil
	}
	canon, ok := canonicalShortcutChord(chord)
	if !ok {
		return fmt.Errorf("invalid global shortcut chord %q", chord)
	}
	m.GlobalToggleShortcut.Set(canon)
	return nil
}

// bindGlobalToggleShortcut registers the configured OS-wide toggle-window
// shortcut when supported and non-empty, cleaning up automatically when the
// chord changes or the app shuts down. When unconfigured (""), no OS hotkey is
// grabbed.
func bindGlobalToggleShortcut(app *ggui.App, m *model) {
	if m == nil || m.GlobalToggleShortcut == nil {
		return
	}
	ggui.Effect(func() ggui.Cleanup {
		chord := strings.TrimSpace(m.GlobalToggleShortcut.Get())
		if chord == "" || !m.globalShortcutSupportedNow() {
			return nil
		}
		var (
			remove func()
			err    error
		)
		if m.globalShortcutRegister != nil {
			remove, err = m.globalShortcutRegister(chord, m.toggleWindow)
		} else if app != nil {
			var h *ggui.GlobalShortcutHandle
			h, err = app.GlobalShortcut(chord, m.toggleWindow)
			if h != nil {
				remove = h.Remove
			}
		}
		if err != nil {
			log.Printf("mako: global shortcut %q: %v", chord, err)
			return nil
		}
		return remove
	})
}

// quitFromTray quits as ⌘Q does: files with unsaved changes ask first,
// over the window.
func (m *model) quitFromTray() {
	if len(m.dirtyDocs()) > 0 {
		m.showWindow()
		m.askQuit()
		return
	}
	m.quit()
}

// askQuit asks before quitting with files whose changes are unsaved.
func (m *model) askQuit() {
	m.askConfirm(confirmation{
		Title:  T("Quit without saving?"),
		Body:   T("Files you edited have unsaved changes, which are lost."),
		Action: T("Quit"),
		Run:    m.quit,
	})
}

// quit closes the window for good, past the tray and the question of
// unsaved files.
func (m *model) quit() {
	m.quitting = true
	if m.window != nil {
		m.window.Close()
	}
}

// setTrayTitle shows label, the count of sessions waiting for the user,
// beside the tray's icon, as the Dock's badge does.
func (m *model) setTrayTitle(label string) {
	m.badge = label
	if m.tray != nil {
		m.tray.SetTitle(label)
	}
}

// trayIcon is the tray's icon, a terminal, as a template macOS draws in
// the menu bar's color.
func trayIcon() image.Image {
	svg, err := iconset.Load("square-terminal")
	if err != nil {
		return nil
	}
	return svg.Image(trayIconSize)
}
