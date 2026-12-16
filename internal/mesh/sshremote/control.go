package sshremote

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"time"

	"github.com/ironpark/mako/internal/sys/safeexec"
	"github.com/ironpark/mako/internal/wire/config"
)

// controlOpTimeout bounds every ssh -O control command. A healthy master
// answers over its local Unix socket at once; the bound only keeps a wedged
// master or a stuck ssh binary from hanging the caller. Tests shorten it.
var controlOpTimeout = 3 * time.Second

// errNoControlPath reports a control command asked of no control socket.
var errNoControlPath = errors.New("no control socket")

// controlOp runs "ssh -O op" against the ControlMaster listening on
// controlPath, bounded by controlOpTimeout under ctx.
func controlOp(ctx context.Context, h config.SSHHost, controlPath, op string) error {
	if controlPath == "" || runtime.GOOS == "windows" {
		return errNoControlPath
	}
	args, err := BaseArgs(h, Options{ControlPath: controlPath})
	if err != nil {
		return err
	}
	// The -O command goes before the "--" that ends ssh's options.
	sep := slices.Index(args, "--")
	args = slices.Insert(args, sep, "-O", op)
	ctx, cancel := context.WithTimeout(ctx, controlOpTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, SSHBinary, args...)
	// A master ssh forks keeps no pipe of ours, but bound Wait regardless.
	cmd.WaitDelay = controlOpTimeout
	return safeexec.Run(cmd)
}

// CloseControlMaster cleanly tears down a multiplexed SSH ControlMaster socket
// if one exists at controlPath. The exit request is bounded so a wedged master
// never hangs the caller; the socket is unlinked either way.
func CloseControlMaster(h config.SSHHost, controlPath string) {
	if controlPath == "" || runtime.GOOS == "windows" {
		return
	}
	if _, err := os.Stat(controlPath); err != nil {
		return
	}
	_ = controlOp(context.Background(), h, controlPath, "exit")
	_ = os.Remove(controlPath)
}

// CleanStaleControlMaster removes the ControlMaster socket at controlPath when
// its master is confirmed dead, and reports whether it did. It asks the master
// with a bounded "ssh -O check" first: a healthy master, and every live session
// multiplexed over it, is left alone. Only when ssh itself answers that the
// check failed and controlPath still names the exact inode observed before the
// check is the stale socket unlinked; a check that could not run or was cut
// short by ctx or the bound proves nothing and cleans nothing.
func CleanStaleControlMaster(ctx context.Context, host config.SSHHost, controlPath string) bool {
	if controlPath == "" || runtime.GOOS == "windows" {
		return false
	}
	fiBefore, err := os.Lstat(controlPath)
	if err != nil {
		return false
	}
	err = controlOp(ctx, host, controlPath, "check")
	if err == nil || ctx.Err() != nil {
		return false
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) || !exit.Exited() {
		return false // not run, or killed by the bound: no verdict on the master
	}
	fiAfter, err := os.Lstat(controlPath)
	if err != nil || !os.SameFile(fiBefore, fiAfter) {
		return false
	}
	return os.Remove(controlPath) == nil
}
