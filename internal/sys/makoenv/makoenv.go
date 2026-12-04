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
		return filepath.Clean(custom), nil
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
// socket's path, a folder of this user's named after dir in /tmp on desktop
// Unix (so GUI, CLI, and non-interactive SSH clients always compute the same
// socket path regardless of $TMPDIR) or os.TempDir() on Windows/mobile.
// Only this user may enter it. Empty dir is Dir.
func RunDir(dir string) (string, error) {
	if dir == "" {
		var err error
		if dir, err = Dir(); err != nil {
			return "", err
		}
	}
	dir = filepath.Clean(dir)
	run := filepath.Join(dir, "run")
	if len(run) > maxSocketPath {
		sum := sha256.Sum256([]byte(dir))
		name := fmt.Sprintf("mako-%d-%s", os.Getuid(), hex.EncodeToString(sum[:6]))
		if runtime.GOOS == "windows" || runtime.GOOS == "android" || runtime.GOOS == "ios" {
			run = filepath.Join(os.TempDir(), name)
		} else {
			run = filepath.Join("/tmp", name)
		}
	}
	if err := os.MkdirAll(run, 0o700); err != nil {
		return "", err
	}
	fi, err := os.Lstat(run)
	if err != nil {
		return "", err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return "", fmt.Errorf("makoenv: run dir %q must be a real directory", run)
	}
	if err := verifyRunDirOwner(run, fi); err != nil {
		return "", err
	}
	// One that someone else made first is refused above; enforce private mode.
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
