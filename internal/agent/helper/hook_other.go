//go:build !windows

package helper

import (
	"os/exec"
	"syscall"
)

const hookOpenNonblock = syscall.O_NONBLOCK

func shellCommand(command string) *exec.Cmd { return exec.Command("sh", "-c", command) }
