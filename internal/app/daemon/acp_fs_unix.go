//go:build unix

package daemon

import (
	"os"
	"syscall"
)

// openRootReadNonBlock opens name inside root with O_NONBLOCK so FIFOs or
// device nodes in the workspace cannot block the daemon goroutine.
func openRootReadNonBlock(root *os.Root, name string) (*os.File, error) {
	return root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}
