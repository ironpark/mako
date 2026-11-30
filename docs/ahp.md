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
4. Connect the client to `ws://127.0.0.1:8787/ahp`. Authenticate using one of:
   - The `Authorization: Bearer <token>` HTTP header (recommended for native/CLI/editor clients).
   - WebSocket subprotocols `Sec-WebSocket-Protocol: ahp, ahp-bearer.<token>` for browser clients that cannot set custom headers (makod negotiates `ahp` and never echoes the token back).
   - The `?tkn=<token>` query parameter. VS Code sends the connection token of a remote agent host only in this parameter. Use it only for VS Code (see [Connect VS Code](#connect-vs-code)).

   Passing the token as a `?token=` query parameter is refused. makod does not log request URLs.

To rotate the token without restarting makod, atomically replace `ahp-token` with a new `0600` file (or use `ahp.RotateToken`); new WebSocket handshakes pick up the new token immediately.

makod also serves the endpoint on `ahp.sock` in its run directory, without a token. The socket has mode `0600`, so only its owner can connect. Workspace sandboxes (`internal/sandbox`) deny access to `ahp.sock`, `ahp-token`, and loopback TCP connections to the AHP listen port.

| Key | What it does |
|---|---|
| `ahp.listen` | A loopback `host:port` for the WebSocket endpoint. makod refuses any address (including resolved bind addresses and `Host` headers) that is not loopback. An empty value turns the endpoint off. |
| `ahp.origins` | Browser origins that can connect besides the endpoint's own. Each origin has an explicit scheme (`http://` or `https://`) and a `path.Match` pattern for `host:port`. For example: `https://app.example.com` or `http://localhost:*`. Requests without an `Origin` header are not checked. makod always allows `vscode-file://vscode-app`, the origin of a VS Code desktop window, because no web page can send it. |
| `ahp.scope` | Which sessions the endpoint mirrors: `"local"` (default) mirrors only this node's sessions; `"mesh"` mirrors sessions across every node the daemon reaches. |

To reach the endpoint from another machine, use an SSH tunnel or a tailnet. makod does not listen on a public interface.

## Connect VS Code

VS Code shows the mirrored sessions in its Agent Sessions view as a remote agent host. You need VS Code 1.142 or later. Earlier versions offer AHP versions that makod does not speak, or read the agent from the session URI scheme instead of the session's `provider`.

1. Turn on the endpoint as in [Turn it on](#turn-it-on).
2. In VS Code, set `chat.remoteAgentHostsEnabled` to `true`.
3. Add makod as a remote agent host. Include the `/ahp` path in the address, because makod serves the endpoint only there:

   ```json
   "chat.remoteAgentHosts": [
     { "address": "127.0.0.1:8787/ahp", "name": "mako", "connectionToken": "<token from ahp-token>" }
   ]
   ```

   The Agents window reads `chat.remoteAgentHosts`. An editor window reads `chat.workspaceRemoteAgentHosts`, with the same entries, and only in a trusted workspace. To add the host from the VS Code UI, give the address `ws://127.0.0.1:8787/ahp?tkn=<token>`. VS Code takes the token from `tkn`.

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
| The model of the session | One model for each agent, `session` (shown as "Session model"). It stands for the model that the Mako session runs. A client such as VS Code sends no message for an agent that lists no model. |

The conversation is the window of latest messages that `read_chat` gives. Older turns are not loaded.

## What a client can do

| AHP action | Effect in Mako |
|---|---|
| `chat/turnStarted` | The message goes to the session as a prompt (clearing the matching shared draft), typed as the composer types it. The next user message in the log becomes this turn. makod ignores the model that the message names, and the agent keeps the model of its session. |
| `chat/turnCancelled` | makod sends Escape to the agent. |
| `chat/pendingMessageSet`, kind `steering` | The message goes to the agent at once, while it works. |
| `chat/pendingMessageSet`, kind `queued` | The message waits in the AHP chat. When the active turn ends, it starts the next turn. |
| `chat/toolCallConfirmed` on an `approval:` call | It answers the tool approval, `approved` as allow or deny. |
| `chat/draftChanged` | It sets the session's shared draft (coalesced off the per-session action queue). |

The bridge follows each session as a front-end called `AHP`, so other front-ends show it among the session's clients. While an AHP client is active on a session (`session/activeClientSet`), the session's tool approvals wait for an answer in a window or in AHP. With no active client, they go to the agent's terminal, unless a Mako window holds them.

## Start a session from a client

A client can start a Mako session with `createSession`:

1. The client calls `resolveSessionConfig`. makod answers with no options, because the configuration of the agent in Mako applies.
2. The client calls `createSession` with a provider and a working directory. makod starts a Mako session of that agent in that folder, on the node of the endpoint. The working directory must be a `file:` URI of that machine.
3. makod mirrors the new session as the AHP session that the client named. The session is ready when the Mako session runs.
4. The first message of the session waits in the session's queue. makod types it when the agent shows its prompt.

The root state lists each agent that the node can start, so a client can start an agent that has no session yet. The shell is not listed.

`disposeSession`, `createChat`, and `disposeChat` are refused. Stop a session in Mako.

## Limits

- Input requests (`chat/inputRequested`), terminals, resources and changesets are not mapped yet.
- A text that the agent rewrites, rather than extends, keeps the first version in AHP.
- A turn that a client started ends empty if its message does not reach the log within 20 seconds of the agent going idle. For a session that a client started, the limit is 90 seconds, because its agent can take a while to show its prompt.
