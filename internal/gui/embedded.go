package gui

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"log/slog"
	"maps"
	"sync"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/ahp"
	"github.com/ironpark/mako/internal/client"
	"github.com/ironpark/mako/internal/config"
	"github.com/ironpark/mako/internal/daemon"
	"github.com/ironpark/mako/internal/daemonctl"
	"github.com/ironpark/mako/internal/protocol"
	"github.com/ironpark/mako/internal/transport"
)

// The app can start a daemon on demand so a machine needs nothing installed
// besides the app: the daemon mode setting chooses.
//
//	auto      use a daemon that is already running, else spawn a detached
//	          background daemon (falling back to in-process in unit probes)
//	embedded  always run the daemon inside the app process
//	external  only talk to a daemon started separately
//
// A detached or external daemon keeps its sessions running when the desktop
// app shuts down; an in-process embedded daemon ends its sessions on quit.

// daemonState is what the settings page and the sidebar say about where the
// daemon is. It is comparable, so an unchanged state does not notify.
type daemonState struct {
	Mode     string // what is in use: "embedded", "external", or "" while deciding
	Running  bool   // the app's own daemon is listening
	Starting bool
	Stopped  bool   // local external/detached daemon was stopped explicitly from Settings
	Addr     string // the address the window talks through
	Err      string
	InUse    bool // another makod runs on this configuration
	Since    time.Time
}

// embeddedDaemon runs one daemon.Daemon at a time inside the app.
type embeddedDaemon struct {
	logs *logRing

	mu     sync.Mutex
	cancel context.CancelFunc
	done   chan struct{}
}

func newEmbeddedDaemon() *embeddedDaemon { return &embeddedDaemon{logs: newLogRing(400)} }

// start runs a daemon on cfg. ready is called with a dialable address once
// it listens; exited when Run returns, with its error, including after stop.
// Both run on the daemon's goroutines.
func (e *embeddedDaemon) start(cfg config.Config, ready func(addr string), exited func(err error)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.cancel != nil {
		return
	}
	// The daemon gets its own copy: the settings page writes the app's.
	cfg.Agents = maps.Clone(cfg.Agents)
	log := slog.New(slog.NewTextHandler(e.logs, &slog.HandlerOptions{Level: slog.LevelInfo}))
	d := daemon.New(&cfg, log)
	d.SetAHP(func(ctx context.Context, c daemon.AHPRunConfig) {
		ahp.ServeDaemon(ctx, ahp.DaemonOptions{
			Dir: c.Dir, Run: c.Run, Config: c.Config, NodeID: c.NodeID, Log: c.Log, DialConn: c.DialConn, OnListen: c.OnListen,
		})
	})
	d.SetEmbedded(true)
	if path, err := config.Path(); err == nil {
		d.FollowAgents(path) // the agents page's saves apply to its next session
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	e.cancel, e.done = cancel, done
	go func() {
		err := d.Run(ctx)
		e.mu.Lock()
		if e.done == done {
			e.cancel, e.done = nil, nil
		}
		e.mu.Unlock()
		close(done)
		if err != nil {
			log.Error("daemon stopped", "err", err)
		}
		exited(err)
	}()
	go func() {
		select {
		case <-d.Ready():
			ready(d.Socket())
		case <-done:
		}
	}()
}

// stop ends the daemon and waits until its sessions are closed.
func (e *embeddedDaemon) stop() {
	e.mu.Lock()
	cancel, done := e.cancel, e.done
	e.cancel, e.done = nil, nil
	e.mu.Unlock()
	if cancel == nil {
		return
	}
	cancel()
	<-done
}

func (e *embeddedDaemon) running() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.cancel != nil
}

// externalAddr is the socket of the makod the window looks for: the
// settings', else the -daemon flag's, else the one of this machine's
// configuration directory.
func (m *model) externalAddr() string {
	return cmp.Or(ggui.Peek(m.Prefs).Daemon, m.link.addr) // newModel found the configuration's
}

// applyDaemonMode brings the daemon in line with the mode setting. It runs
// on the UI goroutine.
func (m *model) applyDaemonMode() {
	switch ggui.Peek(m.Prefs).DaemonMode {
	case "embedded":
		m.startEmbedded()
	case "external":
		m.stopEmbedded()
		m.useExternal()
	default: // auto
		if m.embedded.running() {
			return // already ours; probing its socket would find it
		}
		addr := m.externalAddr()
		m.link.setPending()
		m.setDaemonState(func(s *daemonState) { s.Mode, s.Err = "", "" })
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
			defer cancel()
			c, err := client.Dial(ctx, addr)
			if err == nil {
				_ = c.Close()
			}
			m.post(func() {
				if ggui.Peek(m.Prefs).DaemonMode != "auto" {
					return // the setting moved on while probing
				}
				if err == nil {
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
	m.setDaemonState(func(s *daemonState) { *s = daemonState{Mode: "external", Addr: addr, Since: time.Now()} })
	m.setLink("")
}

// startAutoDaemon starts a detached background daemon when supported so
// sessions continue running uninterrupted after mako-gui shuts down, falling
// back to an in-process embedded daemon otherwise. UI goroutine.
func (m *model) startAutoDaemon(addr string) {
	spawner := getDetachedDaemonSpawner()
	if spawner == nil || !isDefaultDaemonSocket(addr) {
		m.startEmbedded()
		return
	}
	m.link.setPending()
	m.setDaemonState(func(s *daemonState) {
		*s = daemonState{Mode: "external", Starting: true, Addr: addr}
	})
	m.link.hangUp()
	m.daemonGen++
	gen := m.daemonGen
	post := m.post
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		defer cancel()
		err := spawner(ctx, addr)
		post(func() {
			if m.daemonGen != gen || ggui.Peek(m.Prefs).DaemonMode != "auto" {
				return
			}
			if err == nil {
				m.useExternal()
				return
			}
			m.startEmbedded()
		})
	}()
}

// fallbackToEmbedded takes err, which a request of the daemon failed with,
// and starts the local daemon again when auto mode's external daemon is
// gone. Otherwise it calls show, which says err in the window: the daemon
// answered with it, or still takes connections, so the terminals attached
// to it stay. UI goroutine.
func (m *model) fallbackToEmbedded(err error, show func()) {
	if ggui.Peek(m.Prefs).DaemonMode != "auto" || m.embedded.running() {
		show()
		return
	}
	s := ggui.Peek(m.DaemonState)
	if s.Mode != "external" || s.Starting || s.Stopped {
		show()
		return
	}
	// An error the daemon answered with is not the loss of it.
	var coded *protocol.CodedError
	if errors.As(err, &coded) {
		show()
		return
	}
	if m.daemonProbing {
		return // the probe under way says what this one would
	}
	m.daemonProbing = true
	addr := m.externalAddr()
	gen := m.daemonGen
	post := m.post
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
		defer cancel()
		c, dialErr := client.Dial(ctx, addr)
		if dialErr == nil {
			_ = c.Close()
		}
		post(func() {
			m.daemonProbing = false
			if m.daemonGen != gen || ggui.Peek(m.Prefs).DaemonMode != "auto" {
				return // the daemon in use changed while probing
			}
			if dialErr == nil {
				show()
				return
			}
			m.Conn.Set(connState{})
			m.startAutoDaemon(addr)
		})
	}()
}

// startEmbedded runs the app's daemon on the node's configuration and
// points the window at it once it listens.
func (m *model) startEmbedded() {
	if m.embedded.running() {
		return
	}
	m.link.setPending()
	m.setDaemonState(func(s *daemonState) { *s = daemonState{Mode: "embedded", Starting: true} })
	m.link.hangUp()
	// A daemon stopped for a restart reports its exit after the next one
	// has started; the generation tells the two apart.
	m.daemonGen++
	gen := m.daemonGen
	post := m.post
	m.embedded.start(*m.cfg,
		func(addr string) {
			post(func() {
				if m.daemonGen != gen {
					return
				}
				m.setDaemonState(func(s *daemonState) {
					*s = daemonState{Mode: "embedded", Running: true, Addr: addr, Since: time.Now()}
				})
				m.setLink(addr)
			})
		},
		func(err error) {
			post(func() {
				if m.daemonGen != gen {
					return
				}
				if errors.Is(err, transport.ErrInUse) && ggui.Peek(m.Prefs).DaemonMode == "auto" {
					// Another daemon holds the configuration, as one still
					// reading the login shell's environment does before it
					// opens its socket: auto mode talks to that one.
					m.useExternal()
					return
				}
				m.setDaemonState(func(s *daemonState) {
					s.Running, s.Starting = false, false
					if err != nil {
						s.Err = err.Error()
						s.InUse = errors.Is(err, transport.ErrInUse)
					}
				})
			})
		})
}

// stopEmbedded ends the app's daemon, and with it the sessions it runs.
func (m *model) stopEmbedded() {
	if !m.embedded.running() {
		return
	}
	m.daemonGen++
	m.embedded.stop()
	m.unlink(T("The app's daemon is stopped."))
	m.setDaemonState(func(s *daemonState) { s.Running, s.Starting, s.Addr = false, false, "" })
}

func (m *model) restartEmbedded() {
	m.stopEmbedded()
	m.startEmbedded()
}

// canControlExternal reports whether s refers to a local external/detached
// daemon on the default MAKO_HOME socket that Settings can start, stop,
// restart, and inspect logs for.
func canControlExternal(s daemonState) bool {
	return s.Mode == "external" && isDefaultDaemonSocket(s.Addr)
}

// stopExternal stops the local detached/external daemon and marks it stopped
// so auto mode does not immediately respawn it until the user clicks Start.
func (m *model) stopExternal() {
	addr := m.externalAddr()
	if !isDefaultDaemonSocket(addr) {
		return
	}
	m.link.setPending()
	m.setDaemonState(func(s *daemonState) {
		*s = daemonState{Mode: "external", Starting: true, Addr: addr}
	})
	m.link.hangUp()
	m.daemonGen++
	gen := m.daemonGen
	post := m.post
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
		defer cancel()
		err := stopDetachedDaemon(ctx, addr)
		post(func() {
			if m.daemonGen != gen {
				return
			}
			if err != nil {
				m.setDaemonState(func(s *daemonState) {
					s.Starting = false
					s.Err = err.Error()
				})
				m.useExternal()
				return
			}
			m.unlink(T("The daemon is stopped."))
			m.setDaemonState(func(s *daemonState) {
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
	m.setDaemonState(func(s *daemonState) {
		*s = daemonState{Mode: "external", Starting: true, Addr: addr}
	})
	m.link.hangUp()
	m.daemonGen++
	gen := m.daemonGen
	post := m.post
	spawner := getDetachedDaemonSpawner()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		var err error
		if spawner != nil {
			err = spawner(ctx, addr)
		} else {
			_, err = daemonctl.Start(ctx, daemonctl.StartOptions{Addr: addr})
		}
		post(func() {
			if m.daemonGen != gen {
				return
			}
			if err != nil {
				m.setDaemonState(func(s *daemonState) {
					*s = daemonState{Mode: "external", Stopped: true, Addr: addr, Err: err.Error()}
				})
				return
			}
			m.useExternal()
		})
	}()
}

// restartExternal stops the local detached/external daemon and launches a new
// one in its place.
func (m *model) restartExternal() {
	addr := m.externalAddr()
	if !isDefaultDaemonSocket(addr) {
		return
	}
	m.link.setPending()
	m.setDaemonState(func(s *daemonState) {
		*s = daemonState{Mode: "external", Starting: true, Addr: addr}
	})
	m.link.hangUp()
	m.daemonGen++
	gen := m.daemonGen
	post := m.post
	spawner := getDetachedDaemonSpawner()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if err := stopDetachedDaemon(ctx, addr); err != nil {
			post(func() {
				if m.daemonGen != gen {
					return
				}
				m.setDaemonState(func(s *daemonState) {
					s.Starting = false
					s.Err = err.Error()
				})
				m.useExternal()
			})
			return
		}
		var err error
		if spawner != nil {
			err = spawner(ctx, addr)
		} else {
			_, err = daemonctl.Start(ctx, daemonctl.StartOptions{Addr: addr})
		}
		post(func() {
			if m.daemonGen != gen {
				return
			}
			if err != nil {
				m.setDaemonState(func(s *daemonState) {
					*s = daemonState{Mode: "external", Stopped: true, Addr: addr, Err: err.Error()}
				})
				return
			}
			m.useExternal()
		})
	}()
}

func (m *model) restartLocalDaemon() {
	if ggui.Peek(m.DaemonState).Mode == "embedded" {
		m.restartEmbedded()
		return
	}
	m.restartExternal()
}

// embeddedSessions counts the running sessions the local daemon owns, which
// stopping it would end.
func (m *model) embeddedSessions() int {
	s := ggui.Peek(m.DaemonState)
	if !s.Running && !(canControlExternal(s) && ggui.Peek(m.Conn).OK) {
		return 0
	}
	self := ggui.Peek(m.Conn).Self.GetId()
	n := 0
	for _, s := range ggui.Peek(m.Sessions) {
		if s.GetNodeId() == self && (s.GetState() == protocol.StateRunning || s.GetState() == protocol.StateStarting) {
			n++
		}
	}
	return n
}

// guardStop runs fn, which stops the local daemon, after confirming when
// that would end running sessions.
func (m *model) guardStop(fn func()) {
	if m.embeddedSessions() == 0 {
		fn()
		return
	}
	title := T("Stop the app's daemon?")
	if !ggui.Peek(m.DaemonState).Running {
		title = T("Stop the daemon?")
	}
	m.askConfirm(confirmation{
		Title:  title,
		Body:   T("The sessions running in it end with it."),
		Action: T("Stop daemon"),
		Run:    fn,
	})
}

// setDaemonMode is the settings toggle's write: leaving the app's daemon
// with sessions in it asks first.
func (m *model) setDaemonMode(mode string) {
	apply := func() { m.Prefs.Update(func(p prefs) prefs { p.DaemonMode = mode; return p }) }
	if mode == "external" && ggui.Peek(m.DaemonState).Running {
		m.guardStop(apply)
		return
	}
	apply()
}

func (m *model) setDaemonState(fn func(*daemonState)) {
	s := ggui.Peek(m.DaemonState)
	fn(&s)
	m.DaemonState.Set(s)
}

// logRing keeps the last lines a daemon logged, for the settings page.
type logRing struct {
	mu      sync.Mutex
	lines   []string
	partial []byte
	max     int
}

func newLogRing(max int) *logRing { return &logRing{max: max} }

func (l *logRing) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.partial = append(l.partial, p...)
	for {
		i := bytes.IndexByte(l.partial, '\n')
		if i < 0 {
			break
		}
		l.lines = append(l.lines, string(l.partial[:i]))
		l.partial = l.partial[i+1:]
	}
	if over := len(l.lines) - l.max; over > 0 {
		l.lines = append(l.lines[:0:0], l.lines[over:]...)
	}
	return len(p), nil
}

func (l *logRing) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.lines...)
}
