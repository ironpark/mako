package sshremote

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os/exec"

	"github.com/ironpark/mako/internal/sys/safeexec"
	"github.com/ironpark/mako/internal/wire/config"
)

// RunSSH executes a POSIX shell script on h over the multiplexed SSH control
// socket and returns stdout.
func RunSSH(ctx context.Context, h config.SSHHost, controlPath, script string) ([]byte, error) {
	return RunSSHStdin(ctx, h, controlPath, script, nil)
}

// RunSSHStdin executes a POSIX shell script on h over the multiplexed SSH
// control socket with optional stdin and returns stdout.
func RunSSHStdin(ctx context.Context, h config.SSHHost, controlPath, script string, stdin io.Reader) ([]byte, error) {
	args, err := BaseArgs(h, Options{ControlPath: controlPath})
	if err != nil {
		return nil, err
	}
	args = append(args, "sh -c "+ShellQuote(script))
	cmd := exec.CommandContext(ctx, SSHBinary, args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if stdin != nil {
		cmd.Stdin = stdin
	}
	if err := safeexec.Run(cmd); err != nil {
		return stdout.Bytes(), fmt.Errorf("%s", CleanSSHError(stderr.String(), err))
	}
	return stdout.Bytes(), nil
}
