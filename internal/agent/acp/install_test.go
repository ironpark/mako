package acp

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

func buildTarGzPayload(t *testing.T, entryName string, body []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{
		Name: entryName,
		Mode: 0o755,
		Size: int64(len(body)),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func buildZipPayload(t *testing.T, entryName string, body []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, err := zw.Create(entryName)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(body); err != nil {
		t.Fatal(err)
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
	exeName := executableNameForOS("copilot", runtime.GOOS)
	tarGz := buildTarGzPayload(t, "copilot-v1.0/"+exeName, rawBin)
	zipData := buildZipPayload(t, "release/"+exeName, rawBin)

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
		if res.Path != wantPath || res.SHA256 != sha256Hex(rawBin) || res.Bytes != int64(len(rawBin)) {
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

	// 2. .tar.gz archive verified BEFORE unpack + atomic binary install.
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
		got, err := os.ReadFile(res.Path)
		if err != nil || !bytes.Equal(got, rawBin) {
			t.Fatalf("extracted tar.gz contents mismatch: err=%v got=%q", err, got)
		}
		assertNoTempFiles(t, destDir)
	})

	// 3. .zip archive verified BEFORE unpack + atomic binary install.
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

	// 1. Fresh directory: destination file must not be created and directory must stay empty.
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

	// 2. Existing binary in place: checksum mismatch must preserve existing binary untouched.
	t.Run("preserves_existing_binary_and_leaves_no_temp", func(t *testing.T) {
		destDir := t.TempDir()
		existingPath := filepath.Join(destDir, executableNameForOS("copilot", runtime.GOOS))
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

	// 3. Reject non-loopback plain http:// and malformed SHA-256 before making requests.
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
