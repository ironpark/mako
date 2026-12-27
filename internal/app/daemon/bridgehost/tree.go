package bridgehost

import (
	"context"
	"errors"
	"io"
	"os/exec"
	"sync"
	"time"
)

const (
	// runStopGrace is how long a command RunTree asks to end has to do so.
	runStopGrace = 2 * time.Second
	// runOutputGrace is how long the output of a command that has exited is
	// still read, while something it left running holds it open.
	runOutputGrace = 250 * time.Millisecond
)

// RunTree runs cmd as the root of a Tree until it exits, its output going to
// stdout and stderr, both of which it is done with once it returns. cmd must
// not have been started, nor have its own Stdout or Stderr.
//
// When ctx ends first, the tree is asked to end, where the system has a way
// to, and what is left of it runStopGrace later is killed; the error is
// ctx's. A command that exits by itself is not waited on for what it left
// running: should that hold the output open past runOutputGrace, it is killed.
func RunTree(ctx context.Context, cmd *exec.Cmd, stdout, stderr io.Writer) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	outPipe, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	errPipe, err := cmd.StderrPipe()
	if err != nil {
		_ = outPipe.Close()
		return err
	}
	// What has left the tree may hold cmd's input too; Reap closes it then.
	cmd.WaitDelay = runOutputGrace
	tree, err := StartTree(cmd)
	if err != nil {
		return err
	}
	defer tree.Close()

	read := make(chan struct{})
	go func() {
		defer close(read)
		var wg sync.WaitGroup
		wg.Go(func() { _, _ = io.Copy(stdout, outPipe) })
		wg.Go(func() { _, _ = io.Copy(stderr, errPipe) })
		wg.Wait()
	}()
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		tree.WaitLeaderExit()
	}()

	var stopped error
	select {
	case <-exited:
		select {
		case <-read:
		case <-time.After(runOutputGrace):
			tree.Kill(nil, 0)
		}
	case <-ctx.Done():
		stopped = ctx.Err()
		tree.Kill(exited, runStopGrace)
		<-exited
		// cmd may have ended as asked, and what it started not.
		tree.Kill(nil, 0)
	}
	// Reap closes the pipes, which ends the reads of what no kill reached.
	err = tree.Reap(cmd)
	<-read
	if stopped != nil {
		return stopped
	}
	if errors.Is(err, exec.ErrWaitDelay) {
		return nil // cmd itself succeeded
	}
	return err
}

// StartTree starts cmd (through safeexec.Start) as the root of a Tree.
// cmd must not have been started.
func StartTree(cmd *exec.Cmd) (*Tree, error) { return startTree(cmd) }

// PID is the started command's process ID.
func (t *Tree) PID() int {
	if t == nil {
		return 0
	}
	return t.pid
}

// Kill terminates the tree. Once Reap has been called (or if exited is non-nil
// and already closed), the command has been reaped and Kill sends no PID or
// process-group signal that could reach a reused PID. On Unix, a positive grace
// sends SIGTERM first and escalates to SIGKILL only if exited is not closed
// within grace; Windows terminates via its Job Object handle when available.
func (t *Tree) Kill(exited <-chan struct{}, grace time.Duration) {
	if t == nil {
		return
	}
	t.kill(exited, grace)
}

// WaitLeaderExit blocks until the root command process has exited without
// reaping its PID from the OS process table, allowing callers to terminate any
// surviving process-group members before Reap releases the leader PID for reuse.
func (t *Tree) WaitLeaderExit() {
	if t == nil {
		return
	}
	t.waitLeaderExit()
}

// Reap marks the tree reaped (permanently disabling any further PID/PGID
// signalling on this Tree) and calls cmd.Wait() to reap the root process.
func (t *Tree) Reap(cmd *exec.Cmd) error {
	if t == nil {
		if cmd == nil {
			return nil
		}
		return cmd.Wait()
	}
	return t.reap(cmd)
}

// PIDSignalsSent reports how many PID or process-group kill signals this Tree
// has issued (excluding handle-based Windows Job Object operations).
func (t *Tree) PIDSignalsSent() int64 {
	if t == nil {
		return 0
	}
	return t.pidSignals.Load()
}

// Close releases the tree's OS resources. On Windows that closes the job,
// which terminates any of its processes still running; on Unix it is a
// no-op. Close is idempotent.
func (t *Tree) Close() {
	if t == nil {
		return
	}
	t.close()
}
