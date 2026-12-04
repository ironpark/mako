//go:build !windows

package helper

import (
	"errors"
	"os"
	"testing"
)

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
	RemoveSessionSecretFiles("0123abcd")
	RemoveSessionSecretFiles("../")
	if _, err := os.Stat(mine); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the session's leftover: %v", err)
	}
	if _, err := os.Stat(theirs); err != nil {
		t.Fatalf("another session's: %v", err)
	}
}
