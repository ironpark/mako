# Mako v1 -> v2 Migration Checklist (Meta Prompts & Plugins)

Use this reference when upgrading legacy v1 prompt templates (`~/.mako/templates/*.md`)
to Meta Prompts v2 (`~/.mako/meta-prompts/*.md`) or upgrading legacy `api = 1`
plugins (`~/.mako/plugins/*/plugin.toml`) to Plugin API v2.

## 1. Meta Prompt v1 -> v2 Migration

### Automated & Agent-Assisted Entry Points
- **Automatic on startup**: `makod` runs deterministic, lossless migration from
  `~/.mako/templates/*.md` into `~/.mako/meta-prompts/*.md` without modifying or
  deleting the legacy backups.
- **CLI**:
  ```bash
  mako meta migrate --dry-run                       # preview deterministic upgrades & needs_agent items
  mako meta migrate                                 # apply deterministic upgrades
  mako meta migrate --with-agent claude             # invoke an agent to repair remaining needs_agent items
  ```
- **In Chat / GUI**: Run `//migrate` (or `//migrate kind=meta-prompt target=<name>`)
  or click **Migrate with Agent** in **Settings ▸ Meta Prompts**.
- **MCP inspection**: Call `list_meta_prompts({ include_migration: true })` to
  retrieve every `needs_agent` item with its original source and exact diagnostics.

### Conversion Checklist
1. **Front matter**:
   - Replace `type: choice` with `type: select` (`choice` is rejected in v2).
   - Where helpful, upgrade plain `string` args to domain types (`file`, `files`,
     `branch`, `agent`, `list`), add lowercase `tags`, or set `mode: workflow`.
   - Ensure filenames match `^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`.
2. **Shared-scope `js run` blocks**:
   - Replace `globalThis.foo = ...` workarounds with clean top-level `const foo = ...`
     or `let foo = ...` declarations.
   - Remove top-level `return` statements from `js run` blocks (use `if`/`else`
     or move value emission into a ` ```js ` value block).
   - Resolve any duplicate top-level `const`/`let`/`class` declarations or
     collisions with argument / built-in variable names.
3. **Host API & MCP tools**:
   - Replace `mako.prompt(...)` with `mako.ask(...)`.
   - Replace `.allowTemplate` with `.allowMetaPrompt` (and config `allow_template`
     with `allow_meta_prompt`).
   - Replace `save_template` references with `save_meta_prompt` and `//template`
     with `//meta`.
   - Adopt `mako.git.*`, `mako.fs.*`, `mako.session.*`, `mako.status(...)`, and
     `{@use ...}` where they simplify brittle scripts.
4. **Validate & save**:
   - Save each upgraded file via `save_meta_prompt({ name, content, scope: "user", replace: true })`
     or verify with `mako meta check`.
   - Leave `~/.mako/templates/` untouched as a backup.

## 2. Plugin API v1 -> v2 Migration

### Entry Points
- **CLI**:
  ```bash
  mako plugins migrate                              # list api = 1 plugins needing upgrade
  mako plugins migrate <id> --with-agent claude     # launch //migrate kind=plugin target=<id>
  ```
- **In Chat / GUI**: Run `//migrate kind=plugin target=<id>` or click
  **Migrate with Agent** on the plugin card in **Settings ▸ Plugins**.

### Conversion Checklist
1. **Manifest (`plugin.toml`)**:
   - Bump `api = 1` to `api = 2`.
   - Declare explicit `permissions` and `scope` (`global`, `space`, `project`, `session`).
   - Add `[[contributes.events]]` if the plugin subscribes to plugin-wide events.
2. **JavaScript entry**:
   - Export `export default { activate(mako) { ... } }`.
   - Migrate block registration to `mako.blocks.register(id, def)` with handlers
     receiving `(state, ctx, ...args)`.
   - Use scoped helpers (`ctx.storage`, `ctx.settings`, `ctx.window`, `ctx.git`,
     `ctx.forge`, `ctx.agents`) instead of legacy unscoped globals.
   - Register plugin-wide event listeners with `mako.events.on(topic, (ev, ctx) => ...)`,
     localized strings with `mako.i18n.register(...)`, and track async jobs via
     `mako.jobs.{get,list,cancel}`.
   - Test structured host errors with `err instanceof mako.Error` (`code`,
     `reason`, optional `retryAfterMs`).
3. **Wasm plugins**:
   - Target the `plugin` world of `mako:plugin@2.0.0` (`wasm32-wasip2`).
4. **Verify**:
   - Run `mako plugins inspect <id>` to confirm manifest, permissions, and
     runtime validation pass cleanly.
<!-- mako-managed-skill -->
