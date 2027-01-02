# mako usage reference

[English README](../README.md) · [한국어 README](../README.ko.md)

## Command line

```sh
mako nodes [--json]           # the machines on the mesh
mako agents [--json]          # the agents and profiles this machine can start
mako acp presets              # built-in ACP CLI presets (copilot, opencode-acp, gemini-acp, goose-acp, claude-acp)
mako acp sessions copilot     # discover external ACP sessions via session/list
mako acp import copilot <id>  # import an external ACP session into mako
mako acp install copilot --url <https-url> --sha256 <hex> --configure
                              # install a SHA-256 verified ACP binary into ~/.mako/bin
mako run claude               # start Claude in the current folder, and attach
mako run -auto-name claude    # ...and name the session from its first task prompt
mako -worktree run claude     # ...in a new isolated git worktree
mako -branch feat/x run claude # ...in a new git worktree on branch feat/x
mako run claude:opus          # ...with its "opus" profile
mako -node <id> run codex     # ...on another machine
mako ls [--json]              # every session on the mesh
mako attach <session-id>      # pick a session up again
mako send <session-id> "ls" --enter # send text to a session terminal
mako send-key <session-id> Ctrl+C   # send named key presses to a session terminal
mako capture <session-id> --format text # dump screen and scrollback (text, html, vt)
mako wait <session-id>        # block until a session exits and return its exit code
mako forward -L 8080:3000 <node> # forward local TCP port or Unix socket (-L) or reverse (-R)
mako forward --auto --open <session-id> # detect listening port in session and open locally
mako forward ssh-agent <session-id> # attach local SSH_AUTH_SOCK to a live session without restarting shells
mako run --wait shell -- -c 'go test ./...' # run a command and return its exit code
mako rename <session-id> api  # name it
mako kill <session-id>        # end it
mako layout [show] [--json]   # inspect the active workspace pane tree or window layout
mako layout split -h          # split the focused pane horizontally (or -v vertically)
mako layout focus right       # focus a pane, session, or direction (left|right|up|down|next|prev)
mako layout zoom [--toggle]   # maximize or restore a pane within its layout
mako layout move <a> <b>      # move a session or pane (--position left|right|top|bottom|tab)
mako layout swap <a> <b>      # swap two panes or session tabs in place
mako layout resize --ratio 0.6 # adjust a pane split ratio (--ratio or --delta)
mako events --json            # stream live daemon, node, session, and layout events as NDJSON
mako daemon [status] [--json] # inspect or control the local daemon
mako projects [list] [--json] # manage tracked projects in the workspace
mako addrs                    # this daemon's addresses, to give other nodes
mako devices                  # devices attached to the mesh's machines
eval "$(mako borrow pixel)"   # use another machine's Android device with adb here
mako -device pixel run claude # ...or give it to an agent
mako access                   # this machine's key, requests, and the keys let in
mako request <node> [note]    # ask another machine to let this one in
mako allow <node>             # let in a machine that asked
mako open <url|path|node:path> # open URL or file locally (auto-tunnels remote localhost)
eval "$(mako open --env)"     # set BROWSER=mako-open for CLI OAuth flows
mako cp [-rp] <src>... <dst>  # atomic scp-style file & directory copy across nodes
mako whoami [--json]          # current node, connection mode, session, and project
mako action list [--json]     # list custom actions registered in $MAKO_HOME/actions.js
mako action run <id> [--input <val>...] [--json] # run a custom action
mako config check [--json]    # validate config.json, gui.json, and actions.js
mako doctor [--json] [--ssh] [--bundle diag.zip] [--anonymize]
                              # health checks, recent crash reports, and secret-redacted diagnostic bundle
mako skill [status|setup|remove] # manage Mako skills and hooks for external agents
mako keymap [--check] [--json] # inspect GUI shortcuts, sequences, modal modes, and conflicts
mako api list                 # inspect live makod RPC methods, min revisions, and support
mako api describe list_dir    # show request/response schema, enums, and call example
mako api call list_dir '{"path":"."}' # invoke any daemon RPC directly with JSON
mako client list              # list connected UI clients (such as mako-gui)
mako client action zoom-pane  # trigger an opt-in UI action on a connected desktop client
mako completion <shell>       # generate completions (bash, zsh, fish, powershell, nushell)
mako terminfo setup           # install xterm-ghostty terminfo locally and add SSH fallback guard
mako terminfo host install <host> # compile xterm-ghostty on a remote SSH host and exempt it from fallback
mako routines                 # this daemon's scheduled and Forge-triggered agent runs
mako daemon install [--ssh <host>] # install makod as a boot/logon OS service
mako daemon stop --if-idle    # stop makod only when no sessions or clients are active
```

### Stopping and restarting the local daemon

`mako daemon stop` and `mako daemon restart` keep running local agent
sessions alive. Each agent runs under a `mako-core` session core that
stays up even if `makod` crashes or you replace it during an upgrade.
When `makod` starts again, it automatically reattaches to those sessions.
After a stop, run `mako daemon start` to bring the daemon back.

To stop the daemon **only when idle** (no running sessions and no
connected CLI, GUI, mobile, or AHP client streams), run
`mako daemon stop --if-idle` (add `--json` for structured output). If any
session or client stream is active, `makod` stays up and `mako` exits with
status `1`, reporting the active session and client counts.

To stop the daemon and close **all running local sessions**, run
`mako daemon stop --kill-sessions`. This also cleans up the session
cores. If `makod` has already exited, the command contacts the cores
directly. If `makod` is unresponsive, use
`mako daemon stop --kill-sessions --force` to terminate it and clean up
the cores. On its own, `--force` allows the CLI to terminate a stuck
daemon while keeping sessions alive.

#### Installing `makod` as an OS service

Use `mako daemon install` and `mako daemon uninstall` to configure
boot/logon startup locally or on a remote SSH machine (`--ssh <host>`):

```sh
mako daemon install                                   # install & start on this machine
mako daemon install --ssh buildbox                    # install & start on a remote SSH host
mako daemon install --max-sessions 16 --max-detached-log-bytes 4194304
mako daemon install --dry-run                         # preview unit/plist and commands
mako daemon uninstall [--ssh <host>]                  # disable and remove the service
```

- **Linux (`systemd` user unit)**: writes
  `~/.config/systemd/user/makod.service` with `Restart=on-failure` and
  `KillMode=process`, then runs `systemctl --user daemon-reload`,
  `systemctl --user enable makod.service`, and
  `systemctl --user restart makod.service`. Setting `KillMode=process`
  preserves `mako-core` session cores across daemon restarts instead of
  terminating the entire cgroup (if you author a custom system or user
  unit manually, include `KillMode=process` under `[Service]`). On
  headless SSH servers, `mako daemon install` also checks `loginctl` user
  lingering and warns if `sudo loginctl enable-linger $USER` is needed for
  boot/logged-out persistence.
- **macOS (`launchd` LaunchAgent)**: writes
  `~/Library/LaunchAgents/org.gosuda.makod.plist` with `RunAtLoad`,
  `KeepAlive` (`SuccessfulExit = false`), `AbandonProcessGroup`, and
  `StandardOutPath` / `StandardErrorPath` pointing at `makod.log`, then
  bootstraps `gui/<uid>`.
- **Windows (Scheduled Task or Windows Service)**: with `--windows-mode
  auto` (the default) or `--windows-mode task`, installs a per-user
  `ONLOGON` Scheduled Task (`MakoDaemon`) so `makod` runs under your user
  account with `%APPDATA%\mako`, your SSH keys, and your agent credentials.
  Pass `--windows-mode service` only when running an administrator-installed
  binary from a protected system path (such as `C:\Program Files\Mako\makod.exe`)
  as a `NT AUTHORITY\LocalService` Windows Service (`makod -windows-service`).

#### Resource limits

`makod` supports optional guardrails for headless servers and shared build
machines, configured either in `config.json` or via CLI flags (flags with
values `> 0` override `config.json`):

```json
{
  "limits": {
    "max_sessions": 16,
    "max_detached_log_bytes": 4194304
  }
}
```

- `-max-sessions <n>` / `limits.max_sessions`: caps concurrent active
  sessions on the daemon (`0` = unlimited). New launches over the limit
  are refused until an active session exits.
- `-max-detached-log-bytes <bytes>` / `limits.max_detached_log_bytes`:
  caps per-session detached output retention:
  - PTY sessions: caps the `mako-core` detached replay ring buffer (`0` =
    default `4 MiB` ring) and the daemon's in-memory terminal scrollback.
  - Exec and stdio ACP cores: caps the `mako-core` stderr diagnostic ring
    (up to its `64 KiB` default) and the detached stdio ACP RPC queue
    (`0` = default `8 MiB`, minimum `64 KiB`).

### Ghostty terminfo and OpenSSH fallback guard

When connecting over OpenSSH from a Ghostty terminal (`TERM=xterm-ghostty`)
to remote hosts that lack the `xterm-ghostty` terminfo entry, remote shells
and TUI tools can report `unknown terminal type` or mis-handle keys and
colors. `mako terminfo` automates local compilation, safe fallback for
unprovisioned hosts, and one-step remote installation:

```sh
mako terminfo setup [--ssh-config <path>] [--terminfo-dir <dir>] [--dry-run] [--json]
mako terminfo [status] [--ssh-config <path>] [--terminfo-dir <dir>] [--json]
mako terminfo remove [--ssh-config <path>] [--json]

mako terminfo host install [--ssh-config <path>] [--port <p>] [--identity <key>] [--json] <host> [host...]
mako terminfo host list [--ssh-config <path>] [--json]
mako terminfo host remove [--ssh-config <path>] [--json] <host> [host...]
```

- **`mako terminfo setup`** compiles the embedded `xterm-ghostty` terminfo
  entry locally via `tic -x -o <dir> -` (defaulting to `~/.terminfo` so it
  never modifies app bundles or system directories pointed to by `$TERMINFO`,
  or skipping compilation gracefully when `xterm-ghostty` is already available
  and `tic` is absent) and writes a managed OpenSSH guard snippet
  (`~/.ssh/mako_terminfo_config`, mode `0600`) included near the top of
  `~/.ssh/config` inside a `# BEGIN MAKO TERMINFO` / `# END MAKO TERMINFO`
  block. When `TERM=xterm-ghostty`, any SSH host not registered in the guard
  receives `SetEnv TERM=xterm-256color` during OpenSSH's `Match final` pass.
  Because OpenSSH's `SetEnv` uses first-obtained-value semantics, if a user
  `Host` block already sets `SetEnv` without `TERM=`, OpenSSH ignores the
  `Match final` fallback for that host; `mako terminfo status` and `setup`
  surface a warning when such directives are detected.
- **`mako terminfo host install <host>...`** connects to each host over `ssh`,
  pipes the canonical `xterm-ghostty` terminfo source into `tic -x -`,
  verifies remote compilation succeeded, and atomically registers the host
  pattern in the local guard so connections to that host keep
  `TERM=xterm-ghostty`.
- **`mako terminfo status`**, **`host list`**, **`host remove`**, and
  **`remove`** inspect or cleanly undo the managed guard without altering
  existing user SSH rules.

### Layout control

`mako layout` inspects and mutates workspace pane trees directly through the
daemon's workspace CRDT, so connected `mako-gui` windows update immediately:

```sh
mako layout show [--space <space>] [--context <ctx>] [--all] [--json]
mako layout show --window default [--json]
mako layout split [-h|-v|--direction horizontal|vertical] [--ratio 0.5] [--target <pane-or-session>] [--session <session-id>] [--json]
mako layout focus <pane-id|session-id|left|right|up|down|next|prev> [--json]
mako layout zoom [--on|--off|--toggle] [<pane-id|session-id>] [--json]
mako layout move <src-pane-or-session> <dst-pane-or-target> [--position left|right|top|bottom|tab] [--json]
mako layout swap <pane-or-session-a> <pane-or-session-b> [--json]
mako layout resize [<pane-or-split-id>] <--ratio <0.1..0.9> | --delta <+/-float>> [--json]
```

- When `mako layout split` is called without `--session`, it opens a new `shell`
  session in the target pane's node and project folder and places it into the
  newly split pane.
- Targets accept numeric pane IDs (`2`, `#2`, `pane:2`), session IDs (exact or
  unique prefix), or session names; `resize` also accepts `split:<id>`.
- Inside a Mako session (`MAKO_SESSION_ID`), `mako layout` automatically
  defaults to the layout and pane containing that session unless `--space` or
  `--context` overrides it.

### Live NDJSON event streaming

`mako events` subscribes to live daemon state updates and writes one event per
line, flushed immediately:

```sh
mako events --json
mako events --json --type 'session.*' --limit 10
mako events --json --session <session-id> --node <node>
```

Emitted event `type` values:

- `daemon.connected` — initial handshake with the connected daemon (`daemon` info).
- `node.added`, `node.updated`, `node.removed` — mesh peer transitions.
- `session.created` — a new session appeared (`agent`, `profile`, `project`, `state`, `status`).
- `session.status` — session activity transitions (`idle`, `working`, `waiting`, `done`) or state changes.
- `session.renamed` — session name updated (`name`, `previous_name`).
- `session.approval` — tool approval `requested` or `cleared` (`approval.id`, `approval.tool`, `approval.kind`, `approval.detail`).
- `session.exited` — session process exited (`exit_code`, including `0`).
- `session.removed` — session closed and removed from the daemon.
- `layout.updated` — workspace pane tree or window layout document changed or was deleted.

Filter flags: `--type` accepts comma-separated exact names or trailing `*`
prefixes (for example `session.*,layout.updated`); `--session` and `--node`
accept IDs, names, or unique ID prefixes (ambiguous prefixes fail with exit
code `2`, and once resolved, filtering matches the resolved exact ID rather than
later sessions/nodes sharing the raw prefix); `--limit` (alias `--count`) stops
and exits `0` after emitting `N` matching events. `SIGINT` and `SIGTERM` also
stop streaming cleanly with exit code `0`.

Snapshot coalescing: `mako events` subscribes to coalesced daemon `Watch`
notifications and diffs `ListNodes`, `ListSessions`, and `GetWorkspace`
snapshots on each notification. Causal transitions observed within a snapshot
diff (such as `session.created` before `session.exited`, or an old approval
`cleared` before a replacement approval `requested`) are emitted in deterministic
order, while sub-poll transient states that appear and revert completely between
two snapshots (for example a tool approval requested and cleared before the next
snapshot is read) may be coalesced.

### JSON output and exit codes

Pass `--json` for machine-readable JSON output on `mako ls`, `mako nodes`,
`mako agents`, `mako daemon [status]`, `mako projects [list]`, `mako whoami`,
`mako layout ...`, `mako events`, and `mako meta ...`. When `--json` is passed
and a command fails, `mako` writes a structured single-line JSON error object
to `stderr`:

```json
{"error":"unknown session \"abc\"","code":"not_found","exit_code":3}
```

CLI commands return predictable exit codes for shell scripting:

| Exit code | Error `code` | Meaning |
| --- | --- | --- |
| `0` | — | Success (including `--help`, `--limit` reached, or `SIGINT`/`SIGTERM` on `mako events`) |
| `1` | `operational_error` | General operational failure |
| `2` | `usage_error` | Invalid command, flag, or argument |
| `3` | `not_found` | Target session, node, pane, split, space, project, or routine not found |
| `4` | `daemon_unreachable` | Local or target daemon socket could not be reached |
| `124` | `timeout` | `mako wait --timeout` expired before the session exited |

`mako wait` and `mako run --wait` forward a non-zero child session's exit code
(`1..255`, clamping values outside `0..255` to `1`) directly as `mako`'s own
exit status without extra error chatter.

### Diagnostics, crash dumps, and support bundles

Run `mako doctor` (or open **Settings ▸ Diagnostics** in `mako-gui`) to inspect
the health of your installation across daemon/socket state, IVNP networking and
discovery, installed coding agent binaries, keychain and OS sandbox backends,
plugins, meta prompts, and recent crash dumps under `$MAKO_HOME/crashes/`.
`mako doctor` works both while `makod` is running and while `makod` is stopped
or crashed (without auto-starting the daemon).

- `mako doctor --json` prints the structured diagnostic report as JSON.
- `mako doctor --ssh` also probes configured SSH hosts for connectivity and
  remote `makod` version parity.
- `mako doctor --bundle <out.zip> [--anonymize]` writes a mode-`0600` `.zip`
  archive scrubbed through Mako's secret redaction pipeline (`doctor.json`,
  `metadata.json`, sanitized `config.json`, redacted tails of `makod.log` and
  `crash.log`, redacted `$MAKO_HOME/crashes/*`, plugin manifest summaries
  without plugin storage or secrets, and sanitized mesh topology). Pass
  `--anonymize` to hash peer/node IDs, node names, hostnames, and `$HOME` paths.

### Self-documenting daemon API (`mako api`)

`mako api` introspects the protobuf `Envelope` schema and compares each RPC
method's minimum protocol revision against the connected `makod` at runtime:

```sh
mako api list                               # list methods, modes, min revisions, and live support
mako api list --filter session --json       # machine-readable catalog filtered by substring
mako api list --offline                     # inspect the CLI's schema catalog without dialing makod
mako api describe list_dir                  # request/response field tables, enums, and call example
mako api describe ListDir --json            # full JSON Schema and example payload (snake_case or PascalCase)
mako api call list_dir '{"path":"."}'       # invoke a unary RPC and print formatted JSON
mako api call --node gpu-box list_dir @req.json # set node_id automatically if omitted in JSON
mako api call --stream --limit 5 watch '{}' # stream multi-frame responses as NDJSON lines
```

Payloads can be passed as an inline JSON argument, `@path/to/file.json`, or `-`
to read from standard input. When `--node <node>` (or global `-node`) is given,
`mako api call` populates `node_id` automatically if the request message is
routed and `node_id` is not already set in the JSON payload.

### Connected UI clients and opt-in remote control (`mako client`)

Connected desktop windows register with `makod` while open. Remote UI actions
are **disabled by default** on every new window and must be turned on per window
in **Settings ▸ Permissions ▸ Allow remote control** before `makod` will forward any
action to that client (consent is kept in memory per window, never shared across
windows via `gui.json`).

```sh
mako client list                                    # list connected UI clients and remote-control status
mako client list --json                             # inspect client IDs, active space, session, and zoom state
mako client action focus-session <session-id>       # focus a session tab in the desktop window
mako client action zoom-pane                        # maximize the focused split pane
mako client action unzoom-pane                      # restore split panes from zoom
mako client action toggle-zoom                      # toggle split-pane zoom
mako client action switch-space Work                # switch space by name, ID, 1-based index, or "all"
mako client action open-settings general            # open Settings (optionally at a section)
mako client action open-palette "theme"             # open the command palette
mako client action --client <id|name> focus-window  # bring a specific desktop window to the front
```

Agents with the built-in Mako MCP server enabled also receive `list_clients`
and `trigger_client_action` tools, governed by the same opt-in check.

### Share a forwarded web app with Portal

Install the [Portal CLI](https://github.com/gosuda/portal-tunnel) on the
machine running `mako forward`. For example, to share the HTTP app listening
on port 3000 on `buildbox` without adding a reviewer to your mesh:

```sh
mako forward -L 0:3000 --portal alice buildbox
```

The OS assigns a free local loopback port. Portal publishes an unlisted
HTTPS address with credential authentication and MITM blocking. Only use
this for an app you intend to share, never a daemon or admin interface.
Check that anonymous access redirects to login and that the local forward
serves the expected app. In a private terminal, substitute the granted
hostname (no scheme) and the temporary identity path printed by mako:

```sh
portal auth issue HOST --identity-path PATH --subject alice --expires 1h
```

Unset `IDENTITY_JSON` in the issuing terminal. Send only the redeem URL
privately: anyone holding it can reuse it until expiry. Keep the command
running; Ctrl+C stops the preview and forward and removes the temporary
identity. The remote app keeps running. Ordinary forwards do not use Portal.

## The desktop app

In the sidebar's forwarded ports menu, choose **Share via Portal…** on
an HTTP forward. Enter a reviewer name and choose a lifetime (15 minutes
to 24 hours). When Portal is ready, reopen the menu and choose **Copy
Portal invite**. Send it privately: this link is a bearer credential, not
proof of the recipient's identity. **Stop sharing** keeps the local forward
open. Expiry, stopping the forward or closing the window also ends sharing.
One preview per window can run at a time. Install the `portal` CLI on
the desktop app's PATH first.

`mako-gui` is a window onto the mesh:

- **Sidebar.** Projects and their sessions, with each session's host,
  branch and last activity. A repository cloned on several machines, in
  folders of any name, is one project, by the repository its origin
  remote is of. Sessions can be pinned, searched and dragged
  into panes. Dropping a session onto another project, in the projects or
  on its group of the agents list, moves it there: the
  same session, its agent now working in that folder. Claude Code, Codex
  and agy go on with the same conversation; other agents have it handed off
  to them, as when switching agents. A session at work is listed in the
  other project at once, but works in its old folder until it, its
  background commands and the agents it started have been done for two
  seconds; then it moves by itself. **Move now**, in the notice and its
  menu, stops the turn it is on, moves it and tells it to carry on; it is
  offered while nothing but that turn keeps the session from moving, and
  only once the agent has written down what it was told, which would be
  lost. A command that was cut off may go on running in the background; the
  agent is told to check for it. Cancel move in its menu, Cancel in the
  notice where Move now is not offered, or dropping it back on its own
  project leaves it where it is (best effort once the move request is
  already in flight). This app keeps the move: quit it, switch daemons or
  close the session, and it is
  forgotten, as when the session ends before it could move. A shell, or a
  session dropped on another host's project, starts again there instead.
- **Tabs and panes.** Open sessions as tabs, and drag them to split, move
  or reorder panes. Each pane's tab bar has a launcher for every agent the
  node can start. A chat on this machine need not be in a project: pick No
  project as a new session's folder, or Take out of project in a chat's
  menu, and it works in the home folder. Neither is offered while the home
  folder is itself a repository or in a project, as it is once you add it to
  the sidebar with +. The sidebar lists chats in no project below the
  projects' agents, under a line, without a heading. On another machine, pick Home folder;
  its chats are listed by that folder's name.
- **Terminal.** Colours, wide characters, the IME, the mouse, links that
  open with ⌘-click, image previews, pasted screenshots, and files dropped
  in as paths, even to a session on another machine. A link to a server
  on another machine's `localhost` opens here through a tunnel, on the same
  port when it is free; the sidebar lists the ports forwarded, and any
  port of a node can be forwarded by hand.
- **Chat.** The conversation as the agent logged it, and a composer that
  types into the live session (Enter sends; Shift-Enter starts a new line;
  ↑ recalls what you sent). When Claude Code suggests what to send next,
  the suggestion shows dimmed in the composer: Tab or → takes it, Alt-→
  takes its next word, and Esc hides it. When an agent asks a question,
  its live input screen opens inside Chat so you can select options or
  type an answer. On a Mac, force click a word in the conversation or in
  what you are typing to look it up, as in other apps, when System
  Settings ▸ Trackpad has **Look up & data detectors** set to force click.
  Click the screen to use the agent's keyboard controls. A rail down the
  left edge has a tick for each prompt: hover one to see the prompt and
  how the reply ended, click it to go there. **Answer the
  agent** also opens it manually; **Back to message** restores the composer
  with your draft intact.
  Choose **Settings → Appearance → Chat → Tool activity** to set the default.
  **Balanced** groups calls between replies, **Compact** groups consecutive
  calls of the same kind, and **Verbose** shows the original log. **Quiet**
  moves activity below each request’s answer. **Ghost** hides routine
  calls. Questions, approval prompts and errors remain visible.
  Use the list button above the chat to change the level for that chat
  or return to the appearance setting. Expand a summary to inspect calls.
  A chat at its latest message stays there as the agent writes, and a few
  lines up still counts; scroll further up to read back. Sending a message goes to the end. Turn on **Settings →
  Appearance → Chat → Auto-scroll to latest** to go there whenever you come
  back to Mako, in a subagent's conversation too.
  Images a tool gives back, such as a screenshot, show under its call at
  every level. Turn off **Settings → Appearance → Chat → Tool images** to
  see them only when you open the call.
  In the main chat, press ⌘F or Ctrl+F and enter `tool:go test` to search
  loaded calls and output at any level. Each matching call appears once.
  Closing search restores the selected view.
  In **Settings → Agents → omp**, set **Protocol** for new sessions.
  **Terminal (PTY)** runs the interactive OMP terminal. **ACP** and
  **OMP native RPC** open in Chat and can show output in Terminal, but do not
  run the interactive TUI. Existing sessions keep their protocol.
  In ACP or RPC, use the model and effort controls in the Chat composer.
  RPC also shows provider-qualified models and OMP's quick roles.
  The skill picker (`/skill`) searches the selected folder and inserts
  `/skill:<name>` in the draft. Use `/btw` to open the side chat or
  `/btw <question>` to ask there. Side questions never use tools, interrupt
  the main turn, or enter the main conversation. RPC uses OMP's own BTW
  threads. Mako keeps completed exchanges visible on this desktop.
  An RPC session can resume its saved conversation after `makod` stops,
  but a running turn does not survive the daemon stopping.
- **Mathematics.** Chat and Markdown files typeset the mathematics written
  in them in TeX, as KaTeX would: `$x^2$` or `\(x^2\)` in a line of text,
  and `$$…$$`, `\[…\]` or a ```` ```math ```` block for a formula on lines
  of its own. A formula that is not TeX shows as written, with what is
  wrong with it.
- **Files, Changes, History, Search.** Browse and edit the project's files
  on its node. Review changes as a tree with per-file diffs, then commit,
  push, pull, stash or switch branches. Look through the commit graph, and
  search the project's text with ⌘⇧F.
- **GitHub, Forgejo and Gitea.** The forge the project's origin is on,
  with the login the node already has there: GitHub through its API,
  natively, with the login `gh auth login` left (gh itself need not be
  installed), `GH_TOKEN`, or git's credentials; a Forgejo or Gitea through
  its API with the credentials git keeps for the host. List the repository's pull requests, issues and
  Actions runs; read one in full, with its checks, files and diffs, and
  its conversation; comment, review, check out, open a pull request of
  the branch, or on GitHub run a workflow again. Hand an issue, a review
  or a failed run's logs to an agent, or start a session on a pull
  request in a worktree of its own. The Git tab shows the branch's pull
  request and checks, and a desktop notification says when its runs
  finish.
- **Files on other machines.** A node other than this one has a file
  browser window of mako's own, as Finder or Explorer is for this one:
  browse its folders, open a file in a tab, rename, delete, and upload by
  dropping files on the window or download to this machine. Files dropped
  from the desktop onto a folder of the Files tab are copied into it,
  folders and all, and a file dragged within the tab moves. Files dropped
  anywhere on a chat, or on a new session's tab, are attached to its
  message; a folder dropped on a new session's tab is where the session
  works instead, when that is on this machine. A file dropped anywhere
  else opens in a tab. What is attached shows in one row over the message,
  which scrolls sideways when it is longer than the window has room for.
- **PDFs.** A PDF opens in a tab as its pages, from this machine or another,
  up to 64 MB and 20,000 pages. It opens fitted to the width of the pane; zoom with the
  buttons above it, or the wheel with Ctrl held (⌘ on a Mac), and **Fit
  width** fits it again. A PDF that changes on disk is read again where you
  were. There is no search or text selection yet, password-protected files
  do not open, and some CMYK images show in the wrong colors.
- **Marking up images.** Click an image attached to a message or to a new
  session to comment on it or draw on it before it is sent. Click a spot,
  or drag over an area, and type the comment; the other tools draw. Each
  has a key: C comment, V select and move, P pen, H highlighter, A arrow,
  R rectangle, O ellipse, T text, E eraser. ⌘Z and ⇧⌘Z (Ctrl on Linux and
  Windows) undo and redo, also after the image is closed and opened again,
  until the message is sent. Backspace deletes what is selected, and Space
  held down moves the image. The agent gets a copy with the marks on it,
  the path of the image itself, which is not changed, and each comment
  with its position in the image's pixels.
- **Copying an image.** On macOS, ⌘C copies the image that is open, and
  **Copy image** in the menu of a right click copies one in the chat. It is
  the whole image, with any marks drawn on it, to paste into another app.
  A short note says when it is copied.
- **Closing an image.** Escape or ⌘W (Ctrl+W on Linux and Windows) closes
  the image that is open. The tab behind it stays.
- **Editors.** Open a file or folder of this machine in VS Code, Cursor,
  Windsurf, Zed, Sublime Text or a JetBrains IDE, from the Files tab, or
  from a file's or a diff's tab at its line.
- **Agents by number.** ⌘1 to ⌘9 (Ctrl on Linux and Windows) go to the
  agents in the sidebar's list, counted from the top as it is sorted,
  grouped and filtered; each row shows its shortcut. A new session not
  started yet is listed under them, with the number after theirs, while the
  list shows All; with the agents grouped, it is below the last group,
  under a line, after the chats in no project. The list scrolls to one as it
  opens. Grouped by
  project, a new session for the one project whose group has all the agents
  listed goes under them, in that group. It moves as they do: drag it
  among them, where the session started from it then stays, into a pane, or onto a project to start it
  there, where it is listed under the project's name even if no agent is in
  it yet. The number beside a project counts it too. Drag a row up or down
  (or press Alt+Up or Alt+Down on it) to give the agents your own order,
  which the tabs follow and activity does not change; the sort menu goes
  back to another. The agents a chat started, in the row above its reply
  box, are dragged left or right into your order too (or press Alt+Up or
  Alt+Down on one), which the list takes over while it is sorted by your own
  order. Press a number again, with its agent showing, to
  hide it and go back to the page you had open last in the menu above the
  projects, such as Needs you. Change the keys in
  **Settings ▸ Shortcuts**.
- **Put an agent in another's team.** Drag an agent onto the middle of
  another's row in the sidebar's list, or among the rows of its card, and it
  joins that team; the row or card is outlined while a drop would. A folded
  team takes it too. The edges of a row, and the space between two, only
  order the list. Drag it out of the card and it leaves, also one that the
  lead started itself. **Add to team…** and **Take out of team** in an
  agent's menu and in the command palette do the same, and the notice has
  Undo. The agent keeps running, and brings its own team along. Its lead can
  read, message and stop it as one it started. Both are told that it joined or
  left. Closing the lead leaves it open, in no team. In a sandbox it cannot
  message a lead outside it, which still reads it. With the list grouped by project, an
  agent that joins a team of another project moves to that project as well.
  Both have to be on the same machine, whose Mako has to be this new, and an
  agent cannot join one with a stricter sandbox than its own. If the agent
  has moved to the other project by the time you press Undo, it goes back to
  its old team and stays in the new project, and a notice says so. A lead that
  stops a chat you put in its team does not delete it: the chat stops, leaves
  the team and stays in the list, with its conversation and the agents it
  started, and goes on when you open it.
- **Archive chats for later.** ⌘⇧E (Ctrl+Shift+E on Linux and Windows)
  archives the chat you are in; **Archive** in the menu of a chat, a project
  or a project's folder does the same for it. It leaves the sidebar and its
  tab closes, but nothing is stopped or deleted. On a Mac trackpad, and on
  Linux under Wayland, a swipe up with two fingers over the agents at the
  bottom of the sidebar, at the end of their list, brings out the archive;
  **Show archive** in the command palette does everywhere. It lists what each
  space has archived. Click a chat there to move it out of the archive, rename
  it or delete it. A swipe down, or Esc, puts it away. An
  archived project comes back by itself when you start a chat in it. Chats and
  folders on a **Direct SSH** host stay in the archive only until you quit
  mako: what mako keeps about these hosts is not saved with your spaces, so
  they are back in the sidebar the next time it starts. The chats themselves
  are not affected. Change the key in **Settings ▸ Shortcuts**.
- **Search every chat.** ⌘⇧K (Ctrl+Shift+K on Linux and Windows), or
  **Search chats** in the command palette, brings out a search field at the
  top of the sidebar, with the sidebar still under it. On a Mac trackpad, and
  on Linux under Wayland, a swipe down with two fingers over the top of the
  sidebar, above the projects, does too. As you type, it finds the word in the
  conversations of all your sessions, in every space. The number beside a chat
  is how many of its messages have it; the latest 50 can be listed. Click a
  message, or pick one with the arrows and press Enter, to go to it in its
  chat. Escape, Cancel or a swipe up over the header, the field or the
  pages under it puts the search away. In a terminal Ctrl+Shift+K stays the program's. It is
  in the main window only. Change the key in **Settings ▸ Shortcuts**.
- **Move between spaces with the wheel.** On macOS, hold ⌘ and turn the mouse
  wheel, or scroll with two fingers, anywhere in the main window: down or
  right goes to the next space, up or left to the one before, stopping at the
  first and the last. With no other space to go to, or while the search of
  every chat is open, ⌘ and the wheel scroll as usual. Over a plugin's graph
  or timeline, or a canvas that zooms, they zoom it, and over a web page, in a
  browser tab or a plugin's own page, they are the page's. Linux and Windows
  have no such gesture: Ctrl and the wheel stay the terminal programs', and
  the Super or Windows key the system's.
- **Sidebar order.** The menu above the projects, plugins' pages and Needs
  you alike, is put in order by dragging too.
- **Rename a session.** ⌘R (Ctrl+R on Linux and Windows) edits the name of
  the session you are in, in its row of the agents list, or in a dialog when
  the list does not show it. Enter keeps the name and Escape does not;
  clicking elsewhere keeps it in the row and drops it in the dialog. A blank
  name gives the session back its own. In a terminal Ctrl+R stays the
  program's. Change the key in **Settings ▸ Shortcuts**.
- **Undo closing or removing.** ⌘Z (Ctrl+Z on Linux and Windows) in the main
  window brings back what you closed or removed last, and again the one before
  it: a session, with its name and conversation, a folder or project you
  removed from the sidebar, a folder you took out of a project, a project you
  ungrouped, or a space you deleted. An owner you removed from the sidebar
  comes back folders first, then a session at each press. What a session's
  terminal had printed is not kept, and a shell opened to run one command comes
  back without running it again. Delete chat, in a chat's menu, also offers
  Undo in its notice. It asks first where Undo would not bring all of it
  back: the chat is in the middle of something, it started other agents,
  which go with it for good, or its machine cannot bring chats back. In a
  text box ⌘Z undoes the typing first, on a web page it stays the page's,
  and in a terminal Ctrl+Z stays the program's, unless you just brought a
  session back with it. For a session, Mako on its machine must be up to
  date and running since you closed it. Change the key in **Settings ▸
  Shortcuts**.
- **Command palette** (⌘K), **go to file** (⌘P), customizable **key sequences
  and modal key modes** (`ctrl+b>c`, pane-resize modes), and English and Korean
  interfaces with light and dark themes.
- **Background images.** In **Settings → Appearance → Theme**, choose
  an image for the window or for sessions. By default it sits behind
  the interface. Turn on **Overlay** to draw the image over the text and
  controls. Adjust **Opacity** and **Blend** to keep text readable.
  Try **Multiply** to darken the interface or **Screen** to brighten it.
  The image lets clicks and text selection pass through. **Reset** keeps
  the image and restores its default settings.
- **Claude cloud.** Pick **claude cloud** in the New
  Session **Environment** picker to run the session on Anthropic's machines,
  where it goes on with your computer closed. See
  [Claude cloud sessions](#claude-cloud-sessions).
- **Remote SSH hosts.** Connect to any Linux or macOS server over OpenSSH
  directly from the New Session **Environment** picker (**Add SSH host…**) or
  **Settings ▸ Your devices**. Mako reads your `~/.ssh/config` aliases (including
  `Include`, `ProxyJump`, and your SSH agent), tests connectivity and detects
  installed agents, and automatically tunnels to a remote `makod` when
  installed — or falls back to **Direct SSH** mode with zero remote
  installation required (supporting remote sessions, folder browsing, file
  editing, project search, git status/diff/history, and `localhost` port
  forwarding). You can also click **Install makod** right inside the SSH host
  configuration dialog (or run `mako ssh install <host>`) to cross-compile and
  deploy `makod` and `mako-core` to `~/.mako/bin/` on the remote server. SSH
  connections share the remote host's default local `makod` daemon and session
  list.
- **Meta prompts.** Type `//` in Chat's composer to pick one of your
  [Meta Prompts (v2)](#meta-prompts) by name (with `project`/`user`/`builtin`
  scope badges, tags, and domain argument completion); Tab completes it, and
  Enter executes it on `makod` with live progress streaming. `//meta` and a
  description has the agent author one for you; `//plugin` builds a Plugin API v2 plugin.
  A new session's first prompt calls them too: the session starts with what
  the meta prompt makes. Changing the new session while one runs stops it.

## The Android app

[`app`](../app) is mako for Android: a node of the mesh in your pocket. It
lists the sessions of every computer that lets the phone in, notifies you
when an agent waits for an approval, which you can allow from the
notification, or has finished a turn, and opens a session's chat, with a
composer, and its terminal. It starts agents on your computers too. The
phone joins the mesh as any machine does, with a key of its own, found on
the same Wi-Fi or linked by an address; **Ask to join** asks a computer to
let it in. See [app/README.md](../app/README.md) to build it.

## Agents

mako knows each agent through a driver: how its command line picks a
conversation, how it is told mako's hooks and MCP servers, and how its
logs read. Any other program runs as a plain terminal session.

### Support status

| Agent | Status | How far it has been tried |
|---|---|---|
| Claude Code | Stable | Used daily: chat, subagents, hooks, approvals, status line, compaction |
| Codex | Stable | Used daily; its subagents' display is read from Codex's source, not yet from a live run |
| Antigravity (`agy`) | Beta | Hooks checked on a live run; chat read back from real transcripts |
| ACP agents | Beta | Validated against `acp-go` v1/v2 conformance suites and simulated wire-protocol harnesses for third-party CLIs (`copilot --acp`, `opencode acp`, `gemini --experimental-acp`, `goose acp`, GLM/DeepSeek; not yet against live proprietary binaries in CI), with Settings presets, `session/list` discovery/import, and Windows Job Object teardown |
| pi, omp, omo | Experimental | Written from their published formats; the extension runs under Node in tests, not yet in the agents |
| OpenCode, OmO on it | Experimental | Written from OpenCode's source; the plugin runs under Node in tests, not yet in OpenCode |
| Claude cloud (`claude-cloud`) | Experimental | Started, messaged and reopened on a live account, on macOS |
| Shell | Stable | A terminal, nothing more to follow |

| Platform | Status |
|---|---|
| macOS | Stable: where mako is used day to day |
| Linux | Supported: built and tested, less used |
| Windows | Experimental: sessions run on ConPTY, built and its tests compiled, not yet run on Windows |

### What each agent gets

| Agent | Command | Chat view | Status | Approvals in the app | MCP servers | Resumes with | Conversation ID |
|---|---|---|---|---|---|---|---|
| Claude Code | `claude` | ✓, with subagents | hooks, through `--settings`; status line for context and limits | ✓ | `--mcp-config` | `--resume` | set by mako (`--session-id`) |
| Codex | `codex` | ✓, with subagents | its managed `app-server`, when the CLI has one; hooks, through `-c` (versions with the hooks feature) | ✓ | `-c mcp_servers…` | `codex resume` | learned from its hook or log |
| Antigravity | `agy` | ✓, with subagents | hooks, in agy's global `hooks.json`; status line, through `--settings`, for context, limits and waiting | its terminal's dialog, answered from Chat | in agy's global `mcp_config.json` | `--conversation` | learned from its hook |
| pi | `pi` | ✓ | an extension mako writes (`--extension`) | — | the same extension | `--session` | set by mako (`--session-id`) |
| oh-my-pi | `omp` | ✓ | in its terminal, an extension mako writes (`--extension`); in OMP native RPC, its RPC events | in OMP native RPC, an extension's confirmations, as allow or deny; — in its terminal | in OMP native RPC, a `.mcp.json` under `--plugin-dir`; none in its terminal | `--resume` | learned from its extension |
| OmO (own edition) | `omo` | ✓, with OmO's agent tools | an extension mako writes (`--extension`) | — | the same extension | `--session` | set by mako (`--session-id`) |
| OpenCode, OmO on it | `opencode` | ✓, as mako's plugin writes it down | a plugin mako writes, in `OPENCODE_CONFIG_CONTENT` | — | the same variable | `--session` | learned from its plugin |
| An ACP agent | any, with `"protocol": "acp"`: a command over stdio, or an `acp.endpoint` | ✓, with subagents, from mako's own transcript | ACP session updates | ✓ | `session/new` and resume, as far as its MCP transports go | `session/resume` (v1: `session/resume` or `session/load`, as it advertises) | set by mako |
| Claude cloud | `mako-cloud`, which mako installs and which runs `claude` | ✓, from copies of the cloud session | OSC 7501, from the copies | — | — | the same cloud session | set by mako (`--session-id`) |
| Shell, anything else | `$SHELL`, any | — | — | — | — | — | — |

Status is the session's dot: working, waiting for you, done, or error. Every
agent above reports when it works and when its turn ends. Claude, Codex
(through its hooks or its app server), agy (through its status line), omp
in OMP native RPC and ACP agents also say when they wait on you for an
approval, and a dialog that the screen rules of Claude, Codex or agy see
in the terminal shows as waiting too. Plain shell and general CLI
sessions also support the **Program Status Protocol (OSC 7501)**, allowing tools to report
`idle`, `working` (with optional `progress`), `blocked` (`permission`,
`question`, `auth`), `done`, `error`, and `clear`, and to probe support with
`\x1b]7501;?\x1b\\`.

### Claude cloud sessions

A cloud session works on Anthropic's machines, on a clone of the folder's
repository. mako starts it with `claude --cloud` and sends it messages with
`claude -p --cloud`, so it needs Claude Code signed in with a claude.ai
account ([requirements](https://code.claude.com/docs/en/claude-code-on-the-web)).
It is offered on macOS and Linux where `claude` is installed; turn it off
in **Settings → Agents → claude**, under **claude cloud**. Its sessions have
claude's icon until you pick another there.

Chat shows the session as it shows a local one: what you send, Claude's
replies and the tools it uses. The terminal shows only while Claude Code asks
something there.

- The first message starts the session. Claude Code may first ask, in the
  session's terminal, whether to trust the folder or upload the repository.
- **Permission mode**, under **claude cloud** in **Settings → Agents →
  claude**, is the mode every new cloud session starts in, also one that
  another agent spawns: Auto, Accept edits or Plan. Without one, Claude Code
  chooses, and the session may stop to ask for approvals that show only on
  its page. In the configuration it is
  `{ "agents": { "claude-cloud": { "permission": "auto" } } }`, with `auto`,
  `acceptEdits` or `plan`; a profile may have its own. Cloud sessions can't
  bypass permissions, so `yolo` counts as none chosen. The mode is given once,
  as the session is created: reopening it changes nothing, and you change the
  mode of a running session on its page. If Claude Code refuses the mode, or
  the session starts in another, the chat says so.
- What you type after that, and what other agents send with `send_message`,
  goes to the same session. `/open` opens its page.
- Replies come a few seconds after Claude writes them, a message at a time.
  mako copies the conversation with `claude --teleport`, every 1 to 5 seconds
  while the cloud works and every 30 seconds to 10 minutes while it doesn't,
  and keeps it in `~/.mako/cloud-logs`. A copy takes no tokens. Claude Code
  documents `--teleport` for a person, not for a program like this, so a
  version of it may end this; Chat says so then, and the page still works.
  When the replies can't be read for a while, the session stays at work, and
  what was missed comes once they can be.
- Claude Code copies some sessions, as those that changed branch, only in a
  checkout of their repository. mako makes them an empty one, a few KB, in
  its own `cloud-sessions/repositories` folder, and nothing is downloaded to
  it. Your own checkout is never used.
- When Claude asks a question with options, answer it on the page.
- To go on with the conversation on this computer, run the `claude --teleport`
  command the terminal shows.
- It sees what is pushed, not your uncommitted files.
- Files you attach go along (up to 20 files and 25 MB together). Plain text
  files up to 16 KB each (32 KB together) go in the message. Pictures, files
  with terminal control codes, and larger or overflow files go on a branch of
  their own, `mako-attachments/…`, in the folder's repository on `github.com`
  (plain `github.com` remote URLs, not custom SSH host aliases), with the
  login mako uses there, and Claude fetches it. Only a private repository is
  used (checked at upload time); everyone who can read it—or CI integrations
  that build pushed branches, or anyone if the repository is later made
  public—can see the files. mako deletes the branch after a day, or when it
  next runs after that. GitHub may keep a copy of a deleted branch's files
  for longer. For another repository, add the files on the session's page. To
  keep files off GitHub altogether, turn off **Attach pictures and larger
  files** under **claude cloud** in **Settings → Agents → claude**; text
  files up to 16 KB each (32 KB together) still go in the message.
- Closing mako's session, or restarting mako, leaves the cloud session
  running. Opening mako's again goes back to it and never starts another.

A cloud session does not have the instructions and memory on your computer,
so mako puts them in the first message: `~/.claude/CLAUDE.md` and what it
imports, the folder's `CLAUDE.local.md`, and Claude's memory for the project,
up to 72 KB. The terminal says how many files went along and names those that
did not fit. They become part of the conversation, so whoever you share the
cloud session with can read them. To leave them out, add `--no-context` to
the agent's arguments in the configuration:

```json
{ "agents": { "claude-cloud": { "args": ["--no-context"] } } }
```

Your skills, hooks, plugins and MCP servers do not go along.

A cloud session can't call mako's `report_progress`, so mako asks it, before
the first message it sends, to mark its steps in a shell line that does
nothing (`: mako-progress 3/8 12`: 3 of 8 steps, about 12 minutes left). mako
reads the line from the copies and fills the session's row by it. The chat
shows neither the line nor a command that is nothing else.

### Limitations

- **Claude Code.** None beyond Claude's own; its approvals and status line
  need a launch that brings no `--settings` of its own.
- **Codex.** When mako starts a managed `app-server` for the session
  (the CLI needs `app-server --listen` and `--remote`; some launches skip
  it, such as one passing its own `--remote`, `--fork`, `--last` or
  `--worktree`, or the bare `codex resume` picker), the session reports running tools and when Codex waits on you.
  Otherwise Codex runs in its terminal alone: its log keeps a tool only
  once it has finished, so a running tool does not show in Chat, and a
  version without the hooks feature is followed through its log and
  screen, where its terminal screen or title can signal that it waits.
- **Antigravity (`agy`).** agy takes hooks from no command line, so mako
  keeps an entry named `mako-…` in `~/.gemini/config/hooks.json`. It runs
  in every agy, does nothing outside mako's sessions, and stays if mako is
  removed. MCP servers go the same way, into
  `~/.gemini/config/mcp_config.json`, beside your own entries, and mako
  takes its own out again when the last session using them ends, unless
  you have edited them. agy asks for approvals in its terminal; Chat
  shows that dialog, read off the screen, with a button for each option. Conversations older than agy's prompt history
  have no working directory, so only their hook binds them.
- **pi, omp, omo.** A session's log keeps every branch taken back from an
  earlier message; Chat shows them in the order they were written, the
  abandoned with the current. omp in its terminal takes no MCP servers
  from a launch (in OMP native RPC it does), and on Linux and macOS a
  `$XDG_DATA_HOME/omp` that exists moves its sessions where mako does not
  look.
- **OpenCode and OmO.** OpenCode keeps conversations in a database mako
  does not read; mako's plugin writes each one down as it goes, in
  `$XDG_DATA_HOME/opencode/mako` (`~/.local/share/opencode/mako`). Chat
  shows a session only once the plugin has seen it, with what came before
  copied in then, and a part only once it is finished. Subagents' sessions
  are not shown, OpenCode says nothing when a session ends, and
  `opencode --pure`, which loads no plugins, leaves mako's out. OmO is a
  plugin of OpenCode's, so it runs as `opencode`.
- **All of them.** mako's drivers read what each agent writes as of the
  versions they were written for; an agent that changes its log or hooks
  may show less until its driver catches up. The drivers for pi, omp,
  omo and OpenCode are new and have been tried against their published
  formats rather than long use.

### External launches and `mako skill`

Mako automatically wires up its built-in `mako` skill and lifecycle hooks for
sessions it launches directly, while agents started outside Mako or inside a
plain shell session can be integrated with `mako skill`:

```sh
mako skill status [--json]                  # inspect detected agents and skill/hook status
mako skill setup [-agent <name>] [--all]    # install Mako skill tree and external hooks
mako skill remove [-agent <name>] [--force] # remove only Mako-managed skill and hook entries
```

`mako skill` manages **Claude Code** (`claude`, `~/.claude` or
`$CLAUDE_CONFIG_DIR`), **Codex** (`codex`, `~/.codex` or `$CODEX_HOME`),
**OpenCode** (`opencode`, `~/.config/opencode` or `$XDG_CONFIG_HOME/opencode`),
and **Pi** (`pi`, `~/.pi/agent` or `$PI_CODING_AGENT_DIR`). Each installed
`skills/mako/.mako-managed.json` manifest tracks file digests so `status`
distinguishes `installed`, `outdated`, `modified`, and `missing`, and `remove`
deletes only Mako-managed files and hook entries while leaving your own
settings, hooks, and locally edited files untouched (pass `--force` to
overwrite or remove locally modified Mako files). External hooks exit
immediately when `MAKO_SESSION` is unset or `makod` is not running, so
standalone CLI runs are never slowed down or broken.

## Devices

An Android device or emulator attached to one machine can be used from
another, by adb and by agents: the machine it is attached to lends it,
once its `config.json` shares adb devices (`"devices": {"share":
["adb"]}`), and the other borrows it, with `mako borrow` or the window's
devices menu, or for a session with `mako -device`. adb on the borrowing
machine sees that one device, as if it were attached there, and its
`adb forward` and `adb reverse` listen and reach there too. See
[docs/devices.md](devices.md) for how it works, what to know, and the
kinds of device to come.

## Configuration

Each daemon reads `config.json` from its configuration directory:
`~/Library/Application Support/mako` on macOS and `$XDG_CONFIG_HOME/mako`
on Linux, or the folder `MAKO_HOME` names. It is written with defaults on
the first run, and most of it can be edited in the app's Settings.

```json
{
  "name": "desktop",
  "ssh_key": "~/.ssh/id_ed25519.pub",
  "peers": ["build-box.example.com", "example52charbase32destinationaddresshereaaaaaaaaaaaa.b32.i2p"],
  "discovery": {"mdns": true, "tailscale": true},
  "p2p": {
    "lan": true,
    "i2p_fallback": true,
    "relayed_only": false,
    "participation": "light"
  },
  "agents": {
    "claude": {
      "args": ["--verbose"],
      "profiles": [
        {"name": "opus", "description": "Reviews complex changes, concurrency and cancellation.", "model": "opus"},
        {"name": "work", "env": {"CLAUDE_CONFIG_DIR": "~/.claude-work"}}
      ]
    },
    "codex": {"profiles": [{"name": "auto", "args": ["--full-auto"]}]}
  }
}
```

**SSH key.** `ssh_key` left out is the first of `~/.ssh/id_ed25519.pub`,
`id_ecdsa.pub` and `id_rsa.pub` there is; set it to `""` to vouch with none.

**Agents.** Each agent has a `command`, default `args` and `env`, and named
`profiles` that add to them. `claude:work` runs the command with the
agent's flags, then the profile's, then any given after `--`. Values expand
`$NAME`, `${NAME}` and a leading `~`; write `$$` for a literal `$`. The
built-ins `claude`, `codex`, `agy`, `pi`, `omp`, `omo`, `opencode` and
`shell` work without any configuration. Other nodes see only your agents' and profiles' names, never
their flags or environment.

A profile can include a `description` of its specialties and when to use it,
edited in Settings ▸ Agents. The built-in `mako` MCP server includes these
descriptions in `list_agents`, so agents can choose a suitable agent and
profile before delegating with `spawn_agent`. Descriptions are optional;
existing profiles continue to work.

A profile's `model` starts its sessions on that model, picked in Settings ▸
Agents from those the agent offers. mako gives it as the agent's own
`--model` flag, for the agents that take one, after the agent's and the
profile's flags, so it wins over a model they name.

**MCP servers.** Sessions of the agents that take them (see
[Agents](#agents)) get the MCP servers of the Zed extensions installed on
their node (Settings ▸ Add-ons), plus any you
list under `context_servers`. A profile can choose a subset of them.

They also get the built-in **mako** MCP server: agents can start another
agent in the same project, list project sessions, exchange messages through
durable inboxes, and stop agents they spawned. New sessions appear in the
app as ordinary sessions. See [Project agents over MCP](agent-mcp.md)
for the tools, message workflow and configuration.
The right sidebar's **Agents** tab monitors their status, parent and child
relationships, pending messages and recent communication without consuming
their inboxes.

```json
"context_servers": {
  "mcp-server-github": {"settings": {"github_personal_access_token": "ghp_…"}},
  "postgres-context-server": {"enabled": false},
  "my-server": {"command": {"path": "~/bin/my-mcp", "args": ["--stdio"]}}
}
```

**ACP agents.** An agent whose entry sets `"protocol": "acp"` is any
program that speaks the [Agent Client Protocol](https://agentclientprotocol.com):
over stdio by default, such as `copilot --acp`, or at an `acp.endpoint`
with `acp.transport` `http`, `ws`, `unix` or `unix-http`, where an entry
with no command connects to an agent already running: it can be
spawned, run one-shots and list its models, its sessions need mako-core,
and it can't be sandboxed (see [ACP agents](acp.md#security-model)). mako drives it over
ACP instead of a terminal and keeps its conversation itself. Quick-add
well-known ACP CLIs from **Settings ▸ Agents ▸ ACP presets** or
`mako acp presets --add <preset>`, discover and import external sessions
when the agent advertises `session/list` via `mako acp sessions <agent[:profile]>` and
`mako acp import <agent[:profile]> <acp-session-id>`, and optionally install SHA-256
verified binaries with `mako acp install`. See [ACP agents](acp.md).

**Permission policies.** Rules in `policies.json`, edited in Settings ▸
Permissions, allow or deny a tool call before its approval is shown: by
`tool`, an optional `pattern` on what it acts on, and optionally the
`agents` it applies to. A deny wins over an allow, and questions and
plans are never decided by a rule. A repository can add deny rules in
`.mako/policy.toml`; its allow rules are ignored. What the rules decided is
logged in `policies-audit.json`, and shown on the same page.

**Routines.** A routine is an agent run the daemon starts by itself, on a
cron schedule or when the forge of its project has a new pull request or a
failed CI run. Manage them in Settings ▸ Automation ▸ Routines, with `mako routines`
(`list`, `add`, `remove`, `enable`, `disable`, `run`, `history`); the
Android app lists them, turns them on and off, and runs them. The daemon
keeps them in `routines.json`; see [Routines](protocol.md#routines).

**Agent Host Protocol.** An `ahp` section (`"ahp": {"listen":
"127.0.0.1:8787"}`) has the daemon serve its sessions to
[AHP](https://microsoft.github.io/agent-host-protocol/) clients such as VS
Code. It is off by default. See [AHP endpoint](ahp.md) and
[Connect VS Code](vscode.md).

**Access.** The keys a machine lets in are in `authorized_keys` beside
`config.json`, in OpenSSH's format: other machines' own keys, which
`mako access` prints, and SSH keys. Edit it by hand or with `mako access`,
`allow`, `deny`, `trust` and `revoke`; a change holds at once.

**A machine shown with "(different key)".** Mako keeps which key each machine
had in `known_nodes.json`. A machine that comes with another key is shown
apart, under its own ID, and gets nothing sent to the one you know. If you
set the machine up anew, let its new key in, or join it again with a new
pairing code, and it takes its old place. If you did not, some other host
goes by its name: do not let it in.

**Automatic session naming (`auto_name_sessions`).** Set
`"auto_name_sessions": true` in `config.json` (or pass `mako run -auto-name`
for a single session) to opt in to automatic session naming. When enabled and a
session has no explicit user-chosen name, Mako derives a concise initial
session name from the first task prompt (refining it asynchronously via
`text_model` when configured) and exposes `rename_session` on the built-in
`mako` MCP server so the agent can name or refine its session after the task it
is working on without ever overwriting a user-assigned name.

**Auto-refresh session titles (`adaptive_titles`).** Settings ▸ Models & API keys ▸
Auto-refresh session titles, or `"adaptive_titles": true` in `config.json`. It turns automatic
session naming on and keeps the name on the current topic: each prompt may move
it, through `text_model` when configured and otherwise by asking Claude Code's
Haiku once, without tools, on its existing login, whichever agent the session runs.
Replies such as "yes, go ahead" are skipped. User-assigned names are kept.

**Messages to working agents (`follow_up`).** Settings ▸ General ▸ Messages to
working agents, or `"follow_up": "queue"` in `config.json`. It says what Enter does while an agent
works: `steer` (default) hands the message to the running turn, `queue` holds it
for the next. ⌘Enter (Ctrl+Enter on Windows and Linux) does the opposite for one
message, in Chat and in the terminals of Claude Code, Codex and Antigravity. Claude
Code follows a change at once, through mako's mod; Codex, OpenCode and Antigravity
from their next start, unless you bound their submit or queue keys, or set
Antigravity's `queuedMessages`, yourself.

**Keyboard shortcuts, multi-step sequences, and modal key modes (`gui.json`).**
The desktop app stores its keyboard bindings in `gui.json` inside `MAKO_HOME`
(edited in **Settings ▸ Shortcuts** or directly in `gui.json`). Both primary
`shortcuts` overrides and custom `key_sequences` support multi-step `>` chord
sequences (such as `"ctrl+b>c"` or `"ctrl+b>%"`) with a configurable pending
timeout (`sequence_timeout_ms`, default `1500` ms) and live header indicator;
pressing `Escape` cancels any pending prefix cleanly. Note that while a sequence
prefix (such as `ctrl+b`) is bound, that prefix chord is captured by the window
to start the sequence and is dropped if the sequence times out, is cancelled, or
fails to match a follow-up step rather than replaying into the terminal. To bind
a literal `>` chord inside a sequence, use `"gt"` (or `"\\>"`, e.g.
`"ctrl+b>gt"`). Modified `Tab` chords such as `"ctrl+tab"` and
`"ctrl+shift+tab"` can be bound to actions like `"next_tab"` and `"prev_tab"`
(active when a terminal, code editor, or workspace text input has focus, while
other controls keep standard `Tab` focus traversal unless a sequence is pending
or an exclusive mode is active), and custom user action targets may be
referenced as `"action:<id>"`. User-defined `shortcuts`, `key_sequences`, and
modal `key_modes` bindings take precedence over built-in 1-step defaults sharing
the same chord or prefix (for example, `"ctrl+b>c"` overrides the default
`Ctrl+B` sidebar toggle on Linux and Windows) and are yielded by focused
terminals, code editors, and workspace text inputs (such as the chat composer,
launch prompt, and find/filter bars), while open modal dialogs, popups, and
Settings inputs retain their standard editing chords (`Alt+Left/Right`,
`Cmd/Ctrl+A/C/X/V/Z`, `Home/End`) until closed. `key_modes` defines named modal
key modes (such as a tmux/Vim-style `resize` or `goto` mode) entered via
`"mode:<name>"` (or `"mode:enter:<name>"`) with `exclusive` (swallow unmatched
keys everywhere vs pass them through while keeping built-in shortcuts and
normal-mode sequences active; in non-exclusive modes, bare unmodified keys stay
with a focused text input so typing and platform IME remain uninterrupted, while
terminals and code editors trigger bare-key bindings directly) and `one_shot`
(exit automatically after one mode binding vs stay sticky) options; pressing
`Escape` while a multi-step sequence is pending inside a mode cancels only the
pending sequence, and pressing `Escape` with no pending sequence (or
`"mode:exit"`, or switching away from the window) exits the active mode:

```json
{
  "sequence_timeout_ms": 1500,
  "shortcuts": {
    "new_session": "ctrl+b>c"
  },
  "key_sequences": {
    "ctrl+b>%": "split_pane_right",
    "ctrl+b>\"": "split_pane_down",
    "ctrl+b>r": "mode:resize"
  },
  "key_modes": {
    "resize": {
      "description": "Resize and equalize split panes",
      "exclusive": true,
      "one_shot": false,
      "bindings": {
        "h": "resize_pane_left",
        "j": "resize_pane_down",
        "k": "resize_pane_up",
        "l": "resize_pane_right",
        "=": "reset_pane_sizes",
        "q": "mode:exit"
      }
    }
  }
}
```

Inspect resolved bindings and check for exact-duplicate conflicts,
prefix-shadowing conflicts (such as `ctrl+b` vs `ctrl+b>c`), malformed chords,
unknown actions, or undefined target modes without starting a daemon:

```sh
mako keymap                         # list resolved normal and modal bindings
mako keymap --platform linux --check # exit 1 if any conflicts or invalid bindings exist
mako keymap conflicts [--json]      # show only conflicts and validation issues
mako keymap modes [--json]          # list configured modal key modes
```

**Automatic session and trusted program restore (`restore`).** Across a host
reboot or crash (where `mako-core` processes no longer exist), `makod` can
automatically restart sessions that were running before the restart. Restore
is **fail-closed and disabled by default** (`"enabled": false`): nothing is
captured to disk or restarted unless you opt in and declare explicit trust
rules per program, directory, and flag policy. Programs can announce resumable
commands via **OSC 7577** or, when `detect_foreground` is opted in on a rule,
via OS foreground-process inspection:

```json
"restore": {
  "enabled": true,
  "rules": [
    {
      "program": "claude",
      "directories": ["~/work/**"],
      "flags": {
        "--dangerously-skip-permissions": "drop",
        "--eval": "refuse"
      },
      "flag_values": { "--resume": true },
      "default_flag_policy": "keep"
    },
    {
      "program": "ssh",
      "detect_foreground": true,
      "default_flag_policy": "refuse",
      "flags": { "-p": "keep", "-t": "keep", "-A": "drop", "-o": "drop" },
      "flag_values": { "-p": true, "-o": true },
      "max_positionals": 1
    }
  ]
}
```

**Worktree bootstrap (`.mako/worktree.toml`).** A Git repository can include
`.mako/worktree.toml` at its root so every new worktree (from the Launch tab,
`-worktree`, `spawn_agent`, or an isolated team) automatically links shared
directories, copies local env files, and runs setup/teardown hooks:

```toml
base_ref = "origin/main"
shared_paths = ["node_modules", ".cache"]
copy_paths = [".env", ".env.local"]
setup_cmd = "npm ci --prefer-offline"
setup_async = false
teardown_cmd = ""
session_close_cmd = ""
```

A path in `shared_paths` is a link to the same folder in the main
repository, so every worktree and the main repository write into it.
Mako serializes worktree lifecycle hooks per repository so two hook runs
do not mutate a shared folder at the same time. An agent in a worktree
can still change a shared folder while it works.

A path in `copy_paths` is copied into the worktree. On macOS APFS volumes,
regular files in `copy_paths` are cloned via Copy-on-Write (`fclonefileat`
with `CLONE_NOOWNERCOPY`, normalizing permissions afterward; extended
attributes carry over on APFS clones), falling back transparently to a
standard file copy on non-APFS volumes. Mako copies only folders, regular
files, and links that lead to files of the repository, also through the
links they lead on to. Mako refuses a link that leads out of the
repository, and leaves out a link that leads nowhere. Mako also leaves
out a `.git` in a copied folder, so that git does not use the config or
hooks of a repository inside it in the worktree.

Set `setup_async = true` to run `setup_cmd` in the background after the
worktree and bootstrap paths are ready, letting the session open
immediately while the app shows a live setup status chip (`Setup queued…`
/ `Setup running…` / `Setup failed`) and notifies the agent when setup
starts and completes. Scripted launches and routines can pass
`-setup-sync` (`mako run -worktree -setup-sync ...`) to wait for
`setup_cmd` synchronously even when `setup_async = true`. Closing a
session does not cancel an in-flight async `setup_cmd` because the
worktree outlives the session; removing the worktree or shutting down the
daemon cancels and reaps it cleanly.

`session_close_cmd` runs asynchronously (with a 30-second timeout) when
the last session using a worktree is permanently closed while the
worktree remains on disk (never on sleep, agent switch, worktree
promotion, natural process exit, or daemon shutdown). Execution is
at-most-once: it is dropped on daemon shutdown or worktree removal and is
never retried. In addition to the four worktree environment variables
below, `session_close_cmd` receives `MAKO_SESSION_ID`.

When you remove a worktree, Mako moves it into quarantine first and refuses
removal if modified, untracked, or `.gitignore`d files (such as `.env`) remain
unless explicitly allowed. It then cancels any queued or running `setup_cmd`
or `session_close_cmd` for that worktree, runs `teardown_cmd`, and takes out
the links and unchanged copies that it made. If `teardown_cmd` fails, Mako
removes the worktree anyway and shows the failure. Mako removes only a worktree
that git lists for the repository.

Mako gives the commands the worktree only in environment variables:
`MAKO_WORKTREE_PATH`, `MAKO_WORKTREE_REPO`, `MAKO_WORKTREE_BRANCH`, and
`MAKO_WORKTREE_BASE`, the branch that the worktree came off (plus
`MAKO_SESSION_ID` for `session_close_cmd`). `setup_cmd`,
`session_close_cmd`, and `teardown_cmd` all get the same base. `setup_cmd`
and `teardown_cmd` can run for two minutes each; `session_close_cmd` can
run for 30 seconds. When the time is up, Mako stops the command and, on
macOS and Linux, all that it started. A removal then continues without the
command.

On Windows, the commands run with `cmd /C`, which puts in the value of
each `%NAME%` before it reads the line. So Mako does not run them for a
branch or base whose name has one of `& | < > ^ % ! " ( )`. Put quotes
around the paths in a command, as in `"%MAKO_WORKTREE_PATH%"`.

Mako reads the file from the main work tree of the repository, also
when you start in a folder of it or in another worktree. `base_ref` is
where a new worktree starts when you do not name a base or a start.

If `.mako/worktree.toml` is absent and `orca.yaml` defines
`worktree.sharedDirectories`, Mako honors those shared directories
automatically. Mako reads each file only if it is a regular file of at
most 256 KiB in the repository.

`setup_cmd`, `session_close_cmd`, and `teardown_cmd` run with your
permissions, so Mako runs them only after you trust the file as it reads
(see Repository commands below), and never runs `teardown_cmd` or
`session_close_cmd` in a worktree that hosted a sandboxed session (even
across daemon restarts). Until then, Mako still makes and removes the
worktree, but skips the commands. The app, `mako run`, `mako worktree
promote`, and `spawn_agent` say so and tell you what to run. When the
file changes, Mako skips them again until you trust it again. Set
`MAKO_NO_WORKTREE_HOOKS=1` in the daemon's environment to never run them,
trusted or not.

**Promoting a session to a worktree.** A session started in a repository's
main checkout can be moved mid-session into a fresh isolated worktree
without losing its session ID or conversation history, using **Move to
worktree…** in the app (session `⋯` menu, context menu, or command
palette) or from the CLI:

```sh
mako worktree promote <session-id> [-branch <name>] [-base <branch>] [-keep-main] [-setup-sync]
```

Mako quiesces the running agent first, records the attempt under a unique
token in `~/.mako/promotions.json`, snapshots the staged index and working
tree under `refs/mako/promote/<token>`, creates the worktree and transfers all
staged, unstaged, and untracked changes before running `shared_paths`/`copy_paths`
and `setup_cmd`, re-roots and restarts the session in place (resuming natively
for `codex` and `agy`, using a budgeted transcript handoff for cwd-keyed and
ACP drivers, and injecting a promotion notice on every agent), and cleans the
main checkout last only if it did not change concurrently (preserving
`shared_paths` and `copy_paths` sources). When another live session is active
in the main checkout, uncommitted changes are copied instead of cleared from
main. Sandboxed and direct-SSH sessions cannot be promoted.

If a promotion is interrupted or fails after creating a worktree, Mako never
automatically deletes the worktree or branch (preserving `.gitignore`d files
such as `.env` and any external Git edits). Instead it marks the entry
orphaned and surfaces it in the app and CLI so you can inspect and resolve it
explicitly:

```sh
mako worktree leftovers [list] [-repo <path>] [-session <id>]
mako worktree leftovers adopt <token>
mako worktree leftovers keep <token>
mako worktree leftovers retire <token> [--allow-modified] [--allow-untracked] [--allow-ignored] [--delete-branch]
```

**Networking.** The CLI and the app talk to their daemon on a Unix socket
in the configuration folder. Daemons communicate over an embedded IVNP
router (`gosuda.org/ivnp`). By default on desktops, the local direct network
(`lan`) listens on port `4243` (TCP and UDP) while the `ivnp_net` overlay
and optional `i2p` fallback share a random ephemeral port; setting
`p2p.listen` binds all enabled networks to that single host and port. Each
daemon has a permanent `.b32.i2p` destination identity printed by
`mako addrs`.

NAT traversal and multi-hop routing work automatically over the `ivnp_net`
overlay (with `i2p` as a fallback when `p2p.i2p_fallback` is true), so no
manual relay server is required; a team can also run its own overlay, a
[dedicated mesh](#dedicated-meshes). Four fields tune IVNP behavior in
`config.json` and Settings ▸ This computer and Network:

- `p2p.lan` (default `true`): enables 0-hop direct connections on LAN and
  Tailscale, with automatic roaming (`device-mesh`) between LAN and
  `ivnp_net`.
- `p2p.i2p_fallback` (default `true`): enables the public 3-hop `i2p`
  network as a fallback dial leg.
- `p2p.relayed_only` (default `false`): routes `ivnp_net` strictly through
  1-hop relays (disabling direct shortcut probes and cross-network LAN
  roaming) to avoid revealing your IP to peers over the overlay.
- `p2p.participation` (default `"light"` on desktops): controls transit
  tunnel contribution on `ivnp_net` only (`"off"`, `"light"` capped at
  32 transit tunnels and 1 MiB/s, `"warm"`, or `"contributor"`). Public `i2p`
  fallback never contributes transit, and mobile clients always run
  outbound-only with zero transit participation.

Legacy `p2p.relays` entries and `/p2p/` multiaddrs in `peers` are ignored
with a one-time warning on startup; replace them with `.b32.i2p` addresses
or `host:port` hints.

### Dedicated meshes

A team, or a network behind a corporate firewall, can run a closed IVNP
overlay of its own: a *dedicated mesh* with its own network ID, its own
bootstrap and floodfill nodes, and, if it likes, an allowlist of the routers
it admits. Its daemons find each other through it without the public
`ivnp_net` or `i2p` networks, or with `exclusive` without them at all. It is
set under `p2p.mesh` in `config.json` or in Settings ▸ Network ▸ Dedicated
mesh, and read when the daemon starts.

```json
"p2p": {
  "listen": "0.0.0.0:4243",
  "lan": false,
  "mesh": {
    "net_id": 42,
    "floodfills": ["/srv/mesh/floodfill-1/mesh-router.json"],
    "reseed_urls": ["https://seed.corp.example/i2pseeds.su3?netid=42"],
    "reseed_certs": ["~/mesh/reseed.crt"],
    "admission": "allowlist",
    "allow_routers": ["n2dTH4~DmYpN0VJ1dJp1jL2YTzSh1rJdKCnCwLV7cyc="],
    "advertise": "203.0.113.7:4243",
    "exclusive": true
  }
}
```

- `net_id` (required, `1`–`255`): the mesh's network ID, the same on every
  node of it. `2` (public I2P), `105` (`ivnp_net`), `106` (its testnet) and
  `109` (`lan`) are taken. Left out or `0`, the mesh is off; the rest of
  `p2p.mesh` stays to turn it back on.
- `floodfills`: signed RouterInfos of bootstrap or floodfill nodes, each a
  path to a file holding one (a node's `mesh-router.json`, or a RouterInfo
  raw or as base64 text) or the base64 text itself. Give paths in full or
  from `~/`: a relative one is taken from wherever the daemon runs. They
  are read at each start. A RouterInfo whose signature fails, text in
  `config.json` of another mesh, an address written in place of one (an
  IP address, a host name or `host:port`, a URL, a `.b32.i2p`
  destination, or a file on another machine as scp names one,
  `admin@ff1:/etc/mako/mesh-router.json`), or base64 cut short or
  mistyped, is a mistake the daemon will not start the mesh with.
  Settings refuses an address, or text in `config.json` that does not
  decode as base64 or is shorter than a RouterInfo, at a save; text that
  decodes to a RouterInfo's length but is no whole one (cut short within
  it), a signature that fails, or another mesh's RouterInfo, which only
  IVNP tells, the daemon refuses at start (beside the public overlays it
  then starts without the mesh, and logs why). A host
  name is told as one by two dots or more (`seed.mesh.lan`); one of a
  single dot (`bootstrap.local`) reads as a file's name, and is left out
  as a file not there. Others it
  leaves out with a warning in the log and starts
  on the rest: a file it cannot read then (gone, not yet synced, or cut
  short), or of another mesh (a node's, as a team moves its mesh to a new
  `net_id`); a RouterInfo with
  no address to dial (a mobile node's, or a node's without `p2p.listen`
  whose NAT gave it none); and one published more than 85 minutes ago,
  since IVNP takes a RouterInfo only for 90 minutes after its router
  publishes it. A list of floodfills copied once bootstraps the mesh only
  for that long. Point it at a copy kept current instead (see below), or
  use a reseed server.
- `reseed_urls` and `reseed_certs`: `https://` SU3 reseed endpoints of an
  [`ivnp-reseed`](https://github.com/gosuda/ivnp/tree/main/cmd/ivnp-reseed)
  server, each with the exact query `?netid=<net_id>`, and the paths of the
  PEM RSA-4096 certificates that sign their bundles (the server's
  `reseed-rsa.crt`). The daemon checks them when it starts. Reseed
  servers that sign with different keys need different signer names: run
  each with its own `-signer-id`. Every node but the bootstrap nodes
  themselves needs `floodfills`, reseed URLs, or both.
- `admission` (default `"open"`): `"open"` admits every router that speaks
  the mesh's network ID, which keeps it apart from the public networks but
  not from anyone who learns the ID and an address. `"allowlist"` admits
  only the routers in `allow_routers` and those of the `floodfills` read
  at start (so name the bootstrap nodes' router hashes in `allow_routers`
  too, for a floodfill file that is not there when a node starts), checked
  against each peer's verified router identity before a transport session
  is set up, inbound and outbound.
- `allow_routers`: router identity hashes in I2P base64 (44 characters). A
  router hash is not the node's `.b32.i2p` address: it names the router
  that carries the node's traffic on this mesh, and is kept across
  restarts in the configuration directory's `ivnp/mesh_<net_id>/` folder.
  The node has another on any other mesh.
- `advertise`: the IP address and port other nodes dial this one at, when
  it is not the listen address: a floodfill behind NAT or a load balancer.
  It needs `p2p.listen`, whose fixed port it forwards to; without
  `p2p.listen` the mesh listens on a port picked at each start.
- `exclusive` (default `false`): leaves `ivnp_net` and `i2p` off, so the
  daemon reaches peers only over the mesh and, with `p2p.lan`, the LAN.
  A mesh the daemon cannot start with (a mistake above) keeps an exclusive
  daemon off IVNP altogether, rather than on the public overlays; a daemon
  that is not exclusive starts without the mesh and logs why. A `p2p.mesh`
  that does not read as written (a field of the wrong type, as one path
  where `floodfills` takes a list; a `null` for `net_id`, `admission` or
  `exclusive`, or as an entry of a list; a key written twice; or a key of
  no field, as a typo of one) counts as exclusive unless it says
  `"exclusive": false`, so a typo never opens what was meant to be closed;
  Settings ▸ Network names the field.

Every daemon on a mesh writes `mesh-router.json` beside `config.json`, and
rewrites it as its router republishes its RouterInfo. A daemon whose
configuration leaves the mesh, or moves to another `net_id`, removes it; one
that fails to start on its mesh keeps it, so the file is no sign the mesh
is up:

```json
{
  "network": "mesh_42",
  "net_id": 42,
  "router_hash": "n2dTH4~DmYpN0VJ1dJp1jL2YTzSh1rJdKCnCwLV7cyc=",
  "router_info": "…base64…"
}
```

Its `router_hash` goes in the other nodes' `allow_routers`, and a
floodfill's file (or its `router_info`, for 85 minutes after it was
published) in their
`floodfills`. The daemon also logs the hash when it starts, and Settings ▸
Network shows it.

**Running a bootstrap node.** Any desktop `makod` is a floodfill and
transit relay on its mesh. To make one the mesh's bootstrap node, run it
where the others can reach it, with a fixed port and the address they dial:

1. On the bootstrap host, set `p2p.listen` to a fixed port (as
   `"0.0.0.0:4243"`) and `p2p.mesh.net_id`, plus `p2p.mesh.advertise` with
   its public IP and that port unless `p2p.listen` already names that IP.
   Open the port for TCP and UDP. On a host the internet reaches, also set
   `p2p.lan` to `false`: with `exclusive` on, the LAN network shares that
   port and answers anyone who probes it with the node's `.b32.i2p`
   address and its signed LAN RouterInfo, which lists its LAN and
   Tailscale addresses; the allowlist does not cover that answer. Start
   `makod`.
2. Make its `mesh-router.json` reachable as a file on each other node,
   kept current: a shared or synced folder, or a copy refreshed often
   enough that, counting the time since the bootstrap node last published
   its RouterInfo, it is never 85 minutes old. List that path
   in their `p2p.mesh.floodfills`. A node reads it each time it starts,
   and needs it then: do not count on a node finding the mesh again from
   what it learned before a restart. Two or more bootstrap nodes keep the
   mesh up while one restarts. A phone needs two desktop nodes on the
   mesh: it is reached through a 1-hop tunnel that another desktop node
   relays, and a node is no hop of its own tunnels.
3. For an allowlist, start each node once on the mesh, collect the
   `router_hash` of every `mesh-router.json`, and set `admission` to
   `"allowlist"` with them in `allow_routers` on every node, bootstrap
   nodes included; restart the daemons.

Where no file can be kept current, run
[`ivnp-reseed`](https://github.com/gosuda/ivnp/tree/main/cmd/ivnp-reseed)
with `-dedicated-netids <net_id>`: it crawls the mesh and serves its
current RouterInfos at `/i2pseeds.su3?netid=<net_id>`, so nodes given
`reseed_urls` and `reseed_certs` bootstrap at any time. It serves plain
HTTP: put it behind an HTTPS proxy whose certificate the nodes' systems
trust, as daemons fetch reseeds over `https://` alone. Start it with
`RESEED_SEED_PHRASE` set, from a phrase you keep: without one it makes a
new signing key at each start, and the `reseed-rsa.crt` handed to the
nodes stops matching its bundles. Its
crawler has to find the mesh first: put a bootstrap node's current
RouterInfo, raw (`router_info` decoded from base64), in
`<dedicated-seed-dir>/net-<net_id>/` as a `.dat` file before it starts,
or import it through its `-admin-listen` API. On an allowlisted mesh, add
the crawler's router hash (from that API's
`GET /admin/router-info?netid=<net_id>&format=json`, its `hash`) to the
nodes' `allow_routers`, or they turn it away. A bootstrap node's router
hash stays as long as its `ivnp/` folder does, so the allowlists need no
change when its address does.

Peers on a mesh are added and let in as on any network: by `.b32.i2p`
address in `peers`, with Settings ▸ Your devices deciding who is let in. The
allowlist decides which routers may carry the mesh's traffic at all.

### Meta prompts

Meta Prompts (v2) are managed in **Settings ▸ Automation ▸ Meta prompts** or via the
`mako meta` CLI (`mako meta list`, `show`, `check`, `run`), and are
owned and executed by `makod`. They are resolved across three scopes in strict
priority order:

1. **Project**: `<repo>/.mako/meta-prompts/<name>.md` (repository-shared; scripted
   prompts require repository trust approval via the GUI trust modal or
   `mako repo-trust allow`).
2. **User**: `~/.mako/meta-prompts/<name>.md` (synced across mutually trusted
   peers via CRDT).
3. **Built-in**: embedded in Mako (`//meta`, `//plugin`).

A higher-priority file of the same name overrides a lower-priority one; in
**Settings ▸ Automation ▸ Meta prompts**, **Copy to edit** copies a built-in to user scope,
and deleting the user copy restores the built-in. **Settings ▸ Automation ▸ Meta prompts**
also offers a live **Dry-Run** preview that runs read-only `mako.*` calls live
while stubbing side effects (`mako.ask`, `mako.spawn`, `mako.decide`,
`mako.tool`) and showing the recorded call trace.

Built-in meta prompts:

- **`//meta`**: has the session's agent author a Meta Prompt (v2) from your
  description and save it via [`save_meta_prompt`](agent-mcp.md#meta-prompts):

  ```
  //meta review a Go file for data races, with how strict as a select
  ```

- **`//plugin`**: builds and installs a Plugin API v2 plugin from your
  description.

When an agent calls [`save_meta_prompt`](agent-mcp.md#meta-prompts), `makod`
validates front matter, static AST rules, and QuickJS syntax, then shows an
approval card in Chat. Once you approve, the daemon atomically writes the file
to `~/.mako/meta-prompts/` (user scope) or `<repo>/.mako/meta-prompts/`
(project scope, auto-trusted for that hash), and it appears in `//` immediately.
What `//meta` tells the agent of the language is the reference below:

<!-- metaprompt:reference: from internal/agent/metaprompt/spec/builtin/meta.md -->
A Meta Prompt is a Markdown file named for how it is called: `review.md` is
`//review`. A name must match `^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`. Meta prompts
are resolved across three scopes in priority order: project
(`<repo>/.mako/meta-prompts/*.md`), user (`~/.mako/meta-prompts/*.md`), and
built-in (`//meta`, `//plugin`).

YAML front matter declares metadata and typed arguments; the body uses
Svelte-style markup with values in double braces `{{...}}` so single braces in
JSON and code stay plain text.

```markdown
---
description: Review changed files against a base branch
agents: [claude, codex:fast]   # agent or agent:profile; omit for every agent
tags: [review, git]            # lowercase [a-z0-9_-], up to 16
mode: prompt                   # prompt (default) or workflow
args:
  - name: files
    type: files
    description: Files to focus on (comma-separated or JSON array)
  - name: base
    type: branch
    default: main
  - name: depth
    type: integer
    default: 2
  - name: tone
    type: select
    options: [kind, blunt]
    default: kind
---
Review {{files}} against {{base}} ({{depth}} levels deep, {{tone}} tone).
You are {{agent}} ({{model}}) working in {{project}} on {{branch}}.
```

#### Front matter & argument types

Allowed front matter fields are `description`, `agents`, `tags`, `mode`, and
`args`; unknown fields are rejected. Each argument supports `name`, `type`,
`description`, `required`, `default`, `options`, and `rest`.

- Argument names match `^[A-Za-z_][A-Za-z0-9_-]*$` and cannot shadow built-in
  variables or `mako`.
- Scalar types:
  - `string` (default): single line of text
  - `text`: multi-line text
  - `integer`: whole number (JS `number`)
  - `number`: floating-point number (JS `number`)
  - `boolean`: `true`/`false`, `yes`/`no`, `on`/`off`, `1`/`0` (JS `boolean`)
  - `select`: one of `options` (`choice` was removed in v2; always use `select`)
  - `file`: single file path (single line, trimmed)
  - `branch`: git branch name (single line, trimmed)
  - `agent`: agent or `agent:profile` target (single line, trimmed)
- Multi-value types (JS `Array<string>`):
  - `files`: list of file paths
  - `list`: list of strings
  - Pass as comma-separated items (`a.go,b.go`, quoting items containing commas
    like `"a,b.go",c.go`) or a JSON string array (`["a.go","b.go"]`).
  - With `rest: true` on the last argument (`string`, `text`, `files`, or
    `list`), `files`/`list` split on whitespace and/or commas outside quotes
    (or decode a JSON array).
  - Interpolating a multi-value argument by bare name (`{{files}}`) joins its
    items with `", "`; iterating with `{#each files as f}` iterates the array
    directly.

Built-in variables available in every meta prompt: `agent`, `profile`, `model`,
`project`, `branch`, `repo`, and `date`. In a new session's first prompt,
`project` is the folder picked, and `branch` its branch; with a new worktree,
`branch` is the one typed for it, or empty when Mako names it.

#### Markup, control flow, and composition

`{{name}}` inserts an argument or built-in variable; `{{expression}}` evaluates
a JavaScript expression (supporting `await`) reading arguments by name or
`args["..."]` and built-ins by name or `vars["..."]`. Text is inserted as-is,
`undefined`/`null` as empty, and objects as JSON.

```svelte
{#if depth > 2}
Read every line.
{:else if depth === 2}
Read it carefully.
{:else}
Skim it.
{/if}

{#each files as file, i}
  {@const base = file.split("/").pop()}
  {{i + 1}}. {{base}}
{:else}
No files specified.
{/each}

{#snippet rules(strict)}
- Keep functions focused.
{#if strict}
- No TODOs.
{/if}
{/snippet}
{@render rules(true)}

{@use checklist target=base strict=true}
```

- `{#match subject}` matches a name or expression against `{:pattern}` arms
  (`word`, `"quoted"`, numeric ranges `1..=3` / `1..3` / `3..` / `..=10`, `_`,
  joined by `|`) and `{:else}`. Every possible value of a `select` or `boolean`
  argument must be covered.
- `{@const decl}` binds a constant in the current block scope.
- `{#snippet name(params)}...{/snippet}` and `{@render name(args)}` define and
  call reusable async markup helpers.
- `{@use name key=expr ...}` composes another meta prompt (`await mako.use(...)`)
  with typed arguments (max nesting depth 4, cycle-checked).
- `{#raw}...{/raw}` preserves its contents literally (nesting pairs of `{#raw}`
  and `{/raw}` match each other).
- Standalone lines containing only tags are stripped so control blocks leave no
  extra blank lines.

#### Shared-scope JavaScript / TypeScript blocks

Fenced `js`, `javascript`, `ts`, or `typescript` blocks execute in a shared
outer `async` scope:

- **` ```js run ` (or `ts run`)**: executes statements directly in the shared
  scope and emits no output. Top-level `const`, `let`, `var`, `function`, and
  `class` declarations are directly visible to all subsequent `{{...}}` holes,
  control tags, `{@use}` arguments, and script blocks.
  - Top-level `return` is forbidden in `js run` (use `if`/`else` or a value
    `js` block instead).
  - Duplicate top-level `const`/`let`/`class` redeclarations (including
    colliding with an argument or built-in variable in the same scope) are
    rejected at compile time.
- **` ```js ` (value block, without `run`)**: evaluates and inserts its result
  into the output. If it uses top-level `return` or `await`, it runs as an
  `async` IIFE closing over all outer `const`/`let` variables; otherwise its
  last expression's completion value is inserted.

````markdown
```js run
mako.status("Checking repository status...");
const status = await mako.git.status();
const diff = await mako.git.diff({ staged: true });
```

Branch: {{status.branch}} (clean: {{status.clean}})

```js
return diff ? "```diff\n" + diff + "\n```" : "No staged changes.";
```
````

#### Host API (`mako.*`)

Inside scripts and expressions, the frozen `mako` host object provides:

- `await mako.agents(agentOrOpts?)` — lists configured agents, profiles
  (`allowMetaPrompt`), models, and effort levels (`{ nodeId, agents }`).
- `await mako.spawn(optsOrPrompt)` — spawns a Mako sub-agent session and returns
  `{ sessionId, agent, profile, name, project }`. In a new session's first
  prompt only `mode: workflow` can: there is no session yet for the agents of
  a prompt to report to.
- `await mako.ask(optsOrPrompt)` — runs a one-off non-interactive prompt
  (`{ agent, profile, target, model, effort, yolo, project, prompt, format, schema }`).
  Set `format: "json"` or `schema` for structured JSON output.
- `await mako.decide(opts)` — calls the configured decision model; shorthands:
  `mako.decide.choice(state, optionsOrCriteria, extra?)`,
  `mako.decide.yes(state, instructions?, extra?)`,
  `mako.decide.noul(state, instructions?, extra?)`,
  `mako.decide.score(state, levelsOrCriteria, extra?)`.
- `await mako.git.status()` — returns `{ branch, head, clean, files: [{ path, index, worktree }] }`.
- `await mako.git.diff(opts?)` — returns diff text (`{ staged, base, paths, maxBytes }`, default cap 128 KiB).
- `await mako.git.log(opts?)` — returns commits `[{ hash, shortHash, author, date, subject }]` (`{ limit, base, path }`, default 10, max 100).
- `await mako.fs.read(path, opts?)` — reads a regular file inside the project root sandbox (default cap 256 KiB; symlinks escaping the repo and special files are blocked).
- `await mako.fs.glob(pattern)` — lists sorted regular files inside the project root matching a glob including `**` (max 500 results; throws rather than look through more than 500 000 files and folders).
- `await mako.fs.grep(patternOrOpts, opts?)` — fast cached code search across the project root powered by `ggrep` (with persistent mmap trigram index; accepts `(pattern, opts?)` or `{ pattern, paths, types, typesNot, globs, fixedStrings, ignoreCase, caseSensitive, wordRegexp, hidden, noIgnore, context, before, after, maxMatches, maxPerFile, filesOnly }`, returns `{ matches, files, count, truncated, cached }`; `.git` and paths outside the project root are blocked).
- `await mako.session.info()` — returns `{ sessionId, nodeId, agent, profile, model, project, branch }`.
- `await mako.session.recent(limit?)` — returns recent turns `[{ role, text }]` (default 6, max 30).
- `await mako.use(name, args?)` — renders another meta prompt (max depth 4, cycle-checked).
- `mako.status(message)` — emits a real-time progress message to the client.
- `await mako.tool(name, args?)` — invokes a Plugin API v2 contributed MCP tool.

#### Sandbox, Dry-Run, and Trust

Scripts execute in a sandboxed QuickJS runtime (10s CPU budget, 128 MiB heap, 5m
wall timeout for host calls). Plain meta prompts (text and bare argument/built-in
placeholders only) run in pure Go without QuickJS and need no trust approval.
Project-scoped meta prompts containing scripts, expressions, control flow, or
`{@use}` require repository trust (`mako repo-trust allow` or the GUI trust
modal) before execution. Dry-run previews execute read-only `mako.*` calls
while stubbing side-effectful calls (`spawn`, `ask`, `decide`, `tool`) and
recording a call trace.

Call a meta prompt in Chat with its arguments in order, or by name, quoting
what has spaces: `//review "src/my file.go" tone=blunt`. In `mode: workflow`,
Chat clears the composer and surfaces spawned sessions or summary notifications
without forcing an empty chat turn. A meta prompt not matching the session's
agent is filtered out, and a `//` draft naming no meta prompt is sent as typed.
<!-- /metaprompt:reference -->

### Agent instructions

Agent instructions are Markdown files that Mako adds to the system prompt of
the agents it starts. Manage them in **Settings ▸ Agents ▸ Instructions**, or
edit `~/.mako/instructions/*.md` directly. They sync with your mutually trusted
devices.

An agent gets, in this order:

1. **Mako Core**: how to use Mako's tools, when those are on.
2. **Built-in**: **TeX math in Chat** (`chat-tex.md`), which tells agents that
   Chat typesets TeX. It is on by default.
3. **Yours**: every enabled file that matches the agent, by `order`, then name.

**Preview assembled** shows the instructions for the agent you choose.

```markdown
---
name: House style
description: How I like replies
enabled: true                  # true when omitted
order: 10                      # lower comes first
agents: [claude, codex:fast]   # agent or agent:profile; omit for every agent
exclude_agents: [claude:quick] # wins over agents
---
Reply in Korean.
{#if project === "mako"}
Follow AGENTS.md before anything else.
{/if}
{@use _common}
```

A name uses lowercase letters, digits, `.`, `_` and `-`. A file whose name
starts with `_` is a partial: it is only included where another file has
`{@use _name}`. There is no front matter field for projects; test `project` or
`project_path` in the body as above.

The body uses the markup of [Meta prompts](#markup-control-flow-and-composition)
without script blocks or `mako.*` calls. It can read `agent`, `profile`,
`target`, `mode` (`main` or `subagent`), `project`, `project_path`, `space`,
`node`, `os`, `arch`, `date`, `mcp_enabled`, `mcp_mode` and `delivery`. Put text
that has `{{` or `{#` of its own between `{#raw}` and `{/raw}`.

A file can be up to 32 KiB, and a library up to 64 files and 1 MiB. A file with
an error is skipped and listed in Settings.

To change a built-in's text, choose **Customize copy** in Settings, which saves your copy
under its file name. **Reset to default** removes the copy. Turning an unchanged
built-in off saves only `enabled: false`, so it still follows the text of later
Mako versions.

Claude Code, Codex, Antigravity, Pi and OMP get the instructions directly, even
with Mako's tools off. Other agents get them through Mako's tools. Changes apply
to sessions started afterwards.

### Lifecycle hooks

Lifecycle hooks are shell commands that mako runs on the events of an
agent's session:

- `on_session_start` runs once, when mako starts a new session. It does
  not run again when a session wakes from sleep, when mako resumes a
  saved session, when the daemon reattaches after a restart, or when
  you rewind a conversation into a new session.
- `on_turn_done` runs when the agent ends a turn: once for each turn,
  even when the agent tells mako of the turn's end more than once. Each
  agent in the table above, other than the shell, tells mako when a turn
  ends.
- `on_session_end` runs when the agent's session ends by itself. Claude,
  Codex (with its hooks feature), pi, oh-my-pi and OmO tell mako so.
  Claude also does on `/clear`, which starts a new conversation. For the
  other agents, agy and opencode among them, and for an agent that
  crashes, it runs when the agent's program exits. It does not run when
  you close a session, when mako puts a session to sleep, or when the
  daemon stops.

No lifecycle hook runs for a plain shell session. Your own hooks are in
`hooks.json` beside `config.json`:

```json
[
  {"name": "format", "event": "on_turn_done", "command": "gofmt -w .", "agents": ["claude", "codex"]},
  {"event": "on_session_end", "command": "say done", "timeout_sec": 10, "enabled": false}
]
```

A repository can keep its own in `.mako/hooks.toml` at its root:

```toml
[[hook]]
event = "on_turn_done"
command = "make lint"
```

`agents` limits a hook to those agents' sessions; left out, or with `"*"`,
it runs for every agent. `enabled = false` keeps a hook without running
it. A file with a field mako does not know, a hook without a known event
or a command, a negative `timeout_sec`, or anything after the array runs
none of its hooks, not even the good ones, and the daemon's log says why.

A hook runs with `sh -c` (`cmd /C` on Windows) in the session's folder.
Your own hooks run first, one after another. A session's hooks run one
event at a time, in the order mako hears of its events. Each hook gets
`AGENT_MAKO_SESSION`, `AGENT_MAKO_AGENT`, `AGENT_MAKO_PROJECT`,
`AGENT_MAKO_EVENT` and `AGENT_MAKO_BRANCH` in its environment, never in
its command. The branch is the one checked out in the session's folder
when the event fired. A hook runs for `timeout_sec` seconds at most: 30
when not set, and never more than 300. When its command exits or times
out, mako kills what the command left running. Mako keeps the first 16
KiB of a hook's output. If the hook fails, the daemon's log shows that
output. Hooks run in the background: a hook that fails, hangs or times out
does not stop or hold the session or its agent. When the daemon stops, it
kills the hooks that are running.

On Windows, two things are different:

- `cmd` puts the value of a variable that the command names as
  `%AGENT_MAKO_BRANCH%` (or `%NAME:...%`, or `!NAME!`) into the command's
  text before it runs the command. A branch can be named `x&calc`, so a
  value with `&`, `|`, `<`, `>`, `^`, `"`, `%`, `!`, `(` or `)` would run
  as commands. Mako does not run a hook whose command names such a value
  that way, and the daemon's log says why. A program or script that the
  command runs can still read the value from its environment.
- Mako kills only `cmd` when the command exits or times out. The programs
  that `cmd` started keep running, and mako stops reading their output 2
  seconds after `cmd` ends.

A repository's hooks run with your permissions, so mako runs them only
after you trust `.mako/hooks.toml` as it reads (see
[Repository commands](#repository-commands)). Mako reads the file from
the main work tree of the repository, also for a session in a folder of
it or in another worktree of it, so one trust covers them all. A folder
whose `.git` points into a repository that does not list it as one of
its worktrees is a repository of its own, and does not run that
repository's hooks. Until you
trust it, and again after it changes, mako runs your own hooks but none
of the file's. The app and `mako run` then tell you so, with the command
that trusts it. Set `MAKO_NO_LIFECYCLE_HOOKS=1` in the daemon's
environment to run no hooks at all.

## Security

- **Vouch with your SSH key.** Each machine vouches with its SSH key,
  `~/.ssh/id_ed25519.pub` (or `id_ecdsa`, `id_rsa`), unless Settings ▸
  This computer names another or none; its private half must be in the SSH agent
  or beside it without a passphrase. Machines vouched for by one key let
  each other in, and a machine that lets the key in lets them all in. A
  machine whose `~/.ssh/authorized_keys` has the key, so that it logs in
  there by SSH, lets them in as well.

Letting a key in hands its holder the machine: a machine you let in can
start programs and read and write files on yours. Trust runs one way, so
letting a server's key in on your laptop is a separate decision from
letting the laptop's in on the server.

Between daemons, IVNP authenticates each peer's destination key end to end,
and one whose key is not let in gets nothing: no requests, no sessions, and
no state updates. Private identity and router state live in `ivnp.key`
(`0600`) and `ivnp/` inside `MAKO_HOME` (excluded from agent workspace
sandboxes). The CLI and the app talk to their own daemon on a socket only
your user can open, so nothing but the IVNP ports faces the network, and
they can face the internet.

## Repository commands

A repository can track a file that tells mako to run commands for it on
its own, such as a command to run in each new worktree or on a session's
events. Each feature that reads such a file says which file it reads.
Anyone who can commit to the repository can write such a file, and so
can an agent that works in it. So mako runs these commands only after
you read the file and trust it. Each trust is for one file of one
repository, as the file reads now. When the file changes, mako stops
running its commands until you trust it again. Agents cannot trust a
file for you.

```sh
mako repo-trust allow path/to/file   # show the file, ask, and trust it as it reads
mako repo-trust show path/to/file    # show the file, and if it is trusted
mako repo-trust                      # list the files you trust
mako repo-trust revoke ~/src/app     # forget every file of a repository
```

With `-node`, give the file's absolute path on that node: mako sends it as
you typed it. A file of a linked worktree stands for the same file of the
repository's main work tree, which is the one mako reads and trusts.

The desktop app shows the whole file in a dialog with a Trust button when
mako skips its commands, in the window you are in. If the file changes
before you trust it, mako refuses the trust, and the dialog offers Reload
to show the file as it reads now. The trust is kept on the machine of the
repository, in `repo-trust.json` in its configuration folder.

## Custom actions (`actions.js`) and `mako config check`

For personal workflows that do not need a full plugin manifest and directory,
create `$MAKO_HOME/actions.js`. `makod` runs it inside an isolated QuickJS
runtime and reloads it automatically when its modification time changes:

```js
mako.action("deploy-branch", {
  title: "Deploy Branch",
  description: "Pick target environment and branch across connected devices",
  shortcut: "cmd+shift+y",
}, async (ctx) => {
  const env = await mako.pick("Target environment?", [
    { id: "staging", label: "Staging" },
    { id: "prod", label: "Production" },
  ]);
  if (!env) return null;
  const branch = await mako.input("Branch to deploy?", { defaultValue: "main" });
  if (!branch) return null;
  await mako.sessions.open("claude", {
    project: ctx.project,
    name: `${env}:${branch}`,
    prompt: `Deploy ${branch} to ${env}`,
  });
  return { env, branch };
});

mako.on("session.done", (ev) => {
  mako.log("turn finished:", ev.sessionId, ev.turnId);
});

mako.every("5m", async () => {
  const running = await mako.sessions.list({ state: "running" });
  mako.log("running sessions:", running.length);
});
```

- **Command Palette & Shortcuts.** Custom actions appear under `Action: …` in
  the desktop Command Palette (`⌘K`) and can also be bound in `$MAKO_HOME/gui.json`
  under `"shortcuts": { "action:deploy-branch": "cmd+shift+y" }`. A `shortcut`
  in `actions.js` comes before a built-in default on the same chord, and after
  anything `gui.json` binds to it.
- **Cross-device prompts.** `await mako.input(...)` and `await mako.pick(...)`
  open in the Command Palette of every connected client (including paired mesh
  peers); the first device to answer resumes QuickJS execution and dismisses the
  prompt everywhere else.
- **Session & lifecycle APIs.** `mako.sessions.{list,open,send,rename}` operate
  on peer-visible sessions, `mako.on(...)` subscribes to `session.created`,
  `session.status`, `session.done`, and `session.exited`, and `mako.every(...)`
  runs periodic timers (>= `1s`) stopped cleanly on reload or daemon shutdown.
- **CLI & config validation.** Run `mako action list [--json]` and
  `mako action run <id> [--input <val>...] [--json]` from the terminal, and run
  `mako config check [--json]` to validate `config.json`, `gui.json`, and
  `actions.js` for typos, unknown fields, and syntax/schema errors before
  reloading.

## Remote browser (`mako open`) and file copy (`mako cp`)

### Opening URLs, OAuth flows, and files (`mako open`)

`mako open` launches URLs and files in your local client's default browser or
desktop application, even when invoked inside a remote session over the Mako
mesh or an SSH host.

Sessions started by `makod` automatically export `BROWSER=mako-open` whenever
`BROWSER` is unset (via a single-word `mako-open` helper shim placed on session
`PATH`), so CLI tools that launch browser OAuth flows directly or via shell
(`gh auth login`, `gcloud auth login`, `npm login`, Python `webbrowser`,
`xdg-open` fallbacks, etc.) open directly on your connected laptop (`mako-gui`,
`mako attach`, or `mako open --listen`). You can also configure standalone
shells with:

```sh
eval "$(mako open --env)"               # POSIX sh / bash / zsh
mako open --env --shell fish | source   # Fish
mako open --env --shell pwsh | Invoke-Expression # PowerShell
```

When a remote session (or `mako open --node <remote-node> <url>`) opens a
loopback URL (`http://localhost:<port>/...`, `127.0.0.1`, or `[::1]`) or an
external OAuth authorize URL carrying a loopback `redirect_uri`:

- Mako automatically opens a local loopback TCP forwarder tunneling through the
  mesh to `<remote-node>:<port>`.
- It binds `127.0.0.1:<port>` (and `[::1]:<port>` when IPv6 is enabled) whenever
  that port is free locally so OAuth `redirect_uri=http://localhost:<port>/callback`
  parameters work byte-for-byte unchanged, falling back to a free local port and
  rewriting the callback port only when `<port>` is already occupied on your
  client machine.
- Forwarded listeners close automatically after 5 minutes of inactivity
  (configurable via `--tunnel-timeout <dur>` or kept open with `--wait`; pass
  `--no-tunnel` to disable loopback forwarding).

When `mako open` targets a remote file (`mako open build-box:~/docs/spec.pdf`,
`mako open ssh:prod:/var/log/app.log`, or `mako open ./notes.md` inside a remote
session), the client downloads the file (up to 64 MiB) into a `0700` local
temporary folder preserving its base filename. Passive media, document, and
plain-text extensions (`.pdf`, `.png`, `.jpg`, `.gif`, `.webp`, `.txt`, `.md`,
`.log`, `.csv`, `.json`, etc.) open directly, while executable, script, or
handler extensions are safely revealed in the OS file manager instead of
executed unless `--allow-unsafe` is passed.

### Atomic cross-node file and directory copy (`mako cp`)

`mako cp` copies files and directories across local paths and `<node>:<path>`
endpoints (`local -> remote`, `remote -> local`, `remoteA -> remoteB`, and
`local -> local`), expanding `~/` against each remote node's home directory and
treating Windows drive paths (`C:\...`, `C:/...`) as local paths:

```sh
mako cp ./artifact.tar.gz build-box:~/releases/
mako cp build-box:/var/log/app.log ./app.log
mako cp -r laptop:~/project/dist prod:/srv/www/dist
mako cp --json box-a:~/out.bin box-b:/tmp/out.bin
```

Every file destination (local or remote) is written in chunks to a sibling
`.mako-cp-*.tmp` file in the destination directory and atomically renamed into
place only after the full byte count is verified; on any mid-transfer failure,
the temporary file is removed and any pre-existing destination file remains
untouched. With `-r`, an entry whose name the destination cannot hold, such as
`10:15.log` on Windows, is named on stderr and left out; the rest is copied,
and the command exits with an error.
