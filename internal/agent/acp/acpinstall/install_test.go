package acpinstall

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

type testTarEntry struct {
	name     string
	typeflag byte
	mode     int64
	body     []byte
	linkname string
}

func buildTarGzEntries(t *testing.T, entries []testTarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		tf := e.typeflag
		if tf == 0 {
			tf = tar.TypeReg
		}
		mode := e.mode
		if mode == 0 {
			mode = 0o755
		}
		hdr := &tar.Header{
			Name:     e.name,
			Typeflag: tf,
			Mode:     mode,
			Size:     int64(len(e.body)),
			Linkname: e.linkname,
		}
		if tf != tar.TypeReg {
			hdr.Size = 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if tf == tar.TypeReg && len(e.body) > 0 {
			if _, err := tw.Write(e.body); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type testZipEntry struct {
	name string
	mode os.FileMode
	body []byte
}

func buildZipEntries(t *testing.T, entries []testZipEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		hdr := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		if e.mode != 0 {
			hdr.SetMode(e.mode)
		} else {
			hdr.SetMode(0o755)
		}
		w, err := zw.CreateHeader(hdr)
		if err != nil {
			t.Fatal(err)
		}
		if len(e.body) > 0 {
			if _, err := w.Write(e.body); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func assertNoTempFiles(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".acp-") {
			t.Fatalf("leaked partial/temp file in %s: %s", dir, e.Name())
		}
	}
}

func TestInstallBinaryValidSHA256AndArchives(t *testing.T) {
	rawBin := []byte("#!/bin/sh\necho copilot-acp-1.0\n")
	exeName := ExecutableNameForOS("copilot", runtime.GOOS)
	tarGz := buildTarGzEntries(t, []testTarEntry{{name: "copilot-v1.0/" + exeName, mode: 0o755, body: rawBin}})
	zipData := buildZipEntries(t, []testZipEntry{{name: "release/" + exeName, mode: 0o755, body: rawBin}})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/copilot":
			_, _ = w.Write(rawBin)
		case "/copilot.tar.gz":
			_, _ = w.Write(tarGz)
		case "/copilot.zip":
			_, _ = w.Write(zipData)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// 1. Raw binary atomic install with "sha256:" prefix and uppercase hex.
	t.Run("raw_binary", func(t *testing.T) {
		destDir := t.TempDir()
		res, err := InstallBinary(t.Context(), InstallOptions{
			Name:    "copilot",
			URL:     srv.URL + "/copilot",
			SHA256:  "SHA256:" + strings.ToUpper(sha256Hex(rawBin)),
			DestDir: destDir,
		})
		if err != nil {
			t.Fatalf("InstallBinary(raw): %v", err)
		}
		wantPath := filepath.Join(destDir, exeName)
		wantSHA := sha256Hex(rawBin)
		if res.Path != wantPath || res.SHA256 != wantSHA || res.ArchiveSHA256 != wantSHA || res.BinarySHA256 != wantSHA ||
			res.Bytes != int64(len(rawBin)) || res.ArchiveBytes != int64(len(rawBin)) || res.BinaryBytes != int64(len(rawBin)) {
			t.Fatalf("unexpected InstallResult: %+v", res)
		}
		got, err := os.ReadFile(res.Path)
		if err != nil || !bytes.Equal(got, rawBin) {
			t.Fatalf("installed contents mismatch: err=%v got=%q", err, got)
		}
		if runtime.GOOS != "windows" {
			fi, err := os.Stat(res.Path)
			if err != nil || fi.Mode().Perm()&0o111 == 0 {
				t.Fatalf("installed file not executable: %v", fi)
			}
		}
		assertNoTempFiles(t, destDir)
	})

	// 2. .tar.gz archive verified BEFORE unpack + reports distinct archive and binary digests/sizes.
	t.Run("tar_gz_archive", func(t *testing.T) {
		destDir := t.TempDir()
		res, err := InstallBinary(t.Context(), InstallOptions{
			Name:    "copilot",
			URL:     srv.URL + "/copilot.tar.gz",
			SHA256:  sha256Hex(tarGz),
			DestDir: destDir,
		})
		if err != nil {
			t.Fatalf("InstallBinary(tar.gz): %v", err)
		}
		if res.ArchiveSHA256 != sha256Hex(tarGz) || res.ArchiveBytes != int64(len(tarGz)) ||
			res.BinarySHA256 != sha256Hex(rawBin) || res.BinaryBytes != int64(len(rawBin)) {
			t.Fatalf("unexpected archive/binary metadata: %+v", res)
		}
		got, err := os.ReadFile(res.Path)
		if err != nil || !bytes.Equal(got, rawBin) {
			t.Fatalf("extracted tar.gz contents mismatch: err=%v got=%q", err, got)
		}
		assertNoTempFiles(t, destDir)
	})

	// 3. .zip archive verified BEFORE unpack + reports distinct archive and binary digests/sizes.
	t.Run("zip_archive", func(t *testing.T) {
		destDir := t.TempDir()
		res, err := InstallBinary(t.Context(), InstallOptions{
			Name:    "copilot",
			URL:     srv.URL + "/copilot.zip",
			SHA256:  sha256Hex(zipData),
			DestDir: destDir,
		})
		if err != nil {
			t.Fatalf("InstallBinary(zip): %v", err)
		}
		if res.ArchiveSHA256 != sha256Hex(zipData) || res.ArchiveBytes != int64(len(zipData)) ||
			res.BinarySHA256 != sha256Hex(rawBin) || res.BinaryBytes != int64(len(rawBin)) {
			t.Fatalf("unexpected archive/binary metadata: %+v", res)
		}
		got, err := os.ReadFile(res.Path)
		if err != nil || !bytes.Equal(got, rawBin) {
			t.Fatalf("extracted zip contents mismatch: err=%v got=%q", err, got)
		}
		assertNoTempFiles(t, destDir)
	})
}

func TestInstallBinaryRejectsChecksumMismatchWithoutPartialFiles(t *testing.T) {
	tampered := []byte("tampered-payload-bytes")
	wrongSHA := strings.Repeat("a", 64)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(tampered)
	}))
	defer srv.Close()

	t.Run("clean_dir_no_partial_files", func(t *testing.T) {
		destDir := t.TempDir()
		_, err := InstallBinary(t.Context(), InstallOptions{
			Name:    "copilot",
			URL:     srv.URL + "/copilot",
			SHA256:  wrongSHA,
			DestDir: destDir,
		})
		if !errors.Is(err, ErrChecksumMismatch) {
			t.Fatalf("InstallBinary err = %v, want ErrChecksumMismatch", err)
		}
		entries, rerr := os.ReadDir(destDir)
		if rerr != nil {
			t.Fatal(rerr)
		}
		if len(entries) != 0 {
			t.Fatalf("expected empty destination directory on checksum mismatch, found %d entries", len(entries))
		}
	})

	t.Run("preserves_existing_binary_and_leaves_no_temp", func(t *testing.T) {
		destDir := t.TempDir()
		existingPath := filepath.Join(destDir, ExecutableNameForOS("copilot", runtime.GOOS))
		prevContent := []byte("known-good-existing-binary")
		if err := os.WriteFile(existingPath, prevContent, 0o755); err != nil {
			t.Fatal(err)
		}
		_, err := InstallBinary(t.Context(), InstallOptions{
			Name:    "copilot",
			URL:     srv.URL + "/copilot.tar.gz",
			SHA256:  wrongSHA,
			DestDir: destDir,
		})
		if !errors.Is(err, ErrChecksumMismatch) {
			t.Fatalf("InstallBinary(archive mismatch) err = %v, want ErrChecksumMismatch", err)
		}
		got, err := os.ReadFile(existingPath)
		if err != nil || !bytes.Equal(got, prevContent) {
			t.Fatalf("existing binary modified after checksum mismatch: err=%v got=%q", err, got)
		}
		assertNoTempFiles(t, destDir)
	})

	t.Run("validation_guards", func(t *testing.T) {
		destDir := t.TempDir()
		if _, err := InstallBinary(t.Context(), InstallOptions{
			Name:    "copilot",
			URL:     "http://example.com/copilot",
			SHA256:  wrongSHA,
			DestDir: destDir,
		}); err == nil {
			t.Fatal("expected non-loopback http:// URL to be rejected")
		}
		if _, err := InstallBinary(t.Context(), InstallOptions{
			Name:    "copilot",
			URL:     srv.URL + "/copilot",
			SHA256:  "not-hex",
			DestDir: destDir,
		}); err == nil {
			t.Fatal("expected invalid SHA-256 digest to be rejected")
		}
		if _, err := InstallBinary(t.Context(), InstallOptions{
			Name:     "copilot",
			URL:      srv.URL + "/copilot",
			SHA256:   sha256Hex(tampered),
			DestDir:  destDir,
			MaxBytes: 4,
		}); err == nil {
			t.Fatal("expected MaxBytes overflow to be rejected")
		}
		assertNoTempFiles(t, destDir)
	})
}

func TestInstallBinarySecurityAndArchiveEdgeCases(t *testing.T) {
	exeName := ExecutableNameForOS("copilot", runtime.GOOS)
	realBin := []byte("#!/bin/sh\necho real-binary\n")
	completionScript := []byte("# bash completion for copilot\ncomplete -F _copilot copilot\n")

	t.Run("rejects_https_to_non_loopback_http_redirect", func(t *testing.T) {
		tlsSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "http://evil.example.com/copilot", http.StatusFound)
		}))
		defer tlsSrv.Close()

		destDir := t.TempDir()
		_, err := InstallBinary(t.Context(), InstallOptions{
			Name:       "copilot",
			URL:        tlsSrv.URL + "/copilot",
			SHA256:     sha256Hex(realBin),
			DestDir:    destDir,
			HTTPClient: tlsSrv.Client(),
		})
		if err == nil || !strings.Contains(err.Error(), "refusing insecure http://") {
			t.Fatalf("expected HTTPS->HTTP downgrade redirect rejection, got %v", err)
		}
		assertNoTempFiles(t, destDir)
	})

	t.Run("skips_symlinks_and_non_regular_entries_and_prefers_bin_over_completions", func(t *testing.T) {
		tarPayload := buildTarGzEntries(t, []testTarEntry{
			{name: "pkg/ symlink/" + exeName, typeflag: tar.TypeSymlink, linkname: "/etc/passwd"},
			{name: "pkg/fifo/" + exeName, typeflag: tar.TypeFifo},
			{name: "pkg/completions/" + exeName, mode: 0o644, body: completionScript},
			{name: "pkg/bin/" + exeName, mode: 0o755, body: realBin},
			{name: "pkg/share/doc/" + exeName, mode: 0o644, body: []byte("readme")},
		})
		zipPayload := buildZipEntries(t, []testZipEntry{
			{name: "pkg/symlink/" + exeName, mode: os.ModeSymlink | 0o777, body: []byte("/etc/passwd")},
			{name: "pkg/fifo/" + exeName, mode: os.ModeNamedPipe | 0o600, body: []byte("pipe")},
			{name: "pkg/completions/" + exeName, mode: 0o644, body: completionScript},
			{name: "pkg/bin/" + exeName, mode: 0o755, body: realBin},
		})
		onlySymlinkZip := buildZipEntries(t, []testZipEntry{
			{name: exeName, mode: os.ModeSymlink | 0o777, body: []byte("/bin/sh")},
			{name: "fifo/" + exeName, mode: os.ModeNamedPipe | 0o600, body: []byte("fifo")},
		})

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/pkg.tar.gz":
				_, _ = w.Write(tarPayload)
			case "/pkg.zip":
				_, _ = w.Write(zipPayload)
			case "/bad.zip":
				_, _ = w.Write(onlySymlinkZip)
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		for _, ext := range []struct {
			path string
			sha  string
		}{
			{"/pkg.tar.gz", sha256Hex(tarPayload)},
			{"/pkg.zip", sha256Hex(zipPayload)},
		} {
			destDir := t.TempDir()
			res, err := InstallBinary(t.Context(), InstallOptions{
				Name:    "copilot",
				URL:     srv.URL + ext.path,
				SHA256:  ext.sha,
				DestDir: destDir,
			})
			if err != nil {
				t.Fatalf("InstallBinary(%s): %v", ext.path, err)
			}
			got, err := os.ReadFile(res.Path)
			if err != nil || !bytes.Equal(got, realBin) {
				t.Fatalf("%s extracted wrong candidate: got %q, want %q", ext.path, got, realBin)
			}
			assertNoTempFiles(t, destDir)
		}

		badDir := t.TempDir()
		if _, err := InstallBinary(t.Context(), InstallOptions{
			Name:    "copilot",
			URL:     srv.URL + "/bad.zip",
			SHA256:  sha256Hex(onlySymlinkZip),
			DestDir: badDir,
		}); err == nil || !strings.Contains(err.Error(), "not found in zip") {
			t.Fatalf("expected non-regular zip entries to be skipped, got %v", err)
		}
		assertNoTempFiles(t, badDir)
	})

	t.Run("caps_gzip_decompression_across_skipped_tar_entries", func(t *testing.T) {
		// Highly compressible skipped entry (128 KiB of zeros compresses to < 500 bytes)
		// followed by the target binary. With MaxBytes=4096, decompLimit is 16384 bytes,
		// so tr.Next() draining the skipped entry must trip the gzip decompression cap.
		skippedZeros := make([]byte, 128<<10)
		bombTarGz := buildTarGzEntries(t, []testTarEntry{
			{name: "padding.bin", mode: 0o644, body: skippedZeros},
			{name: "bin/" + exeName, mode: 0o755, body: realBin},
		})
		if int64(len(bombTarGz)) > 4096 {
			t.Fatalf("compressed test payload unexpectedly large (%d bytes)", len(bombTarGz))
		}

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(bombTarGz)
		}))
		defer srv.Close()

		destDir := t.TempDir()
		_, err := InstallBinary(t.Context(), InstallOptions{
			Name:     "copilot",
			URL:      srv.URL + "/bomb.tar.gz",
			SHA256:   sha256Hex(bombTarGz),
			DestDir:  destDir,
			MaxBytes: 4096,
		})
		if err == nil || !strings.Contains(err.Error(), "decompressed tar.gz stream exceeds") {
			t.Fatalf("expected skipped-entry gzip decompression cap error, got %v", err)
		}
		entries, rerr := os.ReadDir(destDir)
		if rerr != nil || len(entries) != 0 {
			t.Fatalf("expected empty destDir after decompression bomb abort, got %v", entries)
		}
	})
}
