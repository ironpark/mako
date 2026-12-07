package daemon

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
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
	return c.bridge.readTextFile(ctx, params)
}

func (c *acpV1ClientFS) WriteTextFile(ctx context.Context, params *acp1.WriteTextFileRequest) (*acp1.WriteTextFileResponse, error) {
	return c.bridge.writeTextFile(ctx, params)
}

// acpV1ClientTerm embeds *acpV1Client and opts in to ACP v1 terminal/* callbacks.
type acpV1ClientTerm struct {
	*acpV1Client
}

func (c *acpV1ClientTerm) CreateTerminal(ctx context.Context, params *acp1.CreateTerminalRequest) (*acp1.CreateTerminalResponse, error) {
	return c.bridge.createTerminal(ctx, params)
}

func (c *acpV1ClientTerm) TerminalOutput(ctx context.Context, params *acp1.TerminalOutputRequest) (*acp1.TerminalOutputResponse, error) {
	return c.bridge.terminalOutput(ctx, params)
}

func (c *acpV1ClientTerm) ReleaseTerminal(ctx context.Context, params *acp1.ReleaseTerminalRequest) (*acp1.ReleaseTerminalResponse, error) {
	return c.bridge.releaseTerminal(ctx, params)
}

func (c *acpV1ClientTerm) WaitForTerminalExit(ctx context.Context, params *acp1.WaitForTerminalExitRequest) (*acp1.WaitForTerminalExitResponse, error) {
	return c.bridge.waitForTerminalExit(ctx, params)
}

func (c *acpV1ClientTerm) KillTerminal(ctx context.Context, params *acp1.KillTerminalRequest) (*acp1.KillTerminalResponse, error) {
	return c.bridge.killTerminal(ctx, params)
}

// acpV1ClientFSTerm opts in to both ACP v1 fs/* and terminal/* callbacks.
type acpV1ClientFSTerm struct {
	*acpV1Client
}

func (c *acpV1ClientFSTerm) ReadTextFile(ctx context.Context, params *acp1.ReadTextFileRequest) (*acp1.ReadTextFileResponse, error) {
	return c.bridge.readTextFile(ctx, params)
}

func (c *acpV1ClientFSTerm) WriteTextFile(ctx context.Context, params *acp1.WriteTextFileRequest) (*acp1.WriteTextFileResponse, error) {
	return c.bridge.writeTextFile(ctx, params)
}

func (c *acpV1ClientFSTerm) CreateTerminal(ctx context.Context, params *acp1.CreateTerminalRequest) (*acp1.CreateTerminalResponse, error) {
	return c.bridge.createTerminal(ctx, params)
}

func (c *acpV1ClientFSTerm) TerminalOutput(ctx context.Context, params *acp1.TerminalOutputRequest) (*acp1.TerminalOutputResponse, error) {
	return c.bridge.terminalOutput(ctx, params)
}

func (c *acpV1ClientFSTerm) ReleaseTerminal(ctx context.Context, params *acp1.ReleaseTerminalRequest) (*acp1.ReleaseTerminalResponse, error) {
	return c.bridge.releaseTerminal(ctx, params)
}

func (c *acpV1ClientFSTerm) WaitForTerminalExit(ctx context.Context, params *acp1.WaitForTerminalExitRequest) (*acp1.WaitForTerminalExitResponse, error) {
	return c.bridge.waitForTerminalExit(ctx, params)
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
	pid    int
	out    *acpTailBuffer
	exited chan struct{}

	mu         sync.Mutex
	exitStatus *acp1.TerminalExitStatus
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
func (b *acpBridge) confinedACPPath(rawPath string, forWrite bool) (matchedRoot, rel, absPath string, err error) {
	if !filepath.IsAbs(rawPath) {
		return "", "", "", fmt.Errorf("acp fs: path %q must be absolute", rawPath)
	}
	clean := filepath.Clean(rawPath)
	resolved := resolveACPPath(clean)

	// Fail closed if Mako's own configuration directory cannot be resolved.
	makoDir, err := b.d.configDir()
	if err != nil || makoDir == "" {
		return "", "", "", fmt.Errorf("acp fs: cannot resolve configuration directory: %w", err)
	}
	denied := []string{makoDir}
	if runDir, rerr := b.d.runDir(); rerr == nil && runDir != "" {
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

// openConfinedDir walks each component of dirRel beneath root, verifying via
// Lstat that no directory component is a symbolic link before opening it as a
// nested *os.Root. This eliminates intra-root symlink TOCTOU races into
// protected directories (e.g. .git/hooks or .claude).
func openConfinedDir(root *os.Root, dirRel string, create bool) (*os.Root, error) {
	dirRel = filepath.Clean(dirRel)
	if dirRel == "." || dirRel == "" {
		return root.OpenRoot(".")
	}
	parts := strings.Split(filepath.ToSlash(dirRel), "/")
	cur, err := root.OpenRoot(".")
	if err != nil {
		return nil, err
	}
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." {
			_ = cur.Close()
			return nil, fmt.Errorf("acp fs: invalid path segment %q", seg)
		}
		info, err := cur.Lstat(seg)
		switch {
		case errors.Is(err, fs.ErrNotExist) && create:
			if err := cur.Mkdir(seg, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
				_ = cur.Close()
				return nil, err
			}
			info, err = cur.Lstat(seg)
			if err != nil {
				_ = cur.Close()
				return nil, err
			}
		case err != nil:
			_ = cur.Close()
			return nil, err
		}
		if info.Mode()&fs.ModeSymlink != 0 || !info.IsDir() {
			_ = cur.Close()
			return nil, fmt.Errorf("acp fs: refusing to traverse non-directory or symlink %q", seg)
		}
		next, err := cur.OpenRoot(seg)
		_ = cur.Close()
		if err != nil {
			return nil, err
		}
		cur = next
	}
	return cur, nil
}

func isReadOnlyModeID(mode string) bool {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "plan", "read-only", "readonly", "read_only":
		return true
	default:
		return false
	}
}

func (b *acpBridge) isReadOnlyMode() bool {
	b.cfgMu.RLock()
	userMode := cmp.Or(b.userMode, b.launch.Permission)
	optMode := b.modeOpt.current
	curMode := b.currentMode
	b.cfgMu.RUnlock()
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

func anyStringSlice(v any) ([]string, bool) {
	switch xs := v.(type) {
	case []string:
		return slices.Clone(xs), true
	case []any:
		out := make([]string, 0, len(xs))
		for _, item := range xs {
			s, ok := item.(string)
			if !ok {
				return nil, false
			}
			out = append(out, s)
		}
		return out, true
	default:
		return nil, false
	}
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

func extractShellGrantKey(fields, canon map[string]any, defaultCwd string) string {
	cwd := firstMapString(fields, "cwd")
	if cwd == "" {
		cwd = firstMapString(canon, "cwd")
	}
	if cwd == "" {
		cwd = defaultCwd
	} else if !filepath.IsAbs(cwd) && defaultCwd != "" {
		cwd = filepath.Join(defaultCwd, cwd)
	}
	if cwd != "" {
		cwd = resolveACPPath(filepath.Clean(cwd))
	}

	rawEnv, hasEnv := fields["env"]
	if !hasEnv || rawEnv == nil {
		rawEnv, hasEnv = canon["env"]
	}
	var sortedEnv [][2]string
	if hasEnv && rawEnv != nil {
		var ok bool
		sortedEnv, ok = extractSortedEnvPairs(rawEnv)
		if !ok {
			return ""
		}
	}

	if rawArgv, ok := fields["argv"]; ok && rawArgv != nil {
		if argv, ok := anyStringSlice(rawArgv); ok && len(argv) > 0 {
			return marshalShellGrant(acpShellGrant{Argv: argv, Cwd: cwd, Env: sortedEnv})
		}
	}
	if rawArgs, hasArgs := fields["args"]; hasArgs {
		if prog := firstMapString(fields, "command", "program", "executable"); prog != "" {
			if rawArgs == nil {
				return marshalShellGrant(acpShellGrant{Argv: []string{prog}, Cwd: cwd, Env: sortedEnv})
			}
			if args, ok := anyStringSlice(rawArgs); ok {
				return marshalShellGrant(acpShellGrant{Argv: append([]string{prog}, args...), Cwd: cwd, Env: sortedEnv})
			}
		}
	}
	cmd := firstMapString(canon, "command")
	if cmd == "" {
		cmd = firstMapString(fields, "command")
	}
	if cmd == "" {
		return ""
	}
	return marshalShellGrant(acpShellGrant{Cmd: cmd, Cwd: cwd, Env: sortedEnv})
}

func (b *acpBridge) recordPermGrant(kind string, canon map[string]any) {
	b.recordPermGrantWithFields(kind, canon, canon)
}

func (b *acpBridge) recordPermGrantWithFields(kind string, fields, canon map[string]any) {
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
		target = extractShellGrantKey(fields, canon, b.project)
		if target == "" {
			return
		}
		grantKind = protocol.ToolShell
	default:
		return
	}
	now := time.Now()
	b.permGrantsMu.Lock()
	defer b.permGrantsMu.Unlock()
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

func (b *acpBridge) consumePermGrant(kind string, targets ...string) bool {
	now := time.Now()
	b.permGrantsMu.Lock()
	defer b.permGrantsMu.Unlock()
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

func (b *acpBridge) prunePermGrantsLocked(now time.Time) {
	if len(b.permGrants) == 0 {
		return
	}
	b.permGrants = slices.DeleteFunc(b.permGrants, func(g acpPermGrant) bool {
		return !g.expiresAt.After(now)
	})
}

func (b *acpBridge) promptV1Approval(ctx context.Context, toolName, kind, detail string, canon map[string]any) error {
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
	ans := b.d.approvals.askACP(ctx, s, toolName, kind, detail, shownInput, nil)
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
func (b *acpBridge) authorizeV1Tool(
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
		b.d.log.Warn("acp v1: policy unreadable; denying call", "session", b.sessionID, "tool", toolName, "err", perr)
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
			if (kind == protocol.ToolWrite || kind == protocol.ToolShell) && b.isReadOnlyMode() {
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
	if b.launch.Permission == agentspec.PermissionYOLO && !b.isReadOnlyMode() {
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

func (b *acpBridge) evaluateStrictFSPolicy(toolName, kind, absPath string) error {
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
		b.d.log.Warn("acp fs: policy unreadable; denying call", "session", b.sessionID, "tool", toolName, "err", perr)
		return fmt.Errorf("acp fs: permission policy could not be evaluated: %w", perr)
	}
	return nil
}

func (b *acpBridge) readTextFile(ctx context.Context, params *acp1.ReadTextFileRequest) (*acp1.ReadTextFileResponse, error) {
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
	if err := b.authorizeV1Tool(ctx, "fs/read_text_file", protocol.ToolRead, absPath, canon, false); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return nil, err
	}
	defer root.Close()

	dir, base := filepath.Split(rel)
	leafDir, err := openConfinedDir(root, dir, false)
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

func (b *acpBridge) writeTextFile(ctx context.Context, params *acp1.WriteTextFileRequest) (*acp1.WriteTextFileResponse, error) {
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

	dir, base := filepath.Split(rel)
	leafDir, err := openConfinedDir(root, dir, true)
	if err != nil {
		return nil, err
	}
	defer leafDir.Close()

	// Preserve existing mode when updating an existing file; otherwise 0644.
	perm := fs.FileMode(0o644)
	if info, err := leafDir.Lstat(base); err == nil {
		if info.Mode()&fs.ModeSymlink != 0 {
			return nil, fmt.Errorf("acp fs: refusing to write through symlink %q", params.Path)
		}
		if info.IsDir() {
			return nil, fmt.Errorf("acp fs: %q is a directory", params.Path)
		}
		perm = info.Mode().Perm()
	}
	// Atomic temp file + rename strictly confined inside leafDir.
	var tmp string
	var f *os.File
	for range 100 {
		var rnd [6]byte
		_, _ = rand.Read(rnd[:])
		tmp = "." + base + "-acp-" + hex.EncodeToString(rnd[:])
		f, err = leafDir.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
		if !errors.Is(err, fs.ErrExist) {
			break
		}
	}
	if err != nil {
		return nil, err
	}
	defer leafDir.Remove(tmp)
	if _, err := f.WriteString(params.Content); err != nil {
		_ = f.Close()
		return nil, err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return nil, err
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	if err := leafDir.Rename(tmp, base); err != nil {
		return nil, err
	}
	return &acp1.WriteTextFileResponse{}, nil
}

func (b *acpBridge) createTerminal(ctx context.Context, params *acp1.CreateTerminalRequest) (*acp1.CreateTerminalResponse, error) {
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

	argsCopy := slices.Clone(params.Args)
	if argsCopy == nil {
		argsCopy = []string{}
	}
	canon := map[string]any{
		"command": policyCmdLine,
		"args":    argsCopy,
		"cwd":     cwd,
	}
	if len(sortedEnv) > 0 {
		envMap := make(map[string]string, len(sortedEnv))
		for _, kv := range sortedEnv {
			envMap[kv[0]] = kv[1]
		}
		canon["env"] = envMap
	}
	detail := policyCmdLine
	resolvedCwd := resolveACPPath(filepath.Clean(cwd))
	if cwd != "" && resolvedCwd != resolveACPPath(filepath.Clean(b.project)) {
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
		wrapped, err := sandbox.Command(*b.box, argv)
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
	b.termsMu.Lock()
	if b.closed {
		b.termsMu.Unlock()
		return nil, errors.New("acp terminal: session closed")
	}
	if len(b.terms) >= maxACPTerminals {
		b.termsMu.Unlock()
		return nil, fmt.Errorf("acp terminal: maximum concurrent terminals (%d) reached", maxACPTerminals)
	}
	// A stale ID from an earlier daemon must never address a newly created process.
	termID := acp1.TerminalID("term-" + rand.Text())
	if b.terms == nil {
		b.terms = map[acp1.TerminalID]*acpManagedTerminal{}
	}
	b.terms[termID] = nil // reserve slot
	b.termsMu.Unlock()

	releaseSlot := func() {
		b.termsMu.Lock()
		if b.terms[termID] == nil {
			delete(b.terms, termID)
		}
		b.termsMu.Unlock()
	}

	limit := defaultACPTerminalOutSize
	if params.OutputByteLimit != nil && *params.OutputByteLimit > 0 {
		if *params.OutputByteLimit > uint64(maxACPTerminalOutSize) {
			limit = maxACPTerminalOutSize
		} else {
			limit = int(*params.OutputByteLimit)
		}
	}
	outBuf := newACPTailBuffer(limit)
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = cwd
	cmd.Env = agent.BuildChildEnv(os.Environ(), env)
	cmd.Stdout = outBuf
	cmd.Stderr = outBuf
	cmd.WaitDelay = acpTerminalWaitDelay
	prepareACPCommand(cmd)

	if err := safeexec.Start(cmd); err != nil {
		releaseSlot()
		return nil, err
	}
	mt := &acpManagedTerminal{
		id:     termID,
		cmd:    cmd,
		pid:    cmd.Process.Pid,
		out:    outBuf,
		exited: make(chan struct{}),
	}
	b.termsMu.Lock()
	if b.closed {
		delete(b.terms, termID)
		b.termsMu.Unlock()
		killACPProcessGroup(mt.pid, nil, 0)
		_ = cmd.Wait()
		return nil, errors.New("acp terminal: session closed")
	}
	b.terms[termID] = mt
	b.termsMu.Unlock()

	go func() {
		err := cmd.Wait()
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
		"NODE_OPTIONS", "NODE_PATH",
		"JAVA_TOOL_OPTIONS", "_JAVA_OPTIONS", "JDK_JAVA_OPTIONS",
		"GIT_EXEC_PATH", "GIT_EXTERNAL_DIFF", "GIT_ASKPASS", "GIT_TEMPLATE_DIR", "GIT_DIR", "GIT_WORK_TREE",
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

func (b *acpBridge) getTerminal(id acp1.TerminalID) (*acpManagedTerminal, error) {
	b.termsMu.Lock()
	mt := b.terms[id]
	b.termsMu.Unlock()
	if mt == nil {
		return nil, lostACPTerminal(id)
	}
	return mt, nil
}

func (b *acpBridge) terminalOutput(_ context.Context, params *acp1.TerminalOutputRequest) (*acp1.TerminalOutputResponse, error) {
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

func (b *acpBridge) waitForTerminalExit(ctx context.Context, params *acp1.WaitForTerminalExitRequest) (*acp1.WaitForTerminalExitResponse, error) {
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

func (b *acpBridge) killTerminal(_ context.Context, params *acp1.KillTerminalRequest) (*acp1.KillTerminalResponse, error) {
	if params == nil {
		return nil, acpgo.InvalidParams("acp terminal: missing kill request")
	}
	mt, err := b.getTerminal(params.TerminalID)
	if err != nil {
		return nil, err
	}
	select {
	case <-mt.exited:
		return &acp1.KillTerminalResponse{}, nil
	default:
		killACPProcessGroup(mt.pid, mt.exited, 500*time.Millisecond)
		return &acp1.KillTerminalResponse{}, nil
	}
}

func (b *acpBridge) releaseTerminal(_ context.Context, params *acp1.ReleaseTerminalRequest) (*acp1.ReleaseTerminalResponse, error) {
	if params == nil {
		return nil, acpgo.InvalidParams("acp terminal: missing release request")
	}
	b.termsMu.Lock()
	mt := b.terms[params.TerminalID]
	if mt == nil {
		released := slices.Contains(b.releasedOrder, params.TerminalID)
		b.termsMu.Unlock()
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
	b.termsMu.Unlock()
	select {
	case <-mt.exited:
	default:
		killACPProcessGroup(mt.pid, mt.exited, 500*time.Millisecond)
	}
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
	b.termsMu.Lock()
	if slices.Contains(b.releasedOrder, params.TerminalID) {
		b.releasedTerms[params.TerminalID] = acpTerminalSnapshot{output: out, exitCode: code}
	}
	b.termsMu.Unlock()
	return &acp1.ReleaseTerminalResponse{}, nil
}

// killActiveTerminals interrupts all running client-hosted v1 terminals without
// releasing their IDs so a cancelled turn blocked in WaitForTerminalExit unwinds.
func (b *acpBridge) killActiveTerminals() {
	b.termsMu.Lock()
	terms := make([]*acpManagedTerminal, 0, len(b.terms))
	for _, mt := range b.terms {
		if mt != nil {
			terms = append(terms, mt)
		}
	}
	b.termsMu.Unlock()
	var wg sync.WaitGroup
	for _, mt := range terms {
		select {
		case <-mt.exited:
		default:
			wg.Add(1)
			go func(t *acpManagedTerminal) {
				defer wg.Done()
				killACPProcessGroup(t.pid, t.exited, 500*time.Millisecond)
			}(mt)
		}
	}
	wg.Wait()
}

func (b *acpBridge) closeAllTerminals() {
	b.termsMu.Lock()
	terms := make([]*acpManagedTerminal, 0, len(b.terms))
	for id, mt := range b.terms {
		if mt != nil {
			terms = append(terms, mt)
		}
		delete(b.terms, id)
	}
	b.releasedTerms = nil
	b.releasedOrder = nil
	b.termsMu.Unlock()
	var wg sync.WaitGroup
	for _, mt := range terms {
		select {
		case <-mt.exited:
		default:
			wg.Add(1)
			go func(t *acpManagedTerminal) {
				defer wg.Done()
				killACPProcessGroup(t.pid, t.exited, 500*time.Millisecond)
			}(mt)
		}
	}
	wg.Wait()
}

// terminalSnapshot returns any captured output from a client-hosted terminal ID
// (either live or recently released) and consumes released snapshots once read.
func (b *acpBridge) terminalSnapshot(id acp1.TerminalID) (string, *int32) {
	b.termsMu.Lock()
	mt := b.terms[id]
	if mt == nil {
		snap, ok := b.releasedTerms[id]
		if ok {
			delete(b.releasedTerms, id)
		}
		b.termsMu.Unlock()
		if ok {
			return snap.output, snap.exitCode
		}
		return "", nil
	}
	b.termsMu.Unlock()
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
