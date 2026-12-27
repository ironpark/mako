package sshdirect

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// FuzzReadFileRange holds a raw read to the bytes of the file from its offset,
// a negative one counted from the end, up to its limit.
func FuzzReadFileRange(f *testing.F) {
	if runtime.GOOS == "windows" {
		f.Skip("POSIX fake ssh test")
	}
	f.Add([]byte("hello, world"), int64(0), int64(0))
	f.Add([]byte("hello, world"), int64(7), int64(3))
	f.Add([]byte("hello, world"), int64(-5), int64(0))
	f.Add([]byte("hello, world"), int64(-100), int64(4))
	f.Add([]byte("hello, world"), int64(12), int64(1))
	f.Add([]byte{0, '\n', 0xff, 0}, int64(1), int64(2))
	f.Add([]byte{}, int64(3), int64(3))
	f.Fuzz(func(t *testing.T, content []byte, offset int64, limitIn int64) {
		useFakeSSH(t)
		path := filepath.Join(t.TempDir(), "a file")
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := ReadFile(context.Background(), config.SSHHost{ID: "h", Host: "fake.local"}, "", "",
			&protocol.ReadFile{Path: path, Offset: offset, Max: limitIn, Raw: true})
		if err != nil {
			t.Fatal(err)
		}
		size := int64(len(content))
		from := offset
		if from < 0 {
			from = size + max(from, -size)
		}
		from = min(from, size)
		limit := limitIn
		if limit <= 0 || limit > maxRemoteRead {
			limit = maxRemoteRead
		}
		to := from + min(limit, size-from)
		if !bytes.Equal(got.GetData(), content[from:to]) {
			t.Errorf("read(%d, %d) = %q, want %q", offset, limitIn, got.GetData(), content[from:to])
		}
		if want := to < size && offset < size; got.GetTruncated() != want {
			t.Errorf("read(%d, %d) truncated = %v, want %v", offset, limitIn, got.GetTruncated(), want)
		}
	})
}

func TestReadFileUnreadable(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs POSIX permissions that bind")
	}
	useFakeSSH(t)
	path := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(path, []byte("secret"), 0); err != nil {
		t.Fatal(err)
	}
	for _, offset := range []int64{0, 2, 100} {
		_, err := ReadFile(context.Background(), config.SSHHost{ID: "h", Host: "fake.local"}, "", "",
			&protocol.ReadFile{Path: path, Offset: offset, Raw: true})
		if err == nil {
			t.Errorf("reading an unreadable file at %d succeeded", offset)
		}
	}
}

func TestReadFilePropagatesReadError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fake ssh test")
	}
	useFakeSSH(t)
	// Shadow head in PATH with one that fails with exit 1 to verify that a
	// failing reader is never masked as empty EOF.
	binDir := t.TempDir()
	failHead := filepath.Join(binDir, "head")
	if err := os.WriteFile(failHead, []byte("#!/bin/sh\necho 'simulated I/O error' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	path := filepath.Join(t.TempDir(), "data.bin")
	if err := os.WriteFile(path, []byte("0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, offset := range []int64{0, 4} {
		_, err := ReadFile(context.Background(), config.SSHHost{ID: "h", Host: "fake.local"}, "", "",
			&protocol.ReadFile{Path: path, Offset: offset, Max: 4, Raw: true})
		if err == nil {
			t.Errorf("offset %d: expected read error when head fails, got nil", offset)
		}
	}
}
