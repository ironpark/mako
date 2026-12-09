//go:build !unix

package acpbridge

import (
	"fmt"
	"io/fs"
	"os"
	"os/exec"
)

func openRootReadNonBlock(root *os.Root, name string) (*os.File, error) {
	return root.Open(name)
}

func checkRegularNoHardlink(fi fs.FileInfo) error {
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("not a regular file")
	}
	return nil
}

func checkClipDirSafe(dir string) bool {
	if dir == "" {
		return false
	}
	info, err := os.Lstat(dir)
	return err == nil && info.Mode()&fs.ModeSymlink == 0 && info.IsDir()
}

func extractExitSignal(_ *exec.ExitError) *string {
	return nil
}
