//go:build !windows

package zedhost

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	wasmtime "github.com/ironpark/wasmtime-pure-go"

	"github.com/ironpark/mako/internal/dev/zed"
)

func testProcessStatus(pid int) (alive bool, esrch bool) {
	err := syscall.Kill(pid, 0)
	if err == nil || errors.Is(err, syscall.EPERM) {
		return true, false
	}
	return false, errors.Is(err, syscall.ESRCH)
}

func killTestPID(pid int) {
	if pid > 0 {
		_ = syscall.Kill(pid, syscall.SIGCONT)
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
}

func TestConfigureProcessGroup(t *testing.T) {
	t.Run("outside worker mode sets Setpgid true", func(t *testing.T) {
		t.Setenv(WorkerEnv, "")
		if inWorkerProcess() {
			t.Fatal("inWorkerProcess() = true outside worker mode, want false")
		}
		cmd := exec.CommandContext(context.Background(), "/bin/sh", "-c", "true")
		configureProcessGroup(cmd)
		if cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setpgid {
			t.Fatalf("Setpgid = false, want true outside worker mode (SysProcAttr=%+v)", cmd.SysProcAttr)
		}
		if cmd.Cancel == nil {
			t.Fatal("cmd.Cancel = nil, want non-nil")
		}
		if cmd.WaitDelay <= 0 {
			t.Fatalf("cmd.WaitDelay = %v, want > 0", cmd.WaitDelay)
		}
	})

	t.Run("inside worker mode via env leaves Setpgid false", func(t *testing.T) {
		t.Setenv(WorkerEnv, "1")
		if !inWorkerProcess() {
			t.Fatal("inWorkerProcess() = false with WorkerEnv=1, want true")
		}
		cmd := exec.CommandContext(context.Background(), "/bin/sh", "-c", "true")
		configureProcessGroup(cmd)
		if cmd.SysProcAttr != nil && cmd.SysProcAttr.Setpgid {
			t.Fatalf("Setpgid = true, want false inside worker mode")
		}
		if cmd.Cancel == nil {
			t.Fatal("cmd.Cancel = nil, want non-nil")
		}
		if cmd.WaitDelay <= 0 {
			t.Fatalf("cmd.WaitDelay = %v, want > 0", cmd.WaitDelay)
		}

		// Pre-existing SysProcAttr with Setpgid: true must also be cleared.
		cmd2 := exec.CommandContext(context.Background(), "/bin/sh", "-c", "true")
		cmd2.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		configureProcessGroup(cmd2)
		if cmd2.SysProcAttr.Setpgid {
			t.Fatal("pre-existing Setpgid = true was not cleared inside worker mode")
		}
	})

	t.Run("inside worker mode via runningInWorker after WorkerEnv unset", func(t *testing.T) {
		t.Setenv(WorkerEnv, "")
		runningInWorker.Store(true)
		t.Cleanup(func() { runningInWorker.Store(false) })

		if !inWorkerProcess() {
			t.Fatal("inWorkerProcess() = false with runningInWorker=true, want true")
		}
		cmd := exec.CommandContext(context.Background(), "/bin/sh", "-c", "true")
		configureProcessGroup(cmd)
		if cmd.SysProcAttr != nil && cmd.SysProcAttr.Setpgid {
			t.Fatal("Setpgid = true, want false when runningInWorker is set")
		}
	})
}

func TestKillProcessGroup(t *testing.T) {
	t.Run("nil process returns nil", func(t *testing.T) {
		cmd := exec.Command("/bin/sh", "-c", "true")
		if err := killProcessGroup(cmd); err != nil {
			t.Fatalf("killProcessGroup(unstarted) = %v, want nil", err)
		}
	})

	t.Run("kills non-Setpgid child process directly", func(t *testing.T) {
		t.Setenv(WorkerEnv, "1")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		cmd := exec.CommandContext(ctx, "/bin/sh", "-c", "exec sleep 30")
		configureProcessGroup(cmd)
		if cmd.SysProcAttr != nil && cmd.SysProcAttr.Setpgid {
			t.Fatal("expected Setpgid=false in worker mode")
		}
		if err := cmd.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}
		pid := cmd.Process.Pid
		t.Cleanup(func() { killTestPID(pid) })

		pgid, err := syscall.Getpgid(pid)
		if err != nil {
			t.Fatalf("Getpgid(%d): %v", pid, err)
		}
		if pgid == pid || pgid != syscall.Getpgrp() {
			t.Fatalf("child PGID = %d (pid=%d, caller pgrp=%d); expected child to inherit caller PGID", pgid, pid, syscall.Getpgrp())
		}

		// Direct killProcessGroup must kill cmd.Process rather than getting ESRCH from kill(-pid).
		if err := killProcessGroup(cmd); err != nil {
			t.Fatalf("killProcessGroup(non-Setpgid) = %v, want nil", err)
		}

		waitDone := make(chan error, 1)
		go func() { waitDone <- cmd.Wait() }()
		select {
		case waitErr := <-waitDone:
			if waitErr == nil {
				t.Fatal("expected killed child to exit with error")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("non-Setpgid child did not exit within 2s after killProcessGroup")
		}
		if _, esrch := testProcessStatus(pid); !esrch {
			t.Fatalf("child PID %d still exists after Wait", pid)
		}
	})

	t.Run("context cancel kills non-Setpgid child via cmd.Cancel", func(t *testing.T) {
		t.Setenv(WorkerEnv, "1")
		ctx, cancel := context.WithCancel(context.Background())

		cmd := exec.CommandContext(ctx, "/bin/sh", "-c", "exec sleep 30")
		configureProcessGroup(cmd)
		if err := cmd.Start(); err != nil {
			cancel()
			t.Fatalf("Start: %v", err)
		}
		pid := cmd.Process.Pid
		t.Cleanup(func() { killTestPID(pid) })

		waitDone := make(chan error, 1)
		go func() { waitDone <- cmd.Wait() }()

		cancel()
		select {
		case waitErr := <-waitDone:
			if waitErr == nil {
				t.Fatal("expected canceled child to exit with error")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("non-Setpgid child did not exit within 2s after context cancel")
		}
		if _, esrch := testProcessStatus(pid); !esrch {
			t.Fatalf("child PID %d survived context cancel", pid)
		}
	})

	t.Run("kills Setpgid process group including grandchild", func(t *testing.T) {
		t.Setenv(WorkerEnv, "")
		pidFile := filepath.Join(t.TempDir(), "gc.pid")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		script := "sleep 30 &\n" +
			"gp=$!\n" +
			"printf '%s\\n' \"$gp\" > \"" + pidFile + ".tmp\"\n" +
			"mv \"" + pidFile + ".tmp\" \"" + pidFile + "\"\n" +
			"wait\n"
		cmd := exec.CommandContext(ctx, "/bin/sh", "-c", script)
		configureProcessGroup(cmd)
		if cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setpgid {
			t.Fatal("expected Setpgid=true outside worker mode")
		}
		if err := cmd.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}
		childPID := cmd.Process.Pid
		t.Cleanup(func() {
			_ = syscall.Kill(-childPID, syscall.SIGKILL)
			killTestPID(childPID)
		})

		waitDone := make(chan error, 1)
		go func() { waitDone <- cmd.Wait() }()

		var grandchildPID int
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if raw, err := os.ReadFile(pidFile); err == nil {
				if p, err := strconv.Atoi(strings.TrimSpace(string(raw))); err == nil && p > 0 {
					grandchildPID = p
					break
				}
			}
			time.Sleep(15 * time.Millisecond)
		}
		if grandchildPID <= 0 {
			t.Fatal("timed out waiting for grandchild PID")
		}
		t.Cleanup(func() { killTestPID(grandchildPID) })

		pgid, err := syscall.Getpgid(grandchildPID)
		if err != nil {
			t.Fatalf("Getpgid(%d): %v", grandchildPID, err)
		}
		if pgid != childPID {
			t.Fatalf("grandchild PGID = %d, want child PID %d", pgid, childPID)
		}

		cancel()
		select {
		case <-waitDone:
		case <-time.After(2 * time.Second):
			t.Fatal("Setpgid child did not exit within 2s after cancel")
		}

		esrchDeadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(esrchDeadline) {
			if _, esrch := testProcessStatus(grandchildPID); esrch {
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		t.Fatalf("grandchild PID %d survived >2s after Setpgid cancel", grandchildPID)
	})
}

func TestRunIsolatedKillsGrandchildProcessesOnCancelWhenWorkerStopped(t *testing.T) {
	if err := wasmtime.LoadError(); err != nil {
		t.Fatalf("wasmtime unavailable: %v", err)
	}

	binDir := t.TempDir()
	pidFile := filepath.Join(t.TempDir(), "tree.pids")
	fakeNpm := filepath.Join(binDir, "npm")
	script := "#!/bin/sh\n" +
		"sleep 30 &\n" +
		"gp=$!\n" +
		"wp=$(ps -o ppid= -p $$ | tr -d ' ')\n" +
		"printf '%s %s %s\\n' \"$wp\" \"$$\" \"$gp\" > \"" + pidFile + ".tmp\"\n" +
		"mv \"" + pidFile + ".tmp\" \"" + pidFile + "\"\n" +
		"wait\n"
	if err := os.WriteFile(fakeNpm, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	const wat = `
(component
  (import "zed:extension/nodejs" (instance $nodejs
    (export "npm-package-latest-version" (func (param "package-name" string) (result (result string (error string)))))
  ))
  (import "project" (type $project (sub resource)))
  (type $command-def (record
    (field "command" string)
    (field "args" (list string))
    (field "env" (list (tuple string string)))
  ))
  (export $command "command" (type $command-def))
  (alias export $nodejs "npm-package-latest-version" (func $npm-latest))
  (core func $c-drop-project (canon resource.drop $project))
  (core module $mem-mod
    (memory (export "memory") 1)
    (func (export "cabi_realloc") (param i32 i32 i32 i32) (result i32)
      (i32.const 512))
  )
  (core instance $mem-inst (instantiate $mem-mod))
  (core func $c-npm-latest (canon lower (func $npm-latest)
    (memory (core memory $mem-inst "memory"))
    (realloc (core func $mem-inst "cabi_realloc"))))
  (core module $m
    (import "env" "memory" (memory 1))
    (import "nodejs" "npm-package-latest-version" (func $npm-latest (param i32 i32 i32)))
    (import "host" "drop-project" (func $drop-project (param i32)))
    (data (i32.const 64) "slow-pkg")
    (func (export "init-extension"))
    (func (export "context-server-command") (param i32 i32) (param $proj i32) (result i32)
      (call $drop-project (local.get $proj))
      (call $npm-latest (i32.const 64) (i32.const 8) (i32.const 128))
      (i32.const 256))
  )
  (core instance $ci-env (export "memory" (memory $mem-inst "memory")))
  (core instance $ci-nodejs (export "npm-package-latest-version" (func $c-npm-latest)))
  (core instance $ci-host (export "drop-project" (func $c-drop-project)))
  (core instance $i (instantiate $m
    (with "env" (instance $ci-env))
    (with "nodejs" (instance $ci-nodejs))
    (with "host" (instance $ci-host))
  ))
  (func (export "init-extension") (canon lift (core func $i "init-extension")))
  (func (export "context-server-command")
    (param "context-server-id" string)
    (param "project" (borrow $project))
    (result (result $command (error string)))
    (canon lift (core func $i "context-server-command")
      (memory (core memory $mem-inst "memory"))
      (realloc (core func $mem-inst "cabi_realloc"))))
)`
	wasmBin, err := wasmtime.Wat2Wasm(wat)
	if err != nil {
		t.Fatalf("Wat2Wasm: %v", err)
	}
	extDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(extDir, "extension.wasm"), wasmBin, 0o644); err != nil {
		t.Fatal(err)
	}
	ext := zed.Extension{
		Dir: extDir,
		Manifest: zed.Manifest{
			ID:             "sigstop-worker-grandchild",
			Name:           "sigstop-worker-grandchild",
			Version:        "1.0.0",
			ContextServers: map[string]struct{}{"srv": {}},
		},
	}
	ext.Lib.Version = "0.7.0"

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	errCh := make(chan error, 1)
	go func() {
		_, runErr := RunIsolatedCommand(ctx, IsolatedRequest{
			WorkDir:   t.TempDir(),
			Extension: ext,
			ServerID:  "srv",
		})
		errCh <- runErr
	}()

	var workerPID, npmPID, grandchildPID int
	waitPIDDeadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(waitPIDDeadline) {
		if raw, readErr := os.ReadFile(pidFile); readErr == nil {
			fields := strings.Fields(string(raw))
			if len(fields) == 3 {
				wp, err1 := strconv.Atoi(fields[0])
				np, err2 := strconv.Atoi(fields[1])
				gp, err3 := strconv.Atoi(fields[2])
				if err1 == nil && err2 == nil && err3 == nil && wp > 0 && np > 0 && gp > 0 {
					workerPID, npmPID, grandchildPID = wp, np, gp
					break
				}
			}
		}
		select {
		case runErr := <-errCh:
			t.Fatalf("RunIsolatedCommand exited before grandchild spawned: %v", runErr)
		default:
			time.Sleep(15 * time.Millisecond)
		}
	}
	if workerPID <= 0 || npmPID <= 0 || grandchildPID <= 0 {
		t.Fatal("timed out waiting for worker/npm/grandchild PIDs")
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-workerPID, syscall.SIGCONT)
		_ = syscall.Kill(-workerPID, syscall.SIGKILL)
		killTestPID(workerPID)
		killTestPID(npmPID)
		killTestPID(grandchildPID)
	})

	// Verify worker is the process group leader and both npm and grandchild share workerPID's PGID.
	workerPGID, err := syscall.Getpgid(workerPID)
	if err != nil {
		t.Fatalf("Getpgid(worker=%d): %v", workerPID, err)
	}
	if workerPGID != workerPID {
		t.Fatalf("worker PGID = %d, want worker PID %d", workerPGID, workerPID)
	}
	npmPGID, err := syscall.Getpgid(npmPID)
	if err != nil {
		t.Fatalf("Getpgid(npm=%d): %v", npmPID, err)
	}
	if npmPGID != workerPID {
		t.Fatalf("npm PGID = %d, want worker PID %d (child must inherit worker PGID)", npmPGID, workerPID)
	}
	grandchildPGID, err := syscall.Getpgid(grandchildPID)
	if err != nil {
		t.Fatalf("Getpgid(grandchild=%d): %v", grandchildPID, err)
	}
	if grandchildPGID != workerPID {
		t.Fatalf("grandchild PGID = %d, want worker PID %d (grandchild must inherit worker PGID)", grandchildPGID, workerPID)
	}

	// Freeze ONLY the worker process so it cannot react to stdin EOF or run activeProcessTrees.killAll().
	if err := syscall.Kill(workerPID, syscall.SIGSTOP); err != nil {
		t.Fatalf("SIGSTOP worker %d: %v", workerPID, err)
	}
	stopDeadline := time.Now().Add(2 * time.Second)
	stopped := false
	for time.Now().Before(stopDeadline) {
		out, psErr := exec.Command("ps", "-o", "state=", "-p", strconv.Itoa(workerPID)).Output()
		if psErr == nil && strings.Contains(strings.TrimSpace(string(out)), "T") {
			stopped = true
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !stopped {
		t.Fatalf("worker PID %d did not enter stopped (T) state after SIGSTOP", workerPID)
	}

	if alive, _ := testProcessStatus(grandchildPID); !alive {
		t.Fatalf("grandchild PID %d was not alive before cancel", grandchildPID)
	}

	cancelAt := time.Now()
	cancel()

	select {
	case runErr := <-errCh:
		if !errors.Is(runErr, context.Canceled) {
			t.Fatalf("RunIsolatedCommand err = %v, want context.Canceled", runErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RunIsolatedCommand did not return within 2s after cancel with SIGSTOPped worker")
	}
	if elapsed := time.Since(cancelAt); elapsed >= 2*time.Second {
		t.Fatalf("RunIsolatedCommand took too long after cancel: %v", elapsed)
	}

	esrchDeadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(esrchDeadline) {
		_, wEsrch := testProcessStatus(workerPID)
		_, nEsrch := testProcessStatus(npmPID)
		_, gEsrch := testProcessStatus(grandchildPID)
		if wEsrch && nEsrch && gEsrch {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	_, wEsrch := testProcessStatus(workerPID)
	_, nEsrch := testProcessStatus(npmPID)
	_, gEsrch := testProcessStatus(grandchildPID)
	t.Fatalf("process survived >2s after cancel of SIGSTOPped worker (esrch: worker=%v npm=%v grandchild=%v)", wEsrch, nEsrch, gEsrch)
}
