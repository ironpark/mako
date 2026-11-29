# Agent Host Protocol endpoint

makod can serve its sessions to [Agent Host Protocol](https://microsoft.github.io/agent-host-protocol/) (AHP) clients. An AHP client is an editor, a web page or another program that speaks AHP 1.x, for example a client built on the official Go or TypeScript client. The endpoint uses [gosuda/go-ahp](https://github.com/gosuda/go-ahp) for the protocol work: state, order, replay and reconnect.

The endpoint is off by default.

## Turn it on

1. Add an `ahp` section to the daemon's `config.json`, with a loopback address:

   ```json
   "ahp": { "listen": "127.0.0.1:8787" }
   ```

2. Restart makod.
3. Read the token from `ahp-token` in the configuration directory. makod creates this file atomically with mode `0600` when it starts the endpoint for the first time and refuses to use a token file with looser permissions.
4. Connect the client to `ws://127.0.0.1:8787/ahp`. Authenticate using either:
   - The `Authorization: Bearer <token>` HTTP header (recommended for native/CLI/editor clients), or
   - WebSocket subprotocols `Sec-WebSocket-Protocol: ahp, ahp-bearer.<token>` for browser clients that cannot set custom headers (makod negotiates `ahp` and never echoes the token back).

   Passing the token as a `?token=` query parameter is refused so credentials are not leaked into logs, shell history, or process arguments.

To rotate the token without restarting makod, atomically replace `ahp-token` with a new `0600` file (or use `ahp.RotateToken`); new WebSocket handshakes pick up the new token immediately.

makod also serves the endpoint on `ahp.sock` in its run directory, without a token. The socket has mode `0600`, so only its owner can connect. Workspace sandboxes (`internal/sandbox`) deny access to `ahp.sock`, `ahp-token`, and loopback TCP connections to the AHP listen port.

| Key | What it does |
|---|---|
| `ahp.listen` | A loopback `host:port` for the WebSocket endpoint. makod refuses any address (including resolved bind addresses and `Host` headers) that is not loopback. An empty value turns the endpoint off. |
| `ahp.origins` | Browser origins that can connect besides the endpoint's own, each with an explicit scheme (`http://` or `https://`) and a `path.Match` pattern for `host:port` (for example `https://app.example.com` or `http://localhost:*`). Requests without an `Origin` header are not checked. |
| `ahp.scope` | Which sessions the endpoint mirrors: `"local"` (default) mirrors only this node's sessions; `"mesh"` mirrors sessions across every node the daemon reaches. |

To reach the endpoint from another machine, use an SSH tunnel or a tailnet. makod does not listen on a public interface.

## What a client sees

Each running agent session in scope (`ahp.scope`) is mirrored as an AHP session.

| Mako | AHP |
|---|---|
| Session `<id>` | Session `ahp-session:/<id>`, with one chat `ahp-chat:/<id>`. The provider is the session's agent, as `claude` or `codex`. |
| Name or title | `title` |
| Project folder | `workingDirectories` and `project` |
| A user message and what follows it | A turn: the user message, then a markdown part for each reply text and a tool call for each call. |
| The agent at work (`working`, `compacting`, `waiting`) | The turn stays active. When the agent stops, the turn completes after any trailing chat flush. |
| A pending tool approval | A tool call `approval:<approval id>` that waits for confirmation. Window-only layout, template, and structured question approvals remain in Mako and are not exposed as generic allow/deny calls. |
| The shared draft | The chat's `draft`, in both directions. |

The conversation is the window of latest messages that `read_chat` gives. Older turns are not loaded.

## What a client can do

| AHP action | Effect in Mako |
|---|---|
| `chat/turnStarted` | The message goes to the session as a prompt (clearing the matching shared draft), typed as the composer types it. The next user message in the log becomes this turn. |
| `chat/turnCancelled` | makod sends Escape to the agent. |
| `chat/pendingMessageSet`, kind `steering` | The message goes to the agent at once, while it works. |
| `chat/pendingMessageSet`, kind `queued` | The message waits in the AHP chat. When the active turn ends, it starts the next turn. |
| `chat/toolCallConfirmed` on an `approval:` call | It answers the tool approval, `approved` as allow or deny. |
| `chat/draftChanged` | It sets the session's shared draft (coalesced off the per-session action queue). |

The bridge follows each session as a front-end called `AHP`, so other front-ends show it among the session's clients. While an AHP client is active on a session (`session/activeClientSet`), the session's tool approvals wait for an answer in a window or in AHP. With no active client, they go to the agent's terminal, unless a Mako window holds them.

`createSession`, `disposeSession`, `createChat`, and `disposeChat` are refused. Manage sessions in Mako.

## Limits

- Input requests (`chat/inputRequested`), terminals, resources and changesets are not mapped yet.
- A text that the agent rewrites, rather than extends, keeps the first version in AHP.
- A turn that a client started ends empty if its message does not reach the log within 20 seconds of the agent going idle.
