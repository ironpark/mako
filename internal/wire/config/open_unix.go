//go:build unix

package config

import (
	"os"
	"syscall"
)

// openNonBlock opens path for reading with O_NONBLOCK, so that a FIFO named
// where a file belongs does not block until a writer opens it.
func openNonBlock(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}
