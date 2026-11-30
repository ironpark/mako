package gitstat

import (
	"os"
	"testing"
)

// TestMain keeps the user's git configuration from the tests' git: one that
// signs tags turns a light tag into one that asks for a message, and one
// that signs commits calls on the user's key. A test that wants a
// configuration of its own still sets GIT_CONFIG_GLOBAL itself.
func TestMain(m *testing.M) {
	os.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	os.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	os.Exit(m.Run())
}
