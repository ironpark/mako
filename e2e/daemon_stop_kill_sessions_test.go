//go:build unix

package e2e_test

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/app/daemon"
	"github.com/ironpark/mako/internal/mesh/p2p"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/corewire"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

func TestDaemonStopKillSessions(t *testing.T) {
	t.Run("preserve_and_reattach", func(t *testing.T) {
		const agent = `while IFS= read -r marker; do echo "reply-$marker pid=$$"; done`
		f := newCoreFixture(t, "responder", agent, "")
		checkTerminalReply(t, f, "before")

		f.env.mustCLI("daemon", "stop")
		waitForProcessExit(t, f.daemon.cmd.Process.Pid)
		checkLiveCore(t, f.meta)
		meta := readStopTestMetadata(t, f.metaPath)
		if meta.SessionID != f.id || meta.RunID != f.meta.RunID || meta.AgentPID != f.meta.AgentPID || meta.CorePID != f.meta.CorePID {
			t.Fatal("session or process identity changed in the retained core metadata")
		}

		f.restart(t)
		if info := f.info(t); info == nil || info.GetState() != protocol.StateRunning {
			t.Fatalf("session after restart = %v, want running", info)
		}
		checkTerminalReply(t, f, "after")
		if err := f.daemon.dial(t).Kill(t.Context(), &protocol.CloseSession{SessionId: f.id}); err != nil {
			t.Fatalf("close reattached session: %v", err)
		}
		waitForProcessExit(t, f.meta.AgentPID)
		waitForProcessExit(t, f.meta.CorePID)
	})

	t.Run("close_all_and_restart", func(t *testing.T) {
		f := newCoreFixture(t, "sleeper", "exec sleep 120", "")
		other, err := f.daemon.dial(t).Open(t.Context(), &protocol.OpenSession{Agent: "sleeper", Project: f.project})
		if err != nil {
			t.Fatal(err)
		}
		paths, err := filepath.Glob(filepath.Join(filepath.Dir(f.metaPath), "*.json"))
		if err != nil || len(paths) != 2 {
			t.Fatalf("expected metadata for two live sessions, got %v (%v)", paths, err)
		}
		live := map[string]corewire.Metadata{}
		for _, path := range paths {
			meta := readStopTestMetadata(t, path)
			checkLiveCore(t, meta)
			live[meta.SessionID] = meta
		}
		if len(live) != 2 || live[f.id].CorePID != f.meta.CorePID || live[other.GetId()].CorePID == 0 {
			t.Fatal("core metadata does not match both open sessions")
		}

		out := f.env.mustCLI("daemon", "stop", "--kill-sessions")
		if !strings.Contains(out, "(local sessions closed: 2)") {
			t.Fatalf("expected two closed sessions, got %q", out)
		}
		waitForProcessExit(t, f.daemon.cmd.Process.Pid)
		for _, meta := range live {
			waitForProcessExit(t, meta.AgentPID)
			waitForProcessExit(t, meta.CorePID)
		}

		f.restart(t)
		sessions, err := f.daemon.dial(t).Sessions(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range sessions {
			if _, existed := live[s.GetId()]; existed && s.GetState() != protocol.StateStopped {
				t.Fatalf("closed session after restart = %v, want stopped or absent", s)
			}
		}
	})

	t.Run("direct_cleanup_after_sigkill", func(t *testing.T) {
		f := newCoreFixture(t, "sleeper", "exec sleep 120", "")
		f.crash(t)
		waitForProcessExit(t, f.daemon.cmd.Process.Pid)
		checkLiveCore(t, f.meta)

		out := f.env.mustCLI("daemon", "stop", "--kill-sessions")
		if !strings.Contains(out, "daemon is not running (local sessions closed: 1)") {
			t.Fatalf("expected one session closed with the daemon down, got %q", out)
		}
		waitForProcessExit(t, f.meta.AgentPID)
		waitForProcessExit(t, f.meta.CorePID)
	})

	t.Run("ivnp_peer_rejected", testPeerShutdownRejected)
}

func readStopTestMetadata(t *testing.T, path string) corewire.Metadata {
	t.Helper()
	var m corewire.Metadata
	if err := json.Unmarshal([]byte(readFile(t, path)), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func checkLiveCore(t *testing.T, meta corewire.Metadata) {
	t.Helper()
	for _, pid := range []int{meta.CorePID, meta.AgentPID} {
		if pid <= 0 {
			t.Fatalf("invalid PID %d for session %s", pid, meta.SessionID)
		}
		if err := syscall.Kill(pid, 0); err != nil {
			t.Fatalf("session %s PID %d should be alive: %v", meta.SessionID, pid, err)
		}
	}
}

func waitForProcessExit(t *testing.T, pid int) {
	t.Helper()
	awaitCore(t, fmt.Sprintf("PID %d to exit", pid), func() bool {
		return syscall.Kill(pid, 0) == syscall.ESRCH
	})
}

func checkTerminalReply(t *testing.T, f *coreFixture, marker string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	a, err := f.daemon.dial(t).AttachStream(ctx, &protocol.Attach{SessionId: f.id})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	stop := context.AfterFunc(ctx, func() { _ = a.Close() })
	defer stop()
	if err := a.Input([]byte(marker + "\r")); err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("reply-%s pid=%d", marker, f.meta.AgentPID)
	var output strings.Builder
	for !strings.Contains(output.String(), want) {
		ev, err := a.Recv()
		if err != nil {
			t.Fatalf("waiting for %q: %v (output %q)", want, err, output.String())
		}
		output.Write(ev.Data)
	}
}

func testPeerShutdownRejected(t *testing.T) {
	// Run the target daemon and a trusted IVNP host on ephemeral loopback
	// listeners. LANOnly exercises the real peer stream without public overlays.
	env := newTestEnv(t)
	t.Setenv("MAKO_HOME", env.makoHome)
	t.Setenv("HOME", env.home)
	t.Setenv("TMPDIR", env.tmpDir)
	t.Setenv("SSH_AUTH_SOCK", "")
	peer, err := p2p.New(t.Context(), p2p.Config{
		Dir: t.TempDir(), Host: "127.0.0.1", LANOnly: true, NoNAT: true, Node: "caller",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer peer.Close()
	if err := p2p.NewKeys(env.makoHome).Add(peer.Key(), "caller"); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.Name = "shutdown-target"
	cfg.P2P.Listen = "127.0.0.1:0"
	cfg.Discovery = config.Discovery{}
	logs := &syncBuffer{}
	d := daemon.New(cfg, slog.New(slog.NewTextHandler(logs, nil)))
	d.SetLANOnly(true)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	done := make(chan struct{})
	var runErr error
	go func() {
		defer close(done)
		runErr = d.Run(ctx)
	}()
	defer func() { cancel(); <-done }()
	select {
	case <-d.Ready():
	case <-done:
		t.Fatalf("target exited: %v\n%s", runErr, logs.String())
	case <-ctx.Done():
		t.Fatalf("target startup: %v\n%s", ctx.Err(), logs.String())
	}

	target := d.Self()
	conn, err := peer.Open(ctx, target.GetPeerId(), target.GetMultiaddrs())
	if err != nil {
		t.Fatalf("open peer stream: %v\n%s", err, logs.String())
	}
	stream := transport.NewPeerStream(conn)
	transport.CloseWith(stream, ctx)
	defer stream.Close()
	node, err := transport.Greet(stream, &protocol.Hello{})
	if err != nil || node.GetId() != target.GetId() {
		t.Fatalf("peer greeting from %q: %v", node.GetId(), err)
	}
	if err := stream.Send(protocol.TypeShutdownDaemon, "stop", &protocol.ShutdownDaemon{KillSessions: true}); err != nil {
		t.Fatal(err)
	}
	reply, err := stream.Recv()
	if err != nil {
		t.Fatal(err)
	}
	if reply.GetId() != "stop" || reply.GetError().GetMessage() != "shutdown_daemon is only allowed on the local daemon socket" {
		t.Fatalf("peer shutdown reply = %v", reply)
	}

	// A fresh local connection verifies the same daemon still serves requests.
	if nodes := env.mustCLI("-no-autostart", "nodes"); !strings.Contains(nodes, cfg.Name) {
		t.Fatalf("target missing from local nodes after peer shutdown request: %s", nodes)
	}
}
