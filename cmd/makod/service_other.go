//go:build !windows

package main

import (
	"context"
	"errors"
)

func shouldRunAsWindowsService(explicit bool) (bool, error) {
	if explicit {
		return false, errors.New("-windows-service is only supported on Windows")
	}
	return false, nil
}

func runWindowsService(_ string, _ func(ctx context.Context, onReady func()) error) error {
	return errors.New("-windows-service is only supported on Windows")
}
