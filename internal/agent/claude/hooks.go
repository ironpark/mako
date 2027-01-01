package claude

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// hookEvents are the events mako hooks in every version. Notification says
// when Claude asks the user something; PostToolUseFailure stands in for
// PostToolUse when the tool failed; PostCompact says whether a compaction
// ended within a turn.
var hookEvents = []agent.HookEvent{
	{Name: "SessionStart", Timeout: agent.HookTimeout}, {Name: "UserPromptSubmit", Timeout: agent.HookTimeout},
	{Name: "PostToolUse", Timeout: agent.HookTimeout}, {Name: "PostToolUseFailure", Timeout: agent.HookTimeout},
	{Name: "PermissionRequest", Timeout: agent.ApprovalTimeout},
	{Name: "Notification", Timeout: agent.HookTimeout}, {Name: "PreCompact", Timeout: agent.HookTimeout}, {Name: "PostCompact", Timeout: agent.HookTimeout},
	{Name: "Stop", Timeout: agent.HookTimeout},
	{Name: "SessionEnd", Timeout: agent.HookTimeout},
	{Name: "SubagentStart", Timeout: agent.HookTimeout}, {Name: "SubagentStop", Timeout: agent.HookTimeout},
	{Name: "StopFailure", Timeout: agent.HookTimeout},
}

// settingsFlag takes settings for one launch, hooks and a status line among
// them, alongside the user's own.
const settingsFlag = "--settings"

// WithCommitSignature configures Claude Code's git commit and pull request
// attribution signatures. When enabled is false, it sets both
// attribution.commit and attribution.pr to "" in --settings so Claude Code
// omits its Co-Authored-By trailer and PR attribution footer. When enabled is
// true, Claude Code's own default or user settings apply.
func (a *Agent) WithCommitSignature(l *agent.Launch, enabled bool) {
	if enabled {
		return
	}
	a.mergeSettings(l, func(doc map[string]any) {
		if b, ok := doc["attribution"].(bool); ok && !b {
			return
		}
		attr, _ := doc["attribution"].(map[string]any)
		if attr == nil {
			attr = map[string]any{}
		}
		attr["commit"] = ""
		attr["pr"] = ""
		doc["attribution"] = attr
	})
}

const (
	// agentsMDCompatPluginID is read by Claude Code v2.1.277+ (including
	// v2.1.285+, which accepts either agents-md@builtin or
	// cc-plugin-agents-md@builtin).
	agentsMDCompatPluginID    = "agents-md@builtin"
	agentsMDCanonicalPluginID = "cc-plugin-agents-md@builtin"
)

// WithAgentsMDFallback configures Claude Code's built-in AGENTS.md
// project-instruction fallback via --settings. When enabled is true (the
// default), it sets pluginConfigs["agents-md@builtin"].options.instructionFiles
// to "claude-md-or-agents-md" unless the launch's --settings already specifies
// an explicit instructionFiles mode. When enabled is false, it restricts any
// mode that includes AGENTS.md (or unset) to "claude-md" without broadening
// stricter policies such as "managed-only".
func (a *Agent) WithAgentsMDFallback(l *agent.Launch, enabled bool) {
	a.mergeSettings(l, func(doc map[string]any) {
		plugins, _ := doc["pluginConfigs"].(map[string]any)
		if plugins == nil {
			plugins = map[string]any{}
		}
		if enabled {
			for _, pid := range []string{agentsMDCanonicalPluginID, agentsMDCompatPluginID} {
				if _, ok := instructionFilesMode(plugins, pid); ok {
					return
				}
			}
			setInstructionFiles(plugins, agentsMDCompatPluginID, "claude-md-or-agents-md")
			doc["pluginConfigs"] = plugins
			return
		}
		canonMode, hasCanonMode := instructionFilesMode(plugins, agentsMDCanonicalPluginID)
		compatMode, hasCompatMode := instructionFilesMode(plugins, agentsMDCompatPluginID)
		canonExcludes := hasCanonMode && !includesAgentsMD(canonMode)
		compatExcludes := hasCompatMode && !includesAgentsMD(compatMode)
		if hasCanonMode && includesAgentsMD(canonMode) {
			target := "claude-md"
			if compatExcludes {
				target = compatMode
			}
			setInstructionFiles(plugins, agentsMDCanonicalPluginID, target)
		}
		if hasCompatMode && includesAgentsMD(compatMode) {
			target := "claude-md"
			if canonExcludes {
				target = canonMode
			}
			setInstructionFiles(plugins, agentsMDCompatPluginID, target)
		}
		if !canonExcludes && !compatExcludes {
			if _, hasCanonical := plugins[agentsMDCanonicalPluginID]; hasCanonical {
				setInstructionFiles(plugins, agentsMDCanonicalPluginID, "claude-md")
			}
			setInstructionFiles(plugins, agentsMDCompatPluginID, "claude-md")
		}
		doc["pluginConfigs"] = plugins
	})
}

func instructionFilesMode(plugins map[string]any, pluginID string) (string, bool) {
	cfg, ok := plugins[pluginID].(map[string]any)
	if !ok {
		return "", false
	}
	opts, ok := cfg["options"].(map[string]any)
	if !ok {
		return "", false
	}
	v, ok := opts["instructionFiles"].(string)
	if !ok {
		return "", false
	}
	v = strings.TrimSpace(v)
	return v, v != ""
}

func includesAgentsMD(mode string) bool {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "", "claude-md-or-agents-md", "claude-md-and-agents-md", "agents-md":
		return true
	}
	return strings.Contains(strings.ToLower(mode), "agents-md")
}

func setInstructionFiles(plugins map[string]any, pluginID, mode string) {
	cfg, _ := plugins[pluginID].(map[string]any)
	if cfg == nil {
		cfg = map[string]any{}
	}
	opts, _ := cfg["options"].(map[string]any)
	if opts == nil {
		opts = map[string]any{}
	}
	opts["instructionFiles"] = mode
	cfg["options"] = opts
	plugins[pluginID] = cfg
}

// WithAutoMemory configures Claude Code's automatic memory feature via
// --settings. When enabled is true, Claude Code's own default or user settings
// apply. When enabled is false, it sets autoMemoryEnabled to false.
func (a *Agent) WithAutoMemory(l *agent.Launch, enabled bool) {
	if enabled {
		return
	}
	a.mergeSettings(l, func(doc map[string]any) {
		doc["autoMemoryEnabled"] = false
	})
}

// WithSkipDangerousModePermissionPrompt suppresses Claude Code's interactive
// Bypass Permissions confirmation dialog via --settings when Mako launches or
// resumes Claude in YOLO / bypassPermissions mode, unless the launch's
// --settings already specifies skipDangerousModePermissionPrompt explicitly.
func (a *Agent) WithSkipDangerousModePermissionPrompt(l *agent.Launch) {
	a.mergeSettings(l, func(doc map[string]any) {
		if _, exists := doc["skipDangerousModePermissionPrompt"]; !exists {
			doc["skipDangerousModePermissionPrompt"] = true
		}
	})
}

// WithFast configures Claude Code's fast mode via --settings.
func (a *Agent) WithFast(l *agent.Launch, enabled bool) {
	a.mergeSettings(l, func(doc map[string]any) {
		doc["fastMode"] = enabled
	})
}

// InitialFastMode reads Claude Code's initial fastMode state from the launch's
// --settings flag, falling back to the user's settings.json.
func (a *Agent) InitialFastMode(l agent.Launch) (bool, bool) {
	if len(l.Command) > 1 {
		spans := a.scanSettingsSpans(l.Command[1:])
		for _, span := range slices.Backward(spans) {
			if doc, ok := loadSettingsJSON(span.raw, l.Env, l.Dir); ok {
				if v, ok := doc["fastMode"].(bool); ok {
					return v, true
				}
			}
		}
	}
	if configDir := configDir(l); configDir != "" {
		if doc, ok := loadSettingsJSON(filepath.Join(configDir, "settings.json"), l.Env, l.Dir); ok {
			if v, ok := doc["fastMode"].(bool); ok {
				return v, true
			}
		}
	}
	return false, false
}

// configDir is the folder of the user's settings l goes by, "" for none.
func configDir(l agent.Launch) string {
	if dir := cmp.Or(strings.TrimSpace(l.Env["CLAUDE_CONFIG_DIR"]), strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR"))); dir != "" {
		return dir
	}
	home := l.Env["HOME"]
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	if home == "" {
		return ""
	}
	return filepath.Join(home, ".claude")
}

// settingsFiles are the project's and the user's settings.json l goes by, the
// one that wins first.
func settingsFiles(l agent.Launch) (files []string) {
	if l.Dir != "" {
		files = append(files,
			filepath.Join(l.Dir, ".claude", "settings.local.json"),
			filepath.Join(l.Dir, ".claude", "settings.json"),
		)
	}
	if configDir := configDir(l); configDir != "" {
		files = append(files, filepath.Join(configDir, "settings.json"))
	}
	return files
}

// RunsUnasked implements agent.UnaskedDetector: whether l starts in Bypass
// Permissions mode, by its flags or else the settings it goes by.
func (a *Agent) RunsUnasked(l agent.Launch) bool {
	if len(l.Command) == 0 {
		return false
	}
	args := l.Command[1:]
	if a.hasBypassPermissions(l.Command, nil) {
		return true
	}
	if a.hasFlag(args, "--permission-mode") {
		return false
	}
	var sources []string
	for _, span := range slices.Backward(a.scanSettingsSpans(args)) {
		sources = append(sources, span.raw)
	}
	for _, source := range append(sources, settingsFiles(l)...) {
		doc, _ := loadSettingsJSON(source, l.Env, l.Dir)
		permissions, _ := doc["permissions"].(map[string]any)
		if mode, ok := permissions["defaultMode"].(string); ok {
			return strings.EqualFold(mode, "bypassPermissions")
		}
	}
	return false
}

// hasFlag reports whether args give flag, alone or as flag=value.
func (a *Agent) hasFlag(args []string, flag string) bool {
	for i := 0; i < len(args) && args[i] != "--"; i++ {
		if args[i] == flag || strings.HasPrefix(args[i], flag+"=") {
			return true
		}
		if slices.Contains(a.Values, args[i]) {
			i++
		}
	}
	return false
}

// DefaultModelEffort resolves Claude Code's effective default model and
// reasoning effort from launch flags (--model, --effort, --settings), env
// (CLAUDE_CODE_EFFORT_LEVEL), project .claude/settings*.json, and user
// settings.json.
func (a *Agent) DefaultModelEffort(l agent.Launch) (model, effort string) {
	// 1. CLI flags (--model, --effort).
	if len(l.Command) > 1 {
		args := l.Command[1:]
		for i := 0; i < len(args); i++ {
			arg := args[i]
			if arg == "--" {
				break
			}
			switch {
			case arg == "--model" && i+1 < len(args):
				i++
				if v := strings.TrimSpace(args[i]); v != "" {
					model = v
				}
			case strings.HasPrefix(arg, "--model="):
				if v := strings.TrimSpace(strings.TrimPrefix(arg, "--model=")); v != "" {
					model = v
				}
			case arg == "--effort" && i+1 < len(args):
				i++
				if v := strings.TrimSpace(args[i]); v != "" {
					effort = v
				}
			case strings.HasPrefix(arg, "--effort="):
				if v := strings.TrimSpace(strings.TrimPrefix(arg, "--effort=")); v != "" {
					effort = v
				}
			}
		}
		// 2. CLI --settings operands (last wins).
		if model == "" || effort == "" {
			spans := a.scanSettingsSpans(args)
			for _, span := range slices.Backward(spans) {
				doc, ok := loadSettingsJSON(span.raw, l.Env, l.Dir)
				if !ok {
					continue
				}
				if model == "" {
					if v, ok := doc["model"].(string); ok {
						model = strings.TrimSpace(v)
					}
				}
				if effort == "" {
					if v, ok := doc["effortLevel"].(string); ok {
						effort = strings.TrimSpace(v)
					}
				}
				if model != "" && effort != "" {
					return model, effort
				}
			}
		}
	}
	// 3. Environment variable for effort.
	if effort == "" {
		if v := strings.TrimSpace(l.Env["CLAUDE_CODE_EFFORT_LEVEL"]); v != "" {
			effort = v
		}
	}
	// 4. Project and user settings.json in Claude's precedence order.
	for _, f := range settingsFiles(l) {
		doc, ok := loadSettingsJSON(f, l.Env, l.Dir)
		if !ok {
			continue
		}
		if model == "" {
			if v, ok := doc["model"].(string); ok {
				model = strings.TrimSpace(v)
			}
		}
		if effort == "" {
			if v, ok := doc["effortLevel"].(string); ok {
				effort = strings.TrimSpace(v)
			}
		}
		if model != "" && effort != "" {
			break
		}
	}
	return model, effort
}

// WithHooks gives the hooks, and the status line, as a --settings document.
// If the command already passes --settings pointing to readable JSON or an
// inline JSON object, mako merges its hooks (preserving existing matchers) and
// sets statusLine unless already configured; an unreadable --settings is left
// untouched and WithHooks returns false.
func (a *Agent) WithHooks(l *agent.Launch, hook, status, _ string) bool {
	return a.addHooks(l, hook, status, hookEvents)
}

// interruptEvents are the events of WithInterruptHook.
var interruptEvents = []agent.HookEvent{{Name: "Interrupt", Timeout: agent.HookTimeout}}

func (a *Agent) WithInterruptHook(l *agent.Launch, hook string) bool {
	return a.addHooks(l, hook, "", interruptEvents)
}

func (a *Agent) addHooks(l *agent.Launch, hook, status string, events []agent.HookEvent) bool {
	type handler struct {
		Type    string `json:"type"`
		Command string `json:"command"`
		Timeout int    `json:"timeout,omitempty"`
	}
	type matcher struct {
		Hooks []handler `json:"hooks"`
	}
	makoHooks := map[string][]matcher{}
	for _, e := range events {
		h := handler{Type: "command", Command: hook}
		if e.Timeout != agent.HookTimeout {
			h.Timeout = e.Timeout
		}
		makoHooks[e.Name] = []matcher{{Hooks: []handler{h}}}
	}

	return a.mergeSettings(l, func(doc map[string]any) {
		existingHooks, _ := doc["hooks"].(map[string]any)
		if existingHooks == nil {
			existingHooks = map[string]any{}
		}
		for name, added := range makoHooks {
			var list []any
			if cur, ok := existingHooks[name].([]any); ok {
				list = append(list, cur...)
			}
			for _, m := range added {
				list = append(list, m)
			}
			existingHooks[name] = list
		}
		doc["hooks"] = existingHooks
		if status != "" {
			if _, has := doc["statusLine"]; !has {
				doc["statusLine"] = map[string]any{"type": "command", "command": status}
			}
		}
	})
}

type settingsSpan struct {
	start, end int
	raw        string
	inlineEq   bool
}

func (a *Agent) takesNextValue(name string) bool {
	if a != nil && len(a.Values) > 0 {
		return name == a.PinFlag || slices.Contains(a.Values, name) || slices.Contains(a.ResumeFlags, name) || slices.Contains(a.PickerValues, name)
	}
	return name == "--session-id" || name == "--resume" || name == "-r" || name == "--from-pr" || slices.Contains(claudeValueFlags, name)
}

// scanSettingsSpans locates every --settings / --settings=... occurrence in
// args, stopping at "--" and skipping the value operand of other valued flags.
func (a *Agent) scanSettingsSpans(args []string) []settingsSpan {
	var spans []settingsSpan
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		switch {
		case arg == settingsFlag:
			if i+1 < len(args) {
				spans = append(spans, settingsSpan{start: i, end: i + 2, raw: args[i+1]})
				i++
			} else {
				spans = append(spans, settingsSpan{start: i, end: i + 1, raw: ""})
			}
		case strings.HasPrefix(arg, settingsFlag+"="):
			spans = append(spans, settingsSpan{start: i, end: i + 1, raw: strings.TrimPrefix(arg, settingsFlag+"="), inlineEq: true})
		case strings.HasPrefix(arg, "-") && !strings.Contains(arg, "=") && a.takesNextValue(arg):
			if i+1 < len(args) {
				i++
			}
		}
	}
	return spans
}

// ExtractSettingsArgs splits any --settings operands from per-launch request
// args (respecting "--" and valued flags) so ResolveWith can compose them in
// precedence order with agent/profile --settings before applying managed
// settings while keeping remaining request args at the end of the command.
func (a *Agent) ExtractSettingsArgs(args []string) (settingsArgs, rest []string) {
	spans := a.scanSettingsSpans(args)
	if len(spans) == 0 {
		return nil, args
	}
	pos := 0
	for _, sp := range spans {
		rest = append(rest, args[pos:sp.start]...)
		settingsArgs = append(settingsArgs, args[sp.start:sp.end]...)
		pos = sp.end
	}
	rest = append(rest, args[pos:]...)
	return settingsArgs, rest
}

// mergeSettingsDocs merges src on top of dst in precedence order, recursively
// merging nested JSON objects and preserving hooks matchers from both layers.
func mergeSettingsDocs(dst, src map[string]any) {
	for k, v := range src {
		if k == "hooks" {
			if srcHooks, ok := v.(map[string]any); ok {
				dstHooks, _ := dst["hooks"].(map[string]any)
				if dstHooks == nil {
					dstHooks = map[string]any{}
				}
				for event, rawList := range srcHooks {
					if srcList, ok := rawList.([]any); ok {
						if dstList, ok := dstHooks[event].([]any); ok {
							dstHooks[event] = append(slices.Clone(dstList), srcList...)
							continue
						}
					}
					dstHooks[event] = rawList
				}
				dst["hooks"] = dstHooks
				continue
			}
		}
		if srcMap, ok := v.(map[string]any); ok {
			if dstMap, ok := dst[k].(map[string]any); ok {
				mergeSettingsDocs(dstMap, srcMap)
				continue
			}
		}
		dst[k] = v
	}
}

// mergeSettings merges all existing --settings JSON documents in l.Command in
// precedence order and applies mutate, or appends a new --settings flag when
// none is present. It returns false without modifying l.Command if any
// existing --settings value cannot be read or parsed as a JSON object.
func (a *Agent) mergeSettings(l *agent.Launch, mutate func(doc map[string]any)) bool {
	if l == nil || len(l.Command) == 0 {
		return false
	}
	args := l.Command[1:]
	spans := a.scanSettingsSpans(args)
	if len(spans) == 0 {
		doc := map[string]any{}
		mutate(doc)
		settings, err := json.Marshal(doc)
		if err != nil {
			return false
		}
		l.Command = append(l.Command, settingsFlag, string(settings))
		return true
	}

	mergedDoc := map[string]any{}
	for _, sp := range spans {
		doc, ok := loadSettingsJSON(sp.raw, l.Env, l.Dir)
		if !ok {
			return false
		}
		mergeSettingsDocs(mergedDoc, doc)
	}
	mutate(mergedDoc)
	merged, err := json.Marshal(mergedDoc)
	if err != nil {
		return false
	}
	out := make([]string, 0, len(l.Command))
	out = append(out, l.Command[0])
	pos := 0
	for idx, sp := range spans {
		out = append(out, args[pos:sp.start]...)
		if idx == 0 {
			if sp.inlineEq {
				out = append(out, settingsFlag+"="+string(merged))
			} else {
				out = append(out, settingsFlag, string(merged))
			}
		}
		pos = sp.end
	}
	out = append(out, args[pos:]...)
	l.Command = out
	return true
}

// claudeCommandHelperSettingsKeys are Claude Code --settings keys that execute
// host commands to supply credentials or headers. Under zero-tool mode they
// must fail closed with an actionable error instead of running commands or
// silently breaking authentication.
var claudeCommandHelperSettingsKeys = []string{
	"apiKeyHelper",
	"awsCredentialExport",
	"awsAuthRefresh",
	"otelHeadersHelper",
}

// claudeNoToolsAllowedSettingsKeys is the strict allowlist of pure inference /
// non-executing --settings keys preserved under zero-tool one-shot mode.
var claudeNoToolsAllowedSettingsKeys = []string{
	"model",
	"alwaysThinkingEnabled",
	"effortLevel",
	"language",
	"fastMode",
	"outputStyle",
}

// claudeSettingsOperand captures a single --settings flag operand parsed during
// the single-pass NoTools argv scan so value operands of other flags (such as
// "--system-prompt --" or "--system-prompt --settings") are never re-parsed.
type claudeSettingsOperand struct {
	argIdx int
	raw    string
}

// sanitizeNoToolsSettingsOperands validates and merges every --settings
// operand collected during the single-pass NoTools argv parse into a single
// sanitized JSON object containing only allowlisted pure inference keys plus
// disableAllHooks=true. It fails closed on unreadable/invalid JSON (without
// echoing raw inline content or paths) or command-bearing credential helpers.
func sanitizeNoToolsSettingsOperands(operands []claudeSettingsOperand, env map[string]string, workDir string) (string, error) {
	sanitized := map[string]any{
		"disableAllHooks": true,
	}
	for _, op := range operands {
		doc, reason := loadSettingsJSONClassified(op.raw, env, workDir)
		if reason != "" {
			return "", fmt.Errorf("claude: --settings at arg %d failed validation (%s)", op.argIdx, reason)
		}
		for _, helperKey := range claudeCommandHelperSettingsKeys {
			if v, ok := doc[helperKey]; ok && v != nil && v != "" {
				return "", fmt.Errorf("claude: --settings at arg %d configures command-bearing credential helper %q, which cannot run in zero-tool mode", op.argIdx, helperKey)
			}
		}
		for _, allowedKey := range claudeNoToolsAllowedSettingsKeys {
			if v, ok := doc[allowedKey]; ok {
				sanitized[allowedKey] = v
			}
		}
		// Preserve explicit autoMemoryEnabled=false without admitting arbitrary
		// plugin config or forcing autoMemoryEnabled=true.
		if v, ok := doc["autoMemoryEnabled"].(bool); ok {
			if !v {
				sanitized["autoMemoryEnabled"] = false
			} else {
				delete(sanitized, "autoMemoryEnabled")
			}
		}
	}
	merged, err := json.Marshal(sanitized)
	if err != nil {
		return "", fmt.Errorf("claude: marshal sanitized --settings: %w", err)
	}
	return string(merged), nil
}

func loadSettingsJSON(raw string, env map[string]string, workDir string) (map[string]any, bool) {
	doc, reason := loadSettingsJSONClassified(raw, env, workDir)
	return doc, reason == ""
}

// loadSettingsJSONClassified parses a --settings value (inline JSON object or
// file path) and returns a redacted error category on failure, never echoing
// raw inline content or paths. Relative paths are resolved against workDir and
// rejected when workDir is unknown so the daemon's own CWD is never read.
func loadSettingsJSONClassified(raw string, env map[string]string, workDir string) (map[string]any, string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, "empty value"
	}
	var body []byte
	isInline := strings.HasPrefix(trimmed, "{")
	if isInline {
		body = []byte(trimmed)
	} else {
		p := trimmed
		if strings.HasPrefix(p, "~/") {
			home := env["HOME"]
			if home == "" {
				home, _ = os.UserHomeDir()
			}
			if home != "" {
				p = filepath.Join(home, p[2:])
			}
		}
		if !filepath.IsAbs(p) {
			if strings.TrimSpace(workDir) == "" {
				return nil, "relative file path without working directory"
			}
			p = filepath.Join(workDir, p)
		}
		var err error
		body, err = readSettings(p)
		if err != nil {
			return nil, "unreadable file"
		}
	}
	var doc map[string]any
	if err := json.Unmarshal(bytes.TrimPrefix(body, []byte("\xef\xbb\xbf")), &doc); err != nil || doc == nil {
		if isInline {
			return nil, "invalid inline JSON object"
		}
		return nil, "invalid JSON object"
	}
	return doc, ""
}

// maxSettings is how much of a settings file is read: a project's may be anything.
const maxSettings = 4 << 20

func readSettings(path string) ([]byte, error) {
	if fi, err := os.Stat(path); err != nil {
		return nil, err
	} else if !fi.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	body, err := io.ReadAll(io.LimitReader(f, maxSettings+1))
	if err == nil && len(body) > maxSettings {
		err = errors.New("too large")
	}
	return body, err
}

// hookInput extends agent.HookInput with the fields of Claude's own events.
type hookInput struct {
	agent.HookInput
	Source               string          `json:"source"`       // SessionStart: startup, resume, clear, compact
	Trigger              string          `json:"trigger"`      // PostCompact: manual, auto
	IsInterrupt          bool            `json:"is_interrupt"` // PostToolUseFailure
	Error                string          `json:"error"`
	ErrorType            string          `json:"error_type"`
	ErrorMessage         string          `json:"error_message"`
	ErrorDetails         json.RawMessage `json:"error_details"`
	LastAssistantMessage string          `json:"last_assistant_message"`
}

// Event also reads a Notification, by which Claude says it asks the user
// something, StopFailure, which may report a provider authentication error,
// Interrupt, and how a tool that failed and a compaction ended.
func (*Agent) Event(input []byte) (agent.Event, bool) {
	var in hookInput
	if json.Unmarshal(input, &in) != nil || in.Event == "" {
		return agent.Event{}, false
	}
	// A subagent's own session is not the terminal's; only its lifecycle,
	// as the parent reports it, is followed.
	if in.AgentID != "" {
		switch in.Event {
		case "SubagentStart":
			return agent.Event{Kind: agent.ChildStarted, SessionID: in.SessionID, AgentID: in.AgentID}, true
		case "SubagentStop":
			return agent.Event{Kind: agent.ChildStopped, SessionID: in.SessionID, AgentID: in.AgentID}, true
		}
		return agent.Event{}, false
	}
	switch in.Event {
	case "SessionStart":
		// Compacting restarts the session's context, not its conversation,
		// and within a turn as often as not: PostCompact, right after, says
		// which.
		if in.Source == "compact" {
			return agent.Event{}, false
		}
	case "PostCompact":
		kind := agent.Idle
		if in.Trigger == "auto" {
			kind = agent.ToolDone // the turn it made room for goes on
		}
		return agent.Event{Kind: kind, SessionID: in.SessionID}, true
	case "PostToolUseFailure":
		// One stopped with its turn says nothing the turn's end does not.
		if in.IsInterrupt {
			return agent.Event{}, false
		}
		return agent.Event{Kind: agent.ToolDone, SessionID: in.SessionID, Tool: in.Tool}, true
	case "Interrupt":
		return agent.Event{Kind: agent.Interrupted, SessionID: in.SessionID}, true
	}
	if in.Event == "Notification" {
		if in.NotificationType == "idle_prompt" {
			return agent.Event{Kind: agent.Idle, SessionID: in.SessionID}, true
		}
		// A permission it asks through mako is already an approval.
		if in.NotificationType != "permission_prompt" && in.NotificationType != "elicitation_dialog" {
			return agent.Event{}, false
		}
		return agent.Event{Kind: agent.Waiting, SessionID: in.SessionID}, true
	}
	if in.Event == "StopFailure" {
		return agent.Event{
			Kind:       agent.Idle,
			SessionID:  in.SessionID,
			Transcript: in.TranscriptPath,
			AuthError:  classifyStopFailure(in.Error, in.ErrorType, in.ErrorMessage, in.ErrorDetails, in.LastAssistantMessage),
		}, true
	}
	return in.Base()
}

// Status reads what the status line's input says of the session's active
// model, effort, permission mode, fast mode, context window, cost, and limits.
func (*Agent) Status(input []byte) *protocol.Usage {
	type limit struct {
		Used   float64 `json:"used_percentage"`
		Resets int64   `json:"resets_at"`
	}
	var state struct {
		Model          json.RawMessage `json:"model"`
		Effort         json.RawMessage `json:"effort"`
		EffortLevel    string          `json:"effort_level"`
		EffortCamel    string          `json:"effortLevel"`
		PermissionMode string          `json:"permission_mode"`
		FastMode       *bool           `json:"fast_mode"`
		Context        struct {
			Size int64 `json:"context_window_size"`
		} `json:"context_window"`
		Cost *struct {
			TotalUSD float64 `json:"total_cost_usd"`
		} `json:"cost"`
		Limits struct {
			FiveHour *limit `json:"five_hour"`
			SevenDay *limit `json:"seven_day"`
		} `json:"rate_limits"`
	}
	if json.Unmarshal(input, &state) != nil {
		return &protocol.Usage{}
	}
	u := &protocol.Usage{
		Window:         state.Context.Size,
		PermissionMode: strings.TrimSpace(state.PermissionMode),
	}
	if len(state.Model) > 0 {
		var modelStr string
		if json.Unmarshal(state.Model, &modelStr) == nil {
			u.Model = strings.TrimSpace(modelStr)
		} else {
			var modelObj struct {
				ID          string `json:"id"`
				DisplayName string `json:"display_name"`
				Effort      string `json:"effort"`
			}
			if json.Unmarshal(state.Model, &modelObj) == nil {
				u.Model = strings.TrimSpace(modelObj.ID)
				if u.Model == "" {
					u.Model = strings.TrimSpace(modelObj.DisplayName)
				}
				if e := strings.TrimSpace(modelObj.Effort); e != "" {
					u.Effort = e
				}
			}
		}
	}
	if effort := strings.TrimSpace(state.EffortLevel); effort != "" {
		u.Effort = effort
	} else if effort := strings.TrimSpace(state.EffortCamel); effort != "" {
		u.Effort = effort
	} else if len(state.Effort) > 0 {
		var effStr string
		if json.Unmarshal(state.Effort, &effStr) == nil && strings.TrimSpace(effStr) != "" {
			u.Effort = strings.TrimSpace(effStr)
		} else {
			var effObj struct {
				Level string `json:"level"`
			}
			if json.Unmarshal(state.Effort, &effObj) == nil && strings.TrimSpace(effObj.Level) != "" {
				u.Effort = strings.TrimSpace(effObj.Level)
			}
		}
	}
	if state.Cost != nil && state.Cost.TotalUSD > 0 {
		u.CostUsd = state.Cost.TotalUSD
	}
	if state.FastMode != nil {
		u.FastMode = new(*state.FastMode)
	}
	for minutes, l := range map[int64]*limit{protocol.FiveHours: state.Limits.FiveHour, protocol.Week: state.Limits.SevenDay} {
		if l != nil {
			u.SetLimit(&protocol.RateLimit{Minutes: minutes, Used: l.Used, Resets: l.Resets})
		}
	}
	return u
}

// StatusHookEvent reports no lifecycle hook events from Claude's status line.
func (*Agent) StatusHookEvent([]byte) (agent.Event, bool) { return agent.Event{}, false }

// IsSubAgentStatus reports false: Claude's status line does not carry
// subagent discriminator metadata.
func (*Agent) IsSubAgentStatus([]byte) bool { return false }

// UserStatusLine is the status line command Claude's own settings name,
// "" for none: the project's local settings, then its shared ones, then
// the user's, as Claude ranks them.
func (*Agent) UserStatusLine(input []byte) string {
	var state struct {
		Cwd       string `json:"cwd"`
		Workspace struct {
			ProjectDir string `json:"project_dir"`
		} `json:"workspace"`
	}
	_ = json.Unmarshal(input, &state)
	project := state.Workspace.ProjectDir
	if project == "" {
		project = state.Cwd
	}
	config := place.Root(map[string]string{place.RootEnv: os.Getenv(place.RootEnv), "HOME": os.Getenv("HOME")})
	var files []string
	if project != "" {
		files = append(files, filepath.Join(project, ".claude", "settings.local.json"), filepath.Join(project, ".claude", "settings.json"))
	}
	files = append(files, filepath.Join(config, "settings.json"))
	for _, path := range files {
		body, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		var settings struct {
			StatusLine *struct {
				Type    string `json:"type"`
				Command string `json:"command"`
			} `json:"statusLine"`
		}
		if json.Unmarshal(body, &settings) != nil || settings.StatusLine == nil {
			continue
		}
		if settings.StatusLine.Type != "command" {
			return ""
		}
		return settings.StatusLine.Command
	}
	return ""
}
