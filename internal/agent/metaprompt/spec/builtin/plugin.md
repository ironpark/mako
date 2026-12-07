---
description: Have the agent build a Mako plugin from your description and install it into your plugins folder
agents: [agy, claude, codex, pi, omo, opencode]
tags: [builtin, plugin]
args:
  - name: text
    type: text
    required: true
    rest: true
    description: What the plugin should do, in your words
---
Build a complete, working Mako plugin from the description below and install it
into this node's plugins directory.

If the `mako` skill is available in your environment, load `plugins/authoring.md`
and `plugins/ui-components.md` first.

{{text}}

1. Call `list_blocks` on the Mako MCP server for this node’s `plugin_dir`.
   Choose a short lowercase plugin ID with inner hyphens. Mako reserves IDs
   starting with `mako`. Write the manifest and entry in `<plugin_dir>/<id>/`.
2. Use Plugin API v2. Choose the scope and permissions the feature needs.
   Use scoped data helpers in `load`, a pure `render`, and the current
   gesture handler’s `ctx.window` for window actions. Block action handlers
   receive `(state, ctx, ...args)`. Register localized
   display strings with `mako.i18n.register`. For tall panels use a root
   with `fill: true` and an inner scroll area. Use stable sibling keys
   without slashes or number signs.
3. Use a static array or `subscribes(state, ctx)` for mounted block subscriptions. Set `reload: true` when
   a change requires a new snapshot. A block’s `onEvent(state, ctx, ev)`
   redraws its state after delivery. For periodic updates while shown, use
   `refresh: 60` or a pure `refresh(state, ctx)` returning seconds.
4. For plugin-wide events, declare `[[contributes.events]]` and register
   `mako.events.on(topic, (ev, ctx) => ...)` during activation. Optional
   declarations can be enabled with a narrower filter. Track asynchronous
   Git, Forge, agent, decision and layout operations by their returned jobId
   with `mako.jobs.get(jobId)`, `mako.jobs.list(filter)` and
   `mako.jobs.cancel(jobId)`. Handle completion or failure in the originating
   block's `onEvent`, with a plugin-level listener for unmounted origins.
   For host failures, test `err instanceof mako.Error` and handle `code`,
   `reason` and optional `retryAfterMs`.
5. Expose requested agent operations through declared tools and the
   `mako-plugin` CLI. For a Wasm plugin, build a Component implementing
   the `plugin` world of `mako:plugin@2.0.0`. In a Mako source checkout,
   `examples/plugins/wasm-inspector` demonstrates Rust `wasm32-wasip2`,
   `wit-bindgen`, and `wasm-tools component targets --world plugin`.
6. Check the installed plugin with `mako plugins inspect <id>` and exercise
   the requested flow when grants are available. Report the folder, permissions
   and how to grant them and open the block from Settings ▸ Plugins.

## API v2 starter

Adapt this project-scoped list to the request. Its setting controls the order
of items and its tool searches the same scoped store as the block.

{#raw}
```toml
id = "example-plugin"
version = "0.1.0"
publisher = "local"
api = 2
entry = "main.js"
permissions = ["storage"]

[[contributes.block]]
id = "main"
title = "Example"
slots = ["right", "bottom"]
scope = "project"

[[contributes.tool]]
id = "list_items"
description = "List items in the current project"
scope = "project"
[contributes.tool.params]
query = { type = "string", description = "Optional search filter" }

[contributes.settings]
order = { type = "select", label = "Order", options = ["oldest", "newest"], default = "oldest", scope = "project" }
```

```js
export default {
  activate(mako) {
    mako.i18n.register({
      en: { empty: "No items yet.", add: "Add", copy: "Copy" },
      ko: { empty: "아직 항목이 없습니다.", add: "추가", copy: "복사" },
    });

    mako.blocks.register("main", {
      state: { items: [], newestFirst: false },
      subscribes: [{ topic: "settings.changed", reload: true }],
      async load(s, ctx) {
        const res = await ctx.storage.getItem("items");
        s.items = res.found ? JSON.parse(res.value) : [];
        const { setting } = await ctx.settings.getSetting("order");
        s.newestFirst = setting?.text === "newest";
      },
      render(s, ui, ctx) {
        const rows = s.items.map((text, i) => ui.row([
          ui.text(text, { grow: 1 }),
          ui.button(ctx.t("copy"), { onTap: ["copy", i] }),
        ], { key: `item-${i}` }));
        if (s.newestFirst) rows.reverse();
        return ui.column([
          ui.row([
            ui.input("", { key: "draft", placeholder: ctx.t("add"), grow: 1, onSubmit: ["addItem"] }),
            ui.button(ctx.t("add"), { key: "add-btn", size: "small", variant: "primary", onTap: ["addItem"] }),
          ], { gap: 6 }),
          ui.scroll(rows.length ? rows : [ui.text(ctx.t("empty"), { tone: "muted" })], { grow: 1 }),
        ], { gap: 8, fill: true });
      },
      on: {
        copy(s, ctx, i) {
          return ctx.window.copyText({ text: s.items[i] });
        },
        async addItem(s, ctx, submitted) {
          const text = (submitted ?? ctx.values.draft ?? "").trim();
          if (!text) return;
          const items = [...s.items, text];
          await ctx.storage.setItem("items", JSON.stringify(items));
          s.items = items;
        },
      },
    });

    mako.tools.register("list_items", async (args, ctx) => {
      const res = await ctx.storage.getItem("items");
      const items = res.found ? JSON.parse(res.value) : [];
      return { project: ctx.projectName, items: items.filter(item => item.includes(args.query || "")) };
    });
  },
};
```
{/raw}
