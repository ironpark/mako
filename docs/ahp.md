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
   - The `?tkn=<token>` query parameter. VS Code sends the connection token of a remote agent host only in this parameter. Use it only for VS Code (see [Connect VS Code](vscode.md)).

   Passing the token as a `?token=` query parameter is refused. makod does not log request URLs.

To rotate the token without restarting makod, atomically replace `ahp-token` with a new `0600` file (or use `ahp.RotateToken`); new WebSocket handshakes pick up the new token immediately.

makod also serves the endpoint on `ahp.sock` in its run directory, without a token. The socket has mode `0600`, so only its owner can connect. Workspace sandboxes (`internal/sys/sandbox`) deny access to `ahp.sock`, `ahp-token`, and loopback TCP connections to the AHP listen port. With `ahp.allow_remote`, they also deny TCP connections to that port on every host. The workspace sandbox runs only on macOS (Seatbelt).

| Key | What it does |
|---|---|
| `ahp.listen` | A loopback `host:port` for the WebSocket endpoint. makod refuses any address (including resolved bind addresses and `Host` headers) that is not loopback, unless `ahp.allow_remote` is set. An empty value turns the endpoint off. |
| `ahp.allow_remote` | If `true`, `ahp.listen` can be one IP address of this machine that is not loopback, such as its tailnet address. makod still refuses `0.0.0.0`, `::`, and host names. `ahp.listen` must have a fixed port, not `0`. Workspace sandboxes cannot connect to that port on any host, so do not use a common port such as `443`, `80`, or `22`. A `Host` header must name that IP address or loopback. The token goes over the network without TLS, so use only a network that encrypts the traffic. makod logs a warning if the address is not a private address or a tailnet address. |
| `ahp.origins` | Browser origins that can connect besides the endpoint's own. Each origin has an explicit scheme (`http://` or `https://`) and a `path.Match` pattern for `host:port`. For example: `https://app.example.com` or `http://localhost:*`. Requests without an `Origin` header are not checked. makod always allows `vscode-file://vscode-app`, the origin of a VS Code desktop window, because no web page can send it. |
| `ahp.scope` | Which sessions the endpoint mirrors: `"local"` (default) mirrors only this node's sessions; `"mesh"` mirrors sessions across every node the daemon reaches. |
| `ahp.allow_create` | If `true`, clients can start sessions with `createSession` (see [Start a session from a client](#start-a-session-from-a-client)). The default is `false`. Each session that a client starts runs an agent process with your permissions. |

To reach the endpoint from another machine, use an SSH tunnel. On a tailnet, you can also set `ahp.allow_remote` and listen on the tailnet address. [vscode.md](vscode.md#connect-from-another-machine) gives the steps for both.

## Connect VS Code

VS Code 1.142 and later can show the mirrored sessions in the Agent Sessions view. [vscode.md](vscode.md) gives the steps, for the same machine and for another machine.

## What a client sees

Each running agent session in scope (`ahp.scope`) is mirrored as an AHP session.

| Mako | AHP |
|---|---|
| Session `<id>` | Session `ahp-session:/<id>`, with one chat `ahp-chat:/<id>`. The provider is the session's agent, as `claude` or `codex`. |
| Name or title | `title` |
| Project folder | `workingDirectories` and `project` |
| A user message and what follows it | A turn: the user message, then a markdown part for each reply text and a tool call for each call. |
| The agent at work (`working`, `compacting`, `waiting`) | The turn stays active. When the agent stops, the turn completes after any trailing chat flush. |
| A pending tool approval | A tool call `approval:<approval id>` that waits for confirmation. Window-only layout, meta prompt (`save_meta_prompt`), and structured question approvals remain in Mako and are not exposed as generic allow/deny calls. |
| A pending secret request (`request_secret`) | A tool call `secret:<approval id>` that is already running and has nothing to confirm. Its message names the secret and says to give or decline it in the Mako app. The request's prompt, environment variable, session metadata, and key are not sent. The call completes when the request is answered in Mako (successfully only when the secret was given) or withdrawn. An AHP client cannot give a secret, and makod refuses its answer. |
| The shared draft | The chat's `draft`, in both directions. |
| The session's queue | The chat's queued messages, in the order of the session host's prompt queue (`HostState.queue`). Each has the ID `queued:<id>` (where `<id>` is the prompt's ID in the host queue) and carries `_meta["dev.ironpark.mako/queued"] = "<id>"` so the bridge can match a turn promoted from that queued item back to its host prompt. The `queued:` prefix is owned by the session; clients must not invent `queued:` IDs for new messages. The queue holds the prompts that every front-end of the session queued (AHP clients, Mako windows, and the phone) and is distinct from an OMP RPC session's native steering/follow-up queue (`omp_queue_count`). The message of a turn that waits in the queue is in the turn, not in the queued messages. |
| The model of the session | One model for each agent, `session` (shown as "Session model"). It stands for the model that the Mako session runs. A client such as VS Code sends no message for an agent that lists no model. |

The conversation is the window of latest messages that `read_chat` gives. Older turns are not loaded.

## What a client can do

| AHP action | Effect in Mako |
|---|---|
| `chat/turnStarted` | The message goes to the session as a prompt (clearing the matching shared draft), typed as the composer types it. The next user message in the log becomes this turn. makod ignores the model that the message names, and the agent keeps the model of its session. |
| `chat/turnCancelled` | makod sends Escape to the agent. If the message of the turn still waits in the session's queue, makod takes it out of the queue instead, and the agent does not get it. |
| `chat/pendingMessageSet`, kind `steering` | The message goes to the agent at once, while it works. |
| `chat/pendingMessageSet`, kind `queued` | The message goes to the session host's prompt queue (`HostState.queue`), and the chat shows it from there under `queued:<id>` with `_meta["dev.ironpark.mako/queued"]`. If no turn is active and the chat has no other queued message, the message starts a turn at once instead. When the agent is at its prompt, the session types the first prompt of its queue, and a turn starts with it. Only undelivered prompts still in the host queue can be edited: editing a `queued:<id>` message cancels the original and queues the new text at the end of the queue, while edits to prompts already delivered or cancelled are discarded. If the host queue rejects an edited prompt, the bridge restores it to the chat under a `local:` ID (stripped of the session-owned `queued:` prefix); if an initial non-`queued:` enqueue is rejected, it is restored under its original ID. |
| `chat/pendingMessageRemoved`, kind `queued` | It takes the prompt out of the session's queue, whichever front-end queued it. |
| `chat/toolCallConfirmed` on an `approval:` call | It answers the tool approval, `approved` as allow or deny. |
| `chat/draftChanged` | It sets the session's shared draft (coalesced off the per-session action queue). |

An AHP client and the other front-ends of makod share each session: its conversation, its draft, its queue and its approvals ([Several front-ends](protocol.md#several-front-ends)).

When an AHP client becomes active on a session (`session/activeClientSet`), the bridge promotes its subscription to a front-end immediately, with no polling delay. Other front-ends show it by the names of those active clients, as `VS Code (AHP)`, or as `AHP` if the clients give no name, and the session's tool approvals wait for an answer in a window or in AHP. When the last active client disconnects (`session/activeClientRemoved`), the bridge switches back to observing the session immediately; other front-ends stop showing it, and its approval hold releases at once (without waiting out the usual approval grace) so approvals go to the agent's terminal unless a Mako window holds them.

## Start a session from a client

A client can start a Mako session with `createSession` when `ahp.allow_create` is `true`. Otherwise makod refuses `createSession` with an error that names `ahp.allow_create`.

1. The client calls `resolveSessionConfig`. makod answers with no options, because the configuration of the agent in Mako applies.
2. The client calls `createSession` with a provider and a working directory. makod starts a Mako session of that agent in that folder, on the node of the endpoint. The working directory must be a `file:` URI of a folder on that machine. On Windows, the folder must be on a drive, as `file:///C:/src`. makod refuses a UNC path.
3. makod mirrors the new session as the AHP session that the client named. The session is ready when the Mako session runs.
4. The first message of the session waits in the session's queue. makod types it when the agent shows its prompt. An agent that does not report its prompt gets the message when its output is quiet, as a new session gets its first prompt.

The root state lists the agents of the mirrored sessions. With `ahp.allow_create`, it also lists each agent that the node can start, so a client can start an agent that has no session yet. The shell is not listed. An agent that is in neither group leaves the list.

makod refuses a `createSession` with no working directory, or for an agent that the node cannot start. If a session does not start, the client sees the error. makod removes that session 30 seconds later, so the client can create it again.

Each connection can send up to 3 `createSession` requests in quick succession, and then 1 every 5 seconds. makod starts at most 2 sessions for clients at the same time, and refuses more until one has started.

`disposeSession`, `createChat`, and `disposeChat` are refused. Stop a session in Mako.

## Limits

- Input requests (`chat/inputRequested`), terminals, resources and changesets are not mapped yet.
- The session's queue keeps its own order. If a client reorders the chat's queued messages, the session's queue does not change and the bridge restores the chat's order to match the host queue.
- A text that the agent rewrites, rather than extends, keeps the first version in AHP.
- A turn that a client started—including a queued prompt that another front-end cancels before the agent takes it—ends empty if its message does not reach the log within up to 20 seconds of the agent going idle. For a session that a client started, the limit is 90 seconds, because its agent can take a while to show its prompt.
