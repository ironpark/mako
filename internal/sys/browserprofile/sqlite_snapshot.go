package browserprofile

import (
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	_ "modernc.org/sqlite"
)

// openSQLiteSnapshot copies dbPath (and any accompanying -wal / -shm sidecars)
// into a private 0700 temporary directory and opens the isolated copy so that
// a running browser's lock is never contended and its files are never mutated.
func openSQLiteSnapshot(dbPath string) (*sql.DB, func(), error) {
	if _, err := os.Stat(dbPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, fmt.Errorf("%w: %s", ErrCookieDBNotFound, dbPath)
		}
		return nil, nil, err
	}

	tmpDir, err := os.MkdirTemp("", "mako-bprof-*")
	if err != nil {
		return nil, nil, err
	}
	cleanup := func() { _ = os.RemoveAll(tmpDir) }
	_ = os.Chmod(tmpDir, 0o700)

	base := filepath.Base(dbPath)
	dst := filepath.Join(tmpDir, base)
	if err := copyFile0600(dbPath, dst); err != nil {
		cleanup()
		return nil, nil, err
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		srcSidecar := dbPath + suffix
		if _, err := os.Stat(srcSidecar); err == nil {
			_ = copyFile0600(srcSidecar, dst+suffix)
		}
	}

	db, err := sql.Open("sqlite", dst)
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	db.SetMaxOpenConns(1)
	closeAll := func() {
		_ = db.Close()
		cleanup()
	}
	return db, closeAll, nil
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
