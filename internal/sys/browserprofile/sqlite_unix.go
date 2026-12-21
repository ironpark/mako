//go:build darwin || linux

package browserprofile

import (
	"errors"
	"fmt"
	"runtime"
	"sync"

	"github.com/ebitengine/purego"
)

var (
	sqliteOnce sync.Once
	sqliteAPI  sqliteLib
	sqliteErr  error
)

func loadSQLite() (*sqliteLib, error) {
	sqliteOnce.Do(func() {
		candidates := []string{"libsqlite3.so.0", "libsqlite3.so"}
		if runtime.GOOS == "darwin" {
			candidates = []string{"/usr/lib/libsqlite3.dylib"}
		}
		var (
			lib     uintptr
			lastErr error
		)
		for _, name := range candidates {
			h, err := purego.Dlopen(name, purego.RTLD_LAZY|purego.RTLD_LOCAL)
			if err == nil && h != 0 {
				lib = h
				break
			}
			lastErr = err
		}
		if lib == 0 {
			if lastErr != nil {
				sqliteErr = fmt.Errorf("system libsqlite3 unavailable: %w", lastErr)
			} else {
				sqliteErr = errors.New("system libsqlite3 unavailable")
			}
			return
		}
		purego.RegisterLibFunc(&sqliteAPI.openV2, lib, "sqlite3_open_v2")
		purego.RegisterLibFunc(&sqliteAPI.closeV2, lib, "sqlite3_close_v2")
		purego.RegisterLibFunc(&sqliteAPI.prepareV2, lib, "sqlite3_prepare_v2")
		purego.RegisterLibFunc(&sqliteAPI.step, lib, "sqlite3_step")
		purego.RegisterLibFunc(&sqliteAPI.finalize, lib, "sqlite3_finalize")
		purego.RegisterLibFunc(&sqliteAPI.columnType, lib, "sqlite3_column_type")
		purego.RegisterLibFunc(&sqliteAPI.columnBytes, lib, "sqlite3_column_bytes")
		purego.RegisterLibFunc(&sqliteAPI.columnText, lib, "sqlite3_column_text")
		purego.RegisterLibFunc(&sqliteAPI.columnBlob, lib, "sqlite3_column_blob")
		purego.RegisterLibFunc(&sqliteAPI.columnInt64, lib, "sqlite3_column_int64")
		purego.RegisterLibFunc(&sqliteAPI.errmsg, lib, "sqlite3_errmsg")
		purego.RegisterLibFunc(&sqliteAPI.exec, lib, "sqlite3_exec")
	})
	if sqliteErr != nil {
		return nil, sqliteErr
	}
	return &sqliteAPI, nil
}
