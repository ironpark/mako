# Writing a mako plugin

A plugin adds to the mako window: blocks a window layout document places,
left sidebar pages, custom workspace tabs, commands in the palette, and
settings. It is a folder of a manifest, `plugin.toml`, and JavaScript or
WebAssembly (`.wasm`), run by the node's daemon in a sandbox of its
own; it reaches anything outside only through the Host API, and only as
far as the user allowed. The window draws what a plugin's blocks describe,
with its own components, in its own theme, inside a frame naming the
plugin. The wire format of the blocks is in
[protocol.md](protocol.md#plugin-blocks).

## Contents

- [A plugin's folder](#a-plugins-folder)
- [The manifest](#the-manifest)
- [The module](#the-module)
- [WebAssembly components](#webassembly-components)
- [Scopes](#scopes)
- [The UI vocabulary](#the-ui-vocabulary)
- [The Host API](#the-host-api)
- [Events and subscriptions](#transcripts-and-events)
- [Asynchronous jobs](#asynchronous-jobs)
- [Window and gesture authority](#window-intents)
- [Permissions](#permissions)
- [Limits](#limits)
- [Developing one](#developing-one)
- [Migrating from API v1 to API v2](#migrating-from-api-v1-to-api-v2)
- [Installing from a registry](#installing-from-a-registry)
- [Publishing](#publishing)
- [For mako's developers](#for-makos-developers)
- [Publishing the example to the default registry](#publishing-the-example-to-the-default-registry)

## A plugin's folder

In this version a plugin is a folder of the `plugins` folder beside the
daemon's `config.json` (`~/.config/mako/plugins/<id>/`, or
`$MAKO_HOME/plugins/<id>/`), named for the plugin's ID:

    plugins/
      ci-status/
        plugin.toml
        main.js          (or plugin.wasm for a WebAssembly plugin)
        lib/runs.js      (any .js file the entry imports)

The daemon reads the folder again whenever a file in it changes, as in
development (see [Developing one](#developing-one)). A folder is written
there by hand, or by the daemon installing a signed package from a
registry ([Installing](#installing-from-a-registry)); the daemon runs both
alike, and tells them apart by what it installed. First-party plugins
shipped inside mako itself (such as `mako-git`, which backs the built-in
`mako.git` panel; revision 46) are loaded from an embedded bundle using
the reserved `mako-` ID prefix and `publisher = "mako"`; their declared
permissions are granted automatically (while honoring user disablement)
and they cannot be uninstalled or replaced by registry packages.

[examples/plugins/ci-status](../examples/plugins/ci-status) is a complete
plugin: a block of a GitHub repository's latest Actions runs, kept in its
store for when GitHub cannot be reached, a command that runs the latest
failed one again, and its repository and token as settings. Copy it into
the plugins folder to try it.

## The manifest

```toml
id = "ci-status"          # the folder's name; lowercase letters, digits, hyphens
version = "0.1.0"         # major.minor.patch
publisher = "ironpark"
api = 2                   # Plugin API version
entry = "main.js"         # the entry module, relative to the folder
permissions = ["net:api.github.com", "storage", "sessions:read"]

[[contributes.block]]
id = "ci"                 # registered as plugin:ci-status/ci
title = "CI"
# icon = "activity"       # optional icon: icons/activity.svg of the folder, else the bundled Lucide one (used in sidebar switcher & custom tabs)
slots = ["right", "bottom"]   # left, right, top, bottom, sidebar, tab
# scope = "project"       # optional: global (default), space, project, session, or folder
# chrome = "auto"         # optional: "auto" (default) or "toolbar" (revision 46)

[[contributes.command]]
id = "rerun"
title = "Re-run the latest failed CI run"

[[contributes.tool]]      # optional MCP tool exposed to running agents as plugin_<id>_<tool>
id = "list_runs"
description = "Return the latest CI runs as JSON"
# scope = "project"       # optional: global (default), space, project, or session
[contributes.tool.params]
branch = { type = "string", description = "Filter by branch name" }

[contributes.settings]    # the settings page is made from this
repo = { type = "string", label = "Repository", description = "owner/name on GitHub", scope = "project" }
token = { type = "secret", label = "GitHub token" }
```

The manifest is read strictly: a key mako does not know, a value of the
wrong type, an ID or path out of its grammar, or an `api` other than 2 is
refused, and the plugin does not run, the reason shown in Settings ▸
Add-ons and in its blocks' places.

| Key | |
|---|---|
| `id` | Lowercase letters, digits and inner hyphens, at most 64; not starting with `mako` (`mako-` is reserved for bundled first-party plugins). It must be the folder's name. |
| `version` | `major.minor.patch`, with an optional `-pre` part. |
| `publisher` | As `id` (`"mako"` is reserved for bundled first-party plugins). |
| `api` | 2. |
| `entry` | A relative path to a `.js`, `.ts` or `.wasm` file in the folder (`.wasm` added in revision 49, up to 8 MiB): no `..`, no leading `/` or `./`, no backslash. |
| `permissions` | At most 16; see [Permissions](#permissions). |
| `contributes.block` | At most 16: `id` (lowercase letters, digits, hyphens, at most 32), `title` (at most 80 characters), optional `icon` (an icon name, revision 49; see [Icons](#icons)), `slots` (`left`, `right`, `top`, `bottom`, plus `sidebar` and `tab` in revision 49), optional `scope` (`global` default, `space`, `project`, `session`, or `folder`; see [Scopes](#scopes)), optional `chrome` (`"auto"` default, or `"toolbar"` so a leading `ui.toolbar` replaces the solo dock header title; revision 46), optional `hidden = true` (bundled first-party plugins only, omitting the block from catalogs when placed via a `mako.*` alias), and, for a block of the `sidebar` slot, optional `aside` (the `id` of another block of the plugin, one that declares the `right` slot and has the same `scope`, which the window shows beside the view; revision 71, see [Sidebar menu views](#sidebar-menu-views--custom-workspace-tabs-revision-49)). |
| `contributes.events` | Up to 32 plugin-wide subscriptions (`maxEvents`). Each has a unique `id`, nonempty `topics`, and optional `filter`, `wake` and `optional` fields. See [Transcripts and events](#transcripts-and-events). |
| `contributes.command` | At most 32: `id`, `title`, and `hidden`, for a bundled plugin's command the window runs itself, never listed in its palette (revision 57). A command's handler is `run(ctx, arg)`: `arg` is the text the window ran it with, `""` from the palette (revision 57). |
| `contributes.tool` | At most 16: `id`, `description` (at most 300 characters), optional `scope` (`global` default, `space`, `project`, or `session`; `folder` is not supported for tools), and optional `params` map (`[contributes.tool.params]` with `type` `string`/`number`/`boolean`, `description`, `required`, at most 16). Exposed to running agents via Mako's built-in MCP server as `plugin_<id>_<tool>`. |
| `contributes.settings` | At most 32, by key (lowercase letters, digits, `_`): `type` (`string`, `secret`, `boolean`, `number`, `select`), `label`, `description`, `options` (a select's, and only a select's), `default` (of the type; none for a secret), and optional `scope` (`global` default, `space`, `project`, `session`, or `folder`). A secret's value is kept in the system's keychain ([Secrets](#secrets)), at most 2 048 bytes. |

Titles, labels and options may not hold control characters or the Unicode
marks that reorder or hide text.

### Icons

A block's `icon` names a [bundled icon](../internal/app/gui/iconset/icons),
or one the plugin ships as `icons/<name>.svg` in its folder, which is used
over a bundled icon of the same name (revision 100). It is used wherever the
window shows the block's icon: its tab, its sidebar entry and its badge.
`window.openTab` may name any icon the plugin ships, one no block declares
included. An older mako, or a name that is neither, draws a plain square. The
`icon` of an element inside a block names bundled icons only.

`icon = "none"` leaves the icon out of the block's tab in a side panel and of its
header there, with no room kept for it.

The window draws the icon in one colour, its own for the place, and takes
only the shape from the file: whatever is opaque is drawn. **Leave the
background transparent**; an icon on a filled background is a solid square.

An icon is a small, plain SVG:

- The file's name is the icon's, at most 48 lowercase letters, digits and
  inner hyphens, then `.svg`. It and the folder `icons` are spelled exactly
  so on every system: neither `icons/Ring.svg` nor `Icons/ring.svg` is `ring`.
- At most 16 KiB each, and at most 32 icons and 64 KiB in all. Those that
  blocks declare are taken first.
- The root has the SVG `xmlns` and a `viewBox`, 1 to 65 536 wide and high.
- Only `<g>`, `<path>`, `<rect>`, `<circle>`, `<ellipse>`, `<line>`,
  `<polyline>` and `<polygon>` (and `<title>` and `<desc>`), nested at most
  16 deep. There is no `<use>`, `<defs>`, gradient, clip, mask, filter,
  image, text or style sheet.
- No `transform`, `style` or `stroke-dasharray` attribute. Colours are
  `none`, `currentColor`, `black`, `white` or `#hex`.
- No other attribute with a namespace prefix than `xmlns:xlink` and
  `xml:space`, such as those an editor adds, and none twice on an element.
- At most 1 000 path segments, and no coordinate or length more than 8 times
  the `viewBox`'s longer side. An arc's rotation is at most 360 either way,
  and `stroke-miterlimit` at most 100.

A drawing program's export often needs its transforms and styles flattened
into plain paths first, as [SVGO](https://svgo.dev) does. An icon that breaks
a rule is left out, with the reason in the plugin's log, and the plugin runs
without it; `mako plugins pack` refuses to sign a package that holds one.
Icons are not sent to the window until the user has allowed the plugin.

## The module

The entry module's default export is the plugin. `activate` runs when the
plugin starts, and registers what the manifest declares; registering a
block or command the manifest does not declare throws, and an `activate`
that throws stops the plugin.

```js
export default {
  activate(mako) {
    mako.blocks.register("ci", {
      state: { runs: [] },                       // JSON: kept while the plugin sleeps
      refresh: 60,                               // load again every 60 s while shown (at least 15)
      subscribes: [{ topic: "settings.changed", reload: true }],
      async load(s, ctx) {
        const { setting } = await ctx.settings.getSetting("repo");
        if (!setting?.text) {
          s.runs = [];
          return;
        }
        const res = await mako.http.fetch({ url: `https://api.github.com/repos/${setting.text}/actions/runs` });
        s.runs = JSON.parse(res.body).workflow_runs;
      },
      render: (s, ui) => ui.column([             // the state drawn; it may not call the Host API
        ui.text("Latest runs").weight("medium"),
        ui.list(s.runs, (r) => ui.row([ui.pill(r.conclusion, { tone: "danger" }), ui.text(r.name)],
          { key: r.id, onTap: ["open", r.id] })),
      ]),
      on: {                                      // what each message a node sends does
        open(s, ctx, id) {
          const run = s.runs.find((r) => r.id === id);
          if (run) return ctx.window.openUrl({ url: run.html_url });
        },
      },
    });
  },
};
```

The model is Elm's: a block's state lives in the plugin; `render(state,
ui)` returns a tree; a node's `onTap: [name, ...args]` sends `name` to the
block's `on`, which changes the state, and the block is drawn again after
every call (`load`, a message, a command). An input's, toggle's or
select's `onChange` sends its value last. Calls into the plugin run one at
a time.

A block reads data in `load(state, ctx)` and builds its UI in
`render(state, ui, ctx)`. Its `on[name](state, ctx, ...args)` handler
receives a `GestureContext`. Read the current form fields from `ctx.values`,
keyed by node path or unique trailing key. Request a new load of this
instance with `ctx.reload()`, show a notice with `ctx.toast(message)`, or
use `ctx.window` to open a URL, copy text or navigate.

Declare periodic reads with `refresh: seconds` or `refresh(state, ctx)`
returning seconds. Zero disables polling. While the block is shown, a positive
interval is bounded to 15 seconds through 24 hours. A periodic load that fails
is tried again at its next time.

Use a static array or `subscribes(state, ctx)` to declare the events the
current block needs. These declarations are reconciled as its state changes
and released on unmount. For example, a folder-scoped block with `git:read`
can return `[{ topic: "git.changed", target: ctx.scopeKey, reload: true }]`.
This acquires a repository watcher and reloads that instance after changes.
A mounted block route is independent of the plugin-wide manifest routes.

The default follow-up to `onEvent(state, ctx, ev)` is **render only**.
Updating state in the handler is enough to redraw the block. Set
`reload: true` on the subscription when every matching event needs a new
snapshot, or call `ctx.reload()` in the handler for a conditional read
(for example, on `ev.resync`).

Register commands with `mako.commands.register(id, (ctx, arg) => ...)` and
tools with `mako.tools.register(id, (args, ctx) => ...)`. Tools return a
JSON-serializable value or a promise of one.

## WebAssembly components

Set `api = 2` and `entry = "plugin.wasm"` for a WebAssembly Component
(up to 8 MiB). The loader accepts only the `plugin` world of
`mako:plugin@2.0.0`. Core Wasm module support has been removed. The daemon runs
WebAssembly plugins in-process via pure-Go Wasmtime (`wasmtime-pure-go`,
`CGO_ENABLED=0`) with the same sandbox invariants as JavaScript plugins:

- **Strict WASI sandbox**: stdout and stderr are discarded, zero host
  directories are preopened, zero host environment variables or arguments are
  passed, and no raw host sockets are exposed. Every external interaction goes
  through the permission-checked Host API.
- **Resource & CPU bounds**: linear memory is capped by Wasmtime's store
  limiter (64 MiB by default), CPU/wall execution time is bounded by epoch
  interruption within the plugin budget (5 s CPU / 30 s wall by default),
  and compiled artifacts are cached by SHA-256 checksum under
  `plugin-data/.compiled/<id>/` as `.cwasm` files for fast restarts.

Import the typed
host interfaces the component needs and export the `guest` interface.
The host supplies the scope and block instance to lifecycle calls.
`event` handles user gestures, including arguments and current form values.
`plugin-events` receives typed events. Guest calls return an effects envelope
with output, reloads, subscriptions, refresh and logs. The `plugin` world and
all record and result types are defined in [mako.wit](../internal/plugin/hostapi/mako.wit).

The Rust example builds a `cdylib`. It uses `wit-bindgen`. Its `wit_bindgen::generate!` selects
`world: "plugin"` and reads the repository’s WIT. It implements `Guest`
and uses `export!(Inspector)` to export `mako:plugin/guest@2.0.0`.
Build it from the repository root and check the resulting artifact against
the host contract before copying `plugin.toml` and `plugin.wasm` into the
plugins folder. See [Wasm Inspector](../examples/plugins/wasm-inspector).

```sh
rustup target add wasm32-wasip2
cd examples/plugins/wasm-inspector
make  # cargo build --target wasm32-wasip2 --release --locked, then copy plugin.wasm
wasm-tools validate plugin.wasm
wasm-tools component targets --world plugin ../../../internal/plugin/hostapi/mako.wit plugin.wasm
```

## Scopes

Protocol revision 42 introduces workspace scopes (extended with `folder` in
revision 46) so blocks, MCP tools, settings, and storage can be isolated per
workspace target rather than sharing one global instance:

| Scope | Canonical `scopeKey` | Isolated per |
|---|---|---|
| `global` (default) | `""` | The node as a whole. |
| `space` | `space:<spaceId>` | A workspace space. |
| `project` | `project:<projectId>` | A project (for example, one Kanban board per project). |
| `session` | `session:<sessionId>` | A single running agent or terminal session. |
| `folder` (rev 46) | `folder:<node>/<base64url-nopad(path)>` | A single folder (work tree or directory) on one node (`<node>` is `local` for the local node or a peer node ID). Supported on blocks and settings, not tools. |

Canonical scope IDs for `space`, `project`, and `session` must be 1 to 256 safe
ASCII identifier characters (`[A-Za-z0-9_][A-Za-z0-9._:/+-]{0,255}`, without
`..`); `folder` scope IDs (`<node>/<base64url-nopad(path)>`) may be up to 1 024
bytes. Invalid scope keys are refused everywhere.

### Manifest declarations

Declare `scope` on any block, tool, or setting in `plugin.toml` (omitting it
defaults to `"global"`):

- **`[[contributes.block]]` `scope`**: The daemon keeps a separate runtime
  instance `(blockId, scopeKey)` per active scope—independent state, rendered
  tree, refresh schedule, and sleep/restore persistence. Unwatched instances are
  cached up to an LRU cap of 16 per block; actively watched instances are never
  evicted.
- **`[[contributes.tool]]` `scope`**: Declares the scope boundary required when
  an agent calls `plugin_<id>_<tool>` over MCP.
- **`[contributes.settings]` `<key>.scope`**: Allows per-scope overrides on top
  of the global default. Non-secret overrides are stored under `@scoped` in
  `settings.json`; secret overrides are stored in the system keychain under
  `setting:<key>@<scopeKey>` and are never sent to front-ends. Reading a setting
  in a scope resolves `scoped override → global value → manifest default`;
  clearing an override (`""`) reverts that scope to the global value.

### JavaScript `ScopeContext` (`ctx`)

All callbacks with a context receive frozen scope information.
Tools receive a `ScopeContext`, and block lifecycle callbacks receive a
`BlockContext`. Block gesture handlers and commands receive a `GestureContext`
with window methods.

| Field / helper | Description |
|---|---|
| `ctx.scope` | `"global"`, `"space"`, `"project"`, `"session"`, or `"folder"`. |
| `ctx.scopeKey` | Canonical scope key (`""`, `"space:<id>"`, `"project:<id>"`, `"session:<id>"`, or `"folder:<node>/<b64path>"`). |
| `ctx.spaceId`, `ctx.spaceName` | Resolved space ID and human-readable name (when applicable). |
| `ctx.projectId`, `ctx.projectName` | Resolved project ID and human-readable name (when applicable). |
| `ctx.roots` | Read-only array of project root directories on this node (for `folder` scope, `[ctx.folder]`). |
| `ctx.folders` | For `folder` scope, the folders of the project the folder is in, on its node, when it has several; empty otherwise (revision 58). `ctx.window.showRepository({ folder })` has the source control tab show one of them instead. |
| `ctx.sessionId` | Resolved session ID (when applicable). |
| `ctx.node`, `ctx.folder` | Resolved node ID (or `"local"`) and absolute folder path for `folder`-scoped calls (revision 46). |
| `ctx.view` | Frozen `{ standalone: boolean }` (revision 46). `true` when every active viewer displays the block solo (AND across viewers) rather than as one tab of a multi-tab stack; re-renders automatically when the aggregate flips. Combine with `ui.split(..., { direction: "auto" })` to adapt layout to panel width. |
| `ctx.tab` | Frozen `{ key: string, params: object }` when rendering a custom workspace tab instance (revision 49), or `null` for non-tab blocks. |
| `ctx.storage` | Bound storage helper (`getItem(key)`, `setItem(key, value)`, `deleteItem(key)`, `listKeys(prefix?)`) auto-forwarding `{ scope: ctx.scopeKey }`. Scoped keys are isolated under `@scope/<scopeKey>/<key>` and share the plugin's storage quota; raw `@scope/` keys are refused. |
| `ctx.settings` | Bound settings helper (`getSetting(key)`, `listSettings()`) auto-forwarding `{ scope: ctx.scopeKey }`. |
| `ctx.db`, `ctx.datafs`, `ctx.agents` | Scoped helpers for SQLite (`query`, `exec`, `batch`, `stats`, `syncEnable`, `syncPut`, `syncDelete`), private files (`read`, `write`, `list`, `stat`, `mkdir`, `delete`, `move`, `stats`), and agent asks (`list`, `ask`). |
| `ctx.git`, `ctx.forge` | Scoped Git (`status`, `snapshot`, `scopedChanges`, `history`, `showCommit`, `run`, `authenticate`, `draftText`) and Forge (`branchStatus`, `pullRequestDetail`, `failedLogs`, and from revision 57 `list`, `view`, `run`, `diff`) helpers auto-filling `target` from `ctx.scopeKey` (or `{ node, path }`) (revision 46; `snapshot` in revision 95). |
| `ctx.values`, `ctx.reload()` | A block handler can read the current form values and reload its own instance. |
| `ctx.window`, `ctx.toast(message)` | A gesture can issue typed window requests or display a short notice. See [Window intents](#window-intents). |

Commands and tools read and write scoped data directly. After a write, use
`mako.blocks.reload(id, scopeKey)` to refresh an open block.

```js
mako.blocks.register("board", {
  state: { cards: [] },
  async load(s, ctx) {
    const stored = await ctx.storage.getItem("board:v1");
    s.cards = stored.found ? JSON.parse(stored.value).cards : [];
  },
  render(s, ui, ctx) {
    const title = ctx.projectName ? `Kanban · ${ctx.projectName}` : "Kanban";
    return ui.text(title, { weight: "semibold" });
  },
  on: {
    async addCard(s, ctx, title) {
      s.cards.push({ title });
      await ctx.storage.setItem("board:v1", JSON.stringify({ cards: s.cards }));
    },
  },
});

mako.tools.register("add_card", async (args, ctx) => {
  const item = await ctx.storage.getItem("board:v1");
  const cards = item.found ? JSON.parse(item.value).cards : [];
  cards.push({ title: args.title });
  await ctx.storage.setItem("board:v1", JSON.stringify({ cards }));
  mako.blocks.reload("board", ctx.scopeKey);
  return { project: ctx.projectName, count: cards.length };
});
```

See [examples/plugins/kanban](../examples/plugins/kanban) for a full
`project`-scoped block and MCP tool example, and
[examples/plugins/ci-status](../examples/plugins/ci-status) for a
`project`-scoped setting (`repo`) with global fallback.

### MCP tool strict scope boundaries

When a running agent calls a plugin MCP tool (`plugin_<id>_<tool>`), the daemon
derives `ScopeContext` **strictly from the calling agent's own session** (its
session ID, the project matching its working folder, and the space it is placed
in).

A session is placed in the space it, or a session that spawned it, was started in
or moved to; else in the space its project was moved to; else in the first space
with an owner rule for the project's repositories. A session none of these places
is listed in the default space, but is not placed there: its scope has no space,
unlike that of a session kept in the default space. `project` and `folder` scopes
get their space by the same rule, from the project or folder on.

Tool arguments can never override or specify another scope:

- A `project`-scoped tool called by an agent in Project A can only read or
  mutate Project A's block state and storage, and is refused if the session has
  no associated project.
- Likewise, `space`-scoped and `session`-scoped tools require a matching space
  or session ID on the calling session.
- A `global` tool always receives `scopeKey == ""` regardless of the caller's
  session or project.

### Sidebar menu views & custom workspace tabs (revision 49)

- **Left sidebar menu views (`slots = ["sidebar"]`)**: Declaring `"sidebar"` in
  a block's `slots` adds a navigation menu entry (`icon` + `title`) to the top
  of the left sidebar above Projects. When no active plugin contributes a
  `"sidebar"` block, nothing extra renders in the sidebar. Clicking a menu item
  activates that plugin block in the **central workspace content area** (full
  central width/height, with a back button, provenance badge, and optional
  lifted toolbar) while keeping the left sidebar's Projects and Agents lists
  visible. Clicking the active menu item again, selecting any project or
  session, or opening a tab returns the central area to the workspace panes.
  Sidebar menu views are also exposed in the Command Palette (*Open \<Block\>
  view*), and plugins with `sessions:read` can jump directly back into a live
  session tab in response to a user gesture via `ctx.window.openSession({ sessionId })`.
- **A sidebar view's aside (`aside = "<block id>"`, revision 71)**: A sidebar
  view can name a second block of its plugin to stand beside it: what the
  view's selection is about, say. While the view is open, the window's right
  panel (the layout node `details`) shows that block in place of what the
  panel holds, whose Files and Source Control are of a session the view is
  not showing; the panel keeps its width and its toggle, and closing the view
  gives it back as it was left. A window with no right panel, a Space window
  or a layout that has none, shows the aside in a column of the view instead,
  so a view may leave everything about its selection to its aside.

  ```toml
  [[contributes.block]]
  id = "map"
  title = "Agent Map"
  slots = ["sidebar"]
  aside = "inspector"

  [[contributes.block]]
  id = "inspector"
  title = "Agent Inspector"
  slots = ["right"]
  ```

  The two are blocks like any other, each with a state of its own. What they
  show together, a selection or a filter, is the plugin's to keep: in a
  variable of `activate`, which one block writes in a handler before
  `mako.blocks.reload("<the other>")` and the other reads in its `load`. See
  [examples/plugins/agent-map](../examples/plugins/agent-map).
- **Custom workspace tabs (`slots = ["tab"]`)**: Declaring `"tab"` allows a
  plugin block to open as a first-class workspace tab alongside sessions,
  editor files, and diff views. Multiple independent instances of the same tab
  block can be open at once, distinguished by `key` and optional string map `params`
  (delivered as `ctx.tab = { key, params }`). Open or close tabs in response to
  a user gesture with `ctx.window.openTab({ block, key, title?, icon?, params?,
  scope?, preview? })` / `ctx.window.closeTab({ block, key })` (or from the Command
  Palette via *Open \<Block\> tab*). Custom plugin tabs support preview tabs
  (double-click to keep), split panes, tab drag-and-drop, project grouping, and
  detached windows.

### Follow / Pin, empty-scope state, and settings UI

- **Follow vs. Pin (Desktop & Mobile)**: A scoped block follows the window's
  active space, project, session, or folder by default and automatically
  re-subscribes when you switch context. Click the scope chip in the block's
  header (or use *Pin scope ▸* in the header `⋯` / tab context menu) to
  **Pin** that block instance to a specific target (stored as `"scope"` in that
  layout node's `props`) or switch back to **Follow active**. On Android,
  tapping the scope chip in the block header opens a menu to switch targets on
  that computer.
- **Standalone panel chrome & toolbars (revision 46)**: When a plugin block is
  drawn inside a window layout, the layout provides one header row — either a
  dock header when solo (a bare panel block or a one-child stack) or a tab strip
  plus optional slim tools row when tabbed — with third-party provenance shown
  in the header accessory and tab. If the tree root's first child is a `row`
  with `variant: "toolbar"` (`ui.toolbar(...)`), the window lifts it into that
  header; setting `chrome = "toolbar"` on `[[contributes.block]]` lets the
  lifted toolbar replace the title text in the solo dock header. `ctx.view.standalone`
  reflects whether all active viewers of that `(block, scope)` instance display
  it solo (AND aggregation across viewers).
- **Swiping between options**: On a trackpad, two fingers across a block move
  to the option beside the one shown, as a click on it would. The options are
  a block's `ui.tabs`, or two or more text buttons side by side in its toolbar
  whose keys begin alike before a hyphen (`filter-all`, `filter-unread`), one
  of them `primary` and the others `ghost`. What scrolls across in the block
  keeps its scroll, and a swipe past the last option is left to the panel,
  which moves to its next tab.
- **Empty-scope behavior**: When a `space`, `project`, `session`, or `folder`
  block is in Follow mode and no matching target is currently active, the window
  (and Android app) does not open a block stream; instead it renders a native
  placeholder prompting you to select or pin a target.
- **Settings scope selector & CLI**: In **Settings ▸ Add-ons**, any plugin with
  scoped settings shows a scope selector (**Global default** plus available
  spaces or projects). Each setting shows whether it inherits the global
  default or overrides it for the selected scope, with a **Reset to default**
  action that clears the override. From a terminal, pass `--scope` to
  `mako plugins set`:

  ```bash
  mako plugins set ci-status repo owner/my-repo --scope project:my-proj
  # Clear the override so project:my-proj falls back to the global value:
  mako plugins set ci-status repo "" --scope project:my-proj
  ```

## The UI vocabulary

| Kind | Builder | |
|---|---|---|
| `column`, `row`, `stack` | `ui.column(children, opts)`, `ui.row(children, opts)`, `ui.toolbar(children, opts)`, `ui.stack(children, opts)` | Children one over another, side by side, or over each other. A child with `grow` shares the room left. Set `fill: true` on a root `column`, `row`, or `split` to skip outer auto-scroll and let inner `ui.scroll(..., { grow: 1 })` panes scroll independently. `row` supports `variant: "toolbar"` (`ui.toolbar`, revision 46): lifted into the window's panel chrome when it is the root's first child, or drawn as a compact inline toolbar elsewhere; and `variant: "segmented"` (revision 57): its controls, menus or buttons, joined into one, a frame around them all and a line between each two. A `row` with `onTap` is a row of a list; `size: "small"` sets it close, as a list of files is. |
| `card` | `ui.card(children, opts)` | A bordered surface container for grouping items (such as a Kanban card or summary tile); supports `variant` (`primary`, `secondary`, `outline`, `ghost`, `danger`, `soft`), plus an optional header when `text`, `icon`, or `badges` are set (revision 49). From revision 57, `variant: "section"` is a part of a panel, without a frame and inset as the panel's rows are (`size: "small"` for a heading, close to what it heads; `"large"` for more room), `variant: "dashed"` a dashed frame standing in for more than is shown, and `soft` with `size: "small"` a quiet strip. |
| `scroll` | `ui.scroll(children, opts)` | Scrollable container: `direction` (`vertical` default, or `horizontal`), `maxHeight` (px, up to 4000) for vertical scroll areas, and `variant: "follow"` to keep the scroll pinned to the end (revision 45). |
| `wrap` | `ui.wrap(children, opts)` | Flex-wrap container that flows children onto multiple lines with `gap`. |
| `grid` | `ui.grid(columns, children, opts)` | N-column grid (`columns` 1 to 6, `gap`). |
| `split` | `ui.split(first, second, opts)` | Resizable 2-pane split container: `direction` (`horizontal` default, `vertical`, or `auto` — horizontal at ≥ 640 px and vertical below, revision 46), `ratio` (0.1 to 0.9, default 0.5), `fill` when at root, and exactly 2 children. |
| `collapsible` | `ui.collapsible(title, children, opts)` | Disclosure/accordion section: `text` (title), `icon`, `tone`, `checked` (initially expanded), optional `onChange` (receives boolean), and nested children. |
| `breadcrumb` | `ui.breadcrumb(segments, opts)` | Clickable path trail (`options`: segment labels); `onChange` fires with the clicked segment's 0-based index as a decimal string (`"0"`, `"1"`, ...). |
| `tree` | `ui.tree(items, opts)` | Native hierarchical tree container holding `tree_item` children. |
| `tree_item` | `ui.treeItem(label, [children], opts)` | Hierarchical tree node inside `tree` or `tree_item`: `text` (primary label), `value` (optional secondary/meta text), `icon`, `tone`, `variant` (`badge` applies tone to icon only and renders `value` as a rounded badge, revision 45), `checked` (expanded/selected state), `check` (`"on"`, `"off"`, `"mixed"`, revision 46) with `onCheck` (fires `"on"` or `"off"`), `badges`, `contextMenu`/`contextArg`, `onTap`, optional `onChange` (boolean expand/collapse), `drag`, `dragGroup`, `onDrop`, `dropAccept`, and optional nested `tree_item` children. |
| `list` | `ui.list(items, (item, i) => node, opts)` | A column of rows; a row that sends a tap lights up under the pointer, as the window's lists do. |
| `table` | `ui.table(headers, rows, opts)` | Structured rows with optional header columns (`labels`); `variant` (`"compact"`, `"striped"`), `description`, and sortable headers via `onChange` + `value` (`"<Column>:asc"` / `"<Column>:desc"`). From revision 70, `rows` may be an array of `TableDataRow` objects (`{id, cells, tone?, badges?}`, up to 2 000 rows, ≤ 16 columns) rendered in a virtualized gutter-scrolled list; `onTap` fires with the clicked row's `id` and `contextMenu` forwards the row `id` as `contextArg`. |
| `text` | `ui.text(text, opts)` | `weight` (`medium`, `semibold`), `size` (`small`, `large`), `tone`, and `variant` (`"mono"`, `"caption"`, `"heading"`, revision 49). |
| `icon` | `ui.icon(name, opts)` | A [bundled icon](../internal/app/gui/iconset/icons)'s name; another is drawn as a square. |
| `pill` | `ui.pill(text, opts)` | A state in a word, on a wash of its tone; supports `icon` and `variant` (`soft`, `solid`, `outline`, revision 45). |
| `chip` | `ui.chip(text, opts)` | A name of the machine's kind: a hash, a branch, or a tag; supports `icon` and `variant` (`soft`, `solid`, `outline`, revision 45). |
| `button` | `ui.button(text, opts)` | `icon` beside the text (or empty `text` with `icon` for compact icon-only buttons); `size` (`small`, `large`); `variant` (`primary`, `secondary`, `outline`, `ghost`, `danger`); tone `accent` fills it, `danger` warns. From revision 57 a `primary` button with a `tone` (`accent`, `success`, `warning`, `danger`) takes the tone as its surface, and a `secondary` one a wash of it, its label and border in the tone; `weight` sets the label's. From revision 70, supports `shortcut` (e.g. `"mod+k"`), explicit `tooltip`, and outbound OS `dragFile`. |
| `input` | `ui.input(value, opts)` | `placeholder`, optional `icon`, `variant` (`"search"` with clear button, `"password"`, revision 49), `autoFocus`, and `debounceMs` (0..5000 ms client-side live `onChange` debounce, revision 70); `onChange` on leaving it (or debounced while typing when `debounceMs > 0`), `onSubmit` on Return. |
| `textarea` | `ui.textarea(value, opts)` | Multi-line text input; `placeholder`, `size` (`small`, `large`), `variant` (`"mono"`, revision 49), `autoFocus`, and `debounceMs` (revision 70); `onChange` on leaving it (or debounced while typing), `onSubmit` on shortcut. |
| `toggle` | `ui.toggle(checked, label, opts)` | `onChange` with `true` or `false`. |
| `select` | `ui.select(value, options, opts)` | `onChange` with the option. |
| `combobox` | `ui.combobox(value, options, opts)` | Searchable filterable dropdown (revision 70): up to 500 `options`, `placeholder`, `autoFocus`, `debounceMs`, `disabled`; filters options inline as the user types, fires `onChange` on selection (or debounced typing), and snaps to the best match with `onSubmit` on Return. |
| `tabs` | `ui.tabs(value, options, opts)` | Horizontal tab strip (`variant`: default segmented, `"pills"`, or `"underline"`, revision 49); `onChange` with the chosen option. `labels` (revision 57) are counts shown beside the options of an `"underline"` strip, by position, `""` for none: the option, and so what `onChange` sends, stays the same as its count changes. |
| `browser` | `{kind: "browser", url, height}` | Embeds an HTTP or HTTPS page in an isolated browser view. Set `height` from 160 to 1200 (default 420). Use `variant: "minimal"` for compact controls. |
| `markdown` | `ui.markdown(text, opts)` | Drawn as the window draws Markdown; optional `onLink` fires with the clicked link target. |
| `code` | `ui.code(text, language, opts)` | Monospaced with tree-sitter syntax highlighting by `language`, optional language header with copy button, and `maxHeight` scroll area (revision 49). |
| `progress` | `ui.progress(value, opts)` | From 0 to 1, `variant: "ring"` for a circular progress ring (revision 49), or `variant: "spinner"` with optional `text` for an indeterminate spinner (revision 45). |
| `divider` | `ui.divider(opts)` | A hairline. |
| `chart` | `ui.chart(type, series, opts)` | `type` `line`, `area`, `bar`, `stacked-bar`, `heatmap`, `sparkline` (1 to 4 series of up to 200 finite numbers, 600 in all; `heatmap` up to 16 series), or `donut` / `pie` (revision 44: 1 series of 1 to 16 non-negative values with matching `opts.labels`); `opts.caption` titles the chart. Supports `maxHeight`, `fill`/`grow`, and optional `onChange` firing with the clicked point or heatmap cell payload. A series's colour is its `tone`, or the theme's chart colours in order. |
| `graph` | `ui.graph(nodes, edges, opts)` | Declarative interactive node-edge graph canvas (revision 44): up to 120 nodes (`{id, label, group, tone, subtitle, weight}`) and 400 edges (`{from, to, label, tone, dashed}`), `value` for the focused/selected node ID, optional `maxHeight` (120 to 1200 px), `caption`, and `onChange` firing with the clicked node ID. |
| `canvas` | `ui.canvas(commands, opts)` | Sandboxed 2D vector canvas: up to 1 000 drawing commands (`{op: "roundRect" \| "circle" \| "line" \| "bezier" \| "text" \| "icon", x, y, w, h, r, x1, y1, x2, y2, cx1, cy1, cx2, cy2, strokeWidth, alpha, text, icon, size, tone, fillTone, strokeTone, hitId}`). Colours are strictly theme tokens (`muted`, `faint`, `accent`, `success`, `warning`, `danger`, `surface`, `surfaceAlt`, `border`, `text`, `ink` — raw hex/`rgb(...)` are rejected). Supports `width`, `height`, `maxHeight`, `fill`/`grow`, `pan`/`zoom` (default `true`), and `onChange` firing with the clicked `hitId`. |
| `timeline` | `ui.timeline(items, opts)` | Time-axis execution timeline: up to 64 lanes and 500 spans across either lane objects (`[{id, label, spans}]`) or flat spans (`[{id, lane, kind, label, subtitle, tone, startMs, endMs}]` with `endMs >= startMs`). Includes a time-axis ruler, zoom/pan/horizontal scroll, `maxHeight`, `fill`/`grow`, and `onChange` firing with the clicked span `id`. |
| `menu` | `ui.menu(face, items, opts)`, `ui.contextMenu(key, items, opts)` | Dropdown menu (`face` is a label string or `{text, icon}`, `variant`: `""`, `"ghost"`, or `"outline"`) or non-rendered context-menu declaration (`variant: "context"`, unique `key` across the tree; revision 46). Children must be `menu_item`, `divider`, or nested `menu` (max nesting depth 2). Sends no messages itself. |
| `menu_item` | `ui.menuItem(text, opts)` | Action entry inside a `menu` (revision 46): `text`, optional `icon`, `tone` (`"danger"`), `disabled`, `checked`, and `onTap`. When opened as a context menu, the opener's `contextArg` (or a `dag` row's `id`) is appended as the last argument to `onTap`. |
| `checkbox` | `ui.checkbox(state, label, opts)` | Tri-state checkbox (revision 46): `check` (`"on"`, `"off"`, `"mixed"`, or boolean), `text` label, `disabled`; `onChange` fires with `"on"` or `"off"`. From revision 57 a `tone` is the box's colour when checked, and `size: "small"` a row's own box. |
| `dialog` | `ui.dialog(title, children, opts)` | Modal dialog (revision 46): `text` title, optional `variant: "danger"`, children (body text, inputs, buttons). At most one per tree; `onChange` fires with `"dismiss"` on Escape or close, and form values ride with button taps. Third-party plugin dialogs display a `<plugin id> asks` footer. |
| `dag` | `ui.dag(rows, opts)` | Virtualized commit/DAG graph (revision 46): up to 1 000 data-driven `rows` (`{id, parents, text, detail?, meta?, badges?, tone?, strong?, icon?}`, ≤ 8 parents, ≤ 6 badges per row, unique `id` ≤ 64 chars, `text`/`detail` ≤ 320 chars, `meta` ≤ 128 chars), `value` (selected row ID), optional `contextMenu` (passes row `id` as `contextArg`), `maxHeight` (up to 4 000 px); `onChange` fires with the clicked row's `id`. From revision 57 a row's `metaBadges` (≤ 6) stand beside its `meta` on its second line, an icon alone a mark and a text without a variant a quiet note in its tone; and `ui.dag(rows, detail, opts)` takes up to 8 nodes as the detail of the row `value` selects, shown beneath that row with the graph's lines running on beside it. |
| `diff` | `ui.diff(lines, opts)` | Inline code diff viewer (revision 49): up to 2 000 `diffLines` (`{op: "+"|"-"|" "|"@", text, oldLine?, newLine?}`), optional `diffFrom`/`diffTo` header labels, `language`, `variant` (`"unified"` default, `"split"`), `maxHeight` (up to 4 000 px); optional `onChange` fires with the clicked line's 0-based index. |
| `alert` | `ui.alert(text, opts)` | Callout banner (revision 49): `text` title, optional `description` (or legacy `placeholder`) body, `icon`, `tone`, `variant` (`"soft"`, `"outline"`, `"solid"`), optional `onChange` (shows a dismiss button that fires `"dismiss"`), and optional child action controls. |
| `empty` | `ui.empty(title, opts)` | Centered empty-state placeholder (revision 49): `text` title, optional `description` (or legacy `placeholder`), `icon`, `tone`, and optional action children. |
| `stat` | `ui.stat(label, value, opts)` | Metric/KPI tile (revision 49): `text` label, `value`, optional `description` (or legacy `placeholder`) subtext/delta, `icon`, `tone`, `size` (`small`, `large`), `badges`, and optional `onTap`. |
| `radio` | `ui.radio(value, options, opts)` | Radio option group (revision 49): `value`, `options` (1 to 32), `direction` (`vertical` default, or `horizontal`), `disabled`; `onChange` fires with the chosen option. |
| `slider` | `ui.slider(value, opts)` | Numeric range slider (revision 49): `value` (numeric string), `min`, `max` (`min < max`), optional `step`, `text` label, `disabled`; `onChange` fires with the numeric value. |
| `kbd` | `ui.kbd(keys, opts)` | Keyboard shortcut keycap(s) (revision 49): `text` single key or `options` key sequence (up to 8). |
| `skeleton` | `ui.skeleton(opts)` | Shimmering loading placeholder (revision 49): `variant` (`"text"`, `"rect"`, `"circle"`), `size` (`small`, `large`), optional `maxHeight`. |
| `spacer` | `ui.spacer(opts)` | Flexible empty space inside a `row` or `column` (revision 49; defaults to `grow: 1`). |
| `log` | `ui.log(lines, opts)` | Virtualized rich-text log/output viewer (revision 70): up to 4 000 `LogLine` entries (`{id?, ts?, prefix?, text, tone?}`), optional `caption`, `description`, `variant: "follow"` (auto-scroll tail), `maxHeight`, `fill`; supports cross-line text selection & copy, local filter bar, and 1-click copy-all. |
| `kv` | `ui.kv(items, opts)` | Structured key-value metadata table (revision 70): up to 64 `KVItem` entries (`{key, value, tone?, icon?, mono?, copyable?}`), optional `text` title, `description`, and `variant` (`"compact"`, `"striped"`); truncating values show an overflow tooltip and `copyable` rows include a 1-click copy button. |

Options (`opts`, or the node's methods of the same names): `key`, `text`,
`tone`, `variant`, `weight`, `size`, `grow`, `gap`, `columns`, `ratio`, `fill`,
`icon`, `checked`, `value`, `disabled`, `badges` (up to 8 `{text, tone?, variant?, icon?}` trailing tags with `variant` in `soft`/`solid`/`outline`/`mono` and text ≤ 32 runes; `.badges([...])`),
`check` (`.check(state)`), `onCheck` (`.onCheck(name, ...args)`),
`contextMenu` (`.contextMenu(key, arg?)`), `contextArg` (at most 256 chars; `.contextArg(arg)`),
`tooltip` (explicit hover tooltip on any node, up to 512 runes; `.tooltip(text)`),
`description` (explicit secondary description on containers/feedback/views; `.description(text)`),
`autoFocus` (`.autoFocus(on?)` on `input`, `textarea`, `combobox`),
`shortcut` (`.shortcut(spec)` chord on `button`/`menu_item`, e.g. `"mod+k"`),
`debounceMs` (`.debounceMs(ms)` 0..5000 ms client-side `onChange` debounce on `input`, `textarea`, `combobox`),
`dragFile` (`.dragFile(path)` native OS outbound file drag on `tree_item`, `card`, `row`, `button`, `chip`, `pill`, `text`; clean absolute path, mutually exclusive with `drag`),
`rows`, `min`, `max`, `step`, `diffLines`, `diffFrom`, `diffTo`, `language`,
`onTap`, `onChange`, `onSubmit`, `onLink`, `drag`, `dragGroup`,
`onDrop`, `dropAccept`, `direction`, `maxHeight`, `width`, `height`, `pan`, `zoom`, `placeholder`, `caption`, and
a chart's or table's `labels`.

### Localization (`mako.i18n`, `ctx.locale`, `ctx.t`)

Plugins can localize block UIs, commands, and tool outputs using the built-in
`mako.i18n` helper and the front-end's active BCP-47 language tag (revision 44):

- **`mako.i18n.register(catalog)`**: Registers or merges locale catalogs keyed
  by BCP-47 tag (e.g. `{ en: { nav: { home: "Home" } }, ko: { nav: { home: "홈" } } }`).
  Both nested objects and flat dot-separated keys are supported and merged cleanly.
- **`mako.i18n.t(key, params?, locale?)`**: Looks up `key` with the fallback
  chain exact normalized tag (e.g. `ko-kr`) -> primary language subtag (`ko`)
  -> `en` -> `key` itself, and replaces `{name}` placeholders from `params`.
- **`ctx.locale` & `ctx.t(key, params?)`**: Every `ScopeContext` passed to
  block `load`/`render`, commands, and tools carries `ctx.locale` (defaulting
  to `"en"`) and a `ctx.t(key, params?)` helper bound to `ctx.locale`. When
  `locale` is omitted from `mako.i18n.t`, it uses the active context's locale.

**Drag and drop** (revisions 40–41): set `drag` (a non-empty payload string, up
to 256 bytes) on a container or display node to make it draggable, and
`onDrop: [name, ...args]` on any target node of the same block. Optionally tag a
draggable node with `dragGroup` (lowercase letters, digits, hyphens/underscores)
and restrict a drop target with `dropAccept: [...]` so only matching groups can
drop on it. When a dragged node is dropped on an accepting target, the block's
`on[name]` handler is called with `args` followed by the dragged node's `drag`
payload. Reorderable items that carry both `drag` and `onDrop` draw an accent
insertion bar when hovered, and on Android touch screens users can long-press a
draggable item and tap a highlighted target to drop it.

The chart is new in revision 33 of the protocol: a window or phone that
does not know a kind draws nothing in its place (the Android app, from
the release after 0.5.0, draws charts, and says it cannot show a kind it
does not know). A block that must read on older ones says what a chart
shows in text beside it too.

**Colours are tokens**: `tone` is `muted`, `faint`, `accent`, `success`,
`warning` or `danger`, which the theme in force gives a colour; a node has
no other colour. A tree is refused, and the block shows why, for a kind or
field not in the vocabulary, a raw colour, more than 2 000 nodes or 24
levels, two siblings of one key, or text with control or reordering
characters.

**Keys.** Give a list's rows a `key` (a string or number, without `/` or
`#`): a node's id is its path by keys, so a row that moves is moved, not
redrawn, and a message's node is the one the user saw.

An agent can show a block of this vocabulary without writing a plugin:
the `show_ui` tool takes a tree in the very JSON a render returns
([agent-mcp.md](agent-mcp.md#ui-of-your-own)), and the user's actions on
it come back to the agent as messages.

## The Host API

The table lists the host method names used on the wire. Host methods take a
request object and return a promise. In JavaScript, `mako.events`, `mako.jobs`
and `mako.decision` replace their raw wire methods with SDK helpers such as
`mako.events.enable(id, opts)`, `mako.jobs.get(jobId)` and
`mako.decision.submit(req, opts)`.

A rejected host call throws `mako.Error` (`MakoError`). Its `code` is a stable error category,
`reason` gives a more specific reason, and `retryAfterMs` can indicate how
long to wait after a rate limit. The human-readable `message` can be shown
to the user. See the [v2 schema](../proto/mako/plugin/v2) and the
[TypeScript declarations](../internal/plugin/hostapi/mako.d.ts).

For example, handle `err instanceof mako.Error && err.code === "rate-limited"`
by deferring the next request for at least `err.retryAfterMs` when supplied.
Branch on the stable code, then a known `reason` if needed. Reasons are
open-ended, so allow a fallback. Wasm imports return the corresponding
typed `host-error` record.

| Host method | Permission | Description |
|---|---|---|
| `log.write({level, message})` | none | A line in the daemon's log, under the plugin's name; 120 lines a minute. |
| `settings.getSetting({key, scope})` | none | `{setting: {key, type, text, flag, number, set}}`: the scoped override (when `scope` is set), else the global value, else the default. |
| `settings.listSettings({scope})` | none | Every setting, resolved for `scope` (or global when omitted). |
| `storage.getItem({key, scope})` | `storage` | `{found, value}` in global or scoped storage. |
| `storage.setItem({key, value, scope})` | `storage` | `{used, quota}`; refused over the shared quota. |
| `storage.deleteItem({key, scope})` | `storage` | `{found}`. |
| `storage.listKeys({prefix, scope})` | `storage` | `{keys}`, sorted, within that scope. |
| `sessions.listSessions()` | `sessions:read` | This node's sessions: `id`, `name`, `agent`, `project`, `state`, `status`, `nodeId`, `parentSessionId`, `parentNodeId`, `branch`, `profile`, `approvalTool`, `startedAt`, `lastActivityAt`. |
| `sessions.getSession({id})` | `sessions:read` | `{found, session}`. |
| `sessions.readTranscript({sessionId, before, limit})` | `sessions:read` | A page of a session's conversation, as its agent logged it: `{supported, messages, before, truncated}`, the latest messages, or those before the cursor `before` a page gave; see [Transcripts and events](#transcripts-and-events). |
| `mesh.listNodes()` | `sessions:read` | `{nodes}`: this node and known mesh peers (`id`, `name`, `os`, `arch`, `link`, `self`, `trusted`, `projects`). |
| `mesh.listSessions()` | `sessions:read` | `{sessions}`: sessions across this node and reachable trusted peers. |
| `http.fetch({url, method, headers, body})` | `net:<host>` | `{status, headers, body}`; see [Permissions](#permissions). |
| `db.query({sql, paramsJson, scope})` | `db` | `{columns, rowsJson, truncated}`: read-only SQLite query (`SELECT`/`WITH`/`EXPLAIN`, FTS5/JSON1 supported); `ctx.db.query(sql, params)` returns `{columns, rows, truncated}` as row objects. |
| `db.exec({sql, paramsJson, scope})` | `db` | `{rowsAffected, lastInsertId}`: single DML or DDL statement against the scoped SQLite database, or `VACUUM`. Refused are `TEMP` tables, `ATTACH`, `PRAGMA`, triggers, transactions, writes to mako's `_mako_sync*` tables, and what would grow the plugin's databases over their quota. At the quota `DELETE`, `DROP` and `VACUUM` still run, and what they free can be used again at once. |
| `db.batch({statements, scope})` | `db` | `{results}`: up to 64 DML/DDL statements run atomically in one transaction, each as `db.exec` allows but for `VACUUM`. |
| `db.stats({scope})` | `db` | `{usedBytes, quotaBytes, syncTables}`: total plugin SQLite disk usage, quota, and synced tables in that scope. |
| `db.syncEnable({table, scope})` | `db:sync` | `{table}`: registers a row-level CRDT synced table `(id, doc, updated_at, deleted)` replicated across mutually trusted peers. |
| `db.syncPut({table, id, docJson, scope})` | `db:sync` | `{updatedAt}`: stamps a JSON document row with the node's HLC clock, updates SQLite, and schedules P2P replication. |
| `db.syncDelete({table, id, scope})` | `db:sync` | `{deleted}`: writes a CRDT tombstone for a synced row and replicates the deletion to paired peers. |
| `datafs.readData({path, offset, length, scope})` | `fs:data` | `{found, text, data, size, eof, binary, modifiedMs}`: reads a regular file from the plugin's private per-scope directory (`plugin-data/<id>/files/`). |
| `datafs.writeData({path, text, data, makeDirs, scope})` | `fs:data` | `{size, usedBytes, quotaBytes}`: atomically writes a regular file inside the plugin's private data directory (up to 4 MiB per file, 64 MiB plugin quota). |
| `datafs.listData({path, recursive, scope})` | `fs:data` | `{entries, truncated}`: lists files and folders (optionally recursively) inside the plugin's private data directory. |
| `datafs.statData({path, scope})` | `fs:data` | `{found, dir, size, modifiedMs}`: returns metadata for a file or folder inside the plugin's private data directory. |
| `datafs.mkdirData({path, scope})` | `fs:data` | Creates a folder (and parents) inside the plugin's private data directory. |
| `datafs.deleteData({path, recursive, scope})` | `fs:data` | `{deleted}`: removes a file or folder (`recursive: true` for non-empty folders) inside the plugin's private data directory. |
| `datafs.moveData({fromPath, toPath, makeDirs, scope})` | `fs:data` | Renames or moves a file or folder within the same scope of the plugin's private data directory. |
| `datafs.dataStats({scope})` | `fs:data` | `{usedBytes, quotaBytes, fileCount}`: returns total bytes and file count across the plugin's private data directory. |
| `jobs.listJobs({kind, status})` | none | Lists this plugin’s jobs. Optionally filter by `kind` or `status`. The SDK helper is `mako.jobs.list(filter)`. |
| `jobs.getJob({jobId})` | none | Returns `{ job }` for a job ID. The SDK helper is `mako.jobs.get(jobId)`. |
| `jobs.cancelJob({jobId})` | none | Cancels an active job and returns `{ job }`. The SDK helper is `mako.jobs.cancel(jobId)`. |
| `events.enableSubscription({id, filter})` | none | Enables a declared subscription, optionally narrowing its filter. Use `mako.events.enable(id, { filter })`. |
| `events.disableSubscription({id})` | none | Disables the named subscription. Use `mako.events.disable(id)`. |
| `events.listSubscriptions()` | none | Returns `{ subscriptions }` with declared topics, filters and enabled state. Use `mako.events.list()`. |
| `git.status({target, base, fresh})` | `git:read` | `{root, node, branch, notRepo, files, upstream, ahead, behind, branches, remoteBranches, stashes, operation, worktree, base, defaultBranch}`: reads a work tree's changes, branches, stashes, in-progress operation, and session worktree (revision 46). `defaultBranch` is the default branch of the upstream's remote, or of `origin`, as its `HEAD` names it, empty when the clone does not know it (revision 58). Set `fresh: true` to bypass the cached snapshot. |
| `git.snapshot({target, base, fresh, includeHistory, historyMax, historyKnown, diffScope, scopeBase, sessionId, checkpoint, includeBranchCommits, branchCommitsMax})` | `git:read` | `{status, statusError, history, historyError, scoped, scopedError, branchCommits, branchCommitsError}`: bundles status with optional history, scoped changes (`"latest-turn"` or `"branch"`), or branch commits into one host/peer/SSH round-trip with independent per-section errors and cache reuse (revision 95). |
| `git.scopedChanges({target, diffScope, base, sessionId, checkpoint, fresh})` | `git:read` | `{root, branch, diffScope, files, resolvedBase, checkpoint, checkpointTime, scopeWarning, disabledReason, hasTurnCheckpoint, upstream, ahead, behind, onBaseBranch}`: reads changed files in a read-only diff scope (`"latest-turn"` or `"branch"`, revision 66). |
| `git.history({target, max, known, base})` | `git:read` | `{commits, current, more, fingerprint, unchanged, resolvedBase, onBaseBranch, disabledReason}`: lists up to 500 recent commits, skipping `commits` when `fingerprint` matches `known` (revision 46); setting `base` (`"auto"` or a ref) lists `--first-parent <merge-base>..HEAD` commits on the current branch (revision 64). |
| `git.showCommit({target, hash})` | `git:read` | `{commit, email, body, files}`: reads one commit's metadata, body, and changed files (revision 46). |
| `git.run({target, op, commitMessage, paths, amend, branch, commit, stash, rebase, force, gitTag, worktree, branches, tag, stashMessage, tagAnnotation})` | `git:write` | Runs a Git mutation in response to a gesture and returns `{ jobId }`. Pass `commitMessage` for a commit, `stashMessage` for a stash, or `gitTag` and `tagAnnotation` for a Git tag. Use `tag` for plugin job correlation. The completed result contains `output`. |
| `git.authenticate({target, username, password, save})` | `git:write` | Validates credentials against the target repository’s HTTPS remote. Requires a local gesture. |
| `git.draftText({target, kind, base, paths, amend})` | `git:read` | `{title, body, model, available, error, resolvedBase}`: runs only in answer to a local user gesture; drafts a commit message (`kind: "commit"`, matching optional `paths` and `amend`) or pull request title and description (`kind: "pr"`, optional `base` branch, returning `resolvedBase`) from hardened bounded diffs on the target node using this node's configured lightweight text model (revision 65). |
| `forge.branchStatus({target, branch})` | `forge:read` | Returns the provider, pull requests and CI status for a branch. Workflow run IDs are strings. `prState` and `review` use SDK enum values such as `open` and `changes-requested`. |
| `forge.pullRequestDetail({target, number})` | `forge:read` | `{forge, number, title, state, url, head, base, headOid, checks, body, checkItems, comments, viewer}`: reads a pull request's checks (`name`, `workflow`, `status`, `conclusion`, `url`) and its conversation comments, reviews, and line comments (`author`, `body`, `time`, `review`, `path`, `line`, `association`, `bot`), oldest first. `association` is the author's tie to the repository as the forge tells it (`OWNER`, `MEMBER`, `COLLABORATOR`, `CONTRIBUTOR`, `NONE`, and so on; empty when the forge does not say), `bot` is true for an app or bot account, and `author` is empty for a deleted account. `viewer` is the login the node reads the forge as, empty when unknown. Only the latest 300 comments come, each cut at 8 KiB, and no more than 256 KiB in all. Number 0 reads the branch's pull request. |
| `forge.failedLogs({target, runId, maxLines})` | `forge:read` | Reads the trailing log lines of failed steps for a string `runId`, up to 400 lines. Returns `logs`, `truncated`, `workflow`, `head` and `url`. |
| `forge.list({target, kind, state, branch, max, current})` | `forge:read` | Lists recent pull requests, issues or workflow runs. Returns `{ forge, ops, items }`. Use a run’s string `runId` when reading or acting on that run. |
| `forge.view({target, kind, number, noFiles, runId})` | `forge:read` | Returns one pull request, issue or workflow run with its comments, changed files and checks. Set `noFiles` to omit file details. File view states are `viewed`, `unviewed` and `dismissed`. |
| `forge.run({target, op, tag})` | `forge:write` | Runs a forge mutation in response to a gesture and returns `{ jobId }`. Pass a typed operation such as `op: { kind: "pr-create", value: { title, body, base } }`. The completed result can carry `output`, `number` and `runId`. |
| `forge.diff({target, number, max})` | `forge:read` | `{diff, truncated}`: reads pull request `number`'s change whole, as a unified diff, at most `max` bytes (default 256 KiB, at most 1 MiB), cut at a file's or hunk's start where one falls; it counts with `forge.list` and `forge.view` (revision 58). |
| `messages.sendMessage({sessionId, text, noYolo, allowYolo})` | `sessions:write` | `{id}`: leaves a message for a session's agent, headed as the plugin's; see [Agents](#agents). |
| `messages.startAgent({agent, profile, project, root, prompt, name, parentSessionId, noYolo, expectedBranch, tag})` | `sessions:write` | Starts an agent in a project folder after approval and returns `{ jobId }`. The completed result contains `sessionId`. |
| `messages.stopAgent({sessionId})` | `sessions:write` | Stops an agent the plugin started. |
| `files.readFile({path, project, root, offset, length})` | `fs:project` | `{text, data, size, eof, binary}`: a file of a project's folder, or a piece of it, 1 MiB at most. |
| `files.listProjects()` | `fs:project` | `{projects}`: the projects this node knows, each `{id, name, roots}`, its folders on this node. See [Project files](#project-files). |
| `files.listDir({project, root, path})` | `fs:project` | `{entries, truncated}`: a folder's entries, `{name, dir, link, size}`, 2 000 at most. |
| `files.writeFile({project, root, path, data, text, makeDirs})` | `fs:project:write` | `{size}`: writes a file whole, atomically. |
| `secrets.getSecret({name})` | `secrets` | `{found, value}`: a secret the plugin kept. See [Secrets](#secrets). |
| `secrets.setSecret({name, value})` | `secrets` | Keeps it, in place of one of its name. |
| `secrets.deleteSecret({name})` | `secrets` | `{found}`. |
| `secrets.listSecrets()` | `secrets` | `{names}`, sorted; never the values. |
| `layout.patchLayout({ops, document, ifRev, tag})` | `layout:write` | Proposes a window layout change and returns `{ jobId }`. The completed result contains the document and revision. See [The layout](#the-layout). |
| `decision.status()` | `decision` | `{available, provider, model}`: reports whether this node has a decision model configured (never exposes API keys). See [Decision model & Agent questions](#decision-and-agent-asks). |
| `decision.evaluate({requestJson, timeoutMs})` | `decision` | `{responseJson, provider, model, elapsedMs}`: synchronously evaluates typed decision questions (`choice`, `score`, `noul`), up to 20 s, 256 KiB and 32 questions. Prelude exposes `mako.decision.evaluate(req, opts)`, `tryEvaluate`, `score`, `choice`, and `yes`. |
| `decision.submit({requestJson, timeoutMs, tag})` | `decision` | Submits decision questions for asynchronous evaluation and returns `{ jobId }`. The completed result contains `responseJson` and `elapsedMs`. |
| `agents.listAgents()` | `agents:ask` | `{agents}`: lists this node's agents and profiles with `installed`, `askable`, `reason`, and `alwaysAllowed`. Prelude exposes `mako.agents.list()`. |
| `agents.askAgent({agent, profile, project, root, prompt, format, jsonSchema, timeoutMs, title, tag, checkout})` | `agents:ask` | Submits a one-shot question to an agent and returns `{ jobId }`. On completion, read `output`, `truncated` and `elapsedMs` from `job.result.value`. The SDK also exposes `mako.agents.ask` and `ctx.agents.ask`. |
| `window.openUrl({url})` | none | Opens an HTTP or HTTPS link. |
| `window.toast({message})` | none | Displays a short notice. The SDK convenience method is `ctx.toast(message)`. |
| `window.copyText({text})` | none | Copies UTF-8 text to the clipboard. |
| `window.openDiff({node, folder, repo, path, from, status, added, removed, binary, commit, base, preview, pull, diffScope, checkpoint, sessionId})` | none | Opens a diff for a file, commit or pull request. |
| `window.searchDiff({node, folder, repo, diffScope, base, commit, checkpoint, sessionId})` | none | Opens search in the selected diff scope. |
| `window.openFile({node, path, line})` | none | Opens a file in the editor, optionally at a line. |
| `window.openForge({node, folder, kind, number, runId})` | none | Shows a pull request or workflow runs in the source control tab. |
| `window.showRepository({node, folder})` | none | Shows a project folder in the source control tab. |
| `window.createPullRequest({node, folder})` | none | Opens the new pull request dialog for a repository. |
| `window.openTab({block, key, title, icon, params, scope, preview})` | none | Opens or focuses a custom plugin tab by block and key. Pass optional string parameters in `params`. |
| `window.closeTab({block, key})` | none | Closes the custom plugin tab named by block and key. |
| `window.openSession({sessionId, node})` | `sessions:read` | Opens a session on the specified node. |
| `window.newSession({node, folder, prompt, worktree, branch, base, start, pull})` | none | Opens a new session dialog with the requested folder and optional starting prompt. |
| `window.draftMessage({text})` | `sessions:write` | Puts text in the session’s message box for the user to send. |

### Transcripts and events

`sessions.readTranscript` reads a running session of this node's: never
another node's, which the node lists but which is not its to read. A
page holds the latest `limit` messages (20 if 0, at most 50), oldest
first, each `{role, text, tool, detail, result, kind, error, pending}`;
`before` is the cursor of the page before it, `""` once the
conversation's start is reached. A cursor names the end of the log the
first page read up to, so that paging on while the agent writes neither
skips nor repeats a message. A message's text is cut at 8 KiB, a call's
input at 1 KiB and its result at 2 KiB, a page at 256 KiB, and
`truncated` says so; 30 pages a minute.

Declare plugin-wide routes in `plugin.toml`. Each `topics` entry is an exact
topic or a namespace wildcard such as `session.*`. The manifest parser expands
each entry and fails before activation for unknown topics or missing topic
permissions, including on optional declarations. Session topics require
`sessions:read`, `git.changed` requires `git:read`, `db.synced` requires
`db:sync`, and `settings.changed` needs no additional permission.

```toml
[[contributes.events]]
id = "activity"
topics = ["session.status"]
filter = { projects = ["/work/alpha", "/work/beta"] }
wake = true
optional = true
```

The default route is enabled and does not wake a sleeping plugin. Set `wake`
to allow matching events to wake it. Set `optional` to start disabled and
allow the plugin to enable or disable the route by ID. The host persists
optional choices and their filters across runtime restarts.

Filters match envelope fields (`scopes`, `nodes`, `projects`, `sessions`,
`path_globs` in TOML or `pathGlobs` in JS). Populated fields combine with
AND, values within a field with OR. For session events, `projects` matches
`ev.project`, the session’s working folder path. Runtime filters must stay within the
manifest: omitted or empty fields inherit the declaration, populated fields
may select a subset of its values or constrain a previously unrestricted
field. For declared globs, select literal members of the declared list.
A request that broadens a declared field fails with `invalid-argument`.

```js
export default {
  async activate(mako) {
    mako.events.on("session.status", (ev) => {
      console.info(ev.session, ev.payload.status);
    });
    await mako.events.enable("activity", { filter: { projects: ["/work/alpha"] } });
  },
};
```

`mako.events.on(topic, handler)` registers a listener and returns a function
that removes it. `mako.events.list()` returns `{ subscriptions }` with the
effective filter and enabled state of each declaration. Use
`mako.events.disable("activity")` to stop an optional route. Required
declarations cannot be toggled.

Plugin-wide events enter through one batch callback, `pluginEvents`
(`plugin-events` in WIT). The JS SDK dispatches each batch member to matching
listeners as `(ev, ctx)`. Each event has a `topic`, typed `payload` and
routing fields such as `scope`, `session`, `project` and `subscriptionId`.

| Delivery class | Topics | Handling |
|---|---|---|
| `guaranteed` | `job.completed`, `job.failed` | Terminal outcomes are retained for delivery while the plugin remains authorized. Keep handling idempotent. |
| `ordered` | `job.started`, session lifecycle, turn, approval and message events | Preserve order within an entity. A bounded queue can lose changes when full or while a non-waking route sleeps. |
| `merged` | `session.status`, `git.changed`, `db.synced`, `settings.changed` | Pending changes with the same coalescing key can arrive together, such as changed paths for one repository. |

When `resync` is true, re-read the authoritative snapshot even if the
payload looks ordinary. Queue overflow and watcher recovery can both produce
this signal. A block can call `ctx.reload()` to use its existing snapshot loader.

| Topic | Payload |
|---|---|
| `session.started`, `session.ended`, `session.slept` | The session. |
| `session.status` | Current and previous status. The session ID is in `ev.session`. |
| `session.turnCompleted`, `session.approvalRequested` | The turn ID, or the approval ID and tool. |
| `session.message` | Sender, recipient, and message text. |
| `git.changed` | Changed paths. A block can subscribe for its repository with `{ topic: "git.changed", target: ctx.scopeKey, reload: true }`. |
| `db.synced`, `settings.changed` | Synced tables and row count, or the changed setting key. |
| `job.started`, `job.completed`, `job.failed` | A job with `jobId`, `kind`, `status`, correlation `tag` and origin. Completed jobs carry `result.kind` and `result.value`. Failures carry `error`. |

### Asynchronous jobs

Asynchronous starters return `{ jobId }`. Supply a `tag` to correlate a
request with a later event. The event payload is a job with its ID, kind,
status, tag and origin. A job can be `pending-approval` or `running` before
it becomes `completed` with a typed result or `failed` with a structured
error. A canceled job has failed status and error code `canceled`.

| Job kind | Starter | Success fields in `job.result.value` |
|---|---|---|
| `git` | `ctx.git.run(request)` | `output` |
| `forge` | `ctx.forge.run(request)` | `output`, PR/issue `number`, workflow `runId` |
| `agent-ask` | `ctx.agents.ask(request)` | `output`, `truncated`, `elapsedMs` |
| `agent-start` | `mako.messages.startAgent(request)` | `sessionId` |
| `decision` | `mako.decision.submit(request, options)` | `responseJson`, `elapsedMs` |
| `layout` | `mako.layout.patchLayout(request)` | `document`, `revision` |

Keep Forge workflow `runId` as an opaque string from list/view through
rerun, cancel, failed-log and window requests. PR and issue numbers are
numeric. HTTPS authentication is a separate, synchronous
`GitService.Authenticate` call. Await
`ctx.git.authenticate({ username, password, save })` from a local gesture
with `git:write`. It resolves with an empty response or rejects in that
invocation. Async `GitRun` (`ctx.git.run`) instead returns the job ID.

The host routes each job event to exactly one recipient. A matching live origin
(block ID, scope, instance ID and mount generation) with an `onEvent` handler
receives it. Other origins, including a closed or remounted tab, go to the
plugin-level topic listener. Job events need no manifest subscription.
For example, a folder block with `git:write` can start a fetch on tap and
redraw the outcome in the same instance. Register this block in `activate`
with a matching folder-scoped `repo` declaration:

```js
mako.blocks.register("repo", {
  state: { fetchId: "", message: "" },
  render(state, ui) {
    return ui.column([ui.button("Fetch", { onTap: ["fetch"] }), ui.text(state.message)]);
  },
  on: {
    async fetch(state, ctx) {
      const { jobId } = await ctx.git.run({ op: "fetch" });
      state.fetchId = jobId;
      state.message = "Fetching…";
    },
  },
  onEvent(state, ctx, ev) {
    const job = ev.payload;
    if (job.jobId !== state.fetchId) return;
    if (ev.topic === "job.completed") state.message = job.result.value.output || "Fetched";
    if (ev.topic === "job.failed") state.message = job.error.message;
  },
});
```

Use the `JobsService` helpers `mako.jobs.list({ kind, status })` (both filters
optional), `mako.jobs.get(jobId)` and `mako.jobs.cancel(jobId)`. They return
`{ jobs }`, `{ job }` and `{ job }` respectively. The registry is in memory,
scoped to the plugin and its current authority. After terminal delivery the
history holds up to 64 jobs and 2 MiB of results for at most 15 minutes. Save any
result you need beyond eviction or a daemon restart in scoped storage.

## Permissions

A plugin may draw its blocks, read its own settings and write to the log
from the start. Anything else is a permission its manifest names, which
the user allows, all of them at once, before the plugin runs at all:

| Permission | Lets it |
|---|---|
| `storage` | Keep keys and values on this node, 1 MiB in all. |
| `db` | Keep sandboxed per-scope SQLite databases on this node (FTS5 & JSON1 included, 32 MiB total quota, 16 MiB per database file). |
| `db:sync` | Replicate CRDT-synced SQLite tables (`db.syncEnable`/`syncPut`/`syncDelete`) across mutually trusted Mako nodes over IVNP when workspace sharing is enabled. |
| `fs:data` | Create, read, list, move, and delete files and folders in the plugin's own sandboxed per-scope data directory (`plugin-data/<id>/files/`, 64 MiB total quota, 4 MiB per file). |
| `sessions:read` | List this node's sessions and how their agents stand, read their conversations, and hear of what happens to them. |
| `net:<host>` | Make HTTP requests to that host: by https, on the default port, to exactly that name (`net:api.github.com` is not `uploads.github.com`). No IP address, no `localhost`, no wildcard. |
| `secrets` | Keep secrets of its own in the system's keychain; see [Secrets](#secrets). |
| `fs:project` | Read the files of the projects this node knows; see [Project files](#project-files). |
| `fs:project:write` | Write them too: asked for on its own, beside `fs:project`. A plugin that writes a project's files can change what its builds and scripts run. |
| `sessions:write` | Send this node's agents messages, start agents (each first one as the user allows) and stop those it started; see [Agents](#agents). |
| `layout:write` | Change the window's layout, as the user allows each change or allowed this plugin such changes; see [The layout](#the-layout). |
| `decision` | Ask this node's configured decision model short typed questions (`choice`, `score`, `noul`) using the user's Settings ▸ Models & API keys defaults; see [Decision model & Agent questions](#decision-and-agent-asks). |
| `agents:ask` | List this node's agents and ask them one-shot questions without YOLO (user-approved per agent/profile pair); see [Decision model & Agent questions](#decision-and-agent-asks). |
| `git:read` | Read repository status, commit history, and commit details, and watch repositories on allowed project/session/folder targets across the mesh (revision 46); see [Git and Forge](#git-and-forge). |
| `git:write` | Run mutating git operations asynchronously in answer to a user gesture (revision 46); see [Git and Forge](#git-and-forge). |
| `forge:read` | Read pull request and CI run status for branches, pull request checks and review comments, and failed CI logs on the repository's forge (revision 46), and list and read its pull requests, issues, and runs (revision 57); see [Git and Forge](#git-and-forge). |
| `forge:write` | Open, check out, comment on, and review pull requests, comment on issues, and run CI runs again or cancel them on the repository's forge, asynchronously in answer to a user gesture (revision 57); see [Git and Forge](#git-and-forge). |

**Asking.** A plugin that asks for what the user has not allowed waits:
the window shows a bar over itself, which no layout can cover, and the
block's place says what it asks for, both drawn by the window, never by
the plugin. **Allow** grants them all; **Deny** refuses them and the plugin
stays off; **Later** puts the bar away in that window. Settings ▸ Add-ons
answers too, and revokes. From a terminal: `mako plugins`, `mako plugins
grant <id>`, `mako plugins deny <id>`. What the user allowed is kept on
this node alone (`plugin-data/grants.json`). A newer version asking for
more asks again, for what is new only; one refused stays refused until it
asks for something else.

<a id="secrets"></a>**Secrets.** A secret setting (`type = "secret"`), which the user
sets, and what a plugin keeps through `secrets`, are kept in the
system's keychain: the macOS Keychain, the Secret Service of a Linux
desktop (GNOME Keyring, KWallet) over D-Bus, or Windows' Credential
Manager, under a service of the plugin's own (`mako plugin <id>
(<node>)`), on this node alone. They are never synced to another node,
never written to the log, never sent to a front-end (Settings shows a
secret setting as set or not set, never its value), and they are removed
from the keychain with the plugin. A plugin reads its own and no
other's. A node whose system has no keychain (a Linux server without a
desktop session, say) keeps them in `plugin-data/<id>/secrets.json`,
readable by the user alone, and says so in Settings ▸ Add-ons and under
`mako plugins`; `MAKO_KEYCHAIN=file` makes a node do so even with one.
Secrets kept in a file, and secret settings an older mako kept in
`settings.json`, move into the keychain once there is one. The names the
keychain holds of each plugin are listed, without their values, in
`plugin-data/<id>/secrets-index.json`, which is how a removal finds them.
On macOS, a mako built anew is asked about once by the system before it
reads a secret again, as any program whose signature changed is.

<a id="agents"></a>**Agents.** `messages.sendMessage` leaves a message for the agent of a
session of this node's that takes messages (one started with mako's MCP
server), through the mailbox `send_message` uses: it is typed into the
agent's terminal once it waits at its prompt, headed *Mako message from
the plugin <id>: code the user installed, not the user, nor Mako*, so
that the agent cannot take it for the user's words or mako's; 32 KiB at
most, 30 a minute. `messages.startAgent` starts an agent as
`spawn_agent` does, with the prompt headed as the plugin's task, in a
folder of a project this node knows (as [Project files](#project-files)
names one), the plugin saved as its parent: `messages.stopAgent` stops
those alone. Starting an agent runs a program and may cost money, so the
permission is not enough: the window asks the user, in a bar no layout
covers, **Allow once**, **Always allow this plugin** or **Deny** (or
`mako plugins allow-agent <id> once|always`, `deny-agent <id>`), on this
node alone; Settings ▸ Add-ons says when a plugin may start agents
without asking, and **Ask again** takes that back (`mako plugins
forget-agents <id>`), as does revoking its permissions. A bundled plugin
asks as any other does; it may also start one in a folder it shows on
this node (an existing directory within a folder scope it is watched in,
links resolved) that no project holds, as a worktree. The start returns `{ jobId }`. A completed agent-start job
contains the new `sessionId`. A failed job carries a structured error.
One ask waits at a time, up to three of a plugin's agents run at once,
and it may try ten starts an hour, including asks.

<a id="decision-and-agent-asks"></a>**Decision model & Agent questions (revision 45).**
- **Decision (`decision`)**: Uses the provider, model, and API keys configured in Settings ▸ Models & API keys; any `provider` or `model` in the plugin's request is ignored, and API keys are never exposed. Up to 60 calls a minute (`evaluate` and `submit` combined), 256 KiB and 32 questions per request, 20 s max for synchronous `evaluate`, 45 s max and 2 concurrent for asynchronous `submit`. Prelude helpers: `mako.decision.status()`, `evaluate(req, opts)`, `tryEvaluate(req, opts)`, `submit(req, {timeoutMs, tag})`, `score(state, instructions, levels, opts)`, `choice(state, instructions, options, opts)`, and `yes(state, instructions, opts)`. Submitted decisions return a job ID. On completion, `job.result.value` contains `responseJson` and `elapsedMs`.
- **Agent questions (`agents:ask`)**: Lists this node's offered agents/profiles (`mako.agents.list()`) and runs one-shot, non-interactive questions (`mako.agents.ask(...)` / `ctx.agents.ask(...)`) with YOLO forcibly disabled and any YOLO flags stripped from profile arguments, inside a verified project folder (`root`, defaulting to the project's first folder), with a plugin-origin prompt header. Only installed native one-shot agents with `allow_meta_prompt` enabled are askable. The first ask for an `(agent, profile)` pair prompts the user in the window bar (**Allow once**, **Always allow this agent**, or **Deny**); **Ask again** (`forget_agents`) or revoking permissions clears all saved pairs. At most 2 asks wait or run at once, 30 asks an hour, prompt 1–96 KiB, optional `jsonSchema` ≤16 KiB, output cut at 64 KiB (`truncated: true`), timeout 15–300 s (default 120 s). Use the job status to distinguish `pending-approval` and `running`. The completed result contains `output`, `truncated` and `elapsedMs`.

<a id="git-and-forge"></a>**Git and Forge (revision 46).**
- **Targets & authorization**: `GitService` and `ForgeService` take a `target: { scope?, node?, path? }`. A `scope` target must be a canonical `folder` scope key matching an actively watched folder block instance of this plugin; an explicit `{ node, path }` target must lie within a known project location or a session folder/worktree on that node (local or peer over the mesh). Prelude helpers `ctx.git.*` and `ctx.forge.*` fill `target` automatically from `ctx.scopeKey` (or `{ node, path }`).
- **Repository changes.** A block can subscribe to `git.changed` for a repository with `reload: true` to refresh its snapshot. A `git.history` request can pass its last fingerprint as `known` to skip unchanged history.
- **Mutations.** Git and forge mutations require a user gesture. Track their progress by job ID. The completed result carries the command output. For a forge job, it may also contain a pull request number or workflow run ID. Use `forge.list` or `forge.view` to discover the operations supported by a repository.

<a id="window-intents"></a>**Window and gesture authority.** Each Host API
method declares a gesture policy alongside its permission:

| Gesture policy | Accepted invocation |
|---|---|
| `none` | Any authorized callback outside render, for example a snapshot read or toast. |
| `any` | A current local or peer user gesture, for example opening a tab or starting a Git mutation. |
| `local` | A current local user gesture, as required by Git authentication and text drafting. |

Each invocation gets an isolated token bound to its lifetime, origin and grant
generation. Use the current callback’s scoped helpers for privileged requests.
Saving a context for a later callback cannot carry its authority forward.
`render` cannot call the Host API, including `log.write`. JavaScript
`console.*` instead buffers log entries in the Effects Envelope returned at
the end of the invocation, alongside output, reloads, refresh and subscriptions.

A gesture handler or palette command
uses `ctx.window` with the request shapes listed in the method table. For example,
`ctx.window.copyText({ text })` copies UTF-8 text (up to 64 KiB), and
`ctx.window.openUrl({ url })` opens an HTTP or HTTPS link. Up to eight intents
may be queued per gesture. The host validates paths against the active folder or
allowed project and session roots. Use `ctx.toast(message)` for a short notice.

<a id="the-layout"></a>**The layout.** `layout.patchLayout` takes `ops`, the JSON of
`patch_layout`'s operations ([agent-mcp.md](agent-mcp.md#the-windows-layout)),
on the document named (`default` for `""`), `ifRev` the revision they were
made against. It goes the way an agent's change does: checked at once
against the document as it stands, then staged on this node, the window
showing it, and the user asked in the bar over the window, *The plugin
<id> asks to change the window layout*: **Allow**, **Allow in this
space** (for that document), **Always allow** or **Deny**. What the user
allows is the plugin's alone, apart from agents and other plugins, kept
on this node, and forgotten when the plugin is removed or its
permissions revoked. Only then is the change written into the workspace
the user's nodes share. A plugin changes the root alone, never
`variants`, the phone's compact root. Track the returned job ID for the
outcome. A completed layout result contains `document` and `revision`.
One change per plugin waits at a time, up to ten changes per minute.

<a id="project-files"></a>**Project files.** A plugin does not read "the current project", which
would be whichever the window in front shows, another on the phone, and
none with no window open. It names a project, by the ID and one of the
folders `files.listProjects` gives: the projects the user put together,
as far as their folders are on this node. A path is relative to that
folder, `/`-separated, without `..`, a leading `/`, a backslash, a NUL or
a colon, 1 024 bytes at most. Nothing outside the folder is reached: each
call opens it as a root (Go's `os.Root`) that refuses a path or a
symbolic link leading out of it, and an absolute link. Only regular files
are read or written: a FIFO, a device or a folder is refused, without
waiting on it. A read gives the bytes (`data`, base64 in JSON) and, when
they are UTF-8, `text`; `offset` and `length` read a piece of a larger
file. A write replaces a file whole, written beside it and renamed over
it, keeping its mode (new files are 0644); it writes over a regular file
alone, never a link or a folder, never under a folder named `.git` (whose
hooks git runs), and makes the folders on the way only with `makeDirs`.
A request is 1 MiB at most, so a file written is a little less, and
`data` in base64 three quarters of that; 120 reads and listings a minute
and 30 writes.

**The network.** The daemon makes the requests: a redirect is followed only
within the URL's scheme, host and port; a connection to an address that is
not public (loopback, private, link-local, ...) is refused, so a granted
name cannot be pointed at the user's machine; headers that steer the
connection (`Host`, `Connection`, `Proxy-*`, ...) may not be set; each
request is logged with the plugin's name, host, path and status.

## Limits

| | |
|---|---|
| Memory | 64 MiB of JavaScript heap or WebAssembly linear memory; an out-of-memory error that reaches the daemon stops the plugin |
| Time | 5 s of JavaScript or WebAssembly CPU time a call (`activate`, `load`, a message, a command, a render); time spent waiting on the Host API does not count, but a call takes 30 s at most |
| Nesting | recursion deep enough to run out of stack stops the plugin |
| Failures | 3 calls failing in a row, or 3 renders, stop the plugin; a periodic load that fails does not count |
| Idle | with no block shown and nothing run for 5 minutes, the plugin is stopped, its blocks' state kept (256 KiB each) for when it starts again |
| Storage | 1 MiB; a key 256 bytes, a value 256 KiB, 1 024 keys |
| Secrets | 32 kept through `secrets`, a value 2 048 bytes (a secret setting's too), names of letters, digits and `._-`, at most 64; 60 calls of `secrets` a minute |
| HTTP | 60 requests a minute; a body sent 256 KiB, received 1 MiB; 10 s |
| Events | 20 a second from the window; more are dropped |
| Updates | a block is sent to the window at most every 100 ms on average: up to three in a row go at once after a quiet spell |
| Code | 64 modules, 2 MiB (JS) or 8 MiB (`.wasm`), 8 folders deep |

A plugin stopped for going over a limit stays stopped, the reason in its
blocks' places, until its folder changes or the user starts it again
(**Restart** in the block, **Enable** in Settings).

## Developing one

Run `mako plugins init <id>` to scaffold a starter plugin (`plugin.toml`,
`main.js`, and `jsconfig.json`) directly in your local `plugins/<id>/` folder
(or pass a second directory argument). Once loaded, you can place any plugin
block from **Settings ▸ Add-ons** (as a right tab, independent right column, or
bottom panel) or from the Command Palette (*Open/Show/Close \<Block\>*). You can
also place a block by editing `layout.json` beside `gui.json` and running
*View: Reload window layout*:

```json
{"version":1,"root":{"id":"window","row":[
  {"id":"sidebar","block":"mako.sidebar","size":272,"collapsible":true},
  {"id":"workspace","column":[{"id":"header","block":"mako.header"},{"panes":"main","grow":1}],"grow":1},
  {"id":"details","stack":["plugin:ci-status/ci","mako.files","mako.git"],"size":380,"collapsible":true}]}}
```

The daemon looks at the folder every second. A change is read, checked
(the manifest, every module compiled) and started in place of the version
running, with the blocks' state carried over. A version that does not
read, compile or start leaves the last that did running, its error over
the block, until a newer one does. **Settings ▸ Add-ons** shows each plugin's
storage usage, contributed MCP tools, and recent `mako.log.write` entries, and
each plugin block header includes a reload button and close button. `makod -v`
also logs each load, start, stop and request.

Plugins are a node's own: a block of a plugin another node has, in a
document shared between nodes, shows as missing where the plugin is not
installed, with *Install on this node* when a registry of the node lists
it.

### Inspecting a plugin

Run `mako plugins inspect <id> [--json]` on the plugin’s node. The snapshot
shows status and grants, subscriptions and their filters, mailbox counts
(including dropped and resync events), Git watchers, and jobs. For a stale
panel, open the block, check its mounted subscriptions and inspect the watcher’s
node and repository path.
For a missing outcome, check the job’s status and origin. Append `--json` to
capture machine-readable diagnostics. ProtoJSON encodes 64-bit IDs, timestamps
and counters as decimal strings.

## Migrating from API v1 to API v2

A v2 host detects `api = 1` before compiling or running the entry module.
In the inspection JSON, `plugin.legacy_api` reports `got: 1`,
`want: 2` and a `migration_hint` pointing to this guide.

1. **Inventory the plugin.** Inspect its manifest, entry, imported helpers and
   any generated Wasm. Identify which events update a mounted view, which need
   plugin-wide delivery, and which are just results of work the plugin started.
2. **Update the manifest and entry together.** Set `api = 2`, keep each
   contribution ID aligned with its registration and declare the permissions
   needed by each topic. Convert plugin-wide subscriptions to
   `[[contributes.events]]`; use block declarations for mounted views.
3. **Port the callbacks and host calls.** Use the mapping below. Move snapshot
   reads into `load`, pass the current context to any helpers a gesture calls,
   and request reloads only where an event invalidates that snapshot.
4. **Port asynchronous outcomes.** Capture the starter’s `jobId`, optionally
   tag the request, and handle both terminal topics. Preserve a result in
   scoped storage if it must survive a daemon restart. Rebuild Wasm entries
   against the v2 WIT and check the exported world.
5. **Exercise an installed copy.** Grant any new permissions. Open the block,
   submit a form, trigger a subscribed change, and complete or cancel a job if
   the plugin starts one. Close its originating tab during another job to check
   the fallback listener. Inspect the plugin again to confirm the routes,
   grants and job history match the intended behavior.

| API v1 pattern | API v2 replacement |
|---|---|
| Block `on[name](state, ...args)`, `mako.blocks.context(id)`, `mako.blocks.values(id)` | Accept `(state, ctx, ...args)`. Use `ctx.scopeKey`, `ctx.t(...)` and `ctx.values` from that call. |
| Mutating `mako.blocks.state(id)` from a command or tool | Write via a scoped data helper and call `mako.blocks.reload(id, ctx.scopeKey)`. In a block handler, update the supplied state directly. |
| `ctx.ui.copy(text)`, `commands.runCommand(...)` for a window action | From a gesture use the typed `ctx.window` method, e.g. `ctx.window.copyText({ text })`. Pass a request object. |
| `sessions.subscribe` / unsubscribe, default export’s session callbacks | Declare topics and filters, register `mako.events.on(topic, handler)`, toggle optional subscriptions by ID. |
| `git.watch` / unwatch in lifecycle code or unconditional reloads on events | A folder block returns `{ topic: "git.changed", target: ctx.scopeKey, reload: true }` in its `subscribes` array. Use `onEvent` for incremental state updates. |
| `on.gitDone`, `on.forgeDone`, decision or agent completion callbacks | Route `job.completed` and `job.failed` to the live origin or a plugin listener. Switch on `ev.payload.kind` and read the typed result or error. |
| Git auth encoded as a mutation, numeric workflow run IDs | Await `ctx.git.authenticate(request)` under a local gesture. Preserve workflow `runId` as a string and pass Forge operations as tagged variants. |
| Matching host error strings | Test `err instanceof mako.Error`, branch on `code` and `reason`, and use optional `retryAfterMs` for backoff. |
| Core Wasm or earlier component exports | Build and verify a component implementing `mako:plugin@2.0.0`. See [WebAssembly components](#webassembly-components). |

## Installing from a registry

A registry is a git repository anyone keeps, listing plugins' signed
packages. Nobody reviews what a registry lists, the one mako comes with
included, so the node keeps itself safe:

- **What you see.** Settings ▸ Add-ons ▸ Browse searches every registry the
  node reads. Each plugin found says which registry lists it, the name its
  publisher gives itself (which nobody checked), the fingerprint of the
  key that signs it, and what it asks for. Nothing in the store reads as
  "verified": nobody verified it. `mako plugins search`, `install`,
  `update`, `remove` and `registries` do the same from a terminal.
- **What is installed.** The daemon downloads the package the registry's
  index lists, checks its SHA-256 and size against the index, its
  signature against the publisher key the index lists, and its manifest
  (the ID and version listed, read strictly: no `exec`; the permissions
  it asks for the set the index lists, which is what the store showed),
  and only then puts its files in `plugins/<id>/`. It runs once you allow
  what it asks for, as any plugin.
- **The publisher's key is pinned** at the first install, with the
  registry it came from, on this node (`plugin-data/installs.json`). A
  version signed by another key is never taken as an update, from that
  registry or any other. Removing the plugin forgets the pin, what it was
  allowed and what it kept: installing another publisher's plugin of that
  ID is then a first install, which starts with nothing allowed. The node
  remembers the key it last installed each ID by (the last 256 IDs, in
  `plugin-data/publishers.json`), and a first install by another key says
  so, in the store and where the plugin asks to be allowed: *published by
  a different key than the one you had before*, with both fingerprints.
  It is a note: nothing is refused for it.
- **The same ID in several registries** is several listings. An install
  names the registry when more than one lists the ID, and the plugin then
  follows that registry, and its key, for updates; another registry's
  listing is never taken in its place because of the order of the
  registries.
- **Updates go forward.** An update must be a newer version; to go back,
  remove the plugin and install it again. An update asking for more than
  the version it replaces shows what it adds, and the plugin waits for
  you to allow it; until then neither version runs.
- **Blocklists.** Every registry's index carries a blocklist, by ID, ID
  and version, or publisher key. The node merges the lists of all its
  registries and applies them to every plugin it has, whichever registry
  it came from, and to a folder in development by its ID: a plugin
  blocked stops at once, says why and by which registry, and can be
  neither enabled nor updated while it is; none of its code runs from
  then on, whatever asks it to (a block shown, an event, a command, a
  setting, its folder read again). Removing a registry lifts its list.
  The lists are read at every install, as the store is searched, and
  every 6 hours while a plugin is installed; out of reach, a registry's
  last list stands.
- **Each node installs for itself.** A layout document placing a plugin's
  block on a node that lacks the plugin shows, in its place, *Install on
  this node* for each registry of the node that lists it.
- **A folder in development is yours.** An install never replaces a
  folder written by hand, and `remove` does not delete one. Whether
  `plugins/<id>/` is still the one installed is read from the folder: its
  `mako-signature.json` and its contents' digest must be those pinned
  (names starting with a dot, which no package holds, aside). A folder
  written by hand in its place, or edited in place, is a folder in
  development: its install is forgotten, with what the plugin installed
  was allowed and kept, which the folder written in its place is not
  given.
- **An install cut short is settled.** An install pins the version it
  puts in place as pending before it swaps the folder, and as installed
  after. A daemon starting again, or another install, settles a pin to
  the folder found, by its digest, puts back a folder moved aside for a
  replacement that never came, and removes what an install or a removal
  staged beside the plugins (`.install-*`, `.<id>.old-*`,
  `.<id>.removed-*`).

A refusal comes with a code (protocol.md's [Errors](protocol.md#errors)),
which the window says in its own language, Korean among them; `mako
plugins` prints the daemon's English.

The node starts with one registry, the project's own, which you may
remove (Settings ▸ Add-ons ▸ Sources, or `mako plugins registries
remove <url>`). A node reads no registry until you open the store or
install from one.

## Publishing

**A key.** `mako plugins keygen ~/keys/mako-publisher.key` makes an
ed25519 key: its private half in that file, readable by you alone,
which never leaves your machine; it prints the public key
(`ed25519:` and 32 bytes in unpadded base64url) and its fingerprint.
Every version of a plugin must be signed by the same key: a node that
installed it takes no other.

**A package.** `mako plugins pack <folder> -key <key-file>` packs and
signs the folder as `<id>-<version>.makoplugin`; `mako plugins verify
<package>` checks one and says what it is; `mako plugins sign <package>
-key <key-file>` signs a package again. The same folder always packs to
the same bytes.

A `.makoplugin` is a zip archive:

- Regular files only, stored or deflated, nothing encrypted: the folder's
  files by their paths there, leaving out names starting with a dot and
  `node_modules`, and the signature, `mako-signature.json`, at the root.
- A path is 1 to 8 parts joined by `/`, each of letters, digits and
  `._-`, not starting with `.` or `-`; 255 bytes at most. No two paths
  differ only in case.
- At most 256 files, 8 MiB each and 16 MiB in all once read, the archive
  16 MiB.
- **The contents' digest** is the SHA-256 of `mako-plugin-contents/1\n`
  followed, for each file but the signature, in the byte order of their
  paths, by the path, `\n`, its size in decimal, `\n`, and its bytes;
  written `sha256:<hex>`.
- **The signature** file is JSON:

  ```json
  {"format": "mako-plugin-signature/1", "id": "ci-status", "version": "0.1.0",
   "key": "ed25519:…", "contents": "sha256:…", "signature": "…"}
  ```

  `signature` is the ed25519 signature, in unpadded base64url, of the
  statement `mako-plugin-signature/1\nid <id>\nversion
  <version>\ncontents sha256:<hex>\n`.
- Packing writes the files in the order of their paths, stored, dated
  1980-01-01, the signature last.

A node refuses a package that breaks any of these, and one whose
signature does not hold for its contents, or whose manifest is not the
signed ID and version. The package's own SHA-256, which the index lists,
covers every byte of it.

**A registry** is a git repository with `mako-registry.json` at its root,
on its default branch. A node reads that one file, through the forge's
raw files, by https: `https://github.com/<owner>/<repo>` is read at
`https://raw.githubusercontent.com/<owner>/<repo>/HEAD/mako-registry.json`,
`https://gitlab.com/<group>/<repo>` at `…/-/raw/HEAD/mako-registry.json`,
and any other https URL ending in `.json` is taken as the index itself.
A URL with a user, a port, an IP address, a query, or any scheme but
https is refused, as are paths on the machine.

```json
{
  "format": "mako-registry/1",
  "name": "ironpark's plugins",
  "plugins": [
    {
      "id": "ci-status",
      "name": "CI status",
      "description": "The latest GitHub Actions runs of a repository",
      "homepage": "https://github.com/ironpark/mako",
      "publisher": "ironpark",
      "key": "ed25519:…",
      "versions": [
        {"version": "0.1.0", "api": 2,
         "url": "https://github.com/…/releases/download/v0.1.0/ci-status-0.1.0.makoplugin",
         "sha256": "…", "size": 5062,
         "permissions": ["net:api.github.com", "storage", "sessions:read"]}
      ]
    }
  ],
  "blocklist": [
    {"id": "evil", "reason": "sends tokens away"},
    {"id": "ok-mostly", "version": "1.2.3", "reason": "a bad build"},
    {"key": "ed25519:…", "reason": "the key was stolen"}
  ]
}
```

The index is read strictly: a field it does not know, an ID twice, a
version, key, hash, URL (https, a host name) or permission out of its
grammar, or text with control or reordering characters is refused, and
the registry shows the error, keeping what it gave before. A key is
written in one way alone, as `keygen` writes it: base64url leaves the
last character's low bits unused, and a key written with them set,
though it reads as the same bytes, is refused in an index, a blocklist,
a signature and `verify -key`. Text a registry, a package or a server
writes reaches a terminal or the window with its control and reordering
characters escaped (`\x1b`), and an error quotes no server's status
text.

`mako plugins index <checkout> <package> -url <download URL>` adds a
package's version to a checkout's index (making one if there is none),
writing it sorted and indented so that the change is small to review,
with the permissions the package's manifest asks for, which a node
checks the package against; it refuses a key other than the one the
index lists for the ID, and a version listed already. Push the change
and the package; the URL may redirect, to https, 3 times at most.

## For mako's developers

| | |
|---|---|
| `proto/mako/plugin/v2` | The Host API's schema: services, each method with its permission (`options.proto`). The only definition. |
| `internal/plugin/apigen` | The generator, run by buf as `protoc-gen-makoplugin` (`make proto`). It takes only what WIT can say: see its package comment. |
| `internal/plugin/hostapi` | Generated: the messages, the dispatcher that checks a permission before reading a call (`dispatch_gen.go`), `mako.js`, `mako.d.ts`, `mako.wit`, and the schema kept (`hostapi.binpb`), from which a test generates everything again and fails on a difference. |
| `internal/plugin` | Manifests, the runtimes (qngg for JS, `wasm_component.go` via `wasmtime-pure-go` for `.wasm`), limits, the Host API's handlers (including `git.go`, `githost.go`, `bundled.go`), trees and the folder's reading. |
| `internal/plugin/builtin` | Embedded bundled first-party plugins (`mako-git`), overridable from disk during development with `MAKO_DEV_BUNDLED_PLUGINS=<path>` (e.g. `MAKO_DEV_BUNDLED_PLUGINS=$PWD/internal/plugin/builtin`) for live hot-reload. |
| `internal/app/daemon/plugins.go` | The requests of [protocol.md](protocol.md#plugins), plus `plugin_git.go` for local and peer-forwarded Git/Forge hosts. |
| `internal/app/gui/plugin*.go`, `internal/app/gui/blockview`, `sidebarpages.go` | The blocks' frames (`pluginblock.go`) and trees (`blockview/ui.go`, `blockview/ui_extra.go`), left sidebar plugin pages (`sidebarpages.go`), custom workspace plugin tabs (`plugintab.go`), the bar asking, Settings ▸ Add-ons, the store (`pluginstore*.go`) and the placeholder offering to install (`missingPluginBlock` in `pluginblock.go`). |
| `internal/plugin/pack` | The `.makoplugin` package: packing, signing, opening, keys. |
| `internal/plugin/registry` | A registry's index, its URL, and the fetcher of indexes and packages. |
| `internal/plugin/store` | Registries, installs, pins and blocklists on a node (`plugin.Installs`). |
| `internal/app/daemon/pluginstore.go` | The store's requests of [protocol.md](protocol.md#the-plugin-store). |

To add a method: add it to the schema with its permission, run `make
proto`, and implement it on the handler (`internal/plugin/host.go`); the
build fails until you do. The WIT is checked by a small parser in the
tests, not by a WIT toolchain: none is to be had from Go without cgo. It
was checked once with `wasm-tools` 1.263 (`component wit`, and a
component of a dummy module of the `plugin` world, validated); the parser
refuses what that run found the toolchain refuses: a keyword unescaped
(`map` among them) and a function named as a type its interface uses.
`MAKO_PLUGIN_NET_TEST=host=http://127.0.0.1:port` sends a granted host's
requests to a test's server, for end-to-end runs; the daemon logs that it
does. `MAKO_PLUGIN_REGISTRY_TEST=1` lets registries and packages be on
loopback by http, and leaves the default registry out, so that a test
reaches no registry on the internet. Both are read only by a build with
the `makotest` tag (`internal/sys/testhooks`); any other build ignores them.
The daemon's own HTTP for plugins and registries reaches public addresses
alone: none that IANA's special-purpose registries do not mark global, and
no IPv6 form of an IPv4 address (mapped, compatible, SIIT, NAT64, 6to4)
but for a public one (`internal/plugin/publicaddr.go`).

## Publishing the example to the default registry

For the maintainer: the steps that put
[examples/plugins/ci-status](../examples/plugins/ci-status) in the
registry every node starts with, `https://github.com/ironpark/mako-plugins`,
as a release asset its index lists. Run them in bash from anywhere, with
`mako` (a build of this repository) and [`gh`](https://cli.github.com)
signed in to an account that may push to the registry's repository. Step
1 runs once ever: every later version of the plugin must be signed by the
same key, so keep the key file, and a copy of it somewhere safe, and
never in a repository. To publish a later version, raise `version` in
the plugin's `plugin.toml` and run steps 2 to 5 again.

```bash
# Where things are; change the first three to yours.
MAKO_SRC=~/src/mako                         # a checkout of github.com/ironpark/mako
REGISTRY=~/src/mako-plugins                 # where the registry's repository is checked out
KEY=~/.config/mako-publisher/ironpark.key   # the publisher's private key
REMOTE=https://github.com/ironpark/mako-plugins
REPO=ironpark/mako-plugins
PLUGIN="$MAKO_SRC/examples/plugins/ci-status"
VERSION=$(sed -n 's/^version = "\(.*\)"$/\1/p' "$PLUGIN/plugin.toml")
TAG=ci-status-v$VERSION
PKG=$(mktemp -d)/ci-status-$VERSION.makoplugin

# 1. Once: the publisher key. It prints the public key and its fingerprint.
mkdir -p "$(dirname "$KEY")" && chmod 700 "$(dirname "$KEY")"
[ -f "$KEY" ] || mako plugins keygen "$KEY"

# 2. Pack and sign the plugin, and check the package.
mako plugins pack "$PLUGIN" -key "$KEY" -o "$PKG"
mako plugins verify "$PKG"

# 3. Attach the package to a release of the registry's repository.
gh release create "$TAG" "$PKG" --repo "$REPO" --title "ci-status $VERSION" --notes "CI status $VERSION, signed by the key $(mako plugins verify "$PKG" | awk '$1 == "fingerprint" {print $2}')"

# 4. List the release's package in the index, and push it.
[ -d "$REGISTRY/.git" ] || git clone "$REMOTE" "$REGISTRY"
git -C "$REGISTRY" pull --ff-only
mako plugins index "$REGISTRY" "$PKG" \
  -url "$REMOTE/releases/download/$TAG/ci-status-$VERSION.makoplugin" \
  -name "CI status" -description "The latest GitHub Actions runs of a repository" \
  -homepage https://github.com/ironpark/mako -registry-name "mako plugins"
git -C "$REGISTRY" add mako-registry.json
git -C "$REGISTRY" commit -m "List ci-status $VERSION"
git -C "$REGISTRY" push

# 5. From a node: the default registry lists it, as the store will show it.
mako plugins registries refresh
mako plugins search ci-status
```

`mako plugins index` refuses a version listed already, and a package
signed by another key than the one the index lists for the plugin: if
step 3 or 4 failed halfway, delete the release (`gh release delete
"$TAG" --repo "$REPO"`) or reset the checkout, and run from step 2
again. A node reads the index from the repository's default branch
(`raw.githubusercontent.com/ironpark/mako-plugins/HEAD/mako-registry.json`)
and downloads the package from the release, following GitHub's redirect.
