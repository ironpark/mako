//go:build !windows

package bridgehost

import (
	"os/exec"
	"sync"
	"sync/atomic"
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
	pid        int
	mu         sync.Mutex
	reaped     bool
	pidSignals atomic.Int64
}

func startTree(cmd *exec.Cmd) (*Tree, error) {
	PrepareProcessGroup(cmd)
	if err := safeexec.Start(cmd); err != nil {
		return nil, err
	}
	return &Tree{pid: cmd.Process.Pid}, nil
}

func (t *Tree) kill(exited <-chan struct{}, grace time.Duration) {
	if t.pid <= 0 {
		return
	}
	if exited != nil {
		select {
		case <-exited:
			return
		default:
		}
	}

	t.mu.Lock()
	if t.reaped {
		t.mu.Unlock()
		return
	}
	if grace > 0 && exited != nil {
		t.pidSignals.Add(1)
		signalProcessGroup(t.pid, false)
		t.mu.Unlock()

		timer := time.NewTimer(grace)
		select {
		case <-exited:
			timer.Stop()
			return
		case <-timer.C:
		}
		select {
		case <-exited:
			return
		default:
		}

		t.mu.Lock()
		if t.reaped {
			t.mu.Unlock()
			return
		}
	}
	t.pidSignals.Add(1)
	signalProcessGroup(t.pid, true)
	t.mu.Unlock()
}

func (t *Tree) waitLeaderExit() {
	waitLeaderUnreaped(t.pid)
}

func (t *Tree) reap(cmd *exec.Cmd) error {
	t.mu.Lock()
	t.reaped = true
	t.mu.Unlock()
	if cmd == nil {
		return nil
	}
	return cmd.Wait()
}

func (t *Tree) close() {}
