package terminfo

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ironpark/mako/pkg/fsutil"
)

const (
	// GuardBlockBegin marks the start of Mako's managed Include block in ~/.ssh/config.
	GuardBlockBegin = "# BEGIN MAKO TERMINFO"
	// GuardBlockEnd marks the end of Mako's managed Include block in ~/.ssh/config.
	GuardBlockEnd = "# END MAKO TERMINFO"
	// GuardFileName is the managed OpenSSH snippet file included by ~/.ssh/config.
	GuardFileName = "mako_terminfo_config"

	guardHeaderMarker = "# Managed by `mako terminfo`."
	guardHostsPrefix  = "# mako-terminfo-hosts:"
)

// GuardStatus reports the state of the managed OpenSSH fallback guard.
type GuardStatus struct {
	State         string   `json:"state"` // "active", "not_configured", or "incomplete"
	Active        bool     `json:"active"`
	BlockPresent  bool     `json:"block_present"`
	FilePresent   bool     `json:"file_present"`
	SSHConfigPath string   `json:"ssh_config_path"`
	GuardPath     string   `json:"guard_path"`
	IncludeTarget string   `json:"include_target"`
	FallbackTerm  string   `json:"fallback_term"`
	Hosts         []string `json:"hosts"`
	Detail        string   `json:"detail,omitempty"`
	Warnings      []string `json:"warnings,omitempty"`
}

// GuardMutationResult describes a write or dry-run mutation on the SSH guard.
type GuardMutationResult struct {
	Action        string   `json:"action"` // "configured", "unchanged", "updated", "removed", "would_configure", "would_update", "would_remove", "would_unchanged"
	Changed       bool     `json:"changed"`
	SSHConfigPath string   `json:"ssh_config_path"`
	GuardPath     string   `json:"guard_path"`
	IncludeTarget string   `json:"include_target,omitempty"`
	Hosts         []string `json:"hosts"`
	Warnings      []string `json:"warnings,omitempty"`
}

// Status combines local terminfo availability and SSH fallback guard status.
type Status struct {
	Local LocalStatus `json:"local"`
	Guard GuardStatus `json:"guard"`
}

// SetupOptions configures `mako terminfo setup`.
type SetupOptions struct {
	SSHConfigPath   string
	TerminfoDir     string
	ExplicitTermDir bool
	DryRun          bool
	Tools           ToolNames
}

// SetupResult reports the combined outcome of `mako terminfo setup`.
type SetupResult struct {
	DryRun bool                `json:"dry_run"`
	Local  LocalInstallResult  `json:"local"`
	Guard  GuardMutationResult `json:"guard"`
}

// ResolveSSHConfigPath resolves the target OpenSSH client config path,
// defaulting to ~/.ssh/config when override is empty.
func ResolveSSHConfigPath(override string) (string, error) {
	raw := strings.TrimSpace(override)
	if raw != "" {
		if strings.ContainsRune(raw, 0) || strings.ContainsAny(raw, "\"\r\n") {
			return "", errors.New("ssh config path contains invalid characters")
		}
		expanded := fsutil.ExpandHome(raw)
		abs, err := filepath.Abs(expanded)
		if err != nil {
			return "", err
		}
		clean := filepath.Clean(abs)
		if filepath.Base(clean) == GuardFileName {
			return "", fmt.Errorf("--ssh-config must not point to the managed %s file itself", GuardFileName)
		}
		return clean, nil
	}
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return "", errors.New("cannot determine home directory for ~/.ssh/config (pass --ssh-config)")
	}
	if strings.ContainsAny(home, "\"\r\n\x00") {
		return "", errors.New("home directory path contains characters unsupported in OpenSSH Include")
	}
	return filepath.Join(home, ".ssh", "config"), nil
}

// GuardFilePath returns the companion managed guard snippet path for sshConfigPath.
func GuardFilePath(sshConfigPath string) string {
	return filepath.Join(filepath.Dir(sshConfigPath), GuardFileName)
}

// includeTargetFor returns the path string written inside `Include "..."` in
// sshConfigPath. When sshConfigPath lives inside ~/.ssh, "~/.ssh/mako_terminfo_config"
// keeps ~/.ssh/config portable across home directory paths; otherwise an
// absolute forward-slash path is used so OpenSSH finds the file outside ~/.ssh.
func includeTargetFor(sshConfigPath, guardPath string) string {
	if home, err := os.UserHomeDir(); err == nil && strings.TrimSpace(home) != "" {
		defaultSSHDir := filepath.Clean(filepath.Join(home, ".ssh"))
		if filepath.Clean(filepath.Dir(sshConfigPath)) == defaultSSHDir {
			return "~/.ssh/" + filepath.Base(guardPath)
		}
	}
	return filepath.ToSlash(guardPath)
}

// NormalizeHostPattern validates raw (an SSH host alias, hostname, IP, user@host,
// or ssh://[user@]host[:port]) and extracts the host pattern to register in
// OpenSSH's `Match host` / `Match originalhost` criteria.
func NormalizeHostPattern(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", errors.New("host is required")
	}
	if strings.HasPrefix(s, "-") {
		return "", fmt.Errorf("host %q must not start with '-'", raw)
	}
	for _, r := range s {
		if r <= 0x20 || r == 0x7f {
			return "", fmt.Errorf("host %q must not contain whitespace or control characters", raw)
		}
	}

	pattern := s
	if strings.HasPrefix(strings.ToLower(s), "ssh://") {
		u, err := url.Parse(s)
		if err != nil || u.Hostname() == "" || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
			return "", fmt.Errorf("invalid SSH URI %q", raw)
		}
		if u.User != nil && strings.HasPrefix(u.User.Username(), "-") {
			return "", fmt.Errorf("SSH user in %q must not start with '-'", raw)
		}
		pattern = u.Hostname()
	} else if at := strings.LastIndexByte(s, '@'); at >= 0 {
		user := s[:at]
		host := s[at+1:]
		if user == "" || host == "" {
			return "", fmt.Errorf("invalid user@host target %q", raw)
		}
		if strings.HasPrefix(user, "-") {
			return "", fmt.Errorf("SSH user in %q must not start with '-'", raw)
		}
		pattern = host
	}

	if strings.HasPrefix(pattern, "[") && strings.HasSuffix(pattern, "]") && len(pattern) > 2 {
		pattern = pattern[1 : len(pattern)-1]
	}
	pattern = strings.ToLower(pattern)
	if err := validateGuardPattern(pattern); err != nil {
		return "", err
	}
	return pattern, nil
}

func validateGuardPattern(pattern string) error {
	if pattern == "" {
		return errors.New("host pattern is empty")
	}
	if strings.HasPrefix(pattern, "-") || strings.HasPrefix(pattern, "!") {
		return fmt.Errorf("host pattern %q must not start with %q", pattern, pattern[:1])
	}
	for _, r := range pattern {
		if r <= 0x20 || r == 0x7f {
			return fmt.Errorf("host pattern %q must not contain whitespace or control characters", pattern)
		}
		switch r {
		case ',', '"', '\'', '#', ';', '`', '$', '\\':
			return fmt.Errorf("host pattern %q contains unsupported character %q", pattern, r)
		}
	}
	return nil
}

// ValidateSSHTarget checks that raw is safe to pass as the target argument to
// OpenSSH (`ssh ... -- <target>`) and returns the normalized target alongside its
// guard pattern. Concrete SSH connection targets must not contain wildcard glob
// characters (`*` or `?`). Bracketed IPv6 shorthand outside `ssh://` URIs
// (e.g. `root@[::1]`) is normalized to `root@::1` so OpenSSH resolves it.
func ValidateSSHTarget(raw string) (target, pattern string, err error) {
	target = strings.TrimSpace(raw)
	pattern, err = NormalizeHostPattern(target)
	if err != nil {
		return "", "", err
	}
	if strings.ContainsAny(target, "*?") || strings.ContainsAny(pattern, "*?") {
		return "", "", fmt.Errorf("SSH host target %q must be a concrete host, not a wildcard pattern", raw)
	}
	if !strings.HasPrefix(strings.ToLower(target), "ssh://") {
		if at := strings.LastIndexByte(target, '@'); at >= 0 {
			host := target[at+1:]
			if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") && len(host) > 2 {
				target = target[:at+1] + host[1:len(host)-1]
			}
		} else if strings.HasPrefix(target, "[") && strings.HasSuffix(target, "]") && len(target) > 2 {
			target = target[1 : len(target)-1]
		}
	}
	return target, pattern, nil
}

func normalizeHostList(hosts []string) ([]string, error) {
	if len(hosts) == 0 {
		return []string{}, nil
	}
	seen := make(map[string]bool, len(hosts))
	out := make([]string, 0, len(hosts))
	for _, h := range hosts {
		p, err := NormalizeHostPattern(h)
		if err != nil {
			return nil, err
		}
		if seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, p)
	}
	return out, nil
}

// RenderGuardFile renders the managed OpenSSH fallback guard file contents for
// the given registered hosts.
//
// When TERM is xterm-ghostty, any SSH connection whose resolved HostName AND
// original command-line host alias are not in hosts receives
// `SetEnv TERM=xterm-256color` during OpenSSH's final Match pass (respecting
// any explicit SetEnv already set on a user Host block while resolving HostName
// aliases first). Registered hosts do not match and keep TERM=xterm-ghostty.
func RenderGuardFile(hosts []string) (string, error) {
	norm, err := normalizeHostList(hosts)
	if err != nil {
		return "", err
	}
	// Note: OpenSSH < 10 (e.g. OpenSSH 9.6p1 on Ubuntu 24.04) tokenizes
	// ssh_config lines with strdelim(), which terminates double-quoted strings at
	// the next '"' without unescaping '\"'. Keep the Match exec command completely
	// free of inner quotes and shell variable expansion.
	execCmd := fmt.Sprintf("printenv TERM | grep -qx %s", TermName)
	var b strings.Builder
	b.WriteString("# Managed by `mako terminfo`. Do not edit manually.\n")
	if len(norm) == 0 {
		b.WriteString(guardHostsPrefix + "\n")
		fmt.Fprintf(&b, "Match final exec %q\n", execCmd)
	} else {
		b.WriteString(guardHostsPrefix + " " + strings.Join(norm, ",") + "\n")
		neg := make([]string, 0, len(norm)+1)
		for _, h := range norm {
			neg = append(neg, "!"+h)
		}
		neg = append(neg, "*")
		patList := strings.Join(neg, ",")
		fmt.Fprintf(&b, "Match final host %s originalhost %s exec %q\n", patList, patList, execCmd)
	}
	fmt.Fprintf(&b, "    SetEnv TERM=%s\n", FallbackTerm)
	return b.String(), nil
}

// ParseGuardHosts extracts the registered host patterns from a managed guard
// file's contents.
func ParseGuardHosts(content string) []string {
	var fromMatch []string
	for line := range strings.SplitSeq(content, "\n") {
		trimmed := strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(trimmed, guardHostsPrefix); ok {
			raw := strings.TrimSpace(rest)
			if raw == "" {
				return []string{}
			}
			var out []string
			seen := map[string]bool{}
			for item := range strings.SplitSeq(raw, ",") {
				p, err := NormalizeHostPattern(item)
				if err == nil && !seen[p] {
					seen[p] = true
					out = append(out, p)
				}
			}
			if out == nil {
				return []string{}
			}
			return out
		}
		// Fallback parser if the metadata comment was stripped by hand.
		if strings.HasPrefix(strings.ToLower(trimmed), "match ") {
			fields := strings.Fields(trimmed)
			for i := 1; i+1 < len(fields); i++ {
				if strings.EqualFold(fields[i], "host") {
					for tok := range strings.SplitSeq(fields[i+1], ",") {
						if h, ok := strings.CutPrefix(tok, "!"); ok && h != "" && h != "*" {
							if p, err := NormalizeHostPattern(h); err == nil && !slices.Contains(fromMatch, p) {
								fromMatch = append(fromMatch, p)
							}
						}
					}
					break
				}
			}
		}
	}
	if fromMatch == nil {
		return []string{}
	}
	return fromMatch
}

func renderManagedBlock(includeTarget, newline string) string {
	return GuardBlockBegin + newline +
		fmt.Sprintf("Include %q", includeTarget) + newline +
		GuardBlockEnd
}

func detectNewline(s string) string {
	if strings.Contains(s, "\r\n") {
		return "\r\n"
	}
	return "\n"
}

type blockSpan struct {
	found      bool
	startByte  int
	endByte    int // index right after GuardBlockEnd (excluding trailing newline)
	lineEnding string
}

// locateManagedBlock finds `# BEGIN MAKO TERMINFO` ... `# END MAKO TERMINFO`
// inside content, returning an error if markers are unbalanced or duplicated.
func locateManagedBlock(content string) (blockSpan, error) {
	nl := detectNewline(content)
	var (
		inBlock    bool
		found      bool
		startByte  int
		endByte    int
		byteOffset int
	)
	lines := strings.SplitAfter(content, "\n")
	for _, rawLine := range lines {
		trimmed := strings.TrimSpace(rawLine)
		switch trimmed {
		case GuardBlockBegin:
			if inBlock {
				return blockSpan{}, fmt.Errorf("malformed SSH config: duplicate %q before %q", GuardBlockBegin, GuardBlockEnd)
			}
			if found {
				return blockSpan{}, fmt.Errorf("malformed SSH config: multiple %q blocks found", GuardBlockBegin)
			}
			inBlock = true
			startByte = byteOffset
		case GuardBlockEnd:
			if !inBlock {
				return blockSpan{}, fmt.Errorf("malformed SSH config: found %q without matching %q", GuardBlockEnd, GuardBlockBegin)
			}
			inBlock = false
			found = true
			lineNoNL := strings.TrimRight(rawLine, "\r\n")
			endByte = byteOffset + len(lineNoNL)
		}
		byteOffset += len(rawLine)
	}
	if inBlock {
		return blockSpan{}, fmt.Errorf("malformed SSH config: found %q without matching %q", GuardBlockBegin, GuardBlockEnd)
	}
	return blockSpan{
		found:      found,
		startByte:  startByte,
		endByte:    endByte,
		lineEnding: nl,
	}, nil
}

func upsertManagedBlock(existing, includeTarget string) (string, error) {
	span, err := locateManagedBlock(existing)
	if err != nil {
		return "", err
	}
	nl := span.lineEnding
	block := renderManagedBlock(includeTarget, nl)
	if span.found {
		return existing[:span.startByte] + block + existing[span.endByte:], nil
	}
	if strings.TrimSpace(existing) == "" {
		return block + nl, nil
	}
	return block + nl + nl + existing, nil
}

func stripManagedBlock(existing string) (updated string, hadBlock bool, err error) {
	span, err := locateManagedBlock(existing)
	if err != nil {
		return "", false, err
	}
	if !span.found {
		return existing, false, nil
	}
	before := existing[:span.startByte]
	after := existing[span.endByte:]
	// Consume the line break belonging to `# END MAKO TERMINFO`.
	if strings.HasPrefix(after, "\r\n") {
		after = after[2:]
	} else if strings.HasPrefix(after, "\n") {
		after = after[1:]
	}
	// If the block was at the top of the file and followed by the blank separator
	// line we inserted, consume that single blank line so setup -> remove is an
	// exact byte-for-byte round-trip.
	if strings.TrimSpace(before) == "" {
		before = ""
		if strings.HasPrefix(after, "\r\n") {
			after = after[2:]
		} else if strings.HasPrefix(after, "\n") {
			after = after[1:]
		}
	}
	return before + after, true, nil
}

func isManagedGuardFile(content string) bool {
	return strings.Contains(content, guardHeaderMarker) || strings.Contains(content, guardHostsPrefix)
}

// detectSetEnvConflicts scans user SSH config text (outside Mako's managed block)
// for SetEnv directives that do not already specify TERM=. Because OpenSSH's SetEnv
// follows first-obtained-value semantics across the entire config, any matching
// user SetEnv (even for an unrelated variable like EDITOR=vi) shadows Match final's
// `SetEnv TERM=xterm-256color`.
func detectSetEnvConflicts(cfgText string) []string {
	stripped, _, err := stripManagedBlock(cfgText)
	if err != nil {
		stripped = cfgText
	}
	var conflicts []string
	currentScope := "global"
	for rawLine := range strings.SplitSeq(stripped, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		kw := strings.ToLower(fields[0])
		if kw == "host" || kw == "match" {
			currentScope = line
			continue
		}
		if kw != "setenv" {
			continue
		}
		hasTerm := false
		for _, tok := range fields[1:] {
			cleaned := strings.Trim(tok, `"'`)
			if strings.HasPrefix(cleaned, "TERM=") {
				hasTerm = true
				break
			}
		}
		if !hasTerm {
			conflicts = append(conflicts, fmt.Sprintf(
				"%q sets SetEnv without TERM= (%s); OpenSSH first-SetEnv-wins semantics will prevent the Match final TERM=%s fallback from applying to matching hosts unless TERM= is also set there",
				currentScope, line, FallbackTerm,
			))
		}
	}
	return conflicts
}

// writeModePreservingSymlink atomically writes data to path with mode. When path
// is a symlink (e.g. managed by stow/chezmoi/home-manager), it writes atomically
// to the resolved target so the symlink itself is preserved.
func writeModePreservingSymlink(path string, data []byte, mode os.FileMode) error {
	target := path
	if fi, err := os.Lstat(path); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		resolved, rerr := filepath.EvalSymlinks(path)
		if rerr != nil {
			return fmt.Errorf("resolve symlink %s: %w", path, rerr)
		}
		target = resolved
	}
	return fsutil.WriteMode(target, data, mode)
}

func withGuardLock(sshConfigPath string, fn func() error) error {
	sshDir := filepath.Dir(sshConfigPath)
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		return fmt.Errorf("create %s: %w", sshDir, err)
	}
	lockPath := filepath.Join(sshDir, "."+GuardFileName+".lock")
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return fmt.Errorf("open guard lock %s: %w", lockPath, err)
	}
	defer f.Close()
	if err := lockFile(f); err != nil {
		return fmt.Errorf("lock %s: %w", lockPath, err)
	}
	defer unlockFile(f)
	return fn()
}

// InspectGuard inspects the managed OpenSSH fallback guard and registered hosts.
func InspectGuard(sshConfigOverride string) (GuardStatus, error) {
	sshConfigPath, err := ResolveSSHConfigPath(sshConfigOverride)
	if err != nil {
		return GuardStatus{}, err
	}
	return inspectGuardPath(sshConfigPath)
}

func inspectGuardPath(sshConfigPath string) (GuardStatus, error) {
	guardPath := GuardFilePath(sshConfigPath)
	incTarget := includeTargetFor(sshConfigPath, guardPath)

	st := GuardStatus{
		State:         "not_configured",
		SSHConfigPath: sshConfigPath,
		GuardPath:     guardPath,
		IncludeTarget: incTarget,
		FallbackTerm:  FallbackTerm,
		Hosts:         []string{},
	}

	malformed := false
	if cfgBytes, err := os.ReadFile(sshConfigPath); err == nil {
		cfgText := string(cfgBytes)
		st.Warnings = detectSetEnvConflicts(cfgText)
		span, spanErr := locateManagedBlock(cfgText)
		if spanErr != nil {
			st.State = "incomplete"
			st.Detail = spanErr.Error()
			malformed = true
		} else if span.found {
			blockText := cfgText[span.startByte:span.endByte]
			if strings.Contains(strings.ToLower(blockText), "include ") {
				st.BlockPresent = true
			} else {
				st.State = "incomplete"
				st.Detail = "managed block in SSH config is missing its Include directive"
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return GuardStatus{}, fmt.Errorf("read %s: %w", sshConfigPath, err)
	}

	if guardBytes, err := os.ReadFile(guardPath); err == nil {
		text := string(guardBytes)
		st.FilePresent = true
		if isManagedGuardFile(text) {
			st.Hosts = ParseGuardHosts(text)
		} else if st.Detail == "" {
			st.State = "incomplete"
			st.Detail = fmt.Sprintf("%s exists but does not appear to be managed by `mako terminfo`", guardPath)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return GuardStatus{}, fmt.Errorf("read %s: %w", guardPath, err)
	}

	if malformed {
		return st, nil
	}

	switch {
	case st.BlockPresent && st.FilePresent && st.Detail == "":
		st.State = "active"
		st.Active = true
	case !st.BlockPresent && !st.FilePresent:
		if st.Detail == "" {
			st.State = "not_configured"
		}
	default:
		st.State = "incomplete"
		if st.Detail == "" {
			if !st.FilePresent {
				st.Detail = fmt.Sprintf("Include block is present in %s, but %s is missing (run `mako terminfo setup` to repair)", sshConfigPath, guardPath)
			} else {
				st.Detail = fmt.Sprintf("%s exists, but Include block is missing from %s (run `mako terminfo setup` to enable)", guardPath, sshConfigPath)
			}
		}
	}
	return st, nil
}

// EnsureGuard writes or updates the managed OpenSSH fallback guard file and
// ensures sshConfigPath includes it near the top. Existing registered hosts are
// preserved when keepExistingHosts is true, merged with extraHosts.
func EnsureGuard(sshConfigOverride string, extraHosts []string, keepExistingHosts bool, dryRun bool) (GuardMutationResult, error) {
	sshConfigPath, err := ResolveSSHConfigPath(sshConfigOverride)
	if err != nil {
		return GuardMutationResult{}, err
	}
	if dryRun {
		return ensureGuardLocked(sshConfigPath, extraHosts, keepExistingHosts, true)
	}
	var res GuardMutationResult
	err = withGuardLock(sshConfigPath, func() error {
		var lerr error
		res, lerr = ensureGuardLocked(sshConfigPath, extraHosts, keepExistingHosts, false)
		return lerr
	})
	return res, err
}

func ensureGuardLocked(sshConfigPath string, extraHosts []string, keepExistingHosts bool, dryRun bool) (GuardMutationResult, error) {
	guardPath := GuardFilePath(sshConfigPath)
	incTarget := includeTargetFor(sshConfigPath, guardPath)

	var existingGuard string
	var guardExisted bool
	if b, err := os.ReadFile(guardPath); err == nil {
		existingGuard = string(b)
		guardExisted = true
		if !isManagedGuardFile(existingGuard) {
			return GuardMutationResult{}, fmt.Errorf("refusing to overwrite %s: file exists without Mako managed header", guardPath)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return GuardMutationResult{}, fmt.Errorf("read %s: %w", guardPath, err)
	}

	var combined []string
	if keepExistingHosts && guardExisted {
		combined = append(combined, ParseGuardHosts(existingGuard)...)
	}
	combined = append(combined, extraHosts...)
	hosts, err := normalizeHostList(combined)
	if err != nil {
		return GuardMutationResult{}, err
	}

	newGuard, err := RenderGuardFile(hosts)
	if err != nil {
		return GuardMutationResult{}, err
	}

	var existingCfg string
	var cfgExisted bool
	if b, err := os.ReadFile(sshConfigPath); err == nil {
		existingCfg = string(b)
		cfgExisted = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return GuardMutationResult{}, fmt.Errorf("read %s: %w", sshConfigPath, err)
	}

	spanBefore, err := locateManagedBlock(existingCfg)
	if err != nil {
		return GuardMutationResult{}, fmt.Errorf("%s: %w", sshConfigPath, err)
	}
	newCfg, err := upsertManagedBlock(existingCfg, incTarget)
	if err != nil {
		return GuardMutationResult{}, fmt.Errorf("%s: %w", sshConfigPath, err)
	}

	guardChanged := !guardExisted || existingGuard != newGuard
	cfgChanged := !cfgExisted || existingCfg != newCfg
	changed := guardChanged || cfgChanged

	var action string
	switch {
	case !changed:
		if dryRun {
			action = "would_unchanged"
		} else {
			action = "unchanged"
		}
	case !guardExisted || !spanBefore.found:
		if dryRun {
			action = "would_configure"
		} else {
			action = "configured"
		}
	default:
		if dryRun {
			action = "would_update"
		} else {
			action = "updated"
		}
	}

	res := GuardMutationResult{
		Action:        action,
		Changed:       changed,
		SSHConfigPath: sshConfigPath,
		GuardPath:     guardPath,
		IncludeTarget: incTarget,
		Hosts:         hosts,
		Warnings:      detectSetEnvConflicts(existingCfg),
	}
	if dryRun || !changed {
		return res, nil
	}

	sshDir := filepath.Dir(sshConfigPath)
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		return GuardMutationResult{}, fmt.Errorf("create %s: %w", sshDir, err)
	}
	// Write the included snippet first so OpenSSH never observes an Include
	// pointing to a half-written file.
	if guardChanged {
		if err := writeModePreservingSymlink(guardPath, []byte(newGuard), 0o600); err != nil {
			return GuardMutationResult{}, fmt.Errorf("write %s: %w", guardPath, err)
		}
	}
	if cfgChanged {
		if err := writeModePreservingSymlink(sshConfigPath, []byte(newCfg), 0o600); err != nil {
			return GuardMutationResult{}, fmt.Errorf("write %s: %w", sshConfigPath, err)
		}
	}
	return res, nil
}

// RemoveGuard removes Mako's managed Include block from sshConfigPath and
// deletes the managed guard snippet file without altering any user SSH rules.
func RemoveGuard(sshConfigOverride string) (GuardMutationResult, error) {
	sshConfigPath, err := ResolveSSHConfigPath(sshConfigOverride)
	if err != nil {
		return GuardMutationResult{}, err
	}
	// Avoid creating ~/.ssh when nothing exists at all.
	guardPath := GuardFilePath(sshConfigPath)
	_, cfgErr := os.Lstat(sshConfigPath)
	_, guardErr := os.Lstat(guardPath)
	if errors.Is(cfgErr, os.ErrNotExist) && errors.Is(guardErr, os.ErrNotExist) {
		return GuardMutationResult{
			Action:        "unchanged",
			Changed:       false,
			SSHConfigPath: sshConfigPath,
			GuardPath:     guardPath,
			Hosts:         []string{},
		}, nil
	}

	var res GuardMutationResult
	err = withGuardLock(sshConfigPath, func() error {
		var lerr error
		res, lerr = removeGuardLocked(sshConfigPath)
		return lerr
	})
	return res, err
}

func removeGuardLocked(sshConfigPath string) (GuardMutationResult, error) {
	guardPath := GuardFilePath(sshConfigPath)

	// Validate guard file ownership before mutating either file.
	guardExists := false
	if gb, err := os.ReadFile(guardPath); err == nil {
		guardExists = true
		if !isManagedGuardFile(string(gb)) {
			return GuardMutationResult{}, fmt.Errorf("refusing to remove %s: file does not have Mako managed header", guardPath)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return GuardMutationResult{}, fmt.Errorf("read %s: %w", guardPath, err)
	}

	var changed bool
	if b, err := os.ReadFile(sshConfigPath); err == nil {
		updated, hadBlock, stripErr := stripManagedBlock(string(b))
		if stripErr != nil {
			return GuardMutationResult{}, fmt.Errorf("%s: %w", sshConfigPath, stripErr)
		}
		if hadBlock {
			if err := writeModePreservingSymlink(sshConfigPath, []byte(updated), 0o600); err != nil {
				return GuardMutationResult{}, fmt.Errorf("write %s: %w", sshConfigPath, err)
			}
			changed = true
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return GuardMutationResult{}, fmt.Errorf("read %s: %w", sshConfigPath, err)
	}

	if guardExists {
		if err := os.Remove(guardPath); err == nil {
			changed = true
		} else if !errors.Is(err, os.ErrNotExist) {
			return GuardMutationResult{}, fmt.Errorf("remove %s: %w", guardPath, err)
		}
	}

	action := "unchanged"
	if changed {
		action = "removed"
	}
	return GuardMutationResult{
		Action:        action,
		Changed:       changed,
		SSHConfigPath: sshConfigPath,
		GuardPath:     guardPath,
		Hosts:         []string{},
	}, nil
}

// ListHosts returns the host patterns currently registered in the SSH guard.
func ListHosts(sshConfigOverride string) ([]string, GuardStatus, error) {
	st, err := InspectGuard(sshConfigOverride)
	if err != nil {
		return nil, GuardStatus{}, err
	}
	return slices.Clone(st.Hosts), st, nil
}

// RemoveHosts unregisters one or more host patterns from the local SSH guard.
// If the guard is not configured yet, RemoveHosts is a clean no-op.
func RemoveHosts(sshConfigOverride string, targets []string) (removed []string, remaining []string, res GuardMutationResult, err error) {
	if len(targets) == 0 {
		return nil, nil, GuardMutationResult{}, errors.New("at least one host is required")
	}
	toRemove := make(map[string]bool, len(targets))
	for _, t := range targets {
		p, normErr := NormalizeHostPattern(t)
		if normErr != nil {
			return nil, nil, GuardMutationResult{}, normErr
		}
		toRemove[p] = true
	}

	sshConfigPath, err := ResolveSSHConfigPath(sshConfigOverride)
	if err != nil {
		return nil, nil, GuardMutationResult{}, err
	}
	guardPath := GuardFilePath(sshConfigPath)
	_, cfgErr := os.Lstat(sshConfigPath)
	_, guardErr := os.Lstat(guardPath)
	if errors.Is(cfgErr, os.ErrNotExist) && errors.Is(guardErr, os.ErrNotExist) {
		return []string{}, []string{}, GuardMutationResult{
			Action:        "unchanged",
			Changed:       false,
			SSHConfigPath: sshConfigPath,
			GuardPath:     guardPath,
			Hosts:         []string{},
		}, nil
	}

	err = withGuardLock(sshConfigPath, func() error {
		// Fail loudly on malformed managed blocks in sshConfigPath rather than
		// silently reporting "unchanged".
		if cfgBytes, rerr := os.ReadFile(sshConfigPath); rerr == nil {
			if _, spanErr := locateManagedBlock(string(cfgBytes)); spanErr != nil {
				return fmt.Errorf("%s: %w", sshConfigPath, spanErr)
			}
		} else if !errors.Is(rerr, os.ErrNotExist) {
			return fmt.Errorf("read %s: %w", sshConfigPath, rerr)
		}

		st, ierr := inspectGuardPath(sshConfigPath)
		if ierr != nil {
			return ierr
		}
		if !st.FilePresent && !st.BlockPresent {
			removed = []string{}
			remaining = []string{}
			res = GuardMutationResult{
				Action:        "unchanged",
				Changed:       false,
				SSHConfigPath: st.SSHConfigPath,
				GuardPath:     st.GuardPath,
				Hosts:         []string{},
			}
			return nil
		}

		kept := make([]string, 0, len(st.Hosts))
		removedList := make([]string, 0, len(toRemove))
		for _, h := range st.Hosts {
			if toRemove[strings.ToLower(h)] {
				removedList = append(removedList, h)
				continue
			}
			kept = append(kept, h)
		}
		if len(removedList) == 0 {
			removed = []string{}
			remaining = slices.Clone(st.Hosts)
			res = GuardMutationResult{
				Action:        "unchanged",
				Changed:       false,
				SSHConfigPath: st.SSHConfigPath,
				GuardPath:     st.GuardPath,
				IncludeTarget: st.IncludeTarget,
				Hosts:         slices.Clone(st.Hosts),
			}
			return nil
		}

		// If the user manually disabled the Include block in ~/.ssh/config while
		// leaving mako_terminfo_config on disk, update only the guard file so we
		// never silently re-enable the guard in ~/.ssh/config.
		if st.FilePresent && !st.BlockPresent {
			gb, rerr := os.ReadFile(guardPath)
			if rerr != nil {
				return fmt.Errorf("read %s: %w", guardPath, rerr)
			}
			if !isManagedGuardFile(string(gb)) {
				return fmt.Errorf("refusing to overwrite %s: file exists without Mako managed header", guardPath)
			}
			rendered, rerr := RenderGuardFile(kept)
			if rerr != nil {
				return rerr
			}
			if werr := writeModePreservingSymlink(guardPath, []byte(rendered), 0o600); werr != nil {
				return fmt.Errorf("write %s: %w", guardPath, werr)
			}
			removed = removedList
			remaining = kept
			res = GuardMutationResult{
				Action:        "updated",
				Changed:       true,
				SSHConfigPath: st.SSHConfigPath,
				GuardPath:     st.GuardPath,
				IncludeTarget: st.IncludeTarget,
				Hosts:         slices.Clone(kept),
				Warnings:      st.Warnings,
			}
			return nil
		}

		mres, merr := ensureGuardLocked(sshConfigPath, kept, false, false)
		if merr != nil {
			return merr
		}
		removed = removedList
		remaining = slices.Clone(mres.Hosts)
		res = mres
		return nil
	})
	if err != nil {
		return nil, nil, GuardMutationResult{}, err
	}
	return removed, remaining, res, nil
}
