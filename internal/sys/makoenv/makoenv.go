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
	"strings"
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

// maxSessionSSHAgentSocketBytes caps per-session dynamic SSH-agent socket paths
// inside run/sa before falling back to a short user-owned /tmp directory.
const maxSessionSSHAgentSocketBytes = 96

// SessionSSHAgentDir returns the directory holding per-session dynamic
// SSH-agent Unix sockets for runDir, falling back to a short user-owned /tmp
// path whenever runDir would push socket paths near the 104-byte sun_path limit.
func SessionSSHAgentDir(runDir string) string {
	cleanRun := filepath.Clean(runDir)
	inRun := filepath.Join(cleanRun, "sa")
	if runtime.GOOS == "windows" {
		return inRun
	}
	sample := filepath.Join(inRun, "sa-0123456789abcdef0123.sock")
	if len(sample) <= maxSessionSSHAgentSocketBytes {
		return inRun
	}
	sum := sha256.Sum256([]byte(cleanRun))
	return filepath.Join("/tmp", fmt.Sprintf("mako-sa-%d-%s", os.Getuid(), hex.EncodeToString(sum[:3])))
}

// IsMakoSSHAgentSocket reports whether sockPath points to a Mako-managed
// per-session dynamic SSH-agent proxy socket (sa-*.sock under SessionSSHAgentDir)
// or sandbox filtered SSH-agent proxy socket (ssh-agent.sock under RunDir),
// checking both lexical paths and symlink-resolved paths. When dir is empty,
// the active MAKO_HOME / default config directory is checked in addition to
// structural Mako proxy directory patterns.
func IsMakoSSHAgentSocket(sockPath, dir string) bool {
	raw := strings.TrimSpace(sockPath)
	if raw == "" {
		return false
	}
	cleanSock := filepath.Clean(raw)
	if cleanSock == "" || cleanSock == "." {
		return false
	}
	canonSock := canonicalizeWithMissingTail(cleanSock)

	var candidateDirs []string
	if d := strings.TrimSpace(dir); d != "" {
		candidateDirs = append(candidateDirs, filepath.Clean(d))
	}
	if activeDir := readOnlyDir(); activeDir != "" {
		cleanActive := filepath.Clean(activeDir)
		if len(candidateDirs) == 0 || candidateDirs[0] != cleanActive {
			candidateDirs = append(candidateDirs, cleanActive)
		}
	}

	var runDirs []string
	addRunDir := func(r string) {
		if r == "" {
			return
		}
		cr := filepath.Clean(r)
		for _, existing := range runDirs {
			if sameMakoPath(existing, cr) {
				return
			}
		}
		runDirs = append(runDirs, cr)
	}
	for _, d := range candidateDirs {
		if r, err := RunDirPath(d); err == nil {
			addRunDir(r)
		}
		addRunDir(LegacyRunDir(d))
	}

	for _, r := range runDirs {
		saDir := SessionSSHAgentDir(r)
		canonSADir := canonicalizeWithMissingTail(saDir)
		if withinMakoDir(cleanSock, saDir) ||
			withinMakoDir(canonSock, canonSADir) ||
			withinMakoDir(cleanSock, canonSADir) ||
			withinMakoDir(canonSock, saDir) {
			return true
		}
		proxyFile := filepath.Join(r, "ssh-agent.sock")
		canonProxy := canonicalizeWithMissingTail(proxyFile)
		if sameMakoPath(cleanSock, proxyFile) ||
			sameMakoPath(canonSock, canonProxy) ||
			sameMakoPath(cleanSock, canonProxy) ||
			sameMakoPath(canonSock, proxyFile) {
			return true
		}
	}

	for _, p := range []string{cleanSock, canonSock} {
		if matchesMakoSSHAgentLayout(p) {
			return true
		}
	}
	return false
}

func readOnlyDir() string {
	if custom := os.Getenv(EnvHome); custom != "" {
		if !filepath.IsAbs(custom) {
			if abs, err := filepath.Abs(custom); err == nil {
				return abs
			}
		}
		return filepath.Clean(custom)
	}
	base, err := os.UserConfigDir()
	if err != nil || base == "" {
		return ""
	}
	return filepath.Join(base, "mako")
}

// CanonicalizePathWithMissingTail resolves existing prefixes and dangling
// symlinks along p while preserving any trailing non-existent path components.
func CanonicalizePathWithMissingTail(p string) string {
	clean := filepath.Clean(strings.TrimSpace(p))
	if clean == "" || clean == "." {
		return ""
	}
	return canonicalizeWithMissingTail(clean)
}

func canonicalizeWithMissingTail(clean string) string {
	if clean == "" || clean == "." {
		return ""
	}
	cur := filepath.Clean(clean)
	var tail []string
	const maxSymlinkHops = 40
	hops := 0
	for {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil && resolved != "" {
			out := filepath.Clean(resolved)
			for i := len(tail) - 1; i >= 0; i-- {
				out = filepath.Join(out, tail[i])
			}
			return filepath.Clean(out)
		}
		if hops < maxSymlinkHops {
			if target, err := os.Readlink(cur); err == nil && target != "" {
				hops++
				if !filepath.IsAbs(target) {
					target = filepath.Join(filepath.Dir(cur), target)
				}
				rebuilt := filepath.Clean(target)
				for i := len(tail) - 1; i >= 0; i-- {
					rebuilt = filepath.Join(rebuilt, tail[i])
				}
				cur = filepath.Clean(rebuilt)
				tail = tail[:0]
				continue
			}
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			out := cur
			for i := len(tail) - 1; i >= 0; i-- {
				out = filepath.Join(out, tail[i])
			}
			return filepath.Clean(out)
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
}

func sameMakoPath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return false
}

func withinMakoDir(child, parent string) bool {
	if child == "" || parent == "" {
		return false
	}
	check := func(c, p string) bool {
		rel, err := filepath.Rel(p, c)
		return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
	}
	if check(child, parent) {
		return true
	}
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		return check(strings.ToLower(child), strings.ToLower(parent))
	}
	return false
}

func matchesMakoSSHAgentLayout(p string) bool {
	base := strings.ToLower(filepath.Base(p))
	parentDir := filepath.Dir(p)
	parentBase := strings.ToLower(filepath.Base(parentDir))
	if strings.HasPrefix(base, "sa-") && strings.HasSuffix(base, ".sock") && len(base) > len("sa-.sock") {
		if strings.HasPrefix(parentBase, "mako-sa-") {
			return true
		}
		if parentBase == "sa" {
			grandBase := strings.ToLower(filepath.Base(filepath.Dir(parentDir)))
			if grandBase == "run" || strings.HasPrefix(grandBase, "mako-") {
				return true
			}
		}
	}
	if base == "ssh-agent.sock" && strings.HasPrefix(parentBase, "mako-") {
		return true
	}
	return false
}
