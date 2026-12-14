package daemon

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/core"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/corewire"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

func startTestDaemonForLimits(t *testing.T, cfg *config.Config) (*Daemon, context.Context, func(), <-chan struct{}) {
	t.Helper()
	if cfg == nil {
		cfg = config.Default()
	}
	cfg.P2P.Disabled = true
	cfg.Discovery = config.Discovery{}
	d := New(cfg, nil)
	d.dir = t.TempDir()

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	done := make(chan struct{})
	var runErr error
	go func() {
		runErr = d.Run(ctx)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	select {
	case <-d.Ready():
	case <-done:
		t.Fatalf("daemon startup failed: %v", runErr)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	return d, ctx, cancel, done
}

func TestShutdownDaemonIfIdleRefusesWhenBusyAndStopsWhenIdle(t *testing.T) {
	d, ctx, _, done := startTestDaemonForLimits(t, nil)

	// 1. Seed a live session and an exited session.
	liveSess, err := session.StartHeadless(session.Spec{ID: "live-1"})
	if err != nil {
		t.Fatal(err)
	}
	_, liveRun := seedTestRecordWithRun(t, d, sessionstore.Record{ID: liveSess.ID()}, sessionstore.PhaseLive, sessionstore.ExecState{})
	d.storeSessions().RunAttachSession(liveRun, liveSess)
	d.sessions.add(liveSess)

	exitedSess, err := session.StartHeadless(session.Spec{ID: "exited-1"})
	if err != nil {
		t.Fatal(err)
	}
	exitedSess.ExitHeadless(0)
	seedTestRecord(t, d, sessionstore.Record{ID: exitedSess.ID()})
	d.sessions.add(exitedSess)

	// Also open an active Watch stream from another client.
	watchStream, _, err := transport.Dial(ctx, d.Socket(), &protocol.Hello{Name: "watcher"})
	if err != nil {
		t.Fatal(err)
	}
	defer watchStream.Close()
	if err := watchStream.Send(protocol.TypeWatch, "w1", &protocol.Watch{}); err != nil {
		t.Fatal(err)
	}
	if first, err := watchStream.Recv(); err != nil || first.Type() != protocol.TypeChanged {
		t.Fatalf("initial watch Changed = %v, %v", first, err)
	}

	// 2. ShutdownDaemon{IfIdle: true} must report Busy=true with 1 active session and 1 active client.
	ctlStream, _, err := transport.Dial(ctx, d.Socket(), &protocol.Hello{Name: "ctl"})
	if err != nil {
		t.Fatal(err)
	}
	defer ctlStream.Close()

	res, err := transport.CallContext[*protocol.ShutdownDaemonResult](ctx, ctlStream, protocol.TypeShutdownDaemon, &protocol.ShutdownDaemon{
		IfIdle: true,
	})
	if err != nil {
		t.Fatalf("ShutdownDaemon(if_idle=true while busy): %v", err)
	}
	if !res.GetBusy() || res.GetActiveSessions() != 1 || res.GetActiveClients() != 1 {
		t.Fatalf("busy result = %+v, want busy=true active_sessions=1 active_clients=1", res)
	}
	select {
	case <-done:
		t.Fatal("daemon exited despite busy if_idle refusal")
	default:
	}

	// 3. Close the live session while keeping watchStream connected -> still busy with active_clients=1.
	if err := d.closeSession(liveSess.ID()); err != nil {
		t.Fatal(err)
	}
	res2, err := transport.CallContext[*protocol.ShutdownDaemonResult](ctx, ctlStream, protocol.TypeShutdownDaemon, &protocol.ShutdownDaemon{
		IfIdle: true,
	})
	if err != nil {
		t.Fatalf("ShutdownDaemon(if_idle=true with watcher): %v", err)
	}
	if !res2.GetBusy() || res2.GetActiveSessions() != 0 || res2.GetActiveClients() != 1 {
		t.Fatalf("watcher-only result = %+v, want busy=true active_sessions=0 active_clients=1", res2)
	}

	// 4. Disconnect watchStream; once watcher count drops to 0, if_idle stops the daemon cleanly
	// even though exited-1 remains in history.
	_ = watchStream.Close()
	deadline := time.Now().Add(3 * time.Second)
	for d.changes.watcherCount() > 0 && time.Now().Before(deadline) {
		time.Sleep(15 * time.Millisecond)
	}

	res3, err := transport.CallContext[*protocol.ShutdownDaemonResult](ctx, ctlStream, protocol.TypeShutdownDaemon, &protocol.ShutdownDaemon{
		IfIdle: true,
	})
	if err != nil {
		t.Fatalf("ShutdownDaemon(if_idle=true when idle): %v", err)
	}
	if res3.GetBusy() {
		t.Fatalf("expected busy=false when idle, got %+v", res3)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not shut down when idle")
	}
}

func TestMaxSessionsEnforcedConcurrentlyAndFreedOnExit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix shell test")
	}
	cfg := config.Default()
	cfg.Shell.Command = []string{"/bin/sh"}
	cfg.Limits.MaxSessions = 2
	d, ctx, _, _ := startTestDaemonForLimits(t, cfg)

	proj := t.TempDir()
	const attempts = 6
	var wg sync.WaitGroup
	results := make([]*protocol.SessionInfo, attempts)
	errs := make([]error, attempts)

	for i := range attempts {
		wg.Go(func() {
			s, _, err := transport.Dial(ctx, d.Socket(), &protocol.Hello{})
			if err != nil {
				errs[i] = err
				return
			}
			defer s.Close()
			info, err := transport.CallContext[*protocol.SessionInfo](ctx, s, protocol.TypeOpenSession, &protocol.OpenSession{
				Agent:   "shell",
				Project: proj,
				Args:    []string{"-c", "sleep 30"},
			})
			results[i] = info
			errs[i] = err
		})
	}
	wg.Wait()

	var opened []*protocol.SessionInfo
	var limitErrs int
	for i := range attempts {
		if errs[i] == nil && results[i] != nil {
			opened = append(opened, results[i])
		} else if errs[i] != nil && strings.Contains(errs[i].Error(), "maximum active sessions limit reached (2)") {
			limitErrs++
		} else {
			t.Fatalf("attempt %d unexpected result: info=%v err=%v", i, results[i], errs[i])
		}
	}
	if len(opened) != 2 || limitErrs != attempts-2 {
		t.Fatalf("opened=%d limitErrs=%d, want 2 opened and %d refused", len(opened), limitErrs, attempts-2)
	}

	// Closing one session frees a slot so a new session can launch.
	if err := d.closeSession(opened[0].GetId()); err != nil {
		t.Fatalf("closeSession: %v", err)
	}
	s, _, err := transport.Dial(ctx, d.Socket(), &protocol.Hello{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	nextInfo, err := transport.CallContext[*protocol.SessionInfo](ctx, s, protocol.TypeOpenSession, &protocol.OpenSession{
		Agent:   "shell",
		Project: proj,
		Args:    []string{"-c", "sleep 30"},
	})
	if err != nil {
		t.Fatalf("expected new session launch after freeing slot, got: %v", err)
	}
	_ = d.closeSession(nextInfo.GetId())
	_ = d.closeSession(opened[1].GetId())
}

func TestMaxDetachedLogBytesCapsCoreRingBuffer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix shell test")
	}
	coreBin := os.Getenv("MAKO_CORE_BIN")
	if coreBin == "" {
		tmp := t.TempDir()
		coreBin = filepath.Join(tmp, "mako-core")
		outDir, err := filepath.Abs("../../../cmd/mako-core")
		if err != nil {
			t.Fatal(err)
		}
		buildCmd := exec.Command("go", "build", "-o", coreBin, outDir)
		buildCmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		if out, err := buildCmd.CombinedOutput(); err != nil {
			t.Fatalf("build mako-core: %v\n%s", err, string(out))
		}
	}
	// Verify ClampRingSize and corewire BootConfig cap directly on core.NewRing
	// and end-to-end via core.Spawn when core binary is available.
	if got := core.ClampRingSize(2048, core.DefaultRingSize); got != 2048 {
		t.Fatalf("ClampRingSize(2048) = %d, want 2048", got)
	}
	if got := core.ClampRingSize(0, core.DefaultRingSize); got != core.DefaultRingSize {
		t.Fatalf("ClampRingSize(0) = %d, want %d", got, core.DefaultRingSize)
	}

	// End-to-end check on core.Spawn if mako-core binary exists on disk.
	if st, err := os.Stat(coreBin); err == nil && !st.IsDir() {
		runDir := t.TempDir()
		boot := corewire.BootConfig{
			SessionID:           "cap-sess",
			RunID:               "0123456789abcdef",
			Role:                "pty",
			Mode:                corewire.ModePTY,
			Argv:                []string{"/bin/sh", "-c", "head -c 16384 /dev/zero | tr '\\0' 'A'; sleep 5"},
			Dir:                 t.TempDir(),
			Cols:                80,
			Rows:                24,
			MaxDetachedLogBytes: 2048,
		}
		c, meta, err := core.Spawn(t.Context(), coreBin, runDir, boot)
		if err != nil {
			t.Fatalf("core.Spawn: %v", err)
		}
		addr, err := corewire.SocketAddr(runDir, meta.SessionID, meta.RunID)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if rc, derr := core.DialAddr(context.Background(), addr, meta.Token, meta.SessionID, meta.RunID); derr == nil {
				_ = rc.Close(500 * time.Millisecond)
			}
		})
		_ = c.Detach()

		// Wait until the detached child writes > 2048 bytes into the capped ring.
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			rc, err := core.DialAddr(t.Context(), addr, meta.Token, meta.SessionID, meta.RunID)
			if err != nil {
				t.Fatalf("DialAddr: %v", err)
			}
			h := rc.Hello()
			_ = rc.Detach()
			if h.HeadSeq >= 16384 {
				retained := h.HeadSeq - h.RingStartSeq
				if retained > 2048 {
					t.Fatalf("retained ring bytes = %d (head=%d start=%d), want <= 2048", retained, h.HeadSeq, h.RingStartSeq)
				}
				return
			}
			time.Sleep(30 * time.Millisecond)
		}
		t.Fatal("timed out waiting for detached child output to exceed 16384 bytes")
	}
}
