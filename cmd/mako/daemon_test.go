package main

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/app/daemon"
	"github.com/ironpark/mako/internal/mesh/daemonctl"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/shimwire"
)

// TestCLIDaemonHelper runs a real daemon subprocess for TestDaemonCLIAndAutostart.
func TestCLIDaemonHelper(t *testing.T) {
	if os.Getenv("MAKO_CLI_DAEMON_HELPER") != "1" {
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

func TestDaemonCLIAndAutostart(t *testing.T) {
	home := t.TempDir()
	t.Setenv("MAKO_HOME", home)
	cfgJSON := `{"node_id":"cli-daemon-node","name":"cli-host","p2p":{"disabled":true},"discovery":{"mdns":false,"tailscale":false}}`
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	prevHook := daemonStartOptionsHook
	daemonStartOptionsHook = func(addr string) daemonctl.StartOptions {
		return daemonctl.StartOptions{
			Dir:     home,
			Addr:    addr,
			Binary:  exe,
			Args:    []string{"-test.run=^TestCLIDaemonHelper$"},
			Environ: append(daemonctl.CleanEnv(os.Environ()), "MAKO_HOME="+home, "MAKO_CLI_DAEMON_HELPER=1"),
		}
	}
	t.Cleanup(func() {
		daemonStartOptionsHook = prevHook
		stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = daemonctl.Stop(stopCtx, daemonctl.StopOptions{Dir: home, Force: true})
	})

	runDaemonCmd := func(args ...string) (string, error) {
		var out, errBuf bytes.Buffer
		err := daemonCmd(args, "", &out, &errBuf)
		return out.String(), err
	}

	// 1. Default `mako daemon` reports stopped.
	out, err := runDaemonCmd()
	if err != nil {
		t.Fatalf("daemon status: %v", err)
	}
	if !strings.Contains(out, "stopped") {
		t.Fatalf("status before start = %q, want stopped", out)
	}

	// 2. `mako daemon start` launches background daemon.
	out, err = runDaemonCmd("start")
	if err != nil {
		t.Fatalf("daemon start: %v", err)
	}
	if !strings.Contains(out, "daemon started") {
		t.Fatalf("start output = %q", out)
	}

	// 3. `mako daemon status` shows running + node name.
	out, err = runDaemonCmd("status")
	if err != nil {
		t.Fatalf("daemon status: %v", err)
	}
	if !strings.Contains(out, "running") || !strings.Contains(out, "cli-host") {
		t.Fatalf("status running = %q", out)
	}

	// 4. `mako daemon logs -n 20` returns log output cleanly.
	if _, err := runDaemonCmd("logs", "-n", "20"); err != nil {
		t.Fatalf("daemon logs: %v", err)
	}

	// 5. `mako daemon restart` succeeds.
	out, err = runDaemonCmd("restart")
	if err != nil {
		t.Fatalf("daemon restart: %v", err)
	}
	if !strings.Contains(out, "daemon restarted") {
		t.Fatalf("restart output = %q", out)
	}

	// 6. `mako daemon stop` stops the daemon.
	out, err = runDaemonCmd("stop")
	if err != nil {
		t.Fatalf("daemon stop: %v", err)
	}
	if !strings.Contains(out, "daemon stopped (local sessions kept alive)") {
		t.Fatalf("stop output = %q", out)
	}

	// 7. dialOrStartDaemon with autoStart=false fails when stopped.
	var stderr bytes.Buffer
	if _, err := dialOrStartDaemon(context.Background(), "", false, &stderr); err == nil {
		t.Fatal("expected dialOrStartDaemon(autoStart=false) to fail while daemon stopped")
	}

	// 8. dialOrStartDaemon with autoStart=true automatically starts and connects.
	c, err := dialOrStartDaemon(context.Background(), "", true, &stderr)
	if err != nil {
		t.Fatalf("dialOrStartDaemon(autoStart=true): %v", err)
	}
	if c.Node().GetId() != "cli-daemon-node" {
		_ = c.Close()
		t.Fatalf("connected node = %q, want cli-daemon-node", c.Node().GetId())
	}
	_ = c.Close()
	if !strings.Contains(stderr.String(), "starting local daemon") {
		t.Fatalf("expected autostart notice on stderr, got %q", stderr.String())
	}

	out, err = runDaemonCmd("stop", "--kill-sessions")
	if err != nil || strings.TrimSpace(out) != "daemon stopped (local sessions closed: 0)" {
		t.Fatalf("stop --kill-sessions = %q, %v", out, err)
	}
	out, err = runDaemonCmd("--help")
	if err != nil || !strings.Contains(out, "--kill-sessions") || !strings.Contains(out, "keep local sessions alive by default") {
		t.Fatalf("daemon --help = %q, %v", out, err)
	}

	// 9. Custom non-default -daemon refuses local lifecycle start/stop.
	if err := daemonCmd([]string{"start"}, filepath.Join(home, "other.sock"), &bytes.Buffer{}, &bytes.Buffer{}); err == nil {
		t.Fatal("expected custom -daemon start to fail")
	}
}

func TestDaemonStopReportsSurvivingSessions(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	closeAll := shimwire.CloseAllInDirFunc
	t.Cleanup(func() { shimwire.CloseAllInDirFunc = closeAll })
	shimwire.CloseAllInDirFunc = func(context.Context, string, time.Duration) (int, error) { return 2, nil }

	var out bytes.Buffer
	if err := daemonCmd([]string{"stop", "--kill-sessions"}, "", &out, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(out.String()); got != "daemon is not running (local sessions closed: 2)" {
		t.Fatalf("stop --kill-sessions = %q", got)
	}
}
