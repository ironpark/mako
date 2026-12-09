package gui

import (
	"context"
	"fmt"
	"image"
	"log"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ship/updater"

	"github.com/ironpark/mako/internal/app/gui/iconset"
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

func trayTooltip(badge string) string {
	badge = strings.TrimSpace(badge)
	if badge == "" {
		return "mako"
	}
	return "mako (" + badge + ")"
}

// trayMode puts the icon in the tray while the settings ask for it, and
// has the close button hide the window rather than close it. It runs under
// the app's owner, on the UI thread.
func trayMode(app *ggui.App, m *model) {
	app.OnQuitRequest(func() { m.quitAsked = true })
	app.OnReopen(m.showWindow)
	bindGlobalToggleShortcut(app, m)
	on := ggui.Map(m.Prefs, func(p prefs) bool { return p.Tray })
	ggui.Effect(func() ggui.Cleanup {
		if !on.Get() || !m.traySupportedNow() {
			return nil
		}
		m.tray = app.AddTray(ggui.TrayConfig{
			Icon:     trayIcon(),
			Template: true,
			Title:    m.badge,
			Tooltip:  trayTooltip(m.badge),
			Menu:     m.trayMenuItems(),
		})
		first := true
		ggui.Effect(func() ggui.Cleanup {
			// Rebuild tray labels when language or update availability changes.
			_ = m.Prefs.Get().Language
			if m.updater != nil {
				if ctrl := m.updater.Ctrl.Get(); ctrl != nil {
					_ = ctrl.Phase.Get()
					_ = ctrl.Release.Get()
				}
			}
			if first {
				first = false
				return nil
			}
			if m.tray != nil {
				m.tray.SetMenu(m.trayMenuItems()...)
			}
			return nil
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
	if quit || m.quitting || !ggui.Peek(m.Prefs).Tray || !m.traySupportedNow() {
		return false
	}
	m.hideWindow()
	return true
}

// hideWindow hides the app's windows into the tray, and takes the app out of
// the macOS Dock when HideDock is enabled.
func (m *model) hideWindow() {
	m.windowHidden = true
	if m.app != nil {
		if runtime.GOOS != "darwin" || ggui.Peek(m.Prefs).HideDock {
			m.hiddenWins = nil
			m.app.HideToTray()
			return
		}
		var hidden []*ggui.Window
		for _, w := range m.app.Windows() {
			if w.Visible() {
				hidden = append(hidden, w)
				w.Hide()
			}
		}
		m.hiddenWins = hidden
		return
	}
	if m.window == nil {
		return
	}
	m.window.Hide()
	if ggui.Peek(m.Prefs).HideDock {
		ggui.SetDockIcon(false)
	}
}

// showWindow brings the window (and any secondary windows hidden with it) back
// from the tray, restoring minimized windows on Windows and returning the app
// to the Dock on macOS.
func (m *model) showWindow() {
	m.windowHidden = false
	if m.app != nil {
		if len(m.hiddenWins) > 0 {
			ggui.SetDockIcon(true)
			wins := slices.DeleteFunc(m.hiddenWins, (*ggui.Window).Closed)
			m.hiddenWins = nil
			for _, w := range wins {
				if ggui.Peek(w.State()) == ggui.WindowMinimized {
					w.Restore()
				}
				w.Show()
			}
			if m.window != nil && !m.window.Closed() {
				m.window.Focus()
			} else if len(wins) > 0 {
				wins[0].Focus()
			}
			return
		}
		m.app.ShowFromTray()
		if m.window != nil && !m.window.Closed() {
			if ggui.Peek(m.window.State()) == ggui.WindowMinimized {
				m.window.Restore()
			}
			m.window.Show()
			m.window.Focus()
		}
		return
	}
	if m.window == nil {
		return
	}
	ggui.SetDockIcon(true)
	if ggui.Peek(m.window.State()) == ggui.WindowMinimized {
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

// trayMenuItems builds the tray icon's menu entries.
func (m *model) trayMenuItems() []ggui.MenuItem {
	canStop := ggui.Derived(func() bool {
		s := m.settings.DaemonState.Get()
		return canControlExternal(s) && !s.Stopped && m.sessions.conn().OK
	})
	updateLabel := T("Check for updates…")
	updateAction := m.checkForUpdates
	if ctrl := m.updaterController(); ctrl != nil {
		switch ggui.Peek(ctrl.Phase) {
		case updater.PhaseAvailable:
			if rel := ggui.Peek(ctrl.Release); rel != nil && rel.DisplayVersion() != "" {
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
	s := ggui.Peek(m.settings.DaemonState)
	return canControlExternal(s) && !s.Stopped && m.sessions.peekConn().OK
}

// handleCloseRequest decides whether the main window should close, hide to the
// tray, or prompt the user before quitting.
func (m *model) handleCloseRequest() bool {
	if m.closeToTray() {
		return false
	}
	if m.quitting {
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
	askDaemon := ggui.Peek(m.Prefs).DaemonOnQuit == daemonOnQuitAsk && m.canStopLocalDaemon()
	if !dirty && !askDaemon {
		m.quitDaemon = quitDaemonAuto
		return true
	}
	if fromTray || m.windowHidden {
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
	if m.windowHidden {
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
	m.quitDaemon = action
	m.quit()
}

// quit closes the app for good, past the tray, secondary windows, and the
// question of unsaved files.
func (m *model) quit() {
	m.quitting = true
	m.quitAsked = true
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
	switch m.quitDaemon {
	case quitDaemonKeep:
		return false, false
	case quitDaemonStopOnly:
		return true, false
	case quitDaemonStopAll:
		return true, true
	default:
		switch ggui.Peek(m.Prefs).DaemonOnQuit {
		case daemonOnQuitStop:
			return true, false
		case daemonOnQuitStopAll:
			return true, true
		default:
			return false, false
		}
	}
}

// stopDaemonOnShutdown stops the local default-socket daemon during shutdown
// when configured by Prefs.DaemonOnQuit or explicitly requested on quit.
func (m *model) stopDaemonOnShutdown() {
	shouldStop, killSessions := m.daemonStopPlan()
	if !shouldStop {
		return
	}
	s := ggui.Peek(m.settings.DaemonState)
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
func (m *model) setTrayTitle(label string) {
	m.badge = label
	if m.tray != nil {
		m.tray.SetTitle(label)
		m.tray.SetTooltip(trayTooltip(label))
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
