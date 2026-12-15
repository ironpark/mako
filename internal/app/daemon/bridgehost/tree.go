package bridgehost

import (
	"os/exec"
	"time"
)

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
