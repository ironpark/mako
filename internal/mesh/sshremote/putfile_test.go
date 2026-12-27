//go:build !windows

package sshremote

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/ironpark/mako/internal/wire/config"
)

// TestUploadRemoteBinaryCutShort loses the connection halfway through an
// upgrade: the makod there still runs, and nothing is left beside it.
func TestUploadRemoteBinaryCutShort(t *testing.T) {
	h := config.SSHHost{ID: "h", Host: "fake.local"}
	dir := t.TempDir()
	local := filepath.Join(t.TempDir(), "makod")
	if err := os.WriteFile(local, []byte("the new makod"), 0o600); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(dir, "makod")
	if err := os.WriteFile(dest, []byte("the old makod"), 0o755); err != nil {
		t.Fatal(err)
	}
	holds := func(want string) {
		t.Helper()
		if got, err := os.ReadFile(dest); err != nil || string(got) != want {
			t.Errorf("the host's makod is %q, %v; want %q", got, err, want)
		}
		if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
			t.Errorf("its folder holds %v, %v; want makod alone", entries, err)
		}
	}

	bin := filepath.Join(t.TempDir(), "fake-ssh")
	script := "#!/bin/sh\nwhile [ \"$1\" != -- ]; do shift; done\nshift 2\nhead -c 5 | /bin/sh -c \"$*\"\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	old := SSHBinary
	SSHBinary = bin
	t.Cleanup(func() { SSHBinary = old })
	if err := uploadRemoteBinary(t.Context(), h, "", local, dest); err == nil {
		t.Error("an upload cut short succeeded")
	}
	holds("the old makod")

	SSHBinary = writeFakeSSH(t, "")
	if err := uploadRemoteBinary(t.Context(), h, "", local, dest); err != nil {
		t.Fatal(err)
	}
	holds("the new makod")
	if info, err := os.Stat(dest); err != nil || info.Mode().Perm() != 0o755 {
		t.Errorf("mode %v, %v; want 755", info.Mode(), err)
	}
}

func FuzzParseStat(f *testing.F) {
	f.Add("STAT=644 12 1700000000.123456789 /a file\n")
	f.Add("welcome\nSTAT=755 0 - /it's\n")
	f.Add("STAT=0 0 -5.500000000 /old\n")
	f.Add("STAT=")
	f.Fuzz(func(t *testing.T, out string) {
		st, err := ParseStat(out)
		if err != nil || st.ModTime.IsZero() {
			return
		}
		again, err := parseStamp(stamp(st.ModTime))
		if err != nil || !again.Equal(st.ModTime) {
			t.Errorf("%v reads back as %v, %v", st.ModTime, again, err)
		}
	})
}
