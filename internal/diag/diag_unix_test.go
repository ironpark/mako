//go:build unix

package diag_test

import (
	"archive/zip"
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/ironpark/mako/internal/diag"
)

func TestBuildBundleSkipsFIFOsWithoutBlocking(t *testing.T) {
	makoDir := t.TempDir()
	_ = os.Chmod(makoDir, 0o700)
	t.Setenv("MAKO_HOME", makoDir)
	t.Setenv("MAKO_KEYCHAIN", "file")

	if err := syscall.Mkfifo(filepath.Join(makoDir, "makod.log"), 0o600); err != nil {
		t.Skipf("mkfifo unsupported: %v", err)
	}
	metaDir := filepath.Join(makoDir, "meta-prompts")
	_ = os.MkdirAll(metaDir, 0o700)
	_ = syscall.Mkfifo(filepath.Join(metaDir, "pipe.md"), 0o600)

	res, err := diag.BuildBundle(context.Background(), diag.Options{
		MakoDir: makoDir,
	})
	if err != nil {
		t.Fatalf("BuildBundle with FIFOs failed: %v", err)
	}
	if len(res.Archive) == 0 {
		t.Fatal("expected non-empty archive")
	}
}

// A bundle of a MAKO_HOME the user links to has what one of the folder itself
// has, and one that could not read it says so.
func TestBundleOfALinkedHome(t *testing.T) {
	t.Setenv("MAKO_KEYCHAIN", "file")
	base := t.TempDir()
	kept, home := filepath.Join(base, "dotfiles"), filepath.Join(base, "mako")
	if err := os.Mkdir(kept, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("dotfiles", home); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MAKO_HOME", home)
	for name, body := range map[string]string{
		"config.json":        `{"name":"linked"}`,
		"provider-keys.json": `{"key:x":"planted-value-1234"}`,
		"makod.log":          "level=ERROR msg=boom value planted-value-1234\n",
	} {
		if err := os.WriteFile(filepath.Join(kept, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	bundle := func() (map[string]string, []string) {
		t.Helper()
		res, err := diag.BuildBundle(t.Context(), diag.Options{MakoDir: home})
		if err != nil {
			t.Fatal(err)
		}
		zr, err := zip.NewReader(bytes.NewReader(res.Archive), int64(len(res.Archive)))
		if err != nil {
			t.Fatal(err)
		}
		files := map[string]string{}
		for _, f := range zr.File {
			r, err := f.Open()
			if err != nil {
				t.Fatal(err)
			}
			body, err := io.ReadAll(r)
			if err != nil {
				t.Fatal(err)
			}
			files[f.Name] = string(body)
		}
		return files, res.Notes
	}

	files, notes := bundle()
	if log := files["logs/makod.log"]; !strings.Contains(log, "msg=boom") || strings.Contains(log, "planted-value-1234") {
		t.Errorf("the log is %q", log)
	}
	if !strings.Contains(files["config.json"], "linked") || len(notes) != 0 {
		t.Errorf("config %q, notes %q", files["config.json"], notes)
	}

	if err := os.RemoveAll(kept); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(kept, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, notes := bundle(); !strings.Contains(strings.Join(notes, "\n"), "omitted the logs") {
		t.Errorf("a home that is no folder: notes %q", notes)
	}
}
