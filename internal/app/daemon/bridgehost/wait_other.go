//go:build !windows && !linux && !darwin && !dragonfly && !freebsd && !netbsd && !openbsd

package bridgehost

func waitLeaderUnreaped(int) {}
