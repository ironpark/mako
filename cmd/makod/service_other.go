//go:build !windows

package main

import (
	"context"
	"errors"
)

func runWindowsService(_ string, _ func(ctx context.Context) error) error {
	return errors.New("-windows-service is only supported on Windows")
}
