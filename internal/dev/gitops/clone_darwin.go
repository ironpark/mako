//go:build darwin

package gitops

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// fclonefileatFn is unix.Fclonefileat, overridden in tests to observe or
// simulate APFS clonefile behavior without requiring a non-APFS mount.
var fclonefileatFn = unix.Fclonefileat

// tryCloneRegularFile attempts a Copy-on-Write APFS clone of the open regular
// file in into wt at name using fclonefileat(2) with CLONE_NOOWNERCOPY.
//
// Extended attributes carry over on APFS clones; permissions are normalized
// via wt.Chmod after the syscall Control closures return (clearing setuid and
// setgid bits).
//
// Returns:
//   - (true, nil): cloned successfully and mode normalized.
//   - (true, err): fatal error that must NOT fall back (such as EEXIST or
//     Chmod failure after creating the target).
//   - (false, nil): clone not attempted or unsupported; caller should fall
//     back to OpenFile(O_EXCL)+io.Copy. When a clone syscall fails with any
//     error other than EEXIST, *cloneUnsupported is latched true for the rest
//     of this bootstrapPaths call so non-APFS volumes pay at most one failed
//     syscall.
func tryCloneRegularFile(in *os.File, info fs.FileInfo, wt *os.Root, name string, cloneUnsupported *bool) (handled bool, err error) {
	if cloneUnsupported != nil && *cloneUnsupported {
		return false, nil
	}
	baseName := filepath.Base(name)
	if baseName == "" || baseName == "." || baseName == ".." || strings.ContainsAny(baseName, "/\\") {
		return false, nil
	}
	parentDir := filepath.Dir(name)
	dstDir, err := wt.Open(parentDir)
	if err != nil {
		return false, nil
	}
	defer dstDir.Close()

	srcRaw, err := in.SyscallConn()
	if err != nil {
		return false, nil
	}
	dstRaw, err := dstDir.SyscallConn()
	if err != nil {
		return false, nil
	}

	var cloneErr error
	var innerCtrlErr error
	outerCtrlErr := srcRaw.Control(func(srcFd uintptr) {
		innerCtrlErr = dstRaw.Control(func(dstDirFd uintptr) {
			cloneErr = fclonefileatFn(int(srcFd), int(dstDirFd), baseName, unix.CLONE_NOOWNERCOPY)
		})
	})
	if outerCtrlErr != nil || innerCtrlErr != nil {
		return false, nil
	}
	if cloneErr != nil {
		if errors.Is(cloneErr, unix.EEXIST) || errors.Is(cloneErr, os.ErrExist) {
			return true, cloneErr
		}
		if cloneUnsupported != nil {
			*cloneUnsupported = true
		}
		return false, nil
	}
	// Normalize file mode outside Control closures to clear setuid/setgid bits
	// and match the regular-copy path's info.Mode().Perm().
	if err := wt.Chmod(name, info.Mode().Perm()); err != nil {
		_ = wt.Remove(name)
		return true, err
	}
	return true, nil
}
