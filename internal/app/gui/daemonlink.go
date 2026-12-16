package gui

import (
	"cmp"
	"context"
	"errors"
	"time"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// The desktop app is a pure client of a standalone makod daemon:
//
//	auto      connect to a running daemon, or spawn a detached local makod on
//	          demand so sessions survive when the desktop app quits
//	external  only connect to a daemon managed separately; never auto-spawn
//
// Legacy gui.json files with daemon_mode="embedded" normalize to "auto".

// daemonState is what the settings page and sidebar report about the daemon
// connection. It is comparable so unchanged states do not notify.
type daemonState struct {
	Mode     string // "external" once decided, or "" while probing
	Starting bool
	Stopped  bool   // local daemon was stopped explicitly from Settings
	Addr     string // socket address the window talks through
	Err      string
	Since    time.Time
}

// externalAddr is the socket of the makod the window looks for: the
// settings', else the -daemon flag's, else the one of this machine's
// configuration directory.
func (m *model) externalAddr() string {
	return cmp.Or(signal.Peek(m.Prefs).Daemon, m.link.addr) // newModel found the configuration's
}

// applyDaemonMode connects to the configured daemon according to DaemonMode.
// It runs on the UI goroutine.
func (m *model) applyDaemonMode() {
	switch signal.Peek(m.Prefs).DaemonMode {
	case "external":
		m.useExternal()
	default: // auto
		addr := m.externalAddr()
		m.link.setPending()
		m.settings.setDaemonState(func(s *daemonState) { s.Mode, s.Stopped, s.Err = "", false, "" })
		go func() {
			err := probeDaemon(context.Background(), addr)
			m.post(func() {
				if signal.Peek(m.Prefs).DaemonMode != "auto" {
					return // the setting moved on while probing
				}
				if !client.Unreachable(err) {
					m.useExternal()
				} else {
					m.startAutoDaemon(addr)
				}
			})
		}()
	}
}

func (m *model) useExternal() {
	addr := m.externalAddr()
	m.settings.setDaemonState(func(s *daemonState) { *s = daemonState{Mode: "external", Addr: addr, Since: time.Now()} })
	m.setLink("")
}

// startAutoDaemon starts a detached standalone makod process on the default
// local socket when none is running. UI goroutine.
func (m *model) startAutoDaemon(addr string) {
	if !isDefaultDaemonSocket(addr) {
		m.useExternal()
		return
	}
	m.link.setPending()
	m.settings.setDaemonState(func(s *daemonState) {
		*s = daemonState{Mode: "external", Starting: true, Addr: addr}
	})
	m.link.hangUp()
	gen := m.settings.nextDaemonGen()
	post := m.post
	spawner := getDetachedDaemonSpawner()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		err := startDetachedDaemonWith(ctx, addr, spawner)
		post(func() {
			if m.settings.daemonGenNow() != gen || signal.Peek(m.Prefs).DaemonMode != "auto" {
				return
			}
			if err == nil {
				m.useExternal()
				return
			}
			m.settings.setDaemonState(func(s *daemonState) {
				*s = daemonState{Mode: "external", Stopped: true, Addr: addr, Err: err.Error()}
			})
			m.sessions.setConnError(err.Error())
		})
	}()
}

// recoverLocalDaemon takes err, which a request of the daemon failed with,
// and starts the local daemon again when auto mode's daemon is gone. Otherwise
// it calls show, which surfaces err in the window without dropping healthy
// terminals. UI goroutine.
func (m *model) recoverLocalDaemon(err error, show func()) {
	if signal.Peek(m.Prefs).DaemonMode != "auto" {
		show()
		return
	}
	s := signal.Peek(m.settings.DaemonState)
	if s.Mode != "external" || s.Starting || s.Stopped {
		show()
		return
	}
	// An error the daemon answered with is not the loss of it.
	if _, ok := errors.AsType[*protocol.CodedError](err); ok {
		show()
		return
	}
	if !m.settings.beginDaemonProbe() {
		return // the probe under way says what this one would
	}
	addr := m.externalAddr()
	gen := m.settings.daemonGenNow()
	post := m.post
	go func() {
		dialErr := confirmDaemonGone(context.Background(), func(ctx context.Context) error {
			return probeDaemon(ctx, addr)
		}, daemonRecheckDelay)
		post(func() {
			m.settings.endDaemonProbe()
			if m.settings.daemonGenNow() != gen || signal.Peek(m.Prefs).DaemonMode != "auto" {
				return // the daemon in use changed while probing
			}
			if !client.Unreachable(dialErr) {
				show()
				return
			}
			m.sessions.resetConn()
			m.startAutoDaemon(addr)
		})
	}()
}

const (
	// daemonProbeTimeout bounds one health probe of the local daemon. A
	// daemon busy starting up, or a machine waking from sleep, can take more
	// than a second to greet; a probe cut short there would be taken for the
	// daemon's loss.
	daemonProbeTimeout = 4 * time.Second
	// daemonRecheckDelay is how long recoverLocalDaemon waits before probing
	// once more a daemon that refused it.
	daemonRecheckDelay = 250 * time.Millisecond
)

// probeDaemon dials the daemon at addr within daemonProbeTimeout and hangs
// up, returning the dial's error.
func probeDaemon(ctx context.Context, addr string) error {
	ctx, cancel := context.WithTimeout(ctx, daemonProbeTimeout)
	defer cancel()
	c, err := client.Dial(ctx, addr)
	if err == nil {
		_ = c.Close()
	}
	return err
}

// confirmDaemonGone runs probe, and when it finds the daemon unreachable,
// once more after delay. Restarting the daemon unlinks every terminal and
// watch the window holds, so a single refused connection, as a daemon
// re-binding its socket answers with, is not taken for its loss. It returns
// the last probe's error.
func confirmDaemonGone(ctx context.Context, probe func(context.Context) error, delay time.Duration) error {
	err := probe(ctx)
	if !client.Unreachable(err) {
		return err
	}
	t := time.NewTimer(delay)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
		return err
	}
	return probe(ctx)
}

// canControlExternal reports whether s refers to a local standalone daemon on
// the default MAKO_HOME socket that Settings can start, stop, restart, and
// inspect logs for.
func canControlExternal(s daemonState) bool {
	return s.Mode == "external" && isDefaultDaemonSocket(s.Addr)
}

// stopExternal stops the local standalone daemon and marks it stopped so auto
// mode does not immediately respawn it until the user clicks Start.
func (m *model) stopExternal(killSessions bool) {
	addr := m.externalAddr()
	if !isDefaultDaemonSocket(addr) {
		return
	}
	m.link.setPending()
	m.settings.setDaemonState(func(s *daemonState) {
		*s = daemonState{Mode: "external", Starting: true, Addr: addr}
	})
	m.link.hangUp()
	gen := m.settings.nextDaemonGen()
	post := m.post
	stopper := getDetachedDaemonStopper()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		defer cancel()
		err := stopDetachedDaemonWith(ctx, addr, killSessions, stopper)
		post(func() {
			if m.settings.daemonGenNow() != gen {
				return
			}
			if err != nil {
				m.settings.setDaemonState(func(s *daemonState) {
					s.Starting = false
					s.Err = err.Error()
				})
				m.useExternal()
				return
			}
			m.unlink(T("The daemon is stopped."))
			m.settings.setDaemonState(func(s *daemonState) {
				*s = daemonState{Mode: "external", Stopped: true, Addr: addr}
			})
		})
	}()
}

// startExternal starts a detached local daemon on the default socket and links
// the window to it.
func (m *model) startExternal() {
	addr := m.externalAddr()
	if !isDefaultDaemonSocket(addr) {
		return
	}
	m.link.setPending()
	m.settings.setDaemonState(func(s *daemonState) {
		*s = daemonState{Mode: "external", Starting: true, Addr: addr}
	})
	m.link.hangUp()
	gen := m.settings.nextDaemonGen()
	post := m.post
	spawner := getDetachedDaemonSpawner()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		err := startDetachedDaemonWith(ctx, addr, spawner)
		post(func() {
			if m.settings.daemonGenNow() != gen {
				return
			}
			if err != nil {
				m.settings.setDaemonState(func(s *daemonState) {
					*s = daemonState{Mode: "external", Stopped: true, Addr: addr, Err: err.Error()}
				})
				return
			}
			m.useExternal()
		})
	}()
}

// restartExternal stops the local standalone daemon and launches a new one in
// its place.
func (m *model) restartExternal() {
	addr := m.externalAddr()
	if !isDefaultDaemonSocket(addr) {
		return
	}
	m.link.setPending()
	m.settings.setDaemonState(func(s *daemonState) {
		*s = daemonState{Mode: "external", Starting: true, Addr: addr}
	})
	m.link.hangUp()
	gen := m.settings.nextDaemonGen()
	post := m.post
	spawner := getDetachedDaemonSpawner()
	stopper := getDetachedDaemonStopper()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := stopDetachedDaemonWith(ctx, addr, false, stopper); err != nil {
			post(func() {
				if m.settings.daemonGenNow() != gen {
					return
				}
				m.settings.setDaemonState(func(s *daemonState) {
					s.Starting = false
					s.Err = err.Error()
				})
				m.useExternal()
			})
			return
		}
		err := startDetachedDaemonWith(ctx, addr, spawner)
		post(func() {
			if m.settings.daemonGenNow() != gen {
				return
			}
			if err != nil {
				m.settings.setDaemonState(func(s *daemonState) {
					*s = daemonState{Mode: "external", Stopped: true, Addr: addr, Err: err.Error()}
				})
				return
			}
			m.useExternal()
		})
	}()
}

func (m *model) restartLocalDaemon() {
	m.restartExternal()
}

// localRunningSessions counts running and starting sessions on the local daemon.
func (m *model) localRunningSessions() int {
	s := signal.Peek(m.settings.DaemonState)
	if !canControlExternal(s) || !m.sessions.peekConn().OK {
		return 0
	}
	self := m.sessions.selfID()
	n := 0
	for _, sess := range m.sessions.peekList() {
		if sess.GetNodeId() == self && (sess.GetState() == protocol.StateRunning || sess.GetState() == protocol.StateStarting) {
			n++
		}
	}
	return n
}

// guardStop asks what to do with live sessions before stopping the local daemon.
func (m *model) guardStop() {
	if m.localRunningSessions() == 0 {
		m.stopExternal(false)
		return
	}
	m.askConfirm(confirmation{
		Title:           T("Stop the daemon?"),
		Body:            T("By default, sessions keep running and reconnect when the daemon starts again. You can also close all running sessions on this node."),
		SecondaryAction: T("Stop daemon only (keep sessions)"),
		SecondaryRun:    func() { m.stopExternal(false) },
		Action:          T("Stop daemon and close sessions"),
		Run:             func() { m.stopExternal(true) },
	})
}

func (m *model) setDaemonMode(mode string) {
	signal.Update(m.Prefs, func(p prefs) prefs { p.DaemonMode = mode; return p })
}
