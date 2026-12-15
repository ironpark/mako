//go:build !windows

package daemonctl

func isCurrentProcessWindowsAdmin() bool {
	return false
}
