//go:build !windows

package sshremote

import (
	"io"
	"os/exec"
)

func attachKillOnCloseJob(*exec.Cmd) (io.Closer, error) { return nil, nil }
