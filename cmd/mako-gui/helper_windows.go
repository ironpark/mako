//go:build windows

package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"

	"github.com/ironpark/mako/internal/sys/safeexec"
)

// execHelper runs prog with this process's standard streams and returns its
// exit code.
func execHelper(prog string, args []string) int {
	cmd := exec.Command(prog, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	err := safeexec.Run(cmd)
	var exit *exec.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &exit):
		return exit.ExitCode()
	default:
		fmt.Fprintf(os.Stderr, "mako-gui %s: run %s: %v\n", args[0], prog, err)
		return 1
	}
}
