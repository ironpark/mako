//go:build !windows

package daemon

import (
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/wire/corewire"
	"github.com/ironpark/mako/internal/wire/protocol"
)

type fakeOwnedFileInfo struct {
	name string
	mode fs.FileMode
	sys  any
}

func (f fakeOwnedFileInfo) Name() string       { return f.name }
func (f fakeOwnedFileInfo) Size() int64        { return 0 }
func (f fakeOwnedFileInfo) Mode() fs.FileMode  { return f.mode }
func (f fakeOwnedFileInfo) ModTime() time.Time { return time.Time{} }
func (f fakeOwnedFileInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeOwnedFileInfo) Sys() any           { return f.sys }

func TestDirOwnedByCurrentUserAndValidCodexEndpoint(t *testing.T) {
	if dirOwnedByCurrentUser(nil) {
		t.Fatal("dirOwnedByCurrentUser(nil) = true, want false")
	}
	if dirOwnedByCurrentUser(fakeOwnedFileInfo{name: "no-sys", mode: fs.ModeDir | 0o700, sys: nil}) {
		t.Fatal("dirOwnedByCurrentUser(nil Sys) = true, want false")
	}
	myUID := uint32(os.Getuid())
	otherUID := myUID + 1
	if !dirOwnedByCurrentUser(fakeOwnedFileInfo{
		name: "mine",
		mode: fs.ModeDir | 0o700,
		sys:  &syscall.Stat_t{Uid: myUID},
	}) {
		t.Fatal("dirOwnedByCurrentUser(current uid) = false, want true")
	}
	if dirOwnedByCurrentUser(fakeOwnedFileInfo{
		name: "other",
		mode: fs.ModeDir | 0o700,
		sys:  &syscall.Stat_t{Uid: otherUID},
	}) {
		t.Fatal("dirOwnedByCurrentUser(other uid) = true, want false")
	}

	// Verify validCodexEndpoint accepts a current-user-owned 0700 dir and
	// rejects a world-readable dir or symlink dir.
	privDir, err := os.MkdirTemp("/tmp", "mako-codex-uidtest-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(privDir) })
	if err := os.Chmod(privDir, 0o700); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(privDir)
	if err != nil {
		t.Fatal(err)
	}
	if !dirOwnedByCurrentUser(info) {
		t.Fatalf("dirOwnedByCurrentUser(%s) = false, want true", privDir)
	}

	sock := filepath.Join(privDir, "s.sock")
	saved := savedSession{Info: &protocol.SessionInfo{Id: "codex-uid-sess"}}
	meta := &corewire.CodexMeta{Transport: "unix", Addr: "unix://" + sock}
	if !validCodexEndpoint("/nonexistent/run", saved, meta) {
		t.Fatalf("validCodexEndpoint rejected owned 0700 dir %s", sock)
	}

	// Changing perms away from 0700 must fail.
	if err := os.Chmod(privDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if validCodexEndpoint("/nonexistent/run", saved, meta) {
		t.Fatalf("validCodexEndpoint accepted 0755 dir %s", sock)
	}

	// Symlink directory must fail.
	symDir := filepath.Join("/tmp", "mako-codex-symtest-"+filepath.Base(privDir))
	_ = os.Remove(symDir)
	if err := os.Symlink(privDir, symDir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(symDir) })
	if err := os.Chmod(privDir, 0o700); err != nil {
		t.Fatal(err)
	}
	symMeta := &corewire.CodexMeta{Transport: "unix", Addr: "unix://" + filepath.Join(symDir, "s.sock")}
	if validCodexEndpoint("/nonexistent/run", saved, symMeta) {
		t.Fatalf("validCodexEndpoint accepted symlink dir %s", symDir)
	}
}
