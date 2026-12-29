//go:build !windows

package pi

import (
	"path/filepath"
	"slices"
	"syscall"
	"testing"

	"github.com/ironpark/mako/internal/agent"
)

func TestPiWithInstructionsRejectsFIFO(t *testing.T) {
	a := New()
	workDir := t.TempDir()
	fifoPath := filepath.Join(workDir, "instructions.fifo")
	if err := syscall.Mkfifo(fifoPath, 0o600); err != nil {
		t.Fatal(err)
	}

	orig := []string{"pi", "--append-system-prompt", fifoPath}
	l := agent.Launch{Dir: workDir, Command: slices.Clone(orig)}
	if a.WithInstructions(&l, "mako rule", "") {
		t.Fatal("expected FIFO to fail closed")
	}
	if !slices.Equal(l.Command, orig) {
		t.Fatalf("FIFO mutated command: %q", l.Command)
	}
}
