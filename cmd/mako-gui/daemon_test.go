package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/app/gui"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/mesh/daemonctl"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestSpawnDetachedDaemonRunsStandaloneMakodAndSurvivesShutdown(t *testing.T) {
	home := t.TempDir()
	makoHome := t.TempDir()
	cfgJSON := `{"node_id":"gui-detached-node","name":"gui-bg","p2p":{"disabled":true},"discovery":{"mdns":false,"tailscale":false}}`
	if err := os.WriteFile(filepath.Join(makoHome, "config.json"), []byte(cfgJSON), 0o600); err != nil {
		t.Fatalf("write config.json: %v", err)
	}

	// Build a standalone makod binary beside a synthetic mako-gui path so
	// SpawnDetachedDaemon discovers and launches the sibling makod executable.
	binDir := t.TempDir()
	exeSuffix := ""
	if runtime.GOOS == "windows" {
		exeSuffix = ".exe"
	}
	makodBin := filepath.Join(binDir, "makod"+exeSuffix)
	buildCmd := exec.Command("go", "build", "-o", makodBin, "../makod")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build standalone makod: %v\n%s", err, string(out))
	}
	makoCoreBin := filepath.Join(binDir, "mako-core"+exeSuffix)
	coreBuildCmd := exec.Command("go", "build", "-o", makoCoreBin, "../mako-core")
	if out, err := coreBuildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build standalone mako-core: %v\n%s", err, string(out))
	}
	fakeGUIExe := filepath.Join(binDir, "mako-gui"+exeSuffix)

	sockPath, err := config.SocketPath(makoHome)
	if err != nil {
		t.Fatalf("config.SocketPath: %v", err)
	}
	runDir, _ := config.RunDir(makoHome)

	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("MAKO_HOME", makoHome)
	t.Setenv("MAKO_CORE_BIN", "")
	t.Setenv("TERM", "dumb")
	t.Setenv("GGUI_REMOTE", "")

	t.Cleanup(func() {
		stopCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_, _ = daemonctl.Stop(stopCtx, daemonctl.StopOptions{Dir: makoHome, Addr: sockPath, Force: true, KillSessions: true})
		if runDir != "" {
			_ = os.RemoveAll(runDir)
		}
	})

	// A limit for a makod that hangs, not for a slow one: beside the other
	// packages of `go test ./...` the start and the session's open took
	// more than 15 seconds together, 5 alone.
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	if err := gui.SpawnDetachedDaemon(ctx, fakeGUIExe, sockPath); err != nil {
		logBytes, _ := os.ReadFile(filepath.Join(makoHome, "makod.log"))
		t.Fatalf("SpawnDetachedDaemon: %v\nlog:\n%s", err, string(logBytes))
	}

	// A daemon already serving is used: asking again must not start a second
	// one, which would only fail on makod.lock and say so in the log.
	logBefore, _ := os.ReadFile(filepath.Join(makoHome, "makod.log"))
	if err := gui.SpawnDetachedDaemon(ctx, fakeGUIExe, sockPath); err != nil {
		t.Fatalf("SpawnDetachedDaemon with a daemon running: %v", err)
	}
	if logAfter, _ := os.ReadFile(filepath.Join(makoHome, "makod.log")); strings.Contains(string(logAfter[len(logBefore):]), "daemon stopped") {
		t.Fatalf("a second daemon was started and failed:\n%s", logAfter[len(logBefore):])
	}

	c, err := client.Dial(ctx, sockPath)
	if err != nil {
		t.Fatalf("Dial detached daemon: %v", err)
	}
	defer c.Close()

	if c.Node().GetId() != "gui-detached-node" {
		t.Fatalf("Node.Id = %q, want %q", c.Node().GetId(), "gui-detached-node")
	}

	if runtime.GOOS != "windows" {
		sess, err := c.Open(ctx, &protocol.OpenSession{
			Agent:   "shell",
			Project: t.TempDir(),
			Args:    []string{"-c", "sleep 30"},
			Cols:    80,
			Rows:    24,
		})
		if err != nil {
			t.Fatalf("Open session on detached daemon: %v", err)
		}
		if sess.GetState() != protocol.StateRunning {
			t.Fatalf("session state = %q, want %q", sess.GetState(), protocol.StateRunning)
		}
		_ = c.Kill(ctx, &protocol.CloseSession{SessionId: sess.GetId()})
	}
}
