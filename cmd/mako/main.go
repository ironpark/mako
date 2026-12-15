// Command mako is the front-end for the mako daemon mesh: it lists nodes,
// starts terminal agents per project, and attaches to their sessions.
package main

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	agentspec "github.com/ironpark/mako/internal/agent/agentspec/spec"
	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/mesh/daemonctl"
	"github.com/ironpark/mako/internal/mesh/sshremote"
	"github.com/ironpark/mako/internal/sys/repotrust"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"rsc.io/qr"
)

const usage = `mako - manage terminal agents across your computers

Usage:
  mako nodes [--json]               list daemons on the mesh
  mako addrs                        print this daemon's IVNP addresses (.b32.i2p and
                                     local hints), to list as another's peer
  mako ls [--json]                  list agent sessions
  mako run [-worktree] [-branch <name>] [-setup-sync] [-auto-name] [-wait] [-timeout <dur>] <agent>[:<profile>] [-- args...]
                                     start an agent or shell and attach (or wait for exit with -wait)
  mako attach <session-id>          attach to a running session
  mako send [-enter] [-raw] [-stdin] <session-id> [text...]
                                     send text to a running session terminal
  mako send-key [-delay <dur>] <session-id> <key> [key...]
                                     send named key presses to a running session terminal
  mako capture [-format text|html|vt] [-screen] [-unwrap] <session-id>
                                     dump a session's terminal screen and scrollback
  mako wait [-timeout <dur>] <session-id>
                                     wait for a session to exit and return its exit status
  mako forward [-node <node>] [-session <id>] [-L <spec>...] [-R <spec>...] [-port <p>] [--auto] [--open] [--no-reconnect] [--json] [<node-or-session>]
                                     forward TCP ports or Unix sockets, or auto-detect and open a session port
  mako forward ssh-agent [-node <node>] [--no-reconnect] [--json] <session-id>
                                     attach local SSH_AUTH_SOCK to a live session without restarting shells
  mako resume <session-id> [-attach]
                                     restart an exited or stopped session in place
  mako worktree promote <session-id> [-branch <name>] [-base <branch>] [-keep-main] [-setup-sync]
                                     move a session from main checkout into a new worktree
  mako worktree leftovers [list | adopt <token> | keep <token> | retire <token> [--allow-ignored] [--delete-branch]]
                                     inspect or resolve interrupted worktree promotion leftovers
  mako kill <session-id>            terminate a session
  mako rename <session-id> [name]   name a session (no name clears it)
  mako goal <session-id> [set <objective...>|clear]
                                     view, set, or clear a session's goal
  mako agents [--json]              list agents and profiles this node can launch
  mako acp <presets|sessions|import|install>
                                     manage ACP presets, discover/import external ACP sessions, or install verified ACP binaries
  mako action [list|run <id>]       list or run lightweight custom actions from actions.js
  mako config check [--json]        validate config.json, gui.json, and actions.js
  mako open [--node <node>] [--no-tunnel] [--allow-unsafe] [--wait] [--tunnel-timeout <dur>] [--json] <url|path|node:path>
                                     open a URL or file on your local desktop (auto-tunnels remote localhost)
  mako open --listen [--session <id>] [--no-tunnel] [--allow-unsafe] [--tunnel-timeout <dur>] [--json]
                                     listen for remote session open events and launch them locally
  mako open --env [--shell sh|fish|pwsh]
                                     print shell export setting BROWSER=mako-open
  mako cp [-r|-R] [-p] [--json] <src>... <dst>
                                     atomically copy files and directories across local and <node>:<path> endpoints
  mako layout [show|split|focus|zoom|move|swap|resize] [options]
                                     inspect or arrange workspace panes and splits
  mako events [--json] [--type <types>] [--session <id>] [--node <node>] [--limit <n>]
                                     stream live daemon, session, and layout lifecycle events
  mako skill [status|setup|remove] [-agent <name>] [--all] [--force] [--json]
                                     manage Mako skills and startup hooks for external agents
  mako whoami [--json]              show active node, connection mode, session, and project context
  mako doctor [--json] [--ssh] [--bundle <out.zip>] [--anonymize]
                                     run health checks, list crash dumps, or export a redacted diagnostic bundle
  mako keymap [--check] [--json]    inspect GUI keyboard shortcuts, sequences, modal modes, and conflicts
  mako completion <shell>           print shell completions (bash, zsh, fish, powershell, nushell)

Daemon API & connected clients:
  mako api list [--json] [--offline] [--filter <substr>]
                                     list daemon RPC methods, min revisions, and live support
  mako api describe <method> [--json] [--offline]
                                     show request/response schemas, enums, and a call example
  mako api call [--node <node>] [--stream] [--limit <n>] [--timeout <dur>] <method> [json-body | @path | -]
                                     invoke a daemon RPC directly with JSON
  mako client [list] [--json]       list UI clients connected to the daemon
  mako client action [--client <id|name>] [--json] <action> [args...]
                                     trigger an opt-in UI action on a connected desktop client

Daemon (local background daemon lifecycle):
  mako daemon [status] [--json]     show local daemon status, PID, socket, and log path
  mako daemon start                 start the local daemon in the background
  mako daemon stop [--if-idle] [-kill-sessions] [-force] [--json]
                                     stop the local daemon gracefully (or only when idle with --if-idle)
  mako daemon restart [-force]      restart the local daemon
  mako daemon logs [-n 100] [-f]    show or follow the local daemon log (makod.log)
  mako daemon install [--ssh <host>] [--binary <path>] [--max-sessions <n>] [--max-detached-log-bytes <bytes>] [--dry-run] [--json]
                                     install and enable makod as a systemd, launchd, or Windows service
  mako daemon uninstall [--ssh <host>] [--dry-run] [--json]
                                     disable and remove the makod OS service

Keymap (GUI keyboard shortcuts, multi-step '>' sequences, and modal key modes):
  mako keymap [list|inspect] [--config <gui.json>] [--platform <os>] [--mode <name>] [--conflicts] [--check] [--json]
                                     show resolved normal and modal bindings and flag conflicts
  mako keymap conflicts [--config <gui.json>] [--platform <os>] [--mode <name>] [--json]
                                     list keymap conflicts and invalid bindings (exits 1 if any)
  mako keymap modes [--config <gui.json>] [--platform <os>] [--json]
                                     list configured named modal key modes

Projects:
  mako projects [list] [--json]     list workspace projects
  mako projects add <path|git-url> [-name <name>] [-dir <base-dir>] [-folder <name>] [-space <space>]
                                     add a local folder or clone a Git URL as a project
  mako projects dirs [add <path>|remove <path>|default <path>]
                                     list or configure default project storage directories

Routines (self-hosted scheduled & event-triggered agent runs):
  mako routines [list]              list configured routines
  mako routines add -name <name> -project <dir> -agent <target> (-schedule <cron> | -trigger forge_pr_opened|forge_ci_failed) -prompt <text> [-worktree] [-branch-prefix <prefix>]
                    [-allow-external] [-max-concurrent N] [-max-per-poll N] [-cooldown 10m]
                                     add a scheduled or Forge-triggered routine; the prompt is
                                     typed into the agent as it is (//meta-prompt calls are not expanded).
                                     Forge triggers run for the repository's own branches and members
                                     unless -allow-external, and give the event after the prompt as
                                     untrusted data
  mako routines remove <id|name>    remove a routine
  mako routines enable|disable <id|name>
                                     enable or disable a routine
  mako routines run <id|name>       trigger a routine immediately
  mako routines history [-limit N]  show recent routine runs

Remote SSH hosts:
  mako ssh [list]                   list configured remote SSH hosts
  mako ssh add <host> [-name <name>] [-user <user>] [-port <port>] [-key <path>] [-jump <host>] [-dir <path>] [-mode auto|daemon|direct]
                                     add a remote SSH host
  mako ssh remove <id-or-name>      remove a configured SSH host
  mako ssh enable|disable <id-or-name>
                                     enable or disable an SSH host
  mako ssh test <id-or-name|host>   test connectivity, platform, and installed agents
  mako ssh install <id-or-name|host> [-binary <path>] [-dest <remote-path>]
                                     install or update makod on a remote SSH host
  mako ssh discover                 list concrete Host aliases from ~/.ssh/config

Terminfo (Ghostty xterm-ghostty terminfo & OpenSSH fallback guard):
  mako terminfo [status] [--ssh-config <path>] [--terminfo-dir <dir>] [--json]
                                     show local terminfo availability, SSH fallback guard, and registered hosts
  mako terminfo setup [--ssh-config <path>] [--terminfo-dir <dir>] [--dry-run] [--json]
                                     install xterm-ghostty locally and configure OpenSSH TERM=xterm-256color fallback
  mako terminfo remove [--ssh-config <path>] [--json]
                                     remove the managed OpenSSH fallback guard block
  mako terminfo host install [--ssh-config <path>] [--port <p>] [--identity <key>] [--json] <host> [host...]
                                     compile xterm-ghostty on remote host(s) over SSH and register in local guard
  mako terminfo host list [--ssh-config <path>] [--json]
                                     list remote hosts registered in the SSH fallback guard
  mako terminfo host remove [--ssh-config <path>] [--json] <host> [host...]
                                     unregister remote host(s) from the SSH fallback guard

Devices (docs/devices.md: one node's devices, used from another):
  mako devices                      list the devices attached to every node
  mako borrow <device>              borrow a device for this node (or -node's),
                                     and print the environment that reaches it,
                                     as eval "$(mako borrow pixel)" takes it
  mako return <device>              give a borrowed device back
  mako leases                       list the devices this node (or -node) borrows

Access (trust runs one way: a node you let in can drive this one):
  mako access                       this node's keys, the nodes asking to be
                                     let in, and the keys let in
  mako request <node> [note]        ask another node to let this one in
  mako allow <node> [-owner]        let in a node that asked, by its own key,
                                     or with -owner by the SSH key vouching for it
  mako deny <node>                  drop a node's request
  mako pair                         show a pairing code, a QR code mako's
                                     Android app scans: the phone that reads
                                     it is let in at once
  mako join <link>                  join the node whose pairing code's link
                                     this is
  mako trust <public key line>      let a key in, as authorized_keys writes it
  mako revoke <fingerprint>         take a key out

Repository commands (a file a repository tracks that names commands for mako
to run on its own has them run only while you trust it as it reads):
  mako repo-trust [list]            list the command files trusted
  mako repo-trust show <file>       print a command file, and whether it is trusted
  mako repo-trust allow <file>      print a command file, ask, and trust it as it reads
  mako repo-trust revoke <file|repo>
                                     forget a file, or every file of a repository

Secrets (an env of an agent, profile, the shell or an MCP server's command may
name keychain://<service>/<account> or op://<vault>/<item>/<field> in place of a
secret, which is read only as the process that takes it starts):
  mako secrets set <service> <account>
                                     store a secret in the system's keychain, typed
                                     without echo, or piped on stdin
  mako secrets rm <service> <account>
                                     remove a secret stored with set
  mako secrets list                 list the secrets stored with set, never their values
  mako secrets approve              review and allow the commands a peer's sync
                                     changed, which read no secret until then

Meta prompts (reusable //name prompts and workflows across project, user, and builtin scopes):
  mako meta [list] [--project <dir>] [--all] [--json]
                                     list resolved meta prompts
  mako meta show <name> [--project <dir>] [--json]
                                     show metadata, trust status, and source of a meta prompt
  mako meta check [<name-or-file>...] [--project <dir>] [--json]
                                     validate meta prompts (front matter, syntax, and QuickJS)
  mako meta run <name> [args...] [--dry-run] [--project <dir>] [--session <id>] [--json]
                                     run a meta prompt, streaming progress to stderr
  mako meta migrate [--dry-run] [--force] [--with-agent <agent[:profile]>] [--yes] [--json]
                                     migrate legacy v1 prompt templates to Meta Prompts v2

Plugins (docs/plugins.md; each a folder of plugins/ in the configuration directory):
  mako plugins [--json]             list this node's plugins and how they stand
  mako plugins inspect <id> [--json] show a plugin's state, subscriptions, watchers and jobs
  mako plugins grant <id>           allow what a plugin asks for
  mako plugins deny <id>            refuse it, and stop the plugin
  mako plugins enable|disable|reload <id>
  mako plugins run <id> <command>   run a plugin's command
  mako plugins tools [id]           list tools contributed by plugins
  mako plugins migrate [<id>] [--with-agent <agent[:profile]>] [--json]
                                     list legacy api = 1 plugins or start an agent migration session
  mako plugins set <id> <key> [value] [--scope <scope>]
                                     set a plugin's setting (no value unsets it)
  mako plugins allow-agent <id> once|always
                                     let the agent a plugin asks to start start,
                                     or every one it starts from now on
  mako plugins deny-agent <id>      refuse the agent it asks to start
  mako plugins forget-agents <id>   have it ask again before every agent
  mako plugins search [query]       search this node's registries
  mako plugins install <id> [-registry <url>]
                                     install a plugin from a registry, which must be
                                     named when several list it
  mako plugins update|remove <id>   update or remove a plugin installed from one
  mako plugins registries [add <url>|remove <url>|refresh]
                                     list or change the registries this node reads

Publishing plugins (no daemon needed; docs/plugins.md, "Publishing"):
  mako plugins keygen <key-file>    make a publisher key, its private half in key-file
  mako plugins pack <folder> -key <key-file> [-o <package>]
                                     pack and sign a plugin's folder
  mako plugins sign <package> -key <key-file> [-o <package>]
                                     sign a package again with this key
  mako plugins verify <package> [-key <public key>]
                                     check a package and say what it is
  mako plugins index <registry-folder> <package> -url <download URL>
                                     list a package in a registry's index

Flags:
  -daemon <path>   the daemon's socket (default: the configuration directory's)
  -no-autostart    do not start the local daemon automatically when unreachable
  -node <id>       run on / target this node instead of the local one
  -project <dir>   working directory for a new session (default: cwd)
  -worktree        with run, start the session in a new git worktree
  -branch <name>   with run, branch name for the new worktree (implies -worktree)
  -setup-sync      with run -worktree, wait for setup_cmd even when worktree.toml sets setup_async = true
  -wait            with run, wait for the session to exit and return its exit status without attaching
  -device <dev>    with run, borrow a device for the session (repeatable,
                    or comma-separated)
`

func main() {
	if strings.EqualFold(strings.TrimSuffix(filepath.Base(os.Args[0]), ".exe"), "mako-open") {
		if err := run(append([]string{"open"}, os.Args[1:]...), "", true, "", "", false, "", false, false, nil); err != nil {
			fmt.Fprintln(os.Stderr, "mako-open:", protocol.Printable(err.Error()))
			os.Exit(1)
		}
		return
	}
	rawArgs := os.Args[1:]
	wantJSON := argsWantJSON(rawArgs)

	flag.CommandLine.Init("mako", flag.ContinueOnError)
	daemonAddr := flag.String("daemon", "", "the daemon's socket")
	noAutostart := flag.Bool("no-autostart", false, "do not start the local daemon automatically when unreachable")
	nodeID := flag.String("node", "", "target node ID")
	project := flag.String("project", "", "project directory")
	worktree := flag.Bool("worktree", false, "start run session in a new git worktree")
	branch := flag.String("branch", "", "branch name for the new worktree (implies -worktree)")
	setupSync := flag.Bool("setup-sync", false, "with -worktree, force synchronous setup_cmd completion")
	waitExit := flag.Bool("wait", false, "with run, wait for the session to exit and return its exit status")
	var devices deviceFlag
	flag.Var(&devices, "device", "a device to borrow for the session")
	if wantJSON {
		flag.CommandLine.SetOutput(io.Discard)
		flag.Usage = func() {}
	} else {
		flag.CommandLine.SetOutput(os.Stderr)
		flag.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	}
	if err := flag.CommandLine.Parse(rawArgs); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			if wantJSON {
				fmt.Fprint(os.Stdout, usage)
			}
			os.Exit(0)
		}
		if wantJSON {
			os.Exit(renderCLIError(os.Stderr, usageError(err), true))
		}
		os.Exit(exitUsage)
	}

	args := flag.Args()
	if len(args) == 0 {
		if wantJSON {
			os.Exit(renderCLIError(os.Stderr, usageErrorf("missing command"), true))
		}
		fmt.Fprint(os.Stderr, usage)
		os.Exit(exitUsage)
	}

	if err := run(args, *daemonAddr, !*noAutostart, *nodeID, *project, *worktree || strings.TrimSpace(*branch) != "", strings.TrimSpace(*branch), *setupSync, *waitExit, devices); err != nil {
		os.Exit(renderCLIError(os.Stderr, err, wantJSON))
	}
}

func maybeHandleOfflineHelp(args []string, stdout io.Writer) (bool, error) {
	if len(args) == 0 {
		return false, nil
	}
	switch args[0] {
	case "-h", "-help", "--help", "help":
		_, err := io.WriteString(stdout, usage)
		return true, err
	case "layout":
		return layoutHelpIfRequested(args[1:], stdout)
	case "events":
		return eventsHelpIfRequested(args[1:], stdout)
	case "ls":
		return lsHelpIfRequested(args[1:], stdout)
	case "nodes":
		return nodesHelpIfRequested(args[1:], stdout)
	case "projects":
		return projectsHelpIfRequested(args[1:], stdout)
	case "routines":
		return routinesHelpIfRequested(args[1:], stdout)
	case "agents":
		return agentsHelpIfRequested(args[1:], stdout)
	default:
		return false, nil
	}
}

func run(args []string, daemonAddr string, autoStart bool, nodeID, project string, useWorktree bool, branch string, setupSync bool, waitExit bool, devices []string) error {
	if args[0] == "__complete" {
		return completeCmd(args[1:], os.Stdout)
	}
	if args[0] == "completion" {
		return completionCmd(args[1:], os.Stdout)
	}
	if args[0] == "whoami" {
		return whoamiCmd(context.Background(), whoamiOptions{
			daemonAddr: daemonAddr,
			nodeRef:    nodeID,
			project:    project,
		}, args[1:], os.Stdout, os.Stderr)
	}
	if args[0] == "open" && openIsOfflineArgs(args[1:]) {
		return openOfflineCmd(args[1:], os.Stdout, os.Stderr)
	}
	if args[0] == "cp" && cpIsOfflineArgs(args[1:]) {
		return cpOfflineCmd(os.Stdout)
	}
	if args[0] == "doctor" {
		return doctorCmd(context.Background(), doctorOptions{
			daemonAddr: daemonAddr,
		}, args[1:], os.Stdout, os.Stderr)
	}
	if args[0] == "daemon" {
		return daemonCmd(args[1:], daemonAddr, os.Stdout, os.Stderr)
	}
	if args[0] == "acp" {
		return acpCmd(context.Background(), daemonAddr, autoStart, nodeID, project, args[1:], os.Stdout, os.Stderr)
	}
	if args[0] == "keymap" {
		return keymapCmd(args[1:], os.Stdout, os.Stderr)
	}
	if args[0] == "config" {
		return configCmd(context.Background(), daemonAddr, args[1:], os.Stdout)
	}
	if args[0] == "action" && len(args) > 1 && (args[1] == "-h" || args[1] == "--help" || args[1] == "help") {
		_, err := io.WriteString(os.Stdout, actionCmdUsage)
		return err
	}
	if args[0] == "skill" {
		return skillCmd(args[1:], os.Stdout, os.Stderr)
	}
	if args[0] == "api" {
		return apiCmd(context.Background(), apiCmdOptions{
			daemonAddr: daemonAddr,
			autoStart:  autoStart,
			nodeRef:    nodeID,
		}, args[1:], os.Stdin, os.Stdout, os.Stderr)
	}
	if args[0] == "client" {
		if handled, err := tryClientHelp(args[1:], os.Stdout); handled {
			return err
		}
	}
	if args[0] == "meta" && len(args) > 1 && (args[1] == "-h" || args[1] == "--help" || args[1] == "help") {
		_, err := io.WriteString(os.Stdout, metaCmdUsage)
		return err
	}
	if args[0] == "forward" && isForwardHelpArgs(args[1:]) {
		_, err := io.WriteString(os.Stdout, forwardCmdUsage)
		return err
	}
	if args[0] == "plugins" && len(args) > 1 && publishOps[args[1]] {
		return publish(args[1], args[2:])
	}
	if args[0] == "projects" && len(args) > 1 && args[1] == "dirs" {
		return projectsDirs(args[2:])
	}
	if handled, err := maybeHandleOfflineHelp(args, os.Stdout); handled {
		return err
	}
	if args[0] == "ssh" {
		return sshCmd(args[1:])
	}
	if args[0] == "terminfo" {
		return terminfoCmd(context.Background(), args[1:], os.Stdout, os.Stderr)
	}
	if args[0] == "secrets" {
		env, err := systemSecretsEnv()
		if err != nil {
			return err
		}
		return secretsCmd(env, args[1:])
	}
	cfg, err := config.Load()
	if err != nil {
		return err
	}

	if args[0] == "agents" {
		return listAgentsCmd(cfg, args[1:], os.Stdout)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	c, err := dialOrStartDaemon(ctx, daemonAddr, autoStart, os.Stderr)
	if err != nil {
		return err
	}
	defer c.Close()
	// -node takes the short IDs `mako nodes` and `mako ls` print.
	if nodeID, err = resolveNode(ctx, c, nodeID); err != nil {
		return err
	}

	switch args[0] {
	case "routines":
		return routinesCmd(ctx, c, nodeID, args[1:], os.Stdout)
	case "nodes":
		return listNodesCmd(ctx, c, args[1:], os.Stdout, os.Stderr)
	case "addrs":
		return printAddrs(c.Node())
	case "ls":
		return listSessionsCmd(ctx, c, args[1:], os.Stdout)
	case "layout":
		return layoutCmd(ctx, c, nodeID, project, args[1:], os.Stdout)
	case "events":
		return eventsCmd(ctx, c, nodeID, args[1:], os.Stdout)
	case "run":
		runOpts, err := parseRunCmdArgs(args[1:], useWorktree, branch, setupSync, waitExit)
		if err != nil {
			return err
		}
		return runAgentWithOptions(ctx, c, nodeID, project, runOpts, devices)
	case "send":
		return sendCmd(ctx, c, nodeID, args[1:], os.Stdin, os.Stderr)
	case "send-key":
		return sendKeyCmd(ctx, c, nodeID, args[1:], os.Stderr)
	case "capture":
		return captureCmd(ctx, c, nodeID, args[1:], os.Stdout, os.Stderr)
	case "wait":
		return waitCmd(ctx, c, nodeID, args[1:], os.Stderr)
	case "forward":
		return forwardCmd(ctx, daemonAddr, autoStart, c, nodeID, args[1:], os.Stdout, os.Stderr)
	case "worktree":
		return runWorktreeCmd(ctx, c, nodeID, args[1:])
	case "attach":
		if len(args) < 2 {
			return fmt.Errorf("attach needs a session ID")
		}
		if nodeID, err = sessionNode(ctx, c, nodeID, args[1]); err != nil {
			return err
		}
		return attachWithOpenWatch(ctx, c, &protocol.Attach{SessionId: args[1], NodeId: nodeID, Replay: true})
	case "open":
		return openCmd(ctx, c, nodeID, args[1:], os.Stdout, os.Stderr)
	case "cp":
		return cpCmd(ctx, c, args[1:], os.Stdout, os.Stderr)
	case "resume":
		return resumeCmd(ctx, c, nodeID, args[1:])
	case "kill":
		if len(args) < 2 {
			return fmt.Errorf("kill needs a session ID")
		}
		if nodeID, err = sessionNode(ctx, c, nodeID, args[1]); err != nil {
			return err
		}
		return c.Kill(ctx, &protocol.CloseSession{SessionId: args[1], NodeId: nodeID})
	case "access":
		return access(ctx, c, &protocol.Access{})
	case "request", "allow", "deny":
		var nodeRef, note string
		var owner bool
		if args[0] == "allow" {
			var err error
			nodeRef, owner, note, err = parseAllowArgs(args[1:])
			if err != nil {
				return err
			}
		} else {
			if len(args) < 2 {
				return fmt.Errorf("%s needs a node", args[0])
			}
			nodeRef = args[1]
			note = strings.Join(args[2:], " ")
		}
		node, err := findNode(ctx, c, nodeRef)
		if err != nil {
			return err
		}
		return access(ctx, c, &protocol.Access{Op: args[0], NodeId: node, Owner: owner, Note: note})
	case "pair":
		info, err := c.Access(ctx, &protocol.Access{Op: "pair"})
		if err != nil {
			return err
		}
		return printPairing(info.GetPairing())
	case "join":
		if len(args) < 2 {
			return fmt.Errorf("join needs a pairing code's link")
		}
		info, err := c.Access(ctx, &protocol.Access{Op: "join", Key: args[1], Note: strings.Join(args[2:], " ")})
		if err != nil {
			return err
		}
		fmt.Printf("asked %s with its pairing code\n", info.GetJoined())
		return nil
	case "trust":
		if len(args) < 2 {
			return fmt.Errorf("trust needs a public key")
		}
		return access(ctx, c, &protocol.Access{Op: "add", Key: strings.Join(args[1:], " ")})
	case "revoke":
		if len(args) < 2 {
			return fmt.Errorf("revoke needs a key's fingerprint")
		}
		return access(ctx, c, &protocol.Access{Op: "revoke", Key: args[1]})
	case "repo-trust":
		return repoTrust(ctx, c.RepoTrust, nodeID, args[1:], os.Stdin, os.Stdout)
	case "devices":
		return listDevices(ctx, c)
	case "borrow":
		if len(args) < 2 {
			return fmt.Errorf("borrow needs a device")
		}
		return borrow(ctx, c, nodeID, args[1])
	case "return":
		if len(args) < 2 {
			return fmt.Errorf("return needs a device")
		}
		return giveBack(ctx, c, nodeID, args[1])
	case "leases":
		return listLeases(ctx, c, nodeID)
	case "rename":
		if len(args) < 2 {
			return fmt.Errorf("rename needs a session ID")
		}
		if nodeID, err = sessionNode(ctx, c, nodeID, args[1]); err != nil {
			return err
		}
		_, err := c.Rename(ctx, &protocol.RenameSession{SessionId: args[1], NodeId: nodeID, Name: strings.Join(args[2:], " ")})
		return err
	case "goal":
		return goalCmd(ctx, c, nodeID, args[1:])
	case "action":
		return actionCmd(ctx, c, nodeID, project, args[1:], os.Stdout, os.Stderr)
	case "meta":
		return metaCmd(ctx, c, nodeID, project, args[1:], os.Stdin, os.Stdout, os.Stderr)
	case "plugins":
		return plugins(ctx, c, nodeID, args[1:])
	case "projects":
		return projectsCmd(ctx, c, cfg, nodeID, args[1:])
	case "client":
		return clientCmd(ctx, c, nodeID, args[1:], os.Stdout)
	default:
		return usageErrorf("unknown command %q", args[0])
	}
}

func parseAllowArgs(args []string) (node string, owner bool, note string, err error) {
	fs := flag.NewFlagSet("allow", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	ownerFlag := fs.Bool("owner", false, "trust the SSH key vouching for the node")
	flagArgs := args
	var tail []string
	for i, a := range args {
		if a == "--" {
			flagArgs = args[:i]
			tail = args[i+1:]
			break
		}
	}
	pos, err := parseInterleaved(fs, flagArgs)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			_ = writeFlagUsage(os.Stdout, "Usage: mako allow [--owner] <node> [note...]", fs)
		}
		return "", false, "", err
	}
	pos = append(pos, tail...)
	if len(pos) == 0 {
		return "", false, "", fmt.Errorf("allow needs a node")
	}
	return pos[0], *ownerFlag, strings.Join(pos[1:], " "), nil
}

func dialOrStartDaemon(ctx context.Context, daemonAddr string, autoStart bool, stderr io.Writer) (*client.Client, error) {
	dialCtx, dialCancel := context.WithTimeout(ctx, 5*time.Second)
	c, err := client.Dial(dialCtx, daemonAddr)
	dialCancel()
	if err == nil {
		return c, nil
	}
	if !autoStart || daemonAddr != "" || os.Getenv("MAKO_NO_AUTOSTART") == "1" {
		return nil, unreachableErrorf("cannot reach daemon (start it with `mako daemon start` or `makod`): %w", err)
	}
	fmt.Fprintln(stderr, "mako: starting local daemon...")
	startCtx, startCancel := context.WithTimeout(ctx, 15*time.Second)
	_, startErr := daemonctl.Start(startCtx, localDaemonStartOptions(""))
	startCancel()
	if startErr != nil {
		return nil, unreachableErrorf("cannot reach daemon (%v) and failed to start local daemon: %w", err, startErr)
	}
	retryCtx, retryCancel := context.WithTimeout(ctx, 5*time.Second)
	defer retryCancel()
	c, retryErr := client.Dial(retryCtx, daemonAddr)
	if retryErr != nil {
		return nil, unreachableErrorf("daemon started, but could not connect: %w", retryErr)
	}
	return c, nil
}

// sessionNode finds the node that owns sessionID when -node was not given, so
// any session shown by ls can be attached or killed by ID alone.
func sessionNode(ctx context.Context, c *client.Client, nodeID, sessionID string) (string, error) {
	if nodeID != "" {
		return nodeID, nil
	}
	sessions, err := c.Sessions(ctx)
	if err != nil {
		return "", err
	}
	for _, s := range sessions {
		if s.GetId() == sessionID {
			return s.GetNodeId(), nil
		}
	}
	return "", notFoundErrorf("unknown session %q", sessionID)
}

// outdatedNote warns of an SSH host whose running makod is older than the
// one installed there, or older than this build's protocol, or "" for any
// other node.
func outdatedNote(n *protocol.Node) string {
	for _, f := range n.GetFeatures() {
		rest, ok := strings.CutPrefix(f, sshremote.FeatureSSHDaemonOutdated)
		if !ok || (rest != "" && rest[0] != '=') {
			continue
		}
		installed := strings.TrimPrefix(rest, "=")
		running := cmp.Or(n.GetVersion(), "an older build")
		if installed != "" && installed != n.GetVersion() {
			return fmt.Sprintf("warning: %s runs makod %s, not %s: restart that makod to use the installed binary (its sessions stop with it)", n.GetName(), running, installed)
		}
		if n.Outdated() {
			return fmt.Sprintf("warning: %s runs makod %s (protocol revision %d < %d): upgrade makod on that host (`mako ssh install`) and restart it (its sessions stop with it)", n.GetName(), running, n.GetRevision(), protocol.Revision)
		}
		return fmt.Sprintf("warning: %s runs an outdated makod %s: upgrade makod on that host and restart it (its sessions stop with it)", n.GetName(), running)
	}
	return ""
}

// legacyDaemonNote warns of an SSH host where a makod an older build
// started for SSH alone still runs beside the one in use, or "" for any
// other node.
func legacyDaemonNote(n *protocol.Node) string {
	home := sshremote.LegacyDaemonHome(n)
	if home == "" {
		return ""
	}
	return fmt.Sprintf("warning: %s still runs a makod an older mako started in %s: it can keep the mesh port from the makod in use and show as a node of its own that lets no one in; stop it on that host with `%s` (its sessions stop with it)",
		n.GetName(), home, sshremote.LegacyDaemonStopCommand(home))
}

// trustLabel says how the daemon and n stand, and which of nodes it
// reaches n through.
func trustLabel(n *protocol.Node, nodes []*protocol.Node) string {
	if n.Standing() == protocol.StandingVia {
		via := short(n.GetVia())
		for _, o := range nodes {
			if o.GetId() == n.GetVia() {
				via = o.GetName()
			}
		}
		return "through " + via
	}
	return map[string]string{
		protocol.StandingSelf: "-",
		protocol.StandingBoth: "both ways",
		protocol.StandingUs:   "lets us in",
		protocol.StandingThem: "let in here",
		protocol.StandingNone: "none",
	}[n.Standing()]
}

// findNode resolves a node by its ID, the start of it, or its name.
func findNode(ctx context.Context, c *client.Client, ref string) (string, error) {
	nodes, err := c.Nodes(ctx)
	if err != nil {
		return "", err
	}
	id, n := matchNode(nodes, ref)
	if n == 0 {
		return "", notFoundErrorf("unknown node %q", ref)
	}
	if n != 1 {
		return "", fmt.Errorf("no single node %q", ref)
	}
	return id, nil
}

// matchNode finds the node ref names among nodes: first by exact ID, then by
// unique exact name, or finally by unique ID prefix, as `mako nodes` and
// `mako ls` print it shortened. It returns the node's ID and how many nodes
// ref could name: 1 when it names one.
func matchNode(nodes []*protocol.Node, ref string) (string, int) {
	if ref == "" {
		return "", 0
	}
	for _, n := range nodes {
		if id := n.GetId(); id != "" && id == ref {
			return id, 1
		}
	}
	var byName []string
	seenName := make(map[string]struct{})
	for _, n := range nodes {
		if id := n.GetId(); id != "" && n.GetName() == ref {
			if _, ok := seenName[id]; !ok {
				seenName[id] = struct{}{}
				byName = append(byName, id)
			}
		}
	}
	if len(byName) == 1 {
		return byName[0], 1
	}
	if len(byName) > 1 {
		return "", len(byName)
	}
	var found []string
	seenPrefix := make(map[string]struct{})
	for _, n := range nodes {
		if id := n.GetId(); id != "" && strings.HasPrefix(id, ref) {
			if _, ok := seenPrefix[id]; !ok {
				seenPrefix[id] = struct{}{}
				found = append(found, id)
			}
		}
	}
	if len(found) == 1 {
		return found[0], 1
	}
	return "", len(found)
}

// resolveNodeRef resolves a -node reference against localID and nodes: exact
// localID match first, then matchNode (exact ID, unique exact name, unique ID
// prefix). Empty ref returns ("", 0).
func resolveNodeRef(localID string, nodes []*protocol.Node, ref string) (id string, matches int) {
	if ref == "" {
		return "", 0
	}
	if localID != "" && ref == localID {
		return localID, 1
	}
	return matchNode(nodes, ref)
}

// resolveNode is the node ID -node names. A short ID or a name is read as
// findNode reads one; a reference no node matches goes to the daemon as
// given, which says it knows no such node.
func resolveNode(ctx context.Context, c *client.Client, ref string) (string, error) {
	localID := c.Node().GetId()
	if ref == "" || (localID != "" && ref == localID) {
		return ref, nil
	}
	nodes, err := c.Nodes(ctx)
	if err != nil {
		return "", err
	}
	id, n := resolveNodeRef(localID, nodes, ref)
	switch {
	case n == 1:
		return id, nil
	case n > 1:
		return "", fmt.Errorf("-node %q names %d nodes; give more of its ID", ref, n)
	}
	return ref, nil
}

// access makes an access change, or none, and prints where things stand.
func access(ctx context.Context, c *client.Client, req *protocol.Access) error {
	info, err := c.Access(ctx, req)
	if err != nil {
		return err
	}
	if req.GetOp() == "request" {
		fmt.Println("asked; the node's own front-end answers")
		return nil
	}
	fmt.Println("This node's key (another node lets it in with this line):")
	fmt.Println("  " + info.GetKey().GetLine())
	if o := info.GetOwner(); o != nil {
		fmt.Println("Vouched for by the SSH key", o.GetFingerprint())
	}
	if len(info.GetRequests()) > 0 {
		fmt.Println("\nAsking to be let in:")
		w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
		fmt.Fprintln(w, "  NODE\tNAME\tKEY\tSSH KEY\tNOTE")
		for _, r := range info.GetRequests() {
			fmt.Fprintf(w, "  %s\t%s\t%s\t%s\t%s\n", short(r.GetNode().GetId()), r.GetNode().GetName(), r.GetKey().GetFingerprint(), r.GetOwner().GetFingerprint(), r.GetNote())
		}
		w.Flush()
	}
	fmt.Println("\nLet in:")
	if len(info.GetKeys()) == 0 {
		fmt.Println("  no key yet")
	}
	for _, k := range info.GetKeys() {
		if k.GetSource() != "" {
			fmt.Printf("  %s  %s  (from %s)\n", k.GetFingerprint(), k.GetComment(), k.GetSource())
			continue
		}
		fmt.Printf("  %s  %s\n", k.GetFingerprint(), k.GetComment())
	}
	return nil
}

// printPairing prints a pairing code as a QR code a camera reads off the
// terminal, two modules a character, with its link and when it runs out.
func printPairing(p *protocol.Pairing) error {
	code, err := qr.Encode(p.GetLink(), qr.M)
	if err != nil {
		return err
	}
	// Black on white whatever the terminal's theme, as cameras read it
	// best, with a quiet zone of white around it.
	const quiet = 2
	var b strings.Builder
	for y := -quiet; y < code.Size+quiet; y += 2 {
		b.WriteString("\x1b[38;5;16;48;5;231m")
		for x := -quiet; x < code.Size+quiet; x++ {
			top, bottom := code.Black(x, y), code.Black(x, y+1)
			switch {
			case top && bottom:
				b.WriteString("█")
			case top:
				b.WriteString("▀")
			case bottom:
				b.WriteString("▄")
			default:
				b.WriteString(" ")
			}
		}
		b.WriteString("\x1b[0m\n")
	}
	fmt.Print(b.String())
	fmt.Println("\nScan it in mako's Android app: Computers ▸ Scan QR code. Or, on another node:")
	fmt.Println("  mako join '" + p.GetLink() + "'")
	fmt.Println("Valid until", protocol.TimeOf(p.GetExpires()).Local().Format("15:04"), "and for one node.")
	return nil
}

// printAddrs prints where node is on IVNP: its .b32.i2p address followed by
// any local host:port hints.
func printAddrs(node *protocol.Node) error {
	if node.GetPeerId() == "" {
		return fmt.Errorf("%s does not run IVNP", node.GetName())
	}
	for _, a := range node.DialAddrs() {
		fmt.Println(a)
	}
	return nil
}

// resolveProjectPath resolves the target project directory following `mako run`
// precedence: explicit -project flag, falling back to cwd (or os.Getwd when
// cwd is empty). For local targets it expands a leading ~ and returns a
// cleaned absolute path; for remote targets it cleans lexically without
// resolving against the local filesystem.
func resolveProjectPath(flagProject, cwd string, remote bool) (path, source string, err error) {
	raw := strings.TrimSpace(flagProject)
	if raw != "" {
		source = "flag"
	} else {
		raw = cwd
		if raw == "" {
			raw, err = os.Getwd()
			if err != nil {
				return "", "", err
			}
		}
		source = "cwd"
	}
	if raw == "" {
		return "", "", nil
	}
	if remote && (source == "flag" || isRemoteAbsPath(raw)) {
		return cleanRemotePath(raw), source, nil
	}
	abs, err := filepath.Abs(expandHome(raw))
	if err != nil {
		return "", "", err
	}
	return filepath.Clean(abs), source, nil
}

func runAgent(ctx context.Context, c *client.Client, nodeID, project string, useWorktree bool, branch string, setupSync bool, wait bool, timeout time.Duration, target string, extra, devices []string) error {
	return runAgentWithOptions(ctx, c, nodeID, project, runCmdArgs{
		agent:       target,
		extraArgs:   extra,
		useWorktree: useWorktree,
		branch:      branch,
		setupSync:   setupSync,
		wait:        wait,
		timeout:     timeout,
	}, devices)
}

func runAgentWithOptions(ctx context.Context, c *client.Client, nodeID, project string, opts runCmdArgs, devices []string) error {
	agent, profile := agentspec.SplitTarget(opts.agent)
	// "mako run <agent> -- args" separates agent arguments; the separator
	// itself is not one of them.
	extra := opts.extraArgs
	if len(extra) > 0 && extra[0] == "--" {
		extra = extra[1:]
	}
	isRemote := nodeID != "" && c.Node() != nil && nodeID != c.Node().GetId()
	abs, _, err := resolveProjectPath(project, "", isRemote)
	if err != nil {
		return err
	}
	cols, rows := client.WindowSize()

	if opts.wait {
		if err := ensureRevisionSupport(ctx, c, nodeID, protocol.RevisionTerminalIO, "run --wait"); err != nil {
			return err
		}
	}
	if opts.autoName {
		if err := ensureRevisionSupport(ctx, c, nodeID, protocol.RevisionAutoName, "run --auto-name"); err != nil {
			return err
		}
	}

	req := &protocol.OpenSession{
		Devices:  devices,
		NodeId:   nodeID,
		Agent:    agent,
		Profile:  profile,
		Project:  abs,
		Args:     extra,
		Cols:     uint32(cols),
		Rows:     uint32(rows),
		AutoName: opts.autoName,
	}
	openCtx := ctx
	if opts.useWorktree {
		wt := &protocol.Worktree{Branch: opts.branch}
		if opts.setupSync {
			wt.SetupAsync = new(false)
		}
		req.Worktree = wt
		// The node makes the worktree first, the repository's setup_cmd
		// included, which takes longer than a node waits for another's
		// reply to a request with no deadline.
		var cancel context.CancelFunc
		openCtx, cancel = context.WithTimeout(ctx, worktreeOpenWait)
		defer cancel()
	}
	info, err := c.Open(openCtx, req)
	if err != nil {
		return err
	}
	fmt.Fprint(os.Stderr, repoHooksNotice(ctx, c.RepoTrust, nodeID, info))
	fmt.Fprintf(os.Stderr, "[mako] session %s on %s\r\n", info.GetId(), short(info.GetNodeId()))
	fmt.Fprint(os.Stderr, skippedHooksNotice(nodeID, info.GetWorktree()))
	if opts.wait {
		if target := info.GetNodeId(); target != "" && target != nodeID {
			if err := ensureRevisionSupport(ctx, c, target, protocol.RevisionTerminalIO, "run --wait"); err != nil {
				return err
			}
		}
		return waitExit(ctx, c, info.GetNodeId(), info.GetId(), opts.timeout)
	}
	return attachWithOpenWatch(ctx, c, &protocol.Attach{SessionId: info.GetId(), NodeId: nodeID, Replay: false})
}

// worktreeOpenWait is how long mako run waits for a session that starts
// in a new worktree: what making the worktree can take, and its start.
const worktreeOpenWait = gitops.WorktreeTimeout + 30*time.Second

// skippedHooksNotice says, for a worktree made without its repository's
// setup_cmd, which file was not trusted and how to trust it; "" for any
// other.
func skippedHooksNotice(nodeID string, w *protocol.Worktree) string {
	f := w.GetSkippedHooks()
	if f == "" {
		return ""
	}
	return fmt.Sprintf("[mako] the setup_cmd of %s did not run: the file is not trusted as it reads\r\n"+
		"[mako] review it and trust it with: %s\r\n", protocol.Printable(f), protocol.Printable(repotrust.AllowCommand(nodeID, f)))
}

func short(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func parseResumeArgs(args []string) (sessionID string, attach bool, err error) {
	for _, a := range args {
		switch {
		case a == "-attach" || a == "--attach":
			attach = true
		case strings.HasPrefix(a, "-"):
			return "", false, fmt.Errorf("unknown flag %q", a)
		case sessionID == "":
			sessionID = a
		default:
			return "", false, fmt.Errorf("unexpected argument %q", a)
		}
	}
	if sessionID == "" {
		return "", false, fmt.Errorf("resume needs a session ID")
	}
	return sessionID, attach, nil
}

func resumeCmd(ctx context.Context, c *client.Client, nodeID string, args []string) error {
	sessionID, attach, err := parseResumeArgs(args)
	if err != nil {
		return err
	}
	if nodeID, err = sessionNode(ctx, c, nodeID, sessionID); err != nil {
		return err
	}
	info, err := c.Resume(ctx, &protocol.ResumeSession{SessionId: sessionID, NodeId: nodeID})
	if err != nil {
		return err
	}
	if attach {
		fmt.Fprintf(os.Stderr, "[mako] resumed %s on %s\r\n", info.GetId(), short(info.GetNodeId()))
		return attachWithOpenWatch(ctx, c, &protocol.Attach{SessionId: info.GetId(), NodeId: nodeID, Replay: true})
	}
	fmt.Printf("resumed %s (%s)\n", info.GetId(), info.GetState())
	return nil
}

func goalCmd(ctx context.Context, c *client.Client, nodeID string, args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("goal needs a session ID")
	}
	sessionID := args[0]
	if len(args) == 1 {
		sessions, err := c.Sessions(ctx)
		if err != nil {
			return err
		}
		for _, s := range sessions {
			if s.GetId() != sessionID {
				continue
			}
			printGoalStatus(s.GetGoal())
			return nil
		}
		return notFoundErrorf("unknown session %q", sessionID)
	}
	var err error
	if nodeID, err = sessionNode(ctx, c, nodeID, sessionID); err != nil {
		return err
	}
	action := strings.ToLower(args[1])
	req := &protocol.GoalAction{NodeId: nodeID, SessionId: sessionID, Action: action}
	switch action {
	case protocol.GoalActionSet, protocol.GoalActionEdit:
		if len(args) < 3 {
			return fmt.Errorf("goal %s needs an objective", action)
		}
		req.Objective = strings.Join(args[2:], " ")
	case protocol.GoalActionClear:
	default:
		return fmt.Errorf("unknown goal action %q (use set, edit, or clear)", args[1])
	}
	info, err := c.GoalAction(ctx, req)
	if err != nil {
		return err
	}
	printGoalStatus(info.GetGoal())
	return nil
}

func printGoalStatus(g *protocol.GoalStatus) {
	if g == nil {
		fmt.Println("no goal")
		return
	}
	switch g.GetStatus() {
	case protocol.GoalActive:
		if ps := g.GetProviderStatus(); ps != "" && ps != protocol.GoalActive {
			fmt.Printf("active (%s): %s\n", ps, g.GetText())
			return
		}
		fmt.Printf("active: %s\n", g.GetText())
	default:
		if r := g.GetReason(); r != "" {
			fmt.Printf("%s (%s)\n", g.GetStatus(), r)
			return
		}
		fmt.Println(g.GetStatus())
	}
}

func ago(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return time.Since(t).Truncate(time.Second).String()
}
