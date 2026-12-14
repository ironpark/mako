//go:build windows

package daemon

import (
	"bytes"
	"context"
	"os/exec"

	"github.com/ironpark/mako/internal/sys/safeexec"
)

func discoverPIDListeningPorts(ctx context.Context, pids []int) []rawListeningPort {
	allowed := make(map[int]bool, len(pids))
	for _, pid := range pids {
		if pid > 0 {
			allowed[pid] = true
		}
	}
	if len(allowed) == 0 {
		return nil
	}
	cmd := exec.CommandContext(ctx, "netstat", "-ano", "-p", "tcp")
	safeexec.HideConsole(cmd)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := safeexec.Run(cmd); err != nil && stdout.Len() == 0 {
		return nil
	}
	return parseWindowsNetstatOutput(stdout.String(), allowed)
}
