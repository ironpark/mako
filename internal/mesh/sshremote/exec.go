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

// StreamSSH runs script on h over the multiplexed SSH control socket, piping
// stdout directly to consume without buffering the full output in memory. If
// consume returns stopEarly=true, the SSH subprocess is cancelled, stdout is
// closed, and the process is reaped immediately before returning nil.
func StreamSSH(ctx context.Context, h config.SSHHost, controlPath, script string, consume func(r io.Reader) (stopEarly bool, err error)) error {
	args, err := BaseArgs(h, Options{ControlPath: controlPath})
	if err != nil {
		return err
	}
	args = append(args, "sh -c "+ShellQuote(script))
	cmdCtx, cmdCancel := context.WithCancel(ctx)
	defer cmdCancel()

	cmd := exec.CommandContext(cmdCtx, SSHBinary, args...)
	if err := safeexec.Preflight(cmd); err != nil {
		return fmt.Errorf("%s", CleanSSHError("", err))
	}
	safeexec.HideConsole(cmd)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("%s", CleanSSHError(stderr.String(), err))
	}
	stopEarly, consumeErr := consume(stdout)
	if stopEarly {
		cmdCancel()
		_ = stdout.Close()
		_ = cmd.Wait()
		return nil
	}
	waitErr := cmd.Wait()
	if consumeErr != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return consumeErr
	}
	if waitErr != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("%s", CleanSSHError(stderr.String(), waitErr))
	}
	return nil
}
