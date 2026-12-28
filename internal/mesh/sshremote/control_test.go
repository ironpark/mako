//go:build !windows

package sshremote

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/wire/config"
)

// fakeControlSSH installs a fake ssh that appends every -O command it is given
// to a log and answers "check" with checkScript, a shell snippet ending the
// fake. It returns the log's path.
func fakeControlSSH(t *testing.T, checkScript string) string {
	t.Helper()
	dir := t.TempDir()
	log := filepath.Join(dir, "ops.log")
	bin := filepath.Join(dir, "fake-ssh")
	script := `#!/bin/sh
op=
while [ $# -gt 0 ]; do
  case "$1" in
    -O) op="$2"; shift ;;
    --) break ;;
  esac
  shift
done
echo "$op" >> '` + log + `'
case "$op" in
  check) ` + checkScript + ` ;;
  *) exit 0 ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	old := SSHBinary
	SSHBinary = bin
	t.Cleanup(func() { SSHBinary = old })
	return log
}

func controlOps(t *testing.T, log string) []string {
	t.Helper()
	b, err := os.ReadFile(log)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Fields(string(b))
}

func TestCleanStaleControlMaster(t *testing.T) {
	host := config.SSHHost{Host: "example.test", User: "me"}
	for _, tc := range []struct {
		name        string
		noSocket    bool
		check       string
		wantCleaned bool
		wantOps     []string
	}{
		{name: "missing socket", noSocket: true, check: "exit 0", wantOps: nil},
		{name: "healthy master", check: "exit 0", wantOps: []string{"check"}},
		{name: "dead master", check: "echo 'Control socket connect: Connection refused' >&2; exit 255", wantCleaned: true, wantOps: []string{"check"}},
		{name: "check cut short by the bound", check: "exec sleep 5", wantOps: []string{"check"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "check cut short by the bound" {
				old := controlOpTimeout
				controlOpTimeout = time.Second // the shell has to start in it
				t.Cleanup(func() { controlOpTimeout = old })
			}
			log := fakeControlSSH(t, tc.check)
			ctrl := filepath.Join(t.TempDir(), "c.sock")
			if !tc.noSocket {
				if err := os.WriteFile(ctrl, nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}

			start := time.Now()
			cleaned := CleanStaleControlMaster(t.Context(), host, ctrl)
			if elapsed := time.Since(start); elapsed > 4*time.Second {
				t.Fatalf("took %v, want it bounded", elapsed)
			}
			if cleaned != tc.wantCleaned {
				t.Fatalf("cleaned = %v, want %v", cleaned, tc.wantCleaned)
			}
			if got := controlOps(t, log); strings.Join(got, ",") != strings.Join(tc.wantOps, ",") {
				t.Fatalf("ssh -O commands = %v, want %v", got, tc.wantOps)
			}
			_, statErr := os.Stat(ctrl)
			if exists := statErr == nil; exists != (!tc.noSocket && !tc.wantCleaned) {
				t.Fatalf("socket exists = %v after cleaned=%v", exists, cleaned)
			}
		})
	}
}

func TestCleanStaleControlMasterKeepsSocketWhenCallerCancels(t *testing.T) {
	log := fakeControlSSH(t, "exit 255")
	ctrl := filepath.Join(t.TempDir(), "c.sock")
	if err := os.WriteFile(ctrl, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if CleanStaleControlMaster(ctx, config.SSHHost{Host: "example.test"}, ctrl) {
		t.Fatal("cleaned under a cancelled context")
	}
	if _, err := os.Stat(ctrl); err != nil {
		t.Fatalf("socket removed: %v", err)
	}
	if ops := controlOps(t, log); len(ops) > 1 || (len(ops) == 1 && ops[0] != "check") {
		t.Fatalf("ssh -O commands = %v, want at most a check", ops)
	}
}

func TestCleanStaleControlMasterSkipsReplacedSocket(t *testing.T) {
	dir := t.TempDir()
	ctrl := filepath.Join(dir, "c.sock")
	// Repeat across multiple iterations to exercise LIFO inode reuse on Linux
	// tmpfs/ext4 when a file is unlinked and immediately recreated.
	for i := range 10 {
		if err := os.WriteFile(ctrl, []byte("stale"), 0o600); err != nil {
			t.Fatal(err)
		}
		// Simulate a new live ControlMaster replacing controlPath with a fresh inode
		// while "ssh -O check" against the old stale socket is running and fails.
		replaceScript := "rm -f '" + ctrl + "' && printf 'live' > '" + ctrl + "' && exit 255"
		log := fakeControlSSH(t, replaceScript)

		if CleanStaleControlMaster(t.Context(), config.SSHHost{Host: "example.test", User: "me"}, ctrl) {
			t.Fatalf("iter %d: CleanStaleControlMaster reported cleaned=true for replaced socket", i)
		}
		if got := controlOps(t, log); strings.Join(got, ",") != "check" {
			t.Fatalf("iter %d: ssh -O commands = %v, want [check] (must not send -O exit to replacement master)", i, got)
		}
		body, err := os.ReadFile(ctrl)
		if err != nil {
			t.Fatalf("iter %d: replaced socket was removed: %v", i, err)
		}
		if string(body) != "live" {
			t.Fatalf("iter %d: replaced socket content = %q, want %q", i, string(body), "live")
		}
		_ = os.Remove(ctrl)
	}

	// Verify no temporary .check.* hard-link pin files remain in dir.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("leftover files in control dir: %v", entries)
	}
}

func TestCleanStaleControlMasterSkipsReplacedUnixSocket(t *testing.T) {
	// Keep the socket path well below macOS's 104-byte sockaddr_un.sun_path limit.
	dir, err := os.MkdirTemp("/tmp", "mako-ssh-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	ctrl := filepath.Join(dir, "m.sock")
	oldLn, err := net.Listen("unix", ctrl)
	if err != nil {
		t.Fatalf("listen old unix socket: %v", err)
	}
	// Close without removing? Go's UnixListener.Close unlinks by default unless
	// SetUnlinkOnClose(false) is set, leaving a genuine stale socket file on disk.
	oldLn.(*net.UnixListener).SetUnlinkOnClose(false)
	_ = oldLn.Close()

	replaced := make(chan struct{})
	sigFile := filepath.Join(dir, "started")
	goFile := filepath.Join(dir, "go")
	checkScript := "touch '" + sigFile + "'; while [ ! -f '" + goFile + "' ]; do sleep 0.01; done; exit 255"
	_ = fakeControlSSH(t, checkScript)

	var newLn net.Listener
	go func() {
		defer close(replaced)
		for range 500 {
			if _, err := os.Stat(sigFile); err == nil {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		_ = os.Remove(ctrl)
		var lerr error
		newLn, lerr = net.Listen("unix", ctrl)
		if lerr != nil {
			t.Errorf("listen replacement unix socket: %v", lerr)
		}
		_ = os.WriteFile(goFile, nil, 0o600)
	}()

	cleaned := CleanStaleControlMaster(t.Context(), config.SSHHost{Host: "example.test", User: "me"}, ctrl)
	<-replaced
	if newLn != nil {
		defer newLn.Close()
	}
	if cleaned {
		t.Fatal("CleanStaleControlMaster unlinked a live replacement unix socket")
	}
	if _, err := os.Lstat(ctrl); err != nil {
		t.Fatalf("replacement unix socket missing: %v", err)
	}
	// Confirm the live replacement listener still accepts connections.
	conn, err := net.DialTimeout("unix", ctrl, time.Second)
	if err != nil {
		t.Fatalf("dial replacement unix socket failed: %v", err)
	}
	_ = conn.Close()
}

func TestCloseControlMasterIsBounded(t *testing.T) {
	old := controlOpTimeout
	controlOpTimeout = 300 * time.Millisecond
	t.Cleanup(func() { controlOpTimeout = old })
	dir := t.TempDir()
	bin := filepath.Join(dir, "fake-ssh")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexec sleep 5\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	oldBin := SSHBinary
	SSHBinary = bin
	t.Cleanup(func() { SSHBinary = oldBin })
	ctrl := filepath.Join(dir, "c.sock")
	if err := os.WriteFile(ctrl, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	CloseControlMaster(config.SSHHost{Host: "example.test"}, ctrl)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("CloseControlMaster took %v against a wedged master", elapsed)
	}
	if _, err := os.Stat(ctrl); !os.IsNotExist(err) {
		t.Fatalf("socket left behind: %v", err)
	}
}
