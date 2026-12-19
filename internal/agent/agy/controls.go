package agy

import (
	"encoding/json"
	"os"
	"slices"
	"strings"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/detect"
	"github.com/ironpark/mako/internal/sys/homefs"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// shiftTab cycles agy's execution mode at its prompt (auto, accept-edits, plan).
const shiftTab = "\x1b[Z"

// Modes lists agy's permission/execution modes using Mako's canonical mode names.
func (*Agent) Modes() []string { return []string{"auto", "acceptEdits", "plan"} }

// ModeKey is shift+tab, which cycles execution modes in agy's TUI.
func (*Agent) ModeKey() []byte { return []byte(shiftTab) }

// parsePromptFooter parses agy's idle prompt footer line
// ("? for shortcuts    auto · Gemini 4 Hydrogen · medium" or
// "? for shortcuts    Gemini 4 Neon · high") into canonical mode, model, and effort.
func parsePromptFooter(screen string) (mode, model, effort string, ok bool) {
	trimmed := strings.TrimRight(screen, " \t\r\n")
	if trimmed == "" {
		return "", "", "", false
	}
	detected := screenRules.Detect(detect.Input{Screen: trimmed})
	if detected.ID != "prompt_footer" {
		return "", "", "", false
	}
	lines := strings.Split(trimmed, "\n")
	floor := max(0, len(lines)-6)
	var footer string
	for i := len(lines) - 1; i >= floor; i-- {
		if promptFooterRe.MatchString(lines[i]) {
			footer = lines[i]
			break
		}
	}
	if footer == "" {
		return "", "", "", false
	}
	rest := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(footer), "? for shortcuts"))
	if rest == "" {
		return "", "", "", false
	}
	parts := strings.Split(rest, "·")
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	idx := 0
	switch strings.ToLower(parts[0]) {
	case "auto":
		mode = "auto"
		idx = 1
	case "accept-edits":
		mode = "acceptEdits"
		idx = 1
	case "plan":
		mode = "plan"
		idx = 1
	case "bypass", "bypass-permissions", "yolo":
		mode = "bypassPermissions"
		idx = 1
	case "default", "ask", "manual":
		mode = "default"
		idx = 1
	default:
		// In default/manual mode agy prints the model right after "? for shortcuts"
		// with no mode prefix (e.g. "? for shortcuts   Gemini 4 Neon · high").
		mode = "default"
	}
	if idx < len(parts) && parts[idx] != "" {
		model = parts[idx]
		idx++
	}
	if idx < len(parts) {
		tier := strings.ToLower(parts[idx])
		if slices.Contains(agyEfforts, tier) {
			effort = tier
		}
	}
	if model != "" && effort == "" {
		if _, tier, ok := splitDisplayEffortParen(model); ok {
			effort = tier
		}
	}
	return mode, model, effort, true
}

func splitDisplayEffortParen(s string) (base, tier string, ok bool) {
	trimmed := strings.TrimSpace(s)
	if !strings.HasSuffix(trimmed, ")") {
		return "", "", false
	}
	open := strings.LastIndexByte(trimmed, '(')
	if open <= 0 {
		return "", "", false
	}
	inside := strings.ToLower(strings.TrimSpace(trimmed[open+1 : len(trimmed)-1]))
	if !slices.Contains(agyEfforts, inside) {
		return "", "", false
	}
	return strings.TrimSpace(trimmed[:open]), inside, true
}

// ScreenMode reads the active execution mode from agy's prompt footer
// ("? for shortcuts    auto · Gemini 4 Hydrogen · medium"), tolerating a
// stacked custom statusLine beneath it and recognizing default mode when agy
// omits the mode prefix ("? for shortcuts    Gemini 4 Neon · high").
func (*Agent) ScreenMode(screen string) string {
	mode, _, _, ok := parsePromptFooter(screen)
	if !ok {
		return ""
	}
	return mode
}

// ScreenUsage reads the active execution mode, model, and effort from agy's
// idle prompt footer so changes made in the terminal reflect immediately.
func (*Agent) ScreenUsage(screen string) *protocol.Usage {
	mode, model, effort, ok := parsePromptFooter(screen)
	if !ok {
		return nil
	}
	return &protocol.Usage{
		PermissionMode: mode,
		Model:          model,
		Effort:         effort,
	}
}

// DefaultModelEffort resolves agy's effective default model and reasoning
// effort from launch flags (--model, --effort, --settings) and agy's
// settings.json under the launch's HOME.
func (*Agent) DefaultModelEffort(l agent.Launch) (model, effort string) {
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
			case (arg == "--settings" && i+1 < len(args)) || strings.HasPrefix(arg, "--settings="):
				var raw string
				if arg == "--settings" {
					i++
					raw = args[i]
				} else {
					raw = strings.TrimPrefix(arg, "--settings=")
				}
				if m, e := parseAgySettingsModelEffort(raw); m != "" || e != "" {
					if model == "" {
						model = m
					}
					if effort == "" {
						effort = e
					}
				}
			}
		}
	}
	if model == "" || effort == "" {
		if path, err := settingsFile(l.Env); err == nil {
			if body, err := homefs.ReadFile(path); err == nil {
				m, e := decodeAgySettingsModelEffort(body)
				if model == "" {
					model = m
				}
				if effort == "" {
					effort = e
				}
			}
		}
	}
	if model != "" && effort == "" {
		if base, tier, ok := SplitModelEffort(model); ok {
			model, effort = base, tier
		} else if _, tier, ok := splitDisplayEffortParen(model); ok {
			effort = tier
		}
	}
	return model, effort
}

func parseAgySettingsModelEffort(raw string) (model, effort string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", ""
	}
	if strings.HasPrefix(raw, "{") {
		return decodeAgySettingsModelEffort([]byte(raw))
	}
	body, err := os.ReadFile(raw)
	if err != nil {
		return "", ""
	}
	return decodeAgySettingsModelEffort(body)
}

func decodeAgySettingsModelEffort(body []byte) (model, effort string) {
	var doc struct {
		Model       string `json:"model"`
		Effort      string `json:"effort"`
		EffortLevel string `json:"effortLevel"`
	}
	if json.Unmarshal(body, &doc) != nil {
		return "", ""
	}
	model = strings.TrimSpace(doc.Model)
	effort = strings.TrimSpace(doc.Effort)
	if effort == "" {
		effort = strings.TrimSpace(doc.EffortLevel)
	}
	return model, effort
}

// Models returns nil because agy's model list is discovered dynamically via Catalog.
func (*Agent) Models() []string { return nil }

// Efforts lists the reasoning effort levels accepted by agy's /effort command.
func (*Agent) Efforts() []string { return slices.Clone(agyEfforts) }

// ModelCommand switches agy's active model at the prompt.
func (*Agent) ModelCommand(model string) string { return "/model " + model }

// EffortCommand switches agy's active reasoning effort at the prompt.
func (*Agent) EffortCommand(effort string) string { return "/effort " + effort }

// ConfirmKeys: agy switches models and efforts without a confirmation modal.
func (*Agent) ConfirmKeys(string) []byte { return nil }
