//go:build unix

package shim

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/wire/shimwire"
	"golang.org/x/sys/unix"
)

var testCoreBin string

func TestMain(m *testing.M) {
	tmp, err := os.MkdirTemp("", "mako-shim-test-*")
	if err != nil {
		panic(err)
	}
	bin := filepath.Join(tmp, "mako-core")
	cmd := exec.Command("go", "build", "-o", bin, "github.com/ironpark/mako/cmd/mako-core")
	if out, err := cmd.CombinedOutput(); err != nil {
		_ = os.RemoveAll(tmp)
		panic(string(out) + ": " + err.Error())
	}
	testCoreBin = bin
	code := m.Run()
	_ = os.RemoveAll(tmp)
	os.Exit(code)
}

func TestPrepareBinary(t *testing.T) {
	t.Setenv("MAKO_CORE_BIN", testCoreBin)
	runDir := t.TempDir()

	p1, h1, err := PrepareBinary(runDir)
	if err != nil {
		t.Fatalf("PrepareBinary 1: %v", err)
	}
	if len(h1) != 12 {
		t.Fatalf("buildHash len = %d (%q), want 12", len(h1), h1)
	}
	if !strings.HasSuffix(p1, filepath.Join("shims", "bin", "mako-core-"+h1)) {
		t.Fatalf("unexpected binPath %q", p1)
	}
	p2, h2, err := PrepareBinary(runDir)
	if err != nil {
		t.Fatalf("PrepareBinary 2: %v", err)
	}
	if p1 != p2 || h1 != h2 {
		t.Fatalf("PrepareBinary not idempotent: (%q,%q) vs (%q,%q)", p1, h1, p2, h2)
	}
}

func TestPTYDetachReattachAndControlGen(t *testing.T) {
	t.Setenv("MAKO_CORE_BIN", testCoreBin)
	runDir := t.TempDir()
	binPath, buildHash, err := PrepareBinary(runDir)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cfg := shimwire.BootConfig{
		SessionID: "sess-pty-1",
		RunID:     "0000000000000011",
		Role:      "pty",
		Mode:      shimwire.ModePTY,
		BuildHash: buildHash,
		Argv:      []string{"/bin/sh", "-c", "stty -echo 2>/dev/null || true; printf 'READY\\n'; cat"},
		Dir:       runDir,
		Scope:     "scope-pty-1",
		Cols:      80,
		Rows:      24,
	}
	c1, meta, err := Spawn(ctx, binPath, runDir, cfg)
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	defer shimwire.CloseAllInDir(context.Background(), runDir, 500*time.Millisecond)

	if meta.AgentPID <= 0 || meta.ShimPID <= 0 || meta.AgentPID == meta.ShimPID {
		t.Fatalf("unexpected PIDs in meta: %+v", meta)
	}
	if c1.Hello().ControlGen != 1 {
		t.Fatalf("initial ControlGen = %d, want 1", c1.Hello().ControlGen)
	}

	if err := c1.Attach(0, false); err != nil {
		t.Fatalf("Attach 1: %v", err)
	}
	out1 := waitOutputContaining(t, c1.Events(), "READY")
	if !strings.Contains(out1, "READY") {
		t.Fatalf("output %q missing READY", out1)
	}

	// Upload a checkpoint, then verify Resize invalidates it.
	if err := c1.SendCheckpoint(shimwire.CheckpointHeader{
		Seq: 1, Cols: 80, Rows: 24, Title: "sh",
	}, []byte("CP_OLD")); err != nil {
		t.Fatalf("SendCheckpoint 1: %v", err)
	}
	if err := c1.Resize(100, 30, 8, 16); err != nil {
		t.Fatalf("Resize: %v", err)
	}
	// Give host a moment to process Resize before re-attaching.
	time.Sleep(50 * time.Millisecond)

	if err := c1.Detach(); err != nil {
		t.Fatalf("Detach: %v", err)
	}
	// Child must still be alive after Detach!
	if err := unix.Kill(meta.AgentPID, 0); err != nil {
		t.Fatalf("child pid %d died on Detach: %v", meta.AgentPID, err)
	}

	metaPath, _ := shimwire.MetadataPath(runDir, cfg.SessionID, cfg.RunID)
	c2, _, err := Dial(ctx, metaPath)
	if err != nil {
		t.Fatalf("Dial after Detach: %v", err)
	}
	if c2.Hello().ControlGen != 2 {
		t.Fatalf("reattach ControlGen = %d, want 2", c2.Hello().ControlGen)
	}
	if c2.Hello().HasCheckpoint {
		t.Fatalf("expected Resize to invalidate previous checkpoint")
	}
	if c2.Hello().Cols != 100 || c2.Hello().Rows != 30 {
		t.Fatalf("hello size = %dx%d, want 100x30", c2.Hello().Cols, c2.Hello().Rows)
	}

	// Store fresh checkpoint at new size, then verify a 3rd controller kicks c2.
	if err := c2.SendCheckpoint(shimwire.CheckpointHeader{
		Seq: c2.Hello().HeadSeq, Cols: 100, Rows: 30, Title: "sh2",
	}, []byte("CP_NEW")); err != nil {
		t.Fatalf("SendCheckpoint 2: %v", err)
	}
	time.Sleep(50 * time.Millisecond)

	c3, _, err := Dial(ctx, metaPath)
	if err != nil {
		t.Fatalf("Dial c3: %v", err)
	}
	if c3.Hello().ControlGen != 3 || !c3.Hello().HasCheckpoint {
		t.Fatalf("c3 hello unexpected: %+v", c3.Hello())
	}
	select {
	case <-c2.Done():
	case <-time.After(2 * time.Second):
		t.Fatal("c2 was not kicked by c3 AUTH")
	}

	if err := c3.Attach(c3.Hello().CheckpointSeq, true); err != nil {
		t.Fatalf("c3 Attach: %v", err)
	}
	var gotCP, gotReplayDone bool
	deadline := time.After(3 * time.Second)
	for !gotReplayDone {
		select {
		case ev, ok := <-c3.Events():
			if !ok {
				t.Fatal("c3 events closed unexpectedly")
			}
			if ev.Type == shimwire.FrameCheckpointData {
				if string(ev.Data) != "CP_NEW" {
					t.Fatalf("checkpoint data = %q, want CP_NEW", ev.Data)
				}
				gotCP = true
			}
			if ev.Type == shimwire.FrameReplayDone {
				gotReplayDone = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for checkpoint + replay_done")
		}
	}
	if !gotCP {
		t.Fatal("missing FrameCheckpointData on reattach")
	}

	if _, err := c3.Write([]byte("PING_AFTER_REATTACH\n")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if got := waitOutputContaining(t, c3.Events(), "PING_AFTER_REATTACH"); !strings.Contains(got, "PING_AFTER_REATTACH") {
		t.Fatalf("live output %q missing PING_AFTER_REATTACH", got)
	}

	if err := c3.Close(500 * time.Millisecond); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(metaPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("metaPath still exists after Close: %v", err)
	}
}

func TestExecModeStderrRingAndUpdateMeta(t *testing.T) {
	t.Setenv("MAKO_CORE_BIN", testCoreBin)
	runDir := t.TempDir()
	binPath, buildHash, err := PrepareBinary(runDir)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cfg := shimwire.BootConfig{
		SessionID: "sess-exec-1",
		RunID:     "0000000000000022",
		Role:      "codex-server",
		Mode:      shimwire.ModeExec,
		BuildHash: buildHash,
		Argv:      []string{"/bin/sh", "-c", "printf 'EXEC_STDERR_LINE\\n' >&2; sleep 10"},
		Dir:       runDir,
		Env:       []string{"PATH=" + os.Getenv("PATH"), "SECRET_VAL=do_not_write_to_disk"},
		Scope:     "scope-exec-1",
	}
	c1, _, err := Spawn(ctx, binPath, runDir, cfg)
	if err != nil {
		t.Fatalf("Spawn exec: %v", err)
	}
	defer shimwire.CloseAllInDir(context.Background(), runDir, 500*time.Millisecond)

	if err := c1.Attach(0, false); err != nil {
		t.Fatal(err)
	}
	if got := waitOutputContaining(t, c1.Events(), "EXEC_STDERR_LINE"); !strings.Contains(got, "EXEC_STDERR_LINE") {
		t.Fatalf("stderr output %q missing EXEC_STDERR_LINE", got)
	}

	if err := c1.UpdateMeta(shimwire.UpdateMetaPayload{
		Codex: &shimwire.CodexMeta{Transport: "ws", Addr: "ws://127.0.0.1:4321"},
	}); err != nil {
		t.Fatalf("UpdateMeta: %v", err)
	}
	time.Sleep(50 * time.Millisecond)

	metaPath, _ := shimwire.MetadataPath(runDir, cfg.SessionID, cfg.RunID)
	rawMeta, err := os.ReadFile(metaPath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(rawMeta, []byte("SECRET_VAL")) || bytes.Contains(rawMeta, []byte("do_not_write_to_disk")) {
		t.Fatalf("sensitive Env leaked into metadata: %s", rawMeta)
	}
	var updated shimwire.Metadata
	if err := json.Unmarshal(rawMeta, &updated); err != nil {
		t.Fatal(err)
	}
	if updated.Codex == nil || updated.Codex.Addr != "ws://127.0.0.1:4321" {
		t.Fatalf("Codex metadata not updated: %+v", updated.Codex)
	}

	if err := c1.Detach(); err != nil {
		t.Fatal(err)
	}

	// Reattach and confirm stderr ring replay.
	c2, _, err := Dial(ctx, metaPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := c2.Attach(0, false); err != nil {
		t.Fatal(err)
	}
	if got := waitOutputContaining(t, c2.Events(), "EXEC_STDERR_LINE"); !strings.Contains(got, "EXEC_STDERR_LINE") {
		t.Fatalf("replayed stderr %q missing EXEC_STDERR_LINE", got)
	}
	if err := c2.Close(500 * time.Millisecond); err != nil {
		t.Fatal(err)
	}
}

func TestExitedLingerAndReap(t *testing.T) {
	t.Setenv("MAKO_CORE_BIN", testCoreBin)
	runDir := t.TempDir()
	binPath, buildHash, err := PrepareBinary(runDir)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	cfg := shimwire.BootConfig{
		SessionID: "sess-linger-1",
		RunID:     "0000000000000033",
		Role:      "pty",
		Mode:      shimwire.ModePTY,
		BuildHash: buildHash,
		Argv:      []string{"/bin/sh", "-c", "sleep 0.15; printf 'BYE42\\n'; exit 42"},
		Dir:       runDir,
		Scope:     "scope-linger-1",
		Cols:      80,
		Rows:      24,
	}
	c1, _, err := Spawn(ctx, binPath, runDir, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer shimwire.CloseAllInDir(context.Background(), runDir, 500*time.Millisecond)

	// Detach before the child exits so the shim enters EXITED linger mode.
	if err := c1.Detach(); err != nil {
		t.Fatal(err)
	}

	metaPath, _ := shimwire.MetadataPath(runDir, cfg.SessionID, cfg.RunID)
	var meta shimwire.Metadata
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(metaPath)
		if err == nil && json.Unmarshal(raw, &meta) == nil && meta.Exited {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !meta.Exited || meta.ExitCode != 42 {
		t.Fatalf("expected persisted Exited=true ExitCode=42, got %+v", meta)
	}

	c2, _, err := Dial(ctx, metaPath)
	if err != nil {
		t.Fatalf("Dial lingered shim: %v", err)
	}
	if !c2.Hello().Exited || c2.Hello().ExitCode != 42 {
		t.Fatalf("Hello on lingered shim = %+v, want Exited=true ExitCode=42", c2.Hello())
	}
	if err := c2.Attach(0, false); err != nil {
		t.Fatal(err)
	}

	var gotOut strings.Builder
	var gotExited bool
	waitEnd := time.After(3 * time.Second)
	for !gotExited {
		select {
		case ev, ok := <-c2.Events():
			if !ok {
				t.Fatal("events closed before FrameExited")
			}
			if ev.Type == shimwire.FrameOutput {
				gotOut.Write(ev.Data)
			}
			if ev.Type == shimwire.FrameExited {
				if ev.Exited == nil || ev.Exited.ExitCode != 42 {
					t.Fatalf("FrameExited = %+v", ev.Exited)
				}
				gotExited = true
			}
		case <-waitEnd:
			t.Fatal("timed out waiting for replayed output and FrameExited")
		}
	}
	if !strings.Contains(gotOut.String(), "BYE42") {
		t.Fatalf("lingered output %q missing BYE42", gotOut.String())
	}

	if err := c2.Reap(); err != nil {
		t.Fatalf("Reap: %v", err)
	}
	if _, err := os.Stat(metaPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("metaPath still exists after Reap: %v", err)
	}
}

func TestCloseSweepSyncDescendants(t *testing.T) {
	t.Setenv("MAKO_CORE_BIN", testCoreBin)
	runDir := t.TempDir()
	binPath, buildHash, err := PrepareBinary(runDir)
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Spawn a background descendant ignoring SIGHUP so only procscope.SweepSync terminates it.
	cfg := shimwire.BootConfig{
		SessionID: "sess-sweep-1",
		RunID:     "0000000000000044",
		Role:      "pty",
		Mode:      shimwire.ModePTY,
		BuildHash: buildHash,
		Argv: []string{
			"/bin/sh", "-c",
			"trap '' HUP; sleep 30 </dev/null >/dev/null 2>&1 & echo GPID=$!; wait",
		},
		Dir:   runDir,
		Scope: "scope-sweep-test-44",
		Cols:  80,
		Rows:  24,
	}
	c, _, err := Spawn(ctx, binPath, runDir, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer shimwire.CloseAllInDir(context.Background(), runDir, 500*time.Millisecond)

	if err := c.Attach(0, false); err != nil {
		t.Fatal(err)
	}
	out := waitOutputContaining(t, c.Events(), "GPID=")
	idx := strings.Index(out, "GPID=")
	rest := out[idx+len("GPID="):]
	end := strings.IndexAny(rest, "\r\n ")
	if end >= 0 {
		rest = rest[:end]
	}
	gpid, err := strconv.Atoi(strings.TrimSpace(rest))
	if err != nil || gpid <= 0 {
		t.Fatalf("failed to parse GPID from %q: %v", out, err)
	}

	if err := unix.Kill(gpid, 0); err != nil {
		t.Fatalf("grandchild %d not alive before Close: %v", gpid, err)
	}

	if err := c.Close(900 * time.Millisecond); err != nil {
		t.Fatalf("Close: %v", err)
	}

	if err := unix.Kill(gpid, 0); !errors.Is(err, unix.ESRCH) {
		_ = unix.Kill(gpid, unix.SIGKILL)
		t.Fatalf("grandchild %d still alive after Close+SweepSync (err=%v)", gpid, err)
	}
}

func TestPTYHostWedgedInputDoesNotBlockSignalOrClose(t *testing.T) {
	runDir, err := os.MkdirTemp("", "mako-wedged-*")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(runDir)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	cfg := shimwire.BootConfig{
		SessionID: "sess-wedged-in",
		RunID:     "0000000000000099",
		Role:      "pty",
		Mode:      shimwire.ModePTY,
		Argv:      []string{"/bin/sh", "-c", "stty raw -echo; printf READY; exec sleep 60"},
		Dir:       runDir,
		Scope:     "test-scope-wedged-in",
		Cols:      80,
		Rows:      24,
	}
	c, meta, err := Spawn(ctx, testCoreBin, runDir, cfg)
	if err != nil {
		t.Fatalf("Spawn: %v", err)
	}
	defer shimwire.CloseAllInDir(context.Background(), runDir, 500*time.Millisecond)
	if err := c.Attach(0, false); err != nil {
		t.Fatalf("Attach: %v", err)
	}
	waitOutputContaining(t, c.Events(), "READY")

	writeDone := make(chan error, 1)
	go func() {
		_, werr := c.Write(make([]byte, 8<<20))
		writeDone <- werr
	}()

	time.Sleep(400 * time.Millisecond)
	start := time.Now()
	if err := c.Signal(int(unix.SIGKILL)); err != nil && !errors.Is(err, net.ErrClosed) {
		t.Fatalf("Signal while input wedged: %v", err)
	}
	if err := c.Close(500 * time.Millisecond); err != nil {
		t.Fatalf("Close while input wedged: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 4*time.Second {
		t.Fatalf("Signal+Close blocked too long on wedged input: %v", elapsed)
	}
	select {
	case <-writeDone:
	case <-time.After(3 * time.Second):
		t.Fatal("Write goroutine did not unblock after Close")
	}
	if err := unix.Kill(meta.AgentPID, 0); !errors.Is(err, unix.ESRCH) {
		_ = unix.Kill(meta.AgentPID, unix.SIGKILL)
		t.Fatalf("child pid %d still alive after Close (err=%v)", meta.AgentPID, err)
	}
}

func waitOutputContaining(t *testing.T, ch <-chan Event, needle string) string {
	t.Helper()
	var buf strings.Builder
	deadline := time.After(5 * time.Second)
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				t.Fatalf("event channel closed while waiting for %q (got %q)", needle, buf.String())
			}
			if ev.Err != nil {
				t.Fatalf("event error while waiting for %q: %v", needle, ev.Err)
			}
			if ev.Type == shimwire.FrameOutput {
				buf.Write(ev.Data)
				if strings.Contains(buf.String(), needle) {
					return buf.String()
				}
			}
		case <-deadline:
			t.Fatalf("timed out waiting for %q (got %q)", needle, buf.String())
		}
	}
}
