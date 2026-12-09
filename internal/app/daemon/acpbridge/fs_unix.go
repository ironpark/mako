//go:build unix

package acpbridge

import (
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"syscall"
)

// openRootReadNonBlock opens name inside root with O_NONBLOCK and O_NOFOLLOW
// so FIFOs, device nodes, or racing leaf symlinks cannot block or bypass
// confinement checks.
func openRootReadNonBlock(root *os.Root, name string) (*os.File, error) {
	return root.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
}

// checkRegularNoHardlink rejects non-regular files and multi-link hardlinks
// so an in-workspace hardlink to another path cannot bypass path-based deny rules.
func checkRegularNoHardlink(fi fs.FileInfo) error {
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("not a regular file")
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && st.Nlink > 1 {
		return fmt.Errorf("refusing to read hardlinked file")
	}
	return nil
}

// checkClipDirSafe verifies that the shared clipboard directory is a real
// directory (not a symlink) owned by the current user on Unix.
func checkClipDirSafe(dir string) bool {
	if dir == "" {
		return false
	}
	info, err := os.Lstat(dir)
	if err != nil || info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
		return false
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return int(st.Uid) == os.Getuid()
	}
	return true
}

// extractExitSignal returns the terminating Unix signal name when exitErr
// represents a process terminated by signal (ExitCode() < 0).
func extractExitSignal(exitErr *exec.ExitError) *string {
	if exitErr == nil || exitErr.ProcessState == nil {
		return nil
	}
	ws, ok := exitErr.Sys().(syscall.WaitStatus)
	if !ok || !ws.Signaled() {
		return nil
	}
	sig := ws.Signal().String()
	return &sig
}
