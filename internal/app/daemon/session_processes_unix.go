//go:build darwin || linux

package daemon

import "syscall"

// signalTree sends SIGTERM to each of tree, or SIGKILL.
func signalTree(tree []process, kill bool) {
	sig := syscall.SIGTERM
	if kill {
		sig = syscall.SIGKILL
	}
	for _, p := range tree {
		_ = syscall.Kill(p.pid, sig)
	}
}
