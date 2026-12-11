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

// Kill terminates the tree. If exited is non-nil and already closed, the
// command has been reaped and Kill sends nothing that could reach a reused
// PID. On Unix, a positive grace sends SIGTERM first and escalates to SIGKILL
// only if exited is not closed within grace; Windows has no polite signal
// for a console-less process and terminates at once.
func (t *Tree) Kill(exited <-chan struct{}, grace time.Duration) {
	if t == nil {
		return
	}
	t.kill(exited, grace)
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
