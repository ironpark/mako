package terminfo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"github.com/ironpark/mako/internal/sys/safeexec"
	"github.com/ironpark/mako/pkg/fsutil"
)

// RemoteCompileScript pipes stdin into `tic -x -` on the remote host and
// verifies that xterm-ghostty is compiled and readable afterward.
const RemoteCompileScript = `tic -x - && (infocmp xterm-ghostty >/dev/null 2>&1 || test -f "${TERMINFO:-$HOME/.terminfo}/x/xterm-ghostty" || test -f "${TERMINFO:-$HOME/.terminfo}/78/xterm-ghostty")`

// HostInstallOptions configures `mako terminfo host install`.
type HostInstallOptions struct {
	SSHConfigPath     string
	Port              int
	IdentityFile      string
	ConnectTimeoutSec int
	Tools             ToolNames
}

// HostInstallEntry records the result for a single remote host installation.
type HostInstallEntry struct {
	Target  string `json:"target"`
	Pattern string `json:"pattern"`
}

// HostInstallResult summarizes `mako terminfo host install`.
type HostInstallResult struct {
	Installed []HostInstallEntry  `json:"installed"`
	Guard     GuardMutationResult `json:"guard"`
}

// InspectStatus returns the full local terminfo and OpenSSH fallback guard status.
func InspectStatus(ctx context.Context, sshConfigOverride, terminfoDirOverride string, explicitTermDir bool, tools ToolNames) (Status, error) {
	local, err := InspectLocal(ctx, terminfoDirOverride, explicitTermDir, tools)
	if err != nil {
		return Status{}, err
	}
	guard, err := InspectGuard(sshConfigOverride)
	if err != nil {
		return Status{}, err
	}
	return Status{
		Local: local,
		Guard: guard,
	}, nil
}

// Setup installs xterm-ghostty locally and configures the OpenSSH fallback guard.
func Setup(ctx context.Context, opts SetupOptions) (SetupResult, error) {
	// Validate the SSH config path and any existing managed block before
	// compiling local terminfo so malformed inputs fail cleanly with no partial state.
	sshCfgPath, err := ResolveSSHConfigPath(opts.SSHConfigPath)
	if err != nil {
		return SetupResult{}, err
	}
	if existing, err := os.ReadFile(sshCfgPath); err == nil {
		if _, blockErr := locateManagedBlock(string(existing)); blockErr != nil {
			return SetupResult{}, fmt.Errorf("%s: %w", sshCfgPath, blockErr)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return SetupResult{}, fmt.Errorf("read %s: %w", sshCfgPath, err)
	}
	localRes, err := InstallLocal(ctx, opts.TerminfoDir, opts.ExplicitTermDir, opts.DryRun, opts.Tools)
	if err != nil {
		return SetupResult{}, err
	}
	guardRes, err := EnsureGuard(opts.SSHConfigPath, nil, true, opts.DryRun)
	if err != nil {
		return SetupResult{}, err
	}
	return SetupResult{
		DryRun: opts.DryRun,
		Local:  localRes,
		Guard:  guardRes,
	}, nil
}

// InstallHosts connects to each target host over OpenSSH, pipes the embedded
// xterm-ghostty terminfo source into `tic -x -`, verifies compilation succeeded,
// and atomically registers each host pattern in the local SSH fallback guard.
func InstallHosts(ctx context.Context, targets []string, opts HostInstallOptions) (HostInstallResult, error) {
	if len(targets) == 0 {
		return HostInstallResult{}, errors.New("at least one host is required")
	}
	if opts.Port < 0 || opts.Port > 65535 {
		return HostInstallResult{}, fmt.Errorf("SSH port %d must be 0 (default) or between 1 and 65535", opts.Port)
	}
	identity := strings.TrimSpace(opts.IdentityFile)
	if strings.ContainsRune(identity, 0) || strings.ContainsAny(identity, "\r\n") {
		return HostInstallResult{}, errors.New("identity file path contains invalid characters")
	}
	if identity != "" {
		identity = fsutil.ExpandHome(identity)
	}

	sshConfigPath, err := ResolveSSHConfigPath(opts.SSHConfigPath)
	if err != nil {
		return HostInstallResult{}, err
	}
	// Pre-validate local SSH config and guard file ownership before touching
	// any remote hosts so malformed local state fails fast.
	if existing, rerr := os.ReadFile(sshConfigPath); rerr == nil {
		if _, blockErr := locateManagedBlock(string(existing)); blockErr != nil {
			return HostInstallResult{}, fmt.Errorf("%s: %w", sshConfigPath, blockErr)
		}
	} else if !errors.Is(rerr, os.ErrNotExist) {
		return HostInstallResult{}, fmt.Errorf("read %s: %w", sshConfigPath, rerr)
	}
	guardPath := GuardFilePath(sshConfigPath)
	if gb, rerr := os.ReadFile(guardPath); rerr == nil && !isManagedGuardFile(string(gb)) {
		return HostInstallResult{}, fmt.Errorf("refusing to overwrite %s: file exists without Mako managed header", guardPath)
	} else if rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
		return HostInstallResult{}, fmt.Errorf("read %s: %w", guardPath, rerr)
	}

	// Only pass -F when the caller explicitly requested --ssh-config; otherwise
	// let OpenSSH load /etc/ssh/ssh_config, ssh_config.d/*, and ~/.ssh/config
	// normally. Resolve the -F argument once before the loop so creating the
	// file for host 1 never changes how host 2 is resolved.
	explicitSSHConfig := strings.TrimSpace(opts.SSHConfigPath) != ""
	sshConfigFlag := ""
	if explicitSSHConfig {
		if _, statErr := os.Stat(sshConfigPath); statErr == nil {
			sshConfigFlag = sshConfigPath
		} else {
			sshConfigFlag = os.DevNull
		}
	}

	entries := make([]HostInstallEntry, 0, len(targets))
	for _, raw := range targets {
		target, pattern, err := ValidateSSHTarget(raw)
		if err != nil {
			return HostInstallResult{}, err
		}
		entries = append(entries, HostInstallEntry{
			Target:  target,
			Pattern: pattern,
		})
	}

	sshBin, err := exec.LookPath(opts.Tools.sshBin())
	if err != nil {
		return HostInstallResult{}, fmt.Errorf("cannot install remote terminfo: %q was not found on PATH", opts.Tools.sshBin())
	}

	timeout := opts.ConnectTimeoutSec
	if timeout <= 0 {
		timeout = 15
	}

	var (
		installed []HostInstallEntry
		lastGuard GuardMutationResult
	)
	for _, entry := range entries {
		sshArgs := buildRemoteSSHArgs(entry.Target, sshConfigFlag, opts.Port, identity, timeout)
		cmd := exec.CommandContext(ctx, sshBin, sshArgs...)
		cmd.Stdin = strings.NewReader(Source())
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := safeexec.Run(cmd); err != nil {
			return HostInstallResult{
				Installed: installed,
				Guard:     lastGuard,
			}, fmt.Errorf("install %s on %s: %s", TermName, entry.Target, cleanSSHError(stderr.String(), err))
		}
		guardRes, guardErr := EnsureGuard(opts.SSHConfigPath, []string{entry.Pattern}, true, false)
		if guardErr != nil {
			return HostInstallResult{
				Installed: installed,
				Guard:     lastGuard,
			}, fmt.Errorf("register %s in SSH guard: %w", entry.Pattern, guardErr)
		}
		installed = append(installed, entry)
		lastGuard = guardRes
	}

	return HostInstallResult{
		Installed: installed,
		Guard:     lastGuard,
	}, nil
}

func buildRemoteSSHArgs(target, sshConfigFlag string, port int, identity string, timeoutSec int) []string {
	args := make([]string, 0, 16)
	args = append(args, "-T", "-o", "BatchMode=yes", "-o", fmt.Sprintf("ConnectTimeout=%d", timeoutSec))
	if sshConfigFlag != "" {
		args = append(args, "-F", sshConfigFlag)
	}
	if port > 0 {
		args = append(args, "-p", strconv.Itoa(port))
	}
	if identity != "" {
		args = append(args, "-i", identity, "-o", "IdentitiesOnly=yes")
	}
	args = append(args, "--", target, "sh -c "+posixShellQuote(RemoteCompileScript))
	return args
}

func posixShellQuote(s string) string {
	if s == "" {
		return "''"
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func cleanSSHError(stderr string, fallback error) string {
	var best string
	for line := range strings.SplitSeq(stderr, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "Warning: Permanently added") {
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
	return "SSH command failed"
}
