//go:build darwin

package daemon

import (
	"bytes"
	"context"
	"os/exec"
	"strconv"
	"strings"

	"github.com/ironpark/mako/internal/sys/safeexec"
)

func discoverPIDListeningPorts(ctx context.Context, pids []int) []rawListeningPort {
	if len(pids) == 0 {
		return nil
	}
	allowed := make(map[int]bool, len(pids))
	strs := make([]string, 0, len(pids))
	for _, pid := range pids {
		if pid > 0 && !allowed[pid] {
			allowed[pid] = true
			strs = append(strs, strconv.Itoa(pid))
		}
	}
	if len(strs) == 0 {
		return nil
	}
	const chunkSize = 64
	var out []rawListeningPort
	for start := 0; start < len(strs); start += chunkSize {
		if ctx.Err() != nil {
			break
		}
		end := min(start+chunkSize, len(strs))
		csv := strings.Join(strs[start:end], ",")
		cmd := exec.CommandContext(ctx, "lsof", "-Pan", "-a", "-p", csv, "-iTCP", "-sTCP:LISTEN", "-F", "pcn")
		var stdout bytes.Buffer
		cmd.Stdout = &stdout
		_ = safeexec.Run(cmd)
		if stdout.Len() > 0 {
			out = append(out, parseLsofFieldOutput(stdout.String(), allowed)...)
		}
	}
	return out
}
