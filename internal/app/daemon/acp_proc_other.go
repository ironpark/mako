//go:build !unix

package daemon

import (
	"os"
	"os/exec"
	"time"
)

func prepareACPCommand(*exec.Cmd) {}

func killACPProcessGroup(pid int, _ <-chan struct{}, _ time.Duration) {
	if pid <= 0 {
		return
	}
	if p, err := os.FindProcess(pid); err == nil {
		_ = p.Kill()
	}
}
