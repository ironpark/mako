package appserver

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/ironpark/mako/internal/agent"
)

func jsonString(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// tomlString quotes s as a TOML basic string.
func tomlString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\u%04X`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// parseStringConfig parses a Codex `-c <key>=<val>` override and returns the
// unquoted string value when the key matches.
func parseStringConfig(kv, key string) (string, bool) {
	k, v, ok := strings.Cut(kv, "=")
	if !ok || strings.TrimSpace(k) != key {
		return "", false
	}
	v = strings.TrimSpace(v)
	if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
		v = v[1 : len(v)-1]
	}
	v = strings.TrimSpace(v)
	if v == "" {
		return "", false
	}
	return v, true
}

func (out *RemoteLaunchSplit) observeConfigOverride(kv string) {
	if tier, ok := parseStringConfig(kv, "service_tier"); ok {
		out.ServiceTier = tier
	} else if effort, ok := parseStringConfig(kv, "model_reasoning_effort"); ok {
		out.Effort = effort
	} else if model, ok := parseStringConfig(kv, "model"); ok && out.Model == "" {
		out.Model = model
	}
}

// codexValueFlags lists Codex CLI flags that consume the following argument
// token when not given in `--flag=value` form. Shared across
// HasExternalRemoteFlag, SplitRemoteLaunch, WithoutOwnSandbox, and
// hasSandboxFlag so option/value boundaries never diverge.
var codexValueFlags = map[string]bool{
	"-c": true, "--config": true,
	"--enable": true, "--disable": true,
	"--add-dir": true,
	"-m":        true, "--model": true,
	"-a": true, "--ask-for-approval": true,
	"-s": true, "--sandbox": true,
	"-C": true, "--cd": true,
	"-p": true, "--profile": true,
	"--local-provider": true,
	"-i":               true, "--image": true,
	"--remote": true, "--remote-auth-token-env": true,
}

func codexFlagTakesValue(name string) bool {
	return codexValueFlags[name]
}

// HasExternalRemoteFlag reports whether command (or a slice of Codex CLI flags)
// explicitly targets an external Codex app-server via `--remote` or
// `--remote-auth-token-env` before any `--` positional separator, skipping
// tokens consumed as values of preceding value-taking Codex flags.
func HasExternalRemoteFlag(args []string) bool {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			return false
		}
		name, _, hasEq := strings.Cut(arg, "=")
		if name == "--remote" || name == "--remote-auth-token-env" {
			return true
		}
		if !hasEq && codexFlagTakesValue(name) && i+1 < len(args) && args[i+1] != "--" {
			i++
		}
	}
	return false
}

// RemoteLaunchSplit partitions a resolved Codex CLI command line into arguments
// for a managed `codex app-server` process and arguments for the `codex --remote`
// TUI process connecting to it.
type RemoteLaunchSplit struct {
	Program        string
	ServerArgs     []string // -c, --enable, --disable, --strict-config, plus writable_roots from --add-dir
	TUIArgs        []string // TUI-safe flags for both new and resumed `codex --remote` sessions
	NewTUIArgs     []string // permission/sandbox flags for brand-new `codex --remote` sessions (rejected by `resume`)
	Model          string   // -m / --model (forwarded to thread/start & TUI)
	Effort         string   // -c model_reasoning_effort=... if explicitly supplied
	ServiceTier    string   // -c service_tier=... if explicitly supplied
	ApprovalPolicy string   // -a / --ask-for-approval, or "never" for YOLO
	Sandbox        string   // -s / --sandbox, or "danger-full-access" for YOLO
	WritableRoots  []string // --add-dir paths forwarded to workspaceWrite sandbox policies
	Cwd            string   // -C / --cd if explicitly supplied
	ResumeID       string   // thread ID from `resume <id>` if present
	Prompt         string   // optional positional prompt
	HasPrompt      bool
	OSS            bool   // true when --oss or --local-provider was passed
	LocalProvider  string // --local-provider value if explicitly supplied
	Profile        string // -p / --profile name if explicitly supplied
	ProfileInvalid bool   // true when -p / --profile had no value
	SkipRemote     bool   // true for non-TUI subcommands, interactive pickers, or explicit --remote
	ExternalRemote bool   // true specifically when the user's pre-rewrite command targeted an external --remote server
}

// RunsUnasked reports whether command has Codex act without asking: by an
// approval policy that never does, or with full access (PermissionMode). What
// its config.toml says is not looked at.
func RunsUnasked(command []string) bool {
	var approval, sandbox, configApproval, configSandbox string
	for i := 1; i < len(command) && command[i] != "--"; i++ {
		arg := command[i]
		name, val, hasVal := strings.Cut(arg, "=")
		if !strings.HasPrefix(arg, "--") && len(arg) > 2 && codexFlagTakesValue(arg[:2]) { // -anever
			name, val, hasVal = arg[:2], strings.TrimPrefix(arg[2:], "="), true
		}
		if !hasVal && codexFlagTakesValue(name) && i+1 < len(command) && command[i+1] != "--" {
			i++
			val = command[i]
		}
		switch name {
		case "--dangerously-bypass-approvals-and-sandbox", "--yolo":
			return true
		case "-a", "--ask-for-approval":
			approval = val
		case "-s", "--sandbox":
			sandbox = val
		case "-c", "--config":
			if v, ok := parseStringConfig(val, "approval_policy"); ok {
				configApproval = v
			} else if v, ok := parseStringConfig(val, "sandbox_mode"); ok {
				configSandbox = v
			}
		}
	}
	// A flag wins over the same setting given by -c.
	approval, sandbox = cmp.Or(approval, configApproval), cmp.Or(sandbox, configSandbox)
	return approval == "never" || PermissionMode(approval, sandbox, "") == "bypassPermissions"
}

// nonRemoteSubcommands are Codex subcommands that are not interactive TUI sessions.
var nonRemoteSubcommands = map[string]bool{
	"agents": true, "exec": true, "e": true, "review": true, "login": true, "logout": true,
	"mcp": true, "plugin": true, "app-server": true, "remote-control": true, "app": true,
	"completion": true, "update": true, "doctor": true, "sandbox": true, "debug": true,
	"apply": true, "a": true, "queue": true, "archive": true, "delete": true,
	"migrate-rollouts": true, "migrate-nfs-db": true, "unarchive": true, "fork": true,
	"cloud": true, "exec-server": true, "features": true, "help": true,
}

// SplitRemoteLaunch splits a resolved Codex command line between `codex app-server`
// and `codex --remote`, stripping `--no-daemon` (rejected by `--remote`),
// translating `--add-dir` into `-c sandbox_workspace_write.writable_roots=[...]`
// on the server, and moving `-c`/`--config`/`--enable`/`--disable`/`--strict-config`
// to the server so MCP servers, hooks, and config overrides apply where turns execute.
func SplitRemoteLaunch(command []string) RemoteLaunchSplit {
	var out RemoteLaunchSplit
	if len(command) == 0 {
		out.SkipRemote = true
		return out
	}
	out.Program = command[0]
	out.ExternalRemote = HasExternalRemoteFlag(command[1:])

	var addDirs []string
	var approvalsReviewer string
	var sawResume bool
	var positional []string
	var afterDoubleDash bool

	for i := 1; i < len(command); i++ {
		arg := command[i]
		if afterDoubleDash {
			positional = append(positional, arg)
			continue
		}
		if arg == "--" {
			afterDoubleDash = true
			continue
		}
		if !strings.HasPrefix(arg, "-") {
			if !sawResume && len(positional) == 0 {
				if arg == "resume" {
					sawResume = true
					continue
				}
				if nonRemoteSubcommands[arg] {
					out.SkipRemote = true
					return out
				}
			}
			positional = append(positional, arg)
			continue
		}

		name, val, hasEq := strings.Cut(arg, "=")
		nextVal := func() (string, bool) {
			if hasEq {
				return val, true
			}
			if i+1 < len(command) && command[i+1] != "--" {
				i++
				return command[i], true
			}
			return "", false
		}

		switch name {
		case "--remote", "--remote-auth-token-env", "--fork", "--last", "--all", "--worktree", "-h", "--help", "-V", "--version":
			out.SkipRemote = true
			return out
		case "--no-daemon":
			// Rejected by `codex --remote`.
			continue
		case "-c", "--config":
			if v, ok := nextVal(); ok {
				if strings.HasPrefix(v, "tui.") {
					out.TUIArgs = append(out.TUIArgs, "-c", v)
					continue
				}
				out.ServerArgs = append(out.ServerArgs, "-c", v)
				out.observeConfigOverride(v)
			}
		case "--enable", "--disable":
			if v, ok := nextVal(); ok {
				out.ServerArgs = append(out.ServerArgs, name, v)
			}
		case "--strict-config":
			out.ServerArgs = append(out.ServerArgs, name)
		case "--add-dir":
			if v, ok := nextVal(); ok && v != "" {
				addDirs = append(addDirs, v)
			}
		case "-m", "--model":
			if v, ok := nextVal(); ok {
				out.Model = v
				out.TUIArgs = append(out.TUIArgs, "--model", v)
			}
		case "-a", "--ask-for-approval":
			// Permission overrides are rejected by `codex --remote ... resume`;
			// apply them on the managed app-server and thread RPCs instead.
			if v, ok := nextVal(); ok {
				out.ApprovalPolicy = v
			}
		case "-s", "--sandbox":
			if v, ok := nextVal(); ok {
				out.Sandbox = v
			}
		case "-C", "--cd":
			if v, ok := nextVal(); ok {
				out.Cwd = v
				out.TUIArgs = append(out.TUIArgs, "-C", v)
			}
		case "--approve-for-me":
			approvalsReviewer = "guardian_subagent"
			if out.Sandbox == "" {
				out.Sandbox = "workspace-write"
			}
		case "--full-auto":
			if out.ApprovalPolicy == "" {
				out.ApprovalPolicy = "on-request"
			}
			if out.Sandbox == "" {
				out.Sandbox = "workspace-write"
			}
		case "--dangerously-bypass-approvals-and-sandbox", "--yolo":
			out.ApprovalPolicy = "never"
			out.Sandbox = "danger-full-access"
			approvalsReviewer = ""
		case "-p", "--profile":
			if v, ok := nextVal(); ok {
				out.Profile = v
				out.ProfileInvalid = false
				out.TUIArgs = append(out.TUIArgs, name, v)
			} else {
				out.ProfileInvalid = true
			}
		case "--local-provider":
			out.OSS = true
			if v, ok := nextVal(); ok {
				out.LocalProvider = v
				out.TUIArgs = append(out.TUIArgs, name, v)
			} else {
				out.TUIArgs = append(out.TUIArgs, arg)
			}
		case "--oss":
			out.OSS = true
			out.TUIArgs = append(out.TUIArgs, arg)
		case "-i", "--image":
			if v, ok := nextVal(); ok {
				out.TUIArgs = append(out.TUIArgs, name, v)
			}
		default:
			// Handle attached short flags (-s<val>, -c<val>) so WithoutOwnSandbox
			// overrides like -sdanger-full-access or -csandbox_mode=... do not
			// leak into TUIArgs (which `codex --remote ... resume` rejects).
			// Note: -s=... and -c=... are already handled above since name == "-s"/"-c".
			if !strings.HasPrefix(arg, "--") && len(arg) > 2 {
				switch arg[:2] {
				case "-s":
					out.Sandbox = arg[2:]
					continue
				case "-c":
					v := arg[2:]
					out.ServerArgs = append(out.ServerArgs, "-c", v)
					out.observeConfigOverride(v)
					continue
				case "-p":
					out.Profile = arg[2:]
					out.ProfileInvalid = false
				}
			}
			out.TUIArgs = append(out.TUIArgs, arg)
		}
	}

	if out.ApprovalPolicy != "" {
		out.ServerArgs = append(out.ServerArgs, "-c", "approval_policy="+tomlString(out.ApprovalPolicy))
	}
	if out.Sandbox != "" {
		out.ServerArgs = append(out.ServerArgs, "-c", "sandbox_mode="+tomlString(out.Sandbox))
	}
	if approvalsReviewer != "" {
		out.ServerArgs = append(out.ServerArgs, "-c", "approvals_reviewer="+tomlString(approvalsReviewer))
	}
	// Brand-new `codex --remote` sessions send an explicit `sandbox` field in
	// `thread/start` from the TUI's own CLI/local config (defaulting to
	// "read-only" in untrusted or isolated homes), overriding the server's
	// `-c sandbox_mode=...`. Forward permission/sandbox flags to brand-new TUI
	// launches via NewTUIArgs, while keeping them off TUIArgs because
	// `codex --remote ... resume` rejects permission overrides.
	switch {
	case approvalsReviewer == "guardian_subagent":
		out.NewTUIArgs = append(out.NewTUIArgs, "--approve-for-me")
		if out.ApprovalPolicy != "" {
			out.NewTUIArgs = append(out.NewTUIArgs, "-a", out.ApprovalPolicy)
		}
		if out.Sandbox != "" && out.Sandbox != "workspace-write" {
			out.NewTUIArgs = append(out.NewTUIArgs, "-s", out.Sandbox)
		}
	case out.ApprovalPolicy == "never" && out.Sandbox == "danger-full-access":
		out.NewTUIArgs = append(out.NewTUIArgs, "--dangerously-bypass-approvals-and-sandbox")
	default:
		if out.ApprovalPolicy != "" {
			out.NewTUIArgs = append(out.NewTUIArgs, "-a", out.ApprovalPolicy)
		}
		if out.Sandbox != "" {
			out.NewTUIArgs = append(out.NewTUIArgs, "-s", out.Sandbox)
		}
	}
	if len(addDirs) > 0 {
		out.WritableRoots = slices.Clone(addDirs)
		out.ServerArgs = append(out.ServerArgs, "-c", "sandbox_workspace_write.writable_roots="+jsonString(addDirs))
	}

	if sawResume {
		if len(positional) == 0 || !agent.ValidID.MatchString(positional[0]) {
			// Bare `codex resume` picker or non-UUID name: let direct TUI handle it.
			out.SkipRemote = true
			return out
		}
		out.ResumeID = positional[0]
		if len(positional) > 1 {
			out.Prompt = positional[1]
			out.HasPrompt = true
		}
	} else if len(positional) > 0 {
		out.Prompt = positional[0]
		out.HasPrompt = true
	}

	return out
}

// FullAccess is the Codex sandbox mode that runs commands without Codex's
// own sandbox.
const FullAccess = "danger-full-access"

// WithoutOwnSandbox has the Codex command run its tools without Codex's
// own sandbox, for a session Mako runs in its workspace sandbox: macOS
// cannot apply a sandbox inside another, so each command Codex ran in its
// own would fail. Every -s/--sandbox the command has is set to
// FullAccess, in each of its forms (-s X, -sX, -s=X, --sandbox X,
// --sandbox=X), and so is every -c/--config override of sandbox_mode
// (-c K=V, -cK=V, -c=K=V, --config K=V, --config=K=V); a -c override put
// first sets it for the app-server, which takes no -s. Approval modes
// stay as they are.
func WithoutOwnSandbox(command []string) []string {
	if len(command) == 0 {
		return command
	}
	full := "sandbox_mode=" + tomlString(FullAccess)
	out := []string{command[0], "-c", full}
	for i := 1; i < len(command); i++ {
		arg := command[i]
		if arg == "--" {
			return append(out, command[i:]...)
		}
		name, value, hasEq := strings.Cut(arg, "=")
		short := !strings.HasPrefix(arg, "--") && len(arg) > 2
		hasNextVal := !hasEq && i+1 < len(command) && command[i+1] != "--"
		switch {
		case (name == "-s" || name == "--sandbox") && hasEq:
			out = append(out, name+"="+FullAccess)
		case (name == "-s" || name == "--sandbox") && hasNextVal:
			out = append(out, name, FullAccess)
			i++
		case short && strings.HasPrefix(arg, "-s"):
			out = append(out, "-s"+FullAccess)
		case (name == "-c" || name == "--config") && hasEq:
			if isSandboxMode(value) {
				arg = name + "=" + full
			}
			out = append(out, arg)
		case (name == "-c" || name == "--config") && hasNextVal:
			value := command[i+1]
			if isSandboxMode(value) {
				value = full
			}
			out = append(out, arg, value)
			i++
		case short && strings.HasPrefix(arg, "-c"):
			if isSandboxMode(arg[2:]) {
				arg = "-c" + full
			}
			out = append(out, arg)
		case codexFlagTakesValue(name) && hasNextVal:
			out = append(out, arg, command[i+1])
			i++
		default:
			out = append(out, arg)
		}
	}
	return out
}

// isSandboxMode reports whether a -c override sets the sandbox mode.
func isSandboxMode(override string) bool {
	key, _, _ := strings.Cut(override, "=")
	return strings.TrimSpace(key) == "sandbox_mode"
}

// hasSandboxFlag reports whether command, before any --, has a -s or
// --sandbox in any of its forms.
func hasSandboxFlag(command []string) bool {
	args := command[min(1, len(command)):]
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			return false
		}
		name, _, hasEq := strings.Cut(arg, "=")
		if name == "-s" || name == "--sandbox" || (!strings.HasPrefix(arg, "--") && strings.HasPrefix(arg, "-s")) {
			return true
		}
		if !hasEq && codexFlagTakesValue(name) && i+1 < len(args) && args[i+1] != "--" {
			i++
		}
	}
	return false
}

// WithoutOwnSandboxTopLevel is WithoutOwnSandbox with a top-level -s of
// FullAccess, added when the command has none, as Codex takes it only
// once: a brand-new TUI sends the sandbox it was started with in
// thread/start, which only -s sets, and `codex exec` with --full-auto or
// --approve-for-me takes Codex's own sandbox back without one.
func WithoutOwnSandboxTopLevel(command []string) []string {
	out := WithoutOwnSandbox(command)
	if len(out) == 0 || hasSandboxFlag(out) {
		return out
	}
	return slices.Insert(out, 1, "-s", FullAccess)
}

// BuildServerArgv constructs the canonical `codex app-server` argv shared
// across normal managed starts, reattach restarts, and offline rewind
// (`--stdio` when listenArg is empty, `--listen <listenArg>` otherwise).
// It preserves split.ServerArgs (profile -c flags, --enable/--disable,
// --strict-config, writable_roots), strips Codex's own nested sandbox when
// withoutOwnSandbox is true, and refuses ExternalRemote launches.
func BuildServerArgv(split RemoteLaunchSplit, listenArg string, extraServerArgs []string, withoutOwnSandbox bool) ([]string, error) {
	if split.ExternalRemote {
		return nil, fmt.Errorf("codex app-server: external --remote sessions are not supported")
	}
	if split.Program == "" {
		return nil, fmt.Errorf("codex app-server: empty program")
	}
	serverArgs := slices.Clone(split.ServerArgs)
	if withoutOwnSandbox {
		full := "sandbox_mode=" + tomlString(FullAccess)
		rewritten := make([]string, 0, len(serverArgs)+2)
		hasSandboxOverride := false
		for i := 0; i < len(serverArgs); i++ {
			arg := serverArgs[i]
			name, value, hasEq := strings.Cut(arg, "=")
			hasNextVal := !hasEq && i+1 < len(serverArgs) && serverArgs[i+1] != "--"
			switch {
			case (name == "-c" || name == "--config") && hasEq:
				if isSandboxMode(value) {
					arg = name + "=" + full
					hasSandboxOverride = true
				}
				rewritten = append(rewritten, arg)
			case (name == "-c" || name == "--config") && hasNextVal:
				v := serverArgs[i+1]
				if isSandboxMode(v) {
					v = full
					hasSandboxOverride = true
				}
				rewritten = append(rewritten, arg, v)
				i++
			case !strings.HasPrefix(arg, "--") && len(arg) > 2 && strings.HasPrefix(arg, "-c"):
				if isSandboxMode(arg[2:]) {
					arg = "-c" + full
					hasSandboxOverride = true
				}
				rewritten = append(rewritten, arg)
			default:
				rewritten = append(rewritten, arg)
			}
		}
		if !hasSandboxOverride {
			rewritten = append([]string{"-c", full}, rewritten...)
		}
		serverArgs = rewritten
	}
	argv := make([]string, 0, 4+len(extraServerArgs)+len(serverArgs))
	argv = append(argv, split.Program, "app-server")
	if listenArg != "" {
		argv = append(argv, "--listen", listenArg)
	} else {
		argv = append(argv, "--stdio")
	}
	argv = append(argv, extraServerArgs...)
	argv = append(argv, serverArgs...)
	return argv, nil
}
