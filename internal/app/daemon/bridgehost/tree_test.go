package bridgehost

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"
)

const treeHelperEnv = "MAKO_BRIDGEHOST_TREE_HELPER"

// TestTreeHelperProcess is not a test: re-executed with treeHelperEnv set, it
// plays a command that spawns a grandchild ("parent") or the grandchild
// itself ("child").
func TestTreeHelperProcess(t *testing.T) {
	switch os.Getenv(treeHelperEnv) {
	case "parent":
		child := exec.Command(os.Args[0], "-test.run=^TestTreeHelperProcess$")
		child.Env = append(os.Environ(), treeHelperEnv+"=child")
		if err := child.Start(); err != nil {
			os.Exit(2)
		}
		fmt.Println(child.Process.Pid)
		if os.Getenv(treeHelperEnv+"_ORPHAN") != "" {
			os.Exit(0)
		}
		time.Sleep(time.Minute)
		os.Exit(0)
	case "child":
		time.Sleep(time.Minute)
		os.Exit(0)
	}
}

// startHelperTree starts a parent that spawns a grandchild and returns the
// tree, the parent's command and the grandchild's PID.
func startHelperTree(t *testing.T, orphan bool) (*Tree, *exec.Cmd, int) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestTreeHelperProcess$")
	cmd.Env = append(os.Environ(), treeHelperEnv+"=parent")
	if orphan {
		cmd.Env = append(cmd.Env, treeHelperEnv+"_ORPHAN=1")
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	tree, err := StartTree(cmd)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tree.Close)
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil {
		tree.Kill(nil, 0)
		_ = cmd.Wait()
		t.Fatalf("read grandchild pid: %v", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil {
		t.Fatalf("grandchild pid %q: %v", line, err)
	}
	t.Cleanup(func() {
		if p, err := os.FindProcess(pid); err == nil {
			_ = p.Kill()
		}
	})
	if tree.PID() != cmd.Process.Pid {
		t.Fatalf("PID() = %d, want %d", tree.PID(), cmd.Process.Pid)
	}
	return tree, cmd, pid
}

func waitGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for processAlive(pid) {
		if time.Now().After(deadline) {
			t.Fatalf("grandchild %d outlived its tree", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestTreeKillReachesGrandchildren(t *testing.T) {
	tree, cmd, grandchild := startHelperTree(t, false)
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()

	tree.Kill(exited, 200*time.Millisecond)
	select {
	case <-exited:
	case <-time.After(10 * time.Second):
		t.Fatal("parent survived Kill")
	}
	waitGone(t, grandchild)
}

func TestNilTreeIsInert(t *testing.T) {
	var tree *Tree
	tree.WaitLeaderExit()
	if err := tree.Reap(nil); err != nil {
		t.Fatalf("nil Reap(nil) = %v", err)
	}
	tree.Kill(nil, 0)
	tree.Close()
	if tree.PID() != 0 || tree.PIDSignalsSent() != 0 {
		t.Fatalf("nil PID()=%d PIDSignalsSent()=%d", tree.PID(), tree.PIDSignalsSent())
	}
}

func TestTreePreReapSweepAndZeroPostReapSignals(t *testing.T) {
	tree, cmd, grandchild := startHelperTree(t, true)

	// Wait for the early-exiting parent without reaping its PID.
	tree.WaitLeaderExit()
	// Terminate surviving process-group members while leader PID is still un-reaped.
	tree.Kill(nil, 0)
	waitGone(t, grandchild)

	if err := tree.Reap(cmd); err != nil {
		t.Fatalf("Reap: %v", err)
	}
	signalsAtReap := tree.PIDSignalsSent()

	// Once Reap has completed, further Kill calls (even with exited == nil)
	// must NEVER issue PID/PGID signals that could hit a reused PID.
	exited := make(chan struct{})
	close(exited)
	tree.Kill(exited, 50*time.Millisecond)
	tree.Kill(nil, 0)
	tree.Close()

	if got := tree.PIDSignalsSent(); got != signalsAtReap {
		t.Fatalf("post-reap PIDSignalsSent = %d, want %d (no signals after Reap)", got, signalsAtReap)
	}
}

// lineWriter gives the first line written to it.
type lineWriter struct {
	buf  strings.Builder
	line chan string
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.buf.Write(p)
	if line, _, ok := strings.Cut(w.buf.String(), "\n"); ok && w.line != nil {
		w.line <- line
		w.line = nil
	}
	return len(p), nil
}

func TestRunTreeStoppedEndsGrandchildren(t *testing.T) {
	cmd := exec.Command(os.Args[0], "-test.run=^TestTreeHelperProcess$")
	cmd.Env = append(os.Environ(), treeHelperEnv+"=parent")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	line := make(chan string, 1)
	done := make(chan error, 1)
	go func() { done <- RunTree(ctx, cmd, &lineWriter{line: line}, io.Discard) }()
	var grandchild int
	select {
	case l := <-line:
		var err error
		if grandchild, err = strconv.Atoi(strings.TrimSpace(l)); err != nil {
			t.Fatalf("grandchild pid %q: %v", l, err)
		}
	case err := <-done:
		t.Fatalf("RunTree = %v before it was stopped", err)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("RunTree = %v, want the cancellation", err)
	}
	waitGone(t, grandchild)
}
