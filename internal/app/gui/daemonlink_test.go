package gui

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/mesh/daemonctl"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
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

func TestLegacyEmbeddedModeNormalizesToAuto(t *testing.T) {
	p := prefs{DaemonMode: "embedded"}.normalized()
	if p.DaemonMode != "auto" {
		t.Fatalf("legacy embedded mode normalized to %q, want auto", p.DaemonMode)
	}
}

func TestAutoPrefersARunningDaemon(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.P2P.Listen = "127.0.0.1:0"
	cfg.Discovery = config.Discovery{}

	// Another daemon is already up: an app in auto mode uses it without spawning.
	other := newTestDaemon()
	ready := make(chan string, 1)
	outside := *cfg
	outside.Name = "outside"
	other.start(outside, func(addr string) { ready <- addr }, func(error) {})
	defer other.stop()
	addr := <-ready

	var spawns atomic.Int32
	prev := SetDetachedDaemonSpawner(func(context.Context, string) error {
		spawns.Add(1)
		return nil
	})
	t.Cleanup(func() { SetDetachedDaemonSpawner(prev) })

	m := newModel(cfg, addr)
	ctx := t.Context()
	p := ggui.ProbeBuilder(func() ggui.Widget { return build(m) }, ggui.Sz(1000, 700))
	p.Setup(func() {
		setup(m)
		m.start(ctx, p.Post)
	})
	defer p.Close()
	defer m.shutdown()

	probeUntil(t, p, "a decision", func() bool { return signal.Peek(m.settings.DaemonState).Mode != "" })
	if s := signal.Peek(m.settings.DaemonState); s.Mode != "external" || spawns.Load() != 0 {
		t.Fatalf("state %+v spawns=%d: want the running daemon used, none started", s, spawns.Load())
	}
	probeUntil(t, p, "the window to reach it", func() bool { return signal.Peek(m.sessions.Conn).OK })
	if got := signal.Peek(m.sessions.Conn).Self.GetName(); got != "outside" {
		t.Fatalf("connected to %q", got)
	}
}

// Restart restores both tabs, but only the visible one starts its process.
func TestRestartResumesOnlyVisibleSession(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.P2P.Listen = "127.0.0.1:0"
	cfg.Discovery = config.Discovery{}
	useTestDaemon(t, cfg)

	m := newModel(cfg, "")
	ctx := t.Context()
	p := ggui.ProbeBuilder(func() ggui.Widget { return build(m) }, ggui.Sz(1000, 700))
	p.Setup(func() { setup(m); m.start(ctx, p.Post) })
	defer p.Close()
	defer m.shutdown()

	probeUntil(t, p, "connection", func() bool { return signal.Peek(m.sessions.Conn).OK })
	m.launch("shell", "", t.TempDir())
	probeUntil(t, p, "first session", func() bool { return len(signal.Peek(m.sessions.Sessions)) == 1 })
	first := signal.Peek(m.sessions.Sessions)[0].GetId()
	m.launch("shell", "", t.TempDir())
	probeUntil(t, p, "second session", func() bool { return len(signal.Peek(m.sessions.Sessions)) == 2 })
	second := m.layout.peekActiveTab()
	if second == first {
		t.Fatal("second tab was not selected")
	}
	m.restartLocalDaemon()
	probeUntil(t, p, "restored visible session", func() bool {
		a, okA := m.session(first)
		b, okB := m.session(second)
		return signal.Peek(m.sessions.Conn).OK && okA && okB && a.GetState() == protocol.StateStopped && b.GetState() == protocol.StateRunning
	})
	if m.sessions.conns[first] != nil {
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

	bg := newTestDaemon()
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
		s := signal.Peek(m1.settings.DaemonState)
		return s.Mode == "external" && !s.Starting && signal.Peek(m1.sessions.Conn).OK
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
		return strings.Contains(string(b), "READY") && m1.sessions.conns[sess.GetId()] != nil
	})

	// A request the healthy daemon fails, whether it answered with the error
	// or the request timed out, is said in the window: it must not start
	// another daemon, nor drop the terminals attached to this one.
	attached := m1.sessions.conns[sess.GetId()]
	for _, reqErr := range []error{
		&protocol.CodedError{Code: protocol.CodeUnsupported, Message: "remote: not supported"},
		context.DeadlineExceeded,
	} {
		shown := make(chan struct{})
		p1.Post(func() { m1.recoverLocalDaemon(reqErr, func() { close(shown) }) })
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
		if s := signal.Peek(m1.settings.DaemonState); s.Mode != "external" || s.Starting {
			t.Fatalf("after %v: daemon state = %+v, want the external daemon still in use", reqErr, s)
		}
		if m1.sessions.conns[sess.GetId()] != attached || attached == nil {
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
		return signal.Peek(m2.sessions.Conn).OK && ok && s.GetState() == protocol.StateRunning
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

	bg := newTestDaemon()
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
		s := signal.Peek(m.settings.DaemonState)
		return s.Mode == "external" && !s.Starting && signal.Peek(m.sessions.Conn).OK
	}
	probeUntil(t, p, "detached daemon link", linked)

	bg.stop()
	shown := false
	p.Post(func() { m.recoverLocalDaemon(context.DeadlineExceeded, func() { shown = true }) })
	probeUntil(t, p, "daemon respawned and linked", func() bool { return spawns.Load() >= 2 && linked() })
	if shown {
		t.Fatal("the error of a request to a daemon that is gone was shown rather than recovered from")
	}
}

func TestDaemonCommandAndCleanDaemonEnv(t *testing.T) {
	dir := t.TempDir()
	exeSuffix := ""
	if runtime.GOOS == "windows" {
		exeSuffix = ".exe"
	}
	makodPath := filepath.Join(dir, "makod"+exeSuffix)
	if err := os.WriteFile(makodPath, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	guiPath := filepath.Join(dir, "mako-gui"+exeSuffix)
	prog, args := daemonCommand(guiPath)
	if prog != makodPath || len(args) != 0 {
		t.Fatalf("daemonCommand(%q) = (%q, %v), want (%q, nil)", guiPath, prog, args, makodPath)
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

	bg := newTestDaemon()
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
	prevStop := SetDetachedDaemonStopper(func(context.Context, daemonctl.StopOptions) error {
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

	probeUntil(t, p, "detached daemon connected", func() bool {
		s := signal.Peek(m.settings.DaemonState)
		return s.Mode == "external" && !s.Starting && signal.Peek(m.sessions.Conn).OK
	})
	if logs := signal.Peek(m.settings.DaemonLog); len(logs) != 0 {
		t.Fatalf("daemon log tailed while on workspace: %v", logs)
	}

	m.openSettings("computer")
	p.Frame()
	probeUntil(t, p, "daemon log loaded in Settings", func() bool {
		logs := signal.Peek(m.settings.DaemonLog)
		return len(logs) > 0 && strings.Contains(logs[len(logs)-1], "detached booted")
	})
	signal.Set(m.settings.Page, "workspace")
	p.Settle(time.Second)
	if got := m.daemonLog.viewers.Load(); got != 0 {
		t.Fatalf("daemonLog viewers = %d after returning to workspace, want 0", got)
	}

	// Start a session so guardStop asks confirmation before stopping the detached daemon.
	m.launch("shell", "", t.TempDir())
	probeUntil(t, p, "session running", func() bool {
		return len(signal.Peek(m.sessions.Sessions)) == 1 && signal.Peek(m.sessions.Sessions)[0].GetState() == protocol.StateRunning
	})

	m.guardStop()
	if got := signal.Peek(m.overlays.Confirmation).Title; got != T("Stop the daemon?") {
		t.Fatalf("confirmation title = %q, want %q", got, T("Stop the daemon?"))
	}
	answerConfirm(m)

	probeUntil(t, p, "detached daemon stopped", func() bool {
		s := signal.Peek(m.settings.DaemonState)
		return s.Mode == "external" && s.Stopped && !s.Starting && !signal.Peek(m.sessions.Conn).OK && stops.Load() == 1
	})

	// Explicit start brings the detached daemon back and reconnects.
	m.startExternal()
	probeUntil(t, p, "detached daemon restarted via Start", func() bool {
		s := signal.Peek(m.settings.DaemonState)
		return s.Mode == "external" && !s.Stopped && !s.Starting && signal.Peek(m.sessions.Conn).OK && spawns.Load() == 2
	})

	// Restart stops and starts again cleanly.
	m.restartLocalDaemon()
	probeUntil(t, p, "detached daemon restarted via Restart", func() bool {
		s := signal.Peek(m.settings.DaemonState)
		return s.Mode == "external" && !s.Stopped && !s.Starting && signal.Peek(m.sessions.Conn).OK && stops.Load() == 2 && spawns.Load() == 3
	})
}

func TestDaemonSettingsSessionChoices(t *testing.T) {
	for _, tc := range []struct {
		name, button, choice string
		live, kill, restart  bool
	}{
		{name: "restart", button: "Restart", live: true, restart: true},
		{name: "restart after saving", button: "Restart daemon", live: true, restart: true},
		{name: "cancel stop", button: "Stop", live: true, choice: "Cancel"},
		{name: "detach", button: "Stop", live: true, choice: "Stop daemon only (keep sessions)"},
		{name: "close", button: "Stop", live: true, choice: "Stop daemon and close sessions", kill: true},
		{name: "no local sessions", button: "Stop"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("MAKO_HOME", t.TempDir())
			m := newModel(config.Default(), "")
			addr := m.externalAddr()
			signal.Set(m.settings.DaemonState, daemonState{Mode: "external", Addr: addr})
			signal.Set(m.settings.HostNote, "Saved.")
			signal.Set(m.sessions.Conn, connState{OK: true, Self: &protocol.Node{Id: "local"}})
			node := "peer"
			if tc.live {
				node = "local"
			}
			signal.Set(m.sessions.Sessions, []*protocol.SessionInfo{{Id: "s1", NodeId: node, State: protocol.StateRunning}})

			var stops, starts atomic.Int32
			var kill atomic.Bool
			prevStop := SetDetachedDaemonStopper(func(_ context.Context, opts daemonctl.StopOptions) error {
				kill.Store(opts.KillSessions)
				stops.Add(1)
				return nil
			})
			t.Cleanup(func() { SetDetachedDaemonStopper(prevStop) })
			prevSpawn := SetDetachedDaemonSpawner(func(context.Context, string) error {
				starts.Add(1)
				return nil
			})
			t.Cleanup(func() { SetDetachedDaemonSpawner(prevSpawn) })

			p := ggui.ProbeBuilder(func() ggui.Widget {
				return widget.Stack(widget.Column(computerSettings(m), saveBar(m)).Stretch(), confirmDialog(m))
			}, ggui.Sz(1200, 1600))
			defer p.Close()
			m.post = p.Post
			click := func(label string) {
				t.Helper()
				button, ok := p.Semantics().Find(ggui.RoleButton, T(label))
				if !ok {
					t.Fatalf("missing button %q", label)
				}
				p.Click(button.Rect.Center())
			}
			click(tc.button)
			if tc.choice != "" {
				if c := signal.Peek(m.overlays.Confirmation); c.Title != T("Stop the daemon?") || c.Safe {
					t.Fatalf("expected destructive stop confirmation, got %q (safe=%t)", c.Title, c.Safe)
				}
				if signal.Peek(m.settings.DaemonState).Starting || stops.Load() != 0 {
					t.Fatal("daemon operation started before confirmation")
				}
				click(tc.choice)
			}
			if got := signal.Peek(m.overlays.Confirmation).Title; got != "" {
				t.Fatalf("unexpected open confirmation %q", got)
			}
			if tc.choice == "Cancel" {
				if signal.Peek(m.settings.DaemonState).Starting || stops.Load() != 0 {
					t.Fatal("cancel started a daemon operation")
				}
				return
			}
			probeUntil(t, p, "daemon operation", func() bool {
				return stops.Load() > 0 && !signal.Peek(m.settings.DaemonState).Starting
			})
			if stops.Load() != 1 || kill.Load() != tc.kill {
				t.Errorf("stop calls=%d killSessions=%t, want 1 and %t", stops.Load(), kill.Load(), tc.kill)
			}
			var wantStarts int32
			if tc.restart {
				wantStarts = 1
			}
			if starts.Load() != wantStarts || signal.Peek(m.settings.DaemonState).Stopped == tc.restart {
				t.Errorf("starts=%d stopped=%t, want restart=%t", starts.Load(), signal.Peek(m.settings.DaemonState).Stopped, tc.restart)
			}
		})
	}
}

func TestDetachedDaemonImplicitFallbackBlockedInTests(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	prevSpawn := SetDetachedDaemonSpawner(nil)
	t.Cleanup(func() { SetDetachedDaemonSpawner(prevSpawn) })
	prevStop := SetDetachedDaemonStopper(nil)
	t.Cleanup(func() { SetDetachedDaemonStopper(prevStop) })

	addr := filepath.Join(t.TempDir(), "mako.sock")
	if err := startDetachedDaemonWith(t.Context(), addr, nil); !errors.Is(err, errTestDetachedDaemonSpawnBlocked) {
		t.Fatalf("startDetachedDaemonWith(nil) err = %v, want %v", err, errTestDetachedDaemonSpawnBlocked)
	}
	if err := stopDetachedDaemon(t.Context(), addr, false); !errors.Is(err, errTestDetachedDaemonStopBlocked) {
		t.Fatalf("stopDetachedDaemon(nil) err = %v, want %v", err, errTestDetachedDaemonStopBlocked)
	}
}

func TestDaemonLogTailsOnlyWhileSettingsShownAndSkipsUnchanged(t *testing.T) {
	home := t.TempDir()
	t.Setenv("MAKO_HOME", home)
	logPath := filepath.Join(home, "makod.log")
	if err := os.WriteFile(logPath, []byte("first line\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	m := newModel(cfg, "")
	signal.Set(m.settings.DaemonState, daemonState{Mode: "external", Addr: m.externalAddr()})

	var posts atomic.Int32
	p := ggui.ProbeBuilder(func() ggui.Widget { return build(m) }, ggui.Sz(1000, 700))
	p.Setup(func() {
		setup(m)
	})
	defer p.Close()
	defer m.shutdown()
	p.Frame()
	if m.ws.timer != nil {
		m.ws.timer.Stop()
	}
	m.post = func(fn func()) {
		posts.Add(1)
		p.Post(fn)
	}

	pollBG := func() {
		done := make(chan struct{})
		go func() {
			defer close(done)
			m.poll(t.Context())
		}()
		<-done
	}

	// While on workspace, poll must not read makod.log or post DaemonLog updates.
	if got := m.daemonLog.viewers.Load(); got != 0 {
		t.Fatalf("daemonLog viewers on workspace = %d, want 0", got)
	}
	pollBG()
	p.Frame()
	if posts.Load() != 0 {
		t.Fatalf("poll on workspace posted %d updates, want 0", posts.Load())
	}
	if logs := signal.Peek(m.settings.DaemonLog); len(logs) != 0 {
		t.Fatalf("DaemonLog on workspace = %v, want empty", logs)
	}

	// Opening Settings ▸ Daemon tails makod.log as its dialog opens.
	m.openSettings("computer")
	probeUntil(t, p, "daemon log watched", func() bool { return m.daemonLog.viewers.Load() == 1 })
	probeUntil(t, p, "initial daemon log tail", func() bool {
		return slices.Equal(signal.Peek(m.settings.DaemonLog), []string{"first line"})
	})
	afterFirst := posts.Load()

	// An unchanged poll while Settings ▸ Daemon is open must skip m.post.
	pollBG()
	p.Frame()
	if got := posts.Load(); got != afterFirst {
		t.Fatalf("unchanged poll posted %d extra updates, want 0", got-afterFirst)
	}

	// Appending a new line causes the next poll to publish the updated tail.
	if err := os.WriteFile(logPath, []byte("first line\nsecond line\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pollBG()
	probeUntil(t, p, "updated daemon log tail", func() bool {
		return slices.Equal(signal.Peek(m.settings.DaemonLog), []string{"first line", "second line"})
	})
	if got := posts.Load(); got != afterFirst+1 {
		t.Fatalf("posts after log change = %d, want %d", got, afterFirst+1)
	}

	// Returning to workspace unmounts the log viewer and stops tailing.
	signal.Set(m.settings.Page, "workspace")
	p.Settle(time.Second)
	if got := m.daemonLog.viewers.Load(); got != 0 {
		t.Fatalf("daemonLog viewers after leaving settings = %d, want 0", got)
	}
	beforeHidden := posts.Load()
	if err := os.WriteFile(logPath, []byte("first line\nsecond line\nthird line\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pollBG()
	p.Frame()
	if got := posts.Load(); got != beforeHidden {
		t.Fatalf("poll after leaving settings posted %d updates, want 0", got-beforeHidden)
	}
	if logs := signal.Peek(m.settings.DaemonLog); slices.Contains(logs, "third line") {
		t.Fatalf("DaemonLog updated while hidden: %v", logs)
	}

	// Switching to a non-default socket while viewing clears DaemonLog once.
	m.openSettings("computer")
	p.Frame()
	probeUntil(t, p, "reopened daemon log tail", func() bool {
		return slices.Equal(signal.Peek(m.settings.DaemonLog), []string{"first line", "second line", "third line"})
	})
	m.link.setDaemon(filepath.Join(home, "custom.sock"))
	pollBG()
	probeUntil(t, p, "cleared daemon log for non-default socket", func() bool {
		return len(signal.Peek(m.settings.DaemonLog)) == 0
	})
	afterClear := posts.Load()
	pollBG()
	p.Frame()
	if got := posts.Load(); got != afterClear {
		t.Fatalf("repeated non-default socket poll posted %d extra updates, want 0", got-afterClear)
	}
}

func TestDaemonLogInitialEmptyAndNonDefaultSocketSkipPost(t *testing.T) {
	for _, tc := range []struct {
		name      string
		customSck bool
	}{
		{name: "empty default log"},
		{name: "initial non-default socket", customSck: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("MAKO_HOME", home)
			addr := ""
			if tc.customSck {
				addr = filepath.Join(home, "custom.sock")
				if err := os.WriteFile(filepath.Join(home, "makod.log"), []byte("ignored\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			m := newModel(config.Default(), addr)
			signal.Set(m.settings.DaemonState, daemonState{Mode: "external", Addr: m.externalAddr()})
			var posts atomic.Int32
			p := ggui.ProbeBuilder(func() ggui.Widget { return build(m) }, ggui.Sz(1000, 700))
			p.Setup(func() {
				setup(m)
				m.post = func(fn func()) {
					posts.Add(1)
					p.Post(fn)
				}
			})
			defer p.Close()
			defer m.shutdown()
			p.Frame()

			m.openSettings("computer")
			p.Frame()
			done := make(chan struct{})
			go func() {
				defer close(done)
				m.tailDaemonLog()
				m.tailDaemonLog()
			}()
			<-done
			p.Frame()
			if got := posts.Load(); got != 0 {
				t.Fatalf("initial %s posted %d updates, want 0", tc.name, got)
			}
		})
	}
}

// A daemon that refuses one probe is probed once more before it is taken for
// gone: restarting it would unlink every terminal the window holds.
func TestDaemonConfirmGoneRechecksOnlyARefusal(t *testing.T) {
	refused := &client.UnreachableError{Err: errors.New("connect: connection refused")}
	busy := context.DeadlineExceeded
	for _, tc := range []struct {
		name      string
		probes    []error // what each probe in turn answers
		wantCalls int
		wantGone  bool
	}{
		{name: "reachable", probes: []error{nil}, wantCalls: 1},
		{name: "busy is not gone", probes: []error{busy}, wantCalls: 1},
		{name: "one refusal while it restarts", probes: []error{refused, nil}, wantCalls: 2},
		{name: "refused then busy", probes: []error{refused, busy}, wantCalls: 2},
		{name: "refused twice", probes: []error{refused, refused}, wantCalls: 2, wantGone: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			var gap time.Duration
			var last time.Time
			err := confirmDaemonGone(t.Context(), func(context.Context) error {
				if calls > 0 {
					gap = time.Since(last)
				}
				last = time.Now()
				calls++
				return tc.probes[min(calls, len(tc.probes))-1]
			}, 20*time.Millisecond)
			if calls != tc.wantCalls {
				t.Fatalf("probed %d times, want %d", calls, tc.wantCalls)
			}
			if gone := client.Unreachable(err); gone != tc.wantGone {
				t.Fatalf("gone = %v (err %v), want %v", gone, err, tc.wantGone)
			}
			if calls > 1 && gap < 20*time.Millisecond {
				t.Fatalf("rechecked after %v, want the delay first", gap)
			}
		})
	}

	// A caller that gives up does not wait the recheck out.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	calls := 0
	err := confirmDaemonGone(ctx, func(context.Context) error { calls++; return refused }, time.Hour)
	if calls != 1 || !client.Unreachable(err) {
		t.Fatalf("cancelled: probed %d times, err %v", calls, err)
	}
}

// A request that fails while the daemon is still there, as when it was
// refused once during a restart of its listener, is shown: the daemon is not
// started again and the attached terminals stay.
func TestRecoverLocalDaemonKeepsAReachableDaemon(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	cfg := config.Default()
	cfg.Name = "recheck-host"
	cfg.P2P.Disabled = true
	cfg.Discovery = config.Discovery{}

	bg := newTestDaemon()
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
	probeUntil(t, p, "detached daemon link", func() bool {
		s := signal.Peek(m.settings.DaemonState)
		return s.Mode == "external" && !s.Starting && signal.Peek(m.sessions.Conn).OK
	})

	reqErr := &client.UnreachableError{Err: errors.New("connect: connection refused")}
	var shown atomic.Bool
	p.Post(func() { m.recoverLocalDaemon(reqErr, func() { shown.Store(true) }) })
	probeUntil(t, p, "the error shown", shown.Load)
	if n := spawns.Load(); n != 1 {
		t.Fatalf("the daemon was spawned %d times, want 1", n)
	}
	if s := signal.Peek(m.settings.DaemonState); s.Mode != "external" || s.Starting {
		t.Fatalf("daemon state = %+v, want the running daemon kept", s)
	}
}
