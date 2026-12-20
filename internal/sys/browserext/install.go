package browserext

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

const (
	maxExtractFiles = 5000
	maxExtractBytes = 256 << 20 // 256 MiB
)

// InstalledExtension describes an extension ready to be registered in gui.json
// and loaded into ggui's WebExtension profile.
type InstalledExtension struct {
	ID       string
	Path     string
	Manifest ManifestInfo
	Managed  bool
}

// InstallFromPath validates srcPath (an unpacked directory or .zip/.xpi/.crx
// archive) and prepares it for Mako's WebView.
//
// When srcPath is a directory and copyDir is false, the directory is linked
// in-place (Managed=false) so extension developers can edit and reload it.
// When srcPath is an archive or copyDir is true, the extension is extracted or
// copied safely into storeDir/<id>/ (Managed=true) so browser auto-updates
// never break the loaded path.
func InstallFromPath(storeDir, srcPath string, copyDir bool, preferredID string) (InstalledExtension, error) {
	srcPath = filepath.Clean(strings.TrimSpace(srcPath))
	if srcPath == "" {
		return InstalledExtension{}, errors.New("empty extension path")
	}
	manifest, err := InspectPath(srcPath)
	if err != nil {
		return InstalledExtension{}, err
	}
	st, err := os.Stat(srcPath)
	if err != nil {
		return InstalledExtension{}, err
	}

	id := sanitizeExtensionID(preferredID)
	if id == "" {
		id = deriveExtensionID(manifest.Name, srcPath)
	}

	if st.IsDir() && !copyDir {
		abs, err := filepath.Abs(srcPath)
		if err != nil {
			abs = srcPath
		}
		return InstalledExtension{
			ID:       id,
			Path:     abs,
			Manifest: manifest,
			Managed:  false,
		}, nil
	}

	if strings.TrimSpace(storeDir) == "" {
		return InstalledExtension{}, errors.New("extension storage directory is unavailable")
	}
	if err := os.MkdirAll(storeDir, 0o700); err != nil {
		return InstalledExtension{}, err
	}
	dstDir := filepath.Join(storeDir, id)
	tmpDir, err := os.MkdirTemp(storeDir, ".install-*")
	if err != nil {
		return InstalledExtension{}, err
	}
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.RemoveAll(tmpDir)
		}
	}()

	if st.IsDir() {
		if err := copyDirSafe(srcPath, tmpDir); err != nil {
			return InstalledExtension{}, err
		}
	} else {
		if err := extractArchiveSafe(srcPath, tmpDir); err != nil {
			return InstalledExtension{}, err
		}
	}

	// Atomically replace any previous managed install with the same ID.
	_ = os.RemoveAll(dstDir)
	if err := os.Rename(tmpDir, dstDir); err != nil {
		return InstalledExtension{}, err
	}
	cleanupTmp = false

	return InstalledExtension{
		ID:       id,
		Path:     dstDir,
		Manifest: manifest,
		Managed:  true,
	}, nil
}

// RemoveManaged deletes extPath only if it resides strictly inside storeDir.
func RemoveManaged(storeDir, extPath string) error {
	if strings.TrimSpace(storeDir) == "" || strings.TrimSpace(extPath) == "" {
		return nil
	}
	absStore, err := filepath.Abs(storeDir)
	if err != nil {
		return err
	}
	absTarget, err := filepath.Abs(extPath)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(absStore, absTarget)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
		return nil
	}
	return os.RemoveAll(absTarget)
}

func sanitizeExtensionID(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	var b strings.Builder
	for _, r := range raw {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.':
			b.WriteRune(r)
		case r == '@' || r == ' ':
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), ".-")
	if len(out) > 64 {
		out = out[:64]
	}
	return out
}

func deriveExtensionID(name, srcPath string) string {
	slug := sanitizeExtensionID(strings.ToLower(name))
	sum := sha256.Sum256([]byte(srcPath))
	suffix := hex.EncodeToString(sum[:4])
	if slug == "" {
		return "ext-" + suffix
	}
	if len(slug) > 40 {
		slug = slug[:40]
	}
	return slug + "-" + suffix
}

func extractArchiveSafe(archivePath, dstDir string) error {
	zr, cleanup, err := openExtensionZip(archivePath)
	if err != nil {
		return err
	}
	defer cleanup()

	prefix, manifestFile := findManifestInZip(zr)
	if manifestFile == nil {
		return errors.New("manifest.json not found in extension archive")
	}

	absDst, err := filepath.Abs(dstDir)
	if err != nil {
		return err
	}
	var (
		fileCount int
		totalSize int64
	)
	for _, f := range zr.File {
		name := strings.TrimPrefix(filepath.ToSlash(f.Name), "./")
		if prefix != "" {
			if !strings.HasPrefix(name, prefix) {
				continue
			}
			name = strings.TrimPrefix(name, prefix)
		}
		if name == "" || strings.HasPrefix(name, "__MACOSX/") {
			continue
		}
		// Reject symlinks and zip-slip traversal paths.
		if f.Mode()&os.ModeSymlink != 0 {
			continue
		}
		cleanRel := filepath.Clean(filepath.FromSlash(name))
		if cleanRel == "." || cleanRel == ".." || strings.HasPrefix(cleanRel, ".."+string(os.PathSeparator)) || filepath.IsAbs(cleanRel) {
			return fmt.Errorf("unsafe path in extension archive: %q", f.Name)
		}
		target := filepath.Join(absDst, cleanRel)
		relCheck, err := filepath.Rel(absDst, target)
		if err != nil || strings.HasPrefix(relCheck, "..") {
			return fmt.Errorf("unsafe path in extension archive: %q", f.Name)
		}

		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0o700); err != nil {
				return err
			}
			continue
		}

		fileCount++
		if fileCount > maxExtractFiles {
			return errors.New("extension archive contains too many files")
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return err
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			_ = rc.Close()
			return err
		}
		rem := maxExtractBytes - totalSize
		if rem < 0 {
			rem = 0
		}
		n, copyErr := io.Copy(out, io.LimitReader(rc, rem+1))
		_ = rc.Close()
		closeErr := out.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeErr != nil {
			return closeErr
		}
		totalSize += n
		if totalSize > maxExtractBytes {
			return errors.New("extension archive exceeds maximum extracted size")
		}
	}
	return nil
}

func copyDirSafe(srcDir, dstDir string) error {
	var (
		fileCount int
		totalSize int64
	)
	return filepath.WalkDir(srcDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		rel, err := filepath.Rel(srcDir, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		target := filepath.Join(dstDir, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		fileCount++
		if fileCount > maxExtractFiles {
			return errors.New("extension directory contains too many files")
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		defer in.Close()
		if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
			return err
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
		if err != nil {
			return err
		}
		rem := maxExtractBytes - totalSize
		if rem < 0 {
			rem = 0
		}
		n, copyErr := io.Copy(out, io.LimitReader(in, rem+1))
		closeErr := out.Close()
		if copyErr != nil {
			return copyErr
		}
		if closeErr != nil {
			return closeErr
		}
		totalSize += n
		if totalSize > maxExtractBytes {
			return errors.New("extension directory exceeds maximum copy size")
		}
		return nil
	})
}
