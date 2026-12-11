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
		if !filepath.IsAbs(custom) {
			if abs, err := filepath.Abs(custom); err == nil {
				return abs, nil
			}
		}
		return filepath.Clean(custom), nil
	}
	return DefaultDir()
}

// DefaultDir is the configuration directory when MAKO_HOME names none.
func DefaultDir() (string, error) {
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

// RunDirPath returns the path of the daemon's runtime directory for dir
// without creating or modifying any directories on disk. Empty dir is Dir.
func RunDirPath(dir string) (string, error) {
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
	return run, nil
}

// RunDir is where the daemon whose configuration directory is dir keeps
// what lives as long as it runs: its sockets and its sessions' MCP
// configurations. It is run in dir, or where that is too long for a
// socket's path, a folder of this user's named after dir in /tmp on desktop
// Unix (so GUI, CLI, and non-interactive SSH clients always compute the same
// socket path regardless of $TMPDIR) or os.TempDir() on Windows/mobile.
// Only this user may enter it. Empty dir is Dir.
func RunDir(dir string) (string, error) {
	run, err := RunDirPath(dir)
	if err != nil {
		return "", err
	}
	if err := ensureSecureDir(run, "run dir"); err != nil {
		return "", err
	}
	return run, nil
}

// LegacyRunDir returns the pre-unification $TMPDIR fallback run directory for
// dir when a desktop Unix host previously stored sockets/cores under os.TempDir()
// instead of /tmp. It returns "" when dir does not need a fallback, when
// os.TempDir() is already /tmp, or when the legacy path would have exceeded
// maxSocketPath (in which case previous versions already used /tmp).
func LegacyRunDir(dir string) string {
	if runtime.GOOS == "windows" || runtime.GOOS == "android" || runtime.GOOS == "ios" {
		return ""
	}
	if dir == "" {
		var err error
		if dir, err = Dir(); err != nil {
			return ""
		}
	}
	dir = filepath.Clean(dir)
	if len(filepath.Join(dir, "run")) <= maxSocketPath {
		return ""
	}
	tmp := filepath.Clean(os.TempDir())
	if tmp == "/tmp" || tmp == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(dir))
	name := fmt.Sprintf("mako-%d-%s", os.Getuid(), hex.EncodeToString(sum[:6]))
	legacy := filepath.Join(tmp, name)
	if len(legacy) > maxSocketPath {
		return ""
	}
	return legacy
}

// IsSecureExistingDir reports whether dir already exists as a real directory
// (not a symlink) owned by the current user on Unix. It never creates dir.
func IsSecureExistingDir(dir string) bool {
	if dir == "" {
		return false
	}
	return isSecureExistingDir(dir)
}

// SocketPathFor returns the daemon socket path for dir without creating any
// directories on disk. Empty dir is Dir.
func SocketPathFor(dir string) (string, error) {
	run, err := RunDirPath(dir)
	if err != nil {
		return "", err
	}
	return filepath.Join(run, "daemon.sock"), nil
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

// maxCoreSocketBytes is the maximum path length (including a 32-hex ".sock"
// filename) permitted inside run/cores before falling back to a short
// user-owned /tmp directory on Unix.
const maxCoreSocketBytes = 96

// CoreSocketDir returns the directory where per-core Unix domain sockets live
// for runDir: filepath.Join(runDir, "cores") when a 32-hex socket path fits
// within 96 bytes (or on Windows where Named Pipes are used), otherwise a short
// user-scoped fallback "/tmp/mako-c-<uid>-<sha256(runDir)[:6]>".
func CoreSocketDir(runDir string) string {
	cleanRun := filepath.Clean(runDir)
	coresDir := filepath.Join(cleanRun, "cores")
	if runtime.GOOS == "windows" {
		return coresDir
	}
	sample := filepath.Join(coresDir, "0123456789abcdef0123456789abcdef.sock")
	if len(sample) <= maxCoreSocketBytes {
		return coresDir
	}
	sum := sha256.Sum256([]byte(cleanRun))
	return filepath.Join("/tmp", fmt.Sprintf("mako-c-%d-%s", os.Getuid(), hex.EncodeToString(sum[:3])))
}

// EnsureCoreSocketDir creates and validates the core socket directory for
// runDir, rejecting symlinks, non-directories, or directories not owned by the
// current user with 0700 permissions on Unix.
func EnsureCoreSocketDir(runDir string) (string, error) {
	dir := CoreSocketDir(runDir)
	if runtime.GOOS == "windows" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return "", err
		}
		return dir, nil
	}
	if err := ensureSecureDir(dir, "core socket dir"); err != nil {
		return "", err
	}
	return dir, nil
}
