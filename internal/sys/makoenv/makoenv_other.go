//go:build !unix

package makoenv

import "os"

func ensureSecureDir(dir, _ string) error {
	return os.MkdirAll(dir, 0o700)
}

func isSecureExistingDir(dir string) bool {
	fi, err := os.Lstat(dir)
	return err == nil && fi.Mode()&os.ModeSymlink == 0 && fi.IsDir()
}
