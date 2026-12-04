//go:build unix

package makoenv

import (
	"fmt"
	"os"
	"syscall"
)

func verifyRunDirOwner(path string, fi os.FileInfo) error {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("makoenv: cannot verify owner of %q", path)
	}
	if st.Uid != uint32(os.Getuid()) {
		return fmt.Errorf("makoenv: run dir %q is owned by uid %d, want %d", path, st.Uid, os.Getuid())
	}
	return nil
}
