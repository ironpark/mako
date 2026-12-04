//go:build unix && !darwin && !linux

package session

func procArgvCWD(pgrp int) ([]string, string, bool) {
	return nil, "", false
}
