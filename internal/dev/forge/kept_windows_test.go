package forge

import (
	"os"
	"testing"
)

func fifo(t *testing.T, _ string) *os.File {
	t.Skip("no named pipes in the file system")
	return nil
}
