//go:build !darwin && !linux && !windows

package browserprofile

import "errors"

func loadSQLite() (*sqliteLib, error) {
	return nil, errors.New("system libsqlite3 unavailable on this platform")
}
