//go:build !windows

package daemon

import (
	"io"
	"os/exec"
	"strings"
	"syscall"

	"github.com/ironpark/mako/internal/sys/safeexec"
)

// execMCPServer becomes the server spec names: its process is the one
// the agent started, its stdio the agent's.
func execMCPServer(spec *mcpExecSpec, _ io.Writer) error {
	env := mcpServerEnv(spec)
	path := spec.Path
	if !strings.ContainsRune(path, '/') {
		// As the agent would have found it, on the PATH it gave.
		found, err := exec.LookPath(path)
		if err != nil {
			return err
		}
		path = found
	}
	if err := safeexec.CheckExecutable(path); err != nil {
		return err
	}
	return syscall.Exec(path, append([]string{spec.Path}, spec.Args...), env)
}
