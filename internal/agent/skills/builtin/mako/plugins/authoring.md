# Writing a Mako API v2 plugin

Call `list_blocks` on the Mako MCP server for this node’s `plugin_dir`.
A plugin lives in `<plugin_dir>/<id>/`. Use `mako plugins init <id> [dir]`
for a starter. Use lowercase letters, digits and inner hyphens for the ID
(up to 64 characters). Mako reserves IDs starting with `mako`.

## Manifest and entry point

This folder-scoped block displays the current branch and copies its name on tap.
Put the following two files in `branch-name/`.

```toml
# plugin.toml
id = "branch-name"
version = "0.1.0"
publisher = "local"
api = 2
entry = "main.js"
permissions = ["git:read"]

[[contributes.block]]
id = "branch"
title = "Branch"
slots = ["right", "bottom"]
scope = "folder"
```

```js
// main.js
export default {
  activate(mako) {
    mako.blocks.register("branch", {
      state: { branch: "" },
      subscribes(state, ctx) {
        return [{ topic: "git.changed", target: ctx.scopeKey, reload: true }];
      },
      async load(state, ctx) {
        const status = await ctx.git.status();
        state.branch = status.branch || "";
      },
      render(state, ui) {
        return ui.button(state.branch || "No branch", {
          disabled: !state.branch, onTap: ["copy"],
        });
      },
      on: {
        copy(state, ctx) {
          return ctx.window.copyText({ text: state.branch });
        },
      },
    });
  },
};
```

Grant the requested permissions in Settings ▸ Plugins or with
`mako plugins grant <id>`, then open the block from Settings or the palette.
The daemon reloads the folder after edits. Use `mako plugins inspect <id>`
or append `--json` to examine the plugin. For bundled development,
`MAKO_DEV_BUNDLED_PLUGINS=$PWD/internal/plugin/builtin` loads the bundle from disk.

## Blocks, gestures and scope

- Read snapshots in `load(state, ctx)`. `render(state, ui, ctx)` builds the tree from state and context metadata. Render cannot call the Host API. `console.*` writes buffered logs to the invocation’s effects envelope.
- Return subscriptions from `subscribes(state, ctx)` or supply a static array. The host reconciles them for the mounted instance. `onEvent(state, ctx, ev)` may update state from a delivered event. The default follow-up is a render. Use `reload: true` or call `ctx.reload()` for a fresh snapshot, including recovery from `ev.resync`. For periodic reads while shown, use `refresh: 60` or `refresh(state, ctx)` returning seconds (0 disables).
- A control with `onTap: ["open", id]` invokes `on.open(state, ctx, id)`. Read form fields from `ctx.values` by path or unique trailing key. Register a palette command with `mako.commands.register(id, (ctx, arg) => ...)` and a matching `[[contributes.command]]`.
- Use the current `GestureContext` for `ctx.window.openFile({ path, line })`, `ctx.window.openUrl({ url })` and other window requests. Authority expires with this invocation. Host methods marked `any` accept a local or peer gesture, `local` requires a local gesture, and `none` requires no gesture. Permission checks still apply.
- Blocks and settings support `global` (default), `space`, `project`, `session` and `folder` scope. `ctx.storage`, `ctx.settings`, `ctx.db` and `ctx.datafs` bind to `ctx.scopeKey`. In folder scope, `ctx.git` and `ctx.forge` resolve the repository. Use `ctx.view.standalone` to adapt a solo panel. A leading `ui.toolbar` with `chrome = "toolbar"` can replace its solo dock title. See [UI components](ui-components.md).
- Register locale catalogs with `mako.i18n.register({ en: { copy: "Copy" }, ko: { copy: "복사" } })` and use `ctx.t("copy")`. Keep stored keys and data locale-independent.

## Events and jobs

For plugin-wide session activity, add `sessions:read` to the manifest permissions and declare a route:

```toml
[[contributes.events]]
id = "activity"
topics = ["session.status"]
optional = true
wake = false
filter = { projects = ["/work/alpha", "/work/beta"] }
```

During activation register `mako.events.on("session.status", (ev, ctx) => ...)`.
Read `ev.payload` and routing fields such as `ev.session`. Enable an optional
route with `await mako.events.enable("activity", { filter: { projects: ["/work/alpha"] } })`.
For session events, `projects` matches `ev.project`, the session’s working folder path.
Runtime filters can only narrow the declaration. Inspect `(await mako.events.list()).subscriptions`
or call `mako.events.disable("activity")`. Required routes are always enabled.
A manifest can declare up to 32 routes. Missing topic permissions fail validation
even for optional routes.

Git and Forge mutations, agent asks and starts, submitted decisions and layout
proposals return `{ jobId }`. Track them with `mako.jobs.list({ kind })`,
`mako.jobs.get(jobId)` and `mako.jobs.cancel(jobId)`. Job events go to the live
origin block’s `onEvent` if it has one, otherwise to plugin listeners such as
`mako.events.on("job.completed", (ev, ctx) => ...)`. Job delivery is automatic.
Read `ev.payload.result.value` on completion and `ev.payload.error` on failure.
Pass an optional `tag` to correlate jobs. Keep Forge workflow `runId` as a string.
Git authentication uses `await ctx.git.authenticate({ username, password, save })`
from a local gesture and completes in that call.

Catch rejected host calls with `err instanceof mako.Error`. Branch on `err.code`
and `err.reason`, honor an optional `err.retryAfterMs` on rate limits, and use
`err.message` for display.

## Permissions, tools and settings

Request the permissions needed by the feature:

| Feature | Permission |
|---|---|
| Scoped KV, SQLite, replicated SQLite rows, private files | `storage`, `db`, `db:sync`, `fs:data`, respectively |
| Session snapshots, transcripts and events / send messages and start or stop agents | `sessions:read` / `sessions:write` |
| Read / write project files | `fs:project` / `fs:project:write` |
| Git or Forge reads / mutations | `git:read`, `forge:read` / `git:write`, `forge:write` |
| HTTPS fetch / keychain / layout proposals | `net:<host>` / `secrets` / `layout:write` |
| Decision model / one-shot agent questions | `decision` / `agents:ask` |

```toml
[[contributes.tool]]
id = "list_items"
description = "List matching items in this project"
scope = "project"
[contributes.tool.params]
query = { type = "string", description = "Filter by name" }

[contributes.settings]
mode = { type = "select", label = "View", options = ["list", "tree"], default = "list", scope = "project" }
```

Register the tool in `activate` with `mako.tools.register("list_items", async (args, ctx) => ...)`.
Return a JSON-serializable value. Parameter types are `string`, `number` and
`boolean`. Tool scopes are global, space, project and session. After a scoped
write, request a fresh read in open blocks with `mako.blocks.reload(blockId, ctx.scopeKey)`.
Agents can discover and run tools with `mako-plugin list`, `mako-plugin help <id> list_items`
and `mako-plugin call <id> list_items --query example`.

## WebAssembly

Set `entry = "plugin.wasm"` and build a WebAssembly Component for the
`plugin` world in `mako:plugin@2.0.0`. For Rust, follow
`examples/plugins/wasm-inspector` in a Mako checkout. It uses `wit-bindgen`
with `internal/plugin/hostapi/mako.wit`, exports the guest interface and returns
an effects envelope from callbacks. From the repository root:

```sh
rustup target add wasm32-wasip2
cd examples/plugins/wasm-inspector
make
wasm-tools component targets --world plugin ../../../internal/plugin/hostapi/mako.wit plugin.wasm
```

Install the component alongside its manifest. The v2 loader accepts only components.
<!-- mako-managed-skill -->
