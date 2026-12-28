package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/app/daemon"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/mesh/daemonctl"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/corewire"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// TestCLIDaemonHelper runs a real daemon subprocess for TestDaemonCLIAndAutostart.
func TestCLIDaemonHelper(t *testing.T) {
	t.Parallel()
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
	closeAll := corewire.CloseAllInDirFunc
	t.Cleanup(func() { corewire.CloseAllInDirFunc = closeAll })
	corewire.CloseAllInDirFunc = func(context.Context, string, time.Duration) (int, error) { return 2, nil }

	var out bytes.Buffer
	if err := daemonCmd([]string{"stop", "--kill-sessions"}, "", &out, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(out.String()); got != "daemon is not running (local sessions closed: 2)" {
		t.Fatalf("stop --kill-sessions = %q", got)
	}
}

func TestDaemonStopIfIdleCLI(t *testing.T) {
	home := t.TempDir()
	t.Setenv("MAKO_HOME", home)
	t.Setenv("HOME", home)
	cfgJSON := `{"node_id":"cli-idle-node","name":"cli-idle-host","p2p":{"disabled":true},"discovery":{"mdns":false,"tailscale":false}}`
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
		_, _ = daemonctl.Stop(stopCtx, daemonctl.StopOptions{Dir: home, Force: true, KillSessions: true})
	})

	runDaemonCmd := func(args ...string) (string, error) {
		var out, errBuf bytes.Buffer
		err := daemonCmd(args, "", &out, &errBuf)
		return out.String(), err
	}

	// Mutually exclusive flag combinations are rejected immediately.
	if _, err := runDaemonCmd("stop", "--if-idle", "--kill-sessions"); err == nil {
		t.Fatal("expected --if-idle --kill-sessions to fail")
	}
	if _, err := runDaemonCmd("stop", "--if-idle", "-force"); err == nil {
		t.Fatal("expected --if-idle -force to fail")
	}

	// Stopping when already down succeeds cleanly.
	out, err := runDaemonCmd("stop", "--if-idle")
	if err != nil {
		t.Fatalf("stop --if-idle while stopped: %v", err)
	}
	if !strings.Contains(out, "daemon is not running") {
		t.Fatalf("stop --if-idle while stopped = %q", out)
	}

	// Start the daemon.
	if _, err := runDaemonCmd("start"); err != nil {
		t.Fatalf("daemon start: %v", err)
	}

	// Hold an active Watch stream open so active_clients >= 1.
	watchClient, err := client.Dial(context.Background(), "")
	if err != nil {
		t.Fatalf("client.Dial: %v", err)
	}
	watchCtx, cancelWatch := context.WithCancel(context.Background())
	defer cancelWatch()
	firstEvent := make(chan struct{}, 1)
	watchDone := make(chan error, 1)
	go func() {
		watchDone <- watchClient.Watch(watchCtx, func(*protocol.Changed) {
			select {
			case firstEvent <- struct{}{}:
			default:
			}
		})
	}()
	select {
	case <-firstEvent:
	case <-time.After(5 * time.Second):
		_ = watchClient.Close()
		t.Fatal("timed out waiting for initial Watch snapshot")
	}

	// Human-readable `mako daemon stop --if-idle` refuses with exit code 1 and leaves daemon running.
	out, err = runDaemonCmd("stop", "--if-idle")
	var codeErr *exitCodeError
	if !errors.As(err, &codeErr) || codeErr.code != 1 {
		_ = watchClient.Close()
		t.Fatalf("expected exitCodeError(1) when busy, got err=%v out=%q", err, out)
	}
	if !strings.Contains(out, "daemon is busy") || !strings.Contains(out, "active clients: 1") {
		_ = watchClient.Close()
		t.Fatalf("busy output = %q", out)
	}

	// JSON `mako daemon stop --if-idle --json` also reports busy counts and returns exit code 1.
	jsonOut, err := runDaemonCmd("stop", "--if-idle", "--json")
	if !errors.As(err, &codeErr) || codeErr.code != 1 {
		_ = watchClient.Close()
		t.Fatalf("expected exitCodeError(1) for --json when busy, got err=%v out=%q", err, jsonOut)
	}
	var busyRes daemonctl.StopResult
	if uerr := json.Unmarshal([]byte(jsonOut), &busyRes); uerr != nil {
		_ = watchClient.Close()
		t.Fatalf("unmarshal busy StopResult: %v (%q)", uerr, jsonOut)
	}
	if !busyRes.Busy || busyRes.Stopped || busyRes.ActiveClients < 1 {
		_ = watchClient.Close()
		t.Fatalf("unexpected busy StopResult: %+v", busyRes)
	}

	// Verify daemon is still running.
	statusOut, err := runDaemonCmd("status")
	if err != nil || !strings.Contains(statusOut, "running") {
		_ = watchClient.Close()
		t.Fatalf("expected daemon to remain running, status=%q err=%v", statusOut, err)
	}

	// Disconnect the client stream and wait briefly for Watch teardown.
	cancelWatch()
	_ = watchClient.Close()
	select {
	case <-watchDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Watch client close")
	}

	// Retry `mako daemon stop --if-idle --json` once the watcher count reaches 0.
	var idleRes daemonctl.StopResult
	deadline := time.Now().Add(3 * time.Second)
	for {
		jsonOut, err = runDaemonCmd("stop", "--if-idle", "--json")
		if err == nil {
			if uerr := json.Unmarshal([]byte(jsonOut), &idleRes); uerr != nil {
				t.Fatalf("unmarshal idle StopResult: %v (%q)", uerr, jsonOut)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("stop --if-idle did not succeed after watcher closed: err=%v out=%q", err, jsonOut)
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !idleRes.Stopped || idleRes.Busy {
		t.Fatalf("unexpected idle StopResult: %+v", idleRes)
	}

	statusOut, err = runDaemonCmd("status")
	if err != nil || !strings.Contains(statusOut, "stopped") {
		t.Fatalf("expected daemon to be stopped, status=%q err=%v", statusOut, err)
	}
}

func TestDaemonInstallUninstallCLI(t *testing.T) {
	home := t.TempDir()
	makoHome := filepath.Join(home, "custom-mako")
	if err := os.MkdirAll(makoHome, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("MAKO_HOME", makoHome)

	cfgJSON := `{
  "node_id": "svc-cli-node",
  "name": "svc-cli-host",
  "ssh_hosts": [
    {"id": "buildbox", "name": "Build Box", "host": "builder.internal", "user": "ci"}
  ]
}`
	if err := os.WriteFile(filepath.Join(makoHome, "config.json"), []byte(cfgJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	fakeBin := filepath.Join(home, "bin", "makod")
	if err := os.MkdirAll(filepath.Dir(fakeBin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	var localCmds [][]string
	var sshCalls []string
	var sshHosts []string
	prevSvcHook := daemonServiceOptionsHook
	daemonServiceOptionsHook = func(opts daemonctl.ServiceOptions) daemonctl.ServiceOptions {
		opts.HomeDir = home
		opts.Dir = makoHome
		opts.GOOS = "darwin"
		opts.UID = 501
		opts.LocalRunner = func(_ context.Context, argv []string) ([]byte, error) {
			localCmds = append(localCmds, append([]string(nil), argv...))
			return nil, nil
		}
		opts.SSHRunner = func(_ context.Context, host config.SSHHost, script string, stdin io.Reader, _ bool) ([]byte, error) {
			sshHosts = append(sshHosts, host.User+"@"+host.Host)
			sshCalls = append(sshCalls, script)
			if stdin != nil {
				_, _ = io.ReadAll(stdin)
			}
			if strings.Contains(script, "uname -s") {
				return []byte("OS=Linux\nHOME=/home/ci\nUID=1000\nXDG=\nMAKO_HOME=\nMAKOD=/home/ci/.local/bin/makod\n"), nil
			}
			return nil, nil
		}
		return opts
	}
	t.Cleanup(func() { daemonServiceOptionsHook = prevSvcHook })

	runDaemonCmd := func(args ...string) (string, error) {
		var out, errBuf bytes.Buffer
		err := daemonCmd(args, "", &out, &errBuf)
		return out.String(), err
	}

	// 1. Local dry-run JSON renders LaunchAgent plist with resource limits and runs zero commands.
	dryOut, err := runDaemonCmd("install", "--binary", fakeBin, "--max-sessions", "8", "--max-detached-log-bytes", "262144", "--dry-run", "--json")
	if err != nil {
		t.Fatalf("daemon install --dry-run --json: %v", err)
	}
	var dryPlan daemonctl.ServicePlan
	if err := json.Unmarshal([]byte(dryOut), &dryPlan); err != nil {
		t.Fatalf("unmarshal dryPlan: %v (%q)", err, dryOut)
	}
	if !dryPlan.DryRun || dryPlan.Manager != daemonctl.ServiceManagerLaunchd {
		t.Fatalf("unexpected dryPlan: %+v", dryPlan)
	}
	if !strings.Contains(dryPlan.Content, "-max-sessions") || !strings.Contains(dryPlan.Content, "262144") {
		t.Fatalf("expected resource limit flags in LaunchAgent plist:\n%s", dryPlan.Content)
	}
	if len(localCmds) != 0 {
		t.Fatalf("expected zero local commands during --dry-run, got %v", localCmds)
	}

	// 2. Local install writes plist under temp HOME and invokes fake LocalRunner.
	instOut, err := runDaemonCmd("install", "--binary", fakeBin, "--max-sessions", "8")
	if err != nil {
		t.Fatalf("daemon install: %v", err)
	}
	if !strings.Contains(instOut, "daemon service installed") {
		t.Fatalf("install output = %q", instOut)
	}
	plistPath := filepath.Join(home, "Library", "LaunchAgents", daemonctl.LaunchdLabel+".plist")
	if _, err := os.Stat(plistPath); err != nil {
		t.Fatalf("expected LaunchAgent plist at %s: %v", plistPath, err)
	}
	if len(localCmds) == 0 {
		t.Fatal("expected fake launchctl commands to be recorded")
	}

	// 3. Local uninstall removes the temp plist and invokes fake LocalRunner.
	uninstOut, err := runDaemonCmd("uninstall")
	if err != nil {
		t.Fatalf("daemon uninstall: %v", err)
	}
	if !strings.Contains(uninstOut, "daemon service uninstalled") {
		t.Fatalf("uninstall output = %q", uninstOut)
	}
	if _, err := os.Stat(plistPath); !os.IsNotExist(err) {
		t.Fatalf("expected LaunchAgent plist removed, stat err=%v", err)
	}

	// 4. Remote SSH install & uninstall resolves configured SSHHost "buildbox" from config.json.
	remoteInstOut, err := runDaemonCmd("install", "--ssh", "buildbox", "--max-sessions", "12", "--max-detached-log-bytes", "524288", "--json")
	if err != nil {
		t.Fatalf("daemon install --ssh buildbox: %v", err)
	}
	var remotePlan daemonctl.ServicePlan
	if err := json.Unmarshal([]byte(remoteInstOut), &remotePlan); err != nil {
		t.Fatalf("unmarshal remotePlan: %v", err)
	}
	if remotePlan.OS != "linux" || remotePlan.Manager != daemonctl.ServiceManagerSystemd || remotePlan.Binary != "/home/ci/.local/bin/makod" {
		t.Fatalf("unexpected remotePlan: %+v", remotePlan)
	}
	if !strings.Contains(remotePlan.Content, `"-max-sessions" "12"`) || !strings.Contains(remotePlan.Content, `"-max-detached-log-bytes" "524288"`) {
		t.Fatalf("expected limit flags in remote systemd unit:\n%s", remotePlan.Content)
	}
	if len(sshHosts) == 0 || sshHosts[0] != "ci@builder.internal" {
		t.Fatalf("expected SSHHost resolution to ci@builder.internal, got %v", sshHosts)
	}

	remoteUninstOut, err := runDaemonCmd("uninstall", "--ssh", "buildbox")
	if err != nil {
		t.Fatalf("daemon uninstall --ssh buildbox: %v", err)
	}
	if !strings.Contains(remoteUninstOut, "daemon service uninstalled") || !strings.Contains(remoteUninstOut, "ci@builder.internal") {
		t.Fatalf("remote uninstall output = %q", remoteUninstOut)
	}
}
