package sandbox

import (
	"os"
	"testing"
)

// TestMain keeps the user's git configuration from the tests' git: one that
// signs commits calls on gpg, which a sandboxed commit cannot reach, as it
// may not write the user's ~/.gnupg. It writes no file: the sandboxed
// tests run this binary again as their client, which may write nothing
// outside its sandbox.
func TestMain(m *testing.M) {
	os.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	os.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	os.Exit(m.Run())
}
