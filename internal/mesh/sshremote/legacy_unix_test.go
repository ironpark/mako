//go:build unix

package sshremote

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/ironpark/mako/internal/wire/config"
)

// A makod an older build started under ~/.mako-ssh and that still holds its
// home's lock is named beside the socket of the makod in use; a home whose
// makod is gone, or that is itself the home in use (even via symlink), is not.
func TestEnsureRemoteMakodNamesALegacyDaemonStillRunning(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("python3"); err != nil {
		if _, err := exec.LookPath("flock"); err != nil {
			t.Skip("python3 or flock required to see a held lock")
		}
	}
	// A short /tmp path keeps the socket under macOS's 104-byte sun_path limit.
	home, err := os.MkdirTemp("/tmp", "mako-ssh-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	listen := func(cfgDir string) string {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(cfgDir, "run"), 0o700); err != nil {
			t.Fatal(err)
		}
		sock := filepath.Join(cfgDir, "run", "daemon.sock")
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				_ = c.Close()
			}
		}()
		return sock
	}
	sock := listen(defaultRemoteConfigDir(home))
	legacy := filepath.Join(home, legacyHomeName)
	legacySock := listen(legacy)
	// No makod is at this path: one already listening is found before any is started.
	script := ensureRemoteMakodScript(filepath.Join(home, "no-makod"))
	ensure := func(env ...string) (remoteSock, legacyHome string) {
		t.Helper()
		cmd := exec.Command("/bin/sh", "-c", script)
		cmd.Env = append(envWithout(os.Environ(), "MAKO_HOME"), "HOME="+home, "XDG_CONFIG_HOME="+filepath.Join(home, ".config"))
		cmd.Env = append(cmd.Env, env...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("ensureRemoteMakodScript failed: %v\nout=%s", err, out)
		}
		return parseEnsureOutput(string(out))
	}

	lock, err := os.OpenFile(filepath.Join(legacy, "makod.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if gotSock, gotLegacy := ensure(); gotSock != sock || gotLegacy != "" {
		t.Fatalf("with the legacy makod gone: socket %q, legacy home %q; want %q and none", gotSock, gotLegacy, sock)
	}

	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if gotSock, gotLegacy := ensure(); gotSock != sock || gotLegacy != legacy {
		t.Fatalf("with the legacy makod running: socket %q, legacy home %q; want %q and %q", gotSock, gotLegacy, sock, legacy)
	}
	if gotSock, gotLegacy := ensure("MAKO_HOME=" + legacy); gotSock != legacySock || gotLegacy != "" {
		t.Fatalf("with the legacy home as the one in use: socket %q, legacy home %q; want %q and none", gotSock, gotLegacy, legacySock)
	}

	alias := filepath.Join(home, "alias")
	if err := os.Symlink(legacy, alias); err != nil {
		t.Fatal(err)
	}
	aliasSock := filepath.Join(alias, "run", "daemon.sock")
	if gotSock, gotLegacy := ensure("MAKO_HOME=" + alias); gotSock != aliasSock || gotLegacy != "" {
		t.Fatalf("with symlink alias to legacy home: socket %q, legacy home %q; want %q and none", gotSock, gotLegacy, aliasSock)
	}

	if gotSock, gotLegacy := ensure("HOME=" + home + "/"); gotSock != sock || gotLegacy != legacy {
		t.Fatalf("with trailing slash on HOME: socket %q, legacy home %q; want %q and %q", gotSock, gotLegacy, sock, legacy)
	}

	t.Run("flock fallback when python3 fails", func(t *testing.T) {
		if _, err := exec.LookPath("flock"); err != nil {
			t.Skip("flock required")
		}
		binDir := filepath.Join(home, ".local", "bin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		stub := filepath.Join(binDir, "python3")
		if err := os.WriteFile(stub, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Remove(stub) })
		if gotSock, gotLegacy := ensure(); gotSock != sock || gotLegacy != legacy {
			t.Fatalf("with broken python3 stub and flock fallback: socket %q, legacy home %q; want %q and %q", gotSock, gotLegacy, sock, legacy)
		}
	})
}

func TestLegacyDaemonRunsScript(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("python3"); err != nil {
		if _, err := exec.LookPath("flock"); err != nil {
			t.Skip("python3 or flock required to see a held lock")
		}
	}
	legacy := t.TempDir()
	script := legacyDaemonRunsScript(legacy)
	run := func(env ...string) string {
		t.Helper()
		cmd := exec.Command("/bin/sh", "-c", script)
		if len(env) > 0 {
			cmd.Env = append(os.Environ(), env...)
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("legacyDaemonRunsScript failed: %v\nout=%s", err, out)
		}
		return strings.TrimSpace(string(out))
	}

	if got := run(); got != "LEGACY_HELD=0" {
		t.Fatalf("without lock file: got %q, want LEGACY_HELD=0", got)
	}

	lock, err := os.OpenFile(filepath.Join(legacy, "makod.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()

	if got := run(); got != "LEGACY_HELD=0" {
		t.Fatalf("before flock: got %q, want LEGACY_HELD=0", got)
	}

	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	if got := run(); got != "LEGACY_HELD=1" {
		t.Fatalf("while holding flock: got %q, want LEGACY_HELD=1", got)
	}

	t.Run("python3 failure falls back to flock exit code 1 only", func(t *testing.T) {
		fakeHome := t.TempDir()
		binDir := filepath.Join(fakeHome, ".local", "bin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(binDir, "python3"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		flockStub := filepath.Join(binDir, "flock")
		for _, tc := range []struct {
			code string
			want string
		}{
			{"1", "LEGACY_HELD=1"},
			{"0", "LEGACY_HELD=0"},
			{"2", "LEGACY_HELD=0"},
		} {
			if err := os.WriteFile(flockStub, []byte("#!/bin/sh\nexit "+tc.code+"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			if got := run("HOME=" + fakeHome); got != tc.want {
				t.Fatalf("flock exit %s: got %q, want %q", tc.code, got, tc.want)
			}
		}
	})

	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	if got := run(); got != "LEGACY_HELD=0" {
		t.Fatalf("after unlock: got %q, want LEGACY_HELD=0", got)
	}
}

func TestLegacyDaemonRuns(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		if _, err := exec.LookPath("flock"); err != nil {
			t.Skip("python3 or flock required to see a held lock")
		}
	}
	legacy := t.TempDir()
	lock, err := os.OpenFile(filepath.Join(legacy, "makod.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()

	useFakeSSH(t)
	host := config.SSHHost{ID: "h1", Host: "fake.local"}
	ctx := context.Background()

	held, err := LegacyDaemonRuns(ctx, host, "", legacy)
	if err != nil || held {
		t.Fatalf("unlocked LegacyDaemonRuns = (%v, %v), want (false, nil)", held, err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	held, err = LegacyDaemonRuns(ctx, host, "", legacy)
	if err != nil || !held {
		t.Fatalf("locked LegacyDaemonRuns = (%v, %v), want (true, nil)", held, err)
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_UN); err != nil {
		t.Fatal(err)
	}
	held, err = LegacyDaemonRuns(ctx, host, "", legacy)
	if err != nil || held {
		t.Fatalf("re-unlocked LegacyDaemonRuns = (%v, %v), want (false, nil)", held, err)
	}

	t.Run("parsing last valid line and rejecting unknown output", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			output  string
			want    bool
			wantErr bool
		}{
			{"last valid line 1 wins", "Last login\nLEGACY_HELD=0\nLEGACY_HELD=1\n", true, false},
			{"last valid line 0 wins", "LEGACY_HELD=1\nLEGACY_HELD=0\r\n", false, false},
			{"unknown output errors", "Last login\nhello\n", false, true},
			{"partial prefix errors", "LEGACY_HELD=10\n", false, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				fakeBin := filepath.Join(t.TempDir(), "fake-ssh")
				body := "#!/bin/sh\nprintf '%s' " + ShellQuote(tc.output) + "\n"
				if err := os.WriteFile(fakeBin, []byte(body), 0o755); err != nil {
					t.Fatal(err)
				}
				old := SSHBinary
				SSHBinary = fakeBin
				t.Cleanup(func() { SSHBinary = old })

				got, err := LegacyDaemonRuns(ctx, host, "", legacy)
				if tc.wantErr {
					if err == nil {
						t.Fatalf("LegacyDaemonRuns = (%v, nil), want error", got)
					}
					return
				}
				if err != nil || got != tc.want {
					t.Fatalf("LegacyDaemonRuns = (%v, %v), want (%v, nil)", got, err, tc.want)
				}
			})
		}
	})
}
