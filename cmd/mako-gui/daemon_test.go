package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/client"
	"github.com/ironpark/mako/internal/config"
	"github.com/ironpark/mako/internal/gui"
	"github.com/ironpark/mako/internal/protocol"
)

func TestMain(m *testing.M) {
	if os.Getenv("MAKOGUI_TEST_HELPER") == "1" {
		_ = os.Unsetenv("MAKOGUI_TEST_HELPER")
		if raw := os.Getenv("MAKOGUI_TEST_ARGS"); raw != "" {
			_ = os.Unsetenv("MAKOGUI_TEST_ARGS")
			var args []string
			if err := json.Unmarshal([]byte(raw), &args); err != nil {
				_, _ = os.Stderr.WriteString("unmarshal MAKOGUI_TEST_ARGS: " + err.Error() + "\n")
				os.Exit(2)
			}
			os.Args = args
		}
		main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestSpawnDetachedDaemonRunsStandaloneAndSurvivesShutdown(t *testing.T) {
	home := t.TempDir()
	makoHome := t.TempDir()
	cfgJSON := `{"node_id":"gui-detached-node","name":"gui-bg","p2p":{"disabled":true},"discovery":{"mdns":false,"tailscale":false}}`
	if err := os.WriteFile(filepath.Join(makoHome, "config.json"), []byte(cfgJSON), 0o600); err != nil {
		t.Fatalf("write config.json: %v", err)
	}

	sockPath, err := config.SocketPath(makoHome)
	if err != nil {
		t.Fatalf("config.SocketPath: %v", err)
	}
	runDir, _ := config.RunDir(makoHome)

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	rawArgs, _ := json.Marshal([]string{"mako-gui", gui.DaemonSubcommand})

	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("MAKO_HOME", makoHome)
	t.Setenv("TERM", "dumb")
	t.Setenv("GGUI_REMOTE", "")
	t.Setenv("MAKOGUI_TEST_HELPER", "1")
	t.Setenv("MAKOGUI_TEST_ARGS", string(rawArgs))

	t.Cleanup(func() {
		if raw, err := os.ReadFile(filepath.Join(makoHome, "makod.lock")); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && pid > 0 {
				if p, err := os.FindProcess(pid); err == nil {
					_ = p.Signal(syscall.SIGTERM)
					time.Sleep(100 * time.Millisecond)
					_ = p.Kill()
				}
			}
		}
		if runDir != "" {
			_ = os.RemoveAll(runDir)
		}
	})

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := gui.SpawnDetachedDaemon(ctx, exe, sockPath); err != nil {
		logBytes, _ := os.ReadFile(filepath.Join(makoHome, "makod.log"))
		t.Fatalf("SpawnDetachedDaemon: %v\nlog:\n%s", err, string(logBytes))
	}

	// A daemon already serving is used: asking again must not start a second
	// one, which would only fail on makod.lock and say so in the log.
	logBefore, _ := os.ReadFile(filepath.Join(makoHome, "makod.log"))
	if err := gui.SpawnDetachedDaemon(ctx, exe, sockPath); err != nil {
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
