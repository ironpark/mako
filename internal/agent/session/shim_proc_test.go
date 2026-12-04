//go:build unix

package session

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/procscope"
	"github.com/ironpark/mako/internal/agent/shim"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/shimwire"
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
		dir, err := os.MkdirTemp("", "mako-session-shim-*")
		if err != nil {
			testCoreErr = err
			return
		}
		testCoreDir = dir
		bin := filepath.Join(dir, "mako-core")
		if runtime.GOOS == "windows" {
			bin += ".exe"
		}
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

func newTestShimSpawner(t *testing.T, onMeta func(shimwire.Metadata)) (Spawner, string) {
	t.Helper()
	bin := ensureTestCoreBinary(t)
	runDir := t.TempDir()
	t.Cleanup(func() {
		_, _ = shimwire.CloseAllInDir(context.Background(), runDir, 500*time.Millisecond)
	})
	return NewShimSpawner(bin, runDir, "pty", onMeta), runDir
}

func TestShimSpawnerStartDetachReattachAndClose(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix shell PTY test")
	}

	var (
		metaMu sync.Mutex
		meta   shimwire.Metadata
	)
	sp, runDir := newTestShimSpawner(t, func(m shimwire.Metadata) {
		metaMu.Lock()
		meta = m
		metaMu.Unlock()
	})

	// Spawn a shell that starts a background descendant in MAKO_SCOPE, sets a
	// title, emits BEFORE_DETACH + a DA1 query, then echoes stdin lines.
	s, err := Start(Spec{
		ID:      "shim-e2e-1",
		Command: []string{"/bin/sh", "-c", `nohup sleep 60 >/dev/null 2>&1 & printf '\033]2;shim-title\007\033[cBEFORE_DETACH\n'; cat`},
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

	if gotMeta.AgentPID <= 0 || gotMeta.ShimPID <= 0 || gotMeta.AgentPID == gotMeta.ShimPID {
		t.Fatalf("unexpected meta PIDs: %+v", gotMeta)
	}
	if got := s.PID(); got != gotMeta.AgentPID {
		t.Fatalf("s.PID() = %d, want agent_pid %d (shim_pid=%d)", got, gotMeta.AgentPID, gotMeta.ShimPID)
	}

	waitFor(t, func() bool {
		snap, err := s.Snapshot(false)
		return err == nil && strings.Contains(snap.GetText(), "BEFORE_DETACH")
	})
	if got := s.Info().GetTitle(); got != "shim-title" {
		t.Fatalf("title before detach = %q, want shim-title", got)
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

	metaPath, err := shimwire.MetadataPath(runDir, gotMeta.SessionID, gotMeta.RunID)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c2, _, err := shim.Dial(ctx, metaPath)
	if err != nil {
		t.Fatalf("Dial after Detach: %v", err)
	}

	s2, err := AttachShimClient(Spec{ID: "shim-e2e-1", Cols: 80, Rows: 24}, c2)
	if err != nil {
		t.Fatalf("AttachShimClient: %v", err)
	}
	defer s2.Close()

	if got := s2.PID(); got != gotMeta.AgentPID {
		t.Fatalf("reattached s2.PID() = %d, want %d", got, gotMeta.AgentPID)
	}
	if got := s2.Info().GetTitle(); got != "shim-title" {
		t.Fatalf("reattached title = %q, want shim-title", got)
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
		t.Fatalf("descendants survived shimProc.Close(): %v", pids)
	}
}

func TestAttachShimClientLingeredExited(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix shell PTY test")
	}

	var (
		metaMu sync.Mutex
		meta   shimwire.Metadata
	)
	sp, runDir := newTestShimSpawner(t, func(m shimwire.Metadata) {
		metaMu.Lock()
		meta = m
		metaMu.Unlock()
	})

	gate := filepath.Join(t.TempDir(), "exit-now")
	s, err := Start(Spec{
		ID:      "shim-linger",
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

	// Trigger exit while detached so shim lingers with Exited=true, ExitCode=42.
	if err := os.WriteFile(gate, []byte("go"), 0o600); err != nil {
		t.Fatal(err)
	}

	metaMu.Lock()
	gotMeta := meta
	metaMu.Unlock()
	metaPath, err := shimwire.MetadataPath(runDir, gotMeta.SessionID, gotMeta.RunID)
	if err != nil {
		t.Fatal(err)
	}

	waitFor(t, func() bool {
		raw, err := os.ReadFile(metaPath)
		if err != nil {
			return false
		}
		var m shimwire.Metadata
		return json.Unmarshal(raw, &m) == nil && m.Exited && m.ExitCode == 42
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c2, _, err := shim.Dial(ctx, metaPath)
	if err != nil {
		t.Fatalf("Dial lingered shim: %v", err)
	}
	if !c2.Hello().Exited || c2.Hello().ExitCode != 42 {
		t.Fatalf("unexpected hello for lingered shim: %+v", c2.Hello())
	}

	s2, err := AttachShimClient(Spec{ID: "shim-linger", Cols: 80, Rows: 24}, c2)
	if err != nil {
		t.Fatalf("AttachShimClient lingered: %v", err)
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

func TestShimRestartReplacesChildProcess(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix shell PTY test")
	}

	sp, _ := newTestShimSpawner(t, nil)
	s, err := Start(Spec{
		ID:      "shim-restart",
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

func TestShimIdleAndReadBuffering(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix shell PTY test")
	}

	bin := ensureTestCoreBinary(t)
	runDir := t.TempDir()
	t.Cleanup(func() {
		_, _ = shimwire.CloseAllInDir(context.Background(), runDir, 500*time.Millisecond)
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cfg := shimwire.BootConfig{
		SessionID: "shim-buf-1",
		RunID:     "00000000000000aa",
		Role:      "pty",
		Mode:      shimwire.ModePTY,
		BuildHash: inferBuildHash(bin),
		Argv:      []string{"/bin/sh", "-c", "printf 'HELLO_WORLD'; sleep 30"},
		Dir:       runDir,
		Scope:     "scope-buf-1",
		Cols:      80,
		Rows:      24,
	}
	client, _, err := shim.Spawn(ctx, bin, runDir, cfg)
	if err != nil {
		t.Fatalf("shim.Spawn: %v", err)
	}
	if err := client.Attach(0, false); err != nil {
		t.Fatalf("client.Attach: %v", err)
	}
	p := newShimProc(client)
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
