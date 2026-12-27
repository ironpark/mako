package sshdirect

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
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
	for _, offset := range []int64{0, 2} {
		_, err := ReadFile(context.Background(), config.SSHHost{ID: "h", Host: "fake.local"}, "", "",
			&protocol.ReadFile{Path: path, Offset: offset, Raw: true})
		if err == nil {
			t.Errorf("reading an unreadable file at %d succeeded", offset)
		}
	}
}

// A file removed once the read has begun is still read whole: the script
// holds it open, rather than checking it and opening it again.
func TestReadFileRemovedMeanwhile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fake ssh test")
	}
	useFakeSSH(t)
	tail, err := exec.LookPath("tail")
	if err != nil {
		t.Skip("no tail")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "f")
	if err := os.WriteFile(path, []byte("hello, world"), 0o600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	shim := fmt.Sprintf("#!/bin/sh\nrm -f '%s'\nexec '%s' \"$@\"\n", path, tail)
	if err := os.WriteFile(filepath.Join(bin, "tail"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	got, err := ReadFile(context.Background(), config.SSHHost{ID: "h", Host: "fake.local"}, "", "",
		&protocol.ReadFile{Path: path, Offset: 7, Raw: true})
	if err != nil {
		t.Fatal(err)
	}
	if string(got.GetData()) != "world" {
		t.Errorf("read %q, want %q", got.GetData(), "world")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("the file was not removed during the read: %v", err)
	}
}
