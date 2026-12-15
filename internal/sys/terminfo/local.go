package terminfo

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/ironpark/mako/internal/sys/safeexec"
	"github.com/ironpark/mako/pkg/fsutil"
)

// ToolNames overrides external binary names for testing when non-zero.
type ToolNames struct {
	Tic     string
	Infocmp string
	SSH     string
}

func (t ToolNames) ticBin() string     { return cmp.Or(t.Tic, "tic") }
func (t ToolNames) infocmpBin() string { return cmp.Or(t.Infocmp, "infocmp") }
func (t ToolNames) sshBin() string     { return cmp.Or(t.SSH, "ssh") }

// LocalStatus describes local xterm-ghostty terminfo availability.
type LocalStatus struct {
	Term         string `json:"term"`
	Available    bool   `json:"available"`
	Source       string `json:"source"`                  // "terminfo_dir", "system", or "missing"
	TerminfoDir  string `json:"terminfo_dir"`            // resolved target terminfo directory
	CompiledPath string `json:"compiled_path,omitempty"` // compiled file path in TerminfoDir when found
	TicPath      string `json:"tic_path,omitempty"`
	InfocmpPath  string `json:"infocmp_path,omitempty"`
}

// LocalInstallResult reports the outcome of installing xterm-ghostty locally.
type LocalInstallResult struct {
	Term         string `json:"term"`
	Action       string `json:"action"` // "compiled", "would_compile", "skipped_already_present", "would_skip_already_present"
	TerminfoDir  string `json:"terminfo_dir"`
	CompiledPath string `json:"compiled_path,omitempty"`
	Detail       string `json:"detail,omitempty"`
}

// ResolveTerminfoDir resolves the target local terminfo directory:
// explicit override first, otherwise ~/.terminfo.
// It intentionally does not default to $TERMINFO because terminal emulators
// such as Ghostty export $TERMINFO pointing inside a signed app bundle or
// read-only system package directory.
func ResolveTerminfoDir(override string) (string, error) {
	raw := strings.TrimSpace(override)
	if raw != "" {
		if strings.ContainsRune(raw, 0) || strings.ContainsAny(raw, "\r\n") {
			return "", errors.New("terminfo directory path contains invalid characters")
		}
		expanded := fsutil.ExpandHome(raw)
		abs, err := filepath.Abs(expanded)
		if err != nil {
			return "", err
		}
		return filepath.Clean(abs), nil
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return "", errors.New("cannot determine home directory for ~/.terminfo (pass --terminfo-dir)")
	}
	return filepath.Join(home, ".terminfo"), nil
}

// CompiledEntryPath returns the compiled terminfo file path for term inside dir
// if present in either letter layout (<dir>/x/xterm-ghostty) or Darwin hex
// layout (<dir>/78/xterm-ghostty), or "" if not present.
func CompiledEntryPath(dir, term string) string {
	if dir == "" || term == "" {
		return ""
	}
	first := term[0]
	candidates := []string{
		filepath.Join(dir, string(first), term),
		filepath.Join(dir, fmt.Sprintf("%02x", first), term),
		filepath.Join(dir, fmt.Sprintf("%02X", first), term),
	}
	for _, p := range candidates {
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() && fi.Size() > 0 {
			return p
		}
	}
	return ""
}

// InspectLocal checks whether xterm-ghostty is available locally in terminfoDir
// (or via infocmp when explicitDir is false).
func InspectLocal(ctx context.Context, terminfoDir string, explicitDir bool, tools ToolNames) (LocalStatus, error) {
	resolvedDir, err := ResolveTerminfoDir(terminfoDir)
	if err != nil {
		return LocalStatus{}, err
	}
	st := LocalStatus{
		Term:        TermName,
		Source:      "missing",
		TerminfoDir: resolvedDir,
	}
	if p, err := exec.LookPath(tools.ticBin()); err == nil {
		st.TicPath = p
	}
	if p, err := exec.LookPath(tools.infocmpBin()); err == nil {
		st.InfocmpPath = p
	}

	if compiled := CompiledEntryPath(resolvedDir, TermName); compiled != "" {
		st.Available = true
		st.Source = "terminfo_dir"
		st.CompiledPath = compiled
		return st, nil
	}

	if st.InfocmpPath != "" {
		var args []string
		if explicitDir {
			args = []string{"-A", resolvedDir, TermName}
		} else {
			args = []string{TermName}
		}
		cmd := exec.CommandContext(ctx, st.InfocmpPath, args...)
		if err := safeexec.Run(cmd); err == nil {
			st.Available = true
			if explicitDir {
				st.Source = "terminfo_dir"
			} else {
				st.Source = "system"
			}
			return st, nil
		}
	}

	return st, nil
}

// InstallLocal compiles the embedded xterm-ghostty terminfo entry into
// terminfoDir using `tic -x -o <dir> -`. When `tic` is not installed on PATH,
// it succeeds with Action "skipped_already_present" if xterm-ghostty is already
// resolvable locally, or returns an actionable error otherwise.
func InstallLocal(ctx context.Context, terminfoDir string, explicitDir bool, dryRun bool, tools ToolNames) (LocalInstallResult, error) {
	st, err := InspectLocal(ctx, terminfoDir, explicitDir, tools)
	if err != nil {
		return LocalInstallResult{}, err
	}

	res := LocalInstallResult{
		Term:         TermName,
		TerminfoDir:  st.TerminfoDir,
		CompiledPath: st.CompiledPath,
	}

	if st.TicPath == "" {
		if st.Available {
			if dryRun {
				res.Action = "would_skip_already_present"
			} else {
				res.Action = "skipped_already_present"
			}
			res.Detail = fmt.Sprintf("%s is already available (%s); skipped compilation because %q was not found on PATH", TermName, st.Source, tools.ticBin())
			return res, nil
		}
		return LocalInstallResult{}, fmt.Errorf(
			"cannot compile %s terminfo: %q was not found on PATH and %s is not installed locally (install ncurses / ncurses-bin to provide tic)",
			TermName, tools.ticBin(), TermName,
		)
	}

	if dryRun {
		res.Action = "would_compile"
		res.Detail = fmt.Sprintf("would compile %s into %s via %s -x -o %s -", TermName, st.TerminfoDir, st.TicPath, st.TerminfoDir)
		return res, nil
	}

	if err := os.MkdirAll(st.TerminfoDir, 0o755); err != nil {
		return LocalInstallResult{}, fmt.Errorf("create terminfo directory %s: %w", st.TerminfoDir, err)
	}

	cmd := exec.CommandContext(ctx, st.TicPath, "-x", "-o", st.TerminfoDir, "-")
	cmd.Stdin = strings.NewReader(Source())
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := safeexec.Run(cmd); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return LocalInstallResult{}, fmt.Errorf("compile %s with tic: %s (%w)", TermName, msg, err)
		}
		return LocalInstallResult{}, fmt.Errorf("compile %s with tic: %w", TermName, err)
	}

	compiled := CompiledEntryPath(st.TerminfoDir, TermName)
	if compiled == "" {
		// Verify via infocmp -A <dir> if tic used a custom database format (e.g. hashed db).
		if st.InfocmpPath != "" {
			verify := exec.CommandContext(ctx, st.InfocmpPath, "-A", st.TerminfoDir, TermName)
			if verifyErr := safeexec.Run(verify); verifyErr != nil {
				return LocalInstallResult{}, fmt.Errorf("tic exited 0, but %s could not be verified in %s: %w", TermName, st.TerminfoDir, verifyErr)
			}
		} else {
			return LocalInstallResult{}, fmt.Errorf("tic exited 0, but compiled %s entry was not found in %s", TermName, st.TerminfoDir)
		}
	}

	res.Action = "compiled"
	res.CompiledPath = compiled
	return res, nil
}
