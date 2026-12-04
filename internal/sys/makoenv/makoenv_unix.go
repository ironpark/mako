//go:build !windows

package makoenv

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

func ensureSecureDir(dir string) error {
	fi, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		fi, err = os.Lstat(dir)
	}
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("shim socket dir %q must not be a symlink", dir)
	}
	if !fi.IsDir() {
		return fmt.Errorf("shim socket dir %q is not a directory", dir)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if ok && int(st.Uid) != os.Getuid() {
		return fmt.Errorf("shim socket dir %q owned by uid %d, want %d", dir, st.Uid, os.Getuid())
	}
	return os.Chmod(dir, 0o700)
}
