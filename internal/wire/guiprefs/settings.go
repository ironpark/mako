// Package guiprefs defines the desktop settings file shared by the GUI and CLI.
package guiprefs

import (
	"fmt"

	"github.com/ironpark/mako/internal/wire/keymap"
)

const (
	DefaultFontSize, DefaultLineHeight, DefaultSleepAfter = 13, 1.4, 5
	MinChatMaxWidth, DefaultChatMaxWidth, MaxChatMaxWidth = 480, 900, 3840

	MinUIScale, MaxUIScale       = 50, 200
	DefaultUIScale               = 100
	DefaultChatFontSize          = 14
	MinFontSize, MaxFontSize     = 9, 24
	MinLineHeight, MaxLineHeight = 1.0, 2.0
	MinScrollback, MaxScrollback = 0, 100000
	MinSleepAfter, MaxSleepAfter = 1, 240 // minutes
)

// Settings uses the desktop's domain types at runtime and plain JSON types
// during strict validation, so custom unmarshalers cannot swallow unknown keys.
type Settings[Backdrop, Avatar, Scope, Project, Space, Team any] struct {
	// Appearance
	Theme    string `json:"theme"`              // system, dark, light, or one of the user's themes (themes.go)
	Language string `json:"language"`           // system, en or ko; see i18n.go
	UIScale  int    `json:"ui_scale,omitempty"` // overall UI zoom in percent (50-200), 100 default
	UIFont   string `json:"ui_font,omitempty"`  // installed UI font family name; empty is the system default
	// CodeFont is the monospaced font of code: editors, diffs, code blocks
	// and what tools print, and ggui's default monospaced font; empty is
	// the platform's.
	CodeFont     string  `json:"code_font,omitempty"`
	ChatFontSize float64 `json:"chat_font_size,omitempty"`
	ChatMaxWidth int     `json:"chat_max_width,omitempty"`
	ToolActivity string  `json:"tool_activity,omitempty"`
	// ReturnToLatest takes a chat scrolled back to its latest message when
	// its window is come back to.
	ReturnToLatest bool `json:"return_to_latest,omitempty"`
	// ToolImages shows the images tools give back, as a screenshot, in chat
	// without opening their calls.
	ToolImages bool `json:"tool_images"`
	// CloudFiles lets pictures and larger files attached to a cloud session
	// go on a branch of its repository, when that is private.
	CloudFiles           bool `json:"cloud_files"`
	CompactChat          bool `json:"compact_chat,omitempty"`
	AlwaysShowScrollbars bool `json:"always_show_scrollbars,omitempty"`
	// UsageOverlay shows an agent's token usage over its session, in the
	// corner UsageCorner names: top-left, top-right, bottom-left or
	// bottom-right. UsageDisplay is "used" (default) or "remaining".
	UsageOverlay bool   `json:"usage_overlay"`
	UsageCorner  string `json:"usage_corner"`
	UsageDisplay string `json:"usage_display,omitempty"`
	// AccountUsageAutoRefresh fetches global account quotas automatically
	// when connected and refreshes them periodically while the dialog is open.
	AccountUsageAutoRefresh bool `json:"account_usage_auto_refresh,omitempty"`
	// PaneGlow marks the pane that has the keys with the accent round the
	// edge of what it shows, fading inward.
	PaneGlow     bool `json:"pane_glow"`
	SwapSidebars bool `json:"swap_sidebars,omitempty"`
	// Background images, under the window and under each session.
	WindowBackdrop  Backdrop `json:"window_backdrop"`
	SessionBackdrop Backdrop `json:"session_backdrop"`
	// Shaders configures WGSL post-processing shader chains for terminals,
	// chat views, and windows independently.
	Shaders ShadersConfig `json:"shaders,omitzero"`
	// BotAvatar configures animated Open Bot Avatars for AI agents.
	BotAvatar Avatar `json:"bot_avatar"`

	// Terminal
	TerminalFont string  `json:"terminal_font,omitempty"` // installed monospaced font family name for terminals; empty follows CodeFont
	FontSize     float64 `json:"font_size"`
	LineHeight   float64 `json:"line_height"`  // multiple of the font size
	CursorStyle  string  `json:"cursor_style"` // block, bar or underline, until a program asks for another
	CursorBlink  bool    `json:"cursor_blink"`
	Scrollback   int     `json:"scrollback"` // lines kept per terminal
	CopyOnSelect bool    `json:"copy_on_select"`
	// TerminalBackgroundBlur softens the sessions' background image under
	// a terminal; chat shows it as it is.
	TerminalBackgroundBlur bool `json:"terminal_background_blur"`

	// General
	DefaultAgent   string `json:"default_agent"`
	DefaultProject string `json:"default_project"`
	ConfirmKill    bool   `json:"confirm_kill"`
	// ApproveInApp has agents ask for approvals in the window rather than
	// their terminals while it is open.
	ApproveInApp bool `json:"approve_in_app"`
	// Notify tells the desktop when an agent out of view finishes or asks.
	Notify bool `json:"notify"`
	// SleepIdle stops the programs of agents out of view that have rested
	// SleepAfter minutes, to resume when shown; see sleep.go.
	SleepIdle bool `json:"sleep_idle"`
	// OpenView is how a session's tab opens until it is switched: its
	// terminal, or its chat for an agent whose conversation mako reads.
	OpenView string `json:"open_view"`
	// OpenLinksIn controls whether clicked http(s) links open in Mako's in-app
	// browser ("in-app", "loopback-only", or "external"); default "loopback-only".
	OpenLinksIn string `json:"open_links_in,omitempty"`
	// BrowserProfile configures syncing login cookies from an external desktop
	// browser profile (Zen, Firefox, Chrome, Brave, Arc, Edge, Chromium, Vivaldi).
	BrowserProfile BrowserProfileConfig `json:"browser_profile,omitzero"`
	// BrowserExtensions configures WebExtensions (MV2/MV3) loaded into Mako's
	// in-app browser.
	BrowserExtensions BrowserExtensionsConfig `json:"browser_extensions,omitzero"`
	SleepAfter        int                     `json:"sleep_after"`
	// Tray keeps the app in the menu bar when its window is closed, and
	// HideDock takes it out of the Dock meanwhile; see tray.go.
	Tray         bool   `json:"tray"`
	HideDock     bool   `json:"hide_dock"`
	Daemon       string `json:"daemon"`                   // socket of an external daemon; empty is the local one
	DaemonMode   string `json:"daemon_mode"`              // auto, embedded or external; see daemonlink.go
	DaemonOnQuit string `json:"daemon_on_quit,omitempty"` // keep, ask, stop, or stop_all; see tray.go

	// Updates
	UpdateChannel string `json:"update_channel,omitempty"` // stable or beta; see updater.go

	// Files
	ShowHidden bool `json:"show_hidden"` // list dotfiles in the Files tab
	// RecordStreams records every terminal stream received, a developer
	// option; see streamrec.go.
	RecordStreams bool `json:"record_streams,omitempty"`

	// The side panels' widths, as last dragged: the sizes this device
	// keeps of the window layout's sidebar and details nodes, 0 for the
	// layout's own. LayoutSizes are the sizes kept of its other nodes, by
	// ID; see winstate.go.
	SidebarWidth float64            `json:"sidebar_width,omitempty"`
	DetailsWidth float64            `json:"details_width,omitempty"`
	LayoutSizes  map[string]float64 `json:"layout_sizes,omitempty"`
	// SidebarSplit is how tall the sidebar's projects are over its
	// agents, as last dragged.
	SidebarSplit float64 `json:"sidebar_split,omitempty"`
	// SidebarMenu is how tall the sidebar's list of pages may be before it
	// scrolls, as its divider was dragged.
	SidebarMenu float64 `json:"sidebar_menu,omitempty"`
	// SidebarOrder is the order the sidebar's pages were dragged into, by
	// block name. It keeps the names of pages not shown now, so a plugin
	// turned back on returns to its place.
	SidebarOrder []string `json:"sidebar_order,omitempty"`
	// How the sidebar lists agents: grouped (agentGroups), sorted
	// (agentSorts), on one line each when compact, and only those of a
	// status (agentFilters), "" for all.
	AgentGroup   string `json:"agent_group"`
	AgentSort    string `json:"agent_sort"`
	AgentCompact bool   `json:"agent_compact,omitempty"`
	AgentFilter  string `json:"agent_filter,omitempty"`
	// AgentProgress fills an agent's row as it tells how much of its job is
	// done, in AgentProgressColor, as #rrggbb, or "" for the theme's green.
	// The row of a finished job is in AgentDoneColor, "" for the same, and
	// that of an agent whose work is merged in AgentMergedColor, "" for a
	// finished one's.
	AgentProgress      bool   `json:"agent_progress"`
	AgentProgressColor string `json:"agent_progress_color,omitempty"`
	AgentDoneColor     string `json:"agent_done_color,omitempty"`
	AgentMergedColor   string `json:"agent_merged_color,omitempty"`
	// AgentOrder is the order the agents were dragged into, by session ID,
	// for the sort that keeps it.
	AgentOrder []string `json:"agent_order,omitempty"`
	// ProjectMachine filters the sidebar's project list to a single machine
	// by node ID; "" shows projects on every machine.
	ProjectMachine string `json:"project_machine,omitempty"`
	// OldPinnedProjects and OldPinned are the pins as gui.json kept them
	// before the workspace shared them (spaceList's); read to move them
	// there, then dropped.
	OldPinnedProjects []Scope `json:"pinned_projects,omitempty"`

	// How diffs are drawn: side by side, and with long lines wrapped.
	DiffSplit bool `json:"diff_split,omitempty"`
	DiffWrap  bool `json:"diff_wrap,omitempty"`

	OldPinned []string `json:"pinned,omitempty"`

	// RecentCommands are the palette's commands run lately, the latest
	// first, by their English labels.
	RecentCommands []string `json:"recent_commands,omitempty"`

	// Projects are the folders the sidebar keeps, so one outlives its last
	// session. A folder leaves the list from its own menu.
	Projects []Project `json:"projects,omitempty"`
	// Spaces divide the sidebar's sessions by their repositories' owners;
	// Space is the one shown, 0 for every session. See spaces.go.
	// ShownSpace is the ID of the space the sidebar shows, "" for every
	// session. The spaces themselves are the workspace's (workspace.go).
	ShownSpace string `json:"shown_space,omitempty"`
	// The spaces as they were kept here before the workspace kept them,
	// read once to be moved there.
	OldSpaces []Space `json:"spaces,omitempty"`
	OldSpace  int     `json:"space,omitempty"`
	// SyncWorkspace has the window follow, and be followed by, the
	// windows of the nodes it trusts both ways: tabs, panes and spaces.
	SyncWorkspace bool `json:"sync_workspace"`

	// Teams are the agent teams the user put together; see teams.go.
	Teams []Team `json:"teams,omitempty"`

	// Shortcuts overrides default window keyboard shortcuts, keyed by
	// shortcut action ID; values may be single chords or '>' key sequences.
	Shortcuts map[string]string `json:"shortcuts,omitempty"`
	// KeySequences maps custom chords or multi-step '>' key sequences to
	// actions or mode transitions (such as "mode:resize"); see shortcuts.go.
	KeySequences map[string]string `json:"key_sequences,omitempty"`
	// KeyModes defines named modal key modes (with exclusive and one_shot
	// options) that exit cleanly on Escape; see shortcuts.go.
	KeyModes map[string]keymap.ModeConfig `json:"key_modes,omitempty"`
	// SequenceTimeoutMs configures how long a pending multi-step key sequence
	// waits for the next chord before expiring (default 1500ms when 0).
	SequenceTimeoutMs int `json:"sequence_timeout_ms,omitempty"`

	// DismissedCrashAt records the Unix-millisecond timestamp of the most
	// recent crash report whose recovery banner was dismissed.
	DismissedCrashAt int64 `json:"dismissed_crash_at,omitempty"`
}

// NormalizeBounds applies the desktop defaults and ranges, optionally
// reporting each out-of-range field to the strict config checker.
func (s *Settings[B, A, S, P, W, T]) NormalizeBounds(report func(field, message string)) {
	normalize(&s.UIScale, "ui_scale", MinUIScale, DefaultUIScale, MaxUIScale, report)
	normalize(&s.ChatMaxWidth, "chat_max_width", MinChatMaxWidth, DefaultChatMaxWidth, MaxChatMaxWidth, report)
	// Zero scrollback explicitly disables history.
	normalize(&s.Scrollback, "scrollback", MinScrollback, 0, MaxScrollback, report)
	normalize(&s.SleepAfter, "sleep_after", MinSleepAfter, DefaultSleepAfter, MaxSleepAfter, report)
	normalize(&s.ChatFontSize, "chat_font_size", MinFontSize, DefaultChatFontSize, MaxFontSize, report)
	normalize(&s.FontSize, "font_size", MinFontSize, DefaultFontSize, MaxFontSize, report)
	normalize(&s.LineHeight, "line_height", MinLineHeight, DefaultLineHeight, MaxLineHeight, report)
}

func normalize[N int | float64](value *N, field string, low, fallback, high N, report func(string, string)) {
	if *value == 0 {
		*value = fallback
		return
	}
	clamped := min(max(*value, low), high)
	if clamped != *value && report != nil {
		report(field, fmt.Sprintf("%s (%v) must be between %v and %v", field, *value, low, high))
	}
	*value = clamped
}
