//go:build unix

package daemon

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/app/daemon/codexbridge"
	"github.com/ironpark/mako/internal/wire/corewire"
)

func TestUnsandboxedCodexSocketUsesPrivate0700DirWhenPathLong(t *testing.T) {
	longRun := filepath.Join(t.TempDir(), strings.Repeat("deep-run-segment-", 6))
	sockPath, cleanup, err := codexbridge.SocketPath(longRun, "sess-long-id")
	if err != nil {
		t.Fatalf("codexSocketPath: %v", err)
	}
	dir := filepath.Dir(sockPath)
	if dir == "/tmp" || dir == filepath.Clean(os.TempDir()) {
		cleanup()
		t.Fatalf("codexSocketPath placed socket directly in shared temp dir: %s", sockPath)
	}
	if len(sockPath) > codexbridge.MaxUnixSocketPathLen {
		cleanup()
		t.Fatalf("codexSocketPath length %d > %d: %s", len(sockPath), codexbridge.MaxUnixSocketPathLen, sockPath)
	}
	st, err := os.Lstat(dir)
	if err != nil {
		cleanup()
		t.Fatalf("stat private dir %s: %v", dir, err)
	}
	if !st.IsDir() || st.Mode()&os.ModeSymlink != 0 || st.Mode().Perm() != 0o700 {
		cleanup()
		t.Fatalf("private dir %s mode = %v, want 0700 dir", dir, st.Mode())
	}
	if !validCodexEndpoint(longRun, "sess-long-id", "", &corewire.CodexMeta{
		Transport: "unix",
		Addr:      "unix://" + sockPath,
	}) {
		cleanup()
		t.Fatalf("validCodexEndpoint rejected private 0700 codex socket %s", sockPath)
	}
	cleanup()
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("cleanup did not remove private codex socket dir %s", dir)
	}
}
