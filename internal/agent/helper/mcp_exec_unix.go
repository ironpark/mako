//go:build !windows

package helper

import (
	"io"
	"os/exec"
	"strings"
	"syscall"

	"github.com/ironpark/mako/internal/sys/safeexec"
	"github.com/ironpark/mako/internal/wire/agentcli"
)

func execMCPServer(spec *agentcli.MCPExecSpec, _ io.Writer) error {
	env := mcpServerEnv(spec)
	path := spec.Path
	if !strings.ContainsRune(path, '/') {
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
