package claude

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/protocol"
	"google.golang.org/protobuf/proto"
)

// hookEvents are the events mako hooks. Notification says when Claude asks
// the user something.
var hookEvents = []agent.HookEvent{
	{Name: "SessionStart", Timeout: agent.HookTimeout}, {Name: "UserPromptSubmit", Timeout: agent.HookTimeout},
	{Name: "PostToolUse", Timeout: agent.HookTimeout}, {Name: "PermissionRequest", Timeout: agent.ApprovalTimeout},
	{Name: "Notification", Timeout: agent.HookTimeout}, {Name: "PreCompact", Timeout: agent.HookTimeout}, {Name: "Stop", Timeout: agent.HookTimeout},
	{Name: "SessionEnd", Timeout: agent.HookTimeout},
	{Name: "SubagentStart", Timeout: agent.HookTimeout}, {Name: "SubagentStop", Timeout: agent.HookTimeout},
	{Name: "StopFailure", Timeout: agent.HookTimeout},
}

// settingsFlag takes settings for one launch, hooks and a status line among
// them, alongside the user's own.
const settingsFlag = "--settings"

// WithCommitSignature configures Claude Code's git commit attribution
// signature. When enabled is false, it sets attribution.commit to "" in
// --settings so Claude Code omits its Co-Authored-By trailer. When enabled is
// true, Claude Code's own default or user settings apply.
func (*Agent) WithCommitSignature(l *agent.Launch, enabled bool) {
	if enabled {
		return
	}
	mergeSettings(l, func(doc map[string]any) {
		if b, ok := doc["attribution"].(bool); ok && !b {
			return
		}
		attr, _ := doc["attribution"].(map[string]any)
		if attr == nil {
			attr = map[string]any{}
		}
		attr["commit"] = ""
		doc["attribution"] = attr
	})
}

// WithFast configures Claude Code's fast mode via --settings.
func (*Agent) WithFast(l *agent.Launch, enabled bool) {
	mergeSettings(l, func(doc map[string]any) {
		doc["fastMode"] = enabled
	})
}

// InitialFastMode reads Claude Code's initial fastMode state from the launch's
// --settings flag, falling back to the user's settings.json.
func (*Agent) InitialFastMode(l agent.Launch) (bool, bool) {
	for i := len(l.Command) - 1; i >= 1; i-- {
		arg := l.Command[i]
		var raw string
		switch {
		case strings.HasPrefix(arg, settingsFlag+"="):
			raw = strings.TrimPrefix(arg, settingsFlag+"=")
		case i > 1 && l.Command[i-1] == settingsFlag:
			raw = arg
		default:
			continue
		}
		if doc, ok := loadSettingsJSON(raw, l.Env); ok {
			if v, ok := doc["fastMode"].(bool); ok {
				return v, true
			}
		}
	}
	configDir := strings.TrimSpace(l.Env["CLAUDE_CONFIG_DIR"])
	if configDir == "" {
		home := l.Env["HOME"]
		if home == "" {
			home, _ = os.UserHomeDir()
		}
		if home != "" {
			configDir = filepath.Join(home, ".claude")
		}
	}
	if configDir != "" {
		if doc, ok := loadSettingsJSON(filepath.Join(configDir, "settings.json"), l.Env); ok {
			if v, ok := doc["fastMode"].(bool); ok {
				return v, true
			}
		}
	}
	return false, false
}

// WithHooks gives the hooks, and the status line, as a --settings document.
// If the command already passes --settings pointing to readable JSON or an
// inline JSON object, mako merges its hooks (preserving existing matchers) and
// sets statusLine unless already configured; an unreadable --settings is left
// untouched and WithHooks returns false.
func (*Agent) WithHooks(l *agent.Launch, hook, status, _ string) bool {
	type handler struct {
		Type    string `json:"type"`
		Command string `json:"command"`
		Timeout int    `json:"timeout,omitempty"`
	}
	type matcher struct {
		Hooks []handler `json:"hooks"`
	}
	makoHooks := map[string][]matcher{}
	for _, e := range hookEvents {
		h := handler{Type: "command", Command: hook}
		if e.Timeout != agent.HookTimeout {
			h.Timeout = e.Timeout
		}
		makoHooks[e.Name] = []matcher{{Hooks: []handler{h}}}
	}

	return mergeSettings(l, func(doc map[string]any) {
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

// mergeSettings updates an existing --settings JSON document in l.Command in
// place, or appends a new --settings flag when none is present. It returns
// false without modifying l.Command if an existing --settings value cannot be
// read or parsed as a JSON object.
func mergeSettings(l *agent.Launch, mutate func(doc map[string]any)) bool {
	for i := 1; i < len(l.Command); i++ {
		arg := l.Command[i]
		var raw string
		inlineEq := false
		switch {
		case arg == settingsFlag && i+1 < len(l.Command):
			raw = l.Command[i+1]
		case strings.HasPrefix(arg, settingsFlag+"="):
			raw = strings.TrimPrefix(arg, settingsFlag+"=")
			inlineEq = true
		default:
			continue
		}
		doc, ok := loadSettingsJSON(raw, l.Env)
		if !ok {
			return false
		}
		mutate(doc)
		merged, err := json.Marshal(doc)
		if err != nil {
			return false
		}
		if inlineEq {
			l.Command[i] = settingsFlag + "=" + string(merged)
		} else {
			l.Command[i+1] = string(merged)
		}
		return true
	}

	doc := map[string]any{}
	mutate(doc)
	settings, err := json.Marshal(doc)
	if err != nil {
		return false
	}
	l.Command = append(l.Command, settingsFlag, string(settings))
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

// sanitizeNoToolsSettings validates and rewrites every --settings JSON document
// in l.Command using a strict allowlist of non-executing inference keys plus
// disableAllHooks=true, or appends --settings {"disableAllHooks":true} when
// none is present. It fails closed on missing values, unreadable/invalid JSON
// (without echoing raw inline content that may contain secrets), or
// command-bearing credential helper keys.
func sanitizeNoToolsSettings(l *agent.Launch) error {
	found := false
	for i := 1; i < len(l.Command); i++ {
		arg := l.Command[i]
		if arg == "--" {
			break
		}
		var raw string
		inlineEq := false
		switch {
		case arg == settingsFlag:
			if i+1 >= len(l.Command) {
				return fmt.Errorf("claude: --settings at arg %d is missing a value", i)
			}
			raw = l.Command[i+1]
		case strings.HasPrefix(arg, settingsFlag+"="):
			raw = strings.TrimPrefix(arg, settingsFlag+"=")
			inlineEq = true
		default:
			continue
		}
		doc, reason := loadSettingsJSONClassified(raw, l.Env)
		if reason != "" {
			return fmt.Errorf("claude: --settings at arg %d failed validation (%s)", i, reason)
		}
		for _, helperKey := range claudeCommandHelperSettingsKeys {
			if v, ok := doc[helperKey]; ok && v != nil && v != "" {
				return fmt.Errorf("claude: --settings at arg %d configures command-bearing credential helper %q, which cannot run in zero-tool mode", i, helperKey)
			}
		}
		sanitized := map[string]any{
			"disableAllHooks": true,
		}
		for _, allowedKey := range claudeNoToolsAllowedSettingsKeys {
			if v, ok := doc[allowedKey]; ok {
				sanitized[allowedKey] = v
			}
		}
		merged, err := json.Marshal(sanitized)
		if err != nil {
			return fmt.Errorf("claude: --settings at arg %d could not be serialized", i)
		}
		if inlineEq {
			l.Command[i] = settingsFlag + "=" + string(merged)
		} else {
			l.Command[i+1] = string(merged)
			i++
		}
		found = true
	}
	if found {
		return nil
	}
	settings, err := json.Marshal(map[string]any{"disableAllHooks": true})
	if err != nil {
		return fmt.Errorf("claude: marshal default --settings: %w", err)
	}
	l.Command = append(l.Command, settingsFlag, string(settings))
	return nil
}

func loadSettingsJSON(raw string, env map[string]string) (map[string]any, bool) {
	doc, reason := loadSettingsJSONClassified(raw, env)
	return doc, reason == ""
}

// loadSettingsJSONClassified parses a --settings value (inline JSON object or
// file path) and returns a redacted error category on failure, never echoing
// raw inline content or paths.
func loadSettingsJSONClassified(raw string, env map[string]string) (map[string]any, string) {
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
		var err error
		body, err = os.ReadFile(p)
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

// hookInput extends agent.HookInput with Claude-specific StopFailure fields.
type hookInput struct {
	agent.HookInput
	Error                string          `json:"error"`
	ErrorType            string          `json:"error_type"`
	ErrorMessage         string          `json:"error_message"`
	ErrorDetails         json.RawMessage `json:"error_details"`
	LastAssistantMessage string          `json:"last_assistant_message"`
}

// Event also reads a Notification, by which Claude says it asks the user
// something, and StopFailure, which may report a provider authentication error.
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

// Status reads what the status line's input says of the session's tokens:
// the model's context window, and the account's limits.
func (*Agent) Status(input []byte) *protocol.Usage {
	type limit struct {
		Used   float64 `json:"used_percentage"`
		Resets int64   `json:"resets_at"`
	}
	var state struct {
		FastMode *bool `json:"fast_mode"`
		Context  struct {
			Size int64 `json:"context_window_size"`
		} `json:"context_window"`
		Limits struct {
			FiveHour *limit `json:"five_hour"`
			SevenDay *limit `json:"seven_day"`
		} `json:"rate_limits"`
	}
	if json.Unmarshal(input, &state) != nil {
		return &protocol.Usage{}
	}
	u := &protocol.Usage{Window: state.Context.Size}
	if state.FastMode != nil {
		u.FastMode = proto.Bool(*state.FastMode)
	}
	for minutes, l := range map[int64]*limit{protocol.FiveHours: state.Limits.FiveHour, protocol.Week: state.Limits.SevenDay} {
		if l != nil {
			u.SetLimit(&protocol.RateLimit{Minutes: minutes, Used: l.Used, Resets: l.Resets})
		}
	}
	return u
}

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
