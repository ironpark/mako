//go:build windows

package daemonctl

import "golang.org/x/sys/windows"

func isCurrentProcessWindowsAdmin() bool {
	return windows.GetCurrentProcessToken().IsElevated()
}
