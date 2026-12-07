//go:build unix

package metaprompt

import (
	"os"
	"syscall"
)

// openSandboxedRegular opens rel inside rootFS with O_NONBLOCK so a FIFO or
// device swapped in before Open never blocks the caller waiting for a writer.
func openSandboxedRegular(rootFS *os.Root, rel string) (*os.File, error) {
	return rootFS.OpenFile(rel, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}
