//go:build !darwin

package gitops

import (
	"io/fs"
	"os"
)

// tryCloneRegularFile is a no-op outside macOS; callers fall back to regular
// file copying.
func tryCloneRegularFile(_ *os.File, _ fs.FileInfo, _ *os.Root, _ string, _ *bool) (bool, error) {
	return false, nil
}
