---
description: Migrate legacy v1 prompt templates and api = 1 plugins to Meta Prompts v2 and Plugin API v2
agents: [agy, claude, codex, pi, omo, opencode]
tags: [builtin, migration]
args:
  - name: kind
    type: select
    options: [auto, meta-prompt, plugin]
    default: auto
    description: What to migrate (auto checks both meta prompts and plugins)
  - name: target
    type: string
    description: Optional specific meta prompt or plugin name to migrate
---
Help the user migrate legacy Mako v1 assets to v2 cleanly and verify every result.

{#if target}
Focus specifically on target: `{{target}}`.
{/if}

{#match kind}
{:auto}
Inspect both legacy v1 prompt templates (`~/.mako/templates/*.md`) and legacy `api = 1` plugins (`~/.mako/plugins/*/plugin.toml`), then migrate every item that still needs attention.
{:meta-prompt}
Focus on migrating legacy v1 prompt templates to Meta Prompts v2.
{:plugin}
Focus on migrating legacy `api = 1` plugins to Plugin API v2.
{/match}

{#if kind === "auto" || kind === "meta-prompt"}
## Migrating v1 Prompt Templates to Meta Prompts v2

1. Call `list_meta_prompts` on the `mako` MCP server with `include_migration: true`
   to inspect all items needing agent migration (including their original source
   and exact validation diagnostics).
2. For each legacy template to migrate (matching `target` if specified):
   - **Front matter**:
     - Replace `type: choice` with `type: select`.
     - Upgrade argument types to domain types (`file`, `files`, `branch`,
       `agent`, `list`) where they clearly fit, and add concise `tags` or
       `mode: workflow` if appropriate.
   - **Shared-scope `js run` blocks**:
     - Replace `globalThis.<name> = ...` workarounds with clean top-level
       `const` or `let` declarations in `js run` blocks (v2 shares top-level
       declarations across all subsequent holes, tags, and script blocks).
     - Remove any top-level `return` statements from `js run` blocks (use
       `if`/`else` or a value `js` block instead).
     - Ensure no top-level `const`/`let`/`class` redeclares an argument,
       built-in variable, or earlier top-level declaration in the same scope.
   - **Host API v2**:
     - Replace `mako.prompt(...)` with `mako.ask(...)`.
     - Replace `.allowTemplate` with `.allowMetaPrompt`.
     - Replace any `save_template` references with `save_meta_prompt`.
     - Adopt `mako.git.*`, `mako.fs.*`, `mako.session.*`, `mako.status(...)`, or
       `{#raw}{@use ...}{/raw}` where they simplify fragile workarounds.
3. Save each migrated meta prompt with `save_meta_prompt` (`scope: "user"` or
   `"project"`, `replace: true`). If `save_meta_prompt` reports a validation
   error, fix the exact issue and retry until it succeeds.
4. Never delete or modify legacy files under `~/.mako/templates/` — keep them
   intact as backups.
{/if}

{#if kind === "auto" || kind === "plugin"}
## Migrating `api = 1` Plugins to Plugin API v2

1. Call `list_blocks` on the `mako` MCP server to locate this node's
   `plugin_dir`, and inspect `<plugin_dir>/*/plugin.toml` for manifests with
   `api = 1` (matching `target` if specified).
2. Upgrade each plugin cleanly to Plugin API v2:
   - Update `plugin.toml` to `api = 2`, declare required `permissions` and
     `scope`, and add `[[contributes.events]]` if the plugin listens to
     plugin-wide events.
   - Update JavaScript entries to `export default { activate(mako) { ... } }`,
     using `mako.blocks.register`, `mako.events.on`, `mako.jobs.{get,list,cancel}`,
     `mako.i18n.register`, `ctx.storage`, `ctx.settings`, `ctx.window`, and
     `err instanceof mako.Error`.
   - For Wasm plugins, target the `plugin` world of `mako:plugin@2.0.0`.
3. Validate each upgraded plugin with `mako plugins inspect <id>` and report
   the migrated files, any remaining manual steps, and permission grants needed.
{/if}
