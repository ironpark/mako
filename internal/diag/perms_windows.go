//go:build windows

package diag

import "os"

func checkDirPerms0700(path string) (mode os.FileMode, badOwner bool, insecure bool, isSymlink bool, exists bool, err error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return 0, false, false, false, false, nil
	}
	if err != nil {
		return 0, false, false, false, false, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return info.Mode(), false, true, true, true, nil
	}
	return info.Mode().Perm(), false, false, false, true, nil
}

func checkSocketPerms(path string) (perm os.FileMode, badOwner bool, insecure bool, isSymlink bool, exists bool, err error) {
	info, err := os.Lstat(path)
	if os.IsNotExist(err) {
		return 0, false, false, false, false, nil
	}
	if err != nil {
		return 0, false, false, false, false, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return info.Mode(), false, true, true, true, nil
	}
	return info.Mode().Perm(), false, false, false, true, nil
}
