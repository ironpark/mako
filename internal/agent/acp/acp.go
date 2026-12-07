// Package acp provides Mako's generic Agent Client Protocol (ACP) driver.
//
// Unlike built-in PTY drivers (Claude Code, Codex, agy), any user-configured
// agent with protocol "acp" in config.json is driven over ACP stdio JSON-RPC
// (v2 with automatic fallback to v1) via github.com/ironpark/acp-go, while
// Mako records its conversation into a daemon-owned JSONL transcript file so
// ReadChat, WatchChat, SessionHost, and read_agent work uniformly across
// desktop, mobile, CLI, and mesh peers.
package acp

import (
	"cmp"
	"encoding/json"
	"fmt"
	"image/color"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const (
	// Name is the canonical driver identifier for generic ACP agents.
	Name = "acp"
	// LogsEnvKey names the environment variable pointing to Mako's ACP
	// transcript directory.
	LogsEnvKey = "MAKO_ACP_LOGS_DIR"
	// LogExt is the filename suffix of Mako-owned ACP JSONL transcripts.
	LogExt = ".acp.jsonl"
	// Caps are the protocol capability bits exposed by ACP sessions.
	Caps = protocol.CapChat | protocol.CapHooks | protocol.CapSubAgents | protocol.CapACP
)

// Agent is the generic ACP driver implementing agent.Driver, agent.Logs,
// agent.Tools, and agent.SubAgents.
type Agent struct{}

var singleton = &Agent{}

// New returns a generic ACP driver.
func New() *Agent { return singleton }

// Default returns the shared generic ACP driver instance.
func Default() *Agent { return singleton }

var (
	_ agent.Driver    = (*Agent)(nil)
	_ agent.Logs      = (*Agent)(nil)
	_ agent.Tools     = (*Agent)(nil)
	_ agent.SubAgents = (*Agent)(nil)
)

// Info describes the generic ACP driver.
func (*Agent) Info() agent.Info {
	return agent.Info{
		Name:  Name,
		Icon:  "bot",
		Color: color.NRGBA{R: 0x3b, G: 0x82, B: 0xf6, A: 0xff},
	}
}

// IsLogPath reports whether path names a Mako-owned ACP transcript file.
func IsLogPath(path string) bool {
	return path != "" && strings.HasSuffix(path, LogExt)
}

// LogDir returns the daemon's ACP transcript directory under makoDir.
func LogDir(makoDir string) string {
	return filepath.Join(makoDir, "acp-logs")
}

// LogPath returns the transcript file path for conversationID under makoDir.
func LogPath(makoDir, conversationID string) string {
	return filepath.Join(LogDir(makoDir), conversationID+LogExt)
}

// ShellCommandSpec is the parsed shell command representation from an ACP tool
// call's raw input fields. Either Argv or Command is populated on success,
// unless Conflict is non-empty (conflicting or malformed shell fields) or no
// shell command fields were supplied.
type ShellCommandSpec struct {
	Argv     []string
	Command  string
	Conflict string
}

// ParseShellCommand parses and cross-validates shell command fields (command,
// cmd, script, program, executable, args, argv) from rawInput. Any ambiguity,
// type mismatch, or discrepancy between fields sets Conflict so callers fail
// closed instead of displaying one command while authorizing another.
func ParseShellCommand(fields map[string]any) ShellCommandSpec {
	if len(fields) == 0 {
		return ShellCommandSpec{}
	}
	var cmdStr string
	for _, key := range []string{"command", "cmd", "script"} {
		v, exists := fields[key]
		if !exists || v == nil {
			continue
		}
		s, ok := v.(string)
		if !ok {
			return ShellCommandSpec{Conflict: fmt.Sprintf("non-string %q field", key)}
		}
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if cmdStr != "" && cmdStr != s {
			return ShellCommandSpec{Conflict: "conflicting command/cmd/script fields"}
		}
		cmdStr = s
	}

	var progStr string
	for _, key := range []string{"program", "executable"} {
		v, exists := fields[key]
		if !exists || v == nil {
			continue
		}
		s, ok := v.(string)
		if !ok {
			return ShellCommandSpec{Conflict: fmt.Sprintf("non-string %q field", key)}
		}
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if progStr != "" && progStr != s {
			return ShellCommandSpec{Conflict: "conflicting program/executable fields"}
		}
		progStr = s
	}
	if cmdStr != "" && progStr != "" && cmdStr != progStr {
		return ShellCommandSpec{Conflict: "conflicting command and program/executable fields"}
	}
	primary := cmp.Or(cmdStr, progStr)

	rawArgs, hasArgsKey := fields["args"]
	hasArgs := hasArgsKey && rawArgs != nil
	var args []string
	if hasArgs {
		parsed, ok := stringSlice(rawArgs)
		if !ok {
			return ShellCommandSpec{Conflict: "non-string args field"}
		}
		args = slices.Clone(parsed)
	}

	rawArgv, hasArgvKey := fields["argv"]
	hasArgv := hasArgvKey && rawArgv != nil
	var argv []string
	if hasArgv {
		parsed, ok := stringSlice(rawArgv)
		if !ok || len(parsed) == 0 || strings.TrimSpace(parsed[0]) == "" {
			return ShellCommandSpec{Conflict: "invalid or empty argv field"}
		}
		argv = slices.Clone(parsed)
	}

	if hasArgv {
		if primary != "" {
			if primary != argv[0] {
				return ShellCommandSpec{Conflict: "conflicting command and argv fields"}
			}
			if hasArgs {
				if !slices.Equal(args, argv[1:]) {
					return ShellCommandSpec{Conflict: "conflicting args and argv fields"}
				}
			} else if len(argv) != 1 {
				return ShellCommandSpec{Conflict: "conflicting command and argv fields"}
			}
		} else if hasArgs && !slices.Equal(args, argv[1:]) {
			return ShellCommandSpec{Conflict: "conflicting args and argv fields"}
		}
		return ShellCommandSpec{Argv: argv}
	}

	if hasArgs {
		if primary == "" {
			return ShellCommandSpec{Conflict: "args provided without command"}
		}
		return ShellCommandSpec{Argv: append([]string{primary}, args...)}
	}

	if primary != "" {
		return ShellCommandSpec{Command: primary}
	}
	return ShellCommandSpec{}
}

// NormalizeTool maps an ACP ToolKind, display title, raw input object, and
// optional file locations into Mako's canonical protocol.Tool* kind and
// canonical field map (used for both ChatMessage detail rendering and
// cross-agent policy.Evaluate rules).
func NormalizeTool(acpKind, title string, rawInput map[string]any, locations []string) (kind string, canon map[string]any) {
	canon = map[string]any{}
	if len(rawInput) > 0 {
		maps.Copy(canon, rawInput)
	}
	firstLoc := ""
	for _, loc := range locations {
		if loc = strings.TrimSpace(loc); loc != "" {
			firstLoc = loc
			break
		}
	}
	filePath := firstNonEmptyString(
		canon["file_path"],
		canon["filePath"],
		canon["path"],
		canon["file"],
		canon["target_file"],
		canon["filename"],
		firstLoc,
	)
	shellSpec := ParseShellCommand(rawInput)
	cmdStr := ""
	switch {
	case shellSpec.Conflict != "":
		// Never surface a single potentially spoofed field when shell fields conflict.
		cmdStr = ""
	case len(shellSpec.Argv) > 0:
		cmdStr = joinShellArgs(shellSpec.Argv)
	case shellSpec.Command != "":
		cmdStr = shellSpec.Command
	}
	pattern := firstNonEmptyString(canon["pattern"], canon["query"], canon["glob"], canon["regex"])
	urlStr := firstNonEmptyString(canon["url"], canon["uri"])

	switch strings.ToLower(strings.TrimSpace(acpKind)) {
	case "read":
		kind = protocol.ToolRead
		if filePath != "" {
			canon["path"] = filePath
			canon["file_path"] = filePath
		}
	case "edit":
		kind = protocol.ToolEdit
		if filePath != "" {
			canon["path"] = filePath
			canon["file_path"] = filePath
		}
	case "delete", "move":
		kind = protocol.ToolWrite
		if filePath != "" {
			canon["path"] = filePath
			canon["file_path"] = filePath
		}
	case "search":
		kind = protocol.ToolSearch
		if pattern != "" {
			canon["pattern"] = pattern
		}
		if filePath != "" {
			canon["path"] = filePath
		}
	case "execute":
		kind = protocol.ToolShell
		if shellSpec.Conflict != "" {
			delete(canon, "command")
		} else {
			if cmdStr == "" {
				cmdStr = strings.TrimSpace(title)
			}
			if cmdStr != "" {
				canon["command"] = cmdStr
			}
			deleteRedundantShellKeys(canon)
		}
	case "fetch":
		if urlStr != "" {
			kind = protocol.ToolFetch
			canon["url"] = urlStr
		} else {
			kind = protocol.ToolWebSearch
			if pattern != "" {
				canon["query"] = pattern
			}
		}
	default:
		// Best-effort inference when an ACP agent reports "other" or omits kind.
		switch {
		case shellSpec.Conflict != "":
			kind = protocol.ToolShell
			delete(canon, "command")
		case cmdStr != "":
			kind = protocol.ToolShell
			canon["command"] = cmdStr
			deleteRedundantShellKeys(canon)
		case urlStr != "":
			kind = protocol.ToolFetch
			canon["url"] = urlStr
		case pattern != "":
			kind = protocol.ToolSearch
			canon["pattern"] = pattern
			if filePath != "" {
				canon["path"] = filePath
			}
		case filePath != "":
			lower := strings.ToLower(title)
			switch {
			case strings.Contains(lower, "write") || strings.Contains(lower, "create") || strings.Contains(lower, "delete") || strings.Contains(lower, "remove") || strings.Contains(lower, "move") || strings.Contains(lower, "rename"):
				kind = protocol.ToolWrite
			case strings.Contains(lower, "edit") || strings.Contains(lower, "patch") || strings.Contains(lower, "replace"):
				kind = protocol.ToolEdit
			case strings.Contains(lower, "read") || strings.Contains(lower, "view") || strings.Contains(lower, "open") || strings.Contains(lower, "cat") || strings.Contains(lower, "inspect") || strings.Contains(lower, "show"):
				kind = protocol.ToolRead
			}
			canon["path"] = filePath
			canon["file_path"] = filePath
		}
	}
	if len(canon) == 0 {
		return kind, nil
	}
	return kind, canon
}

// Tool implements agent.Tools for generic ACP tool calls.
func (*Agent) Tool(name string, args json.RawMessage) (string, map[string]any) {
	fields := agent.Fields(args)
	acpKind := firstNonEmptyString(fields["_acp_kind"], fields["kind"])
	if acpKind == "" {
		lower := strings.ToLower(strings.TrimSpace(name))
		switch lower {
		case "read", "read_file", "read_text_file", "fs/read_text_file":
			acpKind = "read"
		case "edit", "edit_file", "patch", "apply_patch":
			acpKind = "edit"
		case "write", "write_file", "write_text_file", "fs/write_text_file", "delete", "move":
			acpKind = "delete"
		case "search", "grep", "glob", "find":
			acpKind = "search"
		case "execute", "bash", "shell", "run", "terminal", "terminal/create":
			acpKind = "execute"
		case "fetch", "web_fetch", "web_search", "http":
			acpKind = "fetch"
		}
	}
	return NormalizeTool(acpKind, name, fields, nil)
}

// Output implements agent.Tools. ACP tool outputs are already clean strings.
func (*Agent) Output(_, text string) (string, int) {
	return text, -1
}

// DetailForCall returns a concise single-line summary for an ACP tool call.
func DetailForCall(kind string, canon map[string]any, title string, locations []string) string {
	if d := agent.Detail(kind, canon); d != "" {
		return d
	}
	for _, loc := range locations {
		if loc = strings.TrimSpace(loc); loc != "" {
			return loc
		}
	}
	return cmp.Or(strings.TrimSpace(title), kind)
}

func deleteRedundantShellKeys(canon map[string]any) {
	delete(canon, "args")
	delete(canon, "argv")
	delete(canon, "cmd")
	delete(canon, "script")
	delete(canon, "program")
	delete(canon, "executable")
}

func firstNonEmptyString(vals ...any) string {
	for _, v := range vals {
		if s, ok := v.(string); ok {
			if s = strings.TrimSpace(s); s != "" {
				return s
			}
		}
	}
	return ""
}

func joinShellArgs(argv []string) string {
	quoted := make([]string, len(argv))
	for i, arg := range argv {
		if arg == "" || strings.ContainsAny(arg, " \t\n\r'\"\\|&;<>()$`*?[]#~={}") {
			quoted[i] = "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'"
		} else {
			quoted[i] = arg
		}
	}
	return strings.Join(quoted, " ")
}

func stringSlice(v any) ([]string, bool) {
	switch xs := v.(type) {
	case []string:
		return xs, true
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
