//go:build unix

package codex

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/ironpark/mako/internal/agent"
)

func TestCodexWithInstructionsIgnoresProjectConfigFIFO(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "repo/.git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "repo/.codex"), 0o755); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(root, "repo/.codex/config.toml")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("mkfifo unavailable: %v", err)
	}

	l := agent.Launch{
		Env:     map[string]string{"CODEX_HOME": filepath.Join(root, "empty-home")},
		Dir:     filepath.Join(root, "repo"),
		Command: []string{"codex"},
	}
	if got := New().WithInstructions(&l, "mako rule", ""); !got {
		t.Fatalf("WithInstructions = false, want true when project config is a FIFO")
	}
}
