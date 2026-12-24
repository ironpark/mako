package gui

import (
	"context"
	"path/filepath"
	"sync"
	"testing"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/mesh/daemonctl"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestDaemonOnQuitPrefsNormalization(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())

	if got := (prefs{}).normalized().DaemonOnQuit; got != daemonOnQuitKeep {
		t.Fatalf("empty DaemonOnQuit normalized to %q, want %q", got, daemonOnQuitKeep)
	}
	if got := (prefs{DaemonOnQuit: "invalid"}).normalized().DaemonOnQuit; got != daemonOnQuitKeep {
		t.Fatalf("invalid DaemonOnQuit normalized to %q, want %q", got, daemonOnQuitKeep)
	}
	for _, want := range []string{daemonOnQuitKeep, daemonOnQuitAsk, daemonOnQuitStop, daemonOnQuitStopAll} {
		p := defaultPrefs()
		p.DaemonOnQuit = want
		if got := p.normalized().DaemonOnQuit; got != want {
			t.Fatalf("DaemonOnQuit %q normalized to %q", want, got)
		}
	}
}

func TestShutdownStopsLocalDaemonAccordingToPrefs(t *testing.T) {
	cases := []struct {
		name             string
		mode             string
		quitAction       quitDaemonAction
		useDefaultSocket bool
		alreadyStopped   bool
		wantStop         bool
		wantKillSessions bool
	}{
		{
			name:             "default keep leaves daemon running",
			mode:             daemonOnQuitKeep,
			useDefaultSocket: true,
			wantStop:         false,
		},
		{
			name:             "stop stops daemon and keeps sessions",
			mode:             daemonOnQuitStop,
			useDefaultSocket: true,
			wantStop:         true,
			wantKillSessions: false,
		},
		{
			name:             "stop_all stops daemon and closes sessions",
			mode:             daemonOnQuitStopAll,
			useDefaultSocket: true,
			wantStop:         true,
			wantKillSessions: true,
		},
		{
			name:             "ask without explicit choice leaves daemon running",
			mode:             daemonOnQuitAsk,
			useDefaultSocket: true,
			wantStop:         false,
		},
		{
			name:             "explicit keep overrides stop_all pref",
			mode:             daemonOnQuitStopAll,
			quitAction:       quitDaemonKeep,
			useDefaultSocket: true,
			wantStop:         false,
		},
		{
			name:             "explicit stop_only overrides keep pref",
			mode:             daemonOnQuitKeep,
			quitAction:       quitDaemonStopOnly,
			useDefaultSocket: true,
			wantStop:         true,
			wantKillSessions: false,
		},
		{
			name:             "explicit stop_all overrides keep pref",
			mode:             daemonOnQuitKeep,
			quitAction:       quitDaemonStopAll,
			useDefaultSocket: true,
			wantStop:         true,
			wantKillSessions: true,
		},
		{
			name:             "non-default external socket is never stopped",
			mode:             daemonOnQuitStopAll,
			useDefaultSocket: false,
			wantStop:         false,
		},
		{
			name:             "already stopped daemon is not stopped again",
			mode:             daemonOnQuitStopAll,
			useDefaultSocket: true,
			alreadyStopped:   true,
			wantStop:         false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("MAKO_HOME", home)
			sock, err := config.SocketPath(home)
			if err != nil {
				t.Fatalf("SocketPath: %v", err)
			}
			addr := sock
			if !tc.useDefaultSocket {
				addr = filepath.Join(t.TempDir(), "custom.sock")
			}

			var (
				mu    sync.Mutex
				calls []daemonctl.StopOptions
			)
			prev := SetDetachedDaemonStopper(func(_ context.Context, opts daemonctl.StopOptions) error {
				mu.Lock()
				calls = append(calls, opts)
				mu.Unlock()
				return nil
			})
			t.Cleanup(func() { SetDetachedDaemonStopper(prev) })

			m := newModel(config.Default(), addr)
			signal.Update(m.Prefs, func(p prefs) prefs {
				p.DaemonOnQuit = tc.mode
				return p
			})
			signal.Set(m.settings.DaemonState, daemonState{
				Mode:    "external",
				Addr:    addr,
				Stopped: tc.alreadyStopped,
			})
			signal.Set(m.sessions.Conn, connState{OK: !tc.alreadyStopped})
			m.chrome.quitDaemon = tc.quitAction

			m.shutdown()

			mu.Lock()
			got := append([]daemonctl.StopOptions(nil), calls...)
			mu.Unlock()

			if !tc.wantStop {
				if len(got) != 0 {
					t.Fatalf("unexpected daemon stop calls: %+v", got)
				}
				return
			}
			if len(got) != 1 {
				t.Fatalf("stop calls = %d, want 1 (%+v)", len(got), got)
			}
			if got[0].Addr != addr {
				t.Fatalf("stopped addr = %q, want %q", got[0].Addr, addr)
			}
			if got[0].KillSessions != tc.wantKillSessions {
				t.Fatalf("KillSessions = %v, want %v", got[0].KillSessions, tc.wantKillSessions)
			}
		})
	}
}

func TestCloseToTrayNeverTriggersQuitDaemonPrompt(t *testing.T) {
	home := t.TempDir()
	t.Setenv("MAKO_HOME", home)
	sock, err := config.SocketPath(home)
	if err != nil {
		t.Fatalf("SocketPath: %v", err)
	}

	m := newModel(config.Default(), sock)
	defer m.shutdown()
	m.traySupported = func() bool { return true }
	signal.Update(m.Prefs, func(p prefs) prefs {
		p.Tray = true
		p.DaemonOnQuit = daemonOnQuitAsk
		return p
	})
	signal.Set(m.settings.DaemonState, daemonState{Mode: "external", Addr: sock})
	signal.Set(m.sessions.Conn, connState{OK: true})

	// Closing the window in tray mode hides it without prompting or quitting.
	if m.handleCloseRequest() {
		t.Fatal("close button in tray mode closed window instead of hiding")
	}
	if !m.chrome.windowHidden {
		t.Fatal("window was not marked hidden")
	}
	if c := signal.Peek(m.overlays.Confirmation); c.Title != "" {
		t.Fatalf("unexpected confirmation dialog on hide to tray: %+v", c)
	}

	// ⌘Q (quitAsked=true) bypasses tray hide and shows the ask-on-quit confirmation.
	m.chrome.quitAsked = true
	if m.handleCloseRequest() {
		t.Fatal("ask-on-quit closed window without prompting")
	}
	if m.chrome.windowHidden {
		t.Fatal("window stayed hidden when ask-on-quit dialog opened")
	}
	c := signal.Peek(m.overlays.Confirmation)
	if c.Title != T("Quit mako?") || c.SecondaryAction != T("Quit (keep daemon)") || c.Action != T("Quit and stop daemon") {
		t.Fatalf("unexpected ask-on-quit dialog: %+v", c)
	}

	// Choosing keep daemon sets quitDaemonKeep and quitting.
	c.SecondaryRun()
	if m.chrome.quitDaemon != quitDaemonKeep || !m.chrome.quitting {
		t.Fatalf("after keep choice: quitDaemon=%v quitting=%v", m.chrome.quitDaemon, m.chrome.quitting)
	}
}

func TestQuitAndStopDaemonPromptsForActiveLocalSessions(t *testing.T) {
	home := t.TempDir()
	t.Setenv("MAKO_HOME", home)
	sock, err := config.SocketPath(home)
	if err != nil {
		t.Fatalf("SocketPath: %v", err)
	}

	var stops []daemonctl.StopOptions
	prev := SetDetachedDaemonStopper(func(_ context.Context, opts daemonctl.StopOptions) error {
		stops = append(stops, opts)
		return nil
	})
	t.Cleanup(func() { SetDetachedDaemonStopper(prev) })

	m := newModel(config.Default(), sock)
	signal.Set(m.settings.DaemonState, daemonState{Mode: "external", Addr: sock})
	signal.Set(m.sessions.Conn, connState{OK: true, Self: &protocol.Node{Id: "local-node", Name: "local"}})

	// With no active local sessions, quitAndStopDaemon proceeds directly with quitDaemonStopOnly.
	m.quitAndStopDaemon()
	if !m.chrome.quitting || m.chrome.quitDaemon != quitDaemonStopOnly {
		t.Fatalf("with 0 sessions: quitting=%v quitDaemon=%v, want true/stopOnly", m.chrome.quitting, m.chrome.quitDaemon)
	}
	if c := signal.Peek(m.overlays.Confirmation); c.Title != "" {
		t.Fatalf("unexpected confirmation with 0 sessions: %+v", c)
	}

	// Reset and add a running local session: now quitAndStopDaemon must ask.
	m.chrome.quitting = false
	m.chrome.quitAsked = false
	m.chrome.quitDaemon = quitDaemonAuto
	signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{
		{Id: "s1", NodeId: "local-node", Agent: "claude", State: protocol.StateRunning},
	})
	m.quitAndStopDaemon()
	if m.chrome.quitting {
		t.Fatal("quitAndStopDaemon quit without asking while a local session is running")
	}
	c := signal.Peek(m.overlays.Confirmation)
	if c.Title != T("Quit and stop the daemon?") {
		t.Fatalf("confirmation title = %q, want %q", c.Title, T("Quit and stop the daemon?"))
	}
	if c.SecondaryRun == nil || c.Run == nil {
		t.Fatalf("confirmation missing actions: %+v", c)
	}

	// Choosing primary action stops daemon and closes sessions.
	c.Run()
	if !m.chrome.quitting || m.chrome.quitDaemon != quitDaemonStopAll {
		t.Fatalf("after stop-all choice: quitting=%v quitDaemon=%v", m.chrome.quitting, m.chrome.quitDaemon)
	}

	// Choosing secondary action stops daemon only (keeps sessions).
	m.chrome.quitting = false
	m.chrome.quitDaemon = quitDaemonAuto
	c.SecondaryRun()
	if !m.chrome.quitting || m.chrome.quitDaemon != quitDaemonStopOnly {
		t.Fatalf("after stop-only choice: quitting=%v quitDaemon=%v", m.chrome.quitting, m.chrome.quitDaemon)
	}
	m.shutdown()
	if len(stops) != 1 || stops[0].Addr != sock || stops[0].KillSessions {
		t.Fatalf("shutdown stops = %+v, want 1 stop with KillSessions=false on %q", stops, sock)
	}
}

func TestDaemonSettingsRendersQuitBehaviorControl(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Set(m.settings.Page, "settings")
	signal.Set(m.settings.Section, "general")

	p := ggui.ProbeBuilder(func() ggui.Widget { return build(m) }, ggui.Sz(1200, 800))
	defer p.Close()
	defer m.shutdown()
	p.Setup(func() { setup(m) })
	p.Frame()

	// Changing DaemonOnQuit reacts cleanly without panicking.
	signal.Update(m.Prefs, func(pr prefs) prefs {
		pr.DaemonOnQuit = daemonOnQuitStop
		return pr
	})
	p.Frame()
	if got := signal.Peek(m.Prefs).DaemonOnQuit; got != daemonOnQuitStop {
		t.Fatalf("DaemonOnQuit = %q, want %q", got, daemonOnQuitStop)
	}
}
