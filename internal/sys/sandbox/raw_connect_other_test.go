//go:build !unix

package sandbox

import "errors"

func rawConnectTCP(string) (bool, error) {
	return false, errors.New("raw syscall TCP connect helper is only supported on Unix")
}
