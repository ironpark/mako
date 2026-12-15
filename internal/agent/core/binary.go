package core

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

const coreBinEnv = "MAKO_CORE_BIN"

// stagedPrefix names a staged build: stagedPrefix+buildHash+exeExt().
// StableName, without the dash, names the link to the current one.
const stagedPrefix = "mako-core-"

// StableName is the base name of the build-independent link LinkStable keeps
// beside the staged builds.
func StableName() string { return "mako-core" + exeExt() }

// BinarySearch is how far PrepareBinary looks for the mako-core executable.
type BinarySearch int

const (
	// SearchOwn takes the mako-core MAKO_CORE_BIN names, else the one
	// beside the executable: the program's own core, or none.
	SearchOwn BinarySearch = iota
	// SearchInstalled takes, after those, the mako-core on PATH.
	SearchInstalled
)

// PrepareBinary locates the mako-core executable (MAKO_CORE_BIN -> adjacent to
// os.Executable() -> with SearchInstalled, exec.LookPath("mako-core")),
// computes its SHA-256 first 12 hex characters (buildHash), and stages it at
// filepath.Join(runDir, "cores", "bin", "mako-core-"+buildHash+exe). With no
// mako-core to take, the error is exec.ErrNotFound's.
func PrepareBinary(runDir string, search BinarySearch) (binPath, buildHash string, err error) {
	if runDir == "" {
		return "", "", errors.New("core: empty runDir")
	}
	exeDir := ""
	if exe, err := os.Executable(); err == nil {
		exeDir = filepath.Dir(exe)
	}
	src, err := locateBinary(os.Getenv(coreBinEnv), exeDir, search)
	if err != nil {
		return "", "", err
	}
	return PrepareBinaryFrom(runDir, src)
}

// PrepareBinaryFrom stages the mako-core executable at src into
// filepath.Join(runDir, "cores", "bin", "mako-core-"+buildHash+exe).
func PrepareBinaryFrom(runDir, src string) (binPath, buildHash string, err error) {
	if runDir == "" {
		return "", "", errors.New("core: empty runDir")
	}
	if strings.TrimSpace(src) == "" {
		return "", "", errors.New("core: empty source binary")
	}
	realSrc, err := filepath.EvalSymlinks(src)
	if err != nil {
		realSrc = src
	}
	st, err := os.Stat(realSrc)
	if err != nil {
		return "", "", fmt.Errorf("core: stat mako-core %q: %w", realSrc, err)
	}
	if !st.Mode().IsRegular() {
		return "", "", fmt.Errorf("core: mako-core %q is not a regular file", realSrc)
	}

	buildHash, err = fileSHA256Prefix12(realSrc)
	if err != nil {
		return "", "", fmt.Errorf("core: hash mako-core %q: %w", realSrc, err)
	}

	binDir := filepath.Join(filepath.Clean(runDir), "cores", "bin")
	if err := os.MkdirAll(binDir, 0o700); err != nil {
		return "", "", err
	}
	dst := filepath.Join(binDir, stagedPrefix+buildHash+exeExt())

	if existing, err := os.Stat(dst); err == nil && existing.Mode().IsRegular() && existing.Size() == st.Size() {
		return dst, buildHash, nil
	}

	if err := stageFile(realSrc, dst); err != nil {
		return "", "", err
	}
	return dst, buildHash, nil
}

// LinkStable points StableName, beside the staged build binPath, at it and
// returns the link's path. Paths written into files other programs keep (an
// agent's hook commands, a shared MCP configuration) name the link rather
// than the build, so they read the same across updates; processes that must
// stay on one build (session cores) keep binPath. The link is relative and
// swapped by rename, so a reader sees the old build or the new, never none.
// Where links cannot be made (Windows without the privilege) it fails, and
// the caller keeps binPath.
func LinkStable(binPath string) (string, error) {
	dir, target := filepath.Split(binPath)
	stable := filepath.Join(dir, StableName())
	if cur, err := os.Readlink(stable); err == nil && cur == target {
		return stable, nil
	}
	tmp, err := os.CreateTemp(dir, ".mako-core-link-*")
	if err != nil {
		return "", err
	}
	tmpPath := tmp.Name()
	_ = tmp.Close()
	_ = os.Remove(tmpPath)
	if err := os.Symlink(target, tmpPath); err != nil {
		return "", err
	}
	if err := os.Rename(tmpPath, stable); err != nil {
		_ = os.Remove(tmpPath)
		return "", err
	}
	return stable, nil
}

// StagedBuildHash returns the build hash a staged build's path names, or ""
// when binPath is not a staged build (StableName among them).
func StagedBuildHash(binPath string) string {
	base := strings.TrimSuffix(filepath.Base(binPath), ".exe")
	hash, ok := strings.CutPrefix(base, stagedPrefix)
	if !ok || len(hash) != 12 {
		return ""
	}
	for _, c := range hash {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return ""
		}
	}
	return hash
}

// IsStaged reports whether path names a staged build or the StableName link
// in the directory PrepareBinary stages into.
func IsStaged(path string) bool {
	dir, base := filepath.Split(filepath.Clean(path))
	if filepath.Base(filepath.Clean(dir)) != "bin" || filepath.Base(filepath.Dir(filepath.Clean(dir))) != "cores" {
		return false
	}
	return base == StableName() || StagedBuildHash(base) != ""
}

func locateBinary(envBin, exeDir string, search BinarySearch) (string, error) {
	if envBin != "" {
		if st, err := os.Stat(envBin); err == nil && !st.IsDir() {
			return envBin, nil
		}
		return "", fmt.Errorf("core: %s=%q is not a valid executable", coreBinEnv, envBin)
	}
	if exeDir != "" {
		candidate := filepath.Join(exeDir, "mako-core"+exeExt())
		if st, err := os.Stat(candidate); err == nil && !st.IsDir() {
			return candidate, nil
		}
	}
	if search != SearchInstalled {
		return "", fmt.Errorf("core: locate mako-core: %w", exec.ErrNotFound)
	}
	lp, err := exec.LookPath("mako-core")
	if err != nil {
		return "", fmt.Errorf("core: locate mako-core: %w", err)
	}
	return lp, nil
}

func exeExt() string {
	if runtime.GOOS == "windows" {
		return ".exe"
	}
	return ""
}

func fileSHA256Prefix12(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil))[:12], nil
}

func stageFile(src, dst string) error {
	dir := filepath.Dir(dst)
	tmpFile, err := os.CreateTemp(dir, ".mako-core-stage-*")
	if err != nil {
		return err
	}
	tmpPath := tmpFile.Name()

	// On Unix, try a hardlink first so same-FS staging avoids duplicating bytes.
	if runtime.GOOS != "windows" {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
		if err := os.Link(src, tmpPath); err == nil {
			if err := os.Rename(tmpPath, dst); err == nil {
				return nil
			}
			_ = os.Remove(tmpPath)
		}
		tmpFile, err = os.CreateTemp(dir, ".mako-core-stage-*")
		if err != nil {
			return err
		}
		tmpPath = tmpFile.Name()
	}

	cleanup := true
	defer func() {
		if cleanup {
			_ = tmpFile.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	in, err := os.Open(src)
	if err != nil {
		return err
	}
	_, copyErr := io.Copy(tmpFile, in)
	inErr := in.Close()
	if copyErr != nil {
		return copyErr
	}
	if inErr != nil {
		return inErr
	}
	if err := tmpFile.Close(); err != nil {
		return err
	}
	if err := os.Chmod(tmpPath, 0o700); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		return err
	}
	cleanup = false
	return nil
}
