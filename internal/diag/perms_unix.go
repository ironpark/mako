//go:build !windows

package diag

import (
	"fmt"
	"os"
	"syscall"
)

func checkDirPerms0700(path string) (mode os.FileMode, badOwner bool, insecure bool, isSymlink bool, exists bool, err error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return 0, false, false, false, false, nil
	}
	if err != nil {
		return 0, false, false, false, false, err
	}
	exists = true
	if info.Mode()&os.ModeSymlink != 0 {
		return info.Mode(), false, true, true, true, nil
	}
	if !info.IsDir() {
		return info.Mode(), false, true, false, true, fmt.Errorf("%s is not a directory", path)
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Getuid() {
		badOwner = true
		insecure = true
	}
	perm := info.Mode().Perm()
	if perm&0o077 != 0 {
		insecure = true
	}
	return perm, badOwner, insecure, false, true, nil
}

func checkSocketPerms(path string) (perm os.FileMode, badOwner bool, insecure bool, isSymlink bool, exists bool, err error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return 0, false, false, false, false, nil
	}
	if err != nil {
		return 0, false, false, false, false, err
	}
	exists = true
	if info.Mode()&os.ModeSymlink != 0 {
		return info.Mode(), false, true, true, true, nil
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Getuid() {
		badOwner = true
	}
	perm = info.Mode().Perm()
	if perm&0o077 != 0 {
		insecure = true
	}
	return perm, badOwner, insecure, false, true, nil
}
