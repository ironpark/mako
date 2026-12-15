---
name: mako
description: >-
  Work with Mako workspaces, agent CLIs (mako-project, mako-msg, mako-plugin),
  Mako Plugin API v2 (JavaScript blocks, Wasm components, subscriptions, jobs,
  scoped storage and window actions), and Mako Meta Prompts v2 (//name with
  Svelte-style control flow, shared-scope JS, {@use} composition, and multi-agent
  workflows).
---

# Mako Unified Skill

Use this skill whenever working with Mako's project management, agent CLIs,
multi-agent orchestration, plugin development, or Meta Prompt v2 authoring and
migration.

Load only the reference file(s) relevant to the current task:

| Area | Reference File | When to read |
|---|---|---|
| **Projects, Agent CLIs & MCP** | `cli/projects-and-agents.md` | Adding local folders or Git URLs as Mako projects (`mako-project`, `mako projects`), installing/checking external agent skills & hooks (`mako skill setup|status|remove`), messaging/watching agents (`mako-msg`), calling plugin tools (`mako-plugin`), managing meta prompts (`mako meta`), or using Mako MCP tools (`spawn_agent`, `rename_session`, `patch_layout`, `show_ui`, `save_meta_prompt`, `list_meta_prompts`). |
| **Plugin Authoring** | `plugins/authoring.md` | Writing or migrating an `api = 2` manifest, implementing blocks and jobs, using gesture-bound Host APIs, or building a `mako:plugin@2.0.0` component. |
| **Plugin UI Components** | `plugins/ui-components.md` | Building plugin UI trees (`toolbar`, `menu`/`contextMenu`, `checkbox`, `dialog`, `tree`, `dag`, `graph`, `charts`, `split`, `wrap`/`grid`, validation rules & pitfalls). |
| **Meta Prompt Syntax** | `meta-prompts/syntax.md` | Creating or refining `//name` Meta Prompts v2 (frontmatter schema, domain arg types, 3-tier scope resolution, Svelte markup, `{#if}`, `{#each}`, exhaustive `{#match}`, `{@use}`, `{#raw}`, `save_meta_prompt` / `list_meta_prompts`). |
| **Meta Prompt Scripting** | `meta-prompts/scripting.md` | Writing shared-scope JS blocks (`js`, `js run`), `mode: workflow`, Host API (`mako.git`, `mako.fs`, `mako.session`, `mako.use`, `mako.status`, `mako.tool`, `mako.ask`, `mako.spawn`, `mako.decide`), dry-run, and project `repotrust`. |
| **v1 -> v2 Migration** | `meta-prompts/migration.md` | Upgrading legacy v1 prompt templates (`~/.mako/templates/`) to Meta Prompts v2 (`//migrate`, `mako meta migrate`) and legacy `api = 1` plugins to Plugin API v2 (`mako plugins migrate`). |

## Quick Commands (Available in Every Mako Agent Session)

```bash
# Projects: list, inspect default storage locations, add local folder or clone Git URL
mako-project list [--json]
mako-project dirs [--json]
mako-project add <path-or-git-url> [--dir <base-dir>] [--folder <name>] [--name <name>] [--space <space>] [--json]

# Plugin tools: discover and invoke contributed tools scoped to your session
mako-plugin list [--json] [plugin-id]
mako-plugin help <plugin-id> [tool-id]
mako-plugin call <plugin-id> <tool-id> [--param value | --json '<json>']

# Inter-agent messaging and event-driven waiting
mako-msg list
mako-msg profiles [--node <id>]
mako-msg send <session-id> <message...>
mako-msg wait [--all-children | --session <ids>] [--from <id>] [--timeout <sec>]
```

## Key Conventions

- **Adding projects as an agent**: Run `mako-project dirs` first if cloning a Git URL and you want to check which default storage directory will be used (the first directory is used automatically unless `--dir` is passed). Adding a project updates the daemon's workspace CRDT immediately so the GUI sidebar and paired nodes reflect it live.
- **No polling loops**: Never poll `read_messages` in a loop; rely on native push delivery or `watch_agent` / `mako-msg wait`.
- **Plugin & Meta Prompt validation**: Always follow the strict schemas in `plugins/` and `meta-prompts/` before saving files or calling `save_meta_prompt`.
<!-- mako-managed-skill -->
