//go:build windows

package browserprofile

import (
	"fmt"
	"sync"
	"syscall"

	"github.com/ebitengine/purego"
)

var (
	sqliteOnce sync.Once
	sqliteAPI  sqliteLib
	sqliteErr  error
)

func loadSQLite() (*sqliteLib, error) {
	sqliteOnce.Do(func() {
		dll := syscall.NewLazyDLL("winsqlite3.dll")
		if err := dll.Load(); err != nil {
			sqliteErr = fmt.Errorf("winsqlite3.dll unavailable: %w", err)
			return
		}
		bind := func(fn any, name string) bool {
			proc := dll.NewProc(name)
			if err := proc.Find(); err != nil {
				sqliteErr = fmt.Errorf("winsqlite3.dll missing %s: %w", name, err)
				return false
			}
			purego.RegisterFunc(fn, proc.Addr())
			return true
		}
		if !bind(&sqliteAPI.openV2, "sqlite3_open_v2") ||
			!bind(&sqliteAPI.closeV2, "sqlite3_close_v2") ||
			!bind(&sqliteAPI.prepareV2, "sqlite3_prepare_v2") ||
			!bind(&sqliteAPI.step, "sqlite3_step") ||
			!bind(&sqliteAPI.finalize, "sqlite3_finalize") ||
			!bind(&sqliteAPI.columnType, "sqlite3_column_type") ||
			!bind(&sqliteAPI.columnBytes, "sqlite3_column_bytes") ||
			!bind(&sqliteAPI.columnText, "sqlite3_column_text") ||
			!bind(&sqliteAPI.columnBlob, "sqlite3_column_blob") ||
			!bind(&sqliteAPI.columnInt64, "sqlite3_column_int64") ||
			!bind(&sqliteAPI.errmsg, "sqlite3_errmsg") ||
			!bind(&sqliteAPI.exec, "sqlite3_exec") {
			return
		}
	})
	if sqliteErr != nil {
		return nil, sqliteErr
	}
	return &sqliteAPI, nil
}
