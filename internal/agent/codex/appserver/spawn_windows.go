//go:build windows

package appserver

import "os/exec"

func configureStdioCmd(*exec.Cmd) {}

func killStdioCmd(cmd *exec.Cmd) {
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}
