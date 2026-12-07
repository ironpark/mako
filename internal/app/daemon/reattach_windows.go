//go:build windows

package daemon

import "io/fs"

func dirOwnedByCurrentUser(info fs.FileInfo) bool {
	return info != nil
}
