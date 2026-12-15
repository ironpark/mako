package gui

import (
	"context"
	"image"
	"log"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ship/updater"

	"github.com/ironpark/mako/internal/app/gui/iconset"
	"github.com/ironpark/mako/internal/app/gui/signal"
)

// quitDaemonAction records what shutdown should do with the local standalone
// daemon when the app exits.
type quitDaemonAction int

const (
	quitDaemonAuto     quitDaemonAction = iota // follow Prefs.DaemonOnQuit
	quitDaemonKeep                             // leave the local daemon running
	quitDaemonStopOnly                         // stop local makod, keep sessions running
	quitDaemonStopAll                          // stop local makod and close local sessions
)

// In tray mode the app lives on in the menu bar's status area when its
// window is closed: the window hides, and the app's daemon, with the
// sessions it runs, carries on. The icon's menu, or the Dock's, brings the
// window back; a quit, from the menu or with ⌘Q, quits. With HideDock the
// app also leaves the Dock while its window is hidden. It comes back with
// the window, which without the Dock has no menu bar and no place in ⌘-Tab.

// trayIconSize is the tray icon's side in pixels: 18 points at 2×.
const trayIconSize = 36

func (m *model) traySupportedNow() bool {
	if m != nil && m.traySupported != nil {
		return m.traySupported()
	}
	return ggui.TraySupported()
}

// trayMode puts the icon in the tray while the settings ask for it, and
// has the close button hide the window rather than close it. It runs under
// the app's owner, on the UI thread.
func trayMode(app *ggui.App, m *model) {
	app.OnQuitRequest(func() { m.chrome.markQuitAsked() })
	app.OnReopen(m.showWindow)
	bindGlobalToggleShortcut(app, m)
	signal.Effect(func(read ggui.Read) ggui.Cleanup {
		app.SetHideDockInTray(read.Get(m.Prefs).HideDock)
		return nil
	})
	on := ggui.Map(m.Prefs, func(p prefs) bool { return p.Tray })
	signal.Effect(func(read ggui.Read) ggui.Cleanup {
		if !read.Get(on) || !m.traySupportedNow() {
			return nil
		}
		badge := m.chrome.currentBadge()
		m.chrome.setTray(app.AddTray(ggui.TrayConfig{
			Icon:     trayIcon(),
			Template: true,
			Title:    badge,
			Tooltip:  "mako",
			Menu:     m.trayMenuItems(),
			OnClick:  m.toggleWindow,
		}))
		first := true
		signal.Effect(func(read ggui.Read) ggui.Cleanup {
			// Rebuild tray labels when language or update availability changes.
			_ = read.Get(m.Prefs).Language
			if m.updater != nil {
				if ctrl := read.Get(m.updater.Ctrl); ctrl != nil {
					_ = read.Get(ctrl.Phase)
					_ = read.Get(ctrl.Release)
				}
			}
			if first {
				first = false
				return nil
			}
			if tr := m.chrome.trayHandle(); tr != nil {
				tr.SetMenu(m.trayMenuItems()...)
			}
			return nil
		})
		return func() {
			m.chrome.trayHandle().Remove()
			m.chrome.setTray(nil)
			// Out of tray mode, a hidden window would have no way back;
			// as the app closes, the window goes with it.
			if !signal.Peek(m.Prefs).Tray {
				m.showWindow()
			}
		}
	})
}

// closeToTray decides a press of the window's close button in tray mode:
// it hides the window and reports true, unless a quit asked for the close.
func (m *model) closeToTray() bool {
	if !m.chrome.consumeCloseToTray(signal.Peek(m.Prefs).Tray, m.traySupportedNow()) {
		return false
	}
	m.hideWindow()
	return true
}

// hideWindow hides the app's windows into the tray, and takes the app out of
// the macOS Dock when HideDock is enabled (configured via App.SetHideDockInTray).
func (m *model) hideWindow() {
	m.chrome.markHidden()
	defer m.syncClientActionsState()
	if m.app != nil {
		m.app.HideToTray()
		return
	}
	if m.window == nil {
		return
	}
	m.window.Hide()
	if signal.Peek(m.Prefs).HideDock {
		ggui.SetDockIcon(false)
	}
}

// showWindow brings the window (and any secondary windows hidden with it) back
// from the tray, restoring minimized windows and returning the app to the Dock
// on macOS.
func (m *model) showWindow() {
	m.chrome.markShown()
	defer m.syncClientActionsState()
	if m.app != nil {
		m.app.ShowFromTray()
		return
	}
	if m.window == nil {
		return
	}
	ggui.SetDockIcon(true)
	if signal.Peek(m.window.State()) == ggui.WindowMinimized {
		m.window.Restore()
	}
	m.window.Show()
	m.window.Focus()
}

// toggleWindow shows and focuses the main window when hidden or unfocused, and
// hides it back to the tray when visible, focused, and tray mode is enabled.
func (m *model) toggleWindow() {
	if m == nil {
		return
	}
	if m.chrome.isWindowHidden() || (m.window != nil && !signal.Peek(m.window.Focused())) {
		m.showWindow()
		return
	}
	if signal.Peek(m.Prefs).Tray {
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
	if m == nil {
		return nil
	}
	return m.chrome.setGlobalToggleShortcut(chord)
}

// bindGlobalToggleShortcut registers the configured OS-wide toggle-window
// shortcut when supported and non-empty, cleaning up automatically when the
// chord changes or the app shuts down. When unconfigured (""), no OS hotkey is
// grabbed.
func bindGlobalToggleShortcut(app *ggui.App, m *model) {
	if m == nil || m.chrome == nil || m.chrome.GlobalToggleShortcut == nil {
		return
	}
	signal.Effect(func(read ggui.Read) ggui.Cleanup {
		chord := strings.TrimSpace(read.Get(m.chrome.GlobalToggleShortcut))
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

// trayMenuItems builds the tray icon's menu entries.
func (m *model) trayMenuItems() []ggui.MenuItem {
	canStop := ggui.Derived(func(read ggui.Read) bool {
		s := read.Get(m.settings.DaemonState)
		return canControlExternal(s) && !s.Stopped && m.sessions.conn().OK
	})
	updateLabel := T("Check for updates…")
	updateAction := m.checkForUpdates
	if ctrl := m.updaterController(); ctrl != nil {
		switch signal.Peek(ctrl.Phase) {
		case updater.PhaseAvailable:
			if rel := signal.Peek(ctrl.Release); rel != nil && rel.DisplayVersion() != "" {
				updateLabel = Tf("Update available (%s)…", rel.DisplayVersion())
				updateAction = m.openUpdaterDialog
			}
		case updater.PhaseReadyToInstall:
			updateLabel = T("Install update…")
			updateAction = m.openUpdaterDialog
		}
	}
	return []ggui.MenuItem{
		ggui.MenuAction(T("Show mako"), "", m.showWindow),
		ggui.MenuAction(T("New session…"), "", func() { m.showWindow(); m.openNew("", "") }),
		ggui.MenuAction(updateLabel, "", updateAction),
		ggui.MenuAction(T("Settings…"), "", func() { m.showWindow(); m.openSettings("") }),
		ggui.MenuSeparator(),
		ggui.MenuAction(T("Quit mako"), "", m.quitFromTray),
		ggui.MenuAction(T("Quit and stop daemon"), "", m.quitAndStopDaemon).BindEnabled(canStop),
	}
}

// canStopLocalDaemon reports whether this window is talking to a running local
// standalone daemon on the default MAKO_HOME socket that can be stopped.
func (m *model) canStopLocalDaemon() bool {
	if m == nil || m.settings.DaemonState == nil || m.sessions.Conn == nil {
		return false
	}
	s := signal.Peek(m.settings.DaemonState)
	return canControlExternal(s) && !s.Stopped && m.sessions.peekConn().OK
}

// handleCloseRequest decides whether the main window should close, hide to the
// tray, or prompt the user before quitting.
func (m *model) handleCloseRequest() bool {
	if m.closeToTray() {
		return false
	}
	if m.chrome.isQuitting() {
		return true
	}
	return m.confirmOrQuit(false)
}

// quitFromTray quits as ⌘Q does: unsaved files or the daemon-on-quit prompt
// ask first over the window.
func (m *model) quitFromTray() {
	if m.confirmOrQuit(true) {
		m.quitWithDaemon(quitDaemonAuto)
	}
}

// confirmOrQuit checks whether quitting needs user confirmation (unsaved files
// and/or the daemon-on-quit "ask" preference). It returns true when the app may
// exit immediately, or false after opening a confirmation dialog.
func (m *model) confirmOrQuit(fromTray bool) bool {
	dirty := len(m.dirtyDocs()) > 0
	askDaemon := signal.Peek(m.Prefs).DaemonOnQuit == daemonOnQuitAsk && m.canStopLocalDaemon()
	if !dirty && !askDaemon {
		m.chrome.setQuitDaemon(quitDaemonAuto)
		return true
	}
	if fromTray || m.chrome.isWindowHidden() {
		m.showWindow()
	}
	switch {
	case dirty && askDaemon:
		m.askConfirm(confirmation{
			Title:           T("Quit without saving?"),
			Body:            T("Files you edited have unsaved changes, which are lost. Choose whether to leave the local daemon running or stop it."),
			SecondaryAction: T("Quit (keep daemon)"),
			SecondaryRun:    func() { m.quitWithDaemon(quitDaemonKeep) },
			Action:          T("Quit and stop daemon"),
			Run:             func() { m.quitWithDaemon(quitDaemonStopOnly) },
		})
	case askDaemon:
		m.askConfirm(confirmation{
			Title:           T("Quit mako?"),
			Body:            T("The local daemon is running on this machine. Stop it when quitting (running sessions can reconnect later), or leave it running in the background?"),
			SecondaryAction: T("Quit (keep daemon)"),
			SecondaryRun:    func() { m.quitWithDaemon(quitDaemonKeep) },
			Action:          T("Quit and stop daemon"),
			Run:             func() { m.quitWithDaemon(quitDaemonStopOnly) },
			Safe:            true,
		})
	default:
		m.askQuit()
	}
	return false
}

// quitAndStopDaemon quits the app and stops the local standalone daemon, asking
// about active local sessions or unsaved documents when present.
func (m *model) quitAndStopDaemon() {
	if !m.canStopLocalDaemon() {
		m.quitFromTray()
		return
	}
	dirty := len(m.dirtyDocs()) > 0
	running := m.localRunningSessions()
	if !dirty && running == 0 {
		m.quitWithDaemon(quitDaemonStopOnly)
		return
	}
	if m.chrome.isWindowHidden() {
		m.showWindow()
	}
	if running > 0 {
		body := T("By default, sessions keep running and reconnect when the daemon starts again. You can also close all running sessions on this node.")
		if dirty {
			body = T("Files you edited have unsaved changes, which are lost. By default, sessions keep running and reconnect when the daemon starts again, or you can close all running sessions on this node.")
		}
		m.askConfirm(confirmation{
			Title:           T("Quit and stop the daemon?"),
			Body:            body,
			SecondaryAction: T("Stop daemon only (keep sessions)"),
			SecondaryRun:    func() { m.quitWithDaemon(quitDaemonStopOnly) },
			Action:          T("Stop daemon and close sessions"),
			Run:             func() { m.quitWithDaemon(quitDaemonStopAll) },
		})
		return
	}
	m.askConfirm(confirmation{
		Title:  T("Quit without saving?"),
		Body:   T("Files you edited have unsaved changes, which are lost. The local daemon will also be stopped."),
		Action: T("Quit and stop daemon"),
		Run:    func() { m.quitWithDaemon(quitDaemonStopOnly) },
	})
}

// askQuit asks before quitting with files whose changes are unsaved.
func (m *model) askQuit() {
	m.askConfirm(confirmation{
		Title:  T("Quit without saving?"),
		Body:   T("Files you edited have unsaved changes, which are lost."),
		Action: T("Quit"),
		Run:    func() { m.quitWithDaemon(quitDaemonAuto) },
	})
}

// quitWithDaemon records the chosen local daemon shutdown action and quits.
func (m *model) quitWithDaemon(action quitDaemonAction) {
	m.chrome.setQuitDaemon(action)
	m.quit()
}

// quit closes the app for good, past the tray, secondary windows, and the
// question of unsaved files.
func (m *model) quit() {
	m.chrome.markQuitting()
	if m.app != nil {
		m.app.Quit()
		return
	}
	if m.window != nil {
		m.window.Close()
	}
}

// daemonStopPlan returns whether shutdown should stop the local standalone
// daemon and whether it should also close local sessions.
func (m *model) daemonStopPlan() (stop bool, killSessions bool) {
	return m.chrome.daemonStopPlan(signal.Peek(m.Prefs).DaemonOnQuit)
}

// stopDaemonOnShutdown stops the local default-socket daemon during shutdown
// when configured by Prefs.DaemonOnQuit or explicitly requested on quit.
func (m *model) stopDaemonOnShutdown() {
	shouldStop, killSessions := m.daemonStopPlan()
	if !shouldStop {
		return
	}
	s := signal.Peek(m.settings.DaemonState)
	if !canControlExternal(s) || s.Stopped {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := stopDetachedDaemonWith(ctx, s.Addr, killSessions, getDetachedDaemonStopper()); err != nil {
		log.Printf("mako: stop daemon on quit: %v", err)
	}
}

// setTrayTitle shows label, the count of sessions waiting for the user,
// beside the tray's icon on macOS and in its tooltip on Windows.
func (m *model) setTrayTitle(label string) { m.chrome.setBadge(label) }

// trayIcon is the tray's icon, a terminal, as a template macOS draws in
// the menu bar's color.
func trayIcon() image.Image {
	svg, err := iconset.Load("square-terminal")
	if err != nil {
		return nil
	}
	return svg.Image(trayIconSize)
}
