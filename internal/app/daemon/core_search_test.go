package daemon

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/wire/config"
)

func TestEmbeddedDaemonLeavesTheInstalledCore(t *testing.T) {
	binDir := t.TempDir()
	name := "mako-core"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	bin := filepath.Join(binDir, name)
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	pathEnv := binDir
	if cur := os.Getenv("PATH"); cur != "" {
		pathEnv = binDir + string(os.PathListSeparator) + cur
	}
	t.Setenv("PATH", pathEnv)
	t.Setenv("MAKO_CORE_BIN", "")

	got, err := exec.LookPath("mako-core")
	if err != nil {
		t.Fatalf("exec.LookPath(mako-core): %v", err)
	}
	if got != bin {
		t.Fatalf("exec.LookPath(mako-core) = %q, want %q", got, bin)
	}

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("MAKO_HOME", home)

	cfg := config.Default()
	cfg.P2P.Disabled = true
	cfg.Discovery = config.Discovery{}
	d := New(cfg, nil)

	ctx, cancel := context.WithCancel(t.Context())
	runErr := make(chan error, 1)
	go func() {
		runErr <- d.Run(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-runErr
	})

	select {
	case <-d.Ready():
	case err := <-runErr:
		t.Fatalf("Run exited early: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not become ready")
	}

	if d.coreBinary != "" {
		t.Fatalf("coreBinary = %q, want empty", d.coreBinary)
	}
}
