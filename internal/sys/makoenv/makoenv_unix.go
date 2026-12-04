//go:build unix

package makoenv

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

func ensureSecureDir(dir, label string) error {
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
		return fmt.Errorf("makoenv: %s %q must not be a symlink", label, dir)
	}
	if !fi.IsDir() {
		return fmt.Errorf("makoenv: %s %q is not a directory", label, dir)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("makoenv: cannot verify owner of %s %q", label, dir)
	}
	if st.Uid != uint32(os.Getuid()) {
		return fmt.Errorf("makoenv: %s %q is owned by uid %d, want %d", label, dir, st.Uid, os.Getuid())
	}
	return os.Chmod(dir, 0o700)
}

func isSecureExistingDir(dir string) bool {
	fi, err := os.Lstat(dir)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	return st.Uid == uint32(os.Getuid())
}
