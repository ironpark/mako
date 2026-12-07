//go:build windows

package agent

import "os/exec"

// configureProbeCmd leaves cmd to exec.CommandContext's default process
// cancellation on Windows (safeexec.HideConsole applies CREATE_NO_WINDOW).
func configureProbeCmd(*exec.Cmd) {}
