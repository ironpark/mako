package sshremote

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"github.com/ironpark/mako/internal/wire/config"
)

// SSHBinary is the OpenSSH client binary invoked by sshremote. Tests may
// override it to point at a fake ssh wrapper script.
var SSHBinary = "ssh"

// Options controls SSH command construction.
type Options struct {
	// ControlPath enables OpenSSH connection multiplexing when non-empty.
	ControlPath string
	// Interactive omits BatchMode=yes so interactive TTY sessions can run.
	Interactive bool
	// ForceTTY passes -tt to allocate a remote PTY.
	ForceTTY bool
	// ConnectTimeoutSeconds overrides ConnectTimeout (default 10).
	ConnectTimeoutSeconds int
	// NoControlMaster disables ControlMaster/ControlPersist flags (e.g. for
	// dedicated -N -L tunnel processes).
	NoControlMaster bool
}

// ControlPath returns a short Unix socket path under runDir for multiplexing
// SSH connections to hostID, kept safely under macOS's 104-byte sun_path limit.
func ControlPath(runDir, hostID string) string {
	if runDir == "" || runtime.GOOS == "windows" {
		return ""
	}
	sum := sha256.Sum256([]byte("ctrl:" + hostID))
	return filepath.Join(runDir, "ssh-c-"+hex.EncodeToString(sum[:6])+".sock")
}

// TunnelSocketPath returns a short local Unix socket path under runDir for
// forwarding a remote makod daemon's Unix socket.
func TunnelSocketPath(runDir, hostID string) string {
	sum := sha256.Sum256([]byte("tun:" + hostID))
	return filepath.Join(runDir, "ssh-d-"+hex.EncodeToString(sum[:6])+".sock")
}

// Target returns the SSH destination argument for h ("user@host" or "host").
func Target(h config.SSHHost) string {
	host := strings.TrimSpace(h.Host)
	user := strings.TrimSpace(h.User)
	if user != "" && !strings.Contains(host, "@") {
		return user + "@" + host
	}
	return host
}

// BaseArgs builds the OpenSSH CLI arguments for h up to and including
// "-- <target>". Remote command tokens may be appended after this slice.
func BaseArgs(h config.SSHHost, opts Options) ([]string, error) {
	if err := h.Validate(); err != nil {
		return nil, err
	}
	timeout := opts.ConnectTimeoutSeconds
	if timeout <= 0 {
		timeout = 10
	}
	args := make([]string, 0, 24)
	if opts.ForceTTY {
		args = append(args, "-tt")
	}
	if !opts.Interactive {
		args = append(args, "-o", "BatchMode=yes")
	}
	args = append(args,
		"-o", fmt.Sprintf("ConnectTimeout=%d", timeout),
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=3",
	)
	if opts.ControlPath != "" && !opts.NoControlMaster && runtime.GOOS != "windows" {
		args = append(args,
			"-o", "ControlMaster=auto",
			"-S", controlPathArg(opts.ControlPath),
			"-o", "ControlPersist=10m",
		)
	}
	if h.Port > 0 {
		args = append(args, "-p", strconv.Itoa(h.Port))
	}
	if id := ResolveLocalIdentityFile(strings.TrimSpace(h.IdentityFile)); id != "" {
		args = append(args, "-i", id, "-o", "IdentitiesOnly=yes")
	}
	if jump := strings.TrimSpace(h.ProxyJump); jump != "" {
		args = append(args, "-J", jump)
	}
	if len(h.ExtraArgs) > 0 {
		args = append(args, h.ExtraArgs...)
	}
	args = append(args, "--", Target(h))
	return args, nil
}

// controlPathArg is controlPath as ssh's -S flag takes it. Unlike
// -o ControlPath, which ssh splits into words as a config line, -S keeps
// the path whole, spaces and all: on macOS the run folder is in
// "Application Support". ssh still expands % tokens in it, so a literal %
// is doubled.
func controlPathArg(controlPath string) string {
	return strings.ReplaceAll(controlPath, "%", "%%")
}

// LookSSH returns the resolved ssh executable path.
func LookSSH() (string, error) {
	return exec.LookPath(SSHBinary)
}

// ShellQuote quotes s for safe interpolation in a POSIX /bin/sh command.
func ShellQuote(s string) string {
	if s == "" {
		return "''"
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// RemoteCommand is the command line that has a host's sh run script. sshd hands it
// to the account's login shell, which need not be a POSIX one: csh ends a
// quoted word at a line end and looks for history at a !, and fish reads a
// backslash before a quote in one. So the script goes without any of these,
// as printf's escapes, for sh to put back; its stdin stays the command's.
func RemoteCommand(script string) string {
	return `sh -c 'eval "shift; $(printf %b "$1")"' sh '` + remoteEscaper.Replace(script) + `'`
}

var remoteEscaper = strings.NewReplacer(`\`, `\0134`, `'`, `\0047`, "\n", `\0012`, "\r", `\0015`, `!`, `\0041`)

// ShellJoin quotes every argument and joins them with spaces for POSIX sh.
func ShellJoin(args []string) string {
	parts := make([]string, len(args))
	for i, a := range args {
		parts[i] = ShellQuote(a)
	}
	return strings.Join(parts, " ")
}

// ExpandRemotePath resolves empty, leading "~"/"~/"/"~\", or relative paths
// against remoteHome. Already-absolute paths are returned as-is.
func ExpandRemotePath(p, remoteHome string) string {
	p = strings.TrimSpace(p)
	remoteHome = strings.TrimSpace(remoteHome)
	if remoteHome == "" {
		return p
	}
	if p == "" || p == "~" {
		return remoteHome
	}
	if strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		return JoinRemotePath(remoteHome, p[2:])
	}
	if IsRemoteAbsPath(p) {
		return p
	}
	return JoinRemotePath(remoteHome, p)
}

// IsRemoteAbsPath reports whether p is an absolute path on either a POSIX host
// ("/...") or a Windows host ("C:\...", "C:/...", or UNC "\\server\share...").
func IsRemoteAbsPath(p string) bool {
	if strings.HasPrefix(p, "/") || isWindowsDriveAbs(p) {
		return true
	}
	_, _, ok := splitWindowsUNC(p)
	return ok
}

func isWindowsDriveAbs(p string) bool {
	return len(p) >= 3 &&
		((p[0] >= 'A' && p[0] <= 'Z') || (p[0] >= 'a' && p[0] <= 'z')) &&
		p[1] == ':' && (p[2] == '\\' || p[2] == '/')
}

// splitWindowsUNC splits a Windows UNC path ("\\server\share" or
// "\\server\share\rest") into its volume ("\\server\share") and remaining path.
func splitWindowsUNC(p string) (vol, rest string, ok bool) {
	if !strings.HasPrefix(p, `\\`) {
		return "", "", false
	}
	s := p[2:]
	if s == "" || s[0] == '\\' || s[0] == '/' {
		return "", "", false
	}
	i := strings.IndexAny(s, `\/`)
	if i <= 0 {
		return "", "", false
	}
	host := s[:i]
	s2 := s[i+1:]
	if s2 == "" || s2[0] == '\\' || s2[0] == '/' {
		return "", "", false
	}
	j := strings.IndexAny(s2, `\/`)
	if j < 0 {
		return `\\` + host + `\` + s2, "", true
	}
	return `\\` + host + `\` + s2[:j], s2[j:], true
}

// JoinRemotePath appends rel to base using the remote host's path separator.
func JoinRemotePath(base, rel string) string {
	if isWindowsDriveAbs(base) {
		sep := base[2]
		cleaned := path.Clean("/" + strings.ReplaceAll(base[2:], `\`, "/") + "/" + strings.ReplaceAll(rel, `\`, "/"))
		if cleaned == "/" {
			return base[:2] + string(sep)
		}
		if sep == '\\' {
			return base[:2] + strings.ReplaceAll(cleaned, "/", `\`)
		}
		return base[:2] + cleaned
	}
	if vol, rest, ok := splitWindowsUNC(base); ok {
		cleaned := path.Clean("/" + strings.ReplaceAll(rest, `\`, "/") + "/" + strings.ReplaceAll(rel, `\`, "/"))
		if cleaned == "/" {
			return vol
		}
		return vol + strings.ReplaceAll(cleaned, "/", `\`)
	}
	return path.Join(base, rel)
}

func cleanRemotePath(p string) string {
	if isWindowsDriveAbs(p) {
		sep := p[2]
		cleaned := path.Clean("/" + strings.ReplaceAll(p[2:], `\`, "/"))
		if cleaned == "/" {
			return p[:2] + string(sep)
		}
		if sep == '\\' {
			return p[:2] + strings.ReplaceAll(cleaned, "/", `\`)
		}
		return p[:2] + cleaned
	}
	if vol, rest, ok := splitWindowsUNC(p); ok {
		cleaned := path.Clean("/" + strings.ReplaceAll(rest, `\`, "/"))
		if cleaned == "/" {
			return vol
		}
		return vol + strings.ReplaceAll(cleaned, "/", `\`)
	}
	return path.Clean(p)
}

func isRemoteRootPath(cleaned string) bool {
	if cleaned == "" || cleaned == "/" {
		return true
	}
	if isWindowsDriveAbs(cleaned) && len(cleaned) == 3 {
		return true
	}
	if _, rest, ok := splitWindowsUNC(cleaned); ok && (rest == "" || rest == `\` || rest == "/") {
		return true
	}
	return false
}

func isWindowsRemotePath(p string) bool {
	if isWindowsDriveAbs(p) {
		return true
	}
	_, _, ok := splitWindowsUNC(p)
	return ok
}

func canonicalRemoteCompareKey(p string) (key string, windows bool) {
	clean := cleanRemotePath(p)
	if isWindowsRemotePath(clean) {
		return strings.ReplaceAll(clean, `\`, "/"), true
	}
	return clean, false
}

// SameRemotePath reports whether two remote paths refer to the same location,
// comparing Windows drive/UNC paths case- and separator-insensitively while
// keeping POSIX paths exact.
func SameRemotePath(a, b string) bool {
	ka, winA := canonicalRemoteCompareKey(a)
	kb, winB := canonicalRemoteCompareKey(b)
	if winA || winB {
		return strings.EqualFold(ka, kb)
	}
	return ka == kb
}

// IsRemoteSubPath reports whether child equals parent or lies beneath parent.
func IsRemoteSubPath(child, parent string) bool {
	kc, winC := canonicalRemoteCompareKey(child)
	kp, winP := canonicalRemoteCompareKey(parent)
	if winC || winP {
		if strings.EqualFold(kc, kp) {
			return true
		}
		prefix := strings.TrimRight(kp, "/") + "/"
		return len(kc) >= len(prefix) && strings.EqualFold(kc[:len(prefix)], prefix)
	}
	if kc == kp {
		return true
	}
	prefix := strings.TrimRight(kp, "/") + "/"
	return strings.HasPrefix(kc, prefix)
}

// ValidateRemoteFileOpPath verifies that raw is an absolute, non-root remote
// path and returns its cleaned form.
func ValidateRemoteFileOpPath(raw string) (string, error) {
	if !IsRemoteAbsPath(raw) {
		return "", fmt.Errorf("the path must be absolute")
	}
	clean := cleanRemotePath(raw)
	if isRemoteRootPath(clean) {
		return "", fmt.Errorf("not the root of the file system")
	}
	return clean, nil
}

// ShellExpandRemotePath returns a POSIX sh case block that expands varName
// against $HOME when empty, "~"/"~/"/"~\", or relative, while keeping POSIX
// absolute ("/..."), Windows drive ("C:/...", "C:\..."), and UNC ("\\...")
// paths untouched.
func ShellExpandRemotePath(varName, tildeValue string) string {
	if tildeValue == "" {
		tildeValue = `"$HOME"`
	}
	return fmt.Sprintf(
		`case "$%s" in ''|'~'|'~/'|'~\') %s=%s;; '~/'*|'~\'*) %s="$HOME/${%s#??}";; /*|[A-Za-z]:/*|[A-Za-z]:\\*|\\\\*) ;; *) %s="$HOME/$%s";; esac`,
		varName, varName, tildeValue, varName, varName, varName, varName,
	)
}

// ResolveLocalIdentityFile resolves a local SSH IdentityFile path. Leading
// "~"/"~/"/"~\" is expanded against the user's home directory, and relative
// paths are resolved exclusively under ~/.ssh and $HOME (never process CWD),
// requiring existing matches to be non-directory files.
func ResolveLocalIdentityFile(p string) string {
	p = expandLocalHome(strings.TrimSpace(p))
	if p == "" || filepath.IsAbs(p) {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return p
	}
	inSSH := filepath.Join(home, ".ssh", p)
	if fi, err := os.Stat(inSSH); err == nil && !fi.IsDir() {
		return inSSH
	}
	inHome := filepath.Join(home, p)
	if fi, err := os.Stat(inHome); err == nil && !fi.IsDir() {
		return inHome
	}
	if !strings.ContainsAny(p, `/\`) && p != "." && p != ".." {
		return inSSH
	}
	return inHome
}

func expandLocalHome(p string) string {
	if p == "" {
		return ""
	}
	if p == "~" || strings.HasPrefix(p, "~/") || strings.HasPrefix(p, `~\`) {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if p == "~" {
				return home
			}
			rest := p[2:]
			if strings.HasPrefix(p, `~\`) {
				rest = filepath.FromSlash(strings.ReplaceAll(rest, `\`, "/"))
			}
			return filepath.Join(home, rest)
		}
	}
	return p
}

// CleanSSHError distills verbose OpenSSH stderr into a concise single-line
// user-facing diagnostic.
func CleanSSHError(stderr string, fallback error) string {
	var best string
	for line := range strings.SplitSeq(stderr, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		// Skip benign banner/warning lines when a concrete error follows.
		if strings.HasPrefix(line, "Warning: Permanently added") {
			continue
		}
		best = line
	}
	if best != "" {
		return best
	}
	if fallback != nil {
		return fallback.Error()
	}
	return "SSH connection failed"
}
