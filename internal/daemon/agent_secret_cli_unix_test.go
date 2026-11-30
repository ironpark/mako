//go:build !windows

package daemon

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestSecretExecFileGoneOnHangUp: a hang-up, which a session's end sends,
// goes to the command, and mako-secret exec removes its --file secret
// before it ends, as it does a quit's.
func TestSecretExecFileGoneOnHangUp(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGHUP, syscall.SIGQUIT, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			tmp := t.TempDir()
			ready := filepath.Join(tmp, "ready")
			cmd := exec.Command(os.Args[0], "--file", "F=id", "--", "sh", "-c", `echo "$F" > "$READY.tmp" && mv "$READY.tmp" "$READY"; exec sleep 30`)
			cmd.Env = append(os.Environ(), "MAKO_TEST_SECRET_EXEC=hunter2-secret", "TMPDIR="+tmp, "READY="+ready, "AGENT_MAKO_SESSION=0123abcd")
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			var path string
			for deadline := time.Now().Add(10 * time.Second); ; {
				if b, err := os.ReadFile(ready); err == nil {
					path = strings.TrimSpace(string(b))
					break
				}
				if time.Now().After(deadline) {
					_ = cmd.Process.Kill()
					t.Fatal("the command did not start")
				}
				time.Sleep(20 * time.Millisecond)
			}
			if b, err := os.ReadFile(path); err != nil || string(b) != "hunter2-secret" {
				t.Fatalf("the file: %q %v", b, err)
			}
			if err := cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			err := cmd.Wait()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || !exit.Exited() {
				t.Fatalf("mako-secret exec ended by the signal, not by itself: %v", err)
			}
			if _, err := os.Stat(filepath.Dir(path)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("the secret's folder outlived the %s: %v", sig, err)
			}
		})
	}
}

// TestRemoveSessionSecretFiles: what a killed run left goes with its
// session; another session's stays.
func TestRemoveSessionSecretFiles(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	t.Setenv("AGENT_MAKO_SESSION", "0123abcd")
	mine, err := makeSecretFileDir()
	if err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(mine); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("the folder: %v %v", fi, err)
	}
	if _, err := writeSecretFile(mine, []byte("x")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGENT_MAKO_SESSION", "ffff0000")
	theirs, err := makeSecretFileDir()
	if err != nil {
		t.Fatal(err)
	}
	removeSessionSecretFiles("0123abcd")
	removeSessionSecretFiles("../")
	if _, err := os.Stat(mine); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the session's leftover: %v", err)
	}
	if _, err := os.Stat(theirs); err != nil {
		t.Fatalf("another session's: %v", err)
	}
}
