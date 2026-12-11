//go:build !windows

package bridgehost

import (
	"os/exec"
	"time"

	"github.com/ironpark/mako/internal/sys/safeexec"
)

// Tree is a command the daemon started together with every process it
// spawns, so teardown reaches grandchildren as well as the command itself.
// On Unix the command leads a process group of its own; on Windows it runs
// in a kill-on-close Job Object it joins before its first instruction runs.
//
// A nil *Tree is valid and does nothing.
type Tree struct {
	pid int
}

func startTree(cmd *exec.Cmd) (*Tree, error) {
	PrepareProcessGroup(cmd)
	if err := safeexec.Start(cmd); err != nil {
		return nil, err
	}
	return &Tree{pid: cmd.Process.Pid}, nil
}

func (t *Tree) kill(exited <-chan struct{}, grace time.Duration) {
	KillProcessGroup(t.pid, exited, grace)
}

func (t *Tree) close() {}
