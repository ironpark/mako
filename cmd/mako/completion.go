package main

import (
	"cmp"
	"flag"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/ironpark/mako/internal/wire/apicatalog"
)

const completionCmdUsage = `Usage:
  mako completion <shell>

Generate a shell completion script for mako and print it to stdout.

Supported shells:
  bash        eval "$(mako completion bash)"
  zsh         eval "$(mako completion zsh)"
  fish        mako completion fish | source
  powershell  mako completion powershell | Out-String | Invoke-Expression
  nushell     mako completion nushell | save -f ~/.cache/mako/completions.nu
`

type completionDirective string

const (
	directiveNone  completionDirective = "#none"
	directiveFiles completionDirective = "#files"
	directiveDirs  completionDirective = "#dirs"
	// Inline path directives complete the value following the first equals sign.
	directiveInlineFiles completionDirective = "#files="
	directiveInlineDirs  completionDirective = "#dirs="
)

type completionItem struct {
	Value       string
	Description string
}

type completionResult struct {
	Directive completionDirective
	Items     []completionItem
}

type valueSpec struct {
	Directive completionDirective
	Choices   []completionItem
}

type cliFlagSpec struct {
	Name       string // without leading dash, for example "daemon"
	ValueName  string // empty for boolean flags
	Summary    string
	DoubleDash bool      // emit --name instead of -name in completion candidates
	Repeatable bool      // flag may be passed multiple times
	Value      valueSpec // value completion behavior when ValueName != ""
}

type cliArgSpec struct {
	Name     string
	Value    valueSpec
	Variadic bool // applies to this positional index and all following indices
}

type cliCommandSpec struct {
	Name        string
	Aliases     []string // accepted when typed in prev tokens without duplicating suggestions
	Summary     string
	Flags       []cliFlagSpec
	Interleaved bool // accepts flags after positional arguments
	Subcommands []cliCommandSpec
	Args        []cliArgSpec
}

var completionShells = []string{"bash", "zsh", "fish", "powershell", "nushell"}

var completionShellChoices = []completionItem{
	{Value: "bash", Description: "Bash completion script"},
	{Value: "zsh", Description: "Zsh completion script"},
	{Value: "fish", Description: "Fish completion script"},
	{Value: "powershell", Description: "PowerShell completion script"},
	{Value: "nushell", Description: "Nushell completion script"},
}

var skillExternalAgentChoices = []completionItem{
	{Value: "claude", Description: "Claude Code"},
	{Value: "codex", Description: "Codex"},
	{Value: "opencode", Description: "OpenCode"},
	{Value: "pi", Description: "Pi"},
}

var (
	fileValue = valueSpec{Directive: directiveFiles}
	dirValue  = valueSpec{Directive: directiveDirs}
)

var keymapPlatformChoices = []completionItem{
	{Value: "darwin", Description: "macOS modifier resolution (cmd -> Meta)"},
	{Value: "linux", Description: "Linux modifier resolution (cmd -> Ctrl)"},
	{Value: "windows", Description: "Windows modifier resolution (cmd -> Ctrl)"},
}

var keymapInspectFlags = []cliFlagSpec{
	{Name: "config", ValueName: "path", Summary: "Path to gui.json", DoubleDash: true, Value: fileValue},
	{Name: "platform", ValueName: "os", Summary: "Platform modifier resolution (darwin, linux, windows)", DoubleDash: true, Value: valueSpec{Choices: keymapPlatformChoices}},
	{Name: "mode", ValueName: "name", Summary: "Filter to normal or a named modal key mode", DoubleDash: true},
	{Name: "conflicts", Summary: "Show only bindings with conflicts and validation issues", DoubleDash: true},
	{Name: "check", Summary: "Exit non-zero when conflicts or invalid bindings exist", DoubleDash: true},
	{Name: "json", Summary: "Print JSON output", DoubleDash: true},
}

var apiMethodChoices = func() []completionItem {
	methods := apicatalog.Methods()
	items := make([]completionItem, len(methods))
	for i, m := range methods {
		items[i] = completionItem{Value: m.Name, Description: m.Summary}
	}
	return items
}()

var clientActionChoices = []completionItem{
	{Value: "focus-session", Description: "Focus a session tab in the desktop window"},
	{Value: "zoom-pane", Description: "Maximize the focused split pane"},
	{Value: "unzoom-pane", Description: "Restore split panes from zoom"},
	{Value: "toggle-zoom", Description: "Toggle zoom on the focused split pane"},
	{Value: "switch-space", Description: "Switch sidebar space by name, ID, index, or all"},
	{Value: "open-settings", Description: "Open Settings (optionally at a section)"},
	{Value: "open-palette", Description: "Open the command palette"},
	{Value: "focus-window", Description: "Bring the Mako desktop window to the front"},
}

var cliGlobalFlags = []cliFlagSpec{
	{Name: "daemon", ValueName: "path", Summary: "Daemon socket path", Value: fileValue},
	{Name: "no-autostart", Summary: "Do not start the local daemon automatically"},
	{Name: "node", ValueName: "id", Summary: "Target node ID or name"},
	{Name: "project", ValueName: "dir", Summary: "Working directory for a new session", Value: dirValue},
	{Name: "worktree", Summary: "Start the run session in a new git worktree"},
	{Name: "branch", ValueName: "name", Summary: "Branch name for the new worktree"},
	{Name: "setup-sync", Summary: "Wait for worktree setup_cmd completion"},
	{Name: "wait", Summary: "With run, wait for the session to exit and return its exit status"},
	{Name: "device", ValueName: "dev", Summary: "Borrow a device for the session", Repeatable: true},
}

var cliCommandCatalog = []cliCommandSpec{
	{
		Name:    "nodes",
		Summary: "List daemons on the mesh",
		Flags: []cliFlagSpec{
			{Name: "json", Summary: "Print JSON output", DoubleDash: true},
		},
	},
	{Name: "addrs", Summary: "Print this daemon's IVNP addresses"},
	{
		Name:    "ls",
		Summary: "List agent sessions",
		Flags: []cliFlagSpec{
			{Name: "json", Summary: "Print JSON output", DoubleDash: true},
		},
	},
	{
		Name:    "run",
		Summary: "Start an agent or shell and attach (or wait for exit with -wait)",
		Flags: []cliFlagSpec{
			{Name: "worktree", Summary: "Start the session in a new git worktree"},
			{Name: "branch", ValueName: "name", Summary: "Branch name for the new worktree"},
			{Name: "setup-sync", Summary: "Wait for worktree setup_cmd completion"},
			{Name: "auto-name", Summary: "Automatically name the session from its task prompt"},
			{Name: "wait", Summary: "Wait for the session to exit and return its exit status"},
			{Name: "timeout", ValueName: "dur", Summary: "Maximum time to wait before timing out"},
		},
		Args: []cliArgSpec{
			{Name: "agent"},
		},
	},
	{
		Name:    "attach",
		Summary: "Attach to a running session",
		Args:    []cliArgSpec{{Name: "session-id"}},
	},
	{
		Name:        "send",
		Summary:     "Send text to a running session terminal",
		Interleaved: true,
		Flags: []cliFlagSpec{
			{Name: "enter", Summary: "Press Enter after sending text"},
			{Name: "raw", Summary: "Write text directly to the PTY without bracketed paste or agent hooks"},
			{Name: "stdin", Summary: "Read text to send from standard input"},
		},
		Args: []cliArgSpec{
			{Name: "session-id"},
			{Name: "text", Variadic: true},
		},
	},
	{
		Name:        "send-key",
		Summary:     "Send named key presses to a running session terminal",
		Interleaved: true,
		Flags: []cliFlagSpec{
			{Name: "delay", ValueName: "dur", Summary: "Delay between consecutive key presses"},
		},
		Args: []cliArgSpec{
			{Name: "session-id"},
			{Name: "key", Variadic: true},
		},
	},
	{
		Name:        "capture",
		Summary:     "Dump a session's terminal screen and scrollback",
		Interleaved: true,
		Flags: []cliFlagSpec{
			{
				Name:      "format",
				ValueName: "format",
				Summary:   "Output format: text, html, or vt",
				Value: valueSpec{
					Choices: []completionItem{
						{Value: "text", Description: "Plain text output"},
						{Value: "html", Description: "HTML output"},
						{Value: "vt", Description: "VT escape sequence output"},
					},
				},
			},
			{Name: "screen", Summary: "Capture only the visible screen without scrollback"},
			{Name: "unwrap", Summary: "Join soft-wrapped terminal rows into logical lines"},
		},
		Args: []cliArgSpec{{Name: "session-id"}},
	},
	{
		Name:        "wait",
		Summary:     "Wait for a session to exit and return its exit status",
		Interleaved: true,
		Flags: []cliFlagSpec{
			{Name: "timeout", ValueName: "dur", Summary: "Maximum time to wait before timing out"},
		},
		Args: []cliArgSpec{{Name: "session-id"}},
	},
	{
		Name:        "forward",
		Summary:     "Forward TCP ports, Unix sockets, or local SSH agent to a node or session",
		Interleaved: true,
		Flags: []cliFlagSpec{
			{Name: "node", ValueName: "id", Summary: "Target node ID or name"},
			{Name: "session", ValueName: "id", Summary: "Target session ID"},
			{Name: "L", ValueName: "spec", Summary: "Forward local port or Unix socket to remote target", Repeatable: true},
			{Name: "R", ValueName: "spec", Summary: "Forward remote port or Unix socket to local target", Repeatable: true},
			{Name: "port", ValueName: "port", Summary: "Remote session TCP port to forward"},
			{Name: "auto", Summary: "Auto-detect a listening TCP port in the session", DoubleDash: true},
			{Name: "open", Summary: "Open the forwarded local URL in a browser", DoubleDash: true},
			{Name: "no-reconnect", Summary: "Exit instead of reconnecting when disconnected", DoubleDash: true},
			{Name: "json", Summary: "Print JSON output", DoubleDash: true},
		},
		Subcommands: []cliCommandSpec{
			{
				Name:        "ssh-agent",
				Summary:     "Attach local SSH_AUTH_SOCK to a live session without restarting shells",
				Interleaved: true,
				Flags: []cliFlagSpec{
					{Name: "node", ValueName: "id", Summary: "Target node ID or name"},
					{Name: "no-reconnect", Summary: "Exit instead of reconnecting when disconnected", DoubleDash: true},
					{Name: "json", Summary: "Print JSON output", DoubleDash: true},
				},
				Args: []cliArgSpec{{Name: "session-id"}},
			},
		},
		Args: []cliArgSpec{{Name: "node-or-session"}},
	},
	{
		Name:        "resume",
		Summary:     "Restart an exited or stopped session in place",
		Interleaved: true,
		Flags: []cliFlagSpec{
			{Name: "attach", Summary: "Attach to the resumed session"},
		},
		Args: []cliArgSpec{{Name: "session-id"}},
	},
	{
		Name:    "worktree",
		Summary: "Manage session git worktrees",
		Subcommands: []cliCommandSpec{
			{
				Name:        "promote",
				Summary:     "Move a session from the main checkout into a new worktree",
				Interleaved: true,
				Flags: []cliFlagSpec{
					{Name: "branch", ValueName: "name", Summary: "Branch name for the new worktree"},
					{Name: "base", ValueName: "branch", Summary: "Base branch for the new worktree"},
					{Name: "keep-main", Summary: "Keep local changes in the main checkout"},
					{Name: "setup-sync", Summary: "Wait for worktree setup_cmd completion"},
				},
				Args: []cliArgSpec{{Name: "session-id"}},
			},
		},
	},
	{
		Name:    "kill",
		Summary: "Terminate a session",
		Args:    []cliArgSpec{{Name: "session-id"}},
	},
	{
		Name:    "rename",
		Summary: "Rename a session",
		Args:    []cliArgSpec{{Name: "session-id"}, {Name: "name"}},
	},
	{
		Name:    "goal",
		Summary: "View, set, or clear a session goal",
		Args: []cliArgSpec{
			{Name: "session-id"},
			{
				Name: "action",
				Value: valueSpec{
					Choices: []completionItem{
						{Value: "set", Description: "Set a session goal"},
						{Value: "edit", Description: "Edit a session goal"},
						{Value: "clear", Description: "Clear a session goal"},
					},
				},
			},
		},
	},
	{
		Name:    "agents",
		Summary: "List agents and profiles this node can launch",
		Flags: []cliFlagSpec{
			{Name: "json", Summary: "Print JSON output", DoubleDash: true},
		},
	},
	{
		Name:    "layout",
		Summary: "Inspect and control workspace panes and split layouts",
		Flags: []cliFlagSpec{
			{Name: "space", ValueName: "space", Summary: "Target space ID or name", DoubleDash: true},
			{Name: "context", ValueName: "ctx", Summary: "Target layout context", DoubleDash: true},
			{Name: "window", ValueName: "doc", Summary: "Inspect named window layout document", DoubleDash: true},
			{Name: "all", Summary: "List all persisted pane layouts", DoubleDash: true},
			{Name: "json", Summary: "Print JSON output", DoubleDash: true},
		},
		Subcommands: []cliCommandSpec{
			{
				Name:        "show",
				Aliases:     []string{"ls", "list"},
				Summary:     "Inspect current pane tree or window layout document",
				Interleaved: true,
				Flags: []cliFlagSpec{
					{Name: "space", ValueName: "space", Summary: "Target space ID or name", DoubleDash: true},
					{Name: "context", ValueName: "ctx", Summary: "Target layout context", DoubleDash: true},
					{Name: "window", ValueName: "doc", Summary: "Inspect named window layout document", DoubleDash: true},
					{Name: "all", Summary: "List all persisted pane layouts", DoubleDash: true},
					{Name: "json", Summary: "Print JSON output", DoubleDash: true},
				},
			},
			{
				Name:        "split",
				Summary:     "Split a pane horizontally or vertically",
				Interleaved: true,
				Flags: []cliFlagSpec{
					{Name: "h", Summary: "Split horizontally (side by side)"},
					{Name: "v", Summary: "Split vertically (top and bottom)"},
					{
						Name:       "direction",
						ValueName:  "dir",
						Summary:    "Split direction",
						DoubleDash: true,
						Value: valueSpec{
							Choices: []completionItem{
								{Value: "horizontal", Description: "Side-by-side split"},
								{Value: "vertical", Description: "Top-and-bottom split"},
								{Value: "left", Description: "Place new pane on the left"},
								{Value: "right", Description: "Place new pane on the right"},
								{Value: "top", Description: "Place new pane on the top"},
								{Value: "bottom", Description: "Place new pane on the bottom"},
							},
						},
					},
					{Name: "ratio", ValueName: "ratio", Summary: "Split ratio (0.1..0.9)", DoubleDash: true},
					{Name: "target", ValueName: "pane-or-session", Summary: "Target pane or session to split", DoubleDash: true},
					{Name: "session", ValueName: "session-id", Summary: "Session ID to place in the new pane", DoubleDash: true},
					{Name: "space", ValueName: "space", Summary: "Target space ID or name", DoubleDash: true},
					{Name: "context", ValueName: "ctx", Summary: "Target layout context", DoubleDash: true},
					{Name: "json", Summary: "Print JSON output", DoubleDash: true},
				},
			},
			{
				Name:        "focus",
				Summary:     "Focus a pane, session, or directional neighbor",
				Interleaved: true,
				Flags: []cliFlagSpec{
					{Name: "space", ValueName: "space", Summary: "Target space ID or name", DoubleDash: true},
					{Name: "context", ValueName: "ctx", Summary: "Target layout context", DoubleDash: true},
					{Name: "json", Summary: "Print JSON output", DoubleDash: true},
				},
				Args: []cliArgSpec{
					{
						Name: "target",
						Value: valueSpec{
							Choices: []completionItem{
								{Value: "left", Description: "Focus pane to the left"},
								{Value: "right", Description: "Focus pane to the right"},
								{Value: "up", Description: "Focus pane above"},
								{Value: "down", Description: "Focus pane below"},
								{Value: "next", Description: "Focus next pane"},
								{Value: "prev", Description: "Focus previous pane"},
							},
						},
					},
				},
			},
			{
				Name:        "zoom",
				Summary:     "Maximize or restore a pane within its layout",
				Interleaved: true,
				Flags: []cliFlagSpec{
					{Name: "on", Summary: "Maximize target pane", DoubleDash: true},
					{Name: "off", Summary: "Restore split view", DoubleDash: true},
					{Name: "toggle", Summary: "Toggle pane zoom", DoubleDash: true},
					{Name: "space", ValueName: "space", Summary: "Target space ID or name", DoubleDash: true},
					{Name: "context", ValueName: "ctx", Summary: "Target layout context", DoubleDash: true},
					{Name: "json", Summary: "Print JSON output", DoubleDash: true},
				},
				Args: []cliArgSpec{{Name: "pane-or-session"}},
			},
			{
				Name:        "move",
				Summary:     "Move a session or pane into or beside another pane",
				Interleaved: true,
				Flags: []cliFlagSpec{
					{
						Name:       "position",
						ValueName:  "pos",
						Summary:    "Placement relative to target pane",
						DoubleDash: true,
						Value: valueSpec{
							Choices: []completionItem{
								{Value: "tab", Description: "Move into target pane's tab bar"},
								{Value: "left", Description: "Split to the left of target pane"},
								{Value: "right", Description: "Split to the right of target pane"},
								{Value: "top", Description: "Split above target pane"},
								{Value: "bottom", Description: "Split below target pane"},
							},
						},
					},
					{Name: "space", ValueName: "space", Summary: "Target space ID or name", DoubleDash: true},
					{Name: "context", ValueName: "ctx", Summary: "Target layout context", DoubleDash: true},
					{Name: "json", Summary: "Print JSON output", DoubleDash: true},
				},
				Args: []cliArgSpec{
					{Name: "src-pane-or-session"},
					{Name: "dst-pane-or-target"},
				},
			},
			{
				Name:        "swap",
				Summary:     "Swap two panes or session tabs in place",
				Interleaved: true,
				Flags: []cliFlagSpec{
					{Name: "space", ValueName: "space", Summary: "Target space ID or name", DoubleDash: true},
					{Name: "context", ValueName: "ctx", Summary: "Target layout context", DoubleDash: true},
					{Name: "json", Summary: "Print JSON output", DoubleDash: true},
				},
				Args: []cliArgSpec{
					{Name: "pane-or-session-a"},
					{Name: "pane-or-session-b"},
				},
			},
			{
				Name:        "resize",
				Summary:     "Adjust a pane split ratio absolutely or relatively",
				Interleaved: true,
				Flags: []cliFlagSpec{
					{Name: "ratio", ValueName: "ratio", Summary: "Target split ratio (0.1..0.9)", DoubleDash: true},
					{Name: "delta", ValueName: "delta", Summary: "Relative ratio change (+/-float)", DoubleDash: true},
					{Name: "space", ValueName: "space", Summary: "Target space ID or name", DoubleDash: true},
					{Name: "context", ValueName: "ctx", Summary: "Target layout context", DoubleDash: true},
					{Name: "json", Summary: "Print JSON output", DoubleDash: true},
				},
				Args: []cliArgSpec{{Name: "pane-or-split-id"}},
			},
		},
	},
	{
		Name:        "events",
		Summary:     "Stream live daemon, session, and layout lifecycle events",
		Interleaved: true,
		Flags: []cliFlagSpec{
			{Name: "json", Summary: "Stream newline-delimited JSON (NDJSON)", DoubleDash: true},
			{
				Name:       "type",
				ValueName:  "types",
				Summary:    "Comma-separated event type or prefix filter",
				DoubleDash: true,
				Value: valueSpec{
					Choices: []completionItem{
						{Value: "daemon.connected", Description: "Initial daemon connection event"},
						{Value: "node.*", Description: "All node lifecycle events"},
						{Value: "session.*", Description: "All session lifecycle events"},
						{Value: "session.created", Description: "Session created"},
						{Value: "session.status", Description: "Session status changed"},
						{Value: "session.renamed", Description: "Session renamed"},
						{Value: "session.approval", Description: "Session approval requested or cleared"},
						{Value: "session.exited", Description: "Session exited"},
						{Value: "session.removed", Description: "Session removed"},
						{Value: "layout.updated", Description: "Pane or window layout updated"},
					},
				},
			},
			{Name: "session", ValueName: "id", Summary: "Filter events by session ID", DoubleDash: true},
			{Name: "node", ValueName: "node", Summary: "Filter events by node ID or name", DoubleDash: true},
			{Name: "limit", ValueName: "count", Summary: "Stop after emitting N matching events", DoubleDash: true},
			{Name: "count", ValueName: "count", Summary: "Stop after emitting N matching events", DoubleDash: true},
		},
	},
	{
		Name:        "open",
		Summary:     "Open a URL or file on the local client (auto-tunnels remote localhost)",
		Interleaved: true,
		Flags: []cliFlagSpec{
			{Name: "env", Summary: "Print shell export setting BROWSER=mako-open", DoubleDash: true},
			{
				Name:       "shell",
				ValueName:  "shell",
				Summary:    "Shell syntax for --env: sh, fish, or pwsh",
				DoubleDash: true,
				Value: valueSpec{
					Choices: []completionItem{
						{Value: "sh", Description: "POSIX sh / bash / zsh syntax"},
						{Value: "fish", Description: "Fish shell syntax"},
						{Value: "pwsh", Description: "PowerShell syntax"},
					},
				},
			},
			{Name: "listen", Summary: "Listen for remote session open events and launch them locally", DoubleDash: true},
			{Name: "session", ValueName: "id", Summary: "Restrict --listen to a specific session ID", DoubleDash: true},
			{Name: "node", ValueName: "node", Summary: "Open target originating from a remote node", DoubleDash: true},
			{Name: "no-tunnel", Summary: "Disable automatic localhost port forwarding", DoubleDash: true},
			{Name: "allow-unsafe", Summary: "Open non-passive remote file types directly with OS handler", DoubleDash: true},
			{Name: "wait", Summary: "Keep running while forwarded localhost tunnels remain active", DoubleDash: true},
			{Name: "tunnel-timeout", ValueName: "dur", Summary: "Idle timeout for auto-forwarded localhost tunnels", DoubleDash: true},
			{Name: "json", Summary: "Print JSON output", DoubleDash: true},
		},
		Args: []cliArgSpec{
			{Name: "target", Value: fileValue, Variadic: true},
		},
	},
	{
		Name:        "cp",
		Summary:     "Copy files and directories atomically across local and <node>:<path> endpoints",
		Interleaved: true,
		Flags: []cliFlagSpec{
			{Name: "r", Summary: "Copy directories recursively"},
			{Name: "R", Summary: "Copy directories recursively"},
			{Name: "p", Summary: "Preserve file permissions and modification times"},
			{Name: "json", Summary: "Print JSON output", DoubleDash: true},
		},
		Args: []cliArgSpec{
			{Name: "path", Value: fileValue, Variadic: true},
		},
	},
	{
		Name:    "acp",
		Summary: "Manage ACP presets, external sessions, and verified ACP agent binaries",
		Subcommands: []cliCommandSpec{
			{
				Name:        "presets",
				Summary:     "List or quick-add built-in ACP CLI presets",
				Interleaved: true,
				Flags: []cliFlagSpec{
					{
						Name:       "add",
						ValueName:  "preset",
						Summary:    "Quick-add a built-in ACP preset to config.json",
						DoubleDash: true,
						Value:      valueSpec{Choices: acpPresetCompletionChoices()},
					},
					{Name: "name", ValueName: "agent", Summary: "Override agent key when adding a preset", DoubleDash: true},
					{Name: "force", Summary: "Overwrite existing agent configuration when adding", DoubleDash: true},
					{Name: "json", Summary: "Print JSON output", DoubleDash: true},
				},
			},
			{
				Name:        "sessions",
				Summary:     "Discover external ACP sessions via session/list",
				Interleaved: true,
				Flags: []cliFlagSpec{
					{Name: "profile", ValueName: "name", Summary: "Agent profile name", DoubleDash: true},
					{Name: "cwd", ValueName: "dir", Summary: "Filter external sessions by workspace directory", DoubleDash: true, Value: dirValue},
					{Name: "unimported", Summary: "Omit sessions already imported into Mako", DoubleDash: true},
					{Name: "json", Summary: "Print JSON output", DoubleDash: true},
				},
				Args: []cliArgSpec{{Name: "agent[:profile]"}},
			},
			{
				Name:        "import",
				Summary:     "Import an external ACP session into Mako's session store",
				Interleaved: true,
				Flags: []cliFlagSpec{
					{Name: "profile", ValueName: "name", Summary: "Agent profile name", DoubleDash: true},
					{Name: "cwd", ValueName: "dir", Summary: "Workspace directory (auto-resolved via session/list when omitted)", DoubleDash: true, Value: dirValue},
					{Name: "add-dir", ValueName: "dir", Summary: "Additional workspace directory (repeatable)", DoubleDash: true, Value: dirValue},
					{Name: "title", ValueName: "title", Summary: "Custom session title override", DoubleDash: true},
					{Name: "attach", Summary: "Resume and attach to the imported session immediately", DoubleDash: true},
					{Name: "json", Summary: "Print JSON output", DoubleDash: true},
				},
				Args: []cliArgSpec{
					{Name: "agent[:profile]"},
					{Name: "acp-session-id"},
				},
			},
			{
				Name:        "install",
				Summary:     "Download and atomically install a SHA-256 verified ACP binary",
				Interleaved: true,
				Flags: []cliFlagSpec{
					{Name: "url", ValueName: "url", Summary: "HTTPS download URL for the binary or archive", DoubleDash: true},
					{Name: "sha256", ValueName: "hex", Summary: "Expected 64-character hex SHA-256 checksum", DoubleDash: true},
					{Name: "dir", ValueName: "dir", Summary: "Installation directory (default: <mako-config-dir>/bin)", DoubleDash: true, Value: dirValue},
					{
						Name:       "format",
						ValueName:  "format",
						Summary:    "Payload format: raw, tar.gz, or zip",
						DoubleDash: true,
						Value: valueSpec{
							Choices: []completionItem{
								{Value: "raw", Description: "Raw executable binary"},
								{Value: "tar.gz", Description: "Gzip-compressed tar archive"},
								{Value: "zip", Description: "ZIP archive"},
							},
						},
					},
					{Name: "configure", Summary: "Register or update the ACP agent in config.json", DoubleDash: true},
					{Name: "force", Summary: "Overwrite an existing or built-in agent entry when --configure is set", DoubleDash: true},
					{Name: "allow-insecure-http", Summary: "Permit plain http:// URLs for non-loopback mirrors", DoubleDash: true},
					{Name: "json", Summary: "Print JSON output", DoubleDash: true},
				},
				Args: []cliArgSpec{{Name: "name-or-preset", Value: valueSpec{Choices: acpPresetCompletionChoices()}}},
			},
		},
	},
	{
		Name:    "skill",
		Summary: "Manage Mako skills and startup hooks for external agents",
		Subcommands: []cliCommandSpec{
			{
				Name:        "status",
				Summary:     "Show external agent skill and hook status",
				Interleaved: true,
				Flags: []cliFlagSpec{
					{Name: "agent", ValueName: "name", Summary: "Target external agent", Repeatable: true, Value: valueSpec{Choices: skillExternalAgentChoices}},
					{Name: "json", Summary: "Print JSON output", DoubleDash: true},
				},
			},
			{
				Name:        "setup",
				Summary:     "Install or update Mako skills and startup hooks for external agents",
				Interleaved: true,
				Flags: []cliFlagSpec{
					{Name: "agent", ValueName: "name", Summary: "Target external agent", Repeatable: true, Value: valueSpec{Choices: skillExternalAgentChoices}},
					{Name: "all", Summary: "Install for all supported agents even when not detected", DoubleDash: true},
					{Name: "force", Summary: "Overwrite locally modified Mako skill or hook files", DoubleDash: true},
					{Name: "json", Summary: "Print JSON output", DoubleDash: true},
				},
			},
			{
				Name:        "remove",
				Aliases:     []string{"rm"},
				Summary:     "Remove Mako-managed external skills and startup hooks",
				Interleaved: true,
				Flags: []cliFlagSpec{
					{Name: "agent", ValueName: "name", Summary: "Target external agent", Repeatable: true, Value: valueSpec{Choices: skillExternalAgentChoices}},
					{Name: "force", Summary: "Also remove locally modified Mako skill or hook files", DoubleDash: true},
					{Name: "json", Summary: "Print JSON output", DoubleDash: true},
				},
			},
		},
	},
	{
		Name:    "whoami",
		Summary: "Show the active node, connection mode, session, and project context",
		Flags: []cliFlagSpec{
			{Name: "json", Summary: "Print JSON output", DoubleDash: true},
		},
	},
	{
		Name:        "doctor",
		Summary:     "Run health checks, inspect crashes, or export a redacted diagnostic bundle",
		Interleaved: true,
		Flags: []cliFlagSpec{
			{Name: "json", Summary: "Print JSON output", DoubleDash: true},
			{Name: "ssh", Summary: "Probe configured SSH hosts for reachability and remote makod parity", DoubleDash: true},
			{Name: "bundle", ValueName: "out.zip", Summary: "Write a secret-redacted diagnostic bundle .zip", DoubleDash: true, Value: fileValue},
			{Name: "anonymize", Summary: "Anonymize peer IDs, node names, hostnames, and $HOME paths", DoubleDash: true},
		},
	},
	{
		Name:    "keymap",
		Summary: "Inspect GUI keyboard shortcuts, multi-step sequences, modal modes, and conflicts",
		Flags:   keymapInspectFlags,
		Subcommands: []cliCommandSpec{
			{
				Name:    "list",
				Aliases: []string{"ls"},
				Summary: "Show resolved normal and modal bindings",
				Flags:   keymapInspectFlags,
			},
			{
				Name:    "inspect",
				Summary: "Show resolved normal and modal bindings",
				Flags:   keymapInspectFlags,
			},
			{
				Name:    "conflicts",
				Summary: "List exact-duplicate, prefix-shadowing, and validation issues",
				Flags: []cliFlagSpec{
					{Name: "config", ValueName: "path", Summary: "Path to gui.json", DoubleDash: true, Value: fileValue},
					{Name: "platform", ValueName: "os", Summary: "Platform modifier resolution (darwin, linux, windows)", DoubleDash: true, Value: valueSpec{Choices: keymapPlatformChoices}},
					{Name: "mode", ValueName: "name", Summary: "Filter to normal or a named modal key mode", DoubleDash: true},
					{Name: "json", Summary: "Print JSON output", DoubleDash: true},
				},
			},
			{
				Name:    "modes",
				Summary: "List configured named modal key modes",
				Flags: []cliFlagSpec{
					{Name: "config", ValueName: "path", Summary: "Path to gui.json", DoubleDash: true, Value: fileValue},
					{Name: "platform", ValueName: "os", Summary: "Platform modifier resolution (darwin, linux, windows)", DoubleDash: true, Value: valueSpec{Choices: keymapPlatformChoices}},
					{Name: "json", Summary: "Print JSON output", DoubleDash: true},
				},
			},
		},
	},
	{
		Name:    "completion",
		Summary: "Generate shell completion scripts",
		Args: []cliArgSpec{
			{
				Name:  "shell",
				Value: valueSpec{Choices: completionShellChoices},
			},
		},
	},
	{
		Name:    "daemon",
		Summary: "Manage the local background daemon",
		Flags: []cliFlagSpec{
			{Name: "json", Summary: "Print JSON output", DoubleDash: true},
		},
		Subcommands: []cliCommandSpec{
			{
				Name:    "status",
				Summary: "Show local daemon status, PID, socket, and log path",
				Flags: []cliFlagSpec{
					{Name: "json", Summary: "Print JSON output", DoubleDash: true},
				},
			},
			{Name: "start", Summary: "Start the local daemon in the background"},
			{
				Name:    "stop",
				Summary: "Stop the local daemon",
				Flags: []cliFlagSpec{
					{Name: "if-idle", Summary: "Stop only when no sessions or clients are active", DoubleDash: true},
					{Name: "kill-sessions", Summary: "Close running local sessions", DoubleDash: true},
					{Name: "force", Summary: "Force stop if graceful shutdown times out"},
					{Name: "json", Summary: "Print JSON output", DoubleDash: true},
				},
			},
			{
				Name:    "restart",
				Summary: "Restart the local daemon",
				Flags: []cliFlagSpec{
					{Name: "force", Summary: "Force stop before starting again"},
				},
			},
			{
				Name:    "logs",
				Summary: "Show or follow the local daemon log",
				Flags: []cliFlagSpec{
					{Name: "n", ValueName: "lines", Summary: "Number of log lines to show"},
					{Name: "f", Summary: "Follow new log lines"},
				},
			},
			{
				Name:    "install",
				Summary: "Install and enable makod as an OS service locally or over SSH",
				Flags: []cliFlagSpec{
					{Name: "ssh", ValueName: "host", Summary: "Target SSH host ID, name, or [user@]host", DoubleDash: true},
					{Name: "binary", ValueName: "path", Summary: "Path to makod executable", DoubleDash: true, Value: fileValue},
					{Name: "max-sessions", ValueName: "count", Summary: "Maximum concurrent active sessions", DoubleDash: true},
					{Name: "max-detached-log-bytes", ValueName: "bytes", Summary: "Maximum detached session output ring bytes", DoubleDash: true},
					{
						Name:       "windows-mode",
						ValueName:  "mode",
						Summary:    "Windows startup mechanism (auto, service, task)",
						DoubleDash: true,
						Value: valueSpec{
							Choices: []completionItem{
								{Value: "auto", Description: "Per-user logon Scheduled Task (default)"},
								{Value: "service", Description: "Windows Service via sc.exe (LocalService, protected binary path)"},
								{Value: "task", Description: "User logon Scheduled Task via schtasks.exe"},
							},
						},
					},
					{Name: "dry-run", Summary: "Preview service definition and commands without applying", DoubleDash: true},
					{Name: "json", Summary: "Print JSON output", DoubleDash: true},
				},
			},
			{
				Name:    "uninstall",
				Summary: "Disable and remove the makod OS service locally or over SSH",
				Flags: []cliFlagSpec{
					{Name: "ssh", ValueName: "host", Summary: "Target SSH host ID, name, or [user@]host", DoubleDash: true},
					{
						Name:       "windows-mode",
						ValueName:  "mode",
						Summary:    "Windows startup mechanism (auto, service, task)",
						DoubleDash: true,
						Value: valueSpec{
							Choices: []completionItem{
								{Value: "auto", Description: "Remove Windows Service and/or user logon task"},
								{Value: "service", Description: "Windows Service via sc.exe"},
								{Value: "task", Description: "User logon Scheduled Task via schtasks.exe"},
							},
						},
					},
					{Name: "dry-run", Summary: "Preview uninstall commands without executing", DoubleDash: true},
					{Name: "json", Summary: "Print JSON output", DoubleDash: true},
				},
			},
		},
	},
	{
		Name:    "projects",
		Summary: "List and configure workspace projects",
		Flags: []cliFlagSpec{
			{Name: "json", Summary: "Print JSON output", DoubleDash: true},
		},
		Subcommands: []cliCommandSpec{
			{
				Name:        "list",
				Summary:     "List workspace projects",
				Interleaved: true,
				Flags: []cliFlagSpec{
					{Name: "json", Summary: "Print JSON output", DoubleDash: true},
				},
			},
			{
				Name:        "ls",
				Summary:     "List workspace projects",
				Interleaved: true,
				Flags: []cliFlagSpec{
					{Name: "json", Summary: "Print JSON output", DoubleDash: true},
				},
			},
			{
				Name:        "add",
				Summary:     "Add a local folder or clone a Git URL as a project",
				Interleaved: true,
				Flags: []cliFlagSpec{
					{Name: "name", ValueName: "name", Summary: "Project display name"},
					{Name: "dir", ValueName: "path", Summary: "Base directory for Git clone", Value: dirValue},
					{Name: "folder", ValueName: "name", Summary: "Subfolder name for Git clone"},
					{Name: "space", ValueName: "space", Summary: "Target space ID or name"},
					{Name: "json", Summary: "Print JSON output", DoubleDash: true},
				},
				Args: []cliArgSpec{
					{Name: "path|git-url", Value: dirValue},
				},
			},
			{
				Name:    "dirs",
				Summary: "List or configure default project directories",
				Flags: []cliFlagSpec{
					{Name: "json", Summary: "Print JSON output", DoubleDash: true},
				},
				Subcommands: []cliCommandSpec{
					{
						Name:    "add",
						Summary: "Add default project directories",
						Args:    []cliArgSpec{{Name: "path", Value: dirValue, Variadic: true}},
					},
					{
						Name:    "remove",
						Aliases: []string{"rm"},
						Summary: "Remove a default project directory",
						Args:    []cliArgSpec{{Name: "path", Value: dirValue}},
					},
					{
						Name:    "default",
						Summary: "Set the default project directory",
						Args:    []cliArgSpec{{Name: "path", Value: dirValue}},
					},
				},
			},
		},
	},
	{
		Name:    "routines",
		Summary: "Manage scheduled and event-triggered agent routines",
		Subcommands: []cliCommandSpec{
			{Name: "list", Aliases: []string{"ls"}, Summary: "List configured routines"},
			{
				Name:    "add",
				Summary: "Add a scheduled or Forge-triggered routine",
				Flags: []cliFlagSpec{
					{Name: "name", ValueName: "name", Summary: "Routine name"},
					{Name: "project", ValueName: "dir", Summary: "Project directory", Value: dirValue},
					{Name: "agent", ValueName: "target", Summary: "Agent or agent:profile target"},
					{Name: "schedule", ValueName: "cron", Summary: "Cron schedule expression"},
					{
						Name:      "trigger",
						ValueName: "event",
						Summary:   "Trigger event name",
						Value: valueSpec{
							Choices: []completionItem{
								{Value: "cron", Description: "Scheduled cron trigger"},
								{Value: "forge_pr_opened", Description: "Forge pull request opened trigger"},
								{Value: "forge_ci_failed", Description: "Forge CI failed trigger"},
							},
						},
					},
					{Name: "prompt", ValueName: "text", Summary: "Prompt text"},
					{Name: "worktree", Summary: "Run in a new git worktree"},
					{Name: "branch-prefix", ValueName: "prefix", Summary: "Branch prefix for worktree runs"},
					{Name: "disabled", Summary: "Create the routine disabled"},
					{Name: "allow-external", Summary: "Allow triggers from external forks"},
					{Name: "max-concurrent", ValueName: "count", Summary: "Maximum concurrent runs"},
					{Name: "max-per-poll", ValueName: "count", Summary: "Maximum runs per poll"},
					{Name: "cooldown", ValueName: "duration", Summary: "Cooldown duration"},
				},
			},
			{Name: "remove", Aliases: []string{"rm"}, Summary: "Remove a routine", Args: []cliArgSpec{{Name: "id|name"}}},
			{Name: "enable", Summary: "Enable a routine", Args: []cliArgSpec{{Name: "id|name"}}},
			{Name: "disable", Summary: "Disable a routine", Args: []cliArgSpec{{Name: "id|name"}}},
			{Name: "run", Summary: "Run a routine immediately", Args: []cliArgSpec{{Name: "id|name"}}},
			{
				Name:    "history",
				Summary: "Show recent routine runs",
				Flags: []cliFlagSpec{
					{Name: "limit", ValueName: "count", Summary: "Maximum runs to show"},
				},
			},
		},
	},
	{
		Name:    "ssh",
		Summary: "Manage remote SSH hosts",
		Subcommands: []cliCommandSpec{
			{Name: "list", Aliases: []string{"ls"}, Summary: "List configured SSH hosts"},
			{
				Name:    "add",
				Summary: "Add a remote SSH host",
				Flags: []cliFlagSpec{
					{Name: "name", ValueName: "name", Summary: "Display name"},
					{Name: "user", ValueName: "user", Summary: "SSH username"},
					{Name: "port", ValueName: "port", Summary: "SSH port"},
					{Name: "key", ValueName: "path", Summary: "SSH identity file", Value: fileValue},
					{Name: "jump", ValueName: "host", Summary: "SSH jump host"},
					{Name: "dir", ValueName: "path", Summary: "Default remote directory"},
					{
						Name:      "mode",
						ValueName: "mode",
						Summary:   "Connection mode (auto, daemon, direct)",
						Value: valueSpec{
							Choices: []completionItem{
								{Value: "auto", Description: "Prefer remote makod and fall back to direct SSH"},
								{Value: "daemon", Description: "Connect to remote makod"},
								{Value: "direct", Description: "Direct SSH without remote makod"},
							},
						},
					},
					{Name: "remote-binary", ValueName: "path", Summary: "Path to makod on the remote host"},
				},
				Args: []cliArgSpec{{Name: "host"}},
			},
			{Name: "remove", Aliases: []string{"rm"}, Summary: "Remove a configured SSH host", Args: []cliArgSpec{{Name: "id-or-name"}}},
			{Name: "enable", Summary: "Enable an SSH host", Args: []cliArgSpec{{Name: "id-or-name"}}},
			{Name: "disable", Summary: "Disable an SSH host", Args: []cliArgSpec{{Name: "id-or-name"}}},
			{Name: "test", Summary: "Test SSH host connectivity and installed agents", Args: []cliArgSpec{{Name: "id-or-name|host"}}},
			{
				Name:    "install",
				Summary: "Install or update makod on a remote SSH host",
				Flags: []cliFlagSpec{
					{Name: "binary", ValueName: "path", Summary: "Local makod binary path", Value: fileValue},
					{Name: "dest", ValueName: "path", Summary: "Remote installation path"},
				},
				Args: []cliArgSpec{{Name: "id-or-name|host"}},
			},
			{Name: "discover", Summary: "List concrete Host aliases from SSH config"},
		},
	},
	{
		Name:    "terminfo",
		Summary: "Manage Ghostty xterm-ghostty terminfo and OpenSSH fallback guard",
		Flags: []cliFlagSpec{
			{Name: "ssh-config", ValueName: "path", Summary: "OpenSSH client config path", DoubleDash: true, Value: fileValue},
			{Name: "terminfo-dir", ValueName: "dir", Summary: "Local terminfo directory", DoubleDash: true, Value: dirValue},
			{Name: "json", Summary: "Print JSON output", DoubleDash: true},
		},
		Subcommands: []cliCommandSpec{
			{
				Name:        "status",
				Summary:     "Report local terminfo availability, SSH guard status, and registered hosts",
				Interleaved: true,
				Flags: []cliFlagSpec{
					{Name: "ssh-config", ValueName: "path", Summary: "OpenSSH client config path", DoubleDash: true, Value: fileValue},
					{Name: "terminfo-dir", ValueName: "dir", Summary: "Local terminfo directory", DoubleDash: true, Value: dirValue},
					{Name: "json", Summary: "Print JSON output", DoubleDash: true},
				},
			},
			{
				Name:        "setup",
				Summary:     "Install xterm-ghostty locally and configure the OpenSSH fallback guard",
				Interleaved: true,
				Flags: []cliFlagSpec{
					{Name: "ssh-config", ValueName: "path", Summary: "OpenSSH client config path", DoubleDash: true, Value: fileValue},
					{Name: "terminfo-dir", ValueName: "dir", Summary: "Local terminfo directory", DoubleDash: true, Value: dirValue},
					{Name: "dry-run", Summary: "Preview changes without compiling or writing files", DoubleDash: true},
					{Name: "json", Summary: "Print JSON output", DoubleDash: true},
				},
			},
			{
				Name:        "remove",
				Aliases:     []string{"rm"},
				Summary:     "Remove the managed OpenSSH terminfo fallback guard",
				Interleaved: true,
				Flags: []cliFlagSpec{
					{Name: "ssh-config", ValueName: "path", Summary: "OpenSSH client config path", DoubleDash: true, Value: fileValue},
					{Name: "json", Summary: "Print JSON output", DoubleDash: true},
				},
			},
			{
				Name:    "host",
				Summary: "Install terminfo on remote SSH hosts and manage registered guard hosts",
				Subcommands: []cliCommandSpec{
					{
						Name:        "install",
						Summary:     "Compile xterm-ghostty on remote host(s) over SSH and register in local guard",
						Interleaved: true,
						Flags: []cliFlagSpec{
							{Name: "ssh-config", ValueName: "path", Summary: "OpenSSH client config path", DoubleDash: true, Value: fileValue},
							{Name: "port", ValueName: "port", Summary: "SSH port", DoubleDash: true},
							{Name: "identity", ValueName: "key", Summary: "SSH identity file", DoubleDash: true, Value: fileValue},
							{Name: "json", Summary: "Print JSON output", DoubleDash: true},
						},
						Args: []cliArgSpec{{Name: "host", Variadic: true}},
					},
					{
						Name:        "list",
						Aliases:     []string{"ls"},
						Summary:     "List remote hosts registered in the SSH fallback guard",
						Interleaved: true,
						Flags: []cliFlagSpec{
							{Name: "ssh-config", ValueName: "path", Summary: "OpenSSH client config path", DoubleDash: true, Value: fileValue},
							{Name: "json", Summary: "Print JSON output", DoubleDash: true},
						},
					},
					{
						Name:        "remove",
						Aliases:     []string{"rm"},
						Summary:     "Unregister remote host(s) from the SSH fallback guard",
						Interleaved: true,
						Flags: []cliFlagSpec{
							{Name: "ssh-config", ValueName: "path", Summary: "OpenSSH client config path", DoubleDash: true, Value: fileValue},
							{Name: "json", Summary: "Print JSON output", DoubleDash: true},
						},
						Args: []cliArgSpec{{Name: "host", Variadic: true}},
					},
				},
			},
		},
	},
	{Name: "devices", Summary: "List devices attached to every node"},
	{Name: "borrow", Summary: "Borrow a device from another node", Args: []cliArgSpec{{Name: "device"}}},
	{Name: "return", Summary: "Return a borrowed device", Args: []cliArgSpec{{Name: "device"}}},
	{Name: "leases", Summary: "List borrowed device leases"},
	{Name: "access", Summary: "Show node keys, access requests, and trusted keys"},
	{Name: "request", Summary: "Request access to another node", Args: []cliArgSpec{{Name: "node"}, {Name: "note"}}},
	{
		Name:        "allow",
		Summary:     "Allow a node access request",
		Interleaved: true,
		Flags: []cliFlagSpec{
			{Name: "owner", Summary: "Trust the SSH key vouching for the node"},
		},
		Args: []cliArgSpec{{Name: "node"}, {Name: "note"}},
	},
	{Name: "deny", Summary: "Deny a node access request", Args: []cliArgSpec{{Name: "node"}}},
	{Name: "pair", Summary: "Show a pairing QR code and link"},
	{Name: "join", Summary: "Join a node with a pairing link", Args: []cliArgSpec{{Name: "link"}, {Name: "note"}}},
	{Name: "trust", Summary: "Trust a node public key", Args: []cliArgSpec{{Name: "public-key"}}},
	{Name: "revoke", Summary: "Revoke a trusted key fingerprint", Args: []cliArgSpec{{Name: "fingerprint"}}},
	{
		Name:    "repo-trust",
		Summary: "Manage trusted repository command files",
		Subcommands: []cliCommandSpec{
			{Name: "list", Summary: "List trusted command files"},
			{Name: "show", Summary: "Show a command file and its trust state", Args: []cliArgSpec{{Name: "file", Value: fileValue}}},
			{Name: "allow", Summary: "Review and trust a command file", Args: []cliArgSpec{{Name: "file", Value: fileValue}}},
			{Name: "revoke", Summary: "Revoke trust for a file or repository", Args: []cliArgSpec{{Name: "file|repo", Value: fileValue}}},
		},
	},
	{
		Name:    "secrets",
		Summary: "Manage secrets in the system keychain",
		Subcommands: []cliCommandSpec{
			{Name: "set", Summary: "Store a secret in the system keychain", Args: []cliArgSpec{{Name: "service"}, {Name: "account"}}},
			{Name: "rm", Summary: "Remove a stored secret", Args: []cliArgSpec{{Name: "service"}, {Name: "account"}}},
			{Name: "list", Aliases: []string{"ls"}, Summary: "List stored secret references"},
			{Name: "approve", Summary: "Approve commands synced from a peer"},
		},
	},
	{
		Name:    "meta",
		Summary: "Manage, validate, run, and migrate Meta Prompts (v2)",
		Subcommands: []cliCommandSpec{
			{
				Name:        "list",
				Aliases:     []string{"ls"},
				Summary:     "List resolved meta prompts",
				Interleaved: true,
				Flags: []cliFlagSpec{
					{Name: "project", ValueName: "dir", Summary: "Project directory", DoubleDash: true, Value: dirValue},
					{Name: "all", Summary: "Include shadowed meta prompts", DoubleDash: true},
					{Name: "json", Summary: "Print JSON output", DoubleDash: true},
				},
			},
			{
				Name:        "show",
				Summary:     "Show metadata, trust status, and source of a meta prompt",
				Interleaved: true,
				Flags: []cliFlagSpec{
					{Name: "project", ValueName: "dir", Summary: "Project directory", DoubleDash: true, Value: dirValue},
					{Name: "json", Summary: "Print JSON output", DoubleDash: true},
				},
				Args: []cliArgSpec{{Name: "name"}},
			},
			{
				Name:        "check",
				Summary:     "Validate meta prompts (front matter, syntax, and QuickJS)",
				Interleaved: true,
				Flags: []cliFlagSpec{
					{Name: "project", ValueName: "dir", Summary: "Project directory", DoubleDash: true, Value: dirValue},
					{Name: "json", Summary: "Print JSON output", DoubleDash: true},
				},
				Args: []cliArgSpec{{Name: "name-or-file", Value: fileValue, Variadic: true}},
			},
			{
				Name:        "run",
				Summary:     "Run a meta prompt and print the rendered output",
				Interleaved: true,
				Flags: []cliFlagSpec{
					{Name: "dry-run", Summary: "Run read-only calls and stub side-effectful host calls", DoubleDash: true},
					{Name: "project", ValueName: "dir", Summary: "Project directory", DoubleDash: true, Value: dirValue},
					{Name: "session", ValueName: "id", Summary: "Session ID context", DoubleDash: true},
					{Name: "json", Summary: "Print JSON output", DoubleDash: true},
				},
				Args: []cliArgSpec{
					{Name: "name"},
					{Name: "args", Variadic: true},
				},
			},
			{
				Name:        "migrate",
				Summary:     "Migrate legacy v1 prompt templates to Meta Prompts v2",
				Interleaved: true,
				Flags: []cliFlagSpec{
					{Name: "dry-run", Summary: "Preview migration without writing files", DoubleDash: true},
					{Name: "force", Summary: "Overwrite existing v2 user meta prompts", DoubleDash: true},
					{Name: "with-agent", ValueName: "agent[:profile]", Summary: "Rewrite remaining items with an agent", DoubleDash: true},
					{Name: "yes", Summary: "Skip confirmation prompt before invoking the agent", DoubleDash: true},
					{Name: "json", Summary: "Print JSON output", DoubleDash: true},
				},
			},
		},
	},
	{
		Name:    "plugins",
		Summary: "Manage and publish Mako plugins",
		Flags: []cliFlagSpec{
			{Name: "json", Summary: "Print JSON output", DoubleDash: true},
		},
		Subcommands: []cliCommandSpec{
			{
				Name:        "inspect",
				Summary:     "Show plugin state, subscriptions, watchers, and jobs",
				Interleaved: true,
				Flags: []cliFlagSpec{
					{Name: "json", Summary: "Print JSON output", DoubleDash: true},
				},
				Args: []cliArgSpec{{Name: "id"}},
			},
			{
				Name:    "init",
				Summary: "Scaffold a starter plugin folder",
				Args: []cliArgSpec{
					{Name: "id"},
					{Name: "dir", Value: dirValue},
				},
			},
			{Name: "grant", Summary: "Approve requested plugin permissions", Args: []cliArgSpec{{Name: "id"}}},
			{Name: "deny", Summary: "Deny requested plugin permissions and stop it", Args: []cliArgSpec{{Name: "id"}}},
			{Name: "enable", Summary: "Enable a plugin", Args: []cliArgSpec{{Name: "id"}}},
			{Name: "disable", Summary: "Disable a plugin", Args: []cliArgSpec{{Name: "id"}}},
			{Name: "reload", Summary: "Reload a plugin", Args: []cliArgSpec{{Name: "id"}}},
			{
				Name:        "run",
				Summary:     "Run a plugin command",
				Interleaved: true,
				Flags: []cliFlagSpec{
					{Name: "scope", ValueName: "scope", Summary: "Command scope", DoubleDash: true},
				},
				Args: []cliArgSpec{{Name: "id"}, {Name: "command"}},
			},
			{Name: "tools", Summary: "List tools contributed by plugins", Args: []cliArgSpec{{Name: "id"}}},
			{
				Name:        "migrate",
				Summary:     "List legacy api = 1 plugins or start an agent migration session",
				Interleaved: true,
				Flags: []cliFlagSpec{
					{Name: "with-agent", ValueName: "agent[:profile]", Summary: "Start an agent session running //migrate kind=plugin", DoubleDash: true},
					{Name: "json", Summary: "Print JSON output", DoubleDash: true},
				},
				Args: []cliArgSpec{{Name: "id"}},
			},
			{
				Name:        "set",
				Summary:     "Set or unset a plugin setting",
				Interleaved: true,
				Flags: []cliFlagSpec{
					{Name: "scope", ValueName: "scope", Summary: "Setting scope", DoubleDash: true},
				},
				Args: []cliArgSpec{{Name: "id"}, {Name: "key"}, {Name: "value"}},
			},
			{
				Name:    "allow-agent",
				Summary: "Allow a plugin to start agents",
				Args: []cliArgSpec{
					{Name: "id"},
					{
						Name: "policy",
						Value: valueSpec{
							Choices: []completionItem{
								{Value: "once", Description: "Allow this agent start request once"},
								{Value: "always", Description: "Always allow this plugin to start agents"},
							},
						},
					},
				},
			},
			{Name: "deny-agent", Summary: "Refuse a plugin agent start request", Args: []cliArgSpec{{Name: "id"}}},
			{Name: "forget-agents", Summary: "Reset saved agent start approvals", Args: []cliArgSpec{{Name: "id"}}},
			{Name: "search", Summary: "Search plugin registries", Args: []cliArgSpec{{Name: "query", Variadic: true}}},
			{
				Name:        "install",
				Summary:     "Install a plugin from a registry",
				Interleaved: true,
				Flags: []cliFlagSpec{
					{Name: "registry", ValueName: "url", Summary: "Registry URL"},
				},
				Args: []cliArgSpec{{Name: "id"}},
			},
			{
				Name:        "update",
				Summary:     "Update an installed plugin",
				Interleaved: true,
				Flags: []cliFlagSpec{
					{Name: "registry", ValueName: "url", Summary: "Registry URL"},
				},
				Args: []cliArgSpec{{Name: "id"}},
			},
			{
				Name:        "remove",
				Summary:     "Remove an installed plugin",
				Interleaved: true,
				Flags: []cliFlagSpec{
					{Name: "registry", ValueName: "url", Summary: "Registry URL"},
				},
				Args: []cliArgSpec{{Name: "id"}},
			},
			{
				Name:    "registries",
				Summary: "List or modify plugin registries",
				Subcommands: []cliCommandSpec{
					{Name: "add", Summary: "Add a registry URL", Args: []cliArgSpec{{Name: "url"}}},
					{Name: "remove", Summary: "Remove a registry URL", Args: []cliArgSpec{{Name: "url"}}},
					{Name: "refresh", Summary: "Refresh registry indexes"},
				},
			},
			{
				Name:    "keygen",
				Summary: "Generate a publisher signing key",
				Args:    []cliArgSpec{{Name: "key-file", Value: fileValue}},
			},
			{
				Name:        "pack",
				Summary:     "Pack and sign a plugin folder",
				Interleaved: true,
				Flags: []cliFlagSpec{
					{Name: "key", ValueName: "file", Summary: "Private key file", Value: fileValue},
					{Name: "o", ValueName: "file", Summary: "Output package path", Value: fileValue},
				},
				Args: []cliArgSpec{{Name: "folder", Value: dirValue}},
			},
			{
				Name:        "sign",
				Summary:     "Sign a plugin package",
				Interleaved: true,
				Flags: []cliFlagSpec{
					{Name: "key", ValueName: "file", Summary: "Private key file", Value: fileValue},
					{Name: "o", ValueName: "file", Summary: "Output package path", Value: fileValue},
				},
				Args: []cliArgSpec{{Name: "package", Value: fileValue}},
			},
			{
				Name:        "verify",
				Summary:     "Verify a plugin package signature",
				Interleaved: true,
				Flags: []cliFlagSpec{
					{Name: "key", ValueName: "key", Summary: "Public key or file", Value: fileValue},
				},
				Args: []cliArgSpec{{Name: "package", Value: fileValue}},
			},
			{
				Name:        "index",
				Summary:     "Add a package to a registry index",
				Interleaved: true,
				Flags: []cliFlagSpec{
					{Name: "url", ValueName: "url", Summary: "Package download URL"},
					{Name: "name", ValueName: "name", Summary: "Plugin display name"},
					{Name: "description", ValueName: "text", Summary: "Short plugin description"},
					{Name: "homepage", ValueName: "url", Summary: "Plugin homepage URL"},
					{Name: "registry-name", ValueName: "name", Summary: "Registry name for a new index"},
				},
				Args: []cliArgSpec{
					{Name: "registry-folder", Value: dirValue},
					{Name: "package", Value: fileValue},
				},
			},
		},
	},
	{
		Name:    "api",
		Summary: "Inspect and invoke live daemon RPC methods",
		Subcommands: []cliCommandSpec{
			{
				Name:        "list",
				Aliases:     []string{"ls"},
				Summary:     "List daemon RPC methods, min revisions, and live support",
				Interleaved: true,
				Flags: []cliFlagSpec{
					{Name: "json", Summary: "Print JSON output", DoubleDash: true},
					{Name: "offline", Summary: "Inspect built-in schema catalog without connecting to makod", DoubleDash: true},
					{Name: "filter", ValueName: "substr", Summary: "Filter methods by substring", DoubleDash: true},
				},
			},
			{
				Name:        "describe",
				Aliases:     []string{"desc", "show"},
				Summary:     "Show request/response schemas, enums, and a call example",
				Interleaved: true,
				Flags: []cliFlagSpec{
					{Name: "json", Summary: "Print JSON output", DoubleDash: true},
					{Name: "offline", Summary: "Describe method without connecting to makod", DoubleDash: true},
				},
				Args: []cliArgSpec{
					{Name: "method", Value: valueSpec{Choices: apiMethodChoices}},
				},
			},
			{
				Name:        "call",
				Aliases:     []string{"invoke"},
				Summary:     "Invoke a daemon RPC directly with JSON",
				Interleaved: true,
				Flags: []cliFlagSpec{
					{Name: "node", ValueName: "node", Summary: "Target node ID or name", DoubleDash: true},
					{Name: "stream", Summary: "Read multi-frame NDJSON responses", DoubleDash: true},
					{Name: "limit", ValueName: "n", Summary: "Stop streaming after N response frames", DoubleDash: true},
					{Name: "timeout", ValueName: "dur", Summary: "Request timeout (e.g. 10s)", DoubleDash: true},
				},
				Args: []cliArgSpec{
					{Name: "method", Value: valueSpec{Choices: apiMethodChoices}},
					{Name: "json-body"},
				},
			},
		},
	},
	{
		Name:    "client",
		Summary: "List connected UI clients and trigger opt-in remote actions",
		Subcommands: []cliCommandSpec{
			{
				Name:        "list",
				Aliases:     []string{"ls"},
				Summary:     "List UI clients connected to the daemon",
				Interleaved: true,
				Flags: []cliFlagSpec{
					{Name: "json", Summary: "Print JSON output", DoubleDash: true},
				},
			},
			{
				Name:        "action",
				Aliases:     []string{"act"},
				Summary:     "Trigger an opt-in UI action on a connected desktop client",
				Interleaved: true,
				Flags: []cliFlagSpec{
					{Name: "client", ValueName: "id|name", Summary: "Target client ID or name", DoubleDash: true},
					{Name: "json", Summary: "Print JSON output", DoubleDash: true},
				},
				Args: []cliArgSpec{
					{Name: "action", Value: valueSpec{Choices: clientActionChoices}},
					{Name: "args", Variadic: true},
				},
			},
		},
	},
	{
		Name:    "action",
		Summary: "List or run lightweight QuickJS custom actions from actions.js",
		Flags: []cliFlagSpec{
			{Name: "reload", Summary: "Re-read actions.js from disk before listing", DoubleDash: true},
			{Name: "json", Summary: "Print JSON output", DoubleDash: true},
		},
		Subcommands: []cliCommandSpec{
			{
				Name:        "list",
				Aliases:     []string{"ls"},
				Summary:     "List registered custom actions",
				Interleaved: true,
				Flags: []cliFlagSpec{
					{Name: "reload", Summary: "Re-read actions.js from disk before listing", DoubleDash: true},
					{Name: "json", Summary: "Print JSON output", DoubleDash: true},
				},
			},
			{
				Name:        "run",
				Summary:     "Run a custom action",
				Interleaved: true,
				Flags: []cliFlagSpec{
					{Name: "input", ValueName: "val", Summary: "Pre-supplied answer for interactive prompts", DoubleDash: true, Repeatable: true},
					{Name: "project", ValueName: "dir", Summary: "Project directory", DoubleDash: true, Value: dirValue},
					{Name: "session", ValueName: "id", Summary: "Session ID context", DoubleDash: true},
					{Name: "json", Summary: "Print JSON output", DoubleDash: true},
				},
				Args: []cliArgSpec{
					{Name: "id"},
					{Name: "args", Variadic: true},
				},
			},
		},
	},
	{
		Name:    "config",
		Summary: "Validate Mako configuration files",
		Subcommands: []cliCommandSpec{
			{
				Name:        "check",
				Summary:     "Validate config.json, gui.json, and actions.js before reloading",
				Interleaved: true,
				Flags: []cliFlagSpec{
					{Name: "json", Summary: "Print JSON output", DoubleDash: true},
				},
			},
		},
	},
}

func completionCmd(args []string, stdout io.Writer) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		_, err := io.WriteString(stdout, completionCmdUsage)
		return err
	}
	if len(args) > 1 {
		return fmt.Errorf("completion takes one shell name (%s)", strings.Join(completionShells, ", "))
	}
	script, err := renderCompletion(args[0])
	if err != nil {
		return err
	}
	_, err = io.WriteString(stdout, script)
	return err
}

// completeCmd handles the hidden `mako __complete -cur=<cur> -- <prev_words...>`
// command used by every shell completion shim. It performs no disk or network I/O.
func completeCmd(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("__complete", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	cur := fs.String("cur", "", "current word being completed")
	if err := fs.Parse(args); err != nil {
		return err
	}
	res := complete(fs.Args(), *cur)
	return writeCompletionResult(stdout, res)
}

func writeCompletionResult(w io.Writer, res completionResult) error {
	dir := effectiveDirective(res.Directive)
	if _, err := fmt.Fprintln(w, dir); err != nil {
		return err
	}
	for _, it := range res.Items {
		val := sanitizeCompletionField(it.Value)
		if val == "" {
			continue
		}
		desc := sanitizeCompletionField(it.Description)
		if _, err := fmt.Fprintf(w, "%s\t%s\n", val, desc); err != nil {
			return err
		}
	}
	return nil
}

func sanitizeCompletionField(s string) string {
	if s == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch {
		case r == '\t' || r == '\n' || r == '\r':
			b.WriteByte(' ')
		case r < 0x20 || r == 0x7f:
			continue
		default:
			b.WriteRune(r)
		}
	}
	return strings.TrimSpace(b.String())
}

func effectiveDirective(d completionDirective) completionDirective {
	switch d {
	case directiveFiles, directiveDirs, directiveInlineFiles, directiveInlineDirs:
		return d
	default:
		return directiveNone
	}
}

func normalizeCompletionResult(res completionResult) completionResult {
	res.Directive = effectiveDirective(res.Directive)
	if len(res.Items) == 0 {
		res.Items = nil
		return res
	}
	cleaned := make([]completionItem, 0, len(res.Items))
	for _, it := range res.Items {
		val := sanitizeCompletionField(it.Value)
		if val == "" {
			continue
		}
		cleaned = append(cleaned, completionItem{
			Value:       val,
			Description: sanitizeCompletionField(it.Description),
		})
	}
	slices.SortFunc(cleaned, func(a, b completionItem) int {
		return cmp.Compare(a.Value, b.Value)
	})
	deduped := cleaned[:0]
	for _, it := range cleaned {
		if len(deduped) > 0 && deduped[len(deduped)-1].Value == it.Value {
			continue
		}
		deduped = append(deduped, it)
	}
	res.Items = deduped
	return res
}

// complete computes shell completion candidates and file/dir directives for
// `mako <prev...> <cur>` using Go's flag parsing rules.
func complete(prev []string, cur string) completionResult {
	// Phase 1: parse global flags before the first positional command token,
	// matching Go's flag.Parse() in main().
	usedGlobal := make(map[string]bool)
	afterDoubleDash := false
	idx := 0
	var cmd *cliCommandSpec
	unknownTop := false

	for idx < len(prev) {
		tok := prev[idx]
		if tok == "--" {
			afterDoubleDash = true
			idx++
			break
		}
		if isFlagToken(tok) {
			name, _, hasEq := parseFlagToken(tok)
			if f := findFlag(cliGlobalFlags, name); f != nil {
				usedGlobal[f.Name] = true
				if f.ValueName != "" && !hasEq {
					if idx+1 == len(prev) {
						return completeValue(f.Value, cur, "")
					}
					idx += 2
					continue
				}
			}
			idx++
			continue
		}
		cmd = findCommand(cliCommandCatalog, tok)
		if cmd == nil {
			unknownTop = true
		}
		idx++
		break
	}

	if afterDoubleDash && idx < len(prev) {
		cmd = findCommand(cliCommandCatalog, prev[idx])
		if cmd == nil {
			unknownTop = true
		}
		idx++
	}

	if cmd == nil {
		if unknownTop {
			return completionResult{Directive: directiveNone}
		}
		if !afterDoubleDash && strings.HasPrefix(cur, "-") {
			return completeFlags(cliGlobalFlags, usedGlobal, cur)
		}
		return completeCommands(cliCommandCatalog, cur)
	}

	// Phase 2: descend into subcommands and parse command-scoped flags and
	// positional arguments.
	spec := cmd
	usedFlags := make(map[string]bool)
	posCount := 0
	flagParsingStopped := false
	rest := prev[idx:]

	for i := 0; i < len(rest); {
		tok := rest[i]
		if !flagParsingStopped && tok == "--" {
			flagParsingStopped = true
			i++
			continue
		}
		if !flagParsingStopped && (posCount == 0 || spec.Interleaved) && isFlagToken(tok) {
			name, _, hasEq := parseFlagToken(tok)
			if f := findFlag(spec.Flags, name); f != nil {
				usedFlags[f.Name] = true
				if f.ValueName != "" && !hasEq {
					if i+1 == len(rest) {
						return completeValue(f.Value, cur, "")
					}
					i += 2
					continue
				}
			}
			i++
			continue
		}
		if posCount == 0 && len(usedFlags) == 0 && len(spec.Subcommands) > 0 {
			if sub := findCommand(spec.Subcommands, tok); sub != nil {
				spec = sub
				usedFlags = make(map[string]bool)
				posCount = 0
				flagParsingStopped = false
				i++
				continue
			}
			// Unknown subcommand under a pure command group: do not fall through.
			posCount++
			if len(spec.Args) == 0 || !spec.Interleaved {
				flagParsingStopped = true
			}
			i++
			continue
		}
		posCount++
		if !spec.Interleaved {
			flagParsingStopped = true
		}
		i++
	}

	// Completing a flag for the current command/subcommand.
	if !flagParsingStopped && (posCount == 0 || spec.Interleaved) && strings.HasPrefix(cur, "-") {
		return completeFlags(spec.Flags, usedFlags, cur)
	}

	// Completing a subcommand name.
	if posCount == 0 && len(usedFlags) == 0 && len(spec.Subcommands) > 0 {
		return completeCommands(spec.Subcommands, cur)
	}

	// Completing a positional argument.
	if len(spec.Args) > 0 {
		var arg *cliArgSpec
		if posCount < len(spec.Args) {
			arg = &spec.Args[posCount]
		} else if last := &spec.Args[len(spec.Args)-1]; last.Variadic {
			arg = last
		}
		if arg != nil {
			return completeValue(arg.Value, cur, "")
		}
		return completionResult{Directive: directiveNone}
	}

	// Flag-only commands (no subcommands, no positional args): suggest remaining
	// flags when cur is empty and flag parsing is still active.
	if !flagParsingStopped && posCount == 0 && cur == "" && len(spec.Flags) > 0 {
		return completeFlags(spec.Flags, usedFlags, "")
	}

	return completionResult{Directive: directiveNone}
}

func isFlagToken(tok string) bool {
	return len(tok) > 1 && tok[0] == '-' && tok != "--"
}

func parseFlagToken(tok string) (name, val string, hasEq bool) {
	s := strings.TrimPrefix(tok, "-")
	s = strings.TrimPrefix(s, "-")
	name, val, hasEq = strings.Cut(s, "=")
	return name, val, hasEq
}

func findFlag(flags []cliFlagSpec, name string) *cliFlagSpec {
	if name == "" {
		return nil
	}
	for i := range flags {
		if flags[i].Name == name {
			return &flags[i]
		}
	}
	return nil
}

func findCommand(cmds []cliCommandSpec, tok string) *cliCommandSpec {
	for i := range cmds {
		if cmds[i].Name == tok || slices.Contains(cmds[i].Aliases, tok) {
			return &cmds[i]
		}
	}
	return nil
}

func completeCommands(cmds []cliCommandSpec, cur string) completionResult {
	items := make([]completionItem, 0, len(cmds))
	for _, c := range cmds {
		if strings.HasPrefix(c.Name, cur) {
			items = append(items, completionItem{Value: c.Name, Description: c.Summary})
		}
	}
	return normalizeCompletionResult(completionResult{
		Directive: directiveNone,
		Items:     items,
	})
}

func completeFlags(flags []cliFlagSpec, used map[string]bool, cur string) completionResult {
	// Inline value completion: -flag=val or --flag=val.
	if eq := strings.IndexByte(cur, '='); eq >= 0 {
		prefix := cur[:eq+1]
		name, val, _ := parseFlagToken(cur)
		f := findFlag(flags, name)
		if f == nil || (used[f.Name] && !f.Repeatable) || f.ValueName == "" {
			return completionResult{Directive: directiveNone}
		}
		return completeValue(f.Value, val, prefix)
	}

	doubleDashCur := strings.HasPrefix(cur, "--")
	items := make([]completionItem, 0, len(flags))
	for _, f := range flags {
		if used[f.Name] && !f.Repeatable {
			continue
		}
		var cand string
		switch {
		case doubleDashCur:
			cand = "--" + f.Name
		case cur == "" || cur == "-":
			cand = flagToken(f)
		case strings.HasPrefix(flagToken(f), cur):
			cand = flagToken(f)
		case f.DoubleDash && strings.HasPrefix("-"+f.Name, cur):
			cand = "-" + f.Name
		default:
			continue
		}
		if strings.HasPrefix(cand, cur) {
			items = append(items, completionItem{Value: cand, Description: f.Summary})
		}
	}
	return normalizeCompletionResult(completionResult{
		Directive: directiveNone,
		Items:     items,
	})
}

func completeValue(v valueSpec, cur, valuePrefix string) completionResult {
	if len(v.Choices) == 0 {
		directive := effectiveDirective(v.Directive)
		if valuePrefix != "" {
			switch directive {
			case directiveFiles:
				directive = directiveInlineFiles
			case directiveDirs:
				directive = directiveInlineDirs
			}
		}
		return completionResult{Directive: directive}
	}
	items := make([]completionItem, 0, len(v.Choices))
	for _, ch := range v.Choices {
		if strings.HasPrefix(ch.Value, cur) {
			items = append(items, completionItem{
				Value:       valuePrefix + ch.Value,
				Description: ch.Description,
			})
		}
	}
	return normalizeCompletionResult(completionResult{
		Directive: effectiveDirective(v.Directive),
		Items:     items,
	})
}

func normalizeCompletionShell(shell string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(shell)) {
	case "bash":
		return "bash", true
	case "zsh":
		return "zsh", true
	case "fish":
		return "fish", true
	case "powershell", "pwsh", "ps":
		return "powershell", true
	case "nushell", "nu":
		return "nushell", true
	default:
		return "", false
	}
}

func renderCompletion(shell string) (string, error) {
	norm, ok := normalizeCompletionShell(shell)
	if !ok {
		return "", fmt.Errorf("unsupported shell %q (supported: %s)", shell, strings.Join(completionShells, ", "))
	}
	switch norm {
	case "bash":
		return renderBashCompletion(), nil
	case "zsh":
		return renderZshCompletion(), nil
	case "fish":
		return renderFishCompletion(), nil
	case "powershell":
		return renderPowerShellCompletion(), nil
	case "nushell":
		return renderNushellCompletion(), nil
	default:
		return "", fmt.Errorf("unsupported shell %q", shell)
	}
}

func flagToken(f cliFlagSpec) string {
	if f.DoubleDash {
		return "--" + f.Name
	}
	return "-" + f.Name
}

func commandNames(cmds []cliCommandSpec) []string {
	out := make([]string, 0, len(cmds))
	for _, c := range cmds {
		out = append(out, c.Name)
	}
	return out
}

func renderBashCompletion() string {
	return `# bash completion for mako (generated by ` + "`mako completion bash`" + `)
_mako_completions() {
  local i w cur ltrim out directive line val bin glue_next last_idx
  local wb_chars="" path_prefix=""
  local -a words prev
  COMPREPLY=()
  if (( COMP_CWORD <= 0 )); then
    return 0
  fi

  bin="${COMP_WORDS[0]}"
  if [[ -z "$bin" ]]; then
    bin="mako"
  fi

  # Reassemble tokens split by COMP_WORDBREAKS on '=' or ':' (bash 3.2 safe).
  words=()
  glue_next=0
  i=1
  while (( i <= COMP_CWORD )); do
    w="${COMP_WORDS[i]}"
    if [[ ( "$w" == "=" || "$w" == ":" ) && ${#words[@]} -gt 0 ]]; then
      last_idx=$(( ${#words[@]} - 1 ))
      words[last_idx]="${words[last_idx]}${w}"
      glue_next=1
    elif (( glue_next == 1 )) && [[ -n "$w" ]]; then
      last_idx=$(( ${#words[@]} - 1 ))
      words[last_idx]="${words[last_idx]}${w}"
      glue_next=0
    else
      words+=("$w")
      glue_next=0
    fi
    i=$(( i + 1 ))
  done

  if (( ${#words[@]} == 0 )); then
    cur=""
    prev=()
  else
    last_idx=$(( ${#words[@]} - 1 ))
    cur="${words[last_idx]}"
    prev=()
    i=0
    while (( i < last_idx )); do
      prev+=("${words[i]}")
      i=$(( i + 1 ))
    done
  fi

  # Readline replaces only the suffix after the last active word break,
  # even on Bash versions that leave the whole token in COMP_WORDS.
  [[ "${COMP_WORDBREAKS-}" == *=* ]] && wb_chars="="
  [[ "${COMP_WORDBREAKS-}" == *:* ]] && wb_chars+=":"
  ltrim=""
  if [[ -n "$wb_chars" && "$cur" == *[$wb_chars]* ]]; then
    ltrim="${cur%"${cur##*[$wb_chars]}"}"
  fi

  if (( ${#prev[@]} > 0 )); then
    out="$("$bin" __complete -cur="$cur" -- "${prev[@]}" 2>/dev/null)" || return 0
  else
    out="$("$bin" __complete -cur="$cur" -- 2>/dev/null)" || return 0
  fi
  [[ -z "$out" ]] && return 0

  directive=""
  while IFS= read -r line; do
    if [[ -z "$directive" ]]; then
      directive="$line"
      continue
    fi
    [[ -z "$line" ]] && continue
    val="${line%%$'\t'*}"
    COMPREPLY+=("${val#"$ltrim"}")
  done <<< "$out"

  case "$directive" in
    '#files='|'#dirs=')
      path_prefix="${cur%%=*}="
      cur="${cur#*=}"
      directive="${directive%=}"
      ;;
  esac
  case "$directive" in
    '#files') out="$(compgen -f -- "$cur")" ;;
    '#dirs')  out="$(compgen -d -- "$cur")" ;;
    *) return 0 ;;
  esac
  compopt -o filenames 2>/dev/null || true
  while IFS= read -r line; do
    [[ -z "$line" ]] && continue
    val="$path_prefix$line"
    COMPREPLY+=("${val#"$ltrim"}")
  done <<< "$out"
  return 0
}
complete -F _mako_completions mako
`
}

func renderZshCompletion() string {
	return `#compdef mako
# zsh completion for mako (generated by ` + "`mako completion zsh`" + `)

_mako() {
  local -a prev lines candidates
  local bin cur out directive line val desc escaped

  bin="${words[1]:-mako}"
  cur="${words[CURRENT]}"
  if (( CURRENT > 2 )); then
    prev=("${(@)words[2,CURRENT-1]}")
  fi

  if (( ${#prev[@]} > 0 )); then
    out="$("$bin" __complete -cur="$cur" -- "${prev[@]}" 2>/dev/null)" || return 0
  else
    out="$("$bin" __complete -cur="$cur" -- 2>/dev/null)" || return 0
  fi
  [[ -z "$out" ]] && return 0

  lines=("${(@f)out}")
  (( ${#lines[@]} == 0 )) && return 0

  directive="${lines[1]}"
  lines=("${(@)lines[2,-1]}")

  for line in "${lines[@]}"; do
    [[ -z "$line" ]] && continue
    if [[ "$line" == *$'\t'* ]]; then
      val="${line%%$'\t'*}"
      desc="${line#*$'\t'}"
      escaped="${val//\\/\\\\}"
      escaped="${escaped//:/\\:}"
      if [[ -n "$desc" ]]; then
        candidates+=("${escaped}:${desc}")
      else
        candidates+=("${escaped}")
      fi
    else
      escaped="${line//\\/\\\\}"
      escaped="${escaped//:/\\:}"
      candidates+=("${escaped}")
    fi
  done

  if (( ${#candidates[@]} > 0 )); then
    _describe -t mako 'mako' candidates
  fi

  case "$directive" in
    '#files')
      _files
      ;;
    '#dirs')
      _files -/
      ;;
  esac
}

if [[ "${funcstack[1]:-}" == "_mako" ]]; then
  _mako "$@"
elif (( $+functions[compdef] )); then
  compdef _mako mako
fi
`
}

func renderFishCompletion() string {
	return `# fish completion for mako (generated by ` + "`mako completion fish`" + `)

function __mako_complete
    set -l tokens (commandline -opc)
    set -l cur (commandline -ct)
    set -l prev
    if test (count $tokens) -gt 1
        set prev $tokens[2..-1]
    end

    set -l lines (mako __complete -cur="$cur" -- $prev 2>/dev/null)
    if test (count $lines) -eq 0
        return
    end

    set -l directive $lines[1]
    if test (count $lines) -gt 1
        for line in $lines[2..-1]
            printf '%s\n' $line
        end
    end

    switch $directive
        case '#files'
            __fish_complete_path "$cur"
        case '#dirs'
            __fish_complete_directories "$cur"
    end
end

complete -c mako -e
complete -c mako -f -a '(__mako_complete)'
`
}

func renderPowerShellCompletion() string {
	return `# PowerShell completion for mako (generated by ` + "`mako completion powershell`" + `)
Register-ArgumentCompleter -Native -CommandName mako -ScriptBlock {
    param($wordToComplete, $commandAst, $cursorPosition)

    $prev = @()
    $elements = $commandAst.CommandElements
    for ($idx = 1; $idx -lt $elements.Count; $idx++) {
        $el = $elements[$idx]
        if ($el.Extent.EndOffset -lt $cursorPosition) {
            if ($el -is [System.Management.Automation.Language.StringConstantExpressionAst]) {
                $prev += $el.Value
            } else {
                $prev += $el.Extent.Text
            }
        }
    }

    $argsList = @('__complete', "-cur=$wordToComplete", '--') + $prev
    $lines = @(& mako @argsList 2>$null)
    if ($lines.Count -eq 0) {
        return
    }

    $directive = [string]$lines[0]
    for ($i = 1; $i -lt $lines.Count; $i++) {
        $line = [string]$lines[$i]
        if ([string]::IsNullOrEmpty($line)) {
            continue
        }
        $parts = $line -split "` + "`" + `t", 2
        $val = $parts[0]
        $desc = if ($parts.Count -gt 1 -and $parts[1] -ne '') { $parts[1] } else { $val }
        [System.Management.Automation.CompletionResult]::new($val, $val, 'ParameterValue', $desc)
    }

    if ($directive -eq '#files' -or $directive -eq '#dirs') {
        if ($wordToComplete -match '^(.*[/\\])([^/\\]*)$') {
            $baseDir = $Matches[1]
            $prefix = $Matches[2]
        } else {
            $baseDir = ''
            $prefix = $wordToComplete
        }
        $searchPath = if ($baseDir -ne '') { $baseDir } else { '.' }
        $items = if ($directive -eq '#dirs') {
            Get-ChildItem -LiteralPath $searchPath -Directory -ErrorAction SilentlyContinue | Where-Object { $_.Name -like "$prefix*" }
        } else {
            Get-ChildItem -LiteralPath $searchPath -ErrorAction SilentlyContinue | Where-Object { $_.Name -like "$prefix*" }
        }
        foreach ($item in $items) {
            $text = "$baseDir$($item.Name)"
            if ($item.PSIsContainer -and -not $text.EndsWith([System.IO.Path]::DirectorySeparatorChar)) {
                $text = "$text$([System.IO.Path]::DirectorySeparatorChar)"
            }
            $quoted = if ($text -match '\s') { "'$($text -replace "'", "''")'" } else { $text }
            [System.Management.Automation.CompletionResult]::new($quoted, $item.Name, 'ProviderItem', $item.FullName)
        }
    }
}
`
}

func renderNushellCompletion() string {
	return `# Nushell completion for mako (generated by ` + "`mako completion nushell`" + `)

def "nu-complete mako" [context: string, offset?: int] {
  let end = if ($offset == null) { $context | str length } else { $offset }
  let prefix = ($context | str substring 0..<$end)
  let trailing_space = ($prefix | str ends-with " ") or ($prefix | str ends-with "\t")
  let raw = ($prefix | str replace -a "\t" " " | split row " " | where {|w| $w != "" })
  let args = if ($raw | length) > 1 { $raw | skip 1 } else { [] }

  let parts = if $trailing_space {
    { prev: $args, cur: "" }
  } else if ($args | length) > 0 {
    { prev: ($args | drop 1), cur: ($args | last) }
  } else {
    { prev: [], cur: "" }
  }

  let out = (try { ^mako __complete $"-cur=($parts.cur)" -- ...$parts.prev | complete } catch { { exit_code: 1, stdout: "" } })
  if $out.exit_code != 0 {
    return []
  }

  let lines = ($out.stdout | lines)
  if ($lines | is-empty) {
    return []
  }

  let directive = ($lines | first)
  let items = (
    $lines
    | skip 1
    | where {|line| ($line | str trim) != "" }
    | each {|line|
        let cols = ($line | split row "\t")
        if ($cols | length) > 1 and ($cols.1 != "") {
          { value: $cols.0, description: $cols.1 }
        } else {
          { value: $cols.0 }
        }
      }
  )

  if $directive == "#files" or $directive == "#dirs" {
    let file_items = (
      try { glob $"($parts.cur)*" } catch { [] }
      | where {|p| if $directive == "#dirs" { ($p | path type) == "dir" } else { true } }
      | each {|p|
          let rel = (try { $p | path relative-to $env.PWD } catch { $p })
          let val = if ($p | path type) == "dir" { $"($rel)/" } else { $rel }
          { value: $val }
        }
    )
    $items | append $file_items
  } else {
    $items
  }
}

# Manage terminal agents across your computers
export extern mako [
  ...args: string@"nu-complete mako"
]
`
}

// registeredCommandNames returns every top-level command in cliCommandCatalog.
func registeredCommandNames() []string {
	names := commandNames(cliCommandCatalog)
	slices.Sort(names)
	return names
}
