# mako usage reference

[English README](../README.md) · [한국어 README](../README.ko.md)

## Command line

```sh
mako nodes                    # the machines on the mesh
mako agents                   # the agents and profiles this machine can start
mako run claude               # start Claude in the current folder, and attach
mako -worktree run claude     # ...in a new isolated git worktree
mako -branch feat/x run claude # ...in a new git worktree on branch feat/x
mako run claude:opus          # ...with its "opus" profile
mako -node <id> run codex     # ...on another machine
mako ls                       # every session on the mesh
mako attach <session-id>      # pick a session up again
mako send <session-id> "ls" --enter # send text to a session terminal
mako send-key <session-id> Ctrl+C   # send named key presses to a session terminal
mako capture <session-id> --format text # dump screen and scrollback (text, html, vt)
mako wait <session-id>        # block until a session exits and return its exit code
mako run --wait shell -- -c 'go test ./...' # run a command and return its exit code
mako rename <session-id> api  # name it
mako kill <session-id>        # end it
mako addrs                    # this daemon's addresses, to give other nodes
mako devices                  # devices attached to the mesh's machines
eval "$(mako borrow pixel)"   # use another machine's Android device with adb here
mako -device pixel run claude # ...or give it to an agent
mako access                   # this machine's key, requests, and the keys let in
mako request <node> [note]    # ask another machine to let this one in
mako allow <node>             # let in a machine that asked
mako whoami [--json]          # current node, connection mode, session, and project
mako completion <shell>       # generate completions (bash, zsh, fish, powershell, nushell)
```

### Stopping and restarting the local daemon

`mako daemon stop` and `mako daemon restart` keep running local agent
sessions alive. Each agent runs under a `mako-core` session core that
stays up even if `makod` crashes or you replace it during an upgrade.
When `makod` starts again, it automatically reattaches to those sessions.
After a stop, run `mako daemon start` to bring the daemon back.

To stop the daemon and close **all running local sessions**, run
`mako daemon stop --kill-sessions`. This also cleans up the session
cores. If `makod` has already exited, the command contacts the cores
directly. If `makod` is unresponsive, use
`mako daemon stop --kill-sessions --force` to terminate it and clean up
the cores. On its own, `--force` allows the CLI to terminate a stuck
daemon while keeping sessions alive.

#### Linux systemd services

For a user or system `makod.service` unit, set `KillMode=process` to
preserve sessions across service restarts. The default `KillMode=control-group`
stops every process in the unit, including the cores and their agents.
For a user unit, run `systemctl --user edit makod.service` and add this
drop-in. For a system unit, use `sudo systemctl edit makod.service`.

```ini
[Service]
KillMode=process
```

With this setting, `systemctl --user restart makod` stops only the main
daemon process. The cores and agents keep running, and the new daemon
reattaches to them.

## The desktop app

`mako-gui` is a window onto the mesh:

- **Sidebar.** Projects and their sessions, with each session's host,
  branch and last activity. A repository cloned on several machines, in
  folders of any name, is one project, by the repository its origin
  remote is of. Sessions can be pinned, searched and dragged
  into panes. Dropping a session onto another project or host starts the
  same agent there.
- **Tabs and panes.** Open sessions as tabs, and drag them to split, move
  or reorder panes. Each pane's tab bar has a launcher for every agent the
  node can start.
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
  type an answer.
  Click the screen to use the agent's keyboard controls. A rail down the
  left edge has a tick for each prompt: hover one to see the prompt and
  how the reply ended, click it to go there. **Answer the
  agent** also opens it manually; **Back to message** restores the composer
  with your draft intact.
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
  folders and all, and a file dragged within the tab moves. A file dropped
  anywhere else opens in a tab.
- **Editors.** Open a file or folder of this machine in VS Code, Cursor,
  Windsurf, Zed, Sublime Text or a JetBrains IDE, from the Files tab, or
  from a file's or a diff's tab at its line.
- **Command palette** (⌘K), **go to file** (⌘P), and English and Korean
  interfaces with light and dark themes.
- **Remote SSH hosts.** Connect to any Linux or macOS server over OpenSSH
  directly from the New Session **Environment** picker (**Add SSH host…**) or
  **Settings ▸ Nodes**. Mako reads your `~/.ssh/config` aliases (including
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
- **Prompt templates.** Type `//` in Chat's composer to pick one of your
  [prompt templates](#prompt-templates) by name; Tab completes it, and
  Enter sends the prompt it makes from the arguments after it.
  `//template` and a description has the agent write one for you.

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
| pi, omp, omo | Experimental | Written from their published formats; the extension runs under Node in tests, not yet in the agents |
| OpenCode, OmO on it | Experimental | Written from OpenCode's source; the plugin runs under Node in tests, not yet in OpenCode |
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
| Codex | `codex` | ✓, with subagents | hooks, through `-c` (versions with the hooks feature) | ✓ | `-c mcp_servers…` | `codex resume` | learned from its hook or log |
| Antigravity | `agy` | ✓ | hooks, in agy's global `hooks.json` | — | — | `--conversation` | learned from its hook |
| pi | `pi` | ✓ | an extension mako writes (`--extension`) | — | the same extension | `--session` | set by mako (`--session-id`) |
| oh-my-pi | `omp` | ✓ | an extension mako writes (`--extension`) | — | — | `--resume` | learned from its extension |
| OmO (own edition) | `omo` | ✓, with OmO's agent tools | an extension mako writes (`--extension`) | — | the same extension | `--session` | set by mako (`--session-id`) |
| OpenCode, OmO on it | `opencode` | ✓, as mako's plugin writes it down | a plugin mako writes, in `OPENCODE_CONFIG_CONTENT` | — | the same variable | `--session` | learned from its plugin |
| Shell, anything else | `$SHELL`, any | — | — | — | — | — | — |

Status is the session's dot: working, waiting for you, done, or error. Every
agent above reports when it works and when its turn ends; only Claude
also says when it waits on you. Plain shell and general CLI sessions also
support the **Program Status Protocol (OSC 7501)**, allowing tools to report
`idle`, `working` (with optional `progress`), `blocked` (`permission`,
`question`, `auth`), `done`, `error`, and `clear`, and to probe support with
`\x1b]7501;?\x1b\\`.

### Limitations

- **Claude Code.** None beyond Claude's own; its approvals and status line
  need a launch that brings no `--settings` of its own.
- **Codex.** Its log keeps a tool only once it has finished, so a running
  tool does not show in Chat. It does not say when it waits on you.
  Versions without the hooks feature are followed through their log alone.
- **Antigravity (`agy`).** agy takes hooks from no command line, so mako
  keeps an entry named `mako-…` in `~/.gemini/config/hooks.json`. It runs
  in every agy, does nothing outside mako's sessions, and stays if mako is
  removed. agy's approvals are its own, in its terminal, and its subagents
  do not show. Conversations older than agy's prompt history have no
  working directory, so only their hook binds them.
- **pi, omp, omo.** A session's log keeps every branch taken back from an
  earlier message; Chat shows them in the order they were written, the
  abandoned with the current. omp takes no MCP servers from a launch, and
  on Linux and macOS a `$XDG_DATA_HOME/omp` that exists moves its
  sessions where mako does not look.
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
their node (Settings ▸ Extensions), plus any you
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

**Access.** The keys a machine lets in are in `authorized_keys` beside
`config.json`, in OpenSSH's format: other machines' own keys, which
`mako access` prints, and SSH keys. Edit it by hand or with `mako access`,
`allow`, `deny`, `trust` and `revoke`; a change holds at once.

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

When you remove a worktree, Mako first refuses it if it has changes,
cancels any queued or running `setup_cmd` or `session_close_cmd` for that
worktree, runs `teardown_cmd`, and takes out the links and unchanged
copies that it made. If `teardown_cmd` fails, Mako removes the worktree
anyway and shows the failure. Mako removes only a worktree that git lists
for the repository.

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

Mako quiesces the running agent first, snapshots the staged index and
working tree under `refs/mako/promote/<session-id>`, creates the worktree
and transfers all staged, unstaged, and untracked changes before running
`shared_paths`/`copy_paths` and `setup_cmd`, re-roots and restarts the
session in place (resuming natively for `codex` and `agy`, using a
budgeted transcript handoff for cwd-keyed and ACP drivers, and injecting
a promotion notice on every agent), and cleans the main checkout last
only if it did not change concurrently (preserving `shared_paths` and
`copy_paths` sources). When another live session is active in the main
checkout, uncommitted changes are copied instead of cleared from main.
Sandboxed and direct-SSH sessions cannot be promoted.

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
`config.json` and Settings ▸ Daemon:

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
set under `p2p.mesh` in `config.json` or in Settings ▸ Daemon ▸ Dedicated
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
  Settings ▸ Daemon names the field.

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
Daemon shows it.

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
address in `peers`, with Settings ▸ Access deciding who is let in. The
allowlist decides which routers may carry the mesh's traffic at all.

### Prompt templates

Prompt templates are edited in Settings ▸ Templates, and kept as Markdown
files in `templates/` beside `config.json`: the window's own, which fills
a template in and sends the prompt to whichever node the session is on.
The page checks a template as Chat would read it before saving it; saving
rewrites the file, so comments in a file written by hand are not kept.

mako also comes with **built-in templates**, listed in Chat and in
Settings ▸ Templates as built in. A file of yours of the same name stands
in for one: **Copy to edit** on its page makes that file, and deleting it
brings the built-in back. There is one so far, `//template`, which has the
session's agent write a template from what you describe after it, no
quotes needed:

```
//template review a Go file for data races, with how strict as a choice
```

The agent saves it with the mako MCP server's
[`save_template`](agent-mcp.md#prompt-templates), which checks it as this
page does. Chat shows you the template, and replacing one of yours shows
what changes; it is saved among your templates, in the folder of the
window you allow it in, only once you do, and is in `//` at once. It is
offered to the agents that get the mako MCP server. What it tells the
agent of the language is the reference below, word for word.

<!-- prompttmpl:reference: the built-in //template's own, in internal/prompttmpl/builtin/maker.md; go test ./internal/prompttmpl -run TestReferenceInDocs -update writes it here -->
A template is a Markdown file named for it: `review.md` is `//review`. A
name has no spaces, slashes, backslashes or colons, and does not begin
with a dot. YAML front matter says what a template is for, which agents
it is offered to and the arguments it takes; the rest is the prompt,
written as Svelte writes markup, its values in double braces so that the
braces of JSON and code in a prompt stay text.

```markdown
---
description: Review a file
agents: [claude, codex:fast]   # by agent, or agent:profile; left out, every agent
args:
  - name: file
    type: string
    required: true
    description: The file to review
  - name: depth
    type: integer
    default: 2
  - name: tone
    type: select
    options: [kind, blunt]
    default: kind
---
Review {{file}} {{depth}} levels deep, in a {{tone}} tone.
You are {{agent}} ({{model}}) working in {{project}} on {{branch}}.
```

The front matter has `description`, `agents` and `args`, and an argument
`name`, `type`, `description`, `required`, `default`, `options` and
`rest`; a field of another name is refused. An argument's name is letters,
digits, `_` and `-`, beginning with a letter or `_`, and is not a built-in
variable's. Its `type` is `string` (one line, the default), `text` (lines
and all), `integer`, `number`, `boolean` (`true`/`false`, `yes`/`no`) or
`select` (one of its `options`; `choice` is accepted as an alias). It can be `required`, or have a
`default`; otherwise it is empty when left out. The last argument, if it
is a `string` or `text`, can take the `rest` of a call as it is typed,
spaces and quotes and all, once those before it are given: with `rest:
true` on an argument `ask` after `file`, `//explain main.go why it leaks`
gives `ask` the text `why it leaks`.

The built-in variables are `agent`, `profile`, `model` (as the agent's
latest reply reports it), `project`, `branch`, `repo` and `date`.

`{{name}}` is an argument's value, as the call gave it, or a built-in
variable's; `{{expression}}` is a JavaScript expression's, which reads the
arguments by name (numbers and booleans as their types say) or as `args`,
and the built-in variables by name or as `vars`. Text is put in as it is,
`undefined` and `null` as nothing, anything else as JSON. A name that is
none of these, nor defined before it, is refused; a `{{…}}` that holds no
JavaScript, as another template language's `{{.Field}}`, is text.

The blocks are Svelte's:

```svelte
{#if args.depth > 2}
Read every line.
{:else if args.depth === 2}
Read it.
{:else}
Skim it.
{/if}

{#each files as file, i}
  {@const name = file.split("/").pop()}
  {{i + 1}}. {{name}}
{:else}
No files.
{/each}

{#snippet rules(strict)}
- Keep functions short.
{#if strict}
- No TODOs.
{/if}
{/snippet}
{@render rules(true)}
```

`{#each}` takes anything `Array.from` does, or a number for that many
indexes; `{@const}` names a value within the block it is in; a snippet is
a function its `{@render}` calls, known throughout the block it is in. A
line of tags alone goes with them, so blocks over lines of their own leave
no blank line; a `{` that begins no tag, as JSON's, is text.

`{#match subject}` picks text by a value as Rust's `match` does: each
`{:pattern}` begins an arm for the values its pattern matches, `{:else}`
one for the rest. The subject is a name, matched by its value as text, or
a JavaScript expression.

```markdown
{#match tone}
{:kind | "plain"}
Be encouraging.
{:blunt}
Be direct.
{/match}
Read it {#match args.depth}{:1..=2}quickly{:else}closely{/match}.
```

A pattern is a word, as the value is spelt; a `"quoted"` text; a range of
numbers (`1..=3` with its end, `1..3` without, `3..`, `..=10`); or `_`, any
value, as `else` is; `|` joins patterns. As in Rust, a block must cover
every value, or the template is not saved: each of a choice's options,
`true` and `false`, or the rest with `{:else}`. A pattern its argument
cannot take, as an option a choice does not have, is refused too.

A fenced ` ```js ` block runs its JavaScript where it is and gives way to
the value it ends on: its last expression, or what it returns when it
returns or awaits outside the functions it defines. A ` ```js run ` block
only runs, in the global scope, so what it defines with `var` or
`function` every later expression and block reads; what it defines with
`let`, `const` or `class` only it sees. One that returns or awaits runs as
a function, whose names are all its own: it shares what it sets as
`globalThis.name = …`. A later piece that reads a name a run block keeps to
itself is refused when the template is saved, saying how to share it.

````markdown
```js run
var lines = n => n === 1 ? "one line" : n + " lines";
```
Review {{file}}, about {{lines(depth * 40)}}.

```js run
globalThis.plan = await mako.ask("claude", `Plan a review of ${file} in three steps.`);
```
Follow this plan: {{plan}}
````

A script's `{{…}}` is not filled in: it reads the arguments and built-in
variables by name, or as `args` and `vars`. An argument whose name
JavaScript cannot spell as a variable's, as `my-file` or `default`, is
read as `args["my-file"]`.

Inside scripts, `{@const ...}`, `{#if ...}`, `{#each ...}`, `{#match ...}`, and
`{{...}}` expressions, a frozen `mako` host object is available for multi-agent
and decision workflows (with `await`). It works when the template is sent
to a session; Settings ▸ Templates' preview has none to call. An agent is
named as `agent`, `profile` and `target` (`"agent:profile"`), and a call
takes the target and the prompt as two strings for short:
`mako.ask("claude:fast", "…")`.

- `await mako.agents(agentOrOpts?)` — lists offered agents (`agy`, `claude`,
  `codex`, `pi`, `omp`, `omo`, `opencode`, etc.), their profiles, models, and
  effort levels (`{ nodeId, agents }`). Pass `"claude"` or
  `{ agent: "claude", refresh: true }` to inspect a specific agent's models.
- `await mako.spawn(optsOrPrompt)` — spawns a new Mako sub-agent session and
  returns `{ sessionId, agent, profile, name, project }`. Pass
  `{ agent, model, effort, yolo, name, project, prompt }` or
  `{ profile, target: "claude:reviewer", prompt }`.
- `await mako.ask(optsOrPrompt)` (alias `mako.prompt`) — runs a one-off
  non-interactive prompt without keeping a session alive. Accepts
  `{ agent, profile, target, model, effort, yolo, project, prompt, format, schema }`.
  Set `format: "json"` (or provide `schema`) to get a parsed JSON value back,
  or `"text"` (default) for a string.
- `await mako.decide(opts)` — calls the configured decision model (TypeSafe AI,
  OpenRouter, OpenAI, or Google AI Studio) with `{ state, type, options, criteria, levels, questions, provider, model }`.
  It answers `{ provider, model, answers, choice, yes, score, level, label,
  probability, confidence, probabilities }`, the last fields for a single
  question; `type` is `choice`, `noul` (yes or no) or `score`, or left out
  for one by what is given. Shorthand helpers:
  `await mako.decide.choice(state, optionsOrCriteria, extra?)` gives the
  option chosen, `await mako.decide.yes(state, instructions?, extra?)`
  `true` or `false`, and `await mako.decide.score(state, levelsOrCriteria, extra?)`
  the whole answer.

`{#raw}` … `{/raw}` keeps the text it holds as it is written: its `{{…}}`s,
tags and ` ```js ` fences are text, for a prompt that shows an agent
another template. A raw block in it pairs with its own end, so one can
show one too.

A prompt compiles to JavaScript, run on QuickJS in a sandbox of its own
([qngg](https://github.com/ironpark/qngg): no files, no network, nothing
printed) for at most five seconds and in 64 MiB, the time it waits on
`mako` aside, and five minutes in all; a prompt of text and names alone
is filled without it. JavaScript that does not parse is
refused when the template is saved; one that throws, or runs too long,
stops the call, saying where.

Call a template in Chat with its arguments in order, or by name, quoting
what has spaces: `//review "src/my file.go" tone=blunt`. The line over the
composer shows the arguments the template takes and what is wrong with
those given, and a wrong call is not sent. A template not for the session's
agent is not listed, and a `//` draft naming no template is sent as typed.
<!-- /prompttmpl:reference -->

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
  Access names another or none; its private half must be in the SSH agent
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
