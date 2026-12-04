package daemonctl

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/app/daemon"
	"github.com/ironpark/mako/internal/wire/config"
)

// TestDaemonHelper runs an actual mako daemon when invoked as a helper
// subprocess by TestStartInspectStopRestart.
func TestDaemonHelper(t *testing.T) {
	if os.Getenv("MAKO_DAEMONCTL_HELPER") != "1" {
		return
	}
	dirLock, err := daemon.LockDir("")
	if err != nil {
		fmt.Fprintln(os.Stderr, "lock:", err)
		os.Exit(1)
	}
	defer dirLock.Release()

	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintln(os.Stderr, "load config:", err)
		os.Exit(1)
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	d := daemon.New(cfg, log)
	d.HoldLock(dirLock)
	if err := d.Run(ctx); err != nil && ctx.Err() == nil {
		fmt.Fprintln(os.Stderr, "run:", err)
		os.Exit(1)
	}
	os.Exit(0)
}

func TestStartInspectStopRestart(t *testing.T) {
	home := t.TempDir()
	t.Setenv("MAKO_HOME", home)
	cfgJSON := `{"node_id":"daemonctl-node","name":"ctl-host","p2p":{"disabled":true},"discovery":{"mdns":false,"tailscale":false}}`
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	sock, err := config.SocketPath(home)
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	env := append(CleanEnv(os.Environ()), "MAKO_HOME="+home, "MAKO_DAEMONCTL_HELPER=1")
	startOpts := StartOptions{
		Dir:     home,
		Addr:    sock,
		Binary:  exe,
		Args:    []string{"-test.run=^TestDaemonHelper$"},
		Environ: env,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	t.Cleanup(func() {
		stopCtx, stopCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer stopCancel()
		_, _ = Stop(stopCtx, StopOptions{Dir: home, Addr: sock, Force: true})
	})

	// 1. Before start: stopped.
	st, err := Inspect(ctx, home, sock)
	if err != nil {
		t.Fatalf("Inspect before start: %v", err)
	}
	if st.Running || st.Reachable || st.LockHeld {
		t.Fatalf("expected stopped status, got %+v", st)
	}

	// 2. Start detached daemon.
	res, err := Start(ctx, startOpts)
	if err != nil {
		logBytes, _ := os.ReadFile(filepath.Join(home, LogFileName))
		t.Fatalf("Start: %v\nlog:\n%s", err, string(logBytes))
	}
	if res.AlreadyRunning || res.PID <= 0 {
		t.Fatalf("unexpected StartResult: %+v", res)
	}

	// 3. Second Start is idempotent and reports AlreadyRunning.
	res2, err := Start(ctx, startOpts)
	if err != nil {
		t.Fatalf("second Start: %v", err)
	}
	if !res2.AlreadyRunning {
		t.Fatalf("expected AlreadyRunning=true, got %+v", res2)
	}

	// 4. Inspect reports Running, Reachable, PID, NodeID, NodeName.
	st, err = Inspect(ctx, home, sock)
	if err != nil {
		t.Fatalf("Inspect running: %v", err)
	}
	if !st.Running || !st.Reachable || !st.LockHeld || st.PID != res.PID || st.NodeID != "daemonctl-node" || st.NodeName != "ctl-host" {
		t.Fatalf("unexpected running status: %+v", st)
	}

	// 5. Restart stops the old PID and launches a new one.
	res3, err := Restart(ctx, StopOptions{Dir: home, Addr: sock}, startOpts)
	if err != nil {
		t.Fatalf("Restart: %v", err)
	}
	if res3.AlreadyRunning || res3.PID <= 0 || res3.PID == res.PID {
		t.Fatalf("expected new PID after restart (old=%d), got %+v", res.PID, res3)
	}

	// 6. Stop terminates the daemon and releases makod.lock.
	stopped, err := Stop(ctx, StopOptions{Dir: home, Addr: sock})
	if err != nil {
		t.Fatalf("Stop: %v", err)
	}
	if !stopped {
		t.Fatal("expected stopped=true")
	}
	stoppedAgain, err := Stop(ctx, StopOptions{Dir: home, Addr: sock})
	if err != nil || stoppedAgain {
		t.Fatalf("second Stop = (%v, %v), want (false, nil)", stoppedAgain, err)
	}
	st, err = Inspect(ctx, home, sock)
	if err != nil {
		t.Fatalf("Inspect after stop: %v", err)
	}
	if st.Running || st.Reachable || st.LockHeld {
		t.Fatalf("expected stopped status after Stop, got %+v", st)
	}
}

func TestTailAndFollowLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), LogFileName)

	// Missing file returns empty without error.
	if lines, err := TailLog(path, 10); err != nil || len(lines) != 0 {
		t.Fatalf("TailLog missing = (%v, %v)", lines, err)
	}

	if err := os.WriteFile(path, []byte("line1\nline2\nline3\nline4\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := TailLog(path, 2)
	if err != nil {
		t.Fatalf("TailLog: %v", err)
	}
	if !slices.Equal(got, []string{"line3", "line4"}) {
		t.Fatalf("TailLog = %v, want [line3 line4]", got)
	}

	ctx, cancel := context.WithCancel(context.Background())
	var buf bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- FollowLog(ctx, path, 1, &buf)
	}()

	time.Sleep(80 * time.Millisecond)
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("line5\n")
	_ = f.Close()

	time.Sleep(250 * time.Millisecond)
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("FollowLog: %v", err)
	}
	if !strings.Contains(buf.String(), "line4\n") || !strings.Contains(buf.String(), "line5\n") {
		t.Fatalf("FollowLog output = %q", buf.String())
	}
}

func TestCleanEnv(t *testing.T) {
	got := CleanEnv([]string{"PATH=/usr/bin", "GGUI_REMOTE=/tmp/x", "GGUI_RECORD=1", "HOME=/tmp"})
	if !slices.Equal(got, []string{"PATH=/usr/bin", "HOME=/tmp"}) {
		t.Fatalf("CleanEnv = %v", got)
	}
}

func TestMacOSAppBundleMakodPathsAndFindExecutable(t *testing.T) {
	paths := MacOSAppBundleMakodPaths("/Users/tester")
	want := []string{
		filepath.Join("/Users/tester", "Applications", "Mako.app", "Contents", "MacOS", "makod"),
		filepath.Join("/Users/tester", "Applications", "mako.app", "Contents", "MacOS", "makod"),
		"/Applications/Mako.app/Contents/MacOS/makod",
		"/Applications/mako.app/Contents/MacOS/makod",
	}
	if !slices.Equal(paths, want) {
		t.Fatalf("MacOSAppBundleMakodPaths = %v, want %v", paths, want)
	}
	if runtime.GOOS != "darwin" {
		return
	}
	home := t.TempDir()
	bundleMakod := filepath.Join(home, "Applications", "Mako.app", "Contents", "MacOS", "makod")
	if err := os.MkdirAll(filepath.Dir(bundleMakod), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bundleMakod, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("PATH", t.TempDir())
	got, args, err := FindExecutable(StartOptions{})
	if err != nil {
		t.Fatalf("FindExecutable: %v", err)
	}
	if got != bundleMakod || len(args) != 0 {
		t.Fatalf("FindExecutable = (%q, %v), want (%q, nil)", got, args, bundleMakod)
	}
}
