package gui

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/config"
	"github.com/ironpark/mako/internal/protocol"
)

// probeUntil runs frames until cond holds, so work the model posts lands.
func probeUntil(t *testing.T, p *ggui.Probe, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		p.Frame()
		time.Sleep(10 * time.Millisecond)
	}
}

func TestAppRunsItsOwnDaemon(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.Name = "inside"
	cfg.P2P.Listen = "127.0.0.1:0"
	cfg.Discovery = config.Discovery{}
	if err := savePrefs(prefs{DaemonMode: "embedded"}.normalized()); err != nil {
		t.Fatal(err)
	}

	m := newModel(cfg, "")
	ctx := t.Context()
	p := ggui.ProbeBuilder(func() ggui.Widget { return build(m) }, ggui.Sz(1000, 700))
	p.Setup(func() {
		setup(m)
		m.start(ctx, p.Post)
	})
	defer p.Close()
	defer m.shutdown()

	probeUntil(t, p, "the app's daemon", func() bool { return ggui.Peek(m.DaemonState).Running })
	probeUntil(t, p, "the window to reach it", func() bool { return ggui.Peek(m.Conn).OK })
	if got := ggui.Peek(m.Conn).Self.GetName(); got != "inside" {
		t.Fatalf("connected to %q, want the app's daemon", got)
	}

	// A session started through the window runs in the app's daemon.
	m.launch("shell", "", t.TempDir())
	probeUntil(t, p, "a session", func() bool { return len(ggui.Peek(m.Sessions)) == 1 })
	if s := ggui.Peek(m.Sessions)[0]; s.GetState() != protocol.StateRunning {
		t.Fatalf("session state %q", s.GetState())
	}

	// Stopping it asks first, since that session would end.
	m.guardStop(m.stopEmbedded)
	if ggui.Peek(m.Confirmation).Title == "" || !ggui.Peek(m.DaemonState).Running {
		t.Fatal("the daemon stopped without asking while a session ran in it")
	}
	answerConfirm(m)
	if ggui.Peek(m.DaemonState).Running || m.embedded.running() {
		t.Fatal("the daemon still runs after a confirmed stop")
	}
	probeUntil(t, p, "the window to notice", func() bool { return !ggui.Peek(m.Conn).OK })
}

func TestAutoPrefersARunningDaemon(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.P2P.Listen = "127.0.0.1:0"
	cfg.Discovery = config.Discovery{}

	// Another daemon is already up: an app in auto mode uses it.
	other := newEmbeddedDaemon()
	ready := make(chan string, 1)
	outside := *cfg
	outside.Name = "outside"
	other.start(outside, func(addr string) { ready <- addr }, func(error) {})
	defer other.stop()
	addr := <-ready

	m := newModel(cfg, addr)
	ctx := t.Context()
	p := ggui.ProbeBuilder(func() ggui.Widget { return build(m) }, ggui.Sz(1000, 700))
	p.Setup(func() {
		setup(m)
		m.start(ctx, p.Post)
	})
	defer p.Close()
	defer m.shutdown()

	probeUntil(t, p, "a decision", func() bool { return ggui.Peek(m.DaemonState).Mode != "" })
	if s := ggui.Peek(m.DaemonState); s.Mode != "external" || m.embedded.running() {
		t.Fatalf("state %+v: want the running daemon used, none started", s)
	}
	probeUntil(t, p, "the window to reach it", func() bool { return ggui.Peek(m.Conn).OK })
	if got := ggui.Peek(m.Conn).Self.GetName(); got != "outside" {
		t.Fatalf("connected to %q", got)
	}
}

func TestAutoFallsBackWhenProbedDaemonExits(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.Name = "inside"
	cfg.P2P.Listen = "127.0.0.1:0"
	cfg.Discovery = config.Discovery{}

	// Simulate a previous app instance's daemon still running during startup
	// probe, then exiting right after.
	other := newEmbeddedDaemon()
	ready := make(chan string, 1)
	outside := *cfg
	outside.Name = "outside"
	other.start(outside, func(addr string) { ready <- addr }, func(error) {})
	addr := <-ready

	m := newModel(cfg, addr)
	ctx := t.Context()
	p := ggui.ProbeBuilder(func() ggui.Widget { return build(m) }, ggui.Sz(1000, 700))
	p.Setup(func() {
		setup(m)
		m.start(ctx, p.Post)
	})
	defer p.Close()
	defer m.shutdown()

	probeUntil(t, p, "initial external link", func() bool {
		return ggui.Peek(m.DaemonState).Mode == "external" && ggui.Peek(m.Conn).OK
	})

	// Previous instance finishes shutting down.
	other.stop()

	probeUntil(t, p, "fallback to embedded daemon", func() bool {
		s := ggui.Peek(m.DaemonState)
		return s.Mode == "embedded" && s.Running && ggui.Peek(m.Conn).OK && ggui.Peek(m.Conn).Self.GetName() == "inside"
	})
}

// Restart restores both tabs, but only the visible one starts its process.
func TestRestartResumesOnlyVisibleSession(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.P2P.Listen = "127.0.0.1:0"
	cfg.Discovery = config.Discovery{}
	if err := savePrefs(prefs{DaemonMode: "embedded"}.normalized()); err != nil {
		t.Fatal(err)
	}
	m := newModel(cfg, "")
	ctx := t.Context()
	p := ggui.ProbeBuilder(func() ggui.Widget { return build(m) }, ggui.Sz(1000, 700))
	p.Setup(func() { setup(m); m.start(ctx, p.Post) })
	defer p.Close()
	defer m.shutdown()
	probeUntil(t, p, "connection", func() bool { return ggui.Peek(m.Conn).OK })
	m.launch("shell", "", t.TempDir())
	probeUntil(t, p, "first session", func() bool { return len(ggui.Peek(m.Sessions)) == 1 })
	first := ggui.Peek(m.Sessions)[0].GetId()
	m.launch("shell", "", t.TempDir())
	probeUntil(t, p, "second session", func() bool { return len(ggui.Peek(m.Sessions)) == 2 })
	second := ggui.Peek(m.Selected)
	if second == first {
		t.Fatal("second tab was not selected")
	}
	m.restartEmbedded()
	probeUntil(t, p, "restored visible session", func() bool {
		a, okA := m.session(first)
		b, okB := m.session(second)
		return ggui.Peek(m.Conn).OK && okA && okB && a.GetState() == protocol.StateStopped && b.GetState() == protocol.StateRunning
	})
	if m.conns[first] != nil {
		t.Fatal("hidden tab reattached on restart")
	}
	m.selectSession(first)
	probeUntil(t, p, "hidden session activated", func() bool {
		s, ok := m.session(first)
		return ok && s.GetState() == protocol.StateRunning
	})
}

func TestAutoShutdownKeepsDetachedDaemonAndSessionsUninterrupted(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell signal trap test")
	}
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.Name = "detached-host"
	cfg.P2P.Disabled = true
	cfg.Discovery = config.Discovery{}

	bg := newEmbeddedDaemon()
	t.Cleanup(bg.stop)
	var spawns atomic.Int32
	prev := SetDetachedDaemonSpawner(func(_ context.Context, _ string) error {
		spawns.Add(1)
		ready := make(chan string, 1)
		bgCfg := *cfg
		bg.start(bgCfg, func(a string) { ready <- a }, func(error) {})
		<-ready
		return nil
	})
	t.Cleanup(func() { SetDetachedDaemonSpawner(prev) })

	// Window 1 starts in default "auto" mode, spawns the detached daemon, and
	// launches a session that records if it ever receives INT/HUP/TERM.
	m1 := newModel(cfg, "")
	ctx1, cancel1 := context.WithCancel(context.Background())
	p1 := ggui.ProbeBuilder(func() ggui.Widget { return build(m1) }, ggui.Sz(1000, 700))
	p1.Setup(func() {
		setup(m1)
		m1.start(ctx1, p1.Post)
	})

	probeUntil(t, p1, "detached daemon link", func() bool {
		s := ggui.Peek(m1.DaemonState)
		return s.Mode == "external" && !s.Starting && !m1.embedded.running() && ggui.Peek(m1.Conn).OK
	})

	work := t.TempDir()
	marker := filepath.Join(work, "state.txt")
	sess, err := func() (*protocol.SessionInfo, error) {
		c, err := m1.link.client(ctx1)
		if err != nil {
			return nil, err
		}
		return c.Open(ctx1, &protocol.OpenSession{
			Agent:   "shell",
			Project: work,
			Args:    []string{"-c", `trap 'echo INTERRUPTED >> ` + marker + `; exit 2' INT HUP TERM; echo READY >> ` + marker + `; sleep 30`},
			Cols:    80,
			Rows:    24,
		})
	}()
	if err != nil {
		t.Fatalf("Open session: %v", err)
	}
	m1.selectSession(sess.GetId())
	probeUntil(t, p1, "session attached and ready", func() bool {
		b, _ := os.ReadFile(marker)
		return strings.Contains(string(b), "READY") && m1.conns[sess.GetId()] != nil
	})

	// A request the healthy daemon fails, whether it answered with the error
	// or the request timed out, is said in the window: it must not start
	// another daemon, nor drop the terminals attached to this one.
	attached := m1.conns[sess.GetId()]
	for _, reqErr := range []error{
		&protocol.CodedError{Code: protocol.CodeUnsupported, Message: "remote: not supported"},
		context.DeadlineExceeded,
	} {
		shown := make(chan struct{})
		p1.Post(func() { m1.fallbackToEmbedded(reqErr, func() { close(shown) }) })
		probeUntil(t, p1, "request error shown: "+reqErr.Error(), func() bool {
			select {
			case <-shown:
				return true
			default:
				return false
			}
		})
		if n := spawns.Load(); n != 1 {
			t.Fatalf("after %v: the daemon was spawned %d times, want 1", reqErr, n)
		}
		if s := ggui.Peek(m1.DaemonState); s.Mode != "external" || s.Starting {
			t.Fatalf("after %v: daemon state = %+v, want the external daemon still in use", reqErr, s)
		}
		if m1.conns[sess.GetId()] != attached || attached == nil {
			t.Fatalf("after %v: the attached terminal was dropped", reqErr)
		}
	}

	// Shut down desktop app Window 1 completely.
	cancel1()
	p1.Close()
	m1.shutdown()

	// Give any stray signal/interrupt time to land; the session must remain
	// alive and uninterrupted.
	time.Sleep(150 * time.Millisecond)
	b, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("read marker: %v", err)
	}
	if strings.Contains(string(b), "INTERRUPTED") {
		t.Fatalf("session was interrupted on desktop app shutdown: %q", string(b))
	}

	// Window 2 opens and reconnects to the still-running detached daemon; the
	// session is still StateRunning without having restarted.
	m2 := newModel(cfg, "")
	ctx2 := t.Context()
	p2 := ggui.ProbeBuilder(func() ggui.Widget { return build(m2) }, ggui.Sz(1000, 700))
	p2.Setup(func() {
		setup(m2)
		m2.start(ctx2, p2.Post)
	})
	defer p2.Close()
	defer m2.shutdown()

	probeUntil(t, p2, "window 2 sees uninterrupted running session", func() bool {
		s, ok := m2.session(sess.GetId())
		return ggui.Peek(m2.Conn).OK && ok && s.GetState() == protocol.StateRunning
	})
}

// When the daemon auto mode started is really gone, a failed request starts
// it again, and the window links to the new one.
func TestAutoRespawnsDetachedDaemonThatIsGone(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.Name = "respawn-host"
	cfg.P2P.Disabled = true
	cfg.Discovery = config.Discovery{}

	bg := newEmbeddedDaemon()
	t.Cleanup(bg.stop)
	var spawns atomic.Int32
	prev := SetDetachedDaemonSpawner(func(_ context.Context, _ string) error {
		spawns.Add(1)
		ready := make(chan string, 1)
		bg.start(*cfg, func(a string) { ready <- a }, func(error) {})
		<-ready
		return nil
	})
	t.Cleanup(func() { SetDetachedDaemonSpawner(prev) })

	m := newModel(cfg, "")
	p := ggui.ProbeBuilder(func() ggui.Widget { return build(m) }, ggui.Sz(1000, 700))
	p.Setup(func() {
		setup(m)
		m.start(t.Context(), p.Post)
	})
	defer p.Close()
	defer m.shutdown()
	linked := func() bool {
		s := ggui.Peek(m.DaemonState)
		return s.Mode == "external" && !s.Starting && ggui.Peek(m.Conn).OK
	}
	probeUntil(t, p, "detached daemon link", linked)

	bg.stop()
	shown := false
	p.Post(func() { m.fallbackToEmbedded(context.DeadlineExceeded, func() { shown = true }) })
	probeUntil(t, p, "daemon respawned and linked", func() bool { return spawns.Load() >= 2 && linked() })
	if shown {
		t.Fatal("the error of a request to a daemon that is gone was shown rather than recovered from")
	}
}

func TestDaemonCommandAndCleanDaemonEnv(t *testing.T) {
	t.Setenv("GGUI_REMOTE", "")
	prog, args := daemonCommand("/Applications/mako.app/Contents/MacOS/mako-gui")
	if prog != "/Applications/mako.app/Contents/MacOS/mako-gui" || !slices.Equal(args, []string{DaemonSubcommand}) {
		t.Fatalf("daemonCommand = (%q, %v)", prog, args)
	}
	cleaned := cleanDaemonEnv([]string{"PATH=/usr/bin", "GGUI_REMOTE=/tmp/v.sock", "GGUI_RECORD=1", "HOME=/Users/me"})
	if !slices.Equal(cleaned, []string{"PATH=/usr/bin", "HOME=/Users/me"}) {
		t.Fatalf("cleanDaemonEnv = %v", cleaned)
	}
}

func TestDetachedDaemonControlsAndLogsInSettings(t *testing.T) {
	home := t.TempDir()
	t.Setenv("MAKO_HOME", home)
	if err := os.WriteFile(filepath.Join(home, "makod.log"), []byte("level=INFO msg=\"detached booted\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.Name = "detached-ctl"
	cfg.P2P.Disabled = true
	cfg.Discovery = config.Discovery{}

	bg := newEmbeddedDaemon()
	t.Cleanup(bg.stop)
	var spawns, stops atomic.Int32
	prevSpawn := SetDetachedDaemonSpawner(func(_ context.Context, _ string) error {
		spawns.Add(1)
		ready := make(chan string, 1)
		bg.start(*cfg, func(a string) { ready <- a }, func(error) {})
		<-ready
		return nil
	})
	t.Cleanup(func() { SetDetachedDaemonSpawner(prevSpawn) })
	prevStop := SetDetachedDaemonStopper(func(_ context.Context, _ string) error {
		stops.Add(1)
		bg.stop()
		return nil
	})
	t.Cleanup(func() { SetDetachedDaemonStopper(prevStop) })

	m := newModel(cfg, "")
	p := ggui.ProbeBuilder(func() ggui.Widget { return build(m) }, ggui.Sz(1000, 700))
	p.Setup(func() {
		setup(m)
		m.start(t.Context(), p.Post)
	})
	defer p.Close()
	defer m.shutdown()

	probeUntil(t, p, "detached daemon connected and log loaded", func() bool {
		s := ggui.Peek(m.DaemonState)
		logs := ggui.Peek(m.DaemonLog)
		return s.Mode == "external" && !s.Starting && ggui.Peek(m.Conn).OK &&
			len(logs) > 0 && strings.Contains(logs[len(logs)-1], "detached booted")
	})

	// Start a session so guardStop asks confirmation before stopping the detached daemon.
	m.launch("shell", "", t.TempDir())
	probeUntil(t, p, "session running", func() bool {
		return len(ggui.Peek(m.Sessions)) == 1 && ggui.Peek(m.Sessions)[0].GetState() == protocol.StateRunning
	})

	m.guardStop(m.stopExternal)
	if got := ggui.Peek(m.Confirmation).Title; got != T("Stop the daemon?") {
		t.Fatalf("confirmation title = %q, want %q", got, T("Stop the daemon?"))
	}
	answerConfirm(m)

	probeUntil(t, p, "detached daemon stopped", func() bool {
		s := ggui.Peek(m.DaemonState)
		return s.Mode == "external" && s.Stopped && !s.Starting && !ggui.Peek(m.Conn).OK && stops.Load() == 1
	})

	// Explicit start brings the detached daemon back and reconnects.
	m.startExternal()
	probeUntil(t, p, "detached daemon restarted via Start", func() bool {
		s := ggui.Peek(m.DaemonState)
		return s.Mode == "external" && !s.Stopped && !s.Starting && ggui.Peek(m.Conn).OK && spawns.Load() == 2
	})

	// Restart stops and starts again cleanly.
	m.restartLocalDaemon()
	probeUntil(t, p, "detached daemon restarted via Restart", func() bool {
		s := ggui.Peek(m.DaemonState)
		return s.Mode == "external" && !s.Stopped && !s.Starting && ggui.Peek(m.Conn).OK && stops.Load() == 2 && spawns.Load() == 3
	})
}
