package sshremote

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/sys/safeexec"
	"github.com/ironpark/mako/internal/wire/config"
)

// DefaultRemoteMakodPath is where Mako installs makod on a remote SSH host
// when no custom RemoteBinary path is configured.
const DefaultRemoteMakodPath = "~/.mako/bin/makod"

// InstallOptions customizes how InstallMakod builds or locates and installs
// the makod binary on a remote SSH host.
type InstallOptions struct {
	// ControlPath optionally reuses an existing SSH ControlMaster socket.
	ControlPath string
	// LocalBinary, if non-empty, uploads this prebuilt makod binary directly
	// without searching or cross-compiling.
	LocalBinary string
	// SourceDir optionally overrides the Mako Go module root used for
	// cross-compiling makod.
	SourceDir string
	// DestPath overrides the remote install path (defaults to host.RemoteBinary
	// or DefaultRemoteMakodPath).
	DestPath string
	// OnProgress, if non-nil, receives human-readable status updates for UI/CLI.
	OnProgress func(step string)
}

// InstallResult describes a completed remote makod installation.
type InstallResult struct {
	RemotePath string
	Version    string
	OS         string
	Arch       string
	Method     string // "upload-local", "cross-compile", or "remote-go-install"
	Duration   time.Duration
}

// InstallMakod installs makod and its companion mako-core binary onto the
// remote SSH host h using the best available strategy:
//  1. Upload an explicitly provided LocalBinary (and sibling/local mako-core).
//  2. If remote OS/arch matches this machine, upload the local makod and
//     mako-core binaries.
//  3. If the Mako source tree and Go toolchain are available locally,
//     cross-compile `CGO_ENABLED=0 GOOS=<os> GOARCH=<arch> go build ./cmd/makod`
//     and `./cmd/mako-core` and upload them over SSH stdin.
//  4. Otherwise, if `go` is installed on the remote host, run
//     `CGO_ENABLED=0 GOBIN=<dir> go install` for both `./cmd/makod` and
//     `./cmd/mako-core`.
//
// After installation it verifies both remote binaries execute via `-version`.
func InstallMakod(ctx context.Context, h config.SSHHost, opts InstallOptions) (InstallResult, error) {
	if err := h.Validate(); err != nil {
		return InstallResult{}, err
	}
	start := time.Now()
	progress := func(msg string) {
		if opts.OnProgress != nil {
			opts.OnProgress(msg)
		}
	}

	progress("Probing remote host…")
	probe, err := Probe(ctx, h, opts.ControlPath)
	if err != nil {
		return InstallResult{}, fmt.Errorf("probe remote host: %w", err)
	}
	if probe.OS == "" || probe.Arch == "" {
		return InstallResult{}, fmt.Errorf("could not determine remote OS/arch (%q/%q)", probe.OS, probe.Arch)
	}
	if probe.OS == "windows" {
		return InstallResult{}, errors.New("automatic remote makod installation over SSH is currently supported on Linux, macOS, and BSD hosts")
	}

	dest := strings.TrimSpace(opts.DestPath)
	if dest == "" {
		dest = strings.TrimSpace(h.RemoteBinary)
	}
	if dest == "" {
		dest = DefaultRemoteMakodPath
	}
	expandedDest := ExpandRemotePath(dest, probe.Home)
	remoteCoreDest := path.Join(path.Dir(expandedDest), "mako-core")

	var method string
	var uploadPath string
	var coreUploadPath string

	switch {
	case strings.TrimSpace(opts.LocalBinary) != "":
		uploadPath = expandLocalHome(strings.TrimSpace(opts.LocalBinary))
		if st, err := os.Stat(uploadPath); err != nil || st.IsDir() {
			return InstallResult{}, fmt.Errorf("local binary %q is not a readable file", uploadPath)
		}
		method = "upload-local"
		coreUploadPath = findSiblingMakoCore(uploadPath)
		if coreUploadPath == "" && probe.OS == runtime.GOOS && probe.Arch == runtime.GOARCH {
			coreUploadPath = findLocalBinary("mako-core")
		}

	case probe.OS == runtime.GOOS && probe.Arch == runtime.GOARCH:
		if localBin := findLocalBinary("makod"); localBin != "" {
			uploadPath = localBin
			method = "upload-local"
			coreUploadPath = findSiblingMakoCore(localBin)
			if coreUploadPath == "" {
				coreUploadPath = findLocalBinary("mako-core")
			}
		}
	}

	var cleanup func()
	if uploadPath == "" || coreUploadPath == "" {
		if srcDir := findLocalSourceDir(opts.SourceDir); srcDir != "" {
			if goBin, err := exec.LookPath("go"); err == nil {
				needMakod := uploadPath == ""
				needCore := coreUploadPath == ""
				if needMakod {
					progress(fmt.Sprintf("Building makod and mako-core for %s/%s…", probe.OS, probe.Arch))
				} else {
					progress(fmt.Sprintf("Building mako-core for %s/%s…", probe.OS, probe.Arch))
				}
				tmpMakod, tmpCore, clean, err := crossCompileBinaries(ctx, goBin, srcDir, probe.OS, probe.Arch, needMakod, needCore)
				if err != nil {
					return InstallResult{}, err
				}
				cleanup = clean
				if needMakod {
					uploadPath = tmpMakod
					method = "cross-compile"
				}
				if needCore {
					coreUploadPath = tmpCore
				}
			}
		}
	}
	if cleanup != nil {
		defer cleanup()
	}

	// Install mako-core BEFORE stopping/replacing makod so a failed mako-core
	// upload or remote build never leaves the host without a runnable daemon.
	if coreUploadPath != "" {
		progress(fmt.Sprintf("Uploading mako-core to %s…", remoteCoreDest))
		if err := uploadRemoteBinary(ctx, h, opts.ControlPath, coreUploadPath, remoteCoreDest, `"$HOME/mako-core"`, false); err != nil {
			return InstallResult{}, fmt.Errorf("upload mako-core: %w", err)
		}
	}
	if uploadPath == "" || coreUploadPath == "" {
		needMakod := uploadPath == ""
		needCore := coreUploadPath == ""
		if needMakod {
			progress("Installing makod and mako-core via remote Go toolchain…")
			method = "remote-go-install"
		} else {
			progress("Installing mako-core via remote Go toolchain…")
		}
		if err := installViaRemoteGo(ctx, h, opts.ControlPath, expandedDest, needMakod, needCore); err != nil {
			return InstallResult{}, err
		}
	}
	if uploadPath != "" {
		progress(fmt.Sprintf("Uploading makod to %s…", dest))
		if err := uploadRemoteBinary(ctx, h, opts.ControlPath, uploadPath, expandedDest, `"$HOME/makod"`, true); err != nil {
			return InstallResult{}, fmt.Errorf("upload makod: %w", err)
		}
	}

	progress("Verifying remote makod and mako-core…")
	version, err := verifyRemoteMakod(ctx, h, opts.ControlPath, expandedDest)
	if err != nil {
		return InstallResult{}, fmt.Errorf("verify remote makod: %w", err)
	}

	return InstallResult{
		RemotePath: expandedDest,
		Version:    version,
		OS:         probe.OS,
		Arch:       probe.Arch,
		Method:     method,
		Duration:   time.Since(start),
	}, nil
}

func findSiblingMakoCore(makodPath string) string {
	if strings.TrimSpace(makodPath) == "" {
		return ""
	}
	name := "mako-core"
	if strings.EqualFold(filepath.Ext(makodPath), ".exe") {
		name = "mako-core.exe"
	}
	candidate := filepath.Join(filepath.Dir(makodPath), name)
	if st, err := os.Stat(candidate); err == nil && !st.IsDir() {
		return candidate
	}
	return ""
}

func findLocalBinary(baseName string) string {
	name := baseName
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	var candidates []string
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		candidates = append(candidates,
			filepath.Join(dir, name),
			filepath.Join(dir, "..", "bin", name),
		)
	}
	if cwd, err := os.Getwd(); err == nil {
		candidates = append(candidates, filepath.Join(cwd, "bin", name))
	}
	for _, c := range candidates {
		if st, err := os.Stat(c); err == nil && !st.IsDir() {
			return c
		}
	}
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	return ""
}

func findLocalSourceDir(override string) string {
	var candidates []string
	if override != "" {
		candidates = append(candidates, override)
	}
	if cwd, err := os.Getwd(); err == nil {
		candidates = append(candidates, cwd)
	}
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		candidates = append(candidates, dir, filepath.Dir(dir), filepath.Dir(filepath.Dir(dir)))
	}
	if _, file, _, ok := runtime.Caller(0); ok {
		// internal/mesh/sshremote/install.go -> repo root is ../../..
		candidates = append(candidates, filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", "..")))
	}
	for _, dir := range candidates {
		if isMakoSourceRoot(dir) {
			return dir
		}
	}
	return ""
}

func isMakoSourceRoot(dir string) bool {
	if dir == "" {
		return false
	}
	modBytes, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil || !strings.Contains(string(modBytes), "module github.com/ironpark/mako") {
		return false
	}
	for _, entry := range []string{
		filepath.Join(dir, "cmd", "makod", "main.go"),
		filepath.Join(dir, "cmd", "mako-core", "main.go"),
	} {
		st, err := os.Stat(entry)
		if err != nil || st.IsDir() {
			return false
		}
	}
	return true
}

func crossCompileBuildArgs(outPath, pkg, version string) []string {
	ldflags := fmt.Sprintf("-X github.com/ironpark/mako/internal/wire/config.Version=%s", version)
	return []string{"build", "-ldflags", ldflags, "-o", outPath, pkg}
}

func crossCompileBinary(ctx context.Context, goBin, srcDir, outPath, pkg, targetOS, targetArch string) error {
	cmd := exec.CommandContext(ctx, goBin, crossCompileBuildArgs(outPath, pkg, config.Version)...)
	cmd.Dir = srcDir
	cmd.Env = append(os.Environ(),
		"CGO_ENABLED=0",
		"GOOS="+targetOS,
		"GOARCH="+targetArch,
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := safeexec.Run(cmd); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return fmt.Errorf("%w: %s", err, msg)
		}
		return err
	}
	return nil
}

func crossCompileBinaries(ctx context.Context, goBin, srcDir, targetOS, targetArch string, needMakod, needCore bool) (makodPath, corePath string, cleanup func(), err error) {
	tmpDir, err := os.MkdirTemp("", "mako-ssh-build-*")
	if err != nil {
		return "", "", nil, err
	}
	cleanup = func() { _ = os.RemoveAll(tmpDir) }
	if needMakod {
		makodPath = filepath.Join(tmpDir, "makod")
		if err := crossCompileBinary(ctx, goBin, srcDir, makodPath, "./cmd/makod", targetOS, targetArch); err != nil {
			cleanup()
			return "", "", nil, fmt.Errorf("cross-compile makod for %s/%s: %w", targetOS, targetArch, err)
		}
	}
	if needCore {
		corePath = filepath.Join(tmpDir, "mako-core")
		if err := crossCompileBinary(ctx, goBin, srcDir, corePath, "./cmd/mako-core", targetOS, targetArch); err != nil {
			cleanup()
			return "", "", nil, fmt.Errorf("cross-compile mako-core for %s/%s: %w", targetOS, targetArch, err)
		}
	}
	return makodPath, corePath, cleanup, nil
}

func uploadRemoteBinary(ctx context.Context, h config.SSHHost, controlPath, localPath, remoteDest, tildeDefault string, stopDaemon bool) error {
	f, err := os.Open(localPath)
	if err != nil {
		return err
	}
	defer f.Close()

	stopSnippet := ""
	if stopDaemon {
		// Stop any older ~/.mako-ssh daemon so replacing the binary is clean and the
		// next reconnect starts the updated binary, then stream atomically into place.
		stopSnippet = `if [ -S "$HOME/.mako-ssh/run/daemon.sock" ]; then
  pkill -f "$_dst" >/dev/null 2>&1 || true
  rm -f "$HOME/.mako-ssh/run/daemon.sock"
fi
`
	}

	script := fmt.Sprintf(`set -e
_dst=%s
%s
_dir="$(dirname -- "$_dst")"
mkdir -p -- "$_dir"
%s_tmp="${_dst}.tmp.$$"
trap 'rm -f "$_tmp"' EXIT
cat > "$_tmp"
chmod 755 "$_tmp"
mv -f -- "$_tmp" "$_dst"
trap - EXIT`, ShellQuote(remoteDest), ShellExpandRemotePath("_dst", tildeDefault), stopSnippet)

	_, err = RunSSHStdin(ctx, h, controlPath, script, f)
	return err
}

func installRemoteGoScript(remoteDest string, withMakod, withCore bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, `%s
set -e
if ! command -v go >/dev/null 2>&1; then
  echo "neither local Mako source nor remote 'go' toolchain is available to install makod and mako-core" >&2
  exit 1
fi
_dst=%s
%s
_dir="$(dirname -- "$_dst")"
mkdir -p -- "$_dir"
`, RemotePathPrelude, ShellQuote(remoteDest), ShellExpandRemotePath("_dst", `"$HOME/makod"`))
	if withCore {
		b.WriteString(`CGO_ENABLED=0 GOBIN="$_dir" go install github.com/ironpark/mako/cmd/mako-core@latest
`)
	}
	if withMakod {
		b.WriteString(`CGO_ENABLED=0 GOBIN="$_dir" go install github.com/ironpark/mako/cmd/makod@latest
if [ "$_dir/makod" != "$_dst" ] && [ -f "$_dir/makod" ] && [ -x "$_dir/makod" ]; then
  mv -f "$_dir/makod" "$_dst"
fi
`)
	}
	return b.String()
}

func installViaRemoteGo(ctx context.Context, h config.SSHHost, controlPath, remoteDest string, withMakod, withCore bool) error {
	_, err := RunSSH(ctx, h, controlPath, installRemoteGoScript(remoteDest, withMakod, withCore))
	return err
}

func verifyRemoteBinariesScript(remoteDest string) string {
	return fmt.Sprintf(`set -e
_dst=%s
%s
_core="$(dirname -- "$_dst")/mako-core"
[ -f "$_dst" ] && [ -x "$_dst" ] || { echo "makod binary not executable at $_dst" >&2; exit 1; }
[ -f "$_core" ] && [ -x "$_core" ] || { echo "mako-core binary not executable at $_core" >&2; exit 1; }
_ver="$("$_dst" -version)"
_core_ver="$("$_core" -version)"
[ -n "$_core_ver" ] || { echo "mako-core -version produced empty output at $_core" >&2; exit 1; }
printf '%%s\n' "$_ver"`, ShellQuote(remoteDest), ShellExpandRemotePath("_dst", `"$HOME/makod"`))
}

func verifyRemoteMakod(ctx context.Context, h config.SSHHost, controlPath, remoteDest string) (string, error) {
	out, err := RunSSH(ctx, h, controlPath, verifyRemoteBinariesScript(remoteDest))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}
