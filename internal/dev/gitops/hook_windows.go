//go:build windows

package gitops

import (
	"context"
	"os/exec"
	"strconv"
	"time"

	"github.com/ironpark/mako/internal/sys/safeexec"
)

// openNonblock is nothing on Windows, whose files have no FIFO to wait on.
const openNonblock = 0

// hookGroup leaves cmd as it is on Windows: its context ending kills cmd
// itself.
func hookGroup(*exec.Cmd) {}

// gitGroup has git's context ending kill git with all it started, which
// Windows keeps as a tree: the hooks and transports that would otherwise
// outlive it. A git with no console cannot be asked to end, so a lock file
// it held stays; it is not removed here, where another git may hold it.
func gitGroup(cmd *exec.Cmd) {
	cmd.Cancel = func() error {
		// While git runs, as its children are found through it.
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := safeexec.Run(exec.CommandContext(ctx, "taskkill", "/T", "/F", "/PID", strconv.Itoa(cmd.Process.Pid))); err == nil {
			return nil
		}
		return cmd.Process.Kill()
	}
}
