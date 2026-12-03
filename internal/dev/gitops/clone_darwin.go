//go:build darwin

package gitops

import (
	"crypto/rand"
	"encoding/hex"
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

// currentUmask probes the process umask without mutating it (thread-safe) by
// creating and unlinking an empty exclusive temp file with mode 0o777 and
// inspecting its resulting mode bits. Falls back to 0o022 on error.
func currentUmask() fs.FileMode {
	var b [8]byte
	_, _ = rand.Read(b[:])
	p := filepath.Join(os.TempDir(), ".mako-umask-"+hex.EncodeToString(b[:]))
	fd, err := unix.Open(p, unix.O_CREAT|unix.O_EXCL|unix.O_WRONLY, 0o777)
	if err != nil {
		return 0o022
	}
	var st unix.Stat_t
	statErr := unix.Fstat(fd, &st)
	_ = unix.Close(fd)
	_ = os.Remove(p)
	if statErr != nil {
		return 0o022
	}
	return 0o777 &^ fs.FileMode(st.Mode&0o777)
}

// tryCloneRegularFile attempts a Copy-on-Write APFS clone of the open regular
// file in into wt at name using fclonefileat(2) with CLONE_NOOWNERCOPY.
//
// Extended attributes carry over on APFS clones; permissions are normalized
// via wt.Chmod after the syscall Control closures return using the current
// process umask (matching the OpenFile(O_EXCL) fallback and clearing
// setuid/setgid bits).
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
	// Apply umask-consistent permissions outside Control closures so APFS
	// clones never widen permissions relative to OpenFile(O_EXCL) and always
	// strip setuid/setgid bits.
	mode := info.Mode().Perm() &^ currentUmask()
	if err := wt.Chmod(name, mode); err != nil {
		_ = wt.Remove(name)
		return true, err
	}
	return true, nil
}
