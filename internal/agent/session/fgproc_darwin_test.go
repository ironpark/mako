//go:build darwin

package session

import (
	"encoding/binary"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestParseDarwinProcArgs2Truncation(t *testing.T) {
	t.Parallel()
	buildBuf := func(argc int32, body string) []byte {
		buf := make([]byte, 4+len(body))
		binary.LittleEndian.PutUint32(buf[:4], uint32(argc))
		copy(buf[4:], body)
		return buf
	}

	// Valid: argc=2, exec_path + NUL padding + 2 NUL-terminated args.
	// argv[0] must bind to kernel-recorded exec_path, not spoofable userspace argv[0].
	valid := buildBuf(2, "/bin/sleep\x00\x00\x00spoofed\x0030\x00ENV=1\x00")
	got, ok := parseDarwinProcArgs2(valid)
	if !ok || !slices.Equal(got, []string{"/bin/sleep", "30"}) {
		t.Fatalf("valid parseDarwinProcArgs2 = (%q, %v), want ([/bin/sleep 30], true)", got, ok)
	}

	// Truncated: claims argc=3 but only 2 args present.
	truncatedCount := buildBuf(3, "/bin/sleep\x00\x00sleep\x0030\x00")
	if got, ok := parseDarwinProcArgs2(truncatedCount); ok {
		t.Fatalf("expected truncated argc to fail closed, got %q", got)
	}

	// Truncated: last arg missing terminating NUL.
	truncatedArg := buildBuf(2, "/bin/sleep\x00\x00sleep\x0030")
	if got, ok := parseDarwinProcArgs2(truncatedArg); ok {
		t.Fatalf("expected unterminated final arg to fail closed, got %q", got)
	}
}

func TestDarwinProcCWDCapturesCurrentProcess(t *testing.T) {
	t.Parallel()
	want, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	wantReal, _ := filepath.EvalSymlinks(want)
	got := darwinProcCWD(os.Getpid())
	if got == "" {
		t.Fatal("darwinProcCWD(os.Getpid()) returned empty string")
	}
	gotReal, _ := filepath.EvalSymlinks(got)
	if got != want && (wantReal == "" || gotReal != wantReal) {
		t.Fatalf("darwinProcCWD = %q (real %q), want %q (real %q)", got, gotReal, want, wantReal)
	}
}
