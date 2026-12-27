package claude

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// LaunchCapabilities declares Claude Code's structured startup options.
func (*Agent) LaunchCapabilities() agent.LaunchCapabilities {
	return agent.LaunchCapabilities{
		Yolo:             true,
		YoloFlags:        []string{"--dangerously-skip-permissions"},
		PermissionModes:  []string{"manual", "acceptEdits", "auto", "plan", "dontAsk"},
		Fast:             true,
		CommitSignature:  true,
		AgentsMDFallback: true,
		AutoMemory:       true,
	}
}

// NormalizeModelEffort leaves Claude Code model and effort selections as-is.
func (*Agent) NormalizeModelEffort(model, effort string) (string, string) {
	return model, effort
}

// ConfigureLaunch applies Claude Code's startup options in precedence order,
// hoisting any caller --settings operands before Mako's managed settings.
func (a *Agent) ConfigureLaunch(l *agent.Launch, opts agent.LaunchOptions) []string {
	if opts.Yolo {
		a.WithYolo(l)
	} else if opts.Permission != "" {
		a.WithPermission(l, opts.Permission)
	}
	rest := opts.RequestArgs
	if len(opts.RequestArgs) > 0 {
		var reqSettings []string
		reqSettings, rest = a.ExtractSettingsArgs(opts.RequestArgs)
		l.Command = append(l.Command, reqSettings...)
	}
	a.WithCommitSignature(l, opts.CommitSignature)
	a.WithAgentsMDFallback(l, opts.AgentsMDFallback)
	a.WithAutoMemory(l, opts.AutoMemory)
	if opts.Fast != nil {
		a.WithFast(l, *opts.Fast)
	}
	if a.hasBypassPermissions(l.Command, rest) {
		a.WithSkipDangerousModePermissionPrompt(l)
	}
	return rest
}

// hasBypassPermissions reports whether cmd or extra request args enable Claude
// Code's Bypass Permissions mode (--dangerously-skip-permissions or
// --permission-mode bypassPermissions), respecting "--" and valued flags.
func (a *Agent) hasBypassPermissions(cmd, rest []string) bool {
	scan := func(args []string) bool {
		for i := 0; i < len(args); i++ {
			arg := args[i]
			if arg == "--" {
				return false
			}
			switch {
			case arg == "--dangerously-skip-permissions" || arg == "--dangerously-skip-permissions=true":
				return true
			case strings.EqualFold(arg, "--permission-mode=bypassPermissions"):
				return true
			case arg == "--permission-mode" && i+1 < len(args):
				i++
				if strings.EqualFold(args[i], "bypassPermissions") {
					return true
				}
			case slices.Contains(a.Values, arg) && i+1 < len(args):
				i++
			}
		}
		return false
	}
	if len(cmd) > 1 && scan(cmd[1:]) {
		return true
	}
	return scan(rest)
}

// WithYolo adds the CLI flag that bypasses all permission checks.
func (*Agent) WithYolo(l *agent.Launch) {
	l.Command = agent.AppendFlagOnce(l.Command, "--dangerously-skip-permissions")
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

// FastOneShotModel returns Claude Code's fast low-cost model for utility tasks.
func (*Agent) FastOneShotModel() string { return "haiku" }

// filterClaudeNoToolsArgs validates and rebuilds cmd in a SINGLE pass for a
// zero-tool one-shot run using an explicit allowlist of safe read-only
// inference options, collecting all --settings operands directly (omitted from
// out so argv is never scanned twice), stripping known interactive/session/tool
// flags that standard Mako Claude profiles carry, and rejecting unrecognized or
// disallowed flags, "--", and positional arguments.
func filterClaudeNoToolsArgs(cmd []string) ([]string, []claudeSettingsOperand, error) {
	if len(cmd) <= 1 {
		return slices.Clone(cmd), nil, nil
	}
	allowedValued := []string{
		"--model",
		"--fallback-model",
		"--effort",
		"--max-budget-usd",
		"--system-prompt",
		"--append-system-prompt",
	}
	allowedVariadic := []string{
		"--betas",
	}
	allowedBool := []string{
		"--verbose",
	}
	strippedVariadic := []string{
		"--tools", "--allowedTools", "--allowed-tools",
		"--disallowedTools", "--disallowed-tools",
		"--mcp-config", "--add-dir", "--file", "--plugin-dir",
	}
	strippedValued := []string{
		"--setting-sources", "--permission-mode",
		"--plugin-url", "--permission-prompts", "--permission-prompt-tool",
		"--agent", "--agents", "--session-id", "--output-format",
	}
	strippedOptionalValued := []string{
		"--worktree", "-w", "--from-pr", "--resume", "-r",
	}
	strippedBool := []string{
		"--dangerously-skip-permissions",
		"--allow-dangerously-skip-permissions",
		"--strict-mcp-config",
		"--disable-slash-commands",
		"--no-session-persistence",
		"--chrome", "--brief", "--ide",
		"--continue", "-c", "--fork-session",
		"--print", "-p",
		"--bg", "--background", "--desktop",
	}

	out := make([]string, 0, len(cmd))
	out = append(out, cmd[0])
	var settingsOps []claudeSettingsOperand
	for i := 1; i < len(cmd); i++ {
		arg := cmd[i]
		if arg == "--" {
			return nil, nil, errors.New("claude: \"--\" and positional arguments are not permitted in zero-tool one-shot mode")
		}
		if !strings.HasPrefix(arg, "-") {
			return nil, nil, fmt.Errorf("claude: positional argument at arg %d is not permitted in zero-tool one-shot mode", i)
		}
		name, val, hasEq := strings.Cut(arg, "=")
		switch {
		case name == settingsFlag:
			if hasEq {
				settingsOps = append(settingsOps, claudeSettingsOperand{argIdx: i, raw: val})
				continue
			}
			if i+1 >= len(cmd) {
				return nil, nil, fmt.Errorf("claude: --settings at arg %d is missing a value", i)
			}
			settingsOps = append(settingsOps, claudeSettingsOperand{argIdx: i, raw: cmd[i+1]})
			i++
		case slices.Contains(allowedBool, name):
			out = append(out, arg)
		case slices.Contains(allowedValued, name):
			if hasEq {
				out = append(out, arg)
				continue
			}
			if i+1 >= len(cmd) {
				return nil, nil, fmt.Errorf("claude: flag %s requires a value", name)
			}
			out = append(out, arg, cmd[i+1])
			i++
		case slices.Contains(allowedVariadic, name):
			if hasEq {
				out = append(out, arg)
				continue
			}
			start := i + 1
			for i+1 < len(cmd) && !strings.HasPrefix(cmd[i+1], "-") {
				i++
			}
			if i < start {
				return nil, nil, fmt.Errorf("claude: flag %s requires at least one value", name)
			}
			out = append(out, arg)
			out = append(out, cmd[start:i+1]...)
		case slices.Contains(strippedBool, name):
			continue
		case slices.Contains(strippedValued, name):
			if !hasEq && i+1 < len(cmd) && cmd[i+1] != "--" {
				i++
			}
			continue
		case slices.Contains(strippedOptionalValued, name):
			if !hasEq && i+1 < len(cmd) && !strings.HasPrefix(cmd[i+1], "-") {
				i++
			}
			continue
		case slices.Contains(strippedVariadic, name):
			if !hasEq {
				for i+1 < len(cmd) && !strings.HasPrefix(cmd[i+1], "-") {
					i++
				}
			}
			continue
		default:
			return nil, nil, fmt.Errorf("claude: flag %s is not permitted in zero-tool one-shot mode", name)
		}
	}
	return out, settingsOps, nil
}

// PrepareOneShot configures Claude Code for a single non-interactive print run.
func (a *Agent) PrepareOneShot(l *agent.Launch, req agent.OneShotRequest, workDir, _ string) (agent.OneShotPrepared, error) {
	cmd := slices.Clone(l.Command)
	dir := cmp.Or(workDir, l.Dir)
	if req.NoTools {
		filtered, settingsOps, err := filterClaudeNoToolsArgs(cmd)
		if err != nil {
			return agent.OneShotPrepared{}, err
		}
		// Sanitize and merge every collected --settings operand against the
		// strict safe-key allowlist and fail closed on unreadable/invalid JSON
		// or command-bearing credential helpers.
		sanitizedSettings, err := sanitizeNoToolsSettingsOperands(settingsOps, l.Env, dir)
		if err != nil {
			return agent.OneShotPrepared{}, err
		}
		cmd = append(filtered,
			"--settings", sanitizedSettings,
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
		tmp := agent.Launch{Command: cmd, Env: l.Env, Dir: dir}
		a.mergeSettings(&tmp, func(doc map[string]any) {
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
