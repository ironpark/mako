package agent

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// A program the PATH leaves out is found where installers put it, the
// agent's own folders first.
func TestFindLooksPastThePath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("files run by extension there")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("PATH", t.TempDir())
	t.Setenv("NVM_DIR", "")
	write := func(rel string) string {
		p := filepath.Join(home, rel)
		_ = os.MkdirAll(filepath.Dir(p), 0o755)
		_ = os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755)
		return p
	}
	if _, err := Find("agent-x"); err == nil {
		t.Fatal("found what is nowhere")
	}
	shared := write(filepath.Join(".local", "bin", "agent-x"))
	if got, err := Find("agent-x"); err != nil || got != shared {
		t.Fatalf("got %q %v", got, err)
	}
	own := write(filepath.Join(".agent-x", "bin", "agent-x"))
	if got, _ := Find("agent-x", filepath.Join(".agent-x", "bin")); got != own {
		t.Fatalf("own folder not first: %q", got)
	}
	// Not one it may run.
	_ = os.Chmod(own, 0o644)
	_ = os.Chmod(shared, 0o644)
	if _, err := Find("agent-x", filepath.Join(".agent-x", "bin")); err == nil {
		t.Fatal("found a file it may not run")
	}
}

func TestProgramName(t *testing.T) {
	for in, want := range map[string]string{"/usr/bin/codex": "codex", "claude.cmd": "claude", "agy.EXE": "agy", "my.tool": "my.tool"} {
		if got := ProgramName(in); got != want {
			t.Errorf("%s: %q", in, got)
		}
	}
}
