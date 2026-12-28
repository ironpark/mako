package sshremote

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/wire/config"
)

func writeFakeSSH(t *testing.T, extraEnv string) string {
	t.Helper()
	fakeSSH := filepath.Join(t.TempDir(), "fake-ssh")
	sshScript := "#!/bin/sh\n" + extraEnv + `while [ $# -gt 0 ]; do
  if [ "$1" = "--" ]; then shift; shift; break; fi
  shift
done
exec /bin/sh -c "$*"
`
	if err := os.WriteFile(fakeSSH, []byte(sshScript), 0o755); err != nil {
		t.Fatal(err)
	}
	return fakeSSH
}

func TestInstallMakodUploadLocalAndVerify(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fake ssh test")
	}
	fakeSSH := writeFakeSSH(t, "")
	oldBin := SSHBinary
	SSHBinary = fakeSSH
	t.Cleanup(func() { SSHBinary = oldBin })

	// Create tiny executable scripts pretending to be compiled makod and mako-core binaries.
	localDir := t.TempDir()
	fakeMakod := filepath.Join(localDir, "makod")
	makodScript := "#!/bin/sh\nif [ \"$1\" = \"-version\" ]; then echo 'makod 0.9.0-test'; exit 0; fi\n"
	if err := os.WriteFile(fakeMakod, []byte(makodScript), 0o755); err != nil {
		t.Fatal(err)
	}
	fakeCore := filepath.Join(localDir, "mako-core")
	coreScript := "#!/bin/sh\nif [ \"$1\" = \"-version\" ]; then echo 'mako-core 0.9.0-test'; exit 0; fi\n"
	if err := os.WriteFile(fakeCore, []byte(coreScript), 0o755); err != nil {
		t.Fatal(err)
	}

	destDir := filepath.Join(t.TempDir(), "remote-home", ".mako", "bin")
	destPath := filepath.Join(destDir, "makod")
	coreDestPath := filepath.Join(destDir, "mako-core")
	var steps []string
	res, err := InstallMakod(context.Background(), config.SSHHost{
		ID:   "inst1",
		Name: "Install Host",
		Host: "install.local",
	}, InstallOptions{
		LocalBinary: fakeMakod,
		DestPath:    destPath,
		OnProgress: func(step string) {
			steps = append(steps, step)
		},
	})
	if err != nil {
		t.Fatalf("InstallMakod failed: %v", err)
	}
	if res.RemotePath != destPath {
		t.Fatalf("RemotePath = %q, want %q", res.RemotePath, destPath)
	}
	if res.Version != "makod 0.9.0-test" {
		t.Fatalf("Version = %q, want 'makod 0.9.0-test'", res.Version)
	}
	if res.Method != "upload-local" {
		t.Fatalf("Method = %q, want upload-local", res.Method)
	}
	if len(steps) < 4 {
		t.Fatalf("expected progress steps, got %v", steps)
	}
	for _, p := range []string{destPath, coreDestPath} {
		fi, err := os.Stat(p)
		if err != nil {
			t.Fatalf("installed binary missing at %q: %v", p, err)
		}
		if fi.Mode()&0o111 == 0 {
			t.Fatalf("installed binary %q not executable: mode=%v", p, fi.Mode())
		}
	}

	// Verify failing mako-core -version fails verification.
	if err := os.WriteFile(fakeCore, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := InstallMakod(context.Background(), config.SSHHost{
		ID:   "inst-bad-core",
		Name: "Install Host",
		Host: "install.local",
	}, InstallOptions{
		LocalBinary: fakeMakod,
		DestPath:    destPath,
	}); err == nil || !strings.Contains(err.Error(), "verify remote makod") {
		t.Fatalf("expected mako-core verification failure, got %v", err)
	}

	// Verify missing local binary returns a clear error.
	if _, err := InstallMakod(context.Background(), config.SSHHost{Host: "install.local"}, InstallOptions{
		LocalBinary: filepath.Join(t.TempDir(), "missing"),
	}); err == nil || !strings.Contains(err.Error(), "not a readable file") {
		t.Fatalf("expected missing local binary error, got %v", err)
	}
}

func TestFindSiblingMakoCore(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	makodPath := filepath.Join(dir, "makod")
	if err := os.WriteFile(makodPath, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := findSiblingMakoCore(makodPath); got != "" {
		t.Fatalf("findSiblingMakoCore with missing sibling = %q, want empty", got)
	}

	// A directory named mako-core must not be treated as a binary.
	corePath := filepath.Join(dir, "mako-core")
	if err := os.Mkdir(corePath, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := findSiblingMakoCore(makodPath); got != "" {
		t.Fatalf("findSiblingMakoCore with dir = %q, want empty", got)
	}
	if err := os.Remove(corePath); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(corePath, []byte("core"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := findSiblingMakoCore(makodPath); got != corePath {
		t.Fatalf("findSiblingMakoCore = %q, want %q", got, corePath)
	}

	// Windows .exe extension matching.
	winDir := t.TempDir()
	winMakod := filepath.Join(winDir, "makod.exe")
	winCore := filepath.Join(winDir, "mako-core.exe")
	if err := os.WriteFile(winMakod, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(winCore, []byte("y"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := findSiblingMakoCore(winMakod); got != winCore {
		t.Fatalf("findSiblingMakoCore(windows) = %q, want %q", got, winCore)
	}
}

func TestCrossCompileBuildArgs(t *testing.T) {
	t.Parallel()
	args := crossCompileBuildArgs("/tmp/out/mako-core", "./cmd/mako-core", "1.2.3")
	want := []string{
		"build",
		"-ldflags",
		"-X github.com/ironpark/mako/internal/wire/config.Version=1.2.3",
		"-o",
		"/tmp/out/mako-core",
		"./cmd/mako-core",
	}
	if !slices.Equal(args, want) {
		t.Fatalf("crossCompileBuildArgs = %v, want %v", args, want)
	}
}

func TestVerifyRemoteBinariesScript(t *testing.T) {
	t.Parallel()
	script := verifyRemoteBinariesScript("/home/dev/.mako/bin/makod")
	for _, want := range []string{
		`_dst='/home/dev/.mako/bin/makod'`,
		`_core="$(dirname -- "$_dst")/mako-core"`,
		`[ -f "$_dst" ] && [ -x "$_dst" ]`,
		`[ -f "$_core" ] && [ -x "$_core" ]`,
		`"$_dst" -version`,
		`"$_core" -version`,
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("verifyRemoteBinariesScript missing %q:\n%s", want, script)
		}
	}
}

func TestInstallRemoteGoScript(t *testing.T) {
	t.Parallel()
	script := installRemoteGoScript("~/.mako/bin/makod", true, true)
	for _, want := range []string{
		`CGO_ENABLED=0 GOBIN="$_dir" go install github.com/ironpark/mako/cmd/makod@latest`,
		`CGO_ENABLED=0 GOBIN="$_dir" go install github.com/ironpark/mako/cmd/mako-core@latest`,
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("installRemoteGoScript missing %q:\n%s", want, script)
		}
	}
}

func TestInstallMakodCrossCompile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fake ssh/go test")
	}

	// Pick a target OS/arch different from the host so InstallMakod takes the
	// cross-compile path rather than uploading a local binary.
	targetOS := "freebsd"
	targetArch := "amd64"
	if runtime.GOOS == "freebsd" {
		targetOS = "linux"
	}

	fakeSSH := filepath.Join(t.TempDir(), "fake-ssh")
	sshScript := `#!/bin/sh
while [ $# -gt 0 ]; do
  if [ "$1" = "--" ]; then shift; shift; break; fi
  shift
done
case "$*" in
  *"uname -s"*)
    printf 'OS=%s\nARCH=%s\nHOSTNAME=remote\nHOME=%s\nSHELL=/bin/sh\n' "$FAKE_TARGET_OS" "$FAKE_TARGET_ARCH" "$HOME"
    exit 0
    ;;
esac
exec /bin/sh -c "$*"
`
	if err := os.WriteFile(fakeSSH, []byte(sshScript), 0o755); err != nil {
		t.Fatal(err)
	}
	oldBin := SSHBinary
	SSHBinary = fakeSSH
	t.Cleanup(func() { SSHBinary = oldBin })

	// Create a minimal fake source tree and fake `go` binary to verify args/env.
	srcDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(srcDir, "go.mod"), []byte("module github.com/ironpark/mako\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, cmdName := range []string{"makod", "mako-core"} {
		dir := filepath.Join(srcDir, "cmd", cmdName)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	goLog := filepath.Join(t.TempDir(), "go-invocations.log")
	fakeGoDir := t.TempDir()
	fakeGo := filepath.Join(fakeGoDir, "go")
	goScript := `#!/bin/sh
set -e
printf 'CGO=%s GOOS=%s GOARCH=%s ARGS=%s\n' "$CGO_ENABLED" "$GOOS" "$GOARCH" "$*" >> "` + goLog + `"
out=""
pkg=""
while [ $# -gt 0 ]; do
  case "$1" in
    -o) out="$2"; shift 2 ;;
    ./cmd/*) pkg="$1"; shift ;;
    *) shift ;;
  esac
done
name="$(basename "$pkg")"
cat > "$out" <<EOF
#!/bin/sh
if [ "\$1" = "-version" ]; then echo "$name 0.9.0-xc"; exit 0; fi
EOF
chmod 755 "$out"
`
	if err := os.WriteFile(fakeGo, []byte(goScript), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("PATH", fakeGoDir+":"+os.Getenv("PATH"))
	t.Setenv("FAKE_TARGET_OS", targetOS)
	t.Setenv("FAKE_TARGET_ARCH", targetArch)

	destDir := filepath.Join(t.TempDir(), ".mako", "bin")
	destPath := filepath.Join(destDir, "makod")
	res, err := InstallMakod(context.Background(), config.SSHHost{
		ID:   "xc1",
		Name: "XC Host",
		Host: "xc.local",
	}, InstallOptions{
		SourceDir: srcDir,
		DestPath:  destPath,
	})
	if err != nil {
		t.Fatalf("InstallMakod(cross-compile) failed: %v", err)
	}
	if res.Method != "cross-compile" {
		t.Fatalf("Method = %q, want cross-compile", res.Method)
	}
	if res.Version != "makod 0.9.0-xc" {
		t.Fatalf("Version = %q, want 'makod 0.9.0-xc'", res.Version)
	}

	logData, err := os.ReadFile(goLog)
	if err != nil {
		t.Fatalf("read go log: %v", err)
	}
	logStr := string(logData)
	for _, want := range []string{
		"CGO=0 GOOS=" + targetOS + " GOARCH=" + targetArch,
		"./cmd/makod",
		"./cmd/mako-core",
	} {
		if !strings.Contains(logStr, want) {
			t.Fatalf("cross-compile go log missing %q:\n%s", want, logStr)
		}
	}

	coreDest := filepath.Join(destDir, "mako-core")
	if fi, err := os.Stat(coreDest); err != nil || fi.Mode()&0o111 == 0 {
		t.Fatalf("cross-compiled mako-core not installed executable at %q: err=%v", coreDest, err)
	}
}

func TestInstallMakodRemoteGoInstall(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fake ssh/go test")
	}

	remoteHome := t.TempDir()
	remoteGoBin := filepath.Join(remoteHome, "go", "bin")
	if err := os.MkdirAll(remoteGoBin, 0o755); err != nil {
		t.Fatal(err)
	}
	remoteGo := filepath.Join(remoteGoBin, "go")
	remoteGoScript := `#!/bin/sh
set -e
if [ "$1" = "install" ]; then
  shift
  for pkg in "$@"; do
    case "$pkg" in
      *cmd/makod*) name="makod" ;;
      *cmd/mako-core*) name="mako-core" ;;
      *) echo "unexpected pkg $pkg" >&2; exit 1 ;;
    esac
    cat > "$GOBIN/$name" <<EOF
#!/bin/sh
if [ "\$1" = "-version" ]; then echo "$name 0.9.0-remote"; exit 0; fi
EOF
    chmod 755 "$GOBIN/$name"
  done
  exit 0
fi
exit 1
`
	if err := os.WriteFile(remoteGo, []byte(remoteGoScript), 0o755); err != nil {
		t.Fatal(err)
	}

	// Ensure local exec.LookPath("go") fails so InstallMakod falls back to remote-go-install,
	// while fakeSSH restores standard POSIX utilities on the "remote" side.
	t.Setenv("PATH", t.TempDir())
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("/bin/sh missing")
	}

	fakeSSH := filepath.Join(t.TempDir(), "fake-ssh")
	oldBin := SSHBinary
	SSHBinary = fakeSSH
	t.Cleanup(func() { SSHBinary = oldBin })

	targetOS := "freebsd"
	targetArch := "amd64"
	if runtime.GOOS == "freebsd" {
		targetOS = "linux"
	}
	// fakeSSH overrides HOME and restores POSIX PATH for the simulated remote shell.
	sshScript := "#!/bin/sh\nexport HOME=" + ShellQuote(remoteHome) + "\nexport PATH=\"/bin:/usr/bin\"\n" + `while [ $# -gt 0 ]; do
  if [ "$1" = "--" ]; then shift; shift; break; fi
  shift
done
case "$*" in
  *"uname -s"*)
    printf 'OS=%s\nARCH=%s\nHOSTNAME=remote\nHOME=%s\nSHELL=/bin/sh\n' "` + targetOS + `" "` + targetArch + `" "$HOME"
    exit 0
    ;;
esac
exec /bin/sh -c "$*"
`
	if err := os.WriteFile(fakeSSH, []byte(sshScript), 0o755); err != nil {
		t.Fatal(err)
	}

	res, err := InstallMakod(context.Background(), config.SSHHost{
		ID:   "rg1",
		Name: "RemoteGo Host",
		Host: "remotego.local",
	}, InstallOptions{})
	if err != nil {
		t.Fatalf("InstallMakod(remote-go-install) failed: %v", err)
	}
	if res.Method != "remote-go-install" {
		t.Fatalf("Method = %q, want remote-go-install", res.Method)
	}
	if res.Version != "makod 0.9.0-remote" {
		t.Fatalf("Version = %q, want 'makod 0.9.0-remote'", res.Version)
	}
	wantMakod := filepath.Join(remoteHome, ".mako", "bin", "makod")
	wantCore := filepath.Join(remoteHome, ".mako", "bin", "mako-core")
	if res.RemotePath != wantMakod {
		t.Fatalf("RemotePath = %q, want %q", res.RemotePath, wantMakod)
	}
	for _, p := range []string{wantMakod, wantCore} {
		if fi, err := os.Stat(p); err != nil || fi.Mode()&0o111 == 0 {
			t.Fatalf("remote-go-installed binary missing/not executable at %q: err=%v", p, err)
		}
	}
}
