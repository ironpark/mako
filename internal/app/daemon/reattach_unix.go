//go:build !windows

package daemon

import (
	"io/fs"
	"os"
	"syscall"
)

func dirOwnedByCurrentUser(info fs.FileInfo) bool {
	if info == nil {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Getuid()
}
