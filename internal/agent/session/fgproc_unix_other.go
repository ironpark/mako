//go:build unix && !darwin && !linux

package session

func procControllingTpgid(pid int) (int, bool) {
	return 0, false
}

func procArgvCWD(pgrp int) ([]string, string, bool) {
	return nil, "", false
}
