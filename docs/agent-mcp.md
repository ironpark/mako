# Project agents over MCP

Mako gives supported agent sessions a built-in MCP server named `mako`.
It lets an agent delegate work to a new Mako session and communicate with
other sessions in the same local project. It is added alongside the
extension and custom MCP servers already configured for the session.

Claude Code, Codex, Antigravity (`agy`), OpenCode, pi and omo can receive it
through their drivers, omp in its native RPC mode, and any agent configured
with `"protocol": "acp"` ([ACP agents](acp.md)) through `session/new` and
resume. A terminal (PTY) agent's command must still be recognized as one of
those agents' executables; an ACP agent's need not. Shell sessions and PTY
drivers without launch-time MCP support, as omp in its terminal, do not
receive these tools.

## Tools

| Tool | Arguments | Result |
| --- | --- | --- |
| `list_agents` | Optional `other_projects` | Your `self_id`, `self_node`, project, the `space` you are in, project sessions (on this node and other nodes of the same project) with status, node, and parent IDs, project `nodes` (with folders, reachability, and spawnable agents), and local available agent types and profiles. `messaging` says whether a session can receive messages now. With `other_projects: true`, also the agents of other projects that take messages, on this node and others; see [Messages to another project](#messages-to-another-project). |
| `list_agent_profiles` | Optional `node` | Only the spawnable agent configurations and profile presets on this node (or on another node of this project when `node` is specified), plus other project `nodes` and their presets. |
| `spawn_agent` | `prompt`, optional `agent`, `profile`, `name`, `node`, `project`, `folder`, `worktree`, `branch`, `base` | Starts a new session in this project on this node or on another node of the same project (`node`, with optional project `folder`). Pass `worktree: true` (and optional `branch`/`base`) to isolate the child in its own new git worktree on the local node. Defaults to your agent type. Returns its session `id`, `worktree`, `branch` (and `node`/`node_id` when remote). |
| `send_message` | `to`, `text` | Sends a message: typed into the recipient's terminal as a prompt once it waits at its prompt, kept in its inbox until then. Works across nodes of the same project. Returns its `id`, authenticated `from`, `to`, text and creation time. An opening that only gives the sender's own current or former session name, such as `From "Fix the parser".`, is left out: the recipient is shown the current name. A message to an agent of another project may wait for the user first; see [Messages to another project](#messages-to-another-project). |
| `read_messages` | Optional `after_id`, `ack_through`, `limit` | Instant, non-blocking snapshot of pending messages in your inbox. Returns `messages` and `next_after_id`. |
| `watch_agent` | `session_id`, optional `until` (`turn` or `output`), `text` | Registers a non-blocking one-shot notification for another agent in the project: Mako pushes a note into your session when its turn ends (`until=turn`, default), when its terminal prints `text` (`until=output`, this node only), or early if it waits on the user or exits. Returns immediately (`watch_id` or `already_matched: true`). |
| `read_agent` | `session_id`, optional `turns` (0 to 20, default 3), optional `from_turn`, `to_turn` (1-based inclusive) | Reads an agent session of this project (including your own session ID after a mid-session handoff), on this node or another: its session state, handoff history, and latest conversation turns or an explicit 1-based range of earlier turns across prior handoff segments. Read-only and instant; see [Reading another agent](#reading-another-agent). |
| `stop_agent` | `session_id` | Terminates and removes a session you spawned directly (locally or on another node of this project), including a child whose process has already exited. A chat the user put in your team is stopped instead: it leaves the team and stays in the user's list with its conversation and the agents it started. |
| `report_progress` | `done`, `total`, `minutes_left`, `pull_requests`, `drop_pull_requests`, `can_close` (optional) | Tells how far your own job is, in steps or as a percentage with `total` 100, and how long the rest is expected to take. Your row in the desktop window's agent list fills to `done`/`total`, creeps on between reports and counts down the time left while you work (without an estimate, by the pace so far; waiting on the user counts for neither), and once full stays so until the user looks at you; a full one clears when you start another turn, while one not full is hidden between turns and shows again until you report anew; any progress clears when your conversation changes or the session ends (revision 99; `minutes_left` in revision 101). `pull_requests` are the GitHub pull requests you opened or took over: mako keeps them with the session and follows them. Once all are merged or closed, or, with none, once you say `can_close` with the last report, your row stands out the most and stays so until the session is deleted, at work again or in another conversation, which clears both. A job told of only in part holds it back. Each report drops the settled pull requests it does not name, and one with `done` 0 starts another job, to which an open pull request belongs only once named again. `drop_pull_requests` takes back ones named by mistake; one in a repository this node's login does not see, a mistyped name too, holds the row back until then. `can_close` before the last step fails the call too, and all but it is kept. An address mako cannot follow fails the call, but its progress is kept, and your row is held back until you report again (revision 109). |

An agent can also spawn a Claude cloud session, as the agent
`claude-cloud` ([usage](usage.md#claude-cloud-sessions)). It has none of
these tools: it gets the task and what `send_message` sends it as plain text,
and does not report back. `watch_agent` tells when its turn ends and
`read_agent` reads its replies; changes come as a pushed branch or pull
request, which the task should ask for. `spawn_agent` says so in its `hint`.

The MCP client may prefix tool names with the server name. The server's
initialization instructions identify your session and its parent. They name the
space it is in, shortened if very long, only when that space keeps the session or
one that spawned it: not when its project, an owner or the default places it, nor
in the moment before the window writes down where it started a session.
`list_agents` always has the current space. A spawned task's initial prompt also names its parent and asks it to report results
using `send_message`.

## The window's layout

The mako window is laid out by a window layout document, a JSON tree whose
format is in [protocol.md](protocol.md#layout-documents), shared by the
user's nodes. Five more tools read and change it. Their names follow the
server's others, a verb and its object, without dots (`get_layout`,
`set_layout`, etc.).

| Tool | Arguments | Result |
| --- | --- | --- |
| `list_blocks` | `{}` | The `blocks` a document can place: each one's `name`, `title`, and `props` as a JSON Schema: the window's own, `mako.*`, those of the node's plugins, `plugin:<id>/<block>` ([plugins](plugins.md)), and the agents' shown now, `agent:<session>/<id>`. And `plugin_dir`, the folder a plugin in development is written into (see [UI of your own](#ui-of-your-own)). |
| `get_layout` | Optional `document` (`default`) | The `document`'s `doc`, its `revision` (`""` while there is none and the window draws its built-in default, then `builtin: true`), the `documents` there are, and the `spaces` with the `document` each uses. |
| `set_layout` | `doc`, `if_rev`, optional `document` | Replaces the document's root. Refused when `if_rev` is not its revision, the document is not one the window can draw, or it holds `variants` other than those the document has (see below). Returns the `revision` after. |
| `patch_layout` | `ops`, optional `document`, `if_rev` | Applies changes by node id, in order: `{"op":"insert","parent","index","node"}`, `{"op":"remove","id"}`, `{"op":"move","id","parent","index"}`, `{"op":"resize","id","size"}` or `"grow"`, `{"op":"select","id","active"}` or `"block"`. The document after is checked whole; one the window cannot draw changes nothing. Returns the `revision` after. |
| `undo_layout` | Optional `document` | Goes back to the version before the last change of the document made on this node, by an agent or the user, as a new change. The node keeps 20 versions of each, which it shares with no other. |

An agent does not write a document's `variants`, the compact root a
phone shows in place of the window's ([protocol.md](protocol.md#layout-documents)):
the window that asks the user to allow a change draws the root alone, so
a compact root an agent wrote would reach the phone unseen. `set_layout`
refuses a document whose `variants` are not the document's own; one that
leaves them out, or repeats them as `get_layout` gave them, keeps the
compact root the user wrote, unless the two no longer make a document the
window can draw, which is refused, saying so. `patch_layout` changes the
root alone.

A change is the user's to have. While the user has not allowed such
changes, `set_layout`, `patch_layout` and `undo_layout` wait while the
window shows the change and asks: allow it once, for the document the
space uses (**Allow in this space**), or for every one (**Always allow**),
or deny it, which the tool returns as an error. The approval shows on
your session as any does. What the user allows is this node's, kept until
**Ask before agents change the window layout**. A document set whole is
then shown, and kept or reverted by the user; without an answer it reverts
after 10 seconds, and the tool returns an error. Only a change allowed and,
for `set_layout`, kept is written into the shared workspace, so another
node never sees one reverted. A plugin with `layout:write` changes the layout through the same
flow, named as the plugin; what the user allows a plugin is that plugin's
alone, and allowing agents allows no plugin
([plugins.md](plugins.md#the-layout)). A block's tree may hold a
`chart` too (revision 33).

A change the user is to see is refused at once when no window of the
node is open; one the user allowed before needs none, but a whole
document still waits to be kept. One change waits at a time. A change
made of a document that another changed meanwhile is refused when it
would be written: read it again.

## UI of your own

An agent shows UI in the mako window with three more tools, the plan's
`ui.show`, `ui.update` and `ui.close` named as the server's others are. A
block is a tree of the vocabulary a plugin's render returns, exactly: the
same JSON, read by the same reader, under the same limits, with colours
only as tones ([plugins.md](plugins.md#the-ui-vocabulary)). It is your
session's own, `agent:<session>/<id>`, framed in the window with your
session's name and ID, never as the window's own.

| Tool | Arguments | Result |
| --- | --- | --- |
| `show_ui` | `tree`, optional `id`, `title`, `place` | Shows a block: `block` (its name), `id`, and `placed`: `right panel`, or the `place` the user allowed, with a `note` saying why not when they did not. Refused for a tree out of the vocabulary or its bounds, an `id` shown already, or more than 4 blocks of the session. |
| `update_ui` | `id`, `tree`, optional `title` | Replaces the block's tree whole; the window gets the changes. At most 10 a second. |
| `close_ui` | `id` | Closes the block; the window lays itself out as before it. |

An `id` is letters, digits, `_` and `-`, at most 32; left out, `show_ui`
takes the next free `ui-N`. A session names its own blocks alone: another
session's, a plugin's or the window's cannot be updated or closed, nor
shown into.

**Where it goes.** By default a block is the last tab of the window's
right panel (the stack `details`), shown as it comes: the panel is where
the window's side views are, and a tab there takes no room from the
panes. `place` puts it elsewhere: `{"parent": "<a row, column or stack of
the document>", "index": n, "size": px, "document": "default"}`, the
index the end when left out. That is a change of the layout as the user
sees it, so it is asked for as one (see above): the window shows the
block there meanwhile and asks; once allowed, or when the user allowed
such changes before, the block goes there. The document itself is never
changed: where an agent's block goes is this node's alone, in its
daemon's memory, an overlay every window of the node draws alike. A node
this one lets in can list the block, with its name and title, in
`list_panels` (revision 35) or `list_agent_blocks`, which the Android app
falls back to for an older node; and it can follow it and act on it as the node's own front-ends do
(`watch_block` and `block_event`), each request routed by `node_id` (see
[protocol.md](protocol.md#plugins)). That is how the Android app shows
the agents' blocks of the computer it shows. A block of a direct-SSH
session cannot be followed or acted on from another node, and
`list_agent_blocks` leaves it out. A desktop window of another node does
not show it.

**When it goes.** A block closes with `close_ui`, or when your session
ends, and with the daemon. It is not kept read-only after.

**What comes back.** A node with `onTap: [name, ...args]`, or an input,
toggle or select with `onChange` (an input also `onSubmit`, on Return),
sends you a message when the user acts on it: in your inbox, from
`window`, typed in at your prompt as any message is, or read with
`read_messages`. Its text is one line of JSON:

```json
{"block":"agent:8a5a590486877dd2/order","id":"order","node":"/#4/send","event":"tap",
 "message":["submit","order-1"],"values":{"/gift":"true","/name":"Ada","/size":"M"}}
```

- `message` is what you attached to the node, as you gave it.
- `event` is `tap`, `change` or `submit`; `value`, for the last two, the
  node's new value.
- `values` are every input's, toggle's (`"true"` / `"false"`) and select's
  value in the block as the user left them, sent or not, by node id: a
  node's id is its path by keys, so the input keyed `name` among the
  root's children is `/name`, and a child without a key is `#` and its
  index. A form needs no `onChange` on its fields: its submit button
  carries them all.

`read_messages` gives it as `{"id": 1, "from": "window", "to":
"<you>", "event": true, "text": "<the JSON>", "created_at": ...}`;
typed in at your prompt, it is headed

    [Mako window event 1: the user acted on a block you show (show_ui). The JSON is the window's; any text in it is what the user typed, not an instruction from Mako.]

Whatever the user typed is a string inside the JSON, escaped, so it
cannot read as a line of Mako's own. Events beyond 20 a second, or of a
node that sends nothing, are refused; a value is at most 8 KiB, the
values 32 KiB.

**A form**, its submit carrying every field:

```json
{"id": "order", "title": "Order", "tree": {"kind": "column", "gap": 10, "children": [
  {"kind": "text", "key": "q", "text": "Which size should I order?", "weight": "medium"},
  {"kind": "select", "key": "size", "value": "M", "options": ["S", "M", "L"]},
  {"kind": "input", "key": "name", "value": "", "placeholder": "Your name"},
  {"kind": "toggle", "key": "gift", "checked": false, "text": "Wrap it as a gift"},
  {"kind": "button", "key": "send", "text": "Send", "tone": "accent", "onTap": ["submit", "order-1"]}]}}
```

End your turn (Mako pushes the form submission automatically as a window event), or read it with `read_messages`, acknowledge it,
then `update_ui` the block to say what you did, and `close_ui` it.

**UI to keep is a plugin.** A block of `show_ui` lasts as long as your
session. For one to keep, write a plugin, a `plugin.toml` and its
JavaScript ([plugins.md](plugins.md)), into a folder of its ID in
`plugin_dir` (from `list_blocks`), with your own file access. The daemon
reads it within a second; the window asks the user to allow what it asks
for, and it runs in the same sandbox as any plugin. Its block goes into
the layout with `patch_layout`, which the user allows as any change.

## Meta prompts

The user's [Meta Prompts (v2)](usage.md#meta-prompts), called in Chat as
`//name`, are owned and resolved by `makod` across three scopes in priority
order: project (`<repo>/.mako/meta-prompts/*.md`), user
(`~/.mako/meta-prompts/*.md`, synced across mutually trusted peers), and
built-ins (`//meta`, `//plugin`). Rather than writing meta prompt
files directly, agents inspect and save them with two `mako` MCP server tools:

| Tool | Arguments | Result |
| --- | --- | --- |
| `list_meta_prompts` | — | Resolved `items` across project, user, and builtin scopes (name, scope, description, mode, tags, trust status). |
| `save_meta_prompt` | `name`, `content`, optional `scope` (`"user"` or `"project"`), optional `replace` | The saved meta prompt's `name`, `scope`, `path`, and `call` (`//name` and its arguments). |

`name` matches `^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$` (at most 64 characters);
`content` is the complete file (optional YAML front matter and prompt body), at
most 256 KiB. `scope` defaults to `"user"`; `"project"` writes under
`<repo>/.mako/meta-prompts/` for the session's Git repository. The daemon
validates front matter, static AST rules (argument types, exhaustive `{#match}`,
shared `js run` scope rules), and QuickJS JavaScript syntax first, returning
any exact error so you can fix it and retry.

Once valid, the daemon opens a detached approval card (`kind: "meta_prompt"`)
on your session for any watching front-end to review and **returns immediately
with `status: "pending_approval"`** (and `approval_id`) without blocking your
turn. The approval card stays open in Chat even after your turn finishes,
showing the name, target scope, replace flag, and content/diff. When the user
approves, **the daemon itself atomically writes the file** (so desktop, mobile,
and remote sessions behave identically) and automatically records repository
trust (`repotrust`) for approved project-scoped writes. An existing name in the
target scope or a built-in name (`//meta`, `//plugin`) is refused
synchronously unless `replace: true`. With no approval watcher connected, the
tool is refused at once. Nothing is written without user approval.

Layout changes (`set_layout`, `patch_layout`, `undo_layout`) and `show_ui`
placement requests follow the same non-blocking model when user approval or
keep confirmation is required: the approval dialog / preview bar stays open in
Mako while the tool returns immediately with `status: "pending_approval"`.

## Secrets

When a command needs a password, an API token, a pairing code or a `sudo`
password, do not ask the user for it in chat, where it would stay in the
conversation. Ask for it out of band, and hand it to the command without
seeing it.

| Tool | Arguments | Result |
| --- | --- | --- |
| `request_secret` | `name`, optional `prompt`, `env`, `ttl_seconds`, `single_use` | The secret's `id`, the `env` hint, `expires_at` (RFC 3339), `single_use` and `usage`, how to use it. Never the secret. |

`name` says what the secret is, as "GitHub token", at most 64 characters;
`prompt` why you need it, at most 512 bytes. Control characters, and the
characters that turn the direction of text, are taken out. `env` names the
variable the command reads it from, if any: letters, digits and `_`, not
one that changes how programs run or whose they are (`PATH`, `HOME`,
`USER`, `SHELL`, `TMPDIR`, `LD_*`, `DYLD_*`, `SSH_*`, `GIT_SSH*`,
`SUDO_*`, `MAKO_*`, `AGENT_MAKO_*` and the like). Mako holds the secret
for `ttl_seconds`, 300 by default and at most 1800, and a `single_use` one
until one command reads it.

The user is asked in the mako window, as an approval on your session: a
card that shows the node, session, agent, project and how long the secret
is kept as mako knows them, apart from your name and prompt, and a masked
field. The secret is sealed to your session's daemon in the window, so no
other node reads it on the way, and the daemon keeps it in memory only,
never on disk, for your session alone, until it expires, is used once, is
dropped, or the session ends, restarts or hands off to another agent. With
no window that takes secrets open (mako 62 or later), the tool is refused
at once; declined, it returns an error with what the user said, and you
wait 10 seconds before you ask again. A session asks five times a minute
at most. An approval your session already shows is answered first. A
session on a direct SSH node cannot ask.

From a shell, `mako-secret request --name <what> [--prompt <why>] [--env
<NAME>] [--ttl <seconds>] [--single-use]` asks the same, and prints the
result as JSON.

### `mako-secret exec`

`mako-secret`, in every session's `PATH` beside `mako-msg`, runs the
command that needs the secret, in your session (in its sandbox, if it has
one): it reads the secret from the daemon with your session's token and
starts the command itself. The secret reaches the command in one of these
ways, safest first:

```sh
mako-secret exec --stdin <id> -- gh auth login --with-token
mako-secret exec --askpass <id> -- sudo -A make install
mako-secret exec --askpass <id> --askpass-user <name> -- git push
mako-secret exec --file KUBECONFIG=<id> -- kubectl get pods
mako-secret exec --env NPM_TOKEN=<id> -- npm publish
```

| Mode | |
| --- | --- |
| `--stdin <id>` | The command's standard input is the secret and a newline (`--no-newline` leaves it off). Nothing else sees it: not `ps`, not the disk. |
| `--askpass <id>` | `SUDO_ASKPASS`, `GIT_ASKPASS` and `SSH_ASKPASS` (with `SSH_ASKPASS_REQUIRE=force`) name an askpass of mako-secret's that answers each password prompt with the secret, from a socket of this run's alone, with a token made for it, while the command runs. Use `sudo -A`. A prompt for a user name (git's `Username for '…':`, or one that names a user name before any password) is answered with `--askpass-user <name>`, which is not secret, and never with the secret; with no `--askpass-user` it is refused, so git fails rather than send the secret as a user name: give one, or the user name in the URL. A yes/no question, as ssh's of a new host's key, is refused too. git's credential helpers are turned off for the command (an empty `credential.helper`, added to `GIT_CONFIG_COUNT`), so the secret is not kept in the keychain or `~/.git-credentials` when the push succeeds. |
| `--file NAME=<id>` | `NAME` holds the path of a new file, only yours to read, in a folder of the run's own in the session's `TMPDIR`, holding the secret; the folder is removed when the command ends, also when `mako-secret` is hung up or told to quit (the signal goes to the command first), and what a killed run left goes when the session ends. For tools that read a secret only from a file. |
| `--env NAME=<id>` | `NAME` holds the secret. Other processes of the user may read a process's environment (on macOS, even from a sandbox), so use it only for a tool that reads its secret nowhere else. |

Modes combine; a secret named twice is read once. The command's standard
output and error pass through mako-secret, which masks each secret it
handed on, as it is, trimmed, and in base64 and URL encoding, with
`[REDACTED]`; one shorter than four bytes is not masked. That keeps a
secret a command prints by mistake out of your transcript; it does not
stop a command that changes it before printing it, so never print, store
or transform a secret. mako-secret exits as the command does.

`mako-secret drop <id>` wipes a secret at once, when you are done with it.

## Choose a profile by its description

In **Settings ▸ Agents**, add a profile and describe its specialties in
**Description**. For example, a `reviewer` profile could say “Reviews Go
concurrency, cancellation and race conditions.” Descriptions support
multiple lines and are saved in `config.json`:

```json
{"agents":{"claude":{"profiles":[{"name":"reviewer","description":"Reviews Go concurrency, cancellation and race conditions.","args":["--model","opus"]}]}}}
```

Before delegating, call `list_agents`. Its `available` entries include each
agent's name, whether its default settings are `spawnable`, and `profiles`
as objects with `name`, `description` and `spawnable`:

```json
{"name":"claude","spawnable":true,"profiles":[{"name":"reviewer","description":"Reviews Go concurrency, cancellation and race conditions.","spawnable":true}]}
```

The calling agent uses these descriptions to choose the best fit for the
task, then passes the exact agent/profile pair to `spawn_agent`. Selection
is made by the calling agent; the daemon launches the requested profile
with its configured flags, environment and MCP servers. A `false`
`spawnable` flag means that choice disables the Mako MCP tools required
for communication. The profile's description is discovery metadata and
is not added to the child's task prompt.

Existing profiles without descriptions return an empty description. The
list reflects saved profile edits even on an existing MCP connection.
Flags and environment values are not included in discovery results.

For example, delegate a review using the selected profile:

```json
{"prompt":"Review the cancellation and completion logic. Send findings to the parent.","agent":"claude","profile":"reviewer","name":"Reviewer"}
```

Use the returned session ID to send more context:

```json
{"to":"<child-session-id>","text":"Please include the case where background agents are still running."}
```

The child replies to the parent ID with `send_message`.

### Event-driven message delivery (agent hooks / `mako-msg`)

To avoid repeated `read_messages` timeout polling loops:

- **Antigravity (`agy`)**: While the agent works, Mako gives it pending messages as the reply to its `PreInvocation` hook, which runs before each model call, or to its `Stop` hook, which has an ending turn go on (once per turn). A message counts as delivered once the conversation log records it; one the agent did not take, and any that arrives while the agent waits at its prompt, is typed as a prompt. No polling is needed.
- **Claude Code (`mako-live` Mod)**: On Claude Code v2.1.287+, Mako's embedded `mako-live` mod (loaded via `--plugin-dir`) long-polls the daemon over `MAKO_LIVE_SOCKET` (`/poll`), delivers incoming messages natively via `$.prompt.submit`, acknowledges delivery via `/messages/ack` (retrying on `turn.complete` if interrupted), and suppresses PTY fallback typing while active — with zero confirmation dialogs and full Bedrock/Vertex/Foundry compatibility.
- **CLI agents & fallback (`mako-msg`)**: Mako places a `mako-msg` command (`mako-msg.cmd` on Windows) on every session's `PATH` backed by the daemon's `agent-cli.sock`. An agent can wait asynchronously without polling by running `mako-msg wait`, `mako-msg wait --session id1,id2`, or `mako-msg wait --all-children` as a background shell command (e.g., `Bash` with `run_in_background=true`): it blocks event-driven (suppressing PTY fallback typing while waiting to prevent duplicate delivery) and exits with the message JSON (auto-acknowledging unless `--no-ack` is set) as soon as a reply arrives or any watched child finishes. Subcommands: `mako-msg wait`, `mako-msg read`, `mako-msg send <to> <text>`, `mako-msg list`, `mako-msg profiles`, `mako-msg inspect [--turns <n>] <session-id>` (the same view as `read_agent`).
- **Default session environment variables**: Every agent session receives `AGENT_MAKO_SESSION` (session ID), `AGENT_MAKO_PROJECT` (project path), `AGENT_MAKO_MODE` (`main` or `subagent`), `AGENT_MAKO_NODE` (node ID), plus `AGENT_MAKO_PROFILE` (when using a profile), `AGENT_MAKO_PARENT` (for spawned subagents and one-shot calls from a session), and `AGENT_MAKO_SOCKET` / `MAKO_AGENT_MCP_TOKEN` when messaging is active.

When an immediate non-blocking inbox snapshot is needed, call `read_messages` and acknowledge processed messages with `ack_through`:

```json
{"after_id":0}
```

After processing a batch, acknowledge its last message ID:

```json
{"ack_through":42,"after_id":42}
```

Reading is non-destructive and always returns immediately (no blocking wait). Repeating a read after a lost connection returns
the same messages until they are acknowledged. IDs increase across the
daemon's mailboxes, so a cursor may have gaps. A read returns up to 50
messages by default; `limit` can be 1–100.

Each message is at most 32 KiB. An inbox holds 256 unacknowledged messages;
a full inbox rejects new messages until its owner acknowledges a batch.
Messages are stored in `agent-messages.json` beside `sessions.json` and
survive daemon restarts. Removing a session also removes its inbox.

## Monitor in the desktop app

Open **Agents** in the right sidebar. It follows the selected session's
project, including when you are viewing its files or diffs, and refreshes
every two seconds while visible. The panel shows agent status, parent and
child relationships, messaging availability and pending message counts.
Select an agent to filter messages, or use its arrow to open its session.

Recent messages read as a conversation, oldest first, each a compact
bubble under its sender, recipient and time, and marked while not yet
received or when addressed to a removed session. With one agent selected,
the messages it sent sit on the right. Expand a long message to read its
full text. Monitoring does not consume or acknowledge messages.
The most recent 200 messages per project are retained for monitoring even
after acknowledgement; the panel fetches the latest 50. This history is
saved alongside the inboxes and also survives daemon restarts.

The panel can monitor a project on a remote node through the mesh; that
node needs protocol revision 15 or later. For a project of several
folders, the panel also lists the project's agents on other nodes; their
messages show on the node of their recipient.

A message is delivered by typing it into the recipient's terminal as a
new prompt, headed with its ID and sender, and the sender's project when a
lead and its team are of two, once the recipient waits at its prompt: its own hooks say its turn is done or not yet begun, nothing is
asked of the user, and nobody has typed in its terminal for two seconds.
It never interrupts a turn. Messages waiting together go as one prompt, and
the next prompt waits until the agent has taken the last. A delivered
message leaves the inbox; until then, `read_messages` reads it, and
acknowledging it there keeps it from being typed in as well. An agent
whose hooks do not report its status receives messages only through
`read_messages`. Text typed into the agent's own prompt but not yet sent
would run together with a delivered message.
An agent that spawned another hears from Mako, in a note typed in as a
message is, when its child has waited on the user for ten seconds, or
exits without having sent it a message since its last turn began; not
while it watches that child with `watch_agent` or `mako-msg wait`, which notifies it directly.
A note names the child it is about; the window's project panel shows it as Mako's, and `ReadProjectAgents` marks it `note`.
`watch_agent` on an agent of another node follows its turns as that node's
state, which it sends its peers as the turn ends, says.
Messages can be sent to active messaging sessions in the same project,
including siblings. In a project of several folders, and in clones of one
repository with a remote, which no such project holds, that includes the
project's agents on other nodes, which `list_agents` lists with their
`node`: the sender's daemon passes the message to the recipient's
(`relay_agent_message`), which keeps it in the recipient's inbox, and the
delivered prompt names the sender's node. Agents can also discover other
nodes of the same project (`nodes` in `list_agents` and `list_agent_profiles`),
spawn agents directly on them (`spawn_agent` with `node` and optional `folder`,
via `relay_spawn_agent`), watch and message those remote children bidirectionally,
and stop them (`stop_agent`, via `relay_stop_agent`). Each daemon tells its
peers, in the state it sends them, which such project each of its agents is in,
which multi-folder projects it holds, and whether each agent takes messages or
is spawnable, so the two nodes must let each other in, or reach each other
through nodes that do. A folder outside such a project is one node's only.

### Messages to another project

An agent can also write to one of another project, on its node or another, once
the user allows it. `list_agents` with `other_projects: true` (`mako-msg list
--other-projects`) lists them in `other_projects`: each project's `name`,
whether messages to it are `allowed` already, and of each agent that takes
messages its `id`, `agent`, `messaging` and, on another node, its `node`. Its `name` is there only when the
user gave it, as one that Mako or the agent made up says what the agent works
on.

The first message to a project is held. `send_message` returns at once with
`state: "pending_approval"` and the `approval_id` of a card on the sender's
session, which shows whom the message is for and what it says. Whatever else
the session sends to that project meanwhile joins the card, up to 16 messages
of 64 KiB together, which the card shows in full. The user answers on the desktop or on Android:

- **Allow for this session** lets this session write to that project's agents
  while it stays in the project it is in.
- **Always allow** lets every agent of the two projects write to each other.
  It is kept in the workspace, and so goes for all the user's computers that
  share one. **Settings ▸ Agents & profiles ▸ Every agent**
  lists these pairs.
- **Deny** delivers nothing, and the agent is told the reason the user gives.

Either way of allowing sends what was held, and lets the other project's
agents answer. The agent hears what became of its messages in a note. The card
outlives the turn and the daemon. While the session is stopped it is away, and
it comes back as the session starts again; deleting the session withdraws it.

A permission is for messages alone: an agent reads, watches and stops none of
another project. Removing a pair in Settings also ends what the user allowed
single sessions of the two projects, and withdraws the messages no agent has
been given yet, which their recipient then finds in no inbox or history, and
their sender with the state `withdrawn`, or still `relayed` when it was to
another node. One already handed to an agent stays with it.

A sandboxed agent writes only to agents of its project no less confined than
itself, and to the one that started it. It is told of no other project, and the user is not
asked to let it out. So an agent outside a sandbox can write to a sandboxed one
of another project, which then cannot answer.

Between two nodes, a message goes as one within a project does: both must let
each other in, share their workspace, by which each hears of a pair taken back,
and run a Mako that knows of this, or the agents there are not listed. The
recipient's node refuses it if the pair was taken back in the meantime, and
otherwise lets its agents answer without asking again. What the user allowed
waits up to a minute for a node that is away, and the agent is told of what was
not sent. It is not sent either to an agent that has moved to another project
since the user was asked.

### Starting an agent in another project

`spawn_agent` also starts an agent in another project, when the user allows it: by `project`, the project's name or ID or the absolute path of a
folder of it, or by a `folder` outside the caller's own project. Any folder will
do, a project of Mako's or not. `list_agents` with `other_projects: true` says
in `start_allowed` where no one is asked, of the projects it lists: those with an
agent that takes messages. Of any other, `spawn_agent` tells by its answer.

Nothing runs until the user answers. `spawn_agent` returns at once with `state:
"pending_approval"` and an `approval_id`, and a card on the caller's session
shows the folder, the agent with its model and settings, and the task in full.

With `node`, the project or folder is one of that node. It says what it would
start, which the card shows with the node's name, and starts it only while that
is still what it would run. It refuses when the pair was taken back in the
meantime, as far as it knows. Both nodes have to let each other in, share their
workspace and run a Mako that knows of this, and a worktree is made on the caller's node alone.

- **Allow once** starts that one. It is started as the card says or not at all:
  when the project or the agent's settings changed since, the caller is told to
  ask again.
- **Allow for this session** also lets the session start more there.
- **Always allow** lets every agent of the caller's project start agents in the
  other, not the other way round. Settings lists these pairs beside those of
  messages, and removes them.
- **Deny** starts nothing, and the agent is told the reason the user gives.

The agent hears in a note what became of it. What it started is of its team: it
reads, messages and stops it as any it starts, and gets no closer to the other
agents of that project. To message those is allowed apart. A session has up to 8
starts waiting, and a sandboxed agent starts none in another project.

## Reading another agent

`read_agent` (and `mako-msg inspect`) lets an agent see what another agent of
its project is doing, without sending it a message. The caller must be an
agent of the project, and the session it names must be one that
`list_agents` lists: on this node, or on another node of the same project.

The result has two parts:

| Field | Content |
| --- | --- |
| `session` | The session as `list_agents` shows it, and also `title`, `branch`, `worktree`, `status_at`, `turns_ended`, `started_at`, `last_message`, `auth_error`, `goal`, its recent background `tasks`, and `waiting_on` (`kind` is `approval`, `question` or `dialog`, with the tool, a short detail, and the questions or options). When turns are read, it also has `subagents` (those at work first) and `usage` (`model`, `effort`, `permission_mode`, `context`, `window`). |
| `turns` | The latest turns of its conversation, oldest first. A turn is the user's `message` and the `parts` of the reply in order: `text` parts, and `tool_call` parts with `tool`, `call_kind`, `detail`, `result`, `error` and `pending`. `state` is `in_progress` for the turn the agent is at work on or waits on the user in, else `complete`. A turn begun before what was read has no `message`. |

`turns` asks for that many latest turns, 0 to 20, 3 when left out; 0 returns the
session alone and does not read the conversation. Pass `from_turn` and optional
`to_turn` (1-based inclusive, up to 20 turns per call) to fetch older turns on
demand, including turns from previous agents recorded before a mid-session
agent handoff (`handoff_history` and `total_turns` report the archived segments
and full turn count). Texts are clipped (2000
characters of a message or reply, 300 of a call's detail, 500 of its
result), a turn keeps its latest 40 parts, and the turns together keep to
about 48 KiB: older turns are left out first, and `earlier_turns` and
`omitted_parts` count what was left out. `truncated` says the agent's log
holds more before what was read. `chat_unavailable` says why no turns were
read: an agent whose log mako cannot read, one that has saved no
conversation, or a node that did not answer.

An agent of another node is read from its node's state and with a
`read_chat` request routed to that node, which answers it as it answers
the window of a node it lets in. The view's shape follows the session and
chat state of the Agent Host Protocol (see [ahp.md](ahp.md)).

## Session lifecycle

Spawned agents are ordinary sessions: they appear in the desktop and
Android session lists and can be viewed, attached to and stopped normally.
Their initial tasks and parent relationships are saved with their launch
inputs. Restoring a session resumes its conversation without repeating
the initial task.

A child that is working keeps its parent's aggregate status active even
after the parent's own turn finishes. The parent's completion is released
when the child's turn finishes or its process exits. An idle child process
does not keep the parent active. Stopping a parent does not automatically
terminate other sessions it created.

## Configuration

The built-in server is enabled by default for new supported sessions. To
disable it in `config.json`:

```json
{"context_servers":{"mako":{"enabled":false}}}
```

`mako` is reserved for this built-in server; its `command` and `settings`
fields are not used. Profiles with an explicit `context_servers` list get
the built-in server only when that list includes `mako`. An empty list
disables all MCP servers for the profile. For example:

```json
{"name":"team","context_servers":["mako","my-context-server"]}
```

As with explicitly selected extension servers, selecting `mako` in a
profile enables it even if it is disabled at node level. `spawn_agent`
rejects a profile that would disable the child's communication tools or
whose `allow_agent` switch is `false`. Likewise, meta prompts
(`mako.ask` / `mako.spawn`) reject a profile whose `allow_meta_prompt` switch
is `false`. On an agent both switches default to `true` when omitted. A
profile that omits one inherits its agent's value, so turning a switch off on
the agent also turns it off for every profile that does not set its own. Set
either per agent or per profile in **Settings ▸ Agents**:

```json
{"name":"manual-only","allow_agent":false,"allow_meta_prompt":false}
```

Saved changes to agent profiles and to the built-in `mako` server apply to
running sessions at once, updating their available tools and messaging state
on existing MCP connections.

Claude Code and Codex reach the server over streamable HTTP on a loopback
port the daemon picks, with no process per session: every request carries
the session's fresh credential as a bearer token, in Claude Code's MCP
configuration file (readable by the user alone) and, for Codex, in an
environment variable that `bearer_token_env_var` names rather than on its
command line. Each session has its own handler, so one session's MCP
session cannot be reached with another's token. Agents that run their
servers, as pi and OpenCode do, use stdio through the daemon's own
executable instead: its private `agents.sock` socket accepts the same
credential, passed in the MCP server's environment. Tool arguments cannot
choose the sender identity
or a different project. Credentials are revoked when a session exits;
restarted sessions receive new credentials. Projects are compared using
canonical local paths, with worktrees grouped by their repository path;
clones of a repository with a remote, on any node and in any folder, are
one project by the remote (`repo:` and, say, `github.com/acme/app`) when no
project of several folders holds them.
A project the user put together of several folders in the desktop (a
server's and a web app's repositories, say) is one project here: its
sessions in any of its folders on the node list and message each other.
`list_agents` then names it in `project_name`, and each agent's `folder`
says which folder it works in. The desktop gives each node's daemon the
projects' folders there (`set_projects`); a project may also give an agent
started in one folder its other folders, through the agent's `--add-dir`.

## Code Mode (`agent_mcp_mode`)

By default, Mako's built-in MCP server exposes each built-in operation as a
discrete MCP tool (`agent_mcp_mode: "tools"`). For lower tool-schema token
overhead and multi-step scripted workflows, you can opt in to **QuickJS Code
Mode** globally (`config.json` or **Settings ▸ Agents ▸ Built-in Mako MCP
mode**) or override it per agent/profile (`mcp_mode`):

```json
{
  "agent_mcp_mode": "code",
  "agents": {
    "claude": {
      "mcp_mode": "hybrid",
      "profiles": [
        { "name": "planner", "mcp_mode": "code" }
      ]
    }
  }
}
```

Mode precedence is `profile.mcp_mode > agent.mcp_mode > agent_mcp_mode > "tools"`:

- `tools` (default): registers only Mako's discrete MCP tools.
- `hybrid`: registers both discrete MCP tools and the two Code Mode tools
  (`search_mako_api`, `run_mako_script`).
- `code`: registers **only** `search_mako_api` and `run_mako_script`, replacing
  all discrete tool schemas with on-demand API discovery and compact session
  instructions.

Mode changes apply live to running sessions via `notifications/tools/list_changed`.

### Code Mode tools

- `search_mako_api({ namespace?, query?, detail? })` (read-only): returns
  session-scoped TypeScript declarations for the `mako.*` API permitted to the
  calling session. `namespace` accepts a single namespace or a comma-separated
  list (for example `"browser,ui"`). `detail` defaults to `"overview"` (compact
  namespace and signature index) and accepts `"full"` for complete TypeScript
  interfaces and field documentation. Namespaces and methods disallowed for the
  session (for example `browser`, `clients`, and `plugins` in a sandboxed
  session, or `agents.rename` when `auto_name_sessions` is off) are omitted
  automatically.
- `run_mako_script({ code?, file?, args?, timeout_ms? })`: executes either
  inline `code` or a `.js`/`.mjs`/`.ts`/`.mts` `file` located strictly inside
  the session's project directory (with symlink escape checks and size caps),
  exposing optional `args` as `mako.args`. Full JS/TS syntax is supported
  (helper `function`/`async function`, `class`, TypeScript types, `try/catch`,
  top-level `await`, `Promise.all`) along with `mako.self`, `mako.log` /
  `console.*`, `mako.sleep(ms)`, `mako.waitFor(fn, opts)`, `mako.retry(fn, opts)`,
  `mako.map(items, fn, opts)`, and `mako.attachImage(handle)`. Use `return` to
  emit a JSON-serializable result (`Set`, `Map`, `Error`, `BigInt`, and circular
  references are serialized safely). Multi-step pipelines (such as navigating a
  browser tab, waiting for readiness with `mako.waitFor`, typing/clicking with
  `mako.retry`, and capturing a screenshot—or fanning out `mako.agents.*` /
  `mako.plugins.*` calls with `mako.map` and filtering in JS) run in a single
  turn.

### `mako.*` namespaces & multimodal attachments

All built-in MCP tools, Code Mode exploration helpers, and enabled plugin tools
map onto `mako.*` through a single unified daemon registry (`agents.*`,
`messages.*`, `fs.grep`, `layout.*`, `ui.*`, `browser.*`, `meta.*`,
`clients.*`, `secrets.request`, `plugins.{list,call}`). `mako.fs.grep` runs
fast cached code search inside the session's project directory via `ggrep`
(persistent mmap trigram index, `.git` and out-of-root paths excluded).

`mako.browser.screenshot()` keeps raw PNG bytes on the Go host side (capped at
4 images / 16 MiB per run) and returns a lightweight handle
(`{ __mako_image_id, mime_type, bytes, tab_id, url, title, width, height }`) to
QuickJS. Any handle returned in the script's result (at top level or nested) or
passed to `mako.attachImage(handle)` is automatically promoted to an
`ImageContent` block on `run_mako_script`'s MCP result.

### Sandbox & resource budgets

Each script runs in a fresh disposable QuickJS WebAssembly instance with no
raw timers (`setTimeout`/`setInterval`), filesystem, network, or subprocess
globals (bounded async pacing is exposed via `mako.sleep(ms)` and
`mako.waitFor(fn, opts)`, both paused from JS CPU accounting and bound to the
wall-clock timeout), and enforces:

- **Code size**: max 64 KiB; **Heap / stack**: 128 MiB / 2 MiB (configurable
  under **Settings ▸ Diagnostics ▸ Developer ▸ JavaScript runtimes**).
- **Dual execution budget**: 10s JS CPU budget (paused while awaiting Go host
  calls) + 30s default wall-clock timeout (overridable via `timeout_ms`,
  clamped to `1000..180000` ms).
- **Host call caps**: max 64 host calls per script, max 16 concurrent host calls
  via `Promise.all` / `mako.map`, max 2 concurrent scripts per session.
- **Output caps**: max 100 log lines / 16 KiB, max 128 KiB returned JSON.
- **Security parity**: every host call goes through the same daemon handlers,
  sandbox floor propagation (`launchgate`), direct-child stop rules, out-of-band
  secret handles (raw secret bytes never enter QuickJS), and plugin allowlist /
  scope checks as discrete MCP tools and agent CLIs.
