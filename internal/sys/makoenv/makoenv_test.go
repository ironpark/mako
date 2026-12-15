package makoenv

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestDirAndPathOverride(t *testing.T) {
	custom := t.TempDir()
	t.Setenv(EnvHome, custom)

	gotDir, err := Dir()
	if err != nil {
		t.Fatalf("Dir(): %v", err)
	}
	if gotDir != custom {
		t.Fatalf("Dir() = %q, want %q", gotDir, custom)
	}

	gotPath, err := Path()
	if err != nil {
		t.Fatalf("Path(): %v", err)
	}
	wantPath := filepath.Join(custom, "config.json")
	if gotPath != wantPath {
		t.Fatalf("Path() = %q, want %q", gotPath, wantPath)
	}
}

func TestDirDefaultFallbackAndLegacyRename(t *testing.T) {
	fakeHome := t.TempDir()
	t.Setenv(EnvHome, "")
	t.Setenv("HOME", fakeHome)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(fakeHome, ".config"))
	t.Setenv("AppData", filepath.Join(fakeHome, "AppData"))

	base, err := os.UserConfigDir()
	if err != nil {
		t.Fatalf("os.UserConfigDir(): %v", err)
	}
	if !strings.HasPrefix(base, fakeHome) {
		t.Fatalf("UserConfigDir() = %q, expected prefix %q", base, fakeHome)
	}

	// Verify default fallback returns <UserConfigDir>/mako.
	wantDir := filepath.Join(base, "mako")
	gotDir, err := Dir()
	if err != nil {
		t.Fatalf("Dir(): %v", err)
	}
	if gotDir != wantDir {
		t.Fatalf("Dir() = %q, want %q", gotDir, wantDir)
	}

	// Verify legacy "sanbo" directory is renamed to "mako" on first access.
	legacyDir := filepath.Join(base, "sanbo")
	if err := os.MkdirAll(legacyDir, 0o700); err != nil {
		t.Fatalf("mkdir legacy: %v", err)
	}
	marker := filepath.Join(legacyDir, "config.json")
	if err := os.WriteFile(marker, []byte(`{"node_id":"legacy"}`), 0o600); err != nil {
		t.Fatalf("write marker: %v", err)
	}

	gotDir, err = Dir()
	if err != nil {
		t.Fatalf("Dir() after legacy setup: %v", err)
	}
	if gotDir != wantDir {
		t.Fatalf("Dir() = %q, want %q", gotDir, wantDir)
	}
	if _, err := os.Stat(filepath.Join(wantDir, "config.json")); err != nil {
		t.Fatalf("expected legacy marker moved to %s: %v", wantDir, err)
	}
}

func TestRunDirAndSocketPathShort(t *testing.T) {
	var dir string
	if runtime.GOOS == "windows" {
		dir = t.TempDir()
	} else {
		var err error
		dir, err = os.MkdirTemp("/tmp", "mk")
		if err != nil {
			t.Fatalf("MkdirTemp: %v", err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
	}
	if len(filepath.Join(dir, "run")) > maxSocketPath {
		t.Skipf("short dir %q unexpectedly exceeds maxSocketPath (%d)", dir, maxSocketPath)
	}

	t.Setenv(EnvHome, dir)

	run, err := RunDir("")
	if err != nil {
		t.Fatalf("RunDir(\"\"): %v", err)
	}
	wantRun := filepath.Join(dir, "run")
	if run != wantRun {
		t.Fatalf("RunDir(\"\") = %q, want %q", run, wantRun)
	}
	info, err := os.Stat(run)
	if err != nil {
		t.Fatalf("Stat(%q): %v", run, err)
	}
	if !info.IsDir() {
		t.Fatalf("%q is not a directory", run)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o700 {
		t.Fatalf("RunDir perm = %o, want 0700", info.Mode().Perm())
	}

	sock, err := SocketPath("")
	if err != nil {
		t.Fatalf("SocketPath(\"\"): %v", err)
	}
	wantSock := filepath.Join(wantRun, "daemon.sock")
	if sock != wantSock {
		t.Fatalf("SocketPath(\"\") = %q, want %q", sock, wantSock)
	}
}

func TestRunDirAndSocketPathLongFallback(t *testing.T) {
	longDir := filepath.Join(t.TempDir(), strings.Repeat("a", 50), strings.Repeat("b", 50))
	sum := sha256.Sum256([]byte(longDir))
	wantName := fmt.Sprintf("mako-%d-%s", os.Getuid(), hex.EncodeToString(sum[:6]))

	run, err := RunDir(longDir)
	if err != nil {
		t.Fatalf("RunDir(long): %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(run) })

	if filepath.Base(run) != wantName {
		t.Fatalf("RunDir(long) base = %q, want %q (full=%q)", filepath.Base(run), wantName, run)
	}
	if runtime.GOOS != "windows" && len(run) > maxSocketPath {
		t.Fatalf("RunDir(long) len(%q) = %d > maxSocketPath (%d)", run, len(run), maxSocketPath)
	}

	sock, err := SocketPath(longDir)
	if err != nil {
		t.Fatalf("SocketPath(long): %v", err)
	}
	if sock != filepath.Join(run, "daemon.sock") {
		t.Fatalf("SocketPath(long) = %q, want %q", sock, filepath.Join(run, "daemon.sock"))
	}
	if runtime.GOOS != "windows" && len(sock) > 100 {
		t.Fatalf("SocketPath(long) len(%q) = %d > 100", sock, len(sock))
	}
}

func TestCoreSocketDirAndSecurity(t *testing.T) {
	if runtime.GOOS == "windows" {
		run := filepath.Join(t.TempDir(), "run")
		got := CoreSocketDir(run)
		if got != filepath.Join(run, "cores") {
			t.Fatalf("CoreSocketDir = %q", got)
		}
		return
	}
	shortRun, err := os.MkdirTemp("/tmp", "ms")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(shortRun) })
	if got := CoreSocketDir(shortRun); got != filepath.Join(shortRun, "cores") {
		t.Fatalf("short CoreSocketDir = %q, want %q", got, filepath.Join(shortRun, "cores"))
	}

	longRun := filepath.Join(t.TempDir(), strings.Repeat("a", 65), "run")
	got := CoreSocketDir(longRun)
	if !strings.HasPrefix(got, "/tmp/mako-c-") {
		t.Fatalf("long CoreSocketDir = %q, expected /tmp/mako-c- prefix", got)
	}
	if len(filepath.Join(got, "0123456789abcdef0123456789abcdef.sock")) > maxCoreSocketBytes {
		t.Fatalf("fallback socket path too long: %q", got)
	}
	t.Cleanup(func() { _ = os.RemoveAll(got) })
	ensured, err := EnsureCoreSocketDir(longRun)
	if err != nil {
		t.Fatalf("EnsureCoreSocketDir: %v", err)
	}
	if ensured != got {
		t.Fatalf("EnsureCoreSocketDir = %q, want %q", ensured, got)
	}

	// Reject symlink at core socket dir path.
	target := t.TempDir()
	_ = os.RemoveAll(got)
	if err := os.Symlink(target, got); err != nil {
		t.Fatal(err)
	}
	if _, err := EnsureCoreSocketDir(longRun); err == nil {
		t.Fatal("expected EnsureCoreSocketDir to reject symlink")
	}
}

func TestRunDirTmpFallbackWhenTempDirTooLong(t *testing.T) {
	if runtime.GOOS == "windows" || runtime.GOOS == "android" || runtime.GOOS == "ios" {
		t.Skip("/tmp fallback is desktop Unix-only")
	}
	longTmp := filepath.Join(t.TempDir(), strings.Repeat("t", 80))
	t.Setenv("TMPDIR", longTmp)

	longDir := filepath.Join(t.TempDir(), strings.Repeat("x", 90))
	sum := sha256.Sum256([]byte(longDir))
	wantName := fmt.Sprintf("mako-%d-%s", os.Getuid(), hex.EncodeToString(sum[:6]))
	wantRun := filepath.Join("/tmp", wantName)

	run, err := RunDir(longDir)
	if err != nil {
		t.Fatalf("RunDir(long with long TMPDIR): %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(run) })

	if run != wantRun {
		t.Fatalf("RunDir = %q, want %q", run, wantRun)
	}
}

func TestRunDirLongFallbackIgnoresTMPDIR(t *testing.T) {
	if runtime.GOOS == "windows" || runtime.GOOS == "android" || runtime.GOOS == "ios" {
		t.Skip("/tmp fallback is desktop Unix-only")
	}
	longDir := filepath.Join(t.TempDir(), strings.Repeat("x", 90))
	sum := sha256.Sum256([]byte(longDir))
	wantName := fmt.Sprintf("mako-%d-%s", os.Getuid(), hex.EncodeToString(sum[:6]))
	wantRun := filepath.Join("/tmp", wantName)
	t.Cleanup(func() { _ = os.RemoveAll(wantRun) })

	// Simulate macOS GUI/CLI with a short per-user TMPDIR (/var/folders/... style).
	shortTmp, err := os.MkdirTemp("/tmp", "vf-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(shortTmp) })

	t.Setenv("TMPDIR", shortTmp)
	runWithTMPDIR, err := RunDir(longDir)
	if err != nil {
		t.Fatalf("RunDir with TMPDIR: %v", err)
	}
	if runWithTMPDIR != wantRun {
		t.Fatalf("RunDir with TMPDIR=%q = %q, want %q", shortTmp, runWithTMPDIR, wantRun)
	}

	// Simulate non-interactive SSH with TMPDIR unset.
	t.Setenv("TMPDIR", "")
	runWithoutTMPDIR, err := RunDir(longDir)
	if err != nil {
		t.Fatalf("RunDir without TMPDIR: %v", err)
	}
	if runWithoutTMPDIR != runWithTMPDIR {
		t.Fatalf("RunDir mismatch: with TMPDIR=%q vs without TMPDIR=%q", runWithTMPDIR, runWithoutTMPDIR)
	}
}

func TestDirAndRunDirTrailingSlashNormalization(t *testing.T) {
	custom := t.TempDir()
	t.Setenv(EnvHome, custom+string(os.PathSeparator)+string(os.PathSeparator))

	gotDir, err := Dir()
	if err != nil {
		t.Fatalf("Dir(): %v", err)
	}
	wantDir := filepath.Clean(custom)
	if gotDir != wantDir {
		t.Fatalf("Dir() = %q, want %q", gotDir, wantDir)
	}

	longDir := filepath.Join(t.TempDir(), strings.Repeat("a", 50), strings.Repeat("b", 50))
	runClean, err := RunDir(longDir)
	if err != nil {
		t.Fatalf("RunDir(clean): %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(runClean) })

	runSlash, err := RunDir(longDir + string(os.PathSeparator))
	if err != nil {
		t.Fatalf("RunDir(trailing slash): %v", err)
	}
	if runSlash != runClean {
		t.Fatalf("RunDir(trailing slash) = %q, want %q", runSlash, runClean)
	}
}

func TestRunDirRejectsSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix symlink permission test")
	}

	t.Run("short_path", func(t *testing.T) {
		dir, err := os.MkdirTemp("/tmp", "mako-sym-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		if len(filepath.Join(dir, "run")) > maxSocketPath {
			t.Fatalf("expected short path <= %d, got %q", maxSocketPath, filepath.Join(dir, "run"))
		}
		target := t.TempDir()
		if err := os.Chmod(target, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(dir, "run")); err != nil {
			t.Fatal(err)
		}
		if _, err := RunDir(dir); err == nil {
			t.Fatal("RunDir succeeded on symlinked run dir, want error")
		}
		fi, err := os.Stat(target)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o755 {
			t.Fatalf("symlink target mode changed to %o, want 0755", fi.Mode().Perm())
		}
	})

	t.Run("long_tmp_fallback", func(t *testing.T) {
		if runtime.GOOS == "android" || runtime.GOOS == "ios" {
			t.Skip("/tmp fallback is desktop Unix-only")
		}
		longDir := filepath.Join(t.TempDir(), strings.Repeat("s", 50), strings.Repeat("y", 50))
		sum := sha256.Sum256([]byte(filepath.Clean(longDir)))
		tmpRun := filepath.Join("/tmp", fmt.Sprintf("mako-%d-%s", os.Getuid(), hex.EncodeToString(sum[:6])))
		_ = os.RemoveAll(tmpRun)
		t.Cleanup(func() { _ = os.RemoveAll(tmpRun) })

		target := t.TempDir()
		if err := os.Chmod(target, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, tmpRun); err != nil {
			t.Fatal(err)
		}
		if _, err := RunDir(longDir); err == nil {
			t.Fatal("RunDir succeeded on symlinked /tmp fallback dir, want error")
		}
		fi, err := os.Stat(target)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o755 {
			t.Fatalf("symlink target mode changed to %o, want 0755", fi.Mode().Perm())
		}
	})
}

func TestLegacyRunDirAndIsSecureExistingDir(t *testing.T) {
	if runtime.GOOS == "windows" || runtime.GOOS == "android" || runtime.GOOS == "ios" {
		t.Skip("desktop Unix-only")
	}
	shortTmp, err := os.MkdirTemp("/tmp", "vf-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(shortTmp) })
	t.Setenv("TMPDIR", shortTmp)

	longDir := filepath.Join(t.TempDir(), strings.Repeat("l", 85))
	legacy := LegacyRunDir(longDir)
	if legacy == "" || !strings.HasPrefix(legacy, shortTmp+string(filepath.Separator)) {
		t.Fatalf("LegacyRunDir(%q) = %q, want prefix %q", longDir, legacy, shortTmp)
	}
	if IsSecureExistingDir(legacy) {
		t.Fatalf("IsSecureExistingDir(%q) = true before creation", legacy)
	}
	if err := os.MkdirAll(legacy, 0o700); err != nil {
		t.Fatal(err)
	}
	if !IsSecureExistingDir(legacy) {
		t.Fatalf("IsSecureExistingDir(%q) = false after creation", legacy)
	}
	linkPath := filepath.Join(shortTmp, "link-run")
	if err := os.Symlink(legacy, linkPath); err != nil {
		t.Fatal(err)
	}
	if IsSecureExistingDir(linkPath) {
		t.Fatalf("IsSecureExistingDir(%q) = true for symlink", linkPath)
	}
}

func TestRunDirPathAndSocketPathForNoSideEffects(t *testing.T) {
	// Short nonexistent dir under /tmp (no fallback) and long nonexistent dir (fallback).
	shortBase, err := os.MkdirTemp("/tmp", "mp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(shortBase) })
	shortMissing := filepath.Join(shortBase, "missing-home")
	longMissing := filepath.Join(t.TempDir(), strings.Repeat("p", 50), strings.Repeat("q", 50))

	for _, tc := range []struct {
		name string
		dir  string
	}{
		{name: "short", dir: shortMissing},
		{name: "long", dir: longMissing},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run, err := RunDirPath(tc.dir)
			if err != nil {
				t.Fatalf("RunDirPath(%q): %v", tc.dir, err)
			}
			sock, err := SocketPathFor(tc.dir)
			if err != nil {
				t.Fatalf("SocketPathFor(%q): %v", tc.dir, err)
			}
			if sock != filepath.Join(run, "daemon.sock") {
				t.Fatalf("SocketPathFor = %q, want %q", sock, filepath.Join(run, "daemon.sock"))
			}
			if _, err := os.Stat(tc.dir); !os.IsNotExist(err) {
				t.Fatalf("home dir %q unexpectedly created (stat err=%v)", tc.dir, err)
			}
			if _, err := os.Stat(run); !os.IsNotExist(err) {
				t.Fatalf("run dir %q unexpectedly created (stat err=%v)", run, err)
			}
		})
	}
}

func TestIsMakoSSHAgentSocket(t *testing.T) {
	shortHome, err := os.MkdirTemp("/tmp", "mh-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(shortHome) })
	t.Setenv(EnvHome, shortHome)

	shortRun, err := RunDirPath(shortHome)
	if err != nil {
		t.Fatal(err)
	}
	shortSASock := filepath.Join(SessionSSHAgentDir(shortRun), "sa-sess123.sock")
	shortFiltered := filepath.Join(shortRun, "ssh-agent.sock")

	longHome := filepath.Join(t.TempDir(), strings.Repeat("m", 55), strings.Repeat("n", 55))
	longRun, err := RunDirPath(longHome)
	if err != nil {
		t.Fatal(err)
	}
	longSASock := filepath.Join(SessionSSHAgentDir(longRun), "sa-abcdef0123456789.sock")

	for _, pos := range []struct {
		name string
		sock string
		dir  string
	}{
		{"short_sa_sock", shortSASock, shortHome},
		{"short_sa_sock_env_default", shortSASock, ""},
		{"short_filtered_proxy", shortFiltered, shortHome},
		{"long_tmp_sa_sock", longSASock, longHome},
		{"structural_other_home_sa", "/var/lib/other-mako/run/sa/sa-999.sock", shortHome},
		{"structural_tmp_mako_sa", "/tmp/mako-sa-501-a1b2c3/sa-xyz.sock", shortHome},
	} {
		if !IsMakoSSHAgentSocket(pos.sock, pos.dir) {
			t.Errorf("%s: IsMakoSSHAgentSocket(%q, %q) = false, want true", pos.name, pos.sock, pos.dir)
		}
	}

	if runtime.GOOS != "windows" {
		if err := os.MkdirAll(filepath.Dir(shortSASock), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(shortSASock, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		symPath := filepath.Join(t.TempDir(), "forwarded-alias.sock")
		if err := os.Symlink(shortSASock, symPath); err != nil {
			t.Fatal(err)
		}
		if !IsMakoSSHAgentSocket(symPath, shortHome) {
			t.Errorf("symlink %q -> %q was not detected as Mako SSH agent socket", symPath, shortSASock)
		}
		if err := os.Remove(shortSASock); err != nil {
			t.Fatal(err)
		}
		if !IsMakoSSHAgentSocket(symPath, shortHome) {
			t.Errorf("dangling symlink %q -> %q was not detected as Mako SSH agent socket", symPath, shortSASock)
		}
	}

	for _, neg := range []string{
		"",
		"/private/tmp/com.apple.launchd.XYZ/Listeners",
		"/tmp/ssh-XXXX123456/agent.4321",
		"/Users/alice/.gnupg/S.gpg-agent.ssh",
		"/tmp/host-agent.sock",
		"/tmp/sa-standalone.sock",
	} {
		if IsMakoSSHAgentSocket(neg, shortHome) {
			t.Errorf("IsMakoSSHAgentSocket(%q) = true, want false", neg)
		}
	}
}
