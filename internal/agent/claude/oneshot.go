package claude

import (
	"encoding/json"
	"errors"
	"slices"
	"strings"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/protocol"
)

// WithYolo adds the CLI flag that bypasses all permission checks.
func (*Agent) WithYolo(l *agent.Launch) {
	l.Command = agent.AppendFlagOnce(l.Command, "--dangerously-skip-permissions")
}

// YoloFlags lists the CLI flags that enable YOLO mode.
func (*Agent) YoloFlags() []string {
	return []string{"--dangerously-skip-permissions"}
}

// PermissionModes lists Claude Code's startup permission modes (excluding YOLO).
func (*Agent) PermissionModes() []string {
	return []string{"manual", "acceptEdits", "auto", "plan", "dontAsk"}
}

// WithPermission adds --permission-mode for supported Claude Code startup modes.
func (*Agent) WithPermission(l *agent.Launch, mode string) {
	switch mode {
	case "manual":
		l.Command = append(slices.Clone(l.Command), "--permission-mode", "default")
	case "acceptEdits", "auto", "plan", "dontAsk":
		l.Command = append(slices.Clone(l.Command), "--permission-mode", mode)
	}
}

// SupportsNoToolsOneShot reports that Claude Code can genuinely disable all
// built-in tools, slash commands, project settings, and MCP servers in
// one-shot print mode.
func (*Agent) SupportsNoToolsOneShot() bool { return true }

// stripClaudeNoToolsConflicts removes any pre-existing tool, plugin, MCP,
// settings source, add-dir, session, side-effect, or permission flags (as well
// as "--" and any trailing positional arguments) that could re-enable tools,
// MCP servers, or side effects during a zero-tool one-shot run.
func stripClaudeNoToolsConflicts(cmd []string) []string {
	if len(cmd) <= 1 {
		return slices.Clone(cmd)
	}
	variadic := []string{
		"--tools", "--allowedTools", "--allowed-tools",
		"--disallowedTools", "--disallowed-tools",
		"--mcp-config", "--add-dir", "--file", "--plugin-dir",
	}
	valued := []string{
		"--setting-sources", "--permission-mode",
		"--plugin-url", "--permission-prompts", "--permission-prompt-tool",
		"--agent", "--agents", "--session-id",
	}
	optionalValued := []string{
		"--worktree", "-w", "--from-pr", "--resume", "-r",
	}
	boolFlags := []string{
		"--dangerously-skip-permissions",
		"--allow-dangerously-skip-permissions",
		"--strict-mcp-config",
		"--disable-slash-commands",
		"--no-session-persistence",
		"--chrome", "--brief", "--ide",
		"--continue", "-c", "--fork-session",
		"--print", "-p",
		"--bg", "--background", "--desktop", "--remote-control",
	}

	out := make([]string, 0, len(cmd))
	out = append(out, cmd[0])
	for i := 1; i < len(cmd); i++ {
		arg := cmd[i]
		if arg == "--" {
			// Strip "--" and any trailing positional arguments so appended
			// zero-tool flags are never parsed as positional arguments.
			break
		}
		name, _, hasEq := strings.Cut(arg, "=")
		switch {
		case slices.Contains(boolFlags, name):
			continue
		case slices.Contains(valued, name):
			if !hasEq && i+1 < len(cmd) && cmd[i+1] != "--" {
				i++
			}
			continue
		case slices.Contains(optionalValued, name):
			if !hasEq && i+1 < len(cmd) && !strings.HasPrefix(cmd[i+1], "-") {
				i++
			}
			continue
		case slices.Contains(variadic, name):
			if !hasEq {
				for i+1 < len(cmd) && !strings.HasPrefix(cmd[i+1], "-") {
					i++
				}
			}
			continue
		default:
			out = append(out, arg)
		}
	}
	return out
}

// PrepareOneShot configures Claude Code for a single non-interactive print run.
func (*Agent) PrepareOneShot(l *agent.Launch, req agent.OneShotRequest, _, _ string) (agent.OneShotPrepared, error) {
	cmd := slices.Clone(l.Command)
	if req.NoTools {
		cmd = stripClaudeNoToolsConflicts(cmd)
		// Sanitize every caller-supplied --settings flag and fail closed if any
		// cannot be read or merged, so no unsanitized settings file remains active.
		tmp := agent.Launch{Command: cmd, Env: l.Env}
		if err := mergeAllSettings(&tmp, func(doc map[string]any) {
			doc["disableAllHooks"] = true
			delete(doc, "hooks")
			delete(doc, "permissions")
			delete(doc, "enableAllProjectMcpServers")
			delete(doc, "enabledMcpjsonServers")
			delete(doc, "enabledPlugins")
			delete(doc, "extraKnownMarketplaces")
			delete(doc, "statusLine")
		}); err != nil {
			return agent.OneShotPrepared{}, err
		}
		cmd = append(tmp.Command,
			"--print",
			"--no-session-persistence",
			"--tools", "",
			"--strict-mcp-config",
			"--setting-sources", "",
			"--disable-slash-commands",
			"--permission-prompts", "none",
		)
	} else {
		cmd = append(cmd, "--print", "--no-session-persistence")
		// Internal one-shot runs (agents:ask, templates, summaries) must not trigger
		// heavy user or project lifecycle hooks.
		tmp := agent.Launch{Command: cmd, Env: l.Env}
		mergeSettings(&tmp, func(doc map[string]any) {
			doc["disableAllHooks"] = true
		})
		cmd = tmp.Command
		if !slices.Contains(cmd, "--dangerously-skip-permissions") && !slices.Contains(cmd, "--permission-prompts") {
			cmd = append(cmd, "--permission-prompts", "none")
		}
	}
	prompt := req.Prompt
	if req.Format == "json" {
		cmd = append(cmd, "--output-format", "json")
		if schema := strings.TrimSpace(req.JSONSchema); schema != "" {
			cmd = append(cmd, "--json-schema", schema)
		} else {
			prompt = agent.JSONPromptSuffix(prompt, "json", "")
		}
		l.Command = cmd
		return agent.OneShotPrepared{
			Stdin: prompt,
			Parse: func(stdout, stderr []byte) (string, error) {
				var env struct {
					IsError          bool            `json:"is_error"`
					Result           string          `json:"result"`
					StructuredOutput json.RawMessage `json:"structured_output"`
					Errors           []string        `json:"errors"`
				}
				if json.Unmarshal(stdout, &env) == nil {
					if env.IsError {
						if authErr := ClassifyOneShotError(stdout, stderr); authErr != nil {
							return "", &protocol.CodedError{
								Code:    protocol.CodeAuthError,
								Message: authErr.GetSummary() + ". " + authErr.GetGuidance(),
							}
						}
						msg := strings.TrimSpace(env.Result)
						if msg == "" {
							msg = strings.Join(env.Errors, "; ")
						}
						if msg == "" {
							msg = strings.TrimSpace(string(stderr))
						}
						return "", errors.New(msg)
					}
					if len(env.StructuredOutput) > 0 && string(env.StructuredOutput) != "null" {
						return agent.CompactJSON(env.StructuredOutput), nil
					}
					if strings.TrimSpace(env.Result) != "" {
						return agent.ExtractJSON(env.Result)
					}
				}
				return agent.ExtractJSON(string(stdout))
			},
		}, nil
	}
	cmd = append(cmd, "--output-format", "text")
	l.Command = cmd
	return agent.OneShotPrepared{
		Stdin: prompt,
		Parse: func(stdout, _ []byte) (string, error) {
			return strings.TrimSpace(string(stdout)), nil
		},
	}, nil
}
