//go:build unix

package appserver

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The tests below re-execute this test binary as a stand-in for
// `codex app-server --stdio`, so they exercise spawnStdio's real process,
// pipes and reaping. MAKO_APPSERVER_HELPER selects the stand-in's behaviour.
const helperEnv = "MAKO_APPSERVER_HELPER"

func helperArgv() []string {
	return []string{os.Args[0], "-test.run=^TestStdioHelperProcess$"}
}

// TestStdioHelperProcess is the stand-in itself; run normally it does nothing.
func TestStdioHelperProcess(t *testing.T) {
	mode := os.Getenv(helperEnv)
	if mode == "" {
		return
	}
	defer os.Exit(0) // never let the test framework write to stdout
	writePID := func(path string, pid int) {
		if path != "" {
			_ = os.WriteFile(path, []byte(strconv.Itoa(pid)), 0o600)
		}
	}
	switch mode {
	case "sleep":
		time.Sleep(30 * time.Second)
		return
	case "stall":
		// Read requests, record their methods, never answer.
		writePID(os.Getenv("MAKO_HELPER_PIDFILE"), os.Getpid())
		sc := bufio.NewScanner(os.Stdin)
		for sc.Scan() {
			var req peerRequest
			if json.Unmarshal(sc.Bytes(), &req) == nil {
				if f, err := os.OpenFile(os.Getenv("MAKO_HELPER_READFILE"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
					_, _ = f.WriteString(req.Method + "\n")
					_ = f.Close()
				}
			}
		}
		return
	}

	// "serve": optionally leave a background process holding our stderr, as
	// a long-lived helper spawned by the real server would.
	writePID(os.Getenv("MAKO_HELPER_PIDFILE"), os.Getpid())
	if pidFile := os.Getenv("MAKO_HELPER_GRANDCHILD_PIDFILE"); pidFile != "" {
		gc := exec.Command(os.Args[0], helperArgv()[1:]...)
		gc.Env = append(os.Environ(), helperEnv+"=sleep")
		gc.Stderr = os.Stderr
		if err := gc.Start(); err != nil {
			os.Exit(3)
		}
		writePID(pidFile, gc.Process.Pid)
	}
	enc := json.NewEncoder(os.Stdout)
	sc := bufio.NewScanner(os.Stdin)
	for sc.Scan() {
		var req peerRequest
		if json.Unmarshal(sc.Bytes(), &req) != nil || len(req.ID) == 0 {
			continue
		}
		// A notification ahead of every answer, which the one-shot client drops.
		_ = enc.Encode(map[string]any{"method": "account/updated", "params": map[string]any{}})
		switch req.Method {
		case "initialize":
			_ = enc.Encode(map[string]any{"id": req.ID, "result": map[string]any{"userAgent": os.Getenv("MAKO_HELPER_ECHO")}})
		case "model/list":
			_ = enc.Encode(map[string]any{"id": req.ID, "result": map[string]any{"data": []map[string]any{{"id": "gpt-x", "displayName": "GPT X"}}}})
		default:
			_ = enc.Encode(map[string]any{"id": req.ID, "error": map[string]any{"code": -32601, "message": "method not found"}})
		}
	}
}

func readPID(t *testing.T, path string) int {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; {
		if b, err := os.ReadFile(path); err == nil && len(b) > 0 {
			pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
			if err != nil {
				t.Fatal(err)
			}
			return pid
		}
		if time.Now().After(deadline) {
			t.Fatalf("no pid in %s", path)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func awaitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s did not happen", what)
	}
}

func TestSpawnStdioServesAndCloseReapsDespiteStderrHolders(t *testing.T) {
	dir := t.TempDir()
	pidFile, gcPIDFile := filepath.Join(dir, "pid"), filepath.Join(dir, "gc.pid")
	c, err := spawnStdio(t.Context(), helperArgv(), map[string]string{
		helperEnv:                        "serve",
		"MAKO_HELPER_ECHO":               "from-env-override",
		"MAKO_HELPER_PIDFILE":            pidFile,
		"MAKO_HELPER_GRANDCHILD_PIDFILE": gcPIDFile,
	})
	if err != nil {
		t.Fatal(err)
	}
	// Reaps the server and closes our pipe ends even if an assertion fails
	// first; the timed Close below is the real check (Close is idempotent).
	t.Cleanup(func() { _ = c.Close() })
	gcPID := readPID(t, gcPIDFile)
	t.Cleanup(func() { _ = syscall.Kill(gcPID, syscall.SIGKILL) })

	init, err := c.Initialize(t.Context(), "mako", "1", false)
	if err != nil || init.UserAgent != "from-env-override" {
		t.Fatalf("Initialize = %+v, %v; want the env override echoed", init, err)
	}
	models, err := c.visibleModels(t.Context())
	if err != nil || len(models) != 1 || models[0].ID != "gpt-x" {
		t.Fatalf("models = %+v, %v", models, err)
	}
	if n := len(c.notifs); n != 0 {
		t.Fatalf("one-shot client retained %d notifications", n)
	}

	// The grandchild holds the server's stderr for 30s; Close must not wait
	// for it.
	pid := readPID(t, pidFile)
	start := time.Now()
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("Close took %v while a descendant held stderr", took)
	}
	awaitClosed(t, c.Done(), "read loop end")
	// Reaped: not even a zombie is left to signal.
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("server process %d not reaped: kill(0) = %v", pid, err)
	}
}

func TestSpawnStdioContextEndKillsStalledServer(t *testing.T) {
	dir := t.TempDir()
	pidFile, readFile := filepath.Join(dir, "pid"), filepath.Join(dir, "read")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	c, err := spawnStdio(ctx, helperArgv(), map[string]string{
		helperEnv:              "stall",
		"MAKO_HELPER_PIDFILE":  pidFile,
		"MAKO_HELPER_READFILE": readFile,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	pid := readPID(t, pidFile)

	call := make(chan error, 1)
	go func() { call <- c.Call(ctx, "model/list", nil, nil) }()
	for deadline := time.Now().Add(5 * time.Second); ; {
		if b, _ := os.ReadFile(readFile); strings.Contains(string(b), "model/list") {
			break // the request is on the server's side: delivery is uncertain from here
		}
		if time.Now().After(deadline) {
			t.Fatal("server never read the request")
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	select {
	case err := <-call:
		// Killing the server races the cancel to the waiting call: it may
		// see the cancel or the stream's EOF first. Either way the request
		// was sent, so the outcome must be uncertain.
		if !errors.Is(err, ErrResponseUncertain) || !(errors.Is(err, context.Canceled) || errors.Is(err, io.EOF)) {
			t.Fatalf("call err = %v, want uncertain with Canceled or EOF", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("call ignored the cancel")
	}

	// The process dies with ctx, ending the stream without any Close; it
	// stays a zombie until Close reaps it.
	awaitClosed(t, c.Done(), "read loop end after ctx cancel")
	for deadline := time.Now().Add(5 * time.Second); processState(pid) != "Z"; {
		if time.Now().After(deadline) {
			t.Fatalf("server %d still running after ctx cancel (state %q)", pid, processState(pid))
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := c.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := syscall.Kill(pid, 0); !errors.Is(err, syscall.ESRCH) {
		t.Fatalf("server process %d not reaped: kill(0) = %v", pid, err)
	}
}

// processState returns the first letter of pid's ps state ("Z" for a
// zombie), or "" when there is no such process.
func processState(pid int) string {
	out, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	stat := strings.TrimSpace(string(out))
	if err != nil || stat == "" {
		return ""
	}
	return stat[:1]
}

func TestSpawnStdioFailuresLeakNothing(t *testing.T) {
	if _, err := spawnStdio(t.Context(), nil, nil); err == nil {
		t.Fatal("empty argv started")
	}
	dir := t.TempDir()
	// Passes preflight but fails exec, after the pipes exist.
	notExec := filepath.Join(dir, "not-an-executable")
	if err := os.WriteFile(notExec, []byte("\x00\x01garbage"), 0o755); err != nil {
		t.Fatal(err)
	}
	before := openFDs(t)
	for range 20 {
		for _, prog := range []string{filepath.Join(dir, "missing"), notExec} {
			if _, err := spawnStdio(t.Context(), []string{prog}, nil); err == nil {
				t.Fatalf("%s started", prog)
			}
		}
	}
	if after := openFDs(t); after > before {
		t.Fatalf("open fds grew from %d to %d over failed spawns", before, after)
	}
}

// openFDs counts this process's open descriptors.
func openFDs(t *testing.T) int {
	t.Helper()
	n := 0
	for fd := range 4096 {
		var st syscall.Stat_t
		if syscall.Fstat(fd, &st) == nil {
			n++
		}
	}
	return n
}
