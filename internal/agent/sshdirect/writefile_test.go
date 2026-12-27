//go:build !windows

package sshdirect

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/mesh/sshremote"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

var fakeHost = config.SSHHost{ID: "h", Host: "fake.local"}

// useSSHScript has the test's ssh run body, a shell script that finds the
// remote command in $*.
func useSSHScript(t *testing.T, body string) {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "fake-ssh")
	script := `#!/bin/sh
while [ "$1" != "--" ]; do shift; done
shift 2
` + body
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	old := sshremote.SSHBinary
	sshremote.SSHBinary = bin
	t.Cleanup(func() { sshremote.SSHBinary = old })
}

// useCutSSH has the test's ssh lose the connection after n bytes of input:
// the remote command reads the end of it there, as it does when the client
// is killed, and does not learn that more was to come.
func useCutSSH(t *testing.T, n int) {
	t.Helper()
	useSSHScript(t, fmt.Sprintf("head -c %d | /bin/sh -c \"$*\"\n", n))
}

// onlyFile fails the test unless the folder holds the file name alone, with
// what is given in it: nothing half written is left beside it.
func onlyFile(t *testing.T, dir, name, want string) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != want {
		t.Errorf("%s holds %q, want %q", name, got, want)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Errorf("the folder holds %v, want %s alone", entries, name)
	}
}

func TestWriteFileCutShort(t *testing.T) {
	const orig = "the original"
	for _, tc := range []struct {
		name string
		req  *protocol.WriteFile
	}{
		{"keeping the mode", &protocol.WriteFile{}},
		{"with a mode", &protocol.WriteFile{Mode: 0o644}},
		{"a later piece", &protocol.WriteFile{Offset: int64(len(orig))}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "a file")
			if err := os.WriteFile(path, []byte(orig), 0o644); err != nil {
				t.Fatal(err)
			}
			tc.req.Path, tc.req.Data = path, []byte("0123456789")
			for _, cut := range []int{0, 4} {
				useCutSSH(t, cut)
				if _, err := WriteFile(t.Context(), fakeHost, "", "", tc.req); err == nil {
					t.Errorf("a write cut after %d bytes succeeded", cut)
				}
				onlyFile(t, dir, "a file", orig)
			}
		})
	}
}

func TestStageFileCutShort(t *testing.T) {
	home := t.TempDir()
	useFakeSSH(t)
	first, err := StageFile(t.Context(), fakeHost, "", home, &protocol.StageFile{Name: "drop.txt", Data: []byte("hello ")})
	if err != nil {
		t.Fatal(err)
	}
	useCutSSH(t, 2)
	if _, err := StageFile(t.Context(), fakeHost, "", home, &protocol.StageFile{Path: first.GetPath(), Offset: 6, Data: []byte("world")}); err == nil {
		t.Error("a piece cut short was staged")
	}
	onlyFile(t, filepath.Dir(first.GetPath()), "drop.txt", "hello ")
	if _, err := StageFile(t.Context(), fakeHost, "", home, &protocol.StageFile{Name: "drop.txt", Data: []byte("hello ")}); err == nil {
		t.Error("a first piece cut short was staged")
	}
}

func TestWriteFileThroughLink(t *testing.T) {
	useFakeSSH(t)
	dir := t.TempDir()
	real := filepath.Join(dir, "real", "a file")
	if err := os.Mkdir(filepath.Dir(real), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(real, []byte("old"), 0o640); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink("real/a file", filepath.Join(dir, "middle")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("middle", link); err != nil {
		t.Fatal(err)
	}
	for i, mode := range []uint32{0, 0o600} {
		text := fmt.Sprintf("new %d", i)
		f, err := WriteFile(t.Context(), fakeHost, "", "", &protocol.WriteFile{Path: link, Data: []byte(text), Mode: mode})
		if err != nil {
			t.Fatal(err)
		}
		if f.GetPath() != link {
			t.Errorf("wrote %s, want %s as asked", f.GetPath(), link)
		}
		if info, err := os.Lstat(link); err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("the link is one no more: %v, %v", info, err)
		}
		onlyFile(t, filepath.Dir(real), "a file", text)
		want := os.FileMode(0o640)
		if mode != 0 {
			want = os.FileMode(mode)
		}
		if info, err := os.Stat(real); err != nil || info.Mode().Perm() != want {
			t.Errorf("mode %v, %v; want %v", info.Mode(), err, want)
		}
	}
}

// remoteHosts are remote hosts whose tools differ: this machine's own, one
// whose sh is dash, one whose startup files print something, and those whose
// stat is GNU's, is busybox's as it knows no fraction of a second, and is not
// there at all.
func remoteHosts(t *testing.T) map[string]string {
	t.Helper()
	real, err := exec.LookPath("stat")
	if err != nil {
		t.Skip("no stat on this machine")
	}
	shim := func(script string) string {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "stat"), []byte("#!/bin/sh\n"+script), 0o755); err != nil {
			t.Fatal(err)
		}
		return `PATH="` + dir + `:$PATH"; export PATH; `
	}
	hosts := map[string]string{
		"its own tools": "",
		"a greeting":    "echo STATUS: welcome; ",
		"no stat":       shim("exit 127\n"),
	}
	if dash, err := exec.LookPath("dash"); err == nil {
		dir := t.TempDir()
		if err := os.Symlink(dash, filepath.Join(dir, "sh")); err != nil {
			t.Fatal(err)
		}
		hosts["dash"] = `PATH="` + dir + `:$PATH"; export PATH; `
	}
	if exec.Command(real, "-f", "%m", "/").Run() != nil {
		return hosts // GNU's already
	}
	gnu := `[ "$1" = -L ] && [ "$2" = -c ] || { echo "stat: cannot read file system information" >&2; exit 1; }
for _f in "$@"; do :; done
`
	hosts["GNU stat"] = shim(gnu + `TZ=UTC0 ` + real + ` -L -f '%Lp %z %u:%g %m %Fm' -- "$_f" | { read -r m s o t f; printf '%s %s %s %s 2024-01-01 00:00:00.%s +0000\n' "$m" "$s" "$o" "$t" "${f#*.}"; }` + "\n")
	hosts["busybox stat"] = shim(gnu + `TZ=UTC0 ` + real + ` -L -f '%Lp %z %u:%g %m 2024-01-01 00:00:00' -- "$_f"` + "\n")
	return hosts
}

// TestWriteFileChangedSinceRead is an editor's save of a file an agent has
// written since: refused as this node's own daemon refuses it, whatever the
// host tells a file's time with, and let through once read again.
func TestWriteFileChangedSinceRead(t *testing.T) {
	for name, setup := range remoteHosts(t) {
		t.Run(name, func(t *testing.T) {
			useSSHScript(t, setup+"exec /bin/sh -c \"$*\"\n")
			ctx := t.Context()
			dir := t.TempDir()
			path := filepath.Join(dir, "a file")
			if err := os.WriteFile(path, []byte("read"), 0o754); err != nil {
				t.Fatal(err)
			}
			at := time.Date(2024, 5, 6, 7, 8, 9, 123456000, time.UTC)
			if err := os.Chtimes(path, at, at); err != nil {
				t.Fatal(err)
			}
			read, err := ReadFile(ctx, fakeHost, "", "", &protocol.ReadFile{Path: path})
			if err != nil {
				t.Fatal(err)
			}
			if read.GetMode() != 0o754 || read.GetSize() != 4 {
				t.Errorf("read mode %o and size %d, want 754 and 4", read.GetMode(), read.GetSize())
			}

			saved, err := WriteFile(ctx, fakeHost, "", "", &protocol.WriteFile{Path: path, Data: []byte("mine"), ModTime: read.GetModTime()})
			if err != nil {
				t.Fatalf("saving an unchanged file: %v", err)
			}
			onlyFile(t, dir, "a file", "mine")
			if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o754 || saved.GetMode() != 0o754 {
				t.Errorf("saved mode %v (reported %o), %v; want 754", info.Mode(), saved.GetMode(), err)
			}
			again, err := WriteFile(ctx, fakeHost, "", "", &protocol.WriteFile{Path: path, Data: []byte("mine, again"), ModTime: saved.GetModTime()})
			if err != nil {
				t.Fatalf("saving again by the time the first save gave: %v", err)
			}

			if err := os.WriteFile(path, []byte("the agent's"), 0o754); err != nil {
				t.Fatal(err)
			}
			later := protocol.TimeOf(again.GetModTime()).Add(3 * time.Second)
			if err := os.Chtimes(path, later, later); err != nil {
				t.Fatal(err)
			}
			_, err = WriteFile(ctx, fakeHost, "", "", &protocol.WriteFile{Path: path, Data: []byte("mine, stale"), ModTime: again.GetModTime()})
			if !protocol.HasCode(err, protocol.CodeChanged) {
				t.Errorf("saving over a newer file: %v, want %s", err, protocol.CodeChanged)
			}
			onlyFile(t, dir, "a file", "the agent's")
			if _, err := WriteFile(ctx, fakeHost, "", "", &protocol.WriteFile{Path: path, Data: []byte("forced")}); err != nil {
				t.Errorf("overwriting: %v", err)
			}
			onlyFile(t, dir, "a file", "forced")
		})
	}
}

// TestWriteFileChangedWithinTheSecond is a change so soon after the read
// that only the fraction of a second tells it.
func TestWriteFileChangedWithinTheSecond(t *testing.T) {
	useFakeSSH(t)
	path := filepath.Join(t.TempDir(), "a file")
	if err := os.WriteFile(path, []byte("read"), 0o644); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2024, 5, 6, 7, 8, 9, 100_000_000, time.UTC)
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
	read, err := ReadFile(t.Context(), fakeHost, "", "", &protocol.ReadFile{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	if got := protocol.TimeOf(read.GetModTime()); !got.Equal(at) {
		t.Errorf("read time %v, want %v", got, at)
	}
	at = at.Add(time.Millisecond)
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
	if _, err := WriteFile(t.Context(), fakeHost, "", "", &protocol.WriteFile{Path: path, Data: []byte("mine"), ModTime: read.GetModTime()}); !protocol.HasCode(err, protocol.CodeChanged) {
		t.Errorf("saving over a newer file: %v, want %s", err, protocol.CodeChanged)
	}
}

// FuzzWriteFilePieces writes a file in two pieces, the second sent twice as
// it is when its answer was lost: the file is as sent, and never longer.
func FuzzWriteFilePieces(f *testing.F) {
	f.Add([]byte("hello, world"), 5)
	f.Add([]byte{0, '\n', 0xff, '\n'}, 1)
	f.Add([]byte("\n\n"), 2)
	f.Add([]byte{}, 0)
	f.Fuzz(func(t *testing.T, content []byte, at int) {
		if at < 0 || at > len(content) {
			t.Skip()
		}
		useFakeSSH(t)
		ctx := context.Background()
		dir := t.TempDir()
		path := filepath.Join(dir, "it's $a file")
		got, err := WriteFile(ctx, fakeHost, "", "", &protocol.WriteFile{Path: path, Data: content[:at], Mode: 0o600})
		if err != nil || got.GetSize() != int64(at) {
			t.Fatalf("the first piece: %v, %v", got, err)
		}
		piece := &protocol.WriteFile{Path: path, Data: content[at:], Offset: int64(at)}
		if got, err := WriteFile(ctx, fakeHost, "", "", piece); err != nil || got.GetSize() != int64(len(content)) {
			t.Fatalf("the second piece: %v, %v", got, err)
		}
		if at > 0 {
			if _, err := WriteFile(ctx, fakeHost, "", "", piece); (err == nil) != (at == len(content)) {
				t.Errorf("the second piece again: %v", err)
			}
			if _, err := WriteFile(ctx, fakeHost, "", "", &protocol.WriteFile{Path: path + "2", Data: content, Offset: int64(at)}); err == nil {
				t.Error("a later piece made a file of its own")
			}
		}
		onlyFile(t, dir, "it's $a file", string(content))
	})
}

func TestWriteFileRefusesDirectory(t *testing.T) {
	useFakeSSH(t)
	dir := t.TempDir()
	if _, err := WriteFile(t.Context(), fakeHost, "", "", &protocol.WriteFile{Path: dir, Data: []byte("x")}); err == nil || !strings.Contains(err.Error(), "directory") {
		t.Errorf("writing a directory: %v", err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("left %v in it", entries)
	}
}
