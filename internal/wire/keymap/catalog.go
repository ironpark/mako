package keymap

import (
	"fmt"
	"slices"
	"strings"
	"unicode"
)

// ActionSpec describes a bindable GUI action.
type ActionSpec struct {
	ID            string
	Default       string
	Label         string
	WindowPrimary bool
	Aliases       []string
}

// SecondarySpec describes an automatic secondary shortcut chord bound alongside
// an uncustomized primary shortcut unless claimed elsewhere.
type SecondarySpec struct {
	Key        string
	ForID      string
	Chord      string
	DefaultRef string
}

var actionCatalog = []ActionSpec{
	// Primary customizable window shortcuts (matching internal/app/gui/shortcuts.go).
	{ID: "new_session", Default: "cmd+t", Label: "New session", WindowPrimary: true, Aliases: []string{"new_tab"}},
	{ID: "close_tab", Default: "cmd+w", Label: "Close tab and session", WindowPrimary: true},
	{ID: "reopen_session", Default: "cmd+z", Label: "Undo closing or removing", WindowPrimary: true},
	{ID: "rename_session", Default: "cmd+r", Label: "Rename session", WindowPrimary: true},
	{ID: "save_file", Default: "cmd+s", Label: "Save file", WindowPrimary: true},
	{ID: "command_palette", Default: "cmd+k", Label: "Command palette", WindowPrimary: true},
	{ID: "toggle_preview", Default: "cmd+shift+v", Label: "Toggle Markdown preview", WindowPrimary: true},
	{ID: "toggle_chat", Default: "cmd+shift+j", Label: "Toggle chat and terminal", WindowPrimary: true},
	{ID: "next_waiting", Default: "cmd+shift+a", Label: "Next waiting session", WindowPrimary: true},
	{ID: "allow_approval", Default: "cmd+enter", Label: "Allow the approval asked for", WindowPrimary: true},
	{ID: "deny_approval", Default: "cmd+.", Label: "Deny the approval asked for", WindowPrimary: true},
	{ID: "toggle_sidebar", Default: "cmd+b", Label: "Toggle sidebar", WindowPrimary: true},
	{ID: "toggle_details", Default: "cmd+shift+d", Label: "Toggle details panel", WindowPrimary: true},
	{ID: "toggle_pane_zoom", Default: "cmd+shift+m", Label: "Toggle pane zoom", WindowPrimary: true},
	{ID: "open_settings", Default: "cmd+,", Label: "Open settings", WindowPrimary: true},
	{ID: "quick_open", Default: "cmd+p", Label: "Go to file", WindowPrimary: true},
	{ID: "search_project", Default: "cmd+shift+f", Label: "Search the project", WindowPrimary: true},
	{ID: "search_chats", Default: "cmd+shift+k", Label: "Search chats", WindowPrimary: true},
	{ID: "archive_chat", Default: "cmd+shift+e", Label: "Archive chat", WindowPrimary: true},
	{ID: "find_in_session", Default: "cmd+f", Label: "Find in the session", WindowPrimary: true},
	{ID: "find_next", Default: "cmd+g", Label: "Next search match", WindowPrimary: true},
	{ID: "find_prev", Default: "cmd+shift+g", Label: "Previous search match", WindowPrimary: true},
	{ID: "next_diff", Default: "alt+cmd+down", Label: "Next changed file", WindowPrimary: true},
	{ID: "prev_diff", Default: "alt+cmd+up", Label: "Previous changed file", WindowPrimary: true},
	{ID: "open_inbox", Default: "cmd+shift+i", Label: "Open Needs You inbox", WindowPrimary: true},
	{ID: "side_question", Default: "cmd+/", Label: "Ask a side question", WindowPrimary: true},
	{ID: "zoom_in", Default: "cmd+=", Label: "Zoom in", WindowPrimary: true},
	{ID: "zoom_out", Default: "cmd+-", Label: "Zoom out", WindowPrimary: true},
	{ID: "zoom_reset", Default: "cmd+0", Label: "Reset zoom", WindowPrimary: true},
	{ID: "go_to_agent_1", Default: "cmd+1", Label: "Go to agent 1", WindowPrimary: true},
	{ID: "go_to_agent_2", Default: "cmd+2", Label: "Go to agent 2", WindowPrimary: true},
	{ID: "go_to_agent_3", Default: "cmd+3", Label: "Go to agent 3", WindowPrimary: true},
	{ID: "go_to_agent_4", Default: "cmd+4", Label: "Go to agent 4", WindowPrimary: true},
	{ID: "go_to_agent_5", Default: "cmd+5", Label: "Go to agent 5", WindowPrimary: true},
	{ID: "go_to_agent_6", Default: "cmd+6", Label: "Go to agent 6", WindowPrimary: true},
	{ID: "go_to_agent_7", Default: "cmd+7", Label: "Go to agent 7", WindowPrimary: true},
	{ID: "go_to_agent_8", Default: "cmd+8", Label: "Go to agent 8", WindowPrimary: true},
	{ID: "go_to_agent_9", Default: "cmd+9", Label: "Go to agent 9", WindowPrimary: true},

	// Additional pane, tab, and workspace actions for sequence & modal workflows.
	{ID: "resize_pane_left", Label: "Resize pane left"},
	{ID: "resize_pane_right", Label: "Resize pane right"},
	{ID: "resize_pane_up", Label: "Resize pane up"},
	{ID: "resize_pane_down", Label: "Resize pane down"},
	{ID: "reset_pane_sizes", Label: "Equalize pane sizes", Aliases: []string{"equalize_panes"}},
	{ID: "focus_pane_left", Label: "Focus pane left"},
	{ID: "focus_pane_right", Label: "Focus pane right"},
	{ID: "focus_pane_up", Label: "Focus pane up"},
	{ID: "focus_pane_down", Label: "Focus pane down"},
	{ID: "focus_next_pane", Label: "Focus next pane"},
	{ID: "focus_prev_pane", Label: "Focus previous pane"},
	{ID: "split_pane_right", Label: "Split pane right", Aliases: []string{"split_right", "split_horizontal"}},
	{ID: "split_pane_down", Label: "Split pane down", Aliases: []string{"split_down", "split_vertical"}},
	{ID: "next_tab", Label: "Next tab"},
	{ID: "prev_tab", Label: "Previous tab"},
	{ID: "detach_tab", Label: "Detach tab"},
}

var secondaryCatalog = []SecondarySpec{
	{Key: "command_palette_alt", ForID: "command_palette", Chord: "cmd+shift+p", DefaultRef: "cmd+k"},
	{Key: "zoom_in_shift", ForID: "zoom_in", Chord: "cmd+shift+=", DefaultRef: "cmd+="},
	{Key: "zoom_in_numpad", ForID: "zoom_in", Chord: "cmd+numpadadd", DefaultRef: "cmd+="},
	{Key: "zoom_out_numpad", ForID: "zoom_out", Chord: "cmd+numpadsubtract", DefaultRef: "cmd+-"},
	{Key: "zoom_reset_numpad", ForID: "zoom_reset", Chord: "cmd+numpad0", DefaultRef: "cmd+0"},
}

var actionByIDOrAlias = func() map[string]ActionSpec {
	m := make(map[string]ActionSpec, len(actionCatalog)*2)
	for _, spec := range actionCatalog {
		m[spec.ID] = spec
		for _, alias := range spec.Aliases {
			m[alias] = spec
		}
	}
	return m
}()

// Actions returns a copy of all built-in bindable GUI actions.
func Actions() []ActionSpec {
	return slices.Clone(actionCatalog)
}

// PrimaryActions returns the customizable window shortcuts that have built-in
// default chords.
func PrimaryActions() []ActionSpec {
	var out []ActionSpec
	for _, s := range actionCatalog {
		if s.WindowPrimary {
			out = append(out, s)
		}
	}
	return out
}

// SecondaryShortcuts returns the built-in secondary shortcut aliases.
func SecondaryShortcuts() []SecondarySpec {
	return slices.Clone(secondaryCatalog)
}

// LookupAction looks up a built-in action by canonical ID or alias.
func LookupAction(id string) (ActionSpec, bool) {
	spec, ok := actionByIDOrAlias[strings.ToLower(strings.TrimSpace(id))]
	return spec, ok
}

// ModeActionKind classifies mode transition actions.
type ModeActionKind int

const (
	ModeActionNone ModeActionKind = iota
	ModeActionExit
	ModeActionEnter
)

// ModeAction represents a parsed `mode:exit`, `mode:<name>`, or
// `mode:enter:<name>` action.
type ModeAction struct {
	Kind      ModeActionKind
	Target    string
	Canonical string
}

// ParseModeAction parses a modal mode control action:
//   - "mode:exit" (or "exit_mode") -> ModeActionExit ("mode:exit")
//   - "mode:enter:<name>" or "mode:<name>" -> ModeActionEnter ("mode:enter:<name>")
//
// If raw starts with "mode:" (or equals "exit_mode") it returns handled=true,
// with err != nil if the target mode name is missing or invalid.
func ParseModeAction(raw string) (ma ModeAction, handled bool, err error) {
	s := strings.TrimSpace(raw)
	lower := strings.ToLower(s)
	if lower == "exit_mode" || lower == "mode:exit" {
		return ModeAction{Kind: ModeActionExit, Canonical: "mode:exit"}, true, nil
	}
	if !strings.HasPrefix(lower, "mode:") {
		return ModeAction{}, false, nil
	}
	rest := strings.TrimSpace(s[len("mode:"):])
	if len(rest) >= len("enter:") && strings.EqualFold(rest[:len("enter:")], "enter:") {
		target := strings.TrimSpace(rest[len("enter:"):])
		if err := ValidateModeName(target); err != nil {
			return ModeAction{}, true, fmt.Errorf("invalid mode action %q: %w", raw, err)
		}
		return ModeAction{
			Kind:      ModeActionEnter,
			Target:    target,
			Canonical: "mode:enter:" + target,
		}, true, nil
	}
	if strings.EqualFold(rest, "enter") || rest == "" {
		return ModeAction{}, true, fmt.Errorf("mode action %q is missing target mode name", raw)
	}
	if err := ValidateModeName(rest); err != nil {
		return ModeAction{}, true, fmt.Errorf("invalid mode action %q: %w", raw, err)
	}
	return ModeAction{
		Kind:      ModeActionEnter,
		Target:    rest,
		Canonical: "mode:enter:" + rest,
	}, true, nil
}

// ValidateModeName checks that a custom modal mode name is non-empty, not the
// reserved "normal" / "exit" / "enter" identifier, and contains no whitespace
// or ':' characters.
func ValidateModeName(name string) error {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return fmt.Errorf("mode name cannot be empty")
	}
	switch strings.ToLower(trimmed) {
	case "normal", "exit", "enter":
		return fmt.Errorf("mode name %q is reserved", trimmed)
	}
	if strings.ContainsAny(trimmed, " \t\r\n:") {
		return fmt.Errorf("mode name %q cannot contain whitespace or ':'", trimmed)
	}
	return nil
}

// ParseCustomAction parses a custom user action target of the form
// "action:<id>". If raw starts with "action:" (case-insensitive) it returns
// handled=true, with err != nil if <id> is empty or contains whitespace.
func ParseCustomAction(raw string) (id, canonical string, handled bool, err error) {
	s := strings.TrimSpace(raw)
	if len(s) < len("action:") || !strings.EqualFold(s[:len("action:")], "action:") {
		return "", "", false, nil
	}
	rawTarget := s[len("action:"):]
	target := strings.TrimSpace(rawTarget)
	if target == "" {
		return "", "", true, fmt.Errorf("custom action %q is missing action ID", raw)
	}
	if rawTarget != target {
		return "", "", true, fmt.Errorf("custom action %q must not have leading or trailing whitespace", raw)
	}
	if len(target) > 128 {
		return "", "", true, fmt.Errorf("custom action %q exceeds 128 characters", raw)
	}
	for _, r := range target {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return "", "", true, fmt.Errorf("custom action %q cannot contain whitespace or control characters", raw)
		}
	}
	return target, "action:" + target, true, nil
}

// ActionLabel returns a human-readable English description for a canonical
// action ID, custom action target, or mode control action.
func ActionLabel(action string) string {
	if ma, ok, err := ParseModeAction(action); ok && err == nil {
		switch ma.Kind {
		case ModeActionExit:
			return "Exit modal mode"
		case ModeActionEnter:
			return fmt.Sprintf("Enter %s mode", ma.Target)
		}
	}
	if id, _, ok, err := ParseCustomAction(action); ok && err == nil {
		return fmt.Sprintf("Run action %s", id)
	}
	if spec, ok := LookupAction(action); ok {
		return spec.Label
	}
	return action
}
