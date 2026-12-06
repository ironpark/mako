//go:build windows

package helper

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

const hookOpenNonblock = 0

func shellCommand(command string) *exec.Cmd {
	if bash := gitBash(); bash != "" {
		return exec.Command(bash, "-c", command)
	}
	cmd := exec.Command(filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe"))
	cmd.SysProcAttr = &syscall.SysProcAttr{CmdLine: `cmd.exe /d /s /c "` + command + `"`}
	return cmd
}

func gitBash() string {
	if p := os.Getenv("CLAUDE_CODE_GIT_BASH_PATH"); p != "" {
		return p
	}
	git, err := exec.LookPath("git")
	if err != nil {
		return ""
	}
	dir := filepath.Dir(git)
	for range 3 {
		for _, bash := range []string{filepath.Join(dir, "bin", "bash.exe"), filepath.Join(dir, "usr", "bin", "bash.exe")} {
			if _, err := os.Stat(bash); err == nil {
				return bash
			}
		}
		dir = filepath.Dir(dir)
	}
	return ""
}
