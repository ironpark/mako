# Generic ACP (Agent Client Protocol) Driver

Mako supports driving any CLI agent that speaks the [Agent Client Protocol (ACP)](https://agentclientprotocol.com)—over stdio JSON-RPC by default, or at an HTTP, WebSocket or Unix socket endpoint—without requiring a dedicated built-in Go driver for each agent.

Examples include GitHub Copilot CLI (`copilot --acp`), GLM Agent, DeepSeek Harness, and custom or in-house ACP agents.

---

## How It Works

When an agent in `config.json` sets `"protocol": "acp"`:

1. **Automatic v2 → v1 negotiation** — Powered by [`github.com/ironpark/acp-go`](https://github.com/ironpark/acp-go), Mako attempts ACP **v2** first and automatically falls back to ACP **v1** if the agent only speaks v1. The negotiated version is cached per binary path and modification time so subsequent sessions start without double-spawning.
2. **Daemon-owned transcripts** — Every user prompt, streamed assistant reply, tool call, unified diff, execution plan, token/cost update, and subagent event is recorded into a daemon-owned JSONL file under `~/.mako/acp-logs/<conversation-id>.acp.jsonl`. Because Mako owns the transcript, `ReadChat`, `WatchChat`, `SessionHost`, desktop, mobile, CLI, and mesh peers work uniformly across all ACP agents.
3. **Full Mako platform integration**:
   - **Live streaming** of assistant text, thinking lines, tool calls, diffs, and prompt suggestions.
   - **Cross-agent permission policies** (`policies.json` and `.mako/policy.toml`) evaluated before surfacing interactive approval cards in Mako.
   - **Built-in Mako MCP & external MCP servers** passed in `session/new` and on resume (`session/resume`, or v1 `session/load`), filtered by the agent's MCP capabilities: v1 always takes stdio servers and takes HTTP ones only when it advertises `http`; v2 takes each transport only when it advertises it (using Mako's stdio MCP bridge with `0600` per-session token files).
   - **Dynamic controls, pre-launch model catalog & slash commands** discovered from ACP `session/modes`, `configOptions` (`model`, `mode`, `thought_level`), and `available_commands_update`. Both the daemon and the desktop GUI (**Settings ▸ Agents** and model pickers) key `~/.mako/acp-catalog.json` with the same shared `acp.CatalogCacheKey` of the launch the agent's configuration resolves to: its binary (resolved path, modification time, and the arguments after it) or, if none is found, its whole command; its normalized ACP version and auth method; whether isolated homes are on (isolate-home); its sandbox; a hash of its configured environment; and, for a non-stdio endpoint, its normalized transport and a hash of its trimmed URL or socket path. When linked to the local daemon, the desktop GUI queries `ListAgentModels`; when unlinked, it reads only the disk cache under that same key (probing and dialing remain daemon-only), and invalidates its in-memory catalogs on config saves, reloads, rebases, and isolate-home toggles (as well as immediately hiding old models while an unsaved draft points at a new endpoint), so a moved agent is never served its old endpoint's models. `ListAgentModels` with `refresh` probes the agent, even before a session starts; without it, only what is cached is listed. For a session in a sandbox, the daemon does no catalog probing of its own: the catalogs its meta prompts get, and those its controls are seeded or configured from, are only what is cached, so no agent is run and no endpoint is dialed outside the sandbox to list models. (The session's own agent, in its sandbox, may still advertise models to its controls.)
   - **Multimodal attachments**: files and pasted/dropped images referenced in composer prompts are resolved safely against workspace roots and Mako's staged/clipboard directories and forwarded as ACP `image`, embedded text `resource`, or baseline `resource_link` content blocks according to the agent's advertised `promptCapabilities`. Inline images returned by ACP agents are persisted locally and rendered in the chat transcript.
   - **Session lifecycle**: Sleep/Attach resume (`session/resume`; a v1 agent uses `session/resume` or `session/load`, whichever it advertises), Rewind (`session/fork` when advertised), one-shot execution (`RunAgentPrompt`, as meta prompts use it), and multi-agent spawning (`spawn_agent` / inter-agent messaging). An ACP session can itself spawn and message agents through the built-in Mako MCP server.
   - **Workspace Sandbox** (`sandbox: "workspace"` / `"workspace-ssh"`) wrapping the ACP subprocess and any opted-in client terminal commands with isolated XDG homes under `~/.mako/sandbox/acp-<name>/`.

---

## Configuration (`config.json`)

Configure ACP agents in `~/.mako/config.json` under `"agents"`, or through **Settings ▸ Agents**.

### Schema

```json
{
  "agents": {
    "<agent-name>": {
      "protocol": "acp",
      "command": ["<binary>", "<acp-flag>"],
      "args": [],
      "env": {},
      "model": "",
      "effort": "",
      "permission": "",
      "sandbox": "workspace",
      "acp": {
        "version": "auto",
        "allow_fs": false,
        "allow_terminal": false,
        "auth_method": ""
      }
    }
  }
}
```

| Field | Default | Description |
|---|---|---|
| `protocol` | `""` (PTY) | Set to `"acp"` to drive the agent over ACP. |
| `command` | required for `stdio` | Executable and required ACP subcommand/flags (e.g. `["copilot", "--acp"]`). With another `acp.transport`, Mako starts it, when given, and connects to `acp.endpoint`; leave it out to connect to an agent already running there. Such an endpoint-only agent still gets MCP servers and runs one-shots (`RunAgentPrompt`, meta prompts) and model-catalog probes; its sessions need `mako-core`, and it can't run in a sandbox (see [Endpoint-only agents](#security-model)). |
| `acp.transport` | `"stdio"` | `"stdio"`, `"http"` (Streamable HTTP), `"ws"` (WebSocket), `"unix"` (NDJSON over a Unix socket) or `"unix-http"` (HTTP over a Unix socket). |
| `acp.endpoint` | `""` | The URL, or Unix socket path, to connect to when `acp.transport` is not `"stdio"`. |
| `acp.version` | `"auto"` | `"auto"` negotiates v2 with fallback to v1; `"v2"` or `"v1"` pins a single version. |
| `acp.allow_fs` | `false` | Opt-in for ACP v1 `fs/read_text_file` and `fs/write_text_file` callbacks. Strictly confined to workspace roots and checked by Mako policies. |
| `acp.allow_terminal` | `false` | Opt-in for ACP v1 `terminal/*` callbacks. Runs inside the session's workspace sandbox (if enabled) and is checked by Mako policies. |
| `acp.auth_method` | `""` | Optional auth method ID to invoke automatically when advertised in `initialize`. |
| `permission` | `""` | Set to `"yolo"` to auto-approve non-denied permission requests, or a session mode ID advertised by the agent. |
| `sandbox` | `""` | `"workspace"` or `"workspace-ssh"` (macOS Seatbelt sandbox). |

---

## Examples

### GitHub Copilot CLI

```json
{
  "agents": {
    "copilot": {
      "protocol": "acp",
      "command": ["copilot", "--acp"],
      "sandbox": "workspace"
    }
  }
}
```

### GLM Agent / DeepSeek Harness

```json
{
  "agents": {
    "glm": {
      "protocol": "acp",
      "command": ["glm-agent", "acp"],
      "env": {
        "ZHIPU_API_KEY": "${ZHIPU_API_KEY}"
      }
    },
    "deepseek": {
      "protocol": "acp",
      "command": ["deepseek-harness", "--acp"],
      "acp": {
        "version": "auto"
      }
    }
  }
}
```

### Custom ACP Server with v1 File & Terminal Callbacks

```json
{
  "agents": {
    "my-acp": {
      "protocol": "acp",
      "command": ["/usr/local/bin/my-acp-agent", "--stdio"],
      "sandbox": "workspace",
      "acp": {
        "version": "v1",
        "allow_fs": true,
        "allow_terminal": true
      }
    }
  }
}
```

---

## Security Model

- **Workspace Sandbox (`sandbox: "workspace"`)**: The ACP child process runs inside Mako's OS sandbox with isolated XDG directories (`~/.mako/sandbox/acp-<name>/`). `~/.mako` (including daemon-owned transcripts under `~/.mako/acp-logs/`), `~/.ssh`, and other agents' homes are hidden from the child process.
- **Endpoint-only agents**: An agent with `acp.endpoint` (`acp.transport` `http`, `ws`, `unix` or `unix-http`) and no `command` is reached, not started, so Mako has no process to confine. It runs interactive sessions (which need `mako-core`, as every daemon but an embedded one has: a daemon without it lists no such agent as spawnable and reconnects no saved session of one, which stays saved and says why when opened), one-shot prompts and model-catalog probes (an ACP catalog is the agent's base configuration's: one asked for a profile is refused), and `spawn_agent` can start it in place. A `sandbox` on such an agent, or on the profile used, is an error when a session opens rather than being ignored: remove `sandbox` or give the agent a `command`. A sandboxed session can't spawn, open, fork or ask one either, and a session of one saved as sandboxed is not reconnected after a restart. `spawn_agent` with `folder`, `worktree` or `branch` works only when the endpoint is on this machine (an absolute Unix socket path, or `http`/`ws` to a literal loopback address such as `127.0.0.1` or `[::1]`, which Mako dials with no proxy and verifying a loopback peer address; at either, Mako follows no redirect; a host name, `localhost` included, does not count), since an agent elsewhere can't see those folders. Relative Unix socket paths are rejected.
- **Permission Policies**: Every ACP `session/request_permission` call is normalized to Mako's canonical tool kinds (`read`, `edit`, `write`, `search`, `shell`, `fetch`, `web_search`) and evaluated against `policies.json` and `.mako/policy.toml` before surfacing an approval card or honoring `permission: "yolo"`. An explicit `deny` rule can never be bypassed by YOLO mode.
- **Safe-by-default v1 client callbacks**: Both `acp.allow_fs` and `acp.allow_terminal` default to `false` (not advertised in `clientCapabilities`). When enabled:
  - `fs/*` paths are symlink-resolved, verified against the session's workspace roots, opened via `os.Root` to eliminate symlink TOCTOU races, blocked from touching `.git/hooks`, `.git/config`, `.git/modules`, `~/.mako`, or `~/.ssh`, and evaluated against Mako deny policies.
  - `terminal/*` commands are evaluated against Mako deny policies, verified to run within workspace roots, wrapped in the session's `sandbox.Command` when sandboxed, stripped of sensitive sandbox env overrides, and terminated as a full process tree (`-pgid` on Unix, `JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE` Win32 Job Object on Windows) on kill, release, or session close.
- **Process-tree cleanup**: Every ACP subprocess and client-hosted terminal runs in its own process group (`Setpgid: true`, `-pgid` teardown) on Unix and inside a `JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE` Win32 Job Object on Windows so grandchild processes never leak on cancel, fallback probe rejection, kill, or shutdown.

---

## Presets, External Session Discovery (`session/list`), and Verified Binary Install

- **Quick-add presets**: Add built-in presets (`copilot`, `opencode-acp`, `gemini-acp`, `goose-acp`, `claude-code-acp` as `claude-acp`) from **Settings ▸ Agents ▸ ACP presets** or from the CLI:
  ```sh
  mako acp presets
  mako acp presets --add copilot
  ```
- **External session discovery & import**: When a configured ACP agent advertises `session/list`, discover its persisted sessions and import any session into Mako's session store (preserving `additionalDirectories` and hydrating prior conversation turns via `session/load` when resumed):
  ```sh
  mako acp sessions copilot[:profile] [--profile <name>] [--cwd <dir>] [--unimported]
  mako acp import copilot[:profile] <acp-session-id> [--profile <name>] [--cwd <dir>] [--add-dir <dir>] [--title <title>] [--attach]
  ```
- **SHA-256 verified binary installer**: Download raw binaries or `.tar.gz`/`.zip` archives over HTTPS and atomically install them into `<mako-config-dir>/bin` (which Mako searches automatically alongside `PATH`) only after SHA-256 verification succeeds. Pass `--configure` to register the agent in `config.json` (and `--force` to overwrite an existing or built-in entry):
  ```sh
  mako acp install copilot --url https://example.com/copilot.tar.gz --sha256 <64-hex> [--configure] [--force]
  ```
