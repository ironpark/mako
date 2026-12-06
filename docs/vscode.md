# Connect VS Code

VS Code can show the running Mako sessions in its Agent Sessions view. VS Code connects to the Agent Host Protocol (AHP) endpoint of makod as a remote agent host. [ahp.md](ahp.md) describes the endpoint and what a client can do with a session.

## Requirements

- VS Code 1.142 or later. Earlier versions offer AHP versions that makod does not speak, or read the agent from the session URI scheme instead of the session's `provider`.
- A makod with the AHP endpoint on. The steps below turn it on.
- To connect from another machine: SSH access to the makod machine, or a tailnet (a private network such as Tailscale) that holds both machines.

## Find the configuration directory

The configuration directory holds `config.json` and the token file `ahp-token` of a makod.

| makod | Configuration directory |
|---|---|
| Started with `MAKO_HOME` set | `$MAKO_HOME` |
| The Mako app or SSH daemon on macOS | `~/Library/Application Support/mako` |
| The Mako app or SSH daemon on Linux | `~/.config/mako` |

> **Upgrading from older versions:** Earlier releases launched SSH-managed `makod` instances under `~/.mako-ssh`. Current versions unify SSH and local daemons under the default configuration directory above. If an older `~/.mako-ssh` daemon is still running on a remote host, stop it there with `kill "$(cat ~/.mako-ssh/makod.lock)"` (where the `mako` CLI is installed, `MAKO_HOME=~/.mako-ssh mako daemon stop --kill-sessions` does the same) and copy any custom `config.json` settings to the default directory. Until then it can keep the mesh port from the daemon in use and show in the mesh as a node of its own that lets no one in; `mako nodes`, the daemon's log and the app's node list name such a daemon on the SSH host it runs on, and stop naming it within half a minute of it stopping.

## Connect from the same machine

1. Add an `ahp` section to `config.json` in the configuration directory:

   ```json
   "ahp": { "listen": "127.0.0.1:8787" }
   ```

2. Restart `makod` (`mako daemon restart`) so it reloads `config.json`. Running agent sessions stay alive under `mako-core` and reattach automatically.
3. Read the token from `ahp-token` in the configuration directory. When makod starts the endpoint for the first time, it writes this file.
4. Open the VS Code user file `settings.json` and add these entries. Use the token from step 3:

   ```json
   "chat.remoteAgentHostsEnabled": true,
   "chat.remoteAgentHosts": [
     { "address": "127.0.0.1:8787/ahp", "name": "mako", "connectionToken": "<token>" }
   ],
   "chat.workspaceRemoteAgentHosts": [
     { "address": "127.0.0.1:8787/ahp", "name": "mako", "connectionToken": "<token>" }
   ]
   ```

5. Open a folder in VS Code and trust it.
6. Start a session in Mako, or resume one. Open the Agent Sessions view in VS Code.

The Agents window reads `chat.remoteAgentHosts`. If a trusted folder is open, an editor window reads `chat.workspaceRemoteAgentHosts`. Put the same entry in both lists.

Include the `/ahp` path in the address, because makod serves the endpoint only there. To add the host from the VS Code UI instead, give the address `ws://127.0.0.1:8787/ahp?tkn=<token>`. VS Code takes the token from `tkn`.

## Connect from another machine

The examples below use port 8787. The makod machine is `studio`, and its tailnet address is `100.64.0.10`.

### Use an SSH tunnel

An SSH tunnel keeps the endpoint on loopback. If the machines are not on one tailnet, use this method.

1. On the makod machine, turn on the endpoint as in [Connect from the same machine](#connect-from-the-same-machine), steps 1 to 3.
2. On the VS Code machine, open the tunnel and keep it open:

   ```sh
   ssh -N -L 8787:127.0.0.1:8787 studio
   ```

3. On the VS Code machine, add the entries of step 4 above, with the token of the makod machine.

Use the same port number on both ends of the tunnel. makod refuses a request whose `Host` header names a port other than its own.

To keep the tunnel in your SSH configuration, add a host entry. Then run `ssh -N studio-ahp`:

```
Host studio-ahp
  HostName studio
  LocalForward 8787 127.0.0.1:8787
  ExitOnForwardFailure yes
  ServerAliveInterval 30
```

### Use a tailnet address

makod can listen on the tailnet address of its machine. Then VS Code connects with no tunnel.

The connection is `ws://`, so the token goes over the network without TLS. Use only a network that encrypts the traffic, such as a tailnet. Do not use a LAN address or a public address.

1. On the makod machine, find the tailnet address. With Tailscale, run `tailscale ip -4`.
2. Set the `ahp` section of `config.json` to that address and a fixed port, and set `allow_remote`. Do not use a common port such as `443`, `80`, or `22` (see the sandbox note below):

   ```json
   "ahp": { "listen": "100.64.0.10:8787", "allow_remote": true }
   ```

3. Restart makod, and read the token from `ahp-token`.
4. On the VS Code machine, add the entries of step 4 above, with the address `100.64.0.10:8787/ahp` and the token of the makod machine.

Give the IP address in VS Code, not a host name such as a MagicDNS name. makod refuses a `Host` header that names a host other than its listen address or loopback. This check keeps out DNS rebinding (a web page that points its own host name at your machine).

makod refuses `0.0.0.0`, `::`, and host names in `ahp.listen`. It listens only on the one address that you give. It also refuses port `0`, so give a fixed port.

If the address is not a private address or a tailnet address, makod logs a warning when it starts. Other networks can reach such an address, and the connection has no TLS.

Before makod starts, the tailnet must be up. If the address does not exist yet, makod logs `ahp: not served` and runs without the endpoint. Restart makod after the tailnet comes up.

When `allow_remote` is set, workspace sandboxes cannot connect to the endpoint port on any host. This rule blocks that port for all outbound connections of sandboxed agents. For example, with port `443`, a sandboxed agent cannot reach any HTTPS server. So do not use a port that agents need, such as `443` (HTTPS), `80` (HTTP), or `22` (SSH).

The workspace sandbox runs only on macOS, where Seatbelt enforces it. On other systems, makod refuses to start a sandboxed session.

## What VS Code shows

VS Code shows each running agent session of makod as a session of a remote agent host. The provider is the agent of the session, for example `claude` or `codex`. A session that stopped is not shown. Shell sessions are not shown. With `ahp.scope` set to `mesh`, VS Code also shows the sessions of the other Mako nodes that makod reaches.

[ahp.md](ahp.md#what-a-client-sees) tells how a Mako session maps to an AHP session, and which actions VS Code can do on it.

## Troubleshooting

To test the endpoint without VS Code, run this command on the machine that VS Code runs on. Use the address and the token from your `settings.json` entry:

```sh
curl -s -o /dev/null -w "%{http_code}\n" -H "Origin: vscode-file://vscode-app" "http://127.0.0.1:8787/ahp?tkn=<token>"
```

| Result | Cause |
|---|---|
| `426` | The endpoint accepted the address and the token. It wants a WebSocket upgrade, which VS Code sends. |
| `401` | The token is wrong. Read `ahp-token` on the makod machine again. |
| `403` with `invalid host` | The address names a host or a port that makod does not listen on. Look at the tunnel ports, or use the IP address instead of a host name. |
| `403` with `origin not allowed` | The request came from a web page whose origin is not in `ahp.origins`. |
| Connection refused | makod does not listen on that address. Look for `ahp: serving` or `ahp: not served` in the makod log. |

If the endpoint answers `426` but VS Code shows no sessions, do these steps:

1. Make sure that VS Code is 1.142 or later.
2. Make sure that an editor window has a trusted folder open. Otherwise it does not read `chat.workspaceRemoteAgentHosts`.
3. Make sure that a Mako agent session is running.
