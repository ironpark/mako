// Package makoenv resolves Mako's configuration, runtime, and socket paths
// using only the Go standard library.
package makoenv

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
)

// EnvHome is the environment variable that overrides the default mako
// configuration directory.
const EnvHome = "MAKO_HOME"

// Dir returns the mako configuration directory, honoring MAKO_HOME.
func Dir() (string, error) {
	if custom := os.Getenv(EnvHome); custom != "" {
		return custom, nil
	}
	base, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(base, "mako")
	// The project was called sanbo before; its configuration, identity and
	// saved state move over the first time.
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		_ = os.Rename(filepath.Join(base, "sanbo"), dir)
	}
	return dir, nil
}

// Path returns the path of the config file.
func Path() (string, error) {
	dir, err := Dir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "config.json"), nil
}

// maxSocketPath is the longest socket path every platform takes (macOS's
// sun_path holds 104 bytes), with room for a socket's name.
const maxSocketPath = 100 - len("/daemon.sock")

// RunDir is where the daemon whose configuration directory is dir keeps
// what lives as long as it runs: its sockets and its sessions' MCP
// configurations. It is run in dir, or where that is too long for a
// socket's path, a folder of this user's named after dir in the temporary
// directory. Only this user may enter it. Empty dir is Dir.
func RunDir(dir string) (string, error) {
	if dir == "" {
		var err error
		if dir, err = Dir(); err != nil {
			return "", err
		}
	}
	run := filepath.Join(dir, "run")
	if len(run) > maxSocketPath {
		sum := sha256.Sum256([]byte(dir))
		name := fmt.Sprintf("mako-%d-%s", os.Getuid(), hex.EncodeToString(sum[:6]))
		run = filepath.Join(os.TempDir(), name)
		if len(run) > maxSocketPath && runtime.GOOS != "windows" {
			run = filepath.Join("/tmp", name)
		}
	}
	if err := os.MkdirAll(run, 0o700); err != nil {
		return "", err
	}
	// One that someone else made first is refused here.
	if err := os.Chmod(run, 0o700); err != nil {
		return "", err
	}
	return run, nil
}

// SocketPath is the socket the daemon whose configuration directory is
// dir listens on for its front-ends, in its RunDir.
func SocketPath(dir string) (string, error) {
	run, err := RunDir(dir)
	if err != nil {
		return "", err
	}
	return filepath.Join(run, "daemon.sock"), nil
}

// maxShimSocketBytes is the maximum path length (including a 32-hex ".sock"
// filename) permitted inside run/shims before falling back to a short
// user-owned /tmp directory on Unix.
const maxShimSocketBytes = 96

// ShimSocketDir returns the directory where per-shim Unix domain sockets live
// for runDir: filepath.Join(runDir, "shims") when a 32-hex socket path fits
// within 96 bytes (or on Windows where Named Pipes are used), otherwise a short
// user-scoped fallback "/tmp/mako-s-<uid>-<sha256(runDir)[:6]>".
func ShimSocketDir(runDir string) string {
	cleanRun := filepath.Clean(runDir)
	shimsDir := filepath.Join(cleanRun, "shims")
	if runtime.GOOS == "windows" {
		return shimsDir
	}
	sample := filepath.Join(shimsDir, "0123456789abcdef0123456789abcdef.sock")
	if len(sample) <= maxShimSocketBytes {
		return shimsDir
	}
	sum := sha256.Sum256([]byte(cleanRun))
	return filepath.Join("/tmp", fmt.Sprintf("mako-s-%d-%s", os.Getuid(), hex.EncodeToString(sum[:3])))
}

// EnsureShimSocketDir creates and validates the shim socket directory for
// runDir, rejecting symlinks, non-directories, or directories not owned by the
// current user with 0700 permissions on Unix.
func EnsureShimSocketDir(runDir string) (string, error) {
	dir := ShimSocketDir(runDir)
	if runtime.GOOS == "windows" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", err
		}
		return dir, nil
	}
	if err := ensureSecureDir(dir); err != nil {
		return "", err
	}
	return dir, nil
}
