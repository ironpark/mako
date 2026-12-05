//go:build unix

package session

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/core"
	"github.com/ironpark/mako/internal/agent/procscope"
	"github.com/ironpark/mako/internal/wire/corewire"
	"github.com/ironpark/mako/internal/wire/protocol"
)

var (
	testCoreOnce sync.Once
	testCoreDir  string
	testCorePath string
	testCoreErr  error
)

func TestMain(m *testing.M) {
	code := m.Run()
	if testCoreDir != "" {
		_ = os.RemoveAll(testCoreDir)
	}
	os.Exit(code)
}

func ensureTestCoreBinary(t *testing.T) string {
	t.Helper()
	testCoreOnce.Do(func() {
		dir, err := os.MkdirTemp("", "mako-session-core-*")
		if err != nil {
			testCoreErr = err
			return
		}
		testCoreDir = dir
		bin := filepath.Join(dir, "mako-core")
		cmd := exec.Command("go", "build", "-o", bin, "github.com/ironpark/mako/cmd/mako-core")
		if out, err := cmd.CombinedOutput(); err != nil {
			testCoreErr = fmt.Errorf("go build ./cmd/mako-core: %w\n%s", err, out)
			return
		}
		testCorePath = bin
	})
	if testCoreErr != nil {
		t.Fatalf("build test mako-core: %v", testCoreErr)
	}
	return testCorePath
}

func newTestCoreSpawner(t *testing.T, onMeta func(corewire.Metadata)) (Spawner, string) {
	t.Helper()
	bin := ensureTestCoreBinary(t)
	runDir := t.TempDir()
	t.Cleanup(func() {
		_, _ = corewire.CloseAllInDir(context.Background(), runDir, 500*time.Millisecond)
	})
	return NewCoreSpawner(bin, runDir, "pty", onMeta), runDir
}

func TestCoreSpawnerStartDetachReattachAndClose(t *testing.T) {
	var (
		metaMu sync.Mutex
		meta   corewire.Metadata
	)
	sp, runDir := newTestCoreSpawner(t, func(m corewire.Metadata) {
		metaMu.Lock()
		meta = m
		metaMu.Unlock()
	})

	// Spawn a shell that starts a background descendant in MAKO_SCOPE, sets a
	// title, emits BEFORE_DETACH + a DA1 query, then echoes stdin lines.
	s, err := Start(Spec{
		ID:      "core-e2e-1",
		Command: []string{"/bin/sh", "-c", `nohup sleep 60 >/dev/null 2>&1 & printf '\033]2;core-title\007\033[cBEFORE_DETACH\n'; cat`},
		Cols:    80,
		Rows:    24,
		Spawner: sp,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	metaMu.Lock()
	gotMeta := meta
	metaMu.Unlock()

	if gotMeta.AgentPID <= 0 || gotMeta.CorePID <= 0 || gotMeta.AgentPID == gotMeta.CorePID {
		t.Fatalf("unexpected meta PIDs: %+v", gotMeta)
	}
	if got := s.PID(); got != gotMeta.AgentPID {
		t.Fatalf("s.PID() = %d, want agent_pid %d (core_pid=%d)", got, gotMeta.AgentPID, gotMeta.CorePID)
	}

	waitFor(t, func() bool {
		snap, err := s.Snapshot(false)
		return err == nil && strings.Contains(snap.GetText(), "BEFORE_DETACH")
	})
	if got := s.Info().GetTitle(); got != "core-title" {
		t.Fatalf("title before detach = %q, want core-title", got)
	}

	// Verify descendant is tracked under s.scope before Detach.
	scope := s.currentScope()
	waitFor(t, func() bool {
		return len(procscope.Swept(scope, gotMeta.AgentPID)) >= 2
	})

	if err := s.Detach(); err != nil {
		t.Fatalf("Detach: %v", err)
	}
	if !s.Detached() {
		t.Fatal("Detached() = false after Detach")
	}
	select {
	case <-s.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("s.Done() did not close after Detach")
	}

	// Child and descendant must still be running while detached.
	if len(procscope.Swept(scope, gotMeta.AgentPID)) < 2 {
		t.Fatalf("processes died on Detach: %v", procscope.Swept(scope, gotMeta.AgentPID))
	}

	metaPath, err := corewire.MetadataPath(runDir, gotMeta.SessionID, gotMeta.RunID)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c2, _, err := core.Dial(ctx, metaPath)
	if err != nil {
		t.Fatalf("Dial after Detach: %v", err)
	}

	s2, err := AttachCoreClient(Spec{ID: "core-e2e-1", Cols: 80, Rows: 24}, c2)
	if err != nil {
		t.Fatalf("AttachCoreClient: %v", err)
	}
	defer s2.Close()

	if got := s2.PID(); got != gotMeta.AgentPID {
		t.Fatalf("reattached s2.PID() = %d, want %d", got, gotMeta.AgentPID)
	}
	if got := s2.Info().GetTitle(); got != "core-title" {
		t.Fatalf("reattached title = %q, want core-title", got)
	}
	snap, err := s2.Snapshot(false)
	if err != nil || !strings.Contains(snap.GetText(), "BEFORE_DETACH") {
		t.Fatalf("reattached snapshot = %q, err=%v", snap.GetText(), err)
	}

	// Verify live I/O still works after reattach.
	if _, err := s2.Write([]byte("AFTER_REATTACH\n")); err != nil {
		t.Fatalf("s2.Write: %v", err)
	}
	waitFor(t, func() bool {
		snap, err := s2.Snapshot(false)
		return err == nil && strings.Contains(snap.GetText(), "AFTER_REATTACH")
	})

	// Close must kill the child and sweep all descendants synchronously.
	if err := s2.Close(); err != nil {
		t.Fatalf("s2.Close: %v", err)
	}
	if pids := procscope.Swept(scope, gotMeta.AgentPID); len(pids) > 0 {
		t.Fatalf("descendants survived coreProc.Close(): %v", pids)
	}
}

func TestAttachCoreClientLingeredExited(t *testing.T) {
	var (
		metaMu sync.Mutex
		meta   corewire.Metadata
	)
	sp, runDir := newTestCoreSpawner(t, func(m corewire.Metadata) {
		metaMu.Lock()
		meta = m
		metaMu.Unlock()
	})

	gate := filepath.Join(t.TempDir(), "exit-now")
	s, err := Start(Spec{
		ID:      "core-linger",
		Command: []string{"/bin/sh", "-c", `printf 'READY_TO_DETACH\n'; while [ ! -e '` + gate + `' ]; do sleep 0.02; done; printf 'LINGER_OUTPUT\n'; exit 42`},
		Cols:    80,
		Rows:    24,
		Spawner: sp,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	waitFor(t, func() bool {
		snap, err := s.Snapshot(false)
		return err == nil && strings.Contains(snap.GetText(), "READY_TO_DETACH")
	})

	if err := s.Detach(); err != nil {
		t.Fatalf("Detach: %v", err)
	}

	// Trigger exit while detached so core lingers with Exited=true, ExitCode=42.
	if err := os.WriteFile(gate, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}

	metaMu.Lock()
	gotMeta := meta
	metaMu.Unlock()
	metaPath, err := corewire.MetadataPath(runDir, gotMeta.SessionID, gotMeta.RunID)
	if err != nil {
		t.Fatal(err)
	}

	waitFor(t, func() bool {
		raw, err := os.ReadFile(metaPath)
		if err != nil {
			return false
		}
		var m corewire.Metadata
		return json.Unmarshal(raw, &m) == nil && m.Exited && m.ExitCode == 42
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c2, _, err := core.Dial(ctx, metaPath)
	if err != nil {
		t.Fatalf("Dial lingered core: %v", err)
	}
	if !c2.Hello().Exited || c2.Hello().ExitCode != 42 {
		t.Fatalf("unexpected hello for lingered core: %+v", c2.Hello())
	}

	s2, err := AttachCoreClient(Spec{ID: "core-linger", Cols: 80, Rows: 24}, c2)
	if err != nil {
		t.Fatalf("AttachCoreClient lingered: %v", err)
	}
	defer s2.Close()

	select {
	case <-s2.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("lingered session Done() did not close")
	}

	info := s2.Info()
	if info.GetState() != protocol.StateExited {
		t.Fatalf("state = %v, want StateExited", info.GetState())
	}
	if info.GetExitCode() != 42 {
		t.Fatalf("exitCode = %d, want 42", info.GetExitCode())
	}
	snap, err := s2.Snapshot(false)
	if err != nil || !strings.Contains(snap.GetText(), "LINGER_OUTPUT") {
		t.Fatalf("snapshot = %q, err=%v", snap.GetText(), err)
	}

	// Reap removes the metadata file.
	waitFor(t, func() bool {
		_, err := os.Stat(metaPath)
		return os.IsNotExist(err)
	})
}

func TestCoreRestartReplacesChildProcess(t *testing.T) {
	sp, _ := newTestCoreSpawner(t, nil)
	s, err := Start(Spec{
		ID:      "core-restart",
		Command: []string{"/bin/sh", "-c", "printf 'V1\\n'; sleep 30"},
		Cols:    80,
		Rows:    24,
		Spawner: sp,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer s.Close()

	pid1 := s.PID()
	if pid1 <= 0 {
		t.Fatalf("pid1 = %d, want > 0", pid1)
	}
	waitFor(t, func() bool {
		snap, err := s.Snapshot(false)
		return err == nil && strings.Contains(snap.GetText(), "V1")
	})

	if err := s.Restart(func(context.Context) ([]string, map[string]string, error) {
		return []string{"/bin/sh", "-c", "printf 'V2\\n'; sleep 30"}, nil, nil
	}); err != nil {
		t.Fatalf("Restart: %v", err)
	}

	pid2 := s.PID()
	if pid2 <= 0 || pid2 == pid1 {
		t.Fatalf("pid2 = %d (pid1=%d), want distinct > 0", pid2, pid1)
	}
	waitFor(t, func() bool {
		snap, err := s.Snapshot(false)
		return err == nil && strings.Contains(snap.GetText(), "V2")
	})
}

func TestCoreIdleAndReadBuffering(t *testing.T) {
	bin := ensureTestCoreBinary(t)
	runDir := t.TempDir()
	t.Cleanup(func() {
		_, _ = corewire.CloseAllInDir(context.Background(), runDir, 500*time.Millisecond)
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cfg := corewire.BootConfig{
		SessionID: "core-buf-1",
		RunID:     "00000000000000aa",
		Role:      "pty",
		Mode:      corewire.ModePTY,
		BuildHash: inferBuildHash(bin),
		Argv:      []string{"/bin/sh", "-c", "printf 'HELLO_WORLD'; sleep 30"},
		Dir:       runDir,
		Scope:     "scope-buf-1",
		Cols:      80,
		Rows:      24,
	}
	client, _, err := core.Spawn(ctx, bin, runDir, cfg)
	if err != nil {
		t.Fatalf("core.Spawn: %v", err)
	}
	if err := client.Attach(0, false); err != nil {
		t.Fatalf("client.Attach: %v", err)
	}
	p := newCoreProc(client)
	defer p.Close()

	if !p.sweepsInternally() {
		t.Fatal("sweepsInternally() = false, want true")
	}

	// Read with tiny 3-byte slices to exercise leftover buffering across Read calls.
	var got strings.Builder
	small := make([]byte, 3)
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(got.String(), "HELLO_WORLD") {
		if time.Now().After(deadline) {
			t.Fatalf("timed out reading HELLO_WORLD, got %q", got.String())
		}
		n, err := p.Read(small)
		if err != nil {
			t.Fatalf("Read: %v", err)
		}
		got.Write(small[:n])
	}
	if p.outputSeq() == 0 {
		t.Fatal("outputSeq() = 0 after receiving output")
	}

	// Detach must make wait() return immediately.
	if err := p.detach(); err != nil {
		t.Fatalf("detach: %v", err)
	}
	doneWait := make(chan int64, 1)
	go func() { doneWait <- p.wait() }()
	select {
	case <-doneWait:
	case <-time.After(time.Second):
		t.Fatal("wait() did not return immediately after detach()")
	}
}

func TestCoreProcWriteReconnectsAfterDrop(t *testing.T) {
	bin := ensureTestCoreBinary(t)
	runDir, err := os.MkdirTemp("/tmp", "mkp-wrec-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = corewire.CloseAllInDir(context.Background(), runDir, 500*time.Millisecond)
		_ = os.RemoveAll(runDir)
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cfg := corewire.BootConfig{
		SessionID: "core-wrec-1",
		RunID:     "00000000000000ab",
		Role:      "pty",
		Mode:      corewire.ModePTY,
		BuildHash: inferBuildHash(bin),
		Argv:      []string{"/bin/sh", "-c", "stty -echo 2>/dev/null || true; printf 'READY\\n'; cat"},
		Dir:       runDir,
		Scope:     "scope-wrec-1",
		Cols:      80,
		Rows:      24,
	}
	client, meta, err := core.Spawn(ctx, bin, runDir, cfg)
	if err != nil {
		t.Fatalf("core.Spawn: %v", err)
	}
	if err := client.Attach(0, false); err != nil {
		t.Fatalf("client.Attach: %v", err)
	}
	sockAddr, err := corewire.SocketAddr(runDir, cfg.SessionID, cfg.RunID)
	if err != nil {
		t.Fatal(err)
	}
	p := newCoreProcWithReconnect(client, coreReconnectInfo{
		addr:      sockAddr,
		token:     meta.Token,
		sessionID: cfg.SessionID,
		runID:     cfg.RunID,
	})
	defer p.Close()

	// Wait for READY.
	buf := make([]byte, 1024)
	var out strings.Builder
	for !strings.Contains(out.String(), "READY") {
		n, err := p.Read(buf)
		if err != nil {
			t.Fatalf("Read READY: %v", err)
		}
		out.Write(buf[:n])
	}

	// Simulate an out-of-band controller socket drop before Read notices it.
	if err := client.Detach(); err != nil {
		t.Fatalf("Detach: %v", err)
	}

	// Write must transparently reconnect and deliver the payload on the first try.
	msg := "reconnected-input\n"
	n, err := p.Write([]byte(msg))
	if err != nil || n != len(msg) {
		t.Fatalf("Write after drop = (%d, %v), want (%d, nil)", n, err, len(msg))
	}
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(out.String(), "reconnected-input") {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for echoed input, got %q", out.String())
		}
		n, err := p.Read(buf)
		if err != nil {
			t.Fatalf("Read after reconnect: %v", err)
		}
		out.Write(buf[:n])
	}
}
