//go:build !unix

package bridgehost

import (
	"os"
	"os/exec"
	"time"

	"github.com/ironpark/mako/internal/sys/safeexec"
)

func PrepareProcessGroup(cmd *exec.Cmd) {
	safeexec.HideConsole(cmd)
}

func KillProcessGroup(pid int, _ <-chan struct{}, _ time.Duration) {
	if pid <= 0 {
		return
	}
	if p, err := os.FindProcess(pid); err == nil {
		_ = p.Kill()
	}
}

func signalProcessGroup(pid int, _ bool) {
	KillProcessGroup(pid, nil, 0)
}
