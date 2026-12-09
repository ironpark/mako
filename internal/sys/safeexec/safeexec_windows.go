//go:build windows

package safeexec

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
)

func checkDirAccess(string) error {
	return nil
}

func checkExecutable(path, _ string, _ int) error {
	fi, err := os.Stat(path)
	if err != nil {
		if pe, ok := errors.AsType[*os.PathError](err); ok {
			return &os.PathError{Op: "fork/exec", Path: path, Err: pe.Err}
		}
		return &os.PathError{Op: "fork/exec", Path: path, Err: err}
	}
	if fi.IsDir() {
		return &os.PathError{Op: "fork/exec", Path: path, Err: syscall.EACCES}
	}
	return nil
}

func isTransientStartError(error) bool {
	return false
}

// HideConsole configures cmd on Windows so console-subsystem children run
// without creating a visible console window. It leaves HideWindow false so
// GUI-subsystem executables (such as editors) are unaffected, and skips
// CREATE_NO_WINDOW when mutually exclusive console creation flags are set.
func HideConsole(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.CreationFlags = noWindowCreationFlags(cmd.SysProcAttr.CreationFlags)
}
