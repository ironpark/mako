//go:build windows

package daemon

import "errors"

func dialRawV4MappedV6([4]byte, int) error {
	return errors.New("raw AF_INET6 Seatbelt probe is unix-only")
}
