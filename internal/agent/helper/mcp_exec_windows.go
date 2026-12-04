//go:build windows

package helper

import (
	"errors"
	"io"
	"os"
	"os/exec"

	"github.com/ironpark/mako/internal/sys/safeexec"
	"github.com/ironpark/mako/internal/wire/agentcli"
)

func execMCPServer(spec *agentcli.MCPExecSpec, _ io.Writer) error {
	cmd := exec.Command(spec.Path, spec.Args...)
	cmd.Env = mcpServerEnv(spec)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	err := safeexec.Run(cmd)
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		os.Exit(exit.ExitCode())
	}
	if err != nil {
		return err
	}
	os.Exit(0)
	return nil
}
