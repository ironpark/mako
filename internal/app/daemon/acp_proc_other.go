//go:build !unix

package daemon

import (
	"os"
	"os/exec"
	"time"

	"github.com/ironpark/mako/internal/sys/safeexec"
)

func prepareACPCommand(cmd *exec.Cmd) {
	safeexec.HideConsole(cmd)
}

func killACPProcessGroup(pid int, _ <-chan struct{}, _ time.Duration) {
	if pid <= 0 {
		return
	}
	if p, err := os.FindProcess(pid); err == nil {
		_ = p.Kill()
	}
}
