//go:build windows

package helper

import (
	"os"
	"syscall"
)

const secretFileNoFollow = 0

var secretExecSignals = []os.Signal{os.Interrupt, syscall.SIGTERM}
