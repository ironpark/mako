package main

import (
	"fmt"
	"io"
	"slices"
	"strings"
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

type cliFlagSpec struct {
	Name       string // without leading dash, for example "daemon"
	ValueName  string // empty for boolean flags
	Summary    string
	DoubleDash bool // emit --name instead of -name in completion candidates
}

type cliCommandSpec struct {
	Name        string
	Summary     string
	Flags       []cliFlagSpec
	Subcommands []cliCommandSpec
	Values      []string // static positional completions, for example shell names
}

var completionShells = []string{"bash", "zsh", "fish", "powershell", "nushell"}

var cliGlobalFlags = []cliFlagSpec{
	{Name: "daemon", ValueName: "path", Summary: "Daemon socket path"},
	{Name: "no-autostart", Summary: "Do not start the local daemon automatically"},
	{Name: "node", ValueName: "id", Summary: "Target node ID or name"},
	{Name: "project", ValueName: "dir", Summary: "Working directory for a new session"},
	{Name: "worktree", Summary: "Start the run session in a new git worktree"},
	{Name: "branch", ValueName: "name", Summary: "Branch name for the new worktree"},
	{Name: "setup-sync", Summary: "Wait for worktree setup_cmd completion"},
	{Name: "device", ValueName: "dev", Summary: "Borrow a device for the session"},
}

var cliCommandCatalog = []cliCommandSpec{
	{Name: "nodes", Summary: "List daemons on the mesh"},
	{Name: "addrs", Summary: "Print this daemon's IVNP addresses"},
	{Name: "ls", Summary: "List agent sessions"},
	{
		Name:    "run",
		Summary: "Start an agent and attach",
		Flags: []cliFlagSpec{
			{Name: "worktree", Summary: "Start the session in a new git worktree"},
			{Name: "branch", ValueName: "name", Summary: "Branch name for the new worktree"},
			{Name: "setup-sync", Summary: "Wait for worktree setup_cmd completion"},
		},
	},
	{Name: "attach", Summary: "Attach to a running session"},
	{
		Name:    "resume",
		Summary: "Restart an exited or stopped session in place",
		Flags: []cliFlagSpec{
			{Name: "attach", Summary: "Attach to the resumed session"},
		},
	},
	{
		Name:    "worktree",
		Summary: "Manage session git worktrees",
		Subcommands: []cliCommandSpec{
			{
				Name:    "promote",
				Summary: "Move a session from the main checkout into a new worktree",
				Flags: []cliFlagSpec{
					{Name: "branch", ValueName: "name", Summary: "Branch name for the new worktree"},
					{Name: "base", ValueName: "branch", Summary: "Base branch for the new worktree"},
					{Name: "keep-main", Summary: "Keep local changes in the main checkout"},
					{Name: "setup-sync", Summary: "Wait for worktree setup_cmd completion"},
				},
			},
		},
	},
	{Name: "kill", Summary: "Terminate a session"},
	{Name: "rename", Summary: "Rename a session"},
	{
		Name:    "goal",
		Summary: "View, set, or clear a session goal",
		Subcommands: []cliCommandSpec{
			{Name: "set", Summary: "Set a session goal"},
			{Name: "edit", Summary: "Edit a session goal"},
			{Name: "clear", Summary: "Clear a session goal"},
		},
	},
	{Name: "agents", Summary: "List agents and profiles this node can launch"},
	{
		Name:    "whoami",
		Summary: "Show the active node, connection mode, session, and project context",
		Flags: []cliFlagSpec{
			{Name: "json", Summary: "Print JSON output", DoubleDash: true},
		},
	},
	{
		Name:    "completion",
		Summary: "Generate shell completion scripts",
		Values:  completionShells,
	},
	{
		Name:    "daemon",
		Summary: "Manage the local background daemon",
		Subcommands: []cliCommandSpec{
			{Name: "status", Summary: "Show local daemon status, PID, socket, and log path"},
			{Name: "start", Summary: "Start the local daemon in the background"},
			{
				Name:    "stop",
				Summary: "Stop the local daemon",
				Flags: []cliFlagSpec{
					{Name: "kill-sessions", Summary: "Close running local sessions", DoubleDash: true},
					{Name: "force", Summary: "Force stop if graceful shutdown times out"},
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
		},
	},
	{
		Name:    "projects",
		Summary: "List and configure workspace projects",
		Subcommands: []cliCommandSpec{
			{
				Name:    "list",
				Summary: "List workspace projects",
				Flags: []cliFlagSpec{
					{Name: "json", Summary: "Print JSON output", DoubleDash: true},
				},
			},
			{
				Name:    "add",
				Summary: "Add a local folder or clone a Git URL as a project",
				Flags: []cliFlagSpec{
					{Name: "name", ValueName: "name", Summary: "Project display name"},
					{Name: "dir", ValueName: "path", Summary: "Base directory for Git clone"},
					{Name: "folder", ValueName: "name", Summary: "Subfolder name for Git clone"},
					{Name: "space", ValueName: "space", Summary: "Target space ID or name"},
					{Name: "json", Summary: "Print JSON output", DoubleDash: true},
				},
			},
			{
				Name:    "dirs",
				Summary: "List or configure default project directories",
				Subcommands: []cliCommandSpec{
					{Name: "add", Summary: "Add default project directories"},
					{Name: "remove", Summary: "Remove default project directories"},
					{Name: "default", Summary: "Set the default project directory"},
				},
			},
		},
	},
	{
		Name:    "routines",
		Summary: "Manage scheduled and event-triggered agent routines",
		Subcommands: []cliCommandSpec{
			{Name: "list", Summary: "List configured routines"},
			{
				Name:    "add",
				Summary: "Add a scheduled or Forge-triggered routine",
				Flags: []cliFlagSpec{
					{Name: "name", ValueName: "name", Summary: "Routine name"},
					{Name: "project", ValueName: "dir", Summary: "Project directory"},
					{Name: "agent", ValueName: "target", Summary: "Agent or agent:profile target"},
					{Name: "schedule", ValueName: "cron", Summary: "Cron schedule expression"},
					{Name: "trigger", ValueName: "event", Summary: "Trigger event name"},
					{Name: "prompt", ValueName: "text", Summary: "Prompt text"},
					{Name: "worktree", Summary: "Run in a new git worktree"},
					{Name: "branch-prefix", ValueName: "prefix", Summary: "Branch prefix for worktree runs"},
					{Name: "allow-external", Summary: "Allow triggers from external forks"},
					{Name: "max-concurrent", ValueName: "count", Summary: "Maximum concurrent runs"},
					{Name: "max-per-poll", ValueName: "count", Summary: "Maximum runs per poll"},
					{Name: "cooldown", ValueName: "duration", Summary: "Cooldown duration"},
				},
			},
			{Name: "remove", Summary: "Remove a routine"},
			{Name: "enable", Summary: "Enable a routine"},
			{Name: "disable", Summary: "Disable a routine"},
			{Name: "run", Summary: "Run a routine immediately"},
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
			{Name: "list", Summary: "List configured SSH hosts"},
			{
				Name:    "add",
				Summary: "Add a remote SSH host",
				Flags: []cliFlagSpec{
					{Name: "name", ValueName: "name", Summary: "Display name"},
					{Name: "user", ValueName: "user", Summary: "SSH username"},
					{Name: "port", ValueName: "port", Summary: "SSH port"},
					{Name: "key", ValueName: "path", Summary: "SSH identity file"},
					{Name: "jump", ValueName: "host", Summary: "SSH jump host"},
					{Name: "dir", ValueName: "path", Summary: "Default remote directory"},
					{Name: "mode", ValueName: "mode", Summary: "Connection mode (auto, daemon, direct)"},
				},
			},
			{Name: "remove", Summary: "Remove a configured SSH host"},
			{Name: "enable", Summary: "Enable an SSH host"},
			{Name: "disable", Summary: "Disable an SSH host"},
			{Name: "test", Summary: "Test SSH host connectivity and installed agents"},
			{
				Name:    "install",
				Summary: "Install or update makod on a remote SSH host",
				Flags: []cliFlagSpec{
					{Name: "binary", ValueName: "path", Summary: "Local makod binary path"},
					{Name: "dest", ValueName: "path", Summary: "Remote installation path"},
				},
			},
			{Name: "discover", Summary: "List concrete Host aliases from SSH config"},
		},
	},
	{Name: "devices", Summary: "List devices attached to every node"},
	{Name: "borrow", Summary: "Borrow a device from another node"},
	{Name: "return", Summary: "Return a borrowed device"},
	{Name: "leases", Summary: "List borrowed device leases"},
	{Name: "access", Summary: "Show node keys, access requests, and trusted keys"},
	{Name: "request", Summary: "Request access to another node"},
	{
		Name:    "allow",
		Summary: "Allow a node access request",
		Flags: []cliFlagSpec{
			{Name: "owner", Summary: "Trust the SSH key vouching for the node"},
		},
	},
	{Name: "deny", Summary: "Deny a node access request"},
	{Name: "pair", Summary: "Show a pairing QR code and link"},
	{Name: "join", Summary: "Join a node with a pairing link"},
	{Name: "trust", Summary: "Trust a node public key"},
	{Name: "revoke", Summary: "Revoke a trusted key fingerprint"},
	{
		Name:    "repo-trust",
		Summary: "Manage trusted repository command files",
		Subcommands: []cliCommandSpec{
			{Name: "list", Summary: "List trusted command files"},
			{Name: "show", Summary: "Show a command file and its trust state"},
			{Name: "allow", Summary: "Review and trust a command file"},
			{Name: "revoke", Summary: "Revoke trust for a file or repository"},
		},
	},
	{
		Name:    "secrets",
		Summary: "Manage secrets in the system keychain",
		Subcommands: []cliCommandSpec{
			{Name: "set", Summary: "Store a secret in the system keychain"},
			{Name: "rm", Summary: "Remove a stored secret"},
			{Name: "list", Summary: "List stored secret references"},
			{Name: "approve", Summary: "Approve commands synced from a peer"},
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
				Name:    "inspect",
				Summary: "Show plugin state, subscriptions, watchers, and jobs",
				Flags: []cliFlagSpec{
					{Name: "json", Summary: "Print JSON output", DoubleDash: true},
				},
			},
			{Name: "grant", Summary: "Approve requested plugin permissions"},
			{Name: "deny", Summary: "Deny requested plugin permissions and stop it"},
			{Name: "enable", Summary: "Enable a plugin"},
			{Name: "disable", Summary: "Disable a plugin"},
			{Name: "reload", Summary: "Reload a plugin"},
			{Name: "run", Summary: "Run a plugin command"},
			{Name: "tools", Summary: "List tools contributed by plugins"},
			{
				Name:    "set",
				Summary: "Set or unset a plugin setting",
				Flags: []cliFlagSpec{
					{Name: "scope", ValueName: "scope", Summary: "Setting scope"},
				},
			},
			{Name: "allow-agent", Summary: "Allow a plugin to start agents"},
			{Name: "deny-agent", Summary: "Refuse a plugin agent start request"},
			{Name: "forget-agents", Summary: "Reset saved agent start approvals"},
			{Name: "search", Summary: "Search plugin registries"},
			{
				Name:    "install",
				Summary: "Install a plugin from a registry",
				Flags: []cliFlagSpec{
					{Name: "registry", ValueName: "url", Summary: "Registry URL"},
				},
			},
			{Name: "update", Summary: "Update an installed plugin"},
			{Name: "remove", Summary: "Remove an installed plugin"},
			{
				Name:    "registries",
				Summary: "List or modify plugin registries",
				Subcommands: []cliCommandSpec{
					{Name: "add", Summary: "Add a registry URL"},
					{Name: "remove", Summary: "Remove a registry URL"},
					{Name: "refresh", Summary: "Refresh registry indexes"},
				},
			},
			{Name: "keygen", Summary: "Generate a publisher signing key"},
			{
				Name:    "pack",
				Summary: "Pack and sign a plugin folder",
				Flags: []cliFlagSpec{
					{Name: "key", ValueName: "file", Summary: "Private key file"},
					{Name: "o", ValueName: "file", Summary: "Output package path"},
				},
			},
			{
				Name:    "sign",
				Summary: "Sign a plugin package",
				Flags: []cliFlagSpec{
					{Name: "key", ValueName: "file", Summary: "Private key file"},
					{Name: "o", ValueName: "file", Summary: "Output package path"},
				},
			},
			{
				Name:    "verify",
				Summary: "Verify a plugin package signature",
				Flags: []cliFlagSpec{
					{Name: "key", ValueName: "key", Summary: "Public key or file"},
				},
			},
			{
				Name:    "index",
				Summary: "Add a package to a registry index",
				Flags: []cliFlagSpec{
					{Name: "url", ValueName: "url", Summary: "Package download URL"},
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

func flagTokens(flags []cliFlagSpec) []string {
	out := make([]string, 0, len(flags))
	for _, f := range flags {
		out = append(out, flagToken(f))
	}
	return out
}

func commandNames(cmds []cliCommandSpec) []string {
	out := make([]string, 0, len(cmds))
	for _, c := range cmds {
		out = append(out, c.Name)
	}
	return out
}

func globalValueFlagPattern() string {
	var parts []string
	for _, f := range cliGlobalFlags {
		if f.ValueName == "" {
			continue
		}
		parts = append(parts, "-"+f.Name, "--"+f.Name)
	}
	return strings.Join(parts, "|")
}

func renderBashCompletion() string {
	var b strings.Builder
	b.WriteString("# bash completion for mako (generated by `mako completion bash`)\n")
	b.WriteString("_mako_completions() {\n")
	b.WriteString("  local cur prev cmd sub i\n")
	b.WriteString("  COMPREPLY=()\n")
	b.WriteString("  cur=\"${COMP_WORDS[COMP_CWORD]}\"\n")
	b.WriteString("  prev=\"\"\n")
	b.WriteString("  if (( COMP_CWORD > 0 )); then\n")
	b.WriteString("    prev=\"${COMP_WORDS[COMP_CWORD-1]}\"\n")
	b.WriteString("  fi\n\n")
	fmt.Fprintf(&b, "  local global_flags=%q\n", strings.Join(flagTokens(cliGlobalFlags), " "))
	fmt.Fprintf(&b, "  local commands=%q\n\n", strings.Join(commandNames(cliCommandCatalog), " "))
	b.WriteString("  cmd=\"\"\n")
	b.WriteString("  sub=\"\"\n")
	b.WriteString("  i=1\n")
	b.WriteString("  while (( i < COMP_CWORD )); do\n")
	b.WriteString("    local w=\"${COMP_WORDS[i]}\"\n")
	b.WriteString("    if [[ -z \"$cmd\" ]]; then\n")
	b.WriteString("      case \"$w\" in\n")
	fmt.Fprintf(&b, "        %s) (( i += 2 )); continue ;;\n", globalValueFlagPattern())
	b.WriteString("        -*) (( i += 1 )); continue ;;\n")
	b.WriteString("        *) cmd=\"$w\"; (( i += 1 )); continue ;;\n")
	b.WriteString("      esac\n")
	b.WriteString("    elif [[ -z \"$sub\" ]]; then\n")
	b.WriteString("      case \"$w\" in\n")
	b.WriteString("        -*) (( i += 1 )); continue ;;\n")
	b.WriteString("        *) sub=\"$w\"; break ;;\n")
	b.WriteString("      esac\n")
	b.WriteString("    fi\n")
	b.WriteString("  done\n\n")
	b.WriteString("  if [[ -z \"$cmd\" ]]; then\n")
	b.WriteString("    case \"$prev\" in\n")
	fmt.Fprintf(&b, "      %s)\n", globalValueFlagPattern())
	b.WriteString("        COMPREPLY=( $(compgen -f -- \"$cur\") )\n")
	b.WriteString("        return 0\n")
	b.WriteString("        ;;\n")
	b.WriteString("    esac\n")
	b.WriteString("    if [[ \"$cur\" == -* ]]; then\n")
	b.WriteString("      COMPREPLY=( $(compgen -W \"$global_flags\" -- \"$cur\") )\n")
	b.WriteString("    else\n")
	b.WriteString("      COMPREPLY=( $(compgen -W \"$commands\" -- \"$cur\") )\n")
	b.WriteString("    fi\n")
	b.WriteString("    return 0\n")
	b.WriteString("  fi\n\n")
	b.WriteString("  case \"$cmd\" in\n")
	for _, c := range cliCommandCatalog {
		if len(c.Subcommands) == 0 && len(c.Flags) == 0 && len(c.Values) == 0 {
			continue
		}
		fmt.Fprintf(&b, "    %s)\n", c.Name)
		if len(c.Values) > 0 {
			b.WriteString("      if [[ -z \"$sub\" ]]; then\n")
			fmt.Fprintf(&b, "        COMPREPLY=( $(compgen -W %q -- \"$cur\") )\n", strings.Join(c.Values, " "))
			b.WriteString("      fi\n")
		} else if len(c.Subcommands) > 0 {
			b.WriteString("      if [[ -z \"$sub\" ]]; then\n")
			if len(c.Flags) > 0 {
				b.WriteString("        if [[ \"$cur\" == -* ]]; then\n")
				fmt.Fprintf(&b, "          COMPREPLY=( $(compgen -W %q -- \"$cur\") )\n", strings.Join(flagTokens(c.Flags), " "))
				b.WriteString("        else\n")
				fmt.Fprintf(&b, "          COMPREPLY=( $(compgen -W %q -- \"$cur\") )\n", strings.Join(commandNames(c.Subcommands), " "))
				b.WriteString("        fi\n")
			} else {
				fmt.Fprintf(&b, "        COMPREPLY=( $(compgen -W %q -- \"$cur\") )\n", strings.Join(commandNames(c.Subcommands), " "))
			}
			b.WriteString("      else\n")
			b.WriteString("        case \"$sub\" in\n")
			for _, sc := range c.Subcommands {
				if len(sc.Subcommands) == 0 && len(sc.Flags) == 0 {
					continue
				}
				fmt.Fprintf(&b, "          %s)\n", sc.Name)
				var words []string
				words = append(words, commandNames(sc.Subcommands)...)
				words = append(words, flagTokens(sc.Flags)...)
				fmt.Fprintf(&b, "            COMPREPLY=( $(compgen -W %q -- \"$cur\") )\n", strings.Join(words, " "))
				b.WriteString("            ;;\n")
			}
			b.WriteString("        esac\n")
			b.WriteString("      fi\n")
		} else if len(c.Flags) > 0 {
			b.WriteString("      if [[ \"$cur\" == -* ]]; then\n")
			fmt.Fprintf(&b, "        COMPREPLY=( $(compgen -W %q -- \"$cur\") )\n", strings.Join(flagTokens(c.Flags), " "))
			b.WriteString("      fi\n")
		}
		b.WriteString("      return 0\n")
		b.WriteString("      ;;\n")
	}
	b.WriteString("  esac\n")
	b.WriteString("  return 0\n")
	b.WriteString("}\n")
	b.WriteString("complete -o default -F _mako_completions mako\n")
	return b.String()
}

func zshQuote(s string) string {
	return strings.ReplaceAll(s, "'", `'\''`)
}

func zshDesc(name, summary string) string {
	esc := strings.ReplaceAll(summary, ":", `\:`)
	return "'" + zshQuote(name+":"+esc) + "'"
}

func renderZshCompletion() string {
	var b strings.Builder
	b.WriteString("#compdef mako\n")
	b.WriteString("# zsh completion for mako (generated by `mako completion zsh`)\n\n")
	b.WriteString("_mako() {\n")
	b.WriteString("  local context state state_descr line\n")
	b.WriteString("  typeset -A opt_args\n\n")
	b.WriteString("  _arguments -C \\\n")
	for _, f := range cliGlobalFlags {
		opt := "-" + f.Name + "[" + zshQuote(f.Summary) + "]"
		if f.ValueName != "" {
			action := ":" + f.ValueName + ":"
			if f.ValueName == "path" {
				action += "_files"
			} else if f.ValueName == "dir" {
				action += "_files -/"
			}
			opt += action
		}
		fmt.Fprintf(&b, "    '%s' \\\n", opt)
	}
	b.WriteString("    '1:command:->command' \\\n")
	b.WriteString("    '*::arg:->args'\n\n")
	b.WriteString("  case \"$state\" in\n")
	b.WriteString("    command)\n")
	b.WriteString("      local -a commands=(\n")
	for _, c := range cliCommandCatalog {
		fmt.Fprintf(&b, "        %s\n", zshDesc(c.Name, c.Summary))
	}
	b.WriteString("      )\n")
	b.WriteString("      _describe -t commands 'mako command' commands\n")
	b.WriteString("      ;;\n")
	b.WriteString("    args)\n")
	b.WriteString("      case \"${line[1]}\" in\n")
	for _, c := range cliCommandCatalog {
		if len(c.Subcommands) == 0 && len(c.Flags) == 0 && len(c.Values) == 0 {
			continue
		}
		fmt.Fprintf(&b, "        %s)\n", c.Name)
		if len(c.Values) > 0 {
			b.WriteString("          local -a values=(")
			for i, v := range c.Values {
				if i > 0 {
					b.WriteByte(' ')
				}
				b.WriteString("'" + zshQuote(v) + "'")
			}
			b.WriteString(")\n")
			b.WriteString("          _describe -t shells 'shell' values\n")
		} else if len(c.Subcommands) > 0 {
			b.WriteString("          if (( CURRENT == 2 )); then\n")
			b.WriteString("            local -a subcommands=(\n")
			for _, sc := range c.Subcommands {
				fmt.Fprintf(&b, "              %s\n", zshDesc(sc.Name, sc.Summary))
			}
			for _, f := range c.Flags {
				fmt.Fprintf(&b, "              %s\n", zshDesc(flagToken(f), f.Summary))
			}
			b.WriteString("            )\n")
			b.WriteString("            _describe -t subcommands 'subcommand' subcommands\n")
			b.WriteString("          else\n")
			b.WriteString("            case \"${words[2]}\" in\n")
			for _, sc := range c.Subcommands {
				if len(sc.Subcommands) == 0 && len(sc.Flags) == 0 {
					continue
				}
				fmt.Fprintf(&b, "              %s)\n", sc.Name)
				b.WriteString("                local -a opts=(\n")
				for _, ssc := range sc.Subcommands {
					fmt.Fprintf(&b, "                  %s\n", zshDesc(ssc.Name, ssc.Summary))
				}
				for _, f := range sc.Flags {
					fmt.Fprintf(&b, "                  %s\n", zshDesc(flagToken(f), f.Summary))
				}
				b.WriteString("                )\n")
				b.WriteString("                _describe -t options 'option' opts\n")
				b.WriteString("                ;;\n")
			}
			b.WriteString("            esac\n")
			b.WriteString("          fi\n")
		} else if len(c.Flags) > 0 {
			b.WriteString("          local -a opts=(\n")
			for _, f := range c.Flags {
				fmt.Fprintf(&b, "            %s\n", zshDesc(flagToken(f), f.Summary))
			}
			b.WriteString("          )\n")
			b.WriteString("          _describe -t options 'option' opts\n")
		}
		b.WriteString("          ;;\n")
	}
	b.WriteString("      esac\n")
	b.WriteString("      ;;\n")
	b.WriteString("  esac\n")
	b.WriteString("}\n\n")
	b.WriteString("if [ \"$funcstack[1]\" = \"_mako\" ]; then\n")
	b.WriteString("  _mako \"$@\"\n")
	b.WriteString("else\n")
	b.WriteString("  compdef _mako mako\n")
	b.WriteString("fi\n")
	return b.String()
}

func fishQuote(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	return strings.ReplaceAll(s, "'", `\'`)
}

func renderFishFlag(cond string, f cliFlagSpec) string {
	flagOpt := "-o " + f.Name
	if f.DoubleDash {
		flagOpt = "-l " + f.Name
	} else if len(f.Name) == 1 {
		flagOpt = "-s " + f.Name
	}
	req := ""
	if f.ValueName != "" {
		req = " -r"
		if f.ValueName == "path" || f.ValueName == "file" {
			req = " -r -F"
		}
	}
	return fmt.Sprintf("complete -c mako -n '%s' %s%s -d '%s'\n", cond, flagOpt, req, fishQuote(f.Summary))
}

func renderFishCompletion() string {
	var b strings.Builder
	b.WriteString("# fish completion for mako (generated by `mako completion fish`)\n")
	b.WriteString("complete -c mako -e\n\n")
	for _, f := range cliGlobalFlags {
		b.WriteString(renderFishFlag("__fish_use_subcommand", f))
	}
	b.WriteByte('\n')
	for _, c := range cliCommandCatalog {
		fmt.Fprintf(&b, "complete -c mako -f -n '__fish_use_subcommand' -a '%s' -d '%s'\n", fishQuote(c.Name), fishQuote(c.Summary))
	}
	b.WriteByte('\n')
	for _, c := range cliCommandCatalog {
		for _, v := range c.Values {
			fmt.Fprintf(&b, "complete -c mako -f -n '__fish_seen_subcommand_from %s' -a '%s'\n", c.Name, fishQuote(v))
		}
		for _, f := range c.Flags {
			b.WriteString(renderFishFlag("__fish_seen_subcommand_from "+c.Name, f))
		}
		if len(c.Subcommands) > 0 {
			subNames := strings.Join(commandNames(c.Subcommands), " ")
			cond := fmt.Sprintf("__fish_seen_subcommand_from %s; and not __fish_seen_subcommand_from %s", c.Name, subNames)
			for _, sc := range c.Subcommands {
				fmt.Fprintf(&b, "complete -c mako -f -n '%s' -a '%s' -d '%s'\n", cond, fishQuote(sc.Name), fishQuote(sc.Summary))
			}
			for _, sc := range c.Subcommands {
				scCond := fmt.Sprintf("__fish_seen_subcommand_from %s; and __fish_seen_subcommand_from %s", c.Name, sc.Name)
				for _, ssc := range sc.Subcommands {
					fmt.Fprintf(&b, "complete -c mako -f -n '%s' -a '%s' -d '%s'\n", scCond, fishQuote(ssc.Name), fishQuote(ssc.Summary))
				}
				for _, f := range sc.Flags {
					b.WriteString(renderFishFlag(scCond, f))
				}
			}
		}
	}
	return b.String()
}

func psQuote(s string) string {
	return strings.ReplaceAll(s, "'", "''")
}

func renderPowerShellCompletion() string {
	var b strings.Builder
	b.WriteString("# PowerShell completion for mako (generated by `mako completion powershell`)\n")
	b.WriteString("Register-ArgumentCompleter -Native -CommandName mako -ScriptBlock {\n")
	b.WriteString("    param($wordToComplete, $commandAst, $cursorPosition)\n\n")
	b.WriteString("    $valueFlags = @(")
	first := true
	for _, f := range cliGlobalFlags {
		if f.ValueName == "" {
			continue
		}
		if !first {
			b.WriteString(", ")
		}
		first = false
		fmt.Fprintf(&b, "'-%s', '--%s'", psQuote(f.Name), psQuote(f.Name))
	}
	b.WriteString(")\n")

	b.WriteString("    $globalFlags = @(\n")
	for _, f := range cliGlobalFlags {
		fmt.Fprintf(&b, "        @{ Name = '-%s'; Desc = '%s' }\n", psQuote(f.Name), psQuote(f.Summary))
	}
	b.WriteString("    )\n")

	b.WriteString("    $commands = @(\n")
	for _, c := range cliCommandCatalog {
		fmt.Fprintf(&b, "        @{ Name = '%s'; Desc = '%s' }\n", psQuote(c.Name), psQuote(c.Summary))
	}
	b.WriteString("    )\n")

	b.WriteString("    $subcommands = @{\n")
	for _, c := range cliCommandCatalog {
		if len(c.Subcommands) == 0 && len(c.Flags) == 0 && len(c.Values) == 0 {
			continue
		}
		fmt.Fprintf(&b, "        '%s' = @(\n", psQuote(c.Name))
		for _, v := range c.Values {
			fmt.Fprintf(&b, "            @{ Name = '%s'; Desc = 'Shell name' }\n", psQuote(v))
		}
		for _, sc := range c.Subcommands {
			fmt.Fprintf(&b, "            @{ Name = '%s'; Desc = '%s' }\n", psQuote(sc.Name), psQuote(sc.Summary))
		}
		for _, f := range c.Flags {
			fmt.Fprintf(&b, "            @{ Name = '%s'; Desc = '%s' }\n", psQuote(flagToken(f)), psQuote(f.Summary))
		}
		b.WriteString("        )\n")
	}
	b.WriteString("    }\n")

	b.WriteString("    $nested = @{\n")
	for _, c := range cliCommandCatalog {
		for _, sc := range c.Subcommands {
			if len(sc.Subcommands) == 0 && len(sc.Flags) == 0 {
				continue
			}
			fmt.Fprintf(&b, "        '%s %s' = @(\n", psQuote(c.Name), psQuote(sc.Name))
			for _, ssc := range sc.Subcommands {
				fmt.Fprintf(&b, "            @{ Name = '%s'; Desc = '%s' }\n", psQuote(ssc.Name), psQuote(ssc.Summary))
			}
			for _, f := range sc.Flags {
				fmt.Fprintf(&b, "            @{ Name = '%s'; Desc = '%s' }\n", psQuote(flagToken(f)), psQuote(f.Summary))
			}
			b.WriteString("        )\n")
		}
	}
	b.WriteString("    }\n\n")

	b.WriteString("    $elements = $commandAst.CommandElements | ForEach-Object { $_.Extent.Text }\n")
	b.WriteString("    $tokens = @()\n")
	b.WriteString("    if ($elements.Count -gt 1) {\n")
	b.WriteString("        $limit = $elements.Count - 1\n")
	b.WriteString("        if ($wordToComplete -ne '') { $limit = $elements.Count - 2 }\n")
	b.WriteString("        for ($idx = 1; $idx -le $limit; $idx++) { $tokens += $elements[$idx] }\n")
	b.WriteString("    }\n")
	b.WriteString("    $cmd = ''\n")
	b.WriteString("    $sub = ''\n")
	b.WriteString("    $i = 0\n")
	b.WriteString("    while ($i -lt $tokens.Count) {\n")
	b.WriteString("        $tok = $tokens[$i]\n")
	b.WriteString("        if ($cmd -eq '') {\n")
	b.WriteString("            if ($valueFlags -contains $tok) { $i += 2; continue }\n")
	b.WriteString("            if ($tok.StartsWith('-')) { $i += 1; continue }\n")
	b.WriteString("            $cmd = $tok; $i += 1; continue\n")
	b.WriteString("        }\n")
	b.WriteString("        if ($sub -eq '') {\n")
	b.WriteString("            if ($tok.StartsWith('-')) { $i += 1; continue }\n")
	b.WriteString("            $sub = $tok; break\n")
	b.WriteString("        }\n")
	b.WriteString("        $i += 1\n")
	b.WriteString("    }\n\n")
	b.WriteString("    $items = @()\n")
	b.WriteString("    if ($cmd -eq '') {\n")
	b.WriteString("        if ($wordToComplete.StartsWith('-')) { $items = $globalFlags } else { $items = $commands }\n")
	b.WriteString("    } elseif ($sub -eq '') {\n")
	b.WriteString("        if ($subcommands.ContainsKey($cmd)) { $items = $subcommands[$cmd] }\n")
	b.WriteString("    } else {\n")
	b.WriteString("        $key = \"$cmd $sub\"\n")
	b.WriteString("        if ($nested.ContainsKey($key)) { $items = $nested[$key] }\n")
	b.WriteString("    }\n\n")
	b.WriteString("    $items | Where-Object { $_.Name -like \"$wordToComplete*\" } | ForEach-Object {\n")
	b.WriteString("        [System.Management.Automation.CompletionResult]::new($_.Name, $_.Name, 'ParameterValue', $_.Desc)\n")
	b.WriteString("    }\n")
	b.WriteString("}\n")
	return b.String()
}

func nuFlagLine(f cliFlagSpec) string {
	// Nushell extern flags use --name for multi-character flags and -x for single-letter flags.
	var name string
	if len(f.Name) == 1 {
		name = "-" + f.Name
	} else {
		name = "--" + f.Name
	}
	if f.ValueName != "" {
		return fmt.Sprintf("  %s: string # %s\n", name, f.Summary)
	}
	return fmt.Sprintf("  %s # %s\n", name, f.Summary)
}

func renderNushellCompletion() string {
	var b strings.Builder
	b.WriteString("# Nushell completion for mako (generated by `mako completion nushell`)\n\n")
	b.WriteString("def \"nu-complete mako shells\" [] {\n")
	b.WriteString("  [")
	for i, s := range completionShells {
		if i > 0 {
			b.WriteByte(' ')
		}
		fmt.Fprintf(&b, "%q", s)
	}
	b.WriteString("]\n}\n\n")

	b.WriteString("# Manage terminal agents across your computers\n")
	b.WriteString("export extern \"mako\" [\n")
	for _, f := range cliGlobalFlags {
		b.WriteString(nuFlagLine(f))
	}
	b.WriteString("  ...args: string\n")
	b.WriteString("]\n")

	for _, c := range cliCommandCatalog {
		fmt.Fprintf(&b, "\n# %s\n", c.Summary)
		fmt.Fprintf(&b, "export extern \"mako %s\" [\n", c.Name)
		for _, f := range c.Flags {
			b.WriteString(nuFlagLine(f))
		}
		if c.Name == "completion" {
			b.WriteString("  shell: string@\"nu-complete mako shells\" # Target shell\n")
		} else {
			b.WriteString("  ...args: string\n")
		}
		b.WriteString("]\n")

		for _, sc := range c.Subcommands {
			fmt.Fprintf(&b, "\n# %s\n", sc.Summary)
			fmt.Fprintf(&b, "export extern \"mako %s %s\" [\n", c.Name, sc.Name)
			for _, f := range sc.Flags {
				b.WriteString(nuFlagLine(f))
			}
			b.WriteString("  ...args: string\n")
			b.WriteString("]\n")

			for _, ssc := range sc.Subcommands {
				fmt.Fprintf(&b, "\n# %s\n", ssc.Summary)
				fmt.Fprintf(&b, "export extern \"mako %s %s %s\" [\n", c.Name, sc.Name, ssc.Name)
				b.WriteString("  ...args: string\n")
				b.WriteString("]\n")
			}
		}
	}
	return b.String()
}

// registeredCommandNames returns every top-level command in cliCommandCatalog.
func registeredCommandNames() []string {
	names := commandNames(cliCommandCatalog)
	slices.Sort(names)
	return names
}
