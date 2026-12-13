package daemon

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"

	"github.com/ironpark/mako/internal/agent/core"
)

var (
	testMakoCore  = testBinary("mako-core", "github.com/ironpark/mako/cmd/mako-core")
	testFakeCodex = testBinary("codex", "./testdata/fakecodex")
	testMockACP   = testBinary("mockacp", "./testdata/mockacp")
)

// Share only the immutable executable. Each test still prepares its own run directory.
func testBinary(name, pkg string) func(*testing.T) string {
	build := sync.OnceValues(func() (string, error) {
		dir, err := os.MkdirTemp("", "mako-test-bin-")
		if err != nil {
			return "", err
		}
		registerTestMainCleanup(func() { _ = os.RemoveAll(dir) })
		path := filepath.Join(dir, name)
		if runtime.GOOS == "windows" {
			path += ".exe"
		}
		if out, err := exec.Command("go", "build", "-o", path, pkg).CombinedOutput(); err != nil {
			return "", fmt.Errorf("build %s: %w: %s", pkg, err, out)
		}
		return path, nil
	})
	return func(t *testing.T) string {
		t.Helper()
		path, err := build()
		if err != nil {
			t.Fatal(err)
		}
		return path
	}
}

func prepareTestMakoCore(t *testing.T, runDir string) (string, string) {
	t.Helper()
	t.Setenv("MAKO_CORE_BIN", testMakoCore(t))
	bin, hash, err := core.PrepareBinary(runDir, core.SearchOwn)
	if err != nil {
		t.Fatalf("core.PrepareBinary: %v", err)
	}
	return bin, hash
}
