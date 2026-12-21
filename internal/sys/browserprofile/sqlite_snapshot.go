package browserprofile

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"unsafe"
)

const (
	sqliteOK            int32 = 0
	sqliteRow           int32 = 100
	sqliteDone          int32 = 101
	sqliteNull          int32 = 5
	sqliteOpenReadOnly  int32 = 0x00000001
	sqliteOpenReadWrite int32 = 0x00000002
	sqliteOpenCreate    int32 = 0x00000004
)

type sqliteLib struct {
	openV2      func(filename *byte, ppDb *uintptr, flags int32, zVfs *byte) int32
	closeV2     func(db uintptr) int32
	prepareV2   func(db uintptr, zSql *byte, nByte int32, ppStmt *uintptr, pzTail *uintptr) int32
	step        func(stmt uintptr) int32
	finalize    func(stmt uintptr) int32
	columnType  func(stmt uintptr, col int32) int32
	columnBytes func(stmt uintptr, col int32) int32
	columnText  func(stmt uintptr, col int32) *byte
	columnBlob  func(stmt uintptr, col int32) *byte
	columnInt64 func(stmt uintptr, col int32) int64
	errmsg      func(db uintptr) string
	exec        func(db uintptr, sql *byte, cb, arg uintptr, errmsg *uintptr) int32
}

type sqliteDB struct {
	lib     *sqliteLib
	handle  uintptr
	cleanup func()
}

type sqliteRows struct {
	lib  *sqliteLib
	stmt uintptr
	err  error
	done bool
}

func cStringBytes(s string) []byte {
	b := make([]byte, len(s)+1)
	copy(b, s)
	return b
}

func openSQLiteRaw(dbPath string, flags int32) (*sqliteDB, error) {
	lib, err := loadSQLite()
	if err != nil {
		return nil, err
	}
	pathBytes := cStringBytes(dbPath)
	var handle uintptr
	rc := lib.openV2(&pathBytes[0], &handle, flags, nil)
	runtime.KeepAlive(pathBytes)
	if rc != sqliteOK || handle == 0 {
		msg := ""
		if handle != 0 {
			msg = lib.errmsg(handle)
			lib.closeV2(handle)
		}
		if msg != "" {
			return nil, fmt.Errorf("sqlite open %s: %s", filepath.Base(dbPath), msg)
		}
		return nil, fmt.Errorf("sqlite open %s: code %d", filepath.Base(dbPath), rc)
	}
	return &sqliteDB{lib: lib, handle: handle}, nil
}

// openSQLiteSnapshot copies dbPath (and any accompanying -wal / -shm sidecars)
// into a private 0700 temporary directory and opens the isolated copy via the
// OS system libsqlite3 so that a running browser's lock is never contended and
// cmd/mako-gui never links modernc.org/sqlite.
func openSQLiteSnapshot(dbPath string) (*sqliteDB, error) {
	if _, err := os.Stat(dbPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s", ErrCookieDBNotFound, dbPath)
		}
		return nil, err
	}

	tmpDir, err := os.MkdirTemp("", "mako-bprof-*")
	if err != nil {
		return nil, err
	}
	cleanup := func() { _ = os.RemoveAll(tmpDir) }
	_ = os.Chmod(tmpDir, 0o700)

	base := filepath.Base(dbPath)
	dst := filepath.Join(tmpDir, base)
	if err := copyFile0600(dbPath, dst); err != nil {
		cleanup()
		return nil, err
	}
	hasWAL := false
	for _, suffix := range []string{"-wal", "-shm"} {
		srcSidecar := dbPath + suffix
		if _, err := os.Stat(srcSidecar); err == nil {
			if suffix == "-wal" {
				hasWAL = true
			}
			_ = copyFile0600(srcSidecar, dst+suffix)
		}
	}

	flags := sqliteOpenReadOnly
	if hasWAL {
		// Opening our private copy read-write lets SQLite replay any active
		// WAL transactions cleanly without touching the live browser files.
		flags = sqliteOpenReadWrite
	}
	db, err := openSQLiteRaw(dst, flags)
	if err != nil && flags == sqliteOpenReadWrite {
		db, err = openSQLiteRaw(dst, sqliteOpenReadOnly)
	}
	if err != nil {
		cleanup()
		return nil, err
	}
	db.cleanup = cleanup
	return db, nil
}

func (d *sqliteDB) Close() {
	if d == nil {
		return
	}
	if d.handle != 0 && d.lib != nil {
		d.lib.closeV2(d.handle)
		d.handle = 0
	}
	if d.cleanup != nil {
		d.cleanup()
		d.cleanup = nil
	}
}

func (d *sqliteDB) Exec(sqlText string) error {
	if d == nil || d.handle == 0 || d.lib == nil {
		return errors.New("sqlite db closed")
	}
	sqlBytes := cStringBytes(sqlText)
	rc := d.lib.exec(d.handle, &sqlBytes[0], 0, 0, nil)
	runtime.KeepAlive(sqlBytes)
	if rc != sqliteOK {
		return fmt.Errorf("sqlite exec: %s", d.lib.errmsg(d.handle))
	}
	return nil
}

func (d *sqliteDB) Query(sqlText string) (*sqliteRows, error) {
	if d == nil || d.handle == 0 || d.lib == nil {
		return nil, errors.New("sqlite db closed")
	}
	sqlBytes := cStringBytes(sqlText)
	var stmt uintptr
	rc := d.lib.prepareV2(d.handle, &sqlBytes[0], -1, &stmt, nil)
	runtime.KeepAlive(sqlBytes)
	if rc != sqliteOK || stmt == 0 {
		return nil, fmt.Errorf("sqlite prepare: %s", d.lib.errmsg(d.handle))
	}
	return &sqliteRows{lib: d.lib, stmt: stmt}, nil
}

func (r *sqliteRows) Next() bool {
	if r == nil || r.stmt == 0 || r.done {
		return false
	}
	rc := r.lib.step(r.stmt)
	if rc == sqliteRow {
		return true
	}
	r.done = true
	if rc != sqliteDone {
		r.err = fmt.Errorf("sqlite step error code %d", rc)
	}
	return false
}

func (r *sqliteRows) Err() error {
	if r == nil {
		return nil
	}
	return r.err
}

func (r *sqliteRows) Close() {
	if r == nil || r.stmt == 0 {
		return
	}
	r.lib.finalize(r.stmt)
	r.stmt = 0
}

func (r *sqliteRows) String(col int) string {
	if r == nil || r.stmt == 0 {
		return ""
	}
	if r.lib.columnType(r.stmt, int32(col)) == sqliteNull {
		return ""
	}
	p := r.lib.columnText(r.stmt, int32(col))
	if p == nil {
		return ""
	}
	n := r.lib.columnBytes(r.stmt, int32(col))
	if n <= 0 {
		return ""
	}
	return string(unsafe.Slice(p, int(n)))
}

func (r *sqliteRows) Bytes(col int) []byte {
	if r == nil || r.stmt == 0 {
		return nil
	}
	if r.lib.columnType(r.stmt, int32(col)) == sqliteNull {
		return nil
	}
	p := r.lib.columnBlob(r.stmt, int32(col))
	if p == nil {
		return nil
	}
	n := r.lib.columnBytes(r.stmt, int32(col))
	if n <= 0 {
		return nil
	}
	out := make([]byte, int(n))
	copy(out, unsafe.Slice(p, int(n)))
	return out
}

func (r *sqliteRows) Int64(col int) int64 {
	if r == nil || r.stmt == 0 {
		return 0
	}
	return r.lib.columnInt64(r.stmt, int32(col))
}

func copyFile0600(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}
