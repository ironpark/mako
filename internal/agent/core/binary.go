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
)

const coreBinEnv = "MAKO_CORE_BIN"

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
	dst := filepath.Join(binDir, "mako-core-"+buildHash+exeExt())

	if existing, err := os.Stat(dst); err == nil && existing.Mode().IsRegular() && existing.Size() == st.Size() {
		return dst, buildHash, nil
	}

	if err := stageFile(realSrc, dst); err != nil {
		return "", "", err
	}
	return dst, buildHash, nil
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
