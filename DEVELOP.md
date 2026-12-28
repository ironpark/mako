# Developing mako

This is the guide for working on mako itself: how the code is laid out, how
the pieces work, and how to build, test and debug them. What mako is and how
to use it is in the [README](README.md); the wire protocol between its parts
is in [docs/protocol.md](docs/protocol.md).

## Contents

- [Building](#building)
- [Layout](#layout)
- [Architecture](#architecture)
- [How the parts work](#how-the-parts-work)
- [The desktop app](#the-desktop-app)
- [Changing the protocol](#changing-the-protocol)
- [Testing](#testing)
- [IVNP roadmap](#ivnp-roadmap)
- [Debugging](#debugging)

## Building

mako is Go without cgo: it builds with `CGO_ENABLED=0` and cross-compiles
for every platform from any other. You need:

- Go (the version in `go.mod`)
- [buf](https://buf.build) and `protoc-gen-go`, only to change the protocol's
  schema

The Makefiles, CI and release builds use `GOEXPERIMENT=simd` for desktop,
CLI and Android binaries. For direct Go commands outside the Nix shell,
use `GOEXPERIMENT=simd go build ./cmd/...` to match these builds.

With [Nix](https://nixos.org), `nix develop` gives a shell with all of these
(including `ggui`), and `nix build` the four binaries in `result/bin`.

With Go and Nix installed, run `git config --local core.hooksPath .githooks`
once per clone to enable the pre-commit hook. Alongside Go formatting, it
checks the staged root module's `vendorHash` when you change its Go sources,
`go.mod`, `go.sum` or `flake.nix`. If the hash differs, copy the printed value
into `flake.nix`, stage the change and retry the commit.

The pre-push hook runs the Android app's unit tests and lint, as the release
workflow does, when the commits you push change `app/android`, so a lint error
stops the push rather than a release. It needs the JDK and Android SDK that
building the app does.

The native code mako uses is called through
[purego](https://github.com/ebitengine/purego): the terminal,
[gostty](https://github.com/ironpark/gostty), and wasmtime, through
[wasmtime-pure-go](https://github.com/ironpark/wasmtime-pure-go), each embed
their shared library for macOS, Linux and Windows on x86-64 and arm64 and
unpack it into the user cache on first use. For macOS app bundles, `make app`
and the release build instead place both libraries in `Contents/Frameworks`
and sign them with the app. The GUI and daemon load those copies directly
so the hardened runtime can verify their signatures. Only `mako-gui` and
`makod` receive the executable memory entitlement for Wasmtime. macOS's
Dock badge goes through the Objective-C runtime.

| Target | |
|---|---|
| `make build` | `bin/mako`, `bin/makod`, `bin/mako-core` and `bin/mako-gui`, stamped with `git describe` as their version |
| `make app` | `bin/mako.app`, the desktop app bundled for macOS by `ggui build` from `ggui.toml` and signed ad hoc |
| `make dev` | Runs the desktop app with `ggui dev`, rebuilding and restarting it whenever its code changes |
| `make test` | `go test ./...` |
| `make test-fast` | every test, each package's in several processes at once; `ARGS="-race ./internal/app/daemon"` for flags and packages |
| `make vet` | Runs `make gui-vet`, vets Go packages including e2e, and compiles the e2e tests |
| `make gui-vet` | Runs `ggui vet --tests ./...` |
| `make fmt` | `gofmt` over the tree |
| `make proto` | Lints the schema in `proto/` and generates `internal/wire/protocol` and Android Java bindings |
| `make ratex` | Builds `internal/app/gui/texmath/ratex.wasm`, the typesetter of mathematics, from its Rust crate (cargo with the `wasm32-unknown-unknown` target and lld, as the flake's shell has) |
| `make clean` | Removes `bin/` |

`make app`, `make dev`, and `make gui-vet` run the [ggui command](https://github.com/ironpark/ggui/blob/main/docs/cli.md)
with `go run`, at the version `release/toolchain.env` pins for releases, so
nothing needs installing. To use an installed ggui instead, pass
`make app GGUI=ggui`. The bundle's identifier, name and version
are in `ggui.toml`; `make app` sets the version from the latest tag.

The UI comes from [ggui](https://github.com/ironpark/ggui) and
[ggfx](https://github.com/ironpark/ggfx), and the terminal from
[gostty](https://github.com/ironpark/gostty). To work on one of them alongside
mako, point `go.mod` at a local checkout with a `replace` directive, and
take it out before you commit.

## Layout

```text
.
├── cmd/
│   ├── makod/                the daemon
│   ├── mako-core/            lightweight per-session core host (PTY/exec/stdio) and CLI helper binary
│   ├── mako/                 the CLI front-end
│   └── mako-gui/             the desktop front-end
├── proto/mako/
│   ├── v2/                   the protocol's protobuf schema
│   └── plugin/v2/            plugin Host API schema (generates dispatcher, bindings and WIT)
├── examples/plugins/         plugins to try and to copy (ci-status, kanban, okf, ui-workbench, wasm-inspector)
├── app/
│   ├── mobile/               Go mobile node built with gomobile
│   └── android/              Android app (Kotlin wrapper around app/mobile)
├── e2e/
│   ├── core/                 end-to-end CLI, daemon and mako-core test suites
│   └── gui/                  in-process ggui + daemon + plugin opaque-box suites (-tags e2e)
├── pkg/
│   ├── crdt/                 HLC, LWW registers and sets, fractional ranks
│   ├── fsutil/               atomic file writes (temp + fsync + rename)
│   └── rope/                 SumTree-backed rope text buffer
└── internal/
    ├── agent/                driver and capability interfaces, launch/env/content helpers
    │   ├── acp/              generic Agent Client Protocol (ACP) stdio driver
    │   ├── activity/         OSC 9;4 progress reports
    │   ├── agentspec/        agent names and profiles to commands and environments
    │   │   └── spec/         stdlib-only agent config schema, built-in table and arg helpers
    │   ├── agy/              Antigravity CLI (agy) driver
    │   ├── claude/           Claude Code driver
    │   ├── codex/            Codex driver
    │   ├── core/             mako-core host/client runtime, ring buffer, escape tracker, binary staging
    │   ├── decision/         LLM decision provider client and request store
    │   ├── detect/           rule-based terminal screen state and choice parser
    │   ├── helper/           lightweight mako-core helper subcommands (hooks, MCP, clipboard, CLI)
    │   ├── kitty/            Kitty graphics and keyboard protocol helpers
    │   ├── lifecycle/        session lifecycle hooks (hooks.json and .mako/hooks.toml)
    │   ├── metaprompt/       //name Meta Prompts v2 QuickJS runtime, host runner and DryRunHost
    │   │   ├── migrate/      pure-Go deterministic v1 template migrator and api=1 plugin scanner
    │   │   └── spec/         pure-Go meta prompt parser, static validator, completion, plain filler and built-ins
    │   ├── opencode/         OpenCode (and OmO) driver
    │   ├── osc7501/          OSC 7501 Program Status Protocol streaming scanner and tracker
    │   ├── pi/               pi (and omp) driver
    │   ├── policy/           tool-call auto-allow/deny rules and shell command matching
    │   ├── procscope/        process-tree scoping for session cleanup (minimal TCB)
    │   ├── registry/         built-in launcher registry and transcript log lookup
    │   ├── resume/           OSC 7577 resume hint parser and declarative restore trust policy
    │   ├── routines/         scheduled and event-driven agent routines
    │   ├── session/          PTY process and gostty terminal (direct and mako-core backends)
    │   ├── skills/           embedded built-in skills synced to agent directories
    │   ├── sshdirect/        direct-SSH remote sessions, files, search and git operations
    │   ├── textgen/          stdlib-only HTTP text-generation client for local housekeeping tasks
    │   ├── transcript/       agent conversation log readers and handoff slicing
    │   └── usage/            account quota and rate-limit snapshots across agents
    ├── app/
    │   ├── ahp/              Agent Host Protocol bridge over internal/mesh/client
    │   │   └── listenaddr/   stdlib-only AHP listen address validation for sandbox policy
    │   ├── daemon/           sessions, peer table, mesh state, request routing, hooks
    │   │   └── migrate/      agent-home isolation inspection and transactional migration
    │   ├── gui/              desktop window: sidebar, panes and tabs, terminal, chat, editor
    │   │   ├── blockview/    UI block tree and graph widget renderers for plugins and agents
    │   │   ├── botavatar/    procedural bot avatar rendering
    │   │   ├── boxdraw/      terminal box drawing and block elements, as shapes
    │   │   ├── codeedit/     monospaced, rope-backed code editor widget
    │   │   ├── hangul/       Korean Hangul initial-consonant (choseong) search matching
    │   │   ├── i18n/         window languages and their catalogs
    │   │   ├── iconset/      bundled icons
    │   │   ├── mdview/       Markdown page laid out as widgets; the window is its Host
    │   │   ├── skin/         palettes, theme tokens and what a theme sets
    │   │   ├── svgdraw/      Markdown SVGs, drawn with their text set apart
    │   │   ├── termview/     ghostty-backed terminal widget, stream, compression and link scanner
    │   │   └── texmath/      TeX mathematics, laid out by RaTeX as wasm and drawn in KaTeX's fonts
    │   └── mobiled/          lightweight IVNP relay daemon for app/mobile (no PTY, Wasm, SQLite or go-git)
    ├── dev/
    │   ├── forge/            GitHub, Forgejo and Gitea PR/issue/actions integration
    │   ├── gitops/           git status, diffs, history and operations
    │   │   └── gitref/       pure-Go git URL, config, HEAD/worktree, checkpoint and diff helpers (no go-git)
    │   ├── mcp/              MCP server config types and pure-Go helpers
    │   │   └── resolver/     MCP server launch resolution via Zed extension Wasm modules
    │   ├── syntax/           tree-sitter compiled to wasm, under wasmtime
    │   ├── zed/              Zed extensions: store, manifests and languages
    │   └── zedhost/          Zed extensions' wasm components, under wasmtime's C API
    ├── mesh/
    │   ├── client/           front-end connection to its daemon, and attach
    │   ├── daemonctl/        local makod process inspection, start/stop/restart and logs
    │   ├── daemonlock/       exclusive MAKO_HOME lock file (makod.lock) and PID lookup
    │   ├── device/           devices a node lends: adb's proxy (docs/devices.md)
    │   ├── discovery/        Bonjour (mDNS) and Tailscale peer search
    │   ├── meshroute/        pure shortest-hop mesh routing and remote session filtering
    │   ├── p2p/              IVNP host: .b32.i2p identity, keys, one-way trust, LAN probe, roaming
    │   └── sshremote/        SSH host config, probe, makod install and daemon tunneling
    ├── plugin/               plugins: sandboxed runtime and limits, the Host API
    │   ├── apigen/           Host API generator (protoc-gen-makoplugin)
    │   ├── builtin/          embedded first-party plugins (mako-git)
    │   ├── hostapi/          generated Host API: messages, dispatcher, mako.js, mako.d.ts, mako.wit
    │   ├── manifest/         plugin.toml schema, validation, permissions and semver helpers
    │   ├── pack/             .makoplugin packaging, Ed25519 signing and verification
    │   ├── registry/         remote plugin registry client and verification
    │   └── store/            local plugin install, update and blocklist management
    ├── sys/
    │   ├── homefs/           agent home directory file I/O with os.Root sandbox confinement
    │   ├── keychain/         system keychain without cgo (macOS Security, Secret Service, Credential Manager)
    │   ├── makoenv/          stdlib-only MAKO_HOME, config, run and core socket path resolution
    │   ├── pathscope/        lexical path containment and project-scope checks
    │   ├── providervault/    AI provider API key storage (keychain with 0600 file fallback)
    │   ├── repotrust/        SHA-256 trust store for repository-defined command files
    │   ├── safeexec/         fork(2) preflight checks, StartGate and binary discovery
    │   ├── sandbox/          macOS Seatbelt (sandbox-exec) process-tree isolation
    │   ├── secretref/        1Password (op://) and keychain (keychain://) resolution and grants
    │   ├── secretseal/       P-256 ECDH + AES-GCM sealing for front-end secret replies
    │   ├── shellenv/         login shell environment, for an app the desktop started
    │   ├── testhooks/        loopback registry hooks enabled under the makotest tag
    │   └── textutil/         pure string clipping and LLM JSON extraction helpers
    └── wire/
        ├── agentcli/         lightweight DTOs and constants for agent CLI helpers (minimal TCB)
        ├── config/           node identity and configuration
        ├── corewire/         binary control framing, metadata and OS-authenticated transport for mako-core
        ├── crdtwire/         protocol.HLC <-> crdt.HLC conversion helpers
        ├── layoutdoc/        window layout document parsing and patching
        ├── protocol/         generated messages, their framing and constants
        ├── syncstate/        CRDT sync for agent, MCP, skill, meta prompt and plugin configs
        ├── transport/        frames on a stream; the daemon's Unix socket
        ├── uiblock/          UI block trees from plugins or agents: reading, events, streams
        │   └── agentstore/   in-memory store for blocks agents show via show_ui
        └── workspace/        CRDT workspace state (spaces, projects, layouts) and GUI view mapping
```

## Architecture

```
 mako, mako-gui ──socket──▶ makod (this machine) ──IVNP──▶ makod (another)
                                  │                              │
                             PTY sessions                   PTY sessions
```

**The daemon owns the sessions.** `makod` runs on every machine and owns
the agent processes, so sessions outlive any window. The front-ends are
clients: closing one leaves its agents running. Every front-end of a
daemon sees the same sessions, and each session's host keeps what they
share of it. See
[Several front-ends](docs/protocol.md#several-front-ends).

**One connection reaches the whole mesh.** A front-end talks to its own
daemon alone. A request that names another node is forwarded by that
daemon, and an attach to a remote session is spliced stream to stream, so a
front-end never dials a remote machine.

**Daemons link over IVNP, and trust one way.** Each daemon embeds a
[gosuda.org/ivnp](https://gosuda.org/ivnp) router (`internal/mesh/p2p`) with its
own Ed25519 destination identity kept in `ivnp.key` (addressed as
`<52>.b32.i2p`). On desktops, the router runs a 0-hop direct `"lan"` network
(`netId=109`) on port `4243`, the `"ivnp_net"` overlay (`netId=105`), and an
optional `"i2p"` fallback (`netId=2`) sharing an ephemeral overlay port
(`WithPortGroup("overlay")`). Mobile daemons run outbound-only
(`ParticipationClient`, `WithOutboundOnly()`, zero listening sockets). Two
hosts exchange introductions over a persistent framed control stream (IVNP
destination port `4244`), and each decides from its `authorized_keys`
whether it lets the other in: by the other's own Ed25519 destination key, or
by the SSH key that signed a certificate for it. A daemon serves `/mako/3`
requests (destination port `4243`) and pushes `NodeState` only to peers it
lets in. When both LAN and IVNP overlay are active (and `p2p.relayed_only`
is false), an IVNP `MigrationDomain` (`"device-mesh"`) roams live streams
across `"lan"` and `"ivnp_net"` automatically.

**Front-ends reach their daemon on its socket.** The daemon listens on a
Unix socket in its configuration folder that only its user can open, one
connection to a request. The socket stands for a token: there is none.

**Discovery feeds one peer table.** Bonjour finds daemons on the same
link, Tailscale's peer list finds those on the tailnet, and `peers` in the
config names `.b32.i2p` or `host:port` addresses for the rest. A local
address is probed asynchronously on its LAN port with TLS 1.3 (ALPN
`mako-probe/1`) to learn its `.b32.i2p` peer ID and signed `RouterInfo`;
probed addresses are validated against SSRF and NetDB poisoning rules before
import into `"lan"`. A node found any of these ways is linked over IVNP, and
a daemon tells the peers it lets in of the nodes it knows.

**Terminal state lives on both ends.** Every session feeds its PTY output
into a [gostty](https://github.com/ironpark/gostty) terminal as well as to
the clients attached, so a late attach is handed the current screen first.
The window runs a gostty terminal of its own per tab, fed from that stream,
and draws and encodes keys locally.

## How the parts work

### Agent state and hooks

A session's dot in the sidebar comes from the agent's own hooks. Claude
gets them through `--settings`, alongside the user's own. Codex gets them as
`-c hooks.…` overrides with their trust (`-c hooks.state=…`, the hash Codex
itself records on trusting a hook), so they run without the user trusting
them in `/hooks`. This works on Codex versions whose `codex features list`
has hooks. Each hook runs the daemon's own program, which reports to the
daemon on a private Unix socket; see
[the local hook socket](docs/protocol.md#the-local-hook-socket).

A session's status is made in one place, `recomputeLocked` in
`internal/agent/session/status.go`. What tells of the agent only records its
evidence: its hooks, ordered by when each ran; its log, by when each
record was written; approvals; subagents; its screen; its terminal's
progress. These share one clock, the wall clock of the session's node,
which runs them all. The reducer then works out the status by a fixed
order: an ended session has none; an approval held is waiting; a dialog
on screen newer than the reports is waiting; work shown outright on screen
for a second since the reports said a turn ended is working, as a turn
whose prompt no hook told of; a turn done while subagents work is working;
otherwise what was reported. Reading a status changes nothing: a
per-session timer recomputes for what time alone changes, and announces it
as any change.

Each change to the status or approval is numbered, `SessionInfo.state_seq`,
and one that asks for the user, a turn done or a request, is its
`attention_seq`. The daemon keeps what the user saw, `seen_seq`, which a
window showing the session says with `see_session`. Every window and the
phone then show the same sessions unread, and none misses a turn that ended
between two of its polls. A window falls back to comparing polls only for a
daemon older than revision 36.

The hooks keep the roles only they can fill: the conversation's identity,
approvals and questions (`PermissionRequest`), subagents' lifecycles, and
the turn's start and end at low latency. A tool's end (`PostToolUse`)
renews work, or resumes it from a request answered in the terminal, but
never starts a turn: a tool an interruption left running ends after the
turn did. The end of a turn no hook reports is seen elsewhere: an explicit
OSC 9;4 progress removal; the prompt shown on screen for 1.5s, the turn
ending when it first showed; Codex's logged turn boundaries, which also
report starts, completion and cancellation; or, without further evidence,
work that prints nothing for a minute, which falls back to idle and stays
idle until a new work event. OSC progress reports expire after 15 seconds
without a refresh, as Ghostty's do.

The screen rules (`internal/agent/detect`, a driver's `ScreenRules`) follow
herdr's agent detection. Claude's, Codex's and agy's are written; agy,
whose hooks say nothing of its approvals or questions (its status line
says only that a tool confirmation waits), depends on them most. A driver's rules are checked against its agent's
real screens, kept in its `testdata`.

The daemon follows subagents independently of chat readers, scanning task
calls across the whole conversation rather than only the latest chat page.
Claude's SubagentStart and SubagentStop hooks also report each child's
lifecycle. A completed parent remains working while children run; only
the final child's completion releases the session's done status and its
notification. A request for the user takes precedence over children working.

### Approvals

An agent's `PermissionRequest` hook holds its request in the daemon while a
front-end that answers approvals is watching, here or on a peer this daemon
lets in (a peer's state says whether it has one). The window shows the
request as a card in Chat and a bar over the terminal. With no watcher, or once the
windows stop, the hook gives the question back to the agent's own prompt.
An abandoned hook withdraws its request and returns to idle. A newer turn
or approval supersedes the old request, whose eventual cleanup cannot
replace the newer state.

A secret an agent asks for (`request_secret`, `mako-secret`;
`internal/app/daemon/agent_secrets.go`) is an approval of kind `secret` the
daemon holds itself, as a meta prompt approval is. It is shown only while a front-end
that says it takes secrets (`secrets` on its watch, listing or
subscription, revision 62) watches, waits for an approval the session
already holds, and carries a P-256 key made for the request: the window
answers with the secret sealed to it (`internal/sys/secretseal`), and an answer
that does not open is refused without closing the card. The daemon keeps
the secret in memory for the session (`sessionSecrets`), wiped when it
expires, is used once, or the session closes, restarts or hands off, and
`mako-secret exec`, run by the agent in its session, reads it on
`agent-cli.sock` and starts the command itself, masking the secret in the
command's output (`internal/agent/helper/cli_secret.go`). `--askpass`
gives the command an askpass that sends its prompt to the run's socket,
which decides what it asks for where the secret is: a user name is
answered with `--askpass-user` or refused, never with the secret, and a
yes/no question refused (`askpassPromptKind`). It also empties git's `credential.helper`
through `GIT_CONFIG_COUNT` (`withoutGitCredentialHelpers`), so that git
does not hand the secret it got in to osxkeychain or `store` to keep. Go's protobuf ignores `debug_redact`, so
`AnswerApproval.secret` prints as any field: the daemon logs no request
(`TestAnswerApprovalSecretNotLogged`). The desktop's card
(`internal/app/gui/secretapproval.go`) shows what the daemon says of who asks
apart from the agent's own words, takes the secret in a hidden field, and
stays until the daemon took it; the terminal bar, the inbox and the
keyboard only send the user to it or decline.

### Chat and conversations

Chat reads Claude's and Codex's native JSONL logs on the session's node
(`internal/agent/transcript`). The daemon binds each session to its native
conversation and persists that with the launch:

- Claude is given a fixed session ID.
- Its `SessionStart` hook, and Codex's, report each new, resumed, cleared or
  forked conversation. Reports carry when the hook ran, so a late one never
  replaces a newer one.
- Until the first report, the agent's own writable log identifies the
  conversation: through `lsof` on macOS and `/proc` on Linux, launcher
  children included. Modern Codex is launched with `--no-daemon`, so the
  log's writer is the session and not a shared app server.

`CLAUDE_CONFIG_DIR`, `CODEX_HOME` and `HOME` overrides in the session's
environment are respected. The reader takes the last 2 MiB of a log (up to
200 messages, long content capped), and the subagents a conversation started
from the logs they keep of their own.

### Saved sessions

Each daemon saves its sessions' names, agents, profiles, launch arguments
and folders in `sessions.json` beside `config.json`. On restart it restores
the list without starting anything. A session starts again when its tab
becomes visible, or when a CLI client attaches. Claude and Codex resume
their saved conversation (`--resume ID`, `resume ID`), with the current
profile and MCP settings; the first prompt is not sent again. A saved
conversation whose log is missing fails visibly rather than starting another.
Older saved sessions without a native ID are migrated when exactly one
unclaimed log was made during that launch; an ambiguous match is reported,
not guessed.

### Languages and extensions

The editor's languages come from [Zed](https://zed.dev)'s extensions,
installed under `extensions/` beside `config.json`. mako reads an extension
as Zed does: its languages' `config.toml` for file names, comments and tab
size, and the tree-sitter grammar it carries, compiled to wasm. That grammar
is run by the tree-sitter runtime, itself compiled to wasm, under
[wasmtime](https://wasmtime.dev) (`internal/dev/syntax`), and coloured by the
language's `highlights.scm`. The languages Zed builds in, Go, Rust, Python,
JavaScript, TypeScript and the like, come with mako, built from their
grammars' own repositories (`internal/dev/syntax/builtin`). Extensions'
language servers are not run yet.

### MCP servers

The built-in `mako` server (`internal/app/daemon/agent_mcp.go`) uses the official
MCP Go SDK. A stdio subprocess bridges to `agents.sock`, authenticating with
a per-session credential before MCP initialization. Tool handlers bind the
caller to its live session and canonical project; credentials never enter
the saved launch. Supported drivers receive it alongside resolved servers,
unless configuration or the profile disables it.

Profiles carry an optional `description` in `agentspec.Profile`, edited as
multiline text in Settings ▸ Agents. `list_agents` exposes profile names,
descriptions and spawnability, without launch arguments or environment.
The MCP instructions ask callers to select a profile by its description
and supply the owning agent/profile pair to `spawn_agent`. Descriptions
are metadata; they do not become startup instructions. Discovery rereads
saved profile changes through the daemon's existing config follower.

`spawn_agent` starts a normal session with a saved parent ID. A watcher
feeds that child's turn state into the parent's aggregate activity. The
mailbox store (`agent_messages.go`) atomically persists messages, retains
them until acknowledgement, and wakes cancellable inbox waits. See
[Project agents over MCP](docs/agent-mcp.md) for the public tool contract.
The desktop's Agents panel polls `read_project_agents` while visible, routed
to the selected project's node. Its read-only snapshot includes recent
message history retained independently of inbox acknowledgement. Set
`MAKO_PREVIEW_AGENTS=1` with `-render-dir` to render this panel in isolation
at normal and minimum widths, without starting a daemon or agent.
`MAKO_PREVIEW_RAIL=1` does the same for Chat's turn rail, over a long
conversation, with a tick hovered.

A preview draws in Go Regular at one device pixel a logical one, which
hides what only another font or a fractional display scale shows: a label
that wraps, or text that runs over its neighbour. These apply to every
`-render-dir` preview:

| | |
|---|---|
| `MAKO_PREVIEW_UI_FONT` | Font files, separated like `PATH`, to draw the interface in: the regular face, then its bold one. `fc-match -f '%{file}' sans-serif` names the one a Linux desktop gives the app |
| `MAKO_PREVIEW_SCALE` | Device pixels a logical pixel, as `1.5`. A Wayland output at 160% reaches the app as `1.600000023841858` |
| `MAKO_PREVIEW_AUDIT` | A file to list, as JSON lines, the text of each image that overlaps other text, is clipped where nothing scrolls, or broke a short label across lines |
| `MAKO_PREVIEW_DUMP` | A widget's label: prints where it and its ancestors were placed in each frame |
| `MAKO_PREVIEW_WIDTH` | With `MAKO_PREVIEW_SIDEBAR`, the sidebar's width |
| `MAKO_PREVIEW_WIDTHS` | With `MAKO_PREVIEW_SETTINGS`, the window widths to render the pages at, separated by commas |
| `MAKO_PREVIEW_LIVE` | With `MAKO_PREVIEW_SETTINGS`, has the pages talk to the daemon, for the ones that list what it runs |

An extension's MCP server (a Zed context server) is started by the
extension's own wasm, the component Zed would run. `internal/dev/zedhost` runs
it and implements the parts of Zed's extension API a context server uses:
settings, downloading and unpacking releases, Node.js and npm, GitHub
releases, the platform, processes the manifest allows, and HTTP. The
extension installs its server under `extension-work/`. The daemon asks
again after six hours, or when the extension or its settings change, and
asks once at start so a session need not wait for an install. A server
missing what it needs is left out, with the reason in the daemon's log.

Claude gets the servers in an `--mcp-config` file under `run/`, removed when
the session ends; Codex gets them as `-c mcp_servers.…` overrides.

An env value of an agent, a profile, the shell or a server's `command.env`
may be an external secret reference, `op://…` or `keychain://<service>/<account>`
(`internal/sys/secretref`), matched as a whole value. A server with one reaches
the agent as the launcher `<hook binary> agent-mcp-exec <agent-cli.sock> <id>`
(`internal/app/daemon/secret_refs.go`): the launcher authenticates with the
session's token file, the daemon reads the references then, and the launcher
execs the server, so no command line or configuration file holds a secret.
An agent's own references are read where its process starts (a session, a
one-shot), never in `agentspec.ResolveWith`. `<configDir>/secret-grants.json`
binds each consumer to a digest of its command, flags and references; a
command a peer's agent sync changed reads none until the user approves it,
in `mako secrets approve` or on the desktop's Settings › Agents
(`internal/app/gui/secretgrants.go`), or edits the command locally: saving it
unchanged grants nothing. Both list `config.HeldSecretConsumers`, each
with its command, flags and variable names but never its references
(each word quoted as needed and every line break or control escaped,
`CommandLine` and `protocol.PrintableLine`, so the line read is the argv
approved), and approve with `Grants.ApproveHeld`, which grants only the digest shown and
refuses with `ErrChanged` one a later sync changed while the user read it.
The window reads and writes the grants file in its own configuration
directory, never through the daemon, and no protocol message approves: a
peer or a remote front end cannot reach an approval, and Android has none,
the grants being each node's own. Each
change of the file holds `secret-grants.json.lock`, so the daemon, the
window and the CLI lose none of each other's. A launch whose request sets
a variable that has the program load other code (`NODE_OPTIONS`,
`LD_*`, `DYLD_*`, `PYTHONPATH`, `PATH`…), or that another node asked for
with arguments of its own, reads none either; what is typed into a
session is its user's, and a node that may open a shell here may type
into it. The launcher's request is the session token's, which the agent
holds as well: an agent's own processes can have its MCP servers'
secrets read, and the daemon reads them for a session's server five
times a minute at most, logging each. A reference in a server's
`settings` leaves the server out.

### Plugins

A node's daemon runs the plugins in `plugins/` beside `config.json`, each
in a QuickJS runtime of its own (qngg, on wasmtime), started when one of
its blocks shows or a command of its runs, stopped once idle, or for
going over a limit. A plugin reaches mako only through the Host API, whose
schema in `proto/mako/plugin/v2` generates the dispatcher that checks the
permission of every call, the JavaScript bindings and their types, and the
WIT a wasm runtime will take; a test fails when the generated files and
the schema differ. The user allows what a plugin asks for in a bar the
window draws, in Settings ▸ Add-ons, or with `mako plugins grant`. A
block's tree goes to the window whole, then as keyed patches, and the
window draws it with its own components inside a frame naming the plugin.
A plugin's secrets, its secret settings and what it keeps through the
`secrets` group, go in the system's keychain (`internal/sys/keychain`: the
Security framework through purego on macOS, the Secret Service over
D-Bus on Linux, the Credential Manager on Windows), or, on a node with
none, in a file of the plugin's only the user may read; a test binary
never reaches the user's keychain (`keychain.System` answers none under
`go test`), and `MAKO_KEYCHAIN=file` keeps a harness off it too.
How to write one is [docs/plugins.md](docs/plugins.md); the messages are in
[protocol.md](docs/protocol.md#plugin-blocks). `MAKO_PREVIEW_PLUGINS` with
`-render-dir` renders a plugin's way through the window, as a driver
answers it (`internal/app/gui/preview_plugins.go`). `MAKO_PREVIEW_DRIVE` names a folder a
driver writes commands into, a file `cmd` at a time (a theme, a page of
Settings, a text to wait for, a shot), for a harness that brings the
daemon to what is to be rendered (`internal/app/gui/preview_drive.go`).

An agent shows a block of the same vocabulary with the `show_ui` tool
(`internal/app/daemon/agent_ui.go`, `internal/wire/uiblock/agentstore`): its session's own,
kept in the daemon's memory with where it goes, which the window lays over
the document it draws, the right panel's last tab by default, and never
writes into it. A block's events go to the agent as messages from
`window`. `MAKO_PREVIEW_AGENTUI` with `-render-dir` renders an agent's
form through the window, filled in and sent as the user would
(`internal/app/gui/preview_agentui.go`).

Meta Prompts v2 (`internal/agent/metaprompt`, with pure-Go parsing and built-ins
in `internal/agent/metaprompt/spec`) are owned and executed by `makod`
(`internal/app/daemon/metaprompts.go`) across three scopes in priority order:
project (`<repo>/.mako/meta-prompts/*.md`), user (`~/.mako/meta-prompts/*.md`,
synced via `AgentSyncState.meta_prompts`), and embedded built-ins (`//meta`,
`//plugin`). Project meta prompts that use scripts, expressions,
control flow, or `{@use}` composition are gated by `internal/sys/repotrust`.
The built-in `//meta` has the agent call `list_meta_prompts` and
`save_meta_prompt` (`internal/app/daemon/agent_metaprompts.go`), which validates
the file and holds an approval of kind `meta_prompt` on the session; once
approved in any watching window (`internal/app/gui/metapromptapproval.go`),
the daemon itself atomically writes the file (and auto-trusts project-scoped
writes). `MAKO_PREVIEW_METAPROMPT` with `-render-dir` renders that flow through
the window (`internal/app/gui/preview_metaprompt.go`).

## The desktop app

`mako-gui` is built with ggui (`internal/app/gui`) and laid out after
[Paseo](https://github.com/getpaseo/paseo). It talks to its daemon through
`internal/mesh/client` like the CLI does, and watches it (`watch`) for changes to
the nodes and sessions, with a slow poll as a check.

The desktop app is a client of a standalone `makod` process
(`internal/app/gui/daemonlink.go`), as Settings ▸ Daemon chooses: **Auto**
connects to a `makod` already running and otherwise, on the default local
socket only, spawns a detached `makod` on demand (so sessions survive when
the desktop app quits); with a custom socket it only connects. **External**
only talks to a `makod` started separately. Legacy `gui.json` files with `"embedded"`
normalize to `"auto"`; actual in-process daemon embedding lives in the mobile
bridge (`app/mobile/mobile.go`).

It notifies the desktop through ggui's notifications (`Host.Notify`), and
a click on a notification opens the session it is about, a check's run, or
Settings ▸ Your devices for a request to be let in; a later notification about
the same thing takes the place of the last. On macOS that takes the bundle
(`make app`): UserNotifications posts only for an app with a bundle
identifier, and a bare `mako-gui` falls back to `osascript`, whose
notifications open nothing. Linux and the BSDs use the freedesktop
notification service over D-Bus, and Windows toasts.

Opened from the Finder or a desktop's menu, without `TERM`, the app (and
`makod`, under launchd or systemd) takes the login shell's environment
before anything else (`internal/sys/shellenv`): on Unix it runs
`$SHELL -l -i` once, with `MAKO_SHELL_ENV=1` set for a profile that wants
to tell, so it finds the agents on the user's `PATH`. On Windows it takes
the `PATH` up again from the registry instead, for what an installer added
since the user signed in.

The window does not poll the files it shows. It has each node follow,
with `watch_files`, the folders it lists, in the Files tab and the file
browsers, the files open in its editor and preview, and the work tree the
Git tab shows (`internal/app/gui/filewatch.go`); the node watches them with
[fswatch](https://github.com/ironpark/fswatch) (`internal/app/daemon/watchfiles.go`), and the window
reads again what it is told changed. The folders and files are stamped
and stated by fswatch's `Watcher`, a few of them at a time. A work tree is
not: it may hold millions of files, as a home folder kept in git does,
and a `Watcher` keeps every path and stats each every 2 seconds, which
once held a gigabyte and kept the collector busy. A work tree is followed
by fswatch's `Tree`, which keeps no path and is woken by the system's
notifications alone, whole from the top on macOS and Windows, a folder at
a time on Linux up to a bound; `git status` says what changed. A folder
outside a work tree is not followed, having no status, and a tree the
node cannot follow, past Linux's bound or without notifications, it names
in `FilesChanged.unwatched`, which the window polls. A work tree is also
followed by its git directory's `index` and `HEAD`, as a file staged
changes nothing in the tree; the window's own `git status` runs with
`--no-optional-locks`, which never rewrites the index, so following it
cannot feed itself. A node older than revision 37 is polled as before.

Its settings are kept in `gui.json` beside `config.json`. The window is
drawn from a window layout document (`internal/wire/layoutdoc`), the
workspace's, shared by the user's nodes, or its default built in code,
whose leaves are blocks of a registry (`internal/app/gui/blocks.go`); agents
change one through the MCP tools, as the user allows
(`internal/app/daemon/layoutchange.go`). The format is in
[Layout documents](docs/protocol.md#layout-documents). The user's
themes are in `themes/` beside them, a JSON file each (`internal/app/gui/themefiles.go`):
a base, light or dark, and the colours that differ, by name. Settings ▸
Appearance makes one by duplicating the theme in use, and edits its
colours in place. A background image goes under the whole window, under
each session, or both (`internal/app/gui/backdrop.go`): the image, the theme's
colour over it at what of it the image leaves, and the workspace's and the
sidebar's fills cleared above, so the image shows through them once. Sessions run with
`TERM_PROGRAM=ghostty`, since the terminal under them is Ghostty's core.

## Changing the protocol

The schema in `proto/mako/v2` is the only definition of the messages; the
generated Go in `internal/wire/protocol` is committed.

1. Edit the `.proto` files. Add fields and message types only; never reuse
   or renumber a field. The plugin Host API's schema, `proto/mako/plugin/v2`,
   goes through its own generator too, which refuses what WIT cannot say
   (`internal/plugin/apigen`).
2. Run `make proto`, then `buf breaking --against '.git#branch=main'`.
3. For a new request, add its constant to `protocol.Type` and its case to the
   daemon's dispatch, and describe it in `docs/protocol.md`.
4. When a daemon starts reporting something a front-end shows, bump
   `protocol.Revision`, so a window can tell an older daemon is out of date.

See [Compatibility](docs/protocol.md#compatibility) for the rules.

## Testing

`make test` runs everything. Most tests start real daemons on loopback,
with their own configuration directories, and talk to them as a front-end
would. Two need Zed extensions downloaded first, and are skipped otherwise:

| Variable | |
|---|---|
| `MAKO_ZED_EXTENSIONS` | A folder of installed Zed extensions with context servers, for `internal/dev/mcp/resolver` and `internal/dev/zedhost` |

Tests set `MAKO_HOME` to a temporary folder, so they never touch your own
configuration.

An end-to-end harness that points a daemon at its own servers on loopback,
plugin registries and packages (`MAKO_PLUGIN_REGISTRY_TEST=1`) or a
plugin's HTTP (`MAKO_PLUGIN_NET_TEST=host=http://127.0.0.1:port`), builds
the daemon with the `makotest` tag: `go build -tags makotest ./cmd/...`.
Those variables relax what keeps a node's requests on the internet, so a
build without the tag, a release among them, ignores them
(`internal/sys/testhooks`, whose test checks it); unit tests set the same hooks
in the packages' own variables, as `internal/app/daemon`'s `testRegistries`.

## IVNP roadmap

Mako embeds `gosuda.org/ivnp v0.15.0` (`internal/mesh/p2p`). Alongside the core
`lan` + `ivnp_net` + optional `i2p` stack and self-hosted dedicated meshes
(`p2p.mesh`, `internal/mesh/p2p/mesh.go`: `ivnp.NewDedicatedNetwork` with
`ivnp.WithPeerAdmission`; see [docs/usage.md](docs/usage.md#dedicated-meshes)),
OS network-transition integrations are wired across both desktop and mobile:

- **Android OS network-change and multi-NIC binding**: `MeshService.kt` and `NetworkMonitor.kt` register `ConnectivityManager.NetworkCallback` (`onAvailable`, `onCapabilitiesChanged`, `onLinkPropertiesChanged`, `onBlockedStatusChanged`, `onLost`) and forward debounced transitions through `app/mobile/mobile.go` into `ivnp.Router.NotifyNetworkChange(ctx, NetworkChangeEvent{...})` for immediate Wi-Fi/cellular failover without waiting for RTO timeouts, alongside `SocketBinder` (`ivnp.WithSocketControl` wrapping `android.net.Network.bindSocket(fd)`) for concurrent Wi-Fi and cellular interfaces.
- **Desktop OS interface-change monitoring**: `internal/mesh/p2p/netwatch_*.go` hooks macOS `NWPathMonitor`, Linux `NETLINK_ROUTE`, and Windows `NotifyIpInterfaceChange` / `NotifyUnicastIpAddressChange` without cgo, recomputing filtered LAN and Tailscale addresses, calling `ivnp.Router.UpdateAdvertisedAddrs(ctx, "lan", ...)` followed by `ivnp.Router.NotifyNetworkChange(ctx, ...)`, and refreshing mDNS advertisement and browsing (`internal/app/daemon/discovery.go`, `internal/mesh/discovery/mdns.go`).

## Debugging

| | |
|---|---|
| `makod -v` | Debug logging |
| `mako-gui -render-dir <dir>` | Renders the window against the running daemon to PNGs, without showing it, then exits: for reviewing layout changes |
| `mako-gui -pprof 127.0.0.1:6060`, or `MAKO_PPROF` | Serves Go's profiles |
| `mako-gui -daemon <socket>` | Talks to another daemon, as one forwarded with `ssh -L` |
| `MAKO_HOME` | Uses another configuration directory, for a second daemon on one machine |
