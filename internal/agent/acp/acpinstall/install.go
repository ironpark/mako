// Package acpinstall downloads and atomically installs SHA-256 verified ACP
// agent binaries without pulling in terminal or driver runtime dependencies.
package acpinstall

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// DefaultMaxInstallBytes caps the maximum size of a downloaded ACP binary or
// archive (512 MiB) when InstallOptions.MaxBytes is unset.
const DefaultMaxInstallBytes int64 = 512 << 20

// maxArchiveDecompressedBytes caps the cumulative decompressed byte stream
// across all entries (including skipped entries) when reading a .tar.gz archive.
const maxArchiveDecompressedBytes int64 = 1 << 30

// ErrChecksumMismatch is returned by InstallBinary when the downloaded payload
// does not match the required SHA-256 digest.
var ErrChecksumMismatch = errors.New("acp install: sha256 checksum mismatch")

// InstallOptions configures a SHA-256 verified ACP agent binary download and
// atomic installation.
type InstallOptions struct {
	// Name is the executable base name (for example "copilot" or "goose").
	Name string
	// URL is the HTTP(S) download URL for the raw binary, .tar.gz/.tgz archive,
	// or .zip archive. Non-loopback URLs must use https:// unless
	// AllowInsecureHTTP is true.
	URL string
	// SHA256 is the mandatory 64-character hex SHA-256 digest of the downloaded
	// file (an optional "sha256:" prefix is accepted).
	SHA256 string
	// DestDir is the target installation directory when DestPath is empty.
	DestDir string
	// DestPath is the explicit destination executable path; when empty, it is
	// derived from DestDir and Name (appending ".exe" on Windows).
	DestPath string
	// ArchiveFormat optionally forces "raw", "tar.gz", or "zip"; when empty, the
	// format is detected from the URL path suffix.
	ArchiveFormat string
	// HTTPClient overrides the HTTP client used to download URL.
	HTTPClient *http.Client
	// MaxBytes caps the downloaded payload size (defaults to DefaultMaxInstallBytes).
	MaxBytes int64
	// AllowInsecureHTTP allows plain http:// downloads from non-loopback hosts.
	AllowInsecureHTTP bool
}

// InstallResult reports the verified download and installed executable
// produced by InstallBinary.
//
// For raw binary downloads, ArchiveSHA256 == BinarySHA256 == SHA256 and
// ArchiveBytes == BinaryBytes == Bytes. For .tar.gz and .zip archives,
// ArchiveSHA256 and ArchiveBytes describe the verified archive payload
// matching InstallOptions.SHA256, while BinarySHA256, BinaryBytes, and Bytes
// describe the extracted executable written to Path.
type InstallResult struct {
	Path          string `json:"path"`
	Format        string `json:"format"`
	SHA256        string `json:"sha256"`
	Bytes         int64  `json:"bytes"`
	ArchiveSHA256 string `json:"archive_sha256"`
	ArchiveBytes  int64  `json:"archive_bytes"`
	BinarySHA256  string `json:"binary_sha256"`
	BinaryBytes   int64  `json:"binary_bytes"`
}

// DefaultBinDir returns the default directory under makoDir where Mako installs
// verified ACP agent binaries.
func DefaultBinDir(makoDir string) string {
	if strings.TrimSpace(makoDir) == "" {
		return ""
	}
	return filepath.Join(makoDir, "bin")
}

// ExecutableNameForOS returns name with ".exe" appended when goos == "windows".
func ExecutableNameForOS(name, goos string) string {
	if goos == "windows" && !strings.HasSuffix(strings.ToLower(name), ".exe") {
		return name + ".exe"
	}
	return name
}

// NormalizeSHA256 validates and normalizes a 64-character hexadecimal SHA-256
// digest string, stripping an optional "sha256:" prefix.
func NormalizeSHA256(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if strings.HasPrefix(strings.ToLower(s), "sha256:") {
		s = strings.TrimSpace(s[len("sha256:"):])
	}
	if len(s) != sha256.Size*2 {
		return "", fmt.Errorf("acp install: invalid sha256 digest length %d (want %d hex chars)", len(s), sha256.Size*2)
	}
	decoded, err := hex.DecodeString(s)
	if err != nil || len(decoded) != sha256.Size {
		return "", errors.New("acp install: sha256 digest must be valid hexadecimal")
	}
	return hex.EncodeToString(decoded), nil
}

func validateDownloadURL(raw string, allowInsecure bool) (*url.URL, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme == "" || u.Host == "" {
		return nil, fmt.Errorf("acp install: invalid download URL %q", raw)
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "https":
		return u, nil
	case "http":
		if allowInsecure || isLoopbackHost(u.Hostname()) {
			return u, nil
		}
		return nil, fmt.Errorf("acp install: refusing insecure http:// URL for non-loopback host %q (use https://)", u.Hostname())
	default:
		return nil, fmt.Errorf("acp install: unsupported URL scheme %q (want https://)", u.Scheme)
	}
}

func isLoopbackHost(host string) bool {
	h := strings.TrimSpace(host)
	if strings.EqualFold(h, "localhost") {
		return true
	}
	if ip, err := netip.ParseAddr(h); err == nil {
		return ip.IsLoopback()
	}
	if stdIP := net.ParseIP(h); stdIP != nil {
		return stdIP.IsLoopback()
	}
	return false
}

func detectArchiveFormat(override string, u *url.URL) (string, error) {
	switch f := strings.ToLower(strings.TrimSpace(override)); f {
	case "":
	case "raw", "bin", "binary":
		return "raw", nil
	case "tar.gz", "tgz":
		return "tar.gz", nil
	case "zip":
		return "zip", nil
	default:
		return "", fmt.Errorf("acp install: unsupported archive format %q (want raw, tar.gz, or zip)", override)
	}
	lowerPath := strings.ToLower(u.Path)
	switch {
	case strings.HasSuffix(lowerPath, ".tar.gz"), strings.HasSuffix(lowerPath, ".tgz"):
		return "tar.gz", nil
	case strings.HasSuffix(lowerPath, ".zip"):
		return "zip", nil
	default:
		return "raw", nil
	}
}

func resolveDestPath(opts InstallOptions) (destPath, binName string, err error) {
	name := strings.TrimSpace(opts.Name)
	if name != "" && (strings.ContainsAny(name, `/\`) || name == "." || name == "..") {
		return "", "", fmt.Errorf("acp install: binary name %q must not contain path separators", name)
	}
	if dp := strings.TrimSpace(opts.DestPath); dp != "" {
		abs, aerr := filepath.Abs(dp)
		if aerr != nil {
			return "", "", fmt.Errorf("acp install: destination path: %w", aerr)
		}
		clean := filepath.Clean(abs)
		if name == "" {
			name = filepath.Base(clean)
		}
		return clean, ExecutableNameForOS(name, runtime.GOOS), nil
	}
	if name == "" {
		return "", "", errors.New("acp install: binary name or destination path is required")
	}
	destDir := strings.TrimSpace(opts.DestDir)
	if destDir == "" {
		return "", "", errors.New("acp install: destination directory is required")
	}
	absDir, aerr := filepath.Abs(destDir)
	if aerr != nil {
		return "", "", fmt.Errorf("acp install: destination directory: %w", aerr)
	}
	exe := ExecutableNameForOS(name, runtime.GOOS)
	return filepath.Join(filepath.Clean(absDir), exe), exe, nil
}

// InstallBinary downloads opts.URL, verifies its SHA-256 digest before touching
// the target path or unpacking any archive, extracts the executable when the
// payload is a .tar.gz/.tgz or .zip archive, and atomically renames the
// verified binary into place with 0755 permissions.
func InstallBinary(ctx context.Context, opts InstallOptions) (InstallResult, error) {
	wantSHA, err := NormalizeSHA256(opts.SHA256)
	if err != nil {
		return InstallResult{}, err
	}
	parsedURL, err := validateDownloadURL(opts.URL, opts.AllowInsecureHTTP)
	if err != nil {
		return InstallResult{}, err
	}
	format, err := detectArchiveFormat(opts.ArchiveFormat, parsedURL)
	if err != nil {
		return InstallResult{}, err
	}
	destPath, targetExe, err := resolveDestPath(opts)
	if err != nil {
		return InstallResult{}, err
	}

	maxBytes := opts.MaxBytes
	if maxBytes <= 0 {
		maxBytes = DefaultMaxInstallBytes
	}

	destDir := filepath.Dir(destPath)
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return InstallResult{}, fmt.Errorf("acp install: create destination directory: %w", err)
	}

	baseClient := opts.HTTPClient
	if baseClient == nil {
		baseClient = &http.Client{Timeout: 5 * time.Minute}
	}
	clientCopy := *baseClient
	prevRedirect := baseClient.CheckRedirect
	clientCopy.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("acp install: stopped after 10 redirects")
		}
		if _, uerr := validateDownloadURL(req.URL.String(), opts.AllowInsecureHTTP); uerr != nil {
			return uerr
		}
		if prevRedirect != nil {
			return prevRedirect(req, via)
		}
		return nil
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, parsedURL.String(), nil)
	if err != nil {
		return InstallResult{}, fmt.Errorf("acp install: build request: %w", err)
	}
	resp, err := clientCopy.Do(req)
	if err != nil {
		return InstallResult{}, fmt.Errorf("acp install: download %s: %w", parsedURL.Redacted(), err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return InstallResult{}, fmt.Errorf("acp install: download %s returned HTTP %d", parsedURL.Redacted(), resp.StatusCode)
	}

	dlTmp, err := os.CreateTemp(destDir, ".acp-download-*")
	if err != nil {
		return InstallResult{}, fmt.Errorf("acp install: create temp file: %w", err)
	}
	dlPath := dlTmp.Name()
	keepDL := false
	defer func() {
		if dlTmp != nil {
			_ = dlTmp.Close()
		}
		if !keepDL {
			_ = os.Remove(dlPath)
		}
	}()

	hasher := sha256.New()
	limited := io.LimitReader(resp.Body, maxBytes+1)
	written, copyErr := io.Copy(io.MultiWriter(dlTmp, hasher), limited)
	if copyErr != nil {
		return InstallResult{}, fmt.Errorf("acp install: read payload: %w", copyErr)
	}
	if written > maxBytes {
		return InstallResult{}, fmt.Errorf("acp install: payload exceeds maximum size (%d bytes)", maxBytes)
	}

	gotSHA := hex.EncodeToString(hasher.Sum(nil))
	if subtle.ConstantTimeCompare([]byte(gotSHA), []byte(wantSHA)) != 1 {
		return InstallResult{}, fmt.Errorf("%w: got %s, want %s", ErrChecksumMismatch, gotSHA, wantSHA)
	}

	if format == "raw" {
		if err := finalizeExecutableTemp(dlTmp, destPath); err != nil {
			dlTmp = nil
			return InstallResult{}, err
		}
		dlTmp = nil
		keepDL = true
		return InstallResult{
			Path:          destPath,
			Format:        format,
			SHA256:        gotSHA,
			Bytes:         written,
			ArchiveSHA256: gotSHA,
			ArchiveBytes:  written,
			BinarySHA256:  gotSHA,
			BinaryBytes:   written,
		}, nil
	}

	if err := dlTmp.Close(); err != nil {
		dlTmp = nil
		return InstallResult{}, fmt.Errorf("acp install: close archive temp: %w", err)
	}
	dlTmp = nil

	stageTmp, err := os.CreateTemp(destDir, ".acp-stage-*")
	if err != nil {
		return InstallResult{}, fmt.Errorf("acp install: create staging file: %w", err)
	}
	stagePath := stageTmp.Name()
	keepStage := false
	defer func() {
		if stageTmp != nil {
			_ = stageTmp.Close()
		}
		if !keepStage {
			_ = os.Remove(stagePath)
		}
	}()

	var (
		extractedBytes int64
		binarySHA      string
	)
	switch format {
	case "tar.gz":
		extractedBytes, binarySHA, err = extractBinaryFromTarGz(dlPath, targetExe, maxBytes, stageTmp)
	case "zip":
		extractedBytes, binarySHA, err = extractBinaryFromZip(dlPath, targetExe, maxBytes, stageTmp)
	default:
		err = fmt.Errorf("acp install: unsupported archive format %q", format)
	}
	if err != nil {
		return InstallResult{}, err
	}

	if err := finalizeExecutableTemp(stageTmp, destPath); err != nil {
		stageTmp = nil
		return InstallResult{}, err
	}
	stageTmp = nil
	keepStage = true

	return InstallResult{
		Path:          destPath,
		Format:        format,
		SHA256:        gotSHA,
		Bytes:         extractedBytes,
		ArchiveSHA256: gotSHA,
		ArchiveBytes:  written,
		BinarySHA256:  binarySHA,
		BinaryBytes:   extractedBytes,
	}, nil
}

func finalizeExecutableTemp(f *os.File, destPath string) error {
	tmpPath := f.Name()
	if runtime.GOOS != "windows" {
		if err := f.Chmod(0o755); err != nil {
			_ = f.Close()
			return fmt.Errorf("acp install: chmod executable: %w", err)
		}
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("acp install: sync executable: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("acp install: close executable: %w", err)
	}
	if err := os.Rename(tmpPath, destPath); err != nil {
		return fmt.Errorf("acp install: atomic install %s: %w", destPath, err)
	}
	return nil
}

func matchesArchiveBinaryName(entryName, targetExe string) bool {
	cleaned := path.Clean(strings.ReplaceAll(strings.TrimSpace(entryName), `\`, "/"))
	if cleaned == "." || cleaned == "/" || strings.HasPrefix(cleaned, "../") {
		return false
	}
	base := path.Base(cleaned)
	if base == targetExe {
		return true
	}
	if runtime.GOOS == "windows" && strings.EqualFold(base, targetExe) {
		return true
	}
	return false
}

// scoreArchiveCandidate ranks archive entries whose basename matches targetExe
// so executable binaries (e.g. bin/copilot with 0755) win over non-executable
// shell completions or docs sharing the same basename (e.g. completions/copilot).
func scoreArchiveCandidate(entryName string, mode os.FileMode) int {
	cleaned := path.Clean(strings.ReplaceAll(strings.TrimSpace(entryName), `\`, "/"))
	segs := strings.Split(strings.ToLower(strings.TrimPrefix(cleaned, "/")), "/")
	score := 0
	if mode.Perm()&0o111 != 0 {
		score += 100
	}
	if len(segs) >= 2 && segs[len(segs)-2] == "bin" {
		score += 50
	}
	if len(segs) <= 2 {
		score += 20
	}
	for _, dir := range segs[:max(len(segs)-1, 0)] {
		switch dir {
		case "completions", "completion", "bash-completion", "bash_completion.d",
			"zsh", "fish", "man", "doc", "docs", "share", "examples", "example",
			"test", "tests", "contrib":
			score -= 200
		}
	}
	return score
}

func archiveDecompressedLimit(maxBytes int64) int64 {
	if maxBytes <= 0 || maxBytes >= maxArchiveDecompressedBytes/4 {
		return maxArchiveDecompressedBytes
	}
	return maxBytes * 4
}

func extractBinaryFromTarGz(archivePath, targetExe string, maxBytes int64, dst *os.File) (int64, string, error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return 0, "", fmt.Errorf("acp install: open tar.gz: %w", err)
	}
	defer f.Close()

	gz, err := gzip.NewReader(f)
	if err != nil {
		return 0, "", fmt.Errorf("acp install: gunzip archive: %w", err)
	}
	defer gz.Close()

	decompLimit := archiveDecompressedLimit(maxBytes)
	limitedGZ := &io.LimitedReader{R: gz, N: decompLimit + 1}
	tr := tar.NewReader(limitedGZ)

	var (
		found     bool
		bestScore int
		bestBytes int64
		bestSHA   string
	)
	for {
		hdr, err := tr.Next()
		if limitedGZ.N <= 0 {
			return 0, "", fmt.Errorf("acp install: decompressed tar.gz stream exceeds %d bytes", decompLimit)
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return 0, "", fmt.Errorf("acp install: read tar entry: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg || !hdr.FileInfo().Mode().IsRegular() {
			continue
		}
		if !matchesArchiveBinaryName(hdr.Name, targetExe) {
			continue
		}
		score := scoreArchiveCandidate(hdr.Name, hdr.FileInfo().Mode())
		if found && score <= bestScore {
			continue
		}
		if _, err := dst.Seek(0, io.SeekStart); err != nil {
			return 0, "", fmt.Errorf("acp install: rewind staging file: %w", err)
		}
		if err := dst.Truncate(0); err != nil {
			return 0, "", fmt.Errorf("acp install: truncate staging file: %w", err)
		}
		binHasher := sha256.New()
		n, copyErr := io.Copy(io.MultiWriter(dst, binHasher), io.LimitReader(tr, maxBytes+1))
		if limitedGZ.N <= 0 {
			return 0, "", fmt.Errorf("acp install: decompressed tar.gz stream exceeds %d bytes", decompLimit)
		}
		if copyErr != nil {
			return 0, "", fmt.Errorf("acp install: extract %s: %w", targetExe, copyErr)
		}
		if n > maxBytes {
			return 0, "", fmt.Errorf("acp install: extracted binary %s exceeds %d bytes", targetExe, maxBytes)
		}
		found = true
		bestScore = score
		bestBytes = n
		bestSHA = hex.EncodeToString(binHasher.Sum(nil))
	}
	if !found {
		return 0, "", fmt.Errorf("acp install: executable %q not found in tar.gz archive", targetExe)
	}
	return bestBytes, bestSHA, nil
}

func extractBinaryFromZip(archivePath, targetExe string, maxBytes int64, dst io.Writer) (int64, string, error) {
	zr, err := zip.OpenReader(archivePath)
	if err != nil {
		return 0, "", fmt.Errorf("acp install: open zip: %w", err)
	}
	defer zr.Close()

	var (
		bestFile  *zip.File
		bestScore int
	)
	for _, zf := range zr.File {
		if !zf.Mode().IsRegular() {
			continue
		}
		if !matchesArchiveBinaryName(zf.Name, targetExe) {
			continue
		}
		score := scoreArchiveCandidate(zf.Name, zf.Mode())
		if bestFile == nil || score > bestScore {
			bestFile = zf
			bestScore = score
		}
	}
	if bestFile == nil {
		return 0, "", fmt.Errorf("acp install: executable %q not found in zip archive", targetExe)
	}

	rc, err := bestFile.Open()
	if err != nil {
		return 0, "", fmt.Errorf("acp install: open zip entry %s: %w", bestFile.Name, err)
	}
	binHasher := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(dst, binHasher), io.LimitReader(rc, maxBytes+1))
	_ = rc.Close()
	if copyErr != nil {
		return 0, "", fmt.Errorf("acp install: extract %s: %w", targetExe, copyErr)
	}
	if n > maxBytes {
		return 0, "", fmt.Errorf("acp install: extracted binary %s exceeds %d bytes", targetExe, maxBytes)
	}
	return n, hex.EncodeToString(binHasher.Sum(nil)), nil
}
