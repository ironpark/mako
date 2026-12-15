package acpbridge

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	acpgo "github.com/ironpark/acp-go"
	"github.com/ironpark/acp-go/acp1"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/acp"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/policy"
	"github.com/ironpark/mako/internal/app/daemon/bridgehost"
	"github.com/ironpark/mako/internal/sys/homefs"
	"github.com/ironpark/mako/internal/sys/safeexec"
	"github.com/ironpark/mako/internal/sys/sandbox"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const (
	maxACPFSReadBytes         = 4 << 20
	maxACPFSWriteBytes        = 8 << 20
	maxACPTerminals           = 16
	maxACPReleasedSnapshots   = 64
	defaultACPTerminalOutSize = 256 << 10
	maxACPTerminalOutSize     = 2 << 20
	acpTerminalWaitDelay      = 2 * time.Second
	acpTerminalKillGrace      = 500 * time.Millisecond
	acpPermGrantTTL           = 60 * time.Second
	maxACPPermGrants          = 64
)

type acpPermGrant struct {
	kind      string
	target    string
	expiresAt time.Time
}

type acpTerminalSnapshot struct {
	output   string
	exitCode *int32
}

// acpV1ClientFS embeds *acpV1Client and opts in to ACP v1 fs/read_text_file and
// fs/write_text_file callbacks.
type acpV1ClientFS struct {
	*acpV1Client
}

func (c *acpV1ClientFS) ReadTextFile(ctx context.Context, params *acp1.ReadTextFileRequest) (*acp1.ReadTextFileResponse, error) {
	return c.bridge.ReadTextFile(ctx, params)
}

func (c *acpV1ClientFS) WriteTextFile(ctx context.Context, params *acp1.WriteTextFileRequest) (*acp1.WriteTextFileResponse, error) {
	return c.bridge.WriteTextFile(ctx, params)
}

// acpV1ClientTerm embeds *acpV1Client and opts in to ACP v1 terminal/* callbacks.
type acpV1ClientTerm struct {
	*acpV1Client
}

func (c *acpV1ClientTerm) CreateTerminal(ctx context.Context, params *acp1.CreateTerminalRequest) (*acp1.CreateTerminalResponse, error) {
	return c.bridge.CreateTerminal(ctx, params)
}

func (c *acpV1ClientTerm) TerminalOutput(ctx context.Context, params *acp1.TerminalOutputRequest) (*acp1.TerminalOutputResponse, error) {
	return c.bridge.terminalOutput(ctx, params)
}

func (c *acpV1ClientTerm) ReleaseTerminal(ctx context.Context, params *acp1.ReleaseTerminalRequest) (*acp1.ReleaseTerminalResponse, error) {
	return c.bridge.ReleaseTerminal(ctx, params)
}

func (c *acpV1ClientTerm) WaitForTerminalExit(ctx context.Context, params *acp1.WaitForTerminalExitRequest) (*acp1.WaitForTerminalExitResponse, error) {
	return c.bridge.WaitForTerminalExit(ctx, params)
}

func (c *acpV1ClientTerm) KillTerminal(ctx context.Context, params *acp1.KillTerminalRequest) (*acp1.KillTerminalResponse, error) {
	return c.bridge.killTerminal(ctx, params)
}

// acpV1ClientFSTerm opts in to both ACP v1 fs/* and terminal/* callbacks.
type acpV1ClientFSTerm struct {
	*acpV1Client
}

func (c *acpV1ClientFSTerm) ReadTextFile(ctx context.Context, params *acp1.ReadTextFileRequest) (*acp1.ReadTextFileResponse, error) {
	return c.bridge.ReadTextFile(ctx, params)
}

func (c *acpV1ClientFSTerm) WriteTextFile(ctx context.Context, params *acp1.WriteTextFileRequest) (*acp1.WriteTextFileResponse, error) {
	return c.bridge.WriteTextFile(ctx, params)
}

func (c *acpV1ClientFSTerm) CreateTerminal(ctx context.Context, params *acp1.CreateTerminalRequest) (*acp1.CreateTerminalResponse, error) {
	return c.bridge.CreateTerminal(ctx, params)
}

func (c *acpV1ClientFSTerm) TerminalOutput(ctx context.Context, params *acp1.TerminalOutputRequest) (*acp1.TerminalOutputResponse, error) {
	return c.bridge.terminalOutput(ctx, params)
}

func (c *acpV1ClientFSTerm) ReleaseTerminal(ctx context.Context, params *acp1.ReleaseTerminalRequest) (*acp1.ReleaseTerminalResponse, error) {
	return c.bridge.ReleaseTerminal(ctx, params)
}

func (c *acpV1ClientFSTerm) WaitForTerminalExit(ctx context.Context, params *acp1.WaitForTerminalExitRequest) (*acp1.WaitForTerminalExitResponse, error) {
	return c.bridge.WaitForTerminalExit(ctx, params)
}

func (c *acpV1ClientFSTerm) KillTerminal(ctx context.Context, params *acp1.KillTerminalRequest) (*acp1.KillTerminalResponse, error) {
	return c.bridge.killTerminal(ctx, params)
}

var (
	_ acp1.FileReader      = (*acpV1ClientFS)(nil)
	_ acp1.FileWriter      = (*acpV1ClientFS)(nil)
	_ acp1.TerminalHandler = (*acpV1ClientTerm)(nil)
	_ acp1.FileReader      = (*acpV1ClientFSTerm)(nil)
	_ acp1.FileWriter      = (*acpV1ClientFSTerm)(nil)
	_ acp1.TerminalHandler = (*acpV1ClientFSTerm)(nil)
)

// acpManagedTerminal tracks one ACP v1 client-hosted terminal command.
type acpManagedTerminal struct {
	id     acp1.TerminalID
	cmd    *exec.Cmd
	tree   *bridgehost.Tree
	out    *acpTailBuffer
	exited chan struct{}

	mu         sync.Mutex
	exitStatus *acp1.TerminalExitStatus
}

// kill interrupts the terminal's command and everything it spawned, keeping
// its ID live so a WaitForTerminalExit blocked on it unwinds. On Windows, a
// Job Object handle terminates surviving background grandchildren even if the
// root command already exited; on Unix, Tree.Kill never signals -pid once the
// root command has been reaped, avoiding any reused-PID hazard.
func (mt *acpManagedTerminal) kill() {
	mt.tree.Kill(mt.exited, acpTerminalKillGrace)
}

// release kills the terminal and frees its process tree: on Windows, closing
// its job also ends what the command left running after it exited.
func (mt *acpManagedTerminal) release() {
	mt.kill()
	mt.tree.Close()
}

func (b *Bridge) effectiveTerminalWaitDelay() time.Duration {
	if b != nil && b.terminalWaitDelay > 0 {
		return b.terminalWaitDelay
	}
	return acpTerminalWaitDelay
}

// acpTailBuffer keeps at most limit bytes of terminal output, truncating from
// the beginning on valid UTF-8 rune boundaries as required by ACP v1.
type acpTailBuffer struct {
	mu        sync.Mutex
	limit     int
	buf       []byte
	truncated bool
}

func newACPTailBuffer(limit int) *acpTailBuffer {
	if limit <= 0 {
		limit = defaultACPTerminalOutSize
	}
	if limit > maxACPTerminalOutSize {
		limit = maxACPTerminalOutSize
	}
	return &acpTailBuffer{limit: limit}
}

func (b *acpTailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = append(b.buf, p...)
	if len(b.buf) > b.limit {
		drop := len(b.buf) - b.limit
		b.buf = b.buf[drop:]
		// Advance past any partial leading UTF-8 rune continuation bytes.
		for len(b.buf) > 0 && !utf8.RuneStart(b.buf[0]) {
			b.buf = b.buf[1:]
		}
		b.truncated = true
	}
	return len(p), nil
}

func (b *acpTailBuffer) Snapshot() (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return string(b.buf), b.truncated
}

// resolveACPPath resolves symlinks in path as far as its deepest existing
// ancestor, following dangling symlinks up to 40 hops.
func resolveACPPath(path string) string {
	return resolveACPPathDepth(filepath.Clean(path), 0)
}

func resolveACPPathDepth(path string, depth int) string {
	rest := ""
	for p := path; ; {
		if real, err := filepath.EvalSymlinks(p); err == nil {
			if rest == "" {
				return real
			}
			return filepath.Join(real, rest)
		}
		if info, err := os.Lstat(p); err == nil && info.Mode()&os.ModeSymlink != 0 && depth < 40 {
			if target, err := os.Readlink(p); err == nil {
				if !filepath.IsAbs(target) {
					target = filepath.Join(filepath.Dir(p), target)
				}
				resolved := resolveACPPathDepth(filepath.Clean(target), depth+1)
				if rest == "" {
					return resolved
				}
				return filepath.Join(resolved, rest)
			}
		}
		parent := filepath.Dir(p)
		if parent == p {
			return path
		}
		if rest == "" {
			rest = filepath.Base(p)
		} else {
			rest = filepath.Join(filepath.Base(p), rest)
		}
		p = parent
	}
}

// discoverGitHooksPaths collects custom core.hooksPath directories (if any)
// for the git repositories containing roots so daemon-side fs/write_text_file
// never allows writing into configured git hooks directories.
func discoverGitHooksPaths(roots []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, r := range roots {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		cmd := exec.CommandContext(ctx, "git", "-C", r, "rev-parse", "--path-format=absolute", "--git-path", "hooks")
		raw, err := safeexec.Output(cmd)
		cancel()
		if err != nil {
			continue
		}
		hp := strings.TrimSpace(string(raw))
		if hp != "" && filepath.IsAbs(hp) {
			resolved := resolveACPPath(hp)
			if !seen[resolved] {
				seen[resolved] = true
				out = append(out, resolved)
			}
		}
	}
	return out
}

// confinedACPPath validates that rawPath lies inside one of the session's
// workspace roots (lexically and after symlink resolution), is not in a
// protected Mako/SSH/sandbox directory, and (for writes) does not target any
// git control path, Mako policy/hooks file, or (when sandboxed) any
// sandbox.ProtectedDirs / ProtectedFiles / ProtectedTopDirs path.
func (b *Bridge) confinedACPPath(rawPath string, forWrite bool) (matchedRoot, rel, absPath string, err error) {
	if !filepath.IsAbs(rawPath) {
		return "", "", "", fmt.Errorf("acp fs: path %q must be absolute", rawPath)
	}
	clean := filepath.Clean(rawPath)
	resolved := resolveACPPath(clean)

	// Fail closed if Mako's own configuration directory cannot be resolved.
	makoDir, err := b.runtime().GetConfigDir()
	if err != nil || makoDir == "" {
		return "", "", "", fmt.Errorf("acp fs: cannot resolve configuration directory: %w", err)
	}
	denied := []string{makoDir}
	if runDir, rerr := b.runtime().GetRunDir(); rerr == nil && runDir != "" {
		denied = append(denied, runDir)
	}
	if sbBase, serr := homefs.SandboxBase(); serr == nil && sbBase != "" {
		denied = append(denied, sbBase)
	}
	if userHome, herr := os.UserHomeDir(); herr == nil && userHome != "" {
		denied = append(denied, filepath.Join(userHome, ".ssh"))
	}
	for _, d := range denied {
		if homefs.Within(clean, d) || homefs.Within(resolved, d) {
			return "", "", "", fmt.Errorf("acp fs: access to %q is denied", rawPath)
		}
	}

	if forWrite {
		if isProtectedControlPath(clean, "") || isProtectedControlPath(resolved, "") {
			return "", "", "", fmt.Errorf("acp fs: writing to protected git or mako control path %q is denied", rawPath)
		}
		for _, hp := range b.hooksPaths {
			if homefs.Within(clean, hp) || homefs.Within(resolved, hp) {
				return "", "", "", fmt.Errorf("acp fs: writing to git hooks path %q is denied", rawPath)
			}
		}
	}

	for _, root := range b.roots {
		cleanRoot := filepath.Clean(root)
		realRoot := resolveACPPath(cleanRoot)
		if !homefs.Within(clean, cleanRoot) || !homefs.Within(resolved, realRoot) {
			continue
		}
		relPath, err := filepath.Rel(realRoot, resolved)
		if err != nil {
			continue
		}
		relPath = filepath.Clean(relPath)
		if relPath == ".." || strings.HasPrefix(relPath, ".."+string(filepath.Separator)) || filepath.IsAbs(relPath) {
			continue
		}
		if forWrite && b.box != nil && isSandboxProtectedRel(relPath) {
			return "", "", "", fmt.Errorf("acp fs: writing to sandbox-protected path %q is denied", rawPath)
		}
		return realRoot, relPath, resolved, nil
	}
	return "", "", "", fmt.Errorf("acp fs: path %q is outside allowed workspace roots", rawPath)
}

var gitControlNames = map[string]bool{
	"config":          true,
	"config.worktree": true,
	"hooks":           true,
	"commondir":       true,
	"gitdir":          true,
	"modules":         true,
}

// isProtectedControlPath blocks writes to git control files/folders (including
// worktree admin folders and .git itself) and repository-level .mako policy or
// lifecycle hook definitions even outside the OS sandbox.
func isProtectedControlPath(p, _ string) bool {
	parts := strings.Split(filepath.ToSlash(filepath.Clean(p)), "/")
	for i := range parts {
		seg := strings.ToLower(parts[i])
		if seg == ".git" {
			// Creating/overwriting a .git file or touching any git control entry.
			if i == len(parts)-1 {
				return true
			}
			next := strings.ToLower(parts[i+1])
			if gitControlNames[next] {
				return true
			}
			if next == "worktrees" {
				if i+2 >= len(parts) || i+3 >= len(parts) {
					return true
				}
				if gitControlNames[strings.ToLower(parts[i+3])] {
					return true
				}
			}
		}
		if seg == ".gitmodules" && i == len(parts)-1 {
			return true
		}
		if seg == ".mako" && i+1 < len(parts) {
			next := strings.ToLower(parts[i+1])
			if next == "policy.toml" || next == "hooks.toml" || next == "worktree.toml" {
				return true
			}
		}
	}
	return false
}

// isSandboxProtectedRel delegates to sandbox.IsProtectedRelPath so daemon-side
// fs/write_text_file enforces the exact same ProtectedDirs, ProtectedFiles,
// ProtectedTopDirs, and ProtectedTopFiles rules as the OS sandbox profile.
func isSandboxProtectedRel(relPath string) bool {
	_, blocked := sandbox.IsProtectedRelPath(relPath)
	return blocked
}

func isReadOnlyModeID(mode string) bool {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "plan", "read-only", "readonly", "read_only":
		return true
	default:
		return false
	}
}

func (b *Bridge) IsReadOnlyMode() bool {
	b.mu.RLock()
	userMode := cmp.Or(b.userMode, b.launch.Permission)
	optMode := b.modeOpt.current
	curMode := b.currentMode
	b.mu.RUnlock()
	return isReadOnlyModeID(userMode) || isReadOnlyModeID(optMode) || isReadOnlyModeID(curMode)
}

type acpShellGrant struct {
	Argv []string    `json:"argv,omitempty"`
	Cmd  string      `json:"cmd,omitempty"`
	Cwd  string      `json:"cwd"`
	Env  [][2]string `json:"env,omitempty"`
}

func marshalShellGrant(g acpShellGrant) string {
	raw, err := json.Marshal(g)
	if err != nil {
		return ""
	}
	return string(raw)
}

func firstMapString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k].(string); ok {
			if s := strings.TrimSpace(v); s != "" {
				return s
			}
		}
	}
	return ""
}

func sortEnvMap(m map[string]string) [][2]string {
	if len(m) == 0 {
		return nil
	}
	keys := slices.Sorted(maps.Keys(m))
	out := make([][2]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, [2]string{k, m[k]})
	}
	return out
}

func extractSortedEnvPairs(v any) ([][2]string, bool) {
	if v == nil {
		return nil, true
	}
	switch ev := v.(type) {
	case map[string]string:
		return sortEnvMap(ev), true
	case map[string]any:
		m := make(map[string]string, len(ev))
		for k, val := range ev {
			s, ok := val.(string)
			if !ok {
				return nil, false
			}
			m[k] = s
		}
		return sortEnvMap(m), true
	case []acp1.EnvVariable:
		m := make(map[string]string, len(ev))
		for _, kv := range ev {
			m[kv.Name] = kv.Value
		}
		return sortEnvMap(m), true
	case []any:
		m := make(map[string]string, len(ev))
		for _, item := range ev {
			obj, ok := item.(map[string]any)
			if !ok {
				return nil, false
			}
			name, okName := obj["name"].(string)
			val, okVal := obj["value"].(string)
			if !okName || !okVal {
				return nil, false
			}
			m[name] = val
		}
		return sortEnvMap(m), true
	default:
		return nil, false
	}
}

type parsedACPShell struct {
	argv        []string
	cmd         string
	cwd         string
	resolvedCwd string
	env         [][2]string
	policyCmd   string
	detail      string
	grantKey    string
	conflict    bool
	conflictMsg string
	invalidEnv  bool
}

func compactRawShellInput(rawInput []byte, fields map[string]any) string {
	var raw []byte
	if len(rawInput) > 0 {
		var buf bytes.Buffer
		if json.Compact(&buf, rawInput) == nil {
			raw = buf.Bytes()
		} else {
			raw = bytes.TrimSpace(rawInput)
		}
	} else if len(fields) > 0 {
		raw, _ = json.Marshal(fields)
	}
	if len(raw) == 0 {
		return ""
	}
	const maxLen = 512
	if len(raw) > maxLen {
		return truncateUTF8(string(raw), maxLen) + "..."
	}
	return string(raw)
}

// parseACPShellPermission is the single authoritative parser and canonicalizer
// for ACP shell permission requests. It inspects all shell-related keys
// (command, cmd, script, program, executable, args, argv, cwd, env), fails
// closed on any conflict or malformed field, and derives the policy/display
// command string and structured grant key from the exact same parsed command.
func parseACPShellPermission(fields, canon map[string]any, rawInput []byte, title, defaultCwd string) parsedACPShell {
	var out parsedACPShell

	spec := acp.ParseShellCommand(fields)
	if spec.Conflict != "" {
		out.conflict = true
		out.conflictMsg = spec.Conflict
	} else if len(spec.Argv) > 0 {
		out.argv = spec.Argv
	} else if spec.Command != "" {
		out.cmd = spec.Command
	} else {
		// Only fall back to normalized canon/title when fields supplied no
		// shell command keys at all (and no conflict).
		if fallback := firstMapString(canon, "command"); fallback != "" {
			out.cmd = fallback
		} else if t := strings.TrimSpace(title); t != "" {
			out.cmd = t
		}
	}

	if v, exists := fields["cwd"]; exists && v != nil {
		s, ok := v.(string)
		if !ok {
			out.conflict = true
			if out.conflictMsg == "" {
				out.conflictMsg = `non-string "cwd" field`
			}
		} else {
			out.cwd = strings.TrimSpace(s)
		}
	}
	if out.cwd == "" && !out.conflict {
		out.cwd = firstMapString(canon, "cwd")
	}
	effCwd := out.cwd
	if effCwd == "" {
		effCwd = defaultCwd
	} else if !filepath.IsAbs(effCwd) && defaultCwd != "" {
		effCwd = filepath.Join(defaultCwd, effCwd)
	}
	if effCwd != "" {
		out.resolvedCwd = resolveACPPath(filepath.Clean(effCwd))
	}

	rawEnv, hasEnv := fields["env"]
	if !hasEnv || rawEnv == nil {
		rawEnv, hasEnv = canon["env"]
	}
	if hasEnv && rawEnv != nil {
		sortedEnv, ok := extractSortedEnvPairs(rawEnv)
		if !ok {
			out.invalidEnv = true
		} else {
			out.env = sortedEnv
		}
	}

	if out.conflict || out.invalidEnv {
		reason := out.conflictMsg
		if reason == "" && out.invalidEnv {
			reason = "invalid env field"
		}
		snippet := compactRawShellInput(rawInput, fields)
		if snippet != "" {
			out.detail = fmt.Sprintf("Warning: %s: %s", reason, snippet)
		} else {
			out.detail = fmt.Sprintf("Warning: %s", reason)
		}
		out.policyCmd = out.detail
		out.grantKey = ""
		return out
	}

	var cmdLine string
	if len(out.argv) > 0 {
		cmdLine = agentspec.CommandLine(out.argv)
		out.policyCmd = formatEnvPrefixedCommand(cmdLine, out.env)
		out.grantKey = marshalShellGrant(acpShellGrant{
			Argv: out.argv,
			Cwd:  out.resolvedCwd,
			Env:  out.env,
		})
	} else if out.cmd != "" {
		cmdLine = out.cmd
		out.policyCmd = formatEnvPrefixedCommand(cmdLine, out.env)
		out.grantKey = marshalShellGrant(acpShellGrant{
			Cmd: out.cmd,
			Cwd: out.resolvedCwd,
			Env: out.env,
		})
	}

	out.detail = out.policyCmd
	if out.detail != "" && out.cwd != "" && out.resolvedCwd != "" &&
		(defaultCwd == "" || out.resolvedCwd != resolveACPPath(filepath.Clean(defaultCwd))) {
		out.detail = fmt.Sprintf("%s (cwd: %s)", out.detail, out.cwd)
	}
	return out
}

// buildACPApprovalInput derives the JSON payload stored in Approval.Input for
// an ACP RequestPermission card. For shell calls, raw agent input is never
// forwarded verbatim as top-level "command" because conflicting or split
// command/args/argv/env fields would render a misleading command in the UI:
//   - On conflict or invalid env: wrap valid JSON rawInput under "raw_input"
//     (with no top-level "command" key) so the UI falls back to Approval.Detail
//     while keeping the Arguments toggle available, or return nil if rawInput
//     is not valid JSON.
//   - On valid, non-conflicting shell input: emit canonical {"command": detail}
//     plus optional "cwd" and "description", omitting raw "args"/"argv".
func buildACPApprovalInput(kind, detail string, shellPerm parsedACPShell, fields, canon map[string]any, rawInput []byte) json.RawMessage {
	if kind == protocol.ToolShell {
		if shellPerm.conflict || shellPerm.invalidEnv {
			trimmed := bytes.TrimSpace(rawInput)
			if len(trimmed) > 0 && json.Valid(trimmed) {
				out, err := json.Marshal(map[string]any{
					"raw_input": json.RawMessage(trimmed),
				})
				if err == nil {
					return out
				}
			}
			return nil
		}
		m := map[string]any{}
		if detail != "" {
			m["command"] = detail
		}
		if shellPerm.cwd != "" {
			m["cwd"] = shellPerm.cwd
		}
		if desc, ok := fields["description"].(string); ok && strings.TrimSpace(desc) != "" {
			m["description"] = desc
		}
		if len(m) == 0 {
			return nil
		}
		out, err := json.Marshal(m)
		if err != nil {
			return nil
		}
		return out
	}
	if len(rawInput) > 0 {
		return rawInput
	}
	if len(canon) > 0 {
		out, _ := json.Marshal(canon)
		return out
	}
	return nil
}

// RecordPermGrant records a short-lived single-use v1 permission grant from canon.
func (b *Bridge) RecordPermGrant(kind string, canon map[string]any) {
	b.RecordPermGrantWithFields(kind, canon, canon)
}

func (b *Bridge) recordPermGrantKey(grantKind, target string) {
	if grantKind == "" || target == "" {
		return
	}
	now := time.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	b.prunePermGrantsLocked(now)
	if len(b.permGrants) >= maxACPPermGrants {
		b.permGrants = b.permGrants[len(b.permGrants)-maxACPPermGrants+1:]
	}
	b.permGrants = append(b.permGrants, acpPermGrant{
		kind:      grantKind,
		target:    target,
		expiresAt: now.Add(acpPermGrantTTL),
	})
}

// RecordPermGrantWithFields records a short-lived single-use v1 permission grant
// derived from an explicitly approved RequestPermission call.
func (b *Bridge) RecordPermGrantWithFields(kind string, fields, canon map[string]any) {
	if len(canon) == 0 && len(fields) == 0 {
		return
	}
	var grantKind, target string
	switch kind {
	case protocol.ToolWrite, protocol.ToolEdit:
		rawPath, _ := canon["file_path"].(string)
		if strings.TrimSpace(rawPath) == "" {
			rawPath, _ = canon["path"].(string)
		}
		rawPath = strings.TrimSpace(rawPath)
		if rawPath == "" {
			return
		}
		if !filepath.IsAbs(rawPath) && b.project != "" {
			rawPath = filepath.Join(b.project, rawPath)
		}
		grantKind = protocol.ToolWrite
		target = resolveACPPath(filepath.Clean(rawPath))
	case protocol.ToolShell:
		parsed := parseACPShellPermission(fields, canon, nil, "", b.project)
		if parsed.conflict || parsed.invalidEnv || parsed.grantKey == "" {
			return
		}
		grantKind = protocol.ToolShell
		target = parsed.grantKey
	default:
		return
	}
	b.recordPermGrantKey(grantKind, target)
}

func (b *Bridge) consumePermGrant(kind string, targets ...string) bool {
	now := time.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	b.prunePermGrantsLocked(now)
	for i, g := range b.permGrants {
		if g.kind != kind {
			continue
		}
		for _, want := range targets {
			if want != "" && g.target == want {
				b.permGrants = slices.Delete(b.permGrants, i, i+1)
				return true
			}
		}
	}
	return false
}

// PermGrantCount returns the number of currently tracked single-use permission grants.
func (b *Bridge) PermGrantCount() int {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return len(b.permGrants)
}

func (b *Bridge) prunePermGrantsLocked(now time.Time) {
	if len(b.permGrants) == 0 {
		return
	}
	b.permGrants = slices.DeleteFunc(b.permGrants, func(g acpPermGrant) bool {
		return !g.expiresAt.After(now)
	})
}

func (b *Bridge) promptV1Approval(ctx context.Context, toolName, kind, detail string, canon map[string]any) error {
	s := b.session()
	if s == nil {
		return fmt.Errorf("acp: %s requires user approval (denied in non-interactive session)", toolName)
	}
	b.permMu.Lock()
	defer b.permMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	shownInput, _ := json.Marshal(canon)
	ans := b.hooks().AskApproval(ctx, s, toolName, kind, detail, shownInput, nil)
	if ans.Cancelled {
		return fmt.Errorf("acp: %s approval cancelled", toolName)
	}
	if ans.Decision != protocol.DecisionAllow {
		if msg := strings.TrimSpace(ans.Message); msg != "" {
			return fmt.Errorf("acp: %s denied: %s", toolName, msg)
		}
		return fmt.Errorf("acp: %s denied by user", toolName)
	}
	return nil
}

// authorizeV1Tool enforces Mako permission policies, session permission mode
// (YOLO vs interactive / read-only), and single-use RequestPermission grants
// for ACP v1 fs/* and terminal/create callbacks.
func (b *Bridge) authorizeV1Tool(
	ctx context.Context,
	toolName, kind, detail string,
	canon map[string]any,
	promptWhenUnmatched bool,
	grantTargets ...string,
) error {
	cfgDir, err := b.policyConfigDir()
	if err != nil {
		return fmt.Errorf("acp: cannot resolve policy config dir: %w", err)
	}
	dec, perr := policy.Evaluate(cfgDir, b.project, policy.Call{
		Agent: b.agentName,
		Tool:  toolName,
		Kind:  kind,
		Input: canon,
		Dir:   b.project,
	})
	if dec.Matched && dec.Action == policy.ActionDeny {
		_ = policy.AppendAudit(cfgDir, policy.AuditEntry{
			Session: b.sessionID,
			Agent:   b.agentName,
			Tool:    toolName,
			Detail:  detail,
			Action:  dec.Action,
			RuleID:  dec.Rule.ID,
			Rule:    dec.Rule.Name,
		})
		if dec.Reason != "" {
			return errors.New(dec.Reason)
		}
		return fmt.Errorf("acp: %s blocked by permission policy", toolName)
	}
	if perr != nil {
		// Fail closed when policy rules are unreadable or invalid.
		b.runtime().Logger().Warn("acp v1: policy unreadable; denying call", "session", b.sessionID, "tool", toolName, "err", perr)
		return fmt.Errorf("acp: permission policy could not be evaluated: %w", perr)
	}
	if dec.Matched {
		_ = policy.AppendAudit(cfgDir, policy.AuditEntry{
			Session: b.sessionID,
			Agent:   b.agentName,
			Tool:    toolName,
			Detail:  detail,
			Action:  dec.Action,
			RuleID:  dec.Rule.ID,
			Rule:    dec.Rule.Name,
		})
		if dec.Action == policy.ActionAllow {
			if (kind == protocol.ToolWrite || kind == protocol.ToolShell) && b.IsReadOnlyMode() {
				return b.promptV1Approval(ctx, toolName, kind, detail, canon)
			}
			return nil
		}
		// Any non-allow, non-deny matched action (e.g. ask) must always prompt,
		// even in YOLO mode.
		return b.promptV1Approval(ctx, toolName, kind, detail, canon)
	}
	if !promptWhenUnmatched {
		return nil
	}
	if b.launch.Permission == agentspec.PermissionYOLO && !b.IsReadOnlyMode() {
		_ = policy.AppendAudit(cfgDir, policy.AuditEntry{
			Session: b.sessionID,
			Agent:   b.agentName,
			Tool:    toolName,
			Detail:  detail,
			Action:  policy.ActionAllow,
			RuleID:  "yolo",
			Rule:    "YOLO mode",
		})
		return nil
	}
	if b.consumePermGrant(kind, grantTargets...) {
		return nil
	}
	return b.promptV1Approval(ctx, toolName, kind, detail, canon)
}

func (b *Bridge) evaluateStrictFSPolicy(toolName, kind, absPath string) error {
	cfgDir, err := b.policyConfigDir()
	if err != nil {
		return fmt.Errorf("acp fs: cannot resolve policy config dir: %w", err)
	}
	canon := map[string]any{
		"path":      absPath,
		"file_path": absPath,
	}
	dec, perr := policy.Evaluate(cfgDir, b.project, policy.Call{
		Agent: b.agentName,
		Tool:  toolName,
		Kind:  kind,
		Input: canon,
		Dir:   b.project,
	})
	if dec.Matched && dec.Action != policy.ActionAllow {
		_ = policy.AppendAudit(cfgDir, policy.AuditEntry{
			Session: b.sessionID,
			Agent:   b.agentName,
			Tool:    toolName,
			Detail:  absPath,
			Action:  dec.Action,
			RuleID:  dec.Rule.ID,
			Rule:    dec.Rule.Name,
		})
		if dec.Reason != "" {
			return errors.New(dec.Reason)
		}
		return fmt.Errorf("acp fs: %s blocked by permission policy", toolName)
	}
	if perr != nil {
		// Fail closed when policy rules are unreadable or invalid.
		b.runtime().Logger().Warn("acp fs: policy unreadable; denying call", "session", b.sessionID, "tool", toolName, "err", perr)
		return fmt.Errorf("acp fs: permission policy could not be evaluated: %w", perr)
	}
	return nil
}

func (b *Bridge) ReadTextFile(ctx context.Context, params *acp1.ReadTextFileRequest) (*acp1.ReadTextFileResponse, error) {
	if params == nil {
		return nil, acpgo.InvalidParams("acp fs: missing read request")
	}
	rootPath, rel, absPath, err := b.confinedACPPath(params.Path, false)
	if err != nil {
		return nil, acpgo.InvalidParams(err.Error())
	}
	if rel == "." {
		return nil, acpgo.InvalidParams(fmt.Sprintf("acp fs: %q is a directory", params.Path))
	}
	canon := map[string]any{
		"path":      absPath,
		"file_path": absPath,
	}
	// Non-local remote ACP endpoints run off this machine; require explicit
	// policy or user approval before returning workspace file contents.
	promptWhenUnmatched := b.launch.IsRemoteACP() && b.launch.ACP != nil && !b.launch.ACP.LocalEndpoint()
	if err := b.authorizeV1Tool(ctx, "fs/read_text_file", protocol.ToolRead, absPath, canon, promptWhenUnmatched); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return nil, err
	}
	defer root.Close()

	dir, base := filepath.Split(rel)
	leafDir, err := sandbox.OpenConfinedDir(root, dir, sandbox.ConfinedDirOptions{
		CreateDirs: false,
	})
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, acpgo.ResourceNotFound(params.Path)
		}
		return nil, err
	}
	defer leafDir.Close()

	linfo, err := leafDir.Lstat(base)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, acpgo.ResourceNotFound(params.Path)
		}
		return nil, err
	}
	if linfo.Mode()&fs.ModeSymlink != 0 {
		return nil, acpgo.InvalidParams(fmt.Sprintf("acp fs: refusing to read through symlink %q", params.Path))
	}
	if err := checkRegularNoHardlink(linfo); err != nil {
		return nil, acpgo.InvalidParams(fmt.Sprintf("acp fs: %q: %v", params.Path, err))
	}
	f, err := openRootReadNonBlock(leafDir, base)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, acpgo.ResourceNotFound(params.Path)
		}
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(linfo, fi) {
		return nil, acpgo.InvalidParams(fmt.Sprintf("acp fs: %q changed concurrently during open", params.Path))
	}
	if err := checkRegularNoHardlink(fi); err != nil {
		return nil, acpgo.InvalidParams(fmt.Sprintf("acp fs: %q: %v", params.Path, err))
	}
	data, err := io.ReadAll(io.LimitReader(f, maxACPFSReadBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxACPFSReadBytes {
		return nil, fmt.Errorf("acp fs: %q exceeds maximum read size (%d bytes)", params.Path, maxACPFSReadBytes)
	}
	content := sliceLines(string(data), params.Line, params.Limit)
	return &acp1.ReadTextFileResponse{Content: content}, nil
}

func sliceLines(text string, linePtr, limitPtr *uint32) string {
	if linePtr == nil && limitPtr == nil {
		return text
	}
	lines := strings.SplitAfter(text, "\n")
	start := 0
	if linePtr != nil && *linePtr > 1 {
		start = int(*linePtr) - 1
	}
	if start >= len(lines) {
		return ""
	}
	lines = lines[start:]
	if limitPtr != nil {
		limit := int(*limitPtr)
		if limit < len(lines) {
			lines = lines[:limit]
		}
	}
	return strings.Join(lines, "")
}

func (b *Bridge) WriteTextFile(ctx context.Context, params *acp1.WriteTextFileRequest) (*acp1.WriteTextFileResponse, error) {
	if params == nil {
		return nil, acpgo.InvalidParams("acp fs: missing write request")
	}
	if len(params.Content) > maxACPFSWriteBytes {
		return nil, acpgo.InvalidParams(fmt.Sprintf("acp fs: write exceeds maximum size (%d bytes)", maxACPFSWriteBytes))
	}
	rootPath, rel, absPath, err := b.confinedACPPath(params.Path, true)
	if err != nil {
		return nil, acpgo.InvalidParams(err.Error())
	}
	if rel == "." {
		return nil, acpgo.InvalidParams(fmt.Sprintf("acp fs: cannot overwrite root directory %q", params.Path))
	}
	canon := map[string]any{
		"path":      absPath,
		"file_path": absPath,
	}
	if err := b.authorizeV1Tool(ctx, "fs/write_text_file", protocol.ToolWrite, absPath, canon, true, absPath); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return nil, err
	}
	defer root.Close()

	if err := sandbox.WriteConfinedFile(root, rel, []byte(params.Content), sandbox.ConfinedWriteOptions{
		CreateDirs:    true,
		DirPerm:       0o755,
		FilePerm:      0o644,
		PreservePerm:  true,
		DenyProtected: b.box != nil,
		DenyGit:       true,
		TempPrefix:    ".mako-acp-",
	}); err != nil {
		return nil, fmt.Errorf("acp fs: %w", err)
	}
	return &acp1.WriteTextFileResponse{}, nil
}

func (b *Bridge) CreateTerminal(ctx context.Context, params *acp1.CreateTerminalRequest) (*acp1.CreateTerminalResponse, error) {
	if params == nil || strings.TrimSpace(params.Command) == "" {
		return nil, acpgo.InvalidParams("acp terminal: command is required")
	}
	cwd := b.project
	if reqCwd := strings.TrimSpace(params.GetCwd()); reqCwd != "" {
		_, _, resolvedCwd, cerr := b.confinedACPPath(reqCwd, false)
		if cerr != nil {
			if strings.Contains(cerr.Error(), "outside allowed workspace roots") {
				return nil, acpgo.InvalidParams(fmt.Sprintf("acp terminal: cwd %q is outside workspace roots", reqCwd))
			}
			return nil, acpgo.InvalidParams(fmt.Sprintf("acp terminal: %v", cerr))
		}
		cwd = resolvedCwd
	}

	sortedEnv, err := validateTerminalEnv(params.Env)
	if err != nil {
		return nil, acpgo.InvalidParams(err.Error())
	}

	rawArgv := append([]string{params.Command}, params.Args...)
	cmdLine := agentspec.CommandLine(rawArgv)
	policyCmdLine := formatEnvPrefixedCommand(cmdLine, sortedEnv)
	_, normCanon := acp.NormalizeTool("execute", "", map[string]any{
		"command": params.Command,
		"args":    params.Args,
	}, nil)
	normCmd, _ := normCanon["command"].(string)

	resolvedCwd := ""
	if cwd != "" {
		resolvedCwd = resolveACPPath(filepath.Clean(cwd))
	}
	canon := map[string]any{
		"command": policyCmdLine,
	}
	if resolvedCwd != "" {
		canon["cwd"] = resolvedCwd
	}
	detail := policyCmdLine
	if resolvedCwd != "" && (b.project == "" || resolvedCwd != resolveACPPath(filepath.Clean(b.project))) {
		detail = fmt.Sprintf("%s (cwd: %s)", detail, cwd)
	}
	grantTargets := []string{
		marshalShellGrant(acpShellGrant{Argv: rawArgv, Cwd: resolvedCwd, Env: sortedEnv}),
		marshalShellGrant(acpShellGrant{Cmd: cmdLine, Cwd: resolvedCwd, Env: sortedEnv}),
	}
	if normCmd != "" && normCmd != cmdLine {
		grantTargets = append(grantTargets, marshalShellGrant(acpShellGrant{Cmd: normCmd, Cwd: resolvedCwd, Env: sortedEnv}))
	}
	if err := b.authorizeV1Tool(ctx, "terminal/create", protocol.ToolShell, detail, canon, true, grantTargets...); err != nil {
		return nil, err
	}

	argv := rawArgv
	if b.box != nil {
		wrapped, err := b.runtime().EffectiveConfinement().Command(*b.box, argv)
		if err != nil {
			return nil, fmt.Errorf("acp terminal: sandbox: %w", err)
		}
		argv = wrapped
	}

	env := maps.Clone(b.launch.Env)
	if env == nil {
		env = map[string]string{}
	}
	for _, kv := range sortedEnv {
		env[kv[0]] = kv[1]
	}

	// Atomically reserve a terminal slot before starting the subprocess so
	// concurrent CreateTerminal requests cannot exceed maxACPTerminals.
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil, errors.New("acp terminal: session closed")
	}
	if len(b.terms) >= maxACPTerminals {
		b.mu.Unlock()
		return nil, fmt.Errorf("acp terminal: maximum concurrent terminals (%d) reached", maxACPTerminals)
	}
	// A stale ID from an earlier daemon must never address a newly created process.
	termID := acp1.TerminalID("term-" + rand.Text())
	if b.terms == nil {
		b.terms = map[acp1.TerminalID]*acpManagedTerminal{}
	}
	b.terms[termID] = nil // reserve slot
	b.mu.Unlock()

	releaseSlot := func() {
		b.mu.Lock()
		if b.terms[termID] == nil {
			delete(b.terms, termID)
		}
		b.mu.Unlock()
	}

	limit := defaultACPTerminalOutSize
	if params.OutputByteLimit != nil && *params.OutputByteLimit > 0 {
		if *params.OutputByteLimit > uint64(maxACPTerminalOutSize) {
			limit = maxACPTerminalOutSize
		} else {
			limit = int(*params.OutputByteLimit)
		}
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		releaseSlot()
		return nil, err
	}
	outBuf := newACPTailBuffer(limit)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = cwd
	cmd.Env = agent.BuildChildEnv(os.Environ(), env)
	cmd.Stdout = outW
	cmd.Stderr = outW

	tree, err := bridgehost.StartTree(cmd)
	_ = outW.Close()
	if err != nil {
		_ = outR.Close()
		releaseSlot()
		return nil, err
	}
	pipeDone := make(chan struct{})
	go func() {
		defer close(pipeDone)
		_, _ = io.Copy(outBuf, outR)
		_ = outR.Close()
	}()
	mt := &acpManagedTerminal{
		id:     termID,
		cmd:    cmd,
		tree:   tree,
		out:    outBuf,
		exited: make(chan struct{}),
	}
	b.mu.Lock()
	if b.closed {
		delete(b.terms, termID)
		b.mu.Unlock()
		tree.Kill(nil, 0)
		_ = outR.Close()
		<-pipeDone
		_ = tree.Reap(cmd)
		tree.Close()
		return nil, errors.New("acp terminal: session closed")
	}
	b.terms[termID] = mt
	b.mu.Unlock()

	waitDelay := b.effectiveTerminalWaitDelay()
	go func() {
		// Wait for the root terminal command to exit without reaping its PID.
		tree.WaitLeaderExit()

		// Give inherited stdio pipes up to waitDelay to drain naturally. If
		// background descendants hold stdout/stderr open past waitDelay, kill
		// the process group immediately while the leader PID is still un-reaped
		// (never deferred until a future terminal/release after Wait reaped pid).
		select {
		case <-pipeDone:
		case <-time.After(waitDelay):
			tree.Kill(nil, 0)
			select {
			case <-pipeDone:
			case <-time.After(100 * time.Millisecond):
				_ = outR.Close()
				<-pipeDone
			}
		}

		err := tree.Reap(cmd)
		status := &acp1.TerminalExitStatus{}
		if err == nil {
			code := uint32(0)
			status.ExitCode = &code
		} else if exitErr, ok := errors.AsType[*exec.ExitError](err); ok {
			if ec := exitErr.ExitCode(); ec >= 0 {
				code := uint32(ec)
				status.ExitCode = &code
			} else if sig := extractExitSignal(exitErr); sig != nil {
				status.Signal = sig
			} else {
				code := uint32(1)
				status.ExitCode = &code
			}
		} else {
			code := uint32(1)
			status.ExitCode = &code
		}
		mt.mu.Lock()
		mt.exitStatus = status
		mt.mu.Unlock()
		close(mt.exited)
	}()

	return &acp1.CreateTerminalResponse{TerminalID: termID}, nil
}

func isValidTerminalEnvName(name string) bool {
	if name == "" {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		isLetter := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if i == 0 {
			if !isLetter {
				return false
			}
		} else if !isLetter && !isDigit {
			return false
		}
	}
	return true
}

var deniedTerminalEnvPrefixes = []string{
	"LD_",
	"DYLD_",
	"GIT_CONFIG",
	"GIT_SSH",
	"PYTHON",
	"PERL",
	"RUBY",
	"CARGO_",
	"LUA_",
	"NPM_CONFIG_",
	"MAKO_",
	"AGENT_MAKO_",
}

// isDeniedTerminalEnv reports whether name is a dangerous execution, loader,
// interpreter, hook, path, or sandbox-protected environment variable that
// terminal/create must refuse unconditionally.
func isDeniedTerminalEnv(name string) bool {
	upper := strings.ToUpper(name)
	for _, prefix := range deniedTerminalEnvPrefixes {
		if strings.HasPrefix(upper, prefix) {
			return true
		}
	}
	switch upper {
	case "BASH_ENV", "ENV", "ZDOTDIR", "SHELLOPTS", "PS4", "IFS", "CDPATH", "GLOBIGNORE", "PROMPT_COMMAND",
		"GCONV_PATH",
		"NODE_OPTIONS", "NODE_PATH",
		"JAVA_TOOL_OPTIONS", "_JAVA_OPTIONS", "JDK_JAVA_OPTIONS", "CLASSPATH",
		"DOTNET_STARTUP_HOOKS",
		"GIT_EXEC_PATH", "GIT_EXTERNAL_DIFF", "GIT_ASKPASS", "GIT_TEMPLATE_DIR", "GIT_DIR", "GIT_WORK_TREE",
		"GIT_PROXY_COMMAND", "GIT_PAGER", "GIT_EDITOR",
		"PAGER", "EDITOR", "VISUAL", "LESSOPEN", "LESSCLOSE",
		"GOFLAGS", "RUSTC_WRAPPER", "RUSTC_WORKSPACE_WRAPPER",
		"SSH_ASKPASS", "SSH_AUTH_SOCK", "SUDO_ASKPASS",
		"PATH", "HOME", "USERPROFILE", "TMPDIR", "TMP", "TEMP", "SHELL", "COMSPEC", "PATHEXT",
		"TMPPREFIX", "CLAUDE_CODE_TMPDIR", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME", "GOCACHE":
		return true
	}
	return false
}

func validateTerminalEnv(vars []acp1.EnvVariable) ([][2]string, error) {
	if len(vars) == 0 {
		return nil, nil
	}
	dedup := make(map[string]string, len(vars))
	for _, kv := range vars {
		if !isValidTerminalEnvName(kv.Name) {
			return nil, fmt.Errorf("acp terminal: refusing invalid env variable name %q", kv.Name)
		}
		if strings.ContainsRune(kv.Value, '\x00') {
			return nil, fmt.Errorf("acp terminal: refusing NUL byte in env variable %q", kv.Name)
		}
		if isDeniedTerminalEnv(kv.Name) {
			return nil, fmt.Errorf("acp terminal: refusing dangerous env override %q", kv.Name)
		}
		dedup[kv.Name] = kv.Value
	}
	return sortEnvMap(dedup), nil
}

func formatEnvPrefixedCommand(cmdLine string, sortedEnv [][2]string) string {
	if len(sortedEnv) == 0 {
		return cmdLine
	}
	parts := make([]string, 0, len(sortedEnv)+1)
	for _, kv := range sortedEnv {
		val := kv[1]
		if strings.ContainsRune(val, '\r') {
			val = "'" + strings.ReplaceAll(val, "'", `'\''`) + "'"
		} else {
			val = agentspec.JoinArgs([]string{val})
		}
		parts = append(parts, kv[0]+"="+val)
	}
	parts = append(parts, cmdLine)
	return strings.Join(parts, " ")
}

func lostACPTerminal(id acp1.TerminalID) error {
	return acpgo.ResourceNotFound(fmt.Sprintf("unknown terminal %q (terminal lost across daemon restart)", id))
}

func (b *Bridge) getTerminal(id acp1.TerminalID) (*acpManagedTerminal, error) {
	b.mu.Lock()
	mt := b.terms[id]
	b.mu.Unlock()
	if mt == nil {
		return nil, lostACPTerminal(id)
	}
	return mt, nil
}

func (b *Bridge) terminalOutput(_ context.Context, params *acp1.TerminalOutputRequest) (*acp1.TerminalOutputResponse, error) {
	if params == nil {
		return nil, acpgo.InvalidParams("acp terminal: missing output request")
	}
	mt, err := b.getTerminal(params.TerminalID)
	if err != nil {
		return nil, err
	}
	out, truncated := mt.out.Snapshot()
	mt.mu.Lock()
	status := mt.exitStatus
	mt.mu.Unlock()
	return &acp1.TerminalOutputResponse{
		Output:     out,
		Truncated:  truncated,
		ExitStatus: status,
	}, nil
}

func (b *Bridge) WaitForTerminalExit(ctx context.Context, params *acp1.WaitForTerminalExitRequest) (*acp1.WaitForTerminalExitResponse, error) {
	if params == nil {
		return nil, acpgo.InvalidParams("acp terminal: missing wait request")
	}
	mt, err := b.getTerminal(params.TerminalID)
	if err != nil {
		return nil, err
	}
	select {
	case <-mt.exited:
		mt.mu.Lock()
		status := mt.exitStatus
		mt.mu.Unlock()
		resp := &acp1.WaitForTerminalExitResponse{}
		if status != nil {
			resp.ExitCode = status.ExitCode
			resp.Signal = status.Signal
		}
		return resp, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (b *Bridge) killTerminal(_ context.Context, params *acp1.KillTerminalRequest) (*acp1.KillTerminalResponse, error) {
	if params == nil {
		return nil, acpgo.InvalidParams("acp terminal: missing kill request")
	}
	mt, err := b.getTerminal(params.TerminalID)
	if err != nil {
		return nil, err
	}
	mt.kill()
	return &acp1.KillTerminalResponse{}, nil
}

func (b *Bridge) ReleaseTerminal(_ context.Context, params *acp1.ReleaseTerminalRequest) (*acp1.ReleaseTerminalResponse, error) {
	if params == nil {
		return nil, acpgo.InvalidParams("acp terminal: missing release request")
	}
	b.mu.Lock()
	mt := b.terms[params.TerminalID]
	if mt == nil {
		released := slices.Contains(b.releasedOrder, params.TerminalID)
		b.mu.Unlock()
		if released {
			return &acp1.ReleaseTerminalResponse{}, nil
		}
		return nil, lostACPTerminal(params.TerminalID)
	}
	// Keep a concurrent retry idempotent while the first release stops the process.
	if b.releasedTerms == nil {
		b.releasedTerms = map[acp1.TerminalID]acpTerminalSnapshot{}
	}
	b.releasedOrder = append(b.releasedOrder, params.TerminalID)
	for len(b.releasedOrder) > maxACPReleasedSnapshots {
		evict := b.releasedOrder[0]
		b.releasedOrder = b.releasedOrder[1:]
		delete(b.releasedTerms, evict)
	}
	delete(b.terms, params.TerminalID)
	b.mu.Unlock()
	mt.release()
	// Preserve output and exit code briefly so a trailing ToolCallUpdate(completed)
	// emitted after ReleaseTerminal still records them in the transcript.
	out, _ := mt.out.Snapshot()
	mt.mu.Lock()
	status := mt.exitStatus
	mt.mu.Unlock()
	var code *int32
	if status != nil && status.ExitCode != nil {
		v := int32(*status.ExitCode)
		code = &v
	}
	b.mu.Lock()
	if slices.Contains(b.releasedOrder, params.TerminalID) {
		b.releasedTerms[params.TerminalID] = acpTerminalSnapshot{output: out, exitCode: code}
	}
	b.mu.Unlock()
	return &acp1.ReleaseTerminalResponse{}, nil
}

// killActiveTerminals interrupts all running client-hosted v1 terminals without
// releasing their IDs so a cancelled turn blocked in WaitForTerminalExit unwinds.
func (b *Bridge) killActiveTerminals() {
	b.mu.Lock()
	terms := make([]*acpManagedTerminal, 0, len(b.terms))
	for _, mt := range b.terms {
		if mt != nil {
			terms = append(terms, mt)
		}
	}
	b.mu.Unlock()
	var wg sync.WaitGroup
	for _, mt := range terms {
		wg.Go(mt.kill)
	}
	wg.Wait()
}

func (b *Bridge) closeAllTerminals() {
	b.mu.Lock()
	terms := make([]*acpManagedTerminal, 0, len(b.terms))
	for id, mt := range b.terms {
		if mt != nil {
			terms = append(terms, mt)
		}
		delete(b.terms, id)
	}
	b.releasedTerms = nil
	b.releasedOrder = nil
	b.mu.Unlock()
	var wg sync.WaitGroup
	for _, mt := range terms {
		wg.Go(mt.release)
	}
	wg.Wait()
}

// terminalSnapshot returns any captured output from a client-hosted terminal ID
// (either live or recently released) and consumes released snapshots once read.
func (b *Bridge) terminalSnapshot(id acp1.TerminalID) (string, *int32) {
	b.mu.Lock()
	mt := b.terms[id]
	if mt == nil {
		snap, ok := b.releasedTerms[id]
		if ok {
			delete(b.releasedTerms, id)
		}
		b.mu.Unlock()
		if ok {
			return snap.output, snap.exitCode
		}
		return "", nil
	}
	b.mu.Unlock()
	out, _ := mt.out.Snapshot()
	mt.mu.Lock()
	status := mt.exitStatus
	mt.mu.Unlock()
	var code *int32
	if status != nil && status.ExitCode != nil {
		v := int32(*status.ExitCode)
		code = &v
	}
	return out, code
}

// acpStderrTail captures the trailing bytes of an ACP process's stderr for
// startup error diagnostics and optional virtual terminal feedback.
type acpStderrTail struct {
	mu      sync.Mutex
	limit   int
	buf     bytes.Buffer
	onChunk func([]byte)
}

func newACPStderrTail(limit int, onChunk func([]byte)) *acpStderrTail {
	return &acpStderrTail{limit: limit, onChunk: onChunk}
}

func (t *acpStderrTail) Write(p []byte) (int, error) {
	t.mu.Lock()
	if t.limit > 0 {
		t.buf.Write(p)
		if t.buf.Len() > t.limit {
			excess := t.buf.Len() - t.limit
			t.buf.Next(excess)
		}
	}
	cb := t.onChunk
	t.mu.Unlock()
	if cb != nil && len(p) > 0 {
		cp := append([]byte(nil), p...)
		cb(cp)
	}
	return len(p), nil
}

func (t *acpStderrTail) SetCallback(cb func([]byte)) {
	t.mu.Lock()
	t.onChunk = cb
	t.mu.Unlock()
}

func (t *acpStderrTail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(strings.ToValidUTF8(t.buf.String(), ""))
}
