package daemonctl

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/app/daemon"
	"github.com/ironpark/mako/internal/mesh/daemonlock"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/corewire"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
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

// TestStopProtocolHelper serves a controlled daemon revision in a separate
// process so the PID fallback exercises real signals and OS lock release.
func TestStopProtocolHelper(t *testing.T) {
	mode := os.Getenv("MAKO_TEST_STOP_MODE")
	if mode == "" {
		return
	}
	lock, err := daemonlock.LockDir("")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	addr, err := config.SocketPath(lock.Dir())
	if err != nil {
		t.Fatal(err)
	}
	ln, err := transport.Listen(addr)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	revision := int64(protocol.RevisionSessionCore)
	if mode == "old" {
		revision--
	}
	for {
		conn, err := ln.Accept()
		if err != nil {
			t.Fatal(err)
		}
		s := transport.NewStream(conn)
		if _, err := s.Recv(); err != nil {
			s.Close()
			continue
		}
		if err := s.Send(protocol.TypeWelcome, "", &protocol.Welcome{Node: &protocol.Node{Revision: revision}}); err != nil {
			t.Fatal(err)
		}
		req, err := s.Recv()
		if err != nil { // Dial's initial greeting has no request.
			s.Close()
			continue
		}
		if req.Type() != protocol.TypeShutdownDaemon || req.GetShutdownDaemon() == nil {
			t.Fatalf("unexpected request %v", req)
		}
		kill := req.GetShutdownDaemon().GetKillSessions()
		if err := os.WriteFile(filepath.Join(lock.Dir(), "request"), []byte(fmt.Sprint(kill)), 0o600); err != nil {
			t.Fatal(err)
		}
		switch mode {
		case "old", "reject":
			// Dropping the request simulates an RPC failure.
		default:
			var n uint32
			if kill && mode != "stuck" {
				n = 3
			}
			if err := s.Send(protocol.TypeShutdownDaemonResult, "", &protocol.ShutdownDaemonResult{ClosedSessions: n}); err != nil {
				t.Fatal(err)
			}
		}
		s.Close()
		if mode == "accept" {
			return
		}
	}
}

func TestStopShutdownPaths(t *testing.T) {
	for _, tc := range []struct {
		name        string
		mode        string
		kill, force bool
		closed      int
	}{
		{"rpcKeep", "accept", false, false, 0},
		{"rpcClose", "accept", true, false, 3},
		{"oldRevision", "old", true, false, 1},
		{"failedRPC", "reject", true, false, 1},
		{"forceAfterRPC", "stuck", true, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			// RPC success leaves the fake core to the daemon. Fallback closes it.
			installTestCore(t, dir)
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			start, err := Start(ctx, StartOptions{Dir: dir, Binary: exe, Args: []string{"-test.run=^TestStopProtocolHelper$"},
				Environ: append(os.Environ(), "MAKO_HOME="+dir, "MAKO_TEST_STOP_MODE="+tc.mode)})
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if owner, ok := daemonlock.LockPID(dir); ok && owner == start.PID {
					_ = terminatePID(owner, true)
				}
			}()
			res, err := StopWithResult(ctx, StopOptions{Dir: dir, Force: tc.force, KillSessions: tc.kill})
			if err != nil || !res.Stopped || res.ClosedSessions != tc.closed || daemonlock.DirLockHeld(dir) {
				t.Fatalf("StopWithResult = (%+v, %v), want stopped with %d closed and lock released", res, err, tc.closed)
			}
			request, err := os.ReadFile(filepath.Join(dir, "request"))
			if tc.mode == "old" {
				if !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("old daemon received shutdown RPC: %q, %v", request, err)
				}
			} else if err != nil || string(request) != fmt.Sprint(tc.kill) {
				t.Fatalf("shutdown request = %q, %v, want %t", request, err, tc.kill)
			}
		})
	}
}

func TestStopIfIdleRefusesPreRevision85DaemonWithoutSendingShutdown(t *testing.T) {
	dir := t.TempDir()
	addr, err := config.SocketPath(dir)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := transport.Listen(addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var shutdownReceived atomic.Bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			s := transport.NewStream(conn)
			if _, rerr := s.Recv(); rerr != nil {
				_ = s.Close()
				continue
			}
			// Simulate a pre-PR daemon that predates RevisionIdleShutdown (86).
			_ = s.Send(protocol.TypeWelcome, "", &protocol.Welcome{
				Node: &protocol.Node{
					Id:       "rev85-node",
					Name:     "rev85",
					Revision: protocol.RevisionAutoName,
				},
			})
			if req, rerr := s.Recv(); rerr == nil && req.Type() == protocol.TypeShutdownDaemon {
				shutdownReceived.Store(true)
			}
			_ = s.Close()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		<-done
	})

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	res, err := StopWithResult(ctx, StopOptions{
		Dir:    dir,
		Addr:   addr,
		IfIdle: true,
	})
	if err == nil || !strings.Contains(err.Error(), "too old to support --if-idle") {
		t.Fatalf("StopWithResult(IfIdle) against rev 84 = (%+v, %v), want revision refusal error", res, err)
	}
	if res.Stopped || res.Busy {
		t.Fatalf("unexpected StopResult against rev 84: %+v", res)
	}
	if shutdownReceived.Load() {
		t.Fatal("StopWithResult(IfIdle) sent ShutdownDaemon to a rev-84 daemon")
	}
}

func TestStopWithoutDaemon(t *testing.T) {
	dir := t.TempDir()
	installTestCore(t, dir)
	for _, kill := range []bool{false, true} {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		res, err := StopWithResult(ctx, StopOptions{Dir: dir, KillSessions: kill})
		cancel()
		wantClosed := 0
		if kill {
			wantClosed = 1
		}
		if err != nil || res.Stopped || res.ClosedSessions != wantClosed || daemonlock.DirLockHeld(dir) {
			t.Fatalf("KillSessions=%t: StopWithResult = (%+v, %v), want daemon down, %d closed and lock released", kill, res, err, wantClosed)
		}
	}
}

// installTestCore serves AUTH and CLOSE from real metadata. Checking the lock
// before replying verifies that a new makod cannot attach during cleanup.
func installTestCore(t *testing.T, dir string) {
	t.Helper()
	runDir, err := config.RunDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(runDir) })
	meta := corewire.Metadata{SessionID: "test", RunID: "0123456789abcdef", Token: "test-token"}
	path, err := corewire.MetadataPath(runDir, meta.SessionID, meta.RunID)
	if err != nil {
		t.Fatal(err)
	}
	if err := corewire.WriteMetadataAtomic(path, meta); err != nil {
		t.Fatal(err)
	}
	addr, err := corewire.SocketAddr(runDir, meta.SessionID, meta.RunID)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := corewire.Listen(addr)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	t.Cleanup(func() {
		_ = ln.Close()
		<-done
	})
	go func() {
		defer close(done)
		conn, err := ln.Accept()
		if err != nil {
			return // no direct cleanup on a successful RPC
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		frame, err := corewire.ReadFrame(conn)
		var auth corewire.AuthPayload
		if err != nil || frame.Type != corewire.FrameAuth || json.Unmarshal(frame.Payload, &auth) != nil ||
			auth.SessionID != meta.SessionID || auth.RunID != meta.RunID || auth.Token != meta.Token {
			t.Errorf("incorrect core authentication: %v", err)
			return
		}
		if err := corewire.WriteJSONFrame(conn, corewire.FrameHello, corewire.HelloPayload{}); err != nil {
			t.Error(err)
			return
		}
		frame, err = corewire.ReadFrame(conn)
		var closeReq corewire.ClosePayload
		if err != nil || frame.Type != corewire.FrameClose || json.Unmarshal(frame.Payload, &closeReq) != nil || closeReq.GraceMS != 2000 {
			t.Errorf("incorrect core close request: %v", err)
		}
		if owner, ok := daemonlock.LockPID(dir); !ok || owner != os.Getpid() {
			t.Errorf("cleanup lock owner = (%d, %t), want caller PID %d", owner, ok, os.Getpid())
		}
	}()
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

func TestIsDefaultSocketLockStatusAndInspectNoSideEffects(t *testing.T) {
	missingHome := filepath.Join(t.TempDir(), "nonexistent-mako-home")
	t.Setenv("MAKO_HOME", missingHome)

	if !IsDefaultSocket("") {
		t.Fatal("IsDefaultSocket(\"\") = false, want true")
	}
	if IsDefaultSocket("/tmp/some-other-daemon.sock") {
		t.Fatal("IsDefaultSocket(other) = true, want false")
	}
	wantSock, err := config.SocketPathFor(missingHome)
	if err != nil {
		t.Fatalf("SocketPathFor: %v", err)
	}
	if !IsDefaultSocket(wantSock) {
		t.Fatalf("IsDefaultSocket(%q) = false, want true", wantSock)
	}

	if held, pid := LockStatus(missingHome); held || pid != 0 {
		t.Fatalf("LockStatus(missing) = (%v, %d), want (false, 0)", held, pid)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	st, err := Inspect(ctx, missingHome, "")
	if err != nil {
		t.Fatalf("Inspect(missing): %v", err)
	}
	if st.Running || st.Reachable || st.LockHeld || st.PID != 0 {
		t.Fatalf("Inspect(missing) = %+v, want stopped", st)
	}
	if _, statErr := os.Stat(missingHome); !os.IsNotExist(statErr) {
		t.Fatalf("read-only daemonctl helpers created %q (err=%v)", missingHome, statErr)
	}
	runDir, err := config.RunDirPath(missingHome)
	if err != nil {
		t.Fatalf("RunDirPath: %v", err)
	}
	if _, statErr := os.Stat(runDir); !os.IsNotExist(statErr) {
		t.Fatalf("read-only daemonctl helpers created run dir %q (err=%v)", runDir, statErr)
	}

	// Verify LockStatus reports held + PID when a directory lock is held.
	lockHome := t.TempDir()
	lock, err := daemonlock.LockDir(lockHome)
	if err != nil {
		t.Fatalf("LockDir: %v", err)
	}
	defer lock.Release()
	held, pid := LockStatus(lockHome)
	if !held || pid != os.Getpid() {
		t.Fatalf("LockStatus(locked) = (%v, %d), want (true, %d)", held, pid, os.Getpid())
	}
}

func TestCleanEnvForDirStripsOrResolvesMakoSSHAgentProxySock(t *testing.T) {
	home := t.TempDir()
	runDir, err := config.RunDir(home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(runDir) })

	proxySock := filepath.Join(runDir, "sa", "sa-sessionA.sock")
	if runtime.GOOS != "windows" && len(proxySock) > 96 {
		// Use makoenv's computed SessionSSHAgentDir via CleanEnvForDir detection.
		proxySock = "/tmp/mako-sa-501-deadbe/sa-sessionA.sock"
	}

	// 1. Without a persisted real upstream fallback, CleanEnvForDir strips Mako's sa-*.sock completely.
	cleaned := CleanEnvForDir([]string{
		"PATH=/usr/bin",
		"GGUI_VIEWER=1",
		"SSH_AUTH_SOCK=" + proxySock,
	}, home)
	for _, entry := range cleaned {
		if strings.HasPrefix(entry, "GGUI_") || strings.HasPrefix(entry, "SSH_AUTH_SOCK=") {
			t.Fatalf("CleanEnvForDir retained unexpected entry %q in %v", entry, cleaned)
		}
	}

	// 2. Real non-Mako SSH_AUTH_SOCK is preserved untouched.
	realSock := "/tmp/real-system-ssh-agent.sock"
	if runtime.GOOS == "windows" {
		realSock = `C:\Temp\real-system-ssh-agent.sock`
	}
	cleanedReal := CleanEnvForDir([]string{"SSH_AUTH_SOCK=" + realSock}, home)
	if !slices.Contains(cleanedReal, "SSH_AUTH_SOCK="+realSock) {
		t.Fatalf("CleanEnvForDir dropped real SSH_AUTH_SOCK: %v", cleanedReal)
	}

	// 3. When core metadata records a real non-Mako SSHAgentFallback for sa-sessionA.sock,
	// CleanEnvForDir resolves SSH_AUTH_SOCK back to that real host upstream.
	metaPath, err := corewire.MetadataPath(runDir, "sessionA", "0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	if err := corewire.WriteMetadataAtomic(metaPath, corewire.Metadata{
		ProtoVersion:     corewire.ProtoVersion,
		SessionID:        "sessionA",
		RunID:            "0123456789abcdef",
		Mode:             corewire.ModePTY,
		SSHAgentSock:     proxySock,
		SSHAgentFallback: realSock,
	}); err != nil {
		t.Fatal(err)
	}
	cleanedResolved := CleanEnvForDir([]string{"SSH_AUTH_SOCK=" + proxySock}, home)
	if !slices.Contains(cleanedResolved, "SSH_AUTH_SOCK="+realSock) {
		t.Fatalf("CleanEnvForDir = %v, want resolved SSH_AUTH_SOCK=%s", cleanedResolved, realSock)
	}
}

func TestTailLogAndNoPrefixPinning(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "makod.log")

	// Missing file returns (nil, nil).
	if lines, err := TailLog(path, 10); err != nil || lines != nil {
		t.Fatalf("missing file: got (%v, %v), want (nil, nil)", lines, err)
	}

	var buf bytes.Buffer
	for i := range 2000 {
		fmt.Fprintf(&buf, "line-%04d %s\r\n", i, strings.Repeat("x", 100))
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	lines, err := TailLog(path, 5)
	if err != nil {
		t.Fatalf("TailLog: %v", err)
	}
	if len(lines) != 5 {
		t.Fatalf("len(lines) = %d, want 5", len(lines))
	}
	if cap(lines) > 8 {
		t.Fatalf("cap(lines) = %d, backing slice retained discarded lines", cap(lines))
	}
	for i, got := range lines {
		want := fmt.Sprintf("line-%04d %s", 1995+i, strings.Repeat("x", 100))
		if got != want {
			t.Fatalf("line[%d] = %q, want %q", i, got, want)
		}
	}
}

func FuzzTailLinesMatchesReference(f *testing.F) {
	f.Add([]byte(""), 5)
	f.Add([]byte("\n"), 5)
	f.Add([]byte("\r\n"), 5)
	f.Add([]byte("\n\n"), 1)
	f.Add([]byte("\n\n"), 2)
	f.Add([]byte("a\r\nb\r\nc\n"), 2)
	f.Add([]byte("a\r\r\nb\r"), 3)
	f.Add([]byte("only-one-line"), 1)

	ref := func(raw []byte, maxLines int) []string {
		if maxLines <= 0 {
			return nil
		}
		text := strings.ReplaceAll(string(raw), "\r\n", "\n")
		text = strings.TrimSuffix(text, "\n")
		if text == "" {
			return nil
		}
		lines := strings.Split(text, "\n")
		if len(lines) > maxLines {
			lines = lines[len(lines)-maxLines:]
		}
		return lines
	}

	f.Fuzz(func(t *testing.T, raw []byte, maxLines int) {
		if maxLines < 0 {
			maxLines = 0
		}
		if maxLines > 50 {
			maxLines = maxLines%50 + 1
		}
		got := tailLines(raw, maxLines)
		want := ref(raw, maxLines)
		if !slices.Equal(got, want) {
			t.Fatalf("tailLines(%q, %d) = %#v, want %#v", raw, maxLines, got, want)
		}
	})
}
