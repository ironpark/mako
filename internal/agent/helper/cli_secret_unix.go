//go:build !windows

package helper

import (
	"os"
	"syscall"
)

const secretFileNoFollow = syscall.O_NOFOLLOW

var secretExecSignals = []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT}
