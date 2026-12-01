//go:build !windows

package main

import (
	"fmt"
	"os"
	"syscall"
)

// execHelper replaces this process with prog, so the agent's timeouts and
// signals reach the helper itself.
func execHelper(prog string, args []string) int {
	err := syscall.Exec(prog, append([]string{prog}, args...), os.Environ())
	fmt.Fprintf(os.Stderr, "mako-gui %s: exec %s: %v\n", args[0], prog, err)
	return 1
}
