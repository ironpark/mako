package spec

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"reflect"
	"slices"
	"strings"

	"github.com/ironpark/mako/internal/wire/keymap"
)

// ForwardCompatGUIFields lists forward-compatible gui.json fields (such as
// multi-key sequences and modal keymaps from PR #225) accepted by CheckGUIJSON
// before or alongside their presence on gui.prefs.
var ForwardCompatGUIFields = []string{
	"key_sequences",
	"key_modes",
	"sequence_timeout_ms",
}

type strictGUIBackdrop struct {
	Overlay struct {
		Enabled bool   `json:"enabled"`
		Mode    string `json:"mode"`
	} `json:"overlay"`
	Image    string  `json:"image,omitempty"`
	Opacity  float64 `json:"opacity"`
	Fit      string  `json:"fit,omitempty"`
	Position string  `json:"position,omitempty"`
	Width    float64 `json:"width,omitempty"`
	Height   float64 `json:"height,omitempty"`
	MarginX  float64 `json:"margin_x,omitempty"`
	MarginY  float64 `json:"margin_y,omitempty"`
}

type strictGUIBotAvatar struct {
	Enabled    bool   `json:"enabled"`
	Avatar     string `json:"avatar,omitempty"`
	Color      string `json:"color,omitempty"`
	Mood       string `json:"mood,omitempty"`
	CustomJSON string `json:"custom_json,omitempty"`
}

type strictGUIScopeKey struct {
	Section string `json:"section"`
	Root    string `json:"root,omitempty"`
}

type strictGUIKeptProject struct {
	Node   string `json:"node"`
	Path   string `json:"path"`
	Owner  string `json:"owner,omitempty"`
	Remote string `json:"remote,omitempty"`
}

type strictGUISpace struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Color    string   `json:"color,omitempty"`
	Owners   []string `json:"owners,omitempty"`
	Projects []string `json:"projects,omitempty"`
	Hidden   []string `json:"hidden,omitempty"`
	Layout   string   `json:"layout,omitempty"`
}

type strictGUITeamMember struct {
	Name  string `json:"name"`
	Agent string `json:"agent"`
	Role  string `json:"role,omitempty"`
}

type strictGUITeam struct {
	Name             string                `json:"name"`
	IsolateWorktrees bool                  `json:"isolate_worktrees,omitempty"`
	Members          []strictGUITeamMember `json:"members,omitempty"`
}

type strictGUIKeyMode struct {
	Description string            `json:"description,omitempty"`
	Exclusive   bool              `json:"exclusive,omitempty"`
	OneShot     bool              `json:"one_shot,omitempty"`
	Bindings    map[string]string `json:"bindings,omitempty"`
}

type strictGUIPrefs struct {
	Theme                   string                      `json:"theme"`
	Language                string                      `json:"language"`
	UIScale                 int                         `json:"ui_scale,omitempty"`
	UIFont                  string                      `json:"ui_font,omitempty"`
	CodeFont                string                      `json:"code_font,omitempty"`
	ChatFontSize            float64                     `json:"chat_font_size,omitempty"`
	ChatMaxWidth            int                         `json:"chat_max_width,omitempty"`
	CompactChat             bool                        `json:"compact_chat,omitempty"`
	ToolActivity            string                      `json:"tool_activity,omitempty"`
	AlwaysShowScrollbars    bool                        `json:"always_show_scrollbars,omitempty"`
	UsageOverlay            bool                        `json:"usage_overlay"`
	UsageCorner             string                      `json:"usage_corner"`
	UsageDisplay            string                      `json:"usage_display,omitempty"`
	AccountUsageAutoRefresh bool                        `json:"account_usage_auto_refresh,omitempty"`
	PaneGlow                bool                        `json:"pane_glow"`
	SwapSidebars            bool                        `json:"swap_sidebars,omitempty"`
	WindowBackdrop          strictGUIBackdrop           `json:"window_backdrop"`
	SessionBackdrop         strictGUIBackdrop           `json:"session_backdrop"`
	BotAvatar               strictGUIBotAvatar          `json:"bot_avatar"`
	TerminalFont            string                      `json:"terminal_font,omitempty"`
	FontSize                float64                     `json:"font_size"`
	LineHeight              float64                     `json:"line_height"`
	CursorStyle             string                      `json:"cursor_style"`
	CursorBlink             bool                        `json:"cursor_blink"`
	Scrollback              int                         `json:"scrollback"`
	CopyOnSelect            bool                        `json:"copy_on_select"`
	TerminalBackgroundBlur  bool                        `json:"terminal_background_blur"`
	DefaultAgent            string                      `json:"default_agent"`
	DefaultProject          string                      `json:"default_project"`
	ConfirmKill             bool                        `json:"confirm_kill"`
	ApproveInApp            bool                        `json:"approve_in_app"`
	Notify                  bool                        `json:"notify"`
	SleepIdle               bool                        `json:"sleep_idle"`
	OpenView                string                      `json:"open_view"`
	OpenLinksIn             string                      `json:"open_links_in,omitempty"`
	SleepAfter              int                         `json:"sleep_after"`
	Tray                    bool                        `json:"tray"`
	HideDock                bool                        `json:"hide_dock"`
	Daemon                  string                      `json:"daemon"`
	DaemonMode              string                      `json:"daemon_mode"`
	DaemonOnQuit            string                      `json:"daemon_on_quit,omitempty"`
	UpdateChannel           string                      `json:"update_channel,omitempty"`
	ShowHidden              bool                        `json:"show_hidden"`
	RecordStreams           bool                        `json:"record_streams,omitempty"`
	SidebarWidth            float64                     `json:"sidebar_width,omitempty"`
	DetailsWidth            float64                     `json:"details_width,omitempty"`
	LayoutSizes             map[string]float64          `json:"layout_sizes,omitempty"`
	SidebarSplit            float64                     `json:"sidebar_split,omitempty"`
	AgentGroup              string                      `json:"agent_group"`
	AgentSort               string                      `json:"agent_sort"`
	AgentCompact            bool                        `json:"agent_compact,omitempty"`
	AgentFilter             string                      `json:"agent_filter,omitempty"`
	ProjectMachine          string                      `json:"project_machine,omitempty"`
	OldPinnedProjects       []strictGUIScopeKey         `json:"pinned_projects,omitempty"`
	DiffSplit               bool                        `json:"diff_split,omitempty"`
	DiffWrap                bool                        `json:"diff_wrap,omitempty"`
	OldPinned               []string                    `json:"pinned,omitempty"`
	RecentCommands          []string                    `json:"recent_commands,omitempty"`
	Projects                []strictGUIKeptProject      `json:"projects,omitempty"`
	ShownSpace              string                      `json:"shown_space,omitempty"`
	OldSpaces               []strictGUISpace            `json:"spaces,omitempty"`
	OldSpace                int                         `json:"space,omitempty"`
	SyncWorkspace           bool                        `json:"sync_workspace"`
	Teams                   []strictGUITeam             `json:"teams,omitempty"`
	Shortcuts               map[string]string           `json:"shortcuts,omitempty"`
	DismissedCrashAt        int64                       `json:"dismissed_crash_at,omitempty"`
	KeySequences            map[string]string           `json:"key_sequences,omitempty"`
	KeyModes                map[string]strictGUIKeyMode `json:"key_modes,omitempty"`
	SequenceTimeoutMS       int                         `json:"sequence_timeout_ms,omitempty"`
}

// GUIPrefsSchemaType exposes the reflected schema struct used by CheckGUIJSON
// so internal/app/gui tests can enforce 100% field and tag parity with gui.prefs
// without introducing a cmd/mako -> internal/app/gui dependency.
func GUIPrefsSchemaType() reflect.Type {
	return reflect.TypeFor[strictGUIPrefs]()
}

// CheckGUIJSON strictly validates a gui.json byte payload without mutating
// anything on disk, catching unknown keys, invalid shortcut action IDs or
// chords, invalid daemon modes, and negative numeric settings.
func CheckGUIJSON(data []byte) []Diagnostic {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return []Diagnostic{{Line: 1, Message: "empty JSON document"}}
	}
	if trimmed[0] != '{' {
		return []Diagnostic{{Line: 1, Message: "gui.json root must be a JSON object"}}
	}

	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var gp strictGUIPrefs
	if err := dec.Decode(&gp); err != nil {
		return []Diagnostic{guiDiagnosticFromJSONErr(data, err)}
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		msg := "unexpected trailing JSON data"
		if err != nil {
			msg = err.Error()
		}
		return []Diagnostic{{Line: 1, Message: msg}}
	}

	var diags []Diagnostic

	switch gp.DaemonMode {
	case "", "auto", "embedded", "external":
	default:
		diags = append(diags, Diagnostic{
			Field:   "daemon_mode",
			Line:    findKeyLine(data, "daemon_mode"),
			Message: fmt.Sprintf("invalid daemon_mode %q (want auto, embedded, or external)", gp.DaemonMode),
		})
	}

	switch gp.DaemonOnQuit {
	case "", "keep", "ask", "stop", "stop_all":
	default:
		diags = append(diags, Diagnostic{
			Field:   "daemon_on_quit",
			Line:    findKeyLine(data, "daemon_on_quit"),
			Message: fmt.Sprintf("invalid daemon_on_quit %q (want keep, ask, stop, or stop_all)", gp.DaemonOnQuit),
		})
	}

	switch gp.OpenLinksIn {
	case "", "loopback-only", "in-app", "external":
	default:
		diags = append(diags, Diagnostic{
			Field:   "open_links_in",
			Line:    findKeyLine(data, "open_links_in"),
			Message: fmt.Sprintf("invalid open_links_in %q (want loopback-only, in-app, or external)", gp.OpenLinksIn),
		})
	}

	switch gp.UpdateChannel {
	case "", "stable", "beta":
	default:
		diags = append(diags, Diagnostic{
			Field:   "update_channel",
			Line:    findKeyLine(data, "update_channel"),
			Message: fmt.Sprintf("invalid update_channel %q (want stable or beta)", gp.UpdateChannel),
		})
	}

	switch gp.CursorStyle {
	case "", "block", "bar", "underline":
	default:
		diags = append(diags, Diagnostic{
			Field:   "cursor_style",
			Line:    findKeyLine(data, "cursor_style"),
			Message: fmt.Sprintf("invalid cursor_style %q (want block, bar, or underline)", gp.CursorStyle),
		})
	}

	switch gp.Language {
	case "", "system", "en", "ko":
	default:
		diags = append(diags, Diagnostic{
			Field:   "language",
			Line:    findKeyLine(data, "language"),
			Message: fmt.Sprintf("invalid language %q (want system, en, or ko)", gp.Language),
		})
	}

	if gp.UIScale < 0 || (gp.UIScale != 0 && (gp.UIScale < 50 || gp.UIScale > 200)) {
		diags = append(diags, Diagnostic{
			Field:   "ui_scale",
			Line:    findKeyLine(data, "ui_scale"),
			Message: fmt.Sprintf("ui_scale (%d) must be between 50 and 200", gp.UIScale),
		})
	}
	if gp.ChatMaxWidth < 0 {
		diags = append(diags, Diagnostic{
			Field:   "chat_max_width",
			Line:    findKeyLine(data, "chat_max_width"),
			Message: fmt.Sprintf("chat_max_width (%d) cannot be negative", gp.ChatMaxWidth),
		})
	}
	if gp.Scrollback < 0 {
		diags = append(diags, Diagnostic{
			Field:   "scrollback",
			Line:    findKeyLine(data, "scrollback"),
			Message: fmt.Sprintf("scrollback (%d) cannot be negative", gp.Scrollback),
		})
	}
	if gp.SleepAfter < 0 {
		diags = append(diags, Diagnostic{
			Field:   "sleep_after",
			Line:    findKeyLine(data, "sleep_after"),
			Message: fmt.Sprintf("sleep_after (%d) cannot be negative", gp.SleepAfter),
		})
	}
	if gp.ChatFontSize < 0 {
		diags = append(diags, Diagnostic{
			Field:   "chat_font_size",
			Line:    findKeyLine(data, "chat_font_size"),
			Message: fmt.Sprintf("chat_font_size (%v) cannot be negative", gp.ChatFontSize),
		})
	}
	if gp.FontSize < 0 {
		diags = append(diags, Diagnostic{
			Field:   "font_size",
			Line:    findKeyLine(data, "font_size"),
			Message: fmt.Sprintf("font_size (%v) cannot be negative", gp.FontSize),
		})
	}
	if gp.LineHeight < 0 {
		diags = append(diags, Diagnostic{
			Field:   "line_height",
			Line:    findKeyLine(data, "line_height"),
			Message: fmt.Sprintf("line_height (%v) cannot be negative", gp.LineHeight),
		})
	}
	if gp.SequenceTimeoutMS < 0 {
		diags = append(diags, Diagnostic{
			Field:   "sequence_timeout_ms",
			Line:    findKeyLine(data, "sequence_timeout_ms"),
			Message: fmt.Sprintf("sequence_timeout_ms (%d) cannot be negative", gp.SequenceTimeoutMS),
		})
	}

	for id, sz := range gp.LayoutSizes {
		if !(sz > 0) || math.IsInf(sz, 0) {
			diags = append(diags, Diagnostic{
				Field:   "layout_sizes." + id,
				Line:    findKeyLine(data, id),
				Message: fmt.Sprintf("layout_sizes[%q] must be positive", id),
			})
		}
	}

	if len(gp.Shortcuts) > 0 {
		ids := make([]string, 0, len(gp.Shortcuts))
		for id := range gp.Shortcuts {
			ids = append(ids, id)
		}
		slices.Sort(ids)
		for _, id := range ids {
			chord := gp.Shortcuts[id]
			line := findKeyLine(data, id)
			if !ValidShortcutActionID(id) {
				diags = append(diags, Diagnostic{
					Field:   "shortcuts." + id,
					Line:    line,
					Message: fmt.Sprintf("unknown shortcut action %q (expected a built-in shortcut ID or \"action:<id>\")", id),
				})
				continue
			}
			var chordErr error
			if strings.Contains(chord, ">") {
				_, chordErr = keymap.ParseNormalSequence(chord)
			} else {
				_, chordErr = ValidateChord(chord)
			}
			if chordErr != nil {
				diags = append(diags, Diagnostic{
					Field:   "shortcuts." + id,
					Line:    line,
					Message: chordErr.Error(),
				})
			}
		}
	}

	return diags
}

func guiDiagnosticFromJSONErr(data []byte, err error) Diagnostic {
	var synErr *json.SyntaxError
	if errors.As(err, &synErr) {
		return Diagnostic{
			Line:    lineAtOffset(string(data), int(synErr.Offset)),
			Message: synErr.Error(),
		}
	}
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) {
		return Diagnostic{
			Field:   typeErr.Field,
			Line:    lineAtOffset(string(data), int(typeErr.Offset)),
			Message: fmt.Sprintf("expected %s, got %s", typeErr.Type.String(), typeErr.Value),
		}
	}
	msg := strings.TrimPrefix(err.Error(), "json: ")
	if after, ok := strings.CutPrefix(msg, `unknown field "`); ok {
		if field, _, ok := strings.Cut(after, `"`); ok {
			return Diagnostic{
				Field:   field,
				Line:    findKeyLine(data, field),
				Message: fmt.Sprintf("unknown field %q", field),
			}
		}
	}
	return Diagnostic{Message: msg}
}

func findKeyLine(data []byte, key string) int {
	needle := []byte(`"` + key + `"`)
	if idx := bytes.Index(data, needle); idx >= 0 {
		return lineAtOffset(string(data), idx)
	}
	return 0
}
