# Mako Meta Prompt (v2) Syntax & Authoring Guide

Use this reference whenever creating, updating, or troubleshooting a Mako Meta
Prompt (`//name`) saved via the `mako` MCP server's `save_meta_prompt` tool (or
stored in `~/.mako/meta-prompts/<name>.md` or `<repo>/.mako/meta-prompts/<name>.md`).
Pair with `meta-prompts/scripting.md` for shared-scope JS blocks and `mako.*`
host calls, and `meta-prompts/migration.md` for upgrading legacy v1 templates.

## 1. Three-Tier Scope Resolution

Meta prompts are resolved by the daemon in strict priority order:

1. **Project**: `<repo>/.mako/meta-prompts/<name>.md` (repository-shared; scripted prompts require repository trust)
2. **User**: `~/.mako/meta-prompts/<name>.md` (synced across mutually trusted peers via CRDT)
3. **Built-in**: `//meta`, `//migrate`, `//plugin` (embedded in Mako)

A higher-priority scope overrides a lower-priority meta prompt of the same name.
Names must match `^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$` (1–3 lowercase words joined
by hyphens recommended, e.g. `review-go`, `release-notes`).

## 2. Authoring Workflow

1. **Inspect existing meta prompts**: Call `list_meta_prompts` on the `mako` MCP
   server when existing prompts might overlap or be composed via `{@use}`.
2. **Design minimal, well-typed metadata**:
   - Write a crisp one-line `description` shown in Chat's `//` menu.
   - Add concise lowercase `tags` (`^[a-z0-9][a-z0-9_-]{0,31}$`, max 16) for filtering.
   - Leave `mode` omitted (`prompt`, default) unless the meta prompt is an
     orchestrated script workflow that executes via `mako.*` and may produce no
     final chat turn (`mode: workflow`).
   - Only turn genuinely variable per-call inputs into `args`; use `mako.git.*`,
     `mako.fs.*`, and `mako.session.*` for repository and session context.
   - Use domain types (`file`, `files`, `branch`, `agent`, `list`) and `select`
     (never legacy `choice`) wherever they fit.
   - Set `rest: true` on the **last** `string`, `text`, `files`, or `list`
     argument when trailing unquoted input is useful.
   - Omit `agents` unless the meta prompt targets specific agents or profiles
     (e.g. `[claude, codex:fast]`).
3. **Validate & save via `save_meta_prompt`**:
   - Call `save_meta_prompt({ name, content, scope, replace })` with the complete
     file (YAML front matter + body). `scope` defaults to `"user"`; pass
     `scope: "project"` for repository-shared prompts.
   - Set `replace: true` ONLY when updating an existing meta prompt in the target
     scope or intentionally overriding a built-in (`//meta`, `//migrate`, `//plugin`).
   - On approval, the daemon validates (front matter, static AST, and QuickJS
     syntax) and writes atomically (project saves are auto-trusted for that hash).
   - If validation fails, fix the exact reported error and call `save_meta_prompt`
     again.
   - Report the exact invocation syntax (`//name ...`) once saved.

## 3. Frontmatter Schema

Allowed top-level keys ONLY: `description`, `agents`, `tags`, `mode`, `args`.
Unknown keys are rejected.

```yaml
---
description: Review changed files against a base branch
agents: [claude, codex:fast]   # optional; omit to allow every agent
tags: [review, git]            # optional; lowercase [a-z0-9_-], up to 16
mode: prompt                   # prompt (default) or workflow
args:
  - name: files
    type: files                # comma-separated or JSON array -> Array<string>
    description: Files to focus on
  - name: base
    type: branch               # single git branch name
    default: main
  - name: reviewer
    type: agent                # agent or agent:profile target
  - name: focus
    type: select               # never "choice" (removed in v2)
    options: [correctness, security, performance]
    default: correctness
  - name: notes
    type: text
    rest: true                 # valid only on the last string/text/files/list arg
    description: Optional extra instructions
---
```

### Argument Types

| Category | Types | Runtime Value / Parsing |
|---|---|---|
| Scalar text | `string` (default), `text` | JS `string` (`string`: single line; `text`: multiline) |
| Numeric | `integer`, `number` | JS `number` |
| Boolean | `boolean` | JS `boolean` (`true`/`false`, `yes`/`no`, `on`/`off`, `1`/`0`) |
| Choice | `select` | JS `string` validated against `options` (`choice` is rejected in v2) |
| Domain scalar | `file`, `branch`, `agent` | Trimmed single-line JS `string` with domain completion in Chat `//` |
| Multi-value | `files`, `list` | JS `Array<string>` (comma-separated, quoted items, or JSON string array; bare `{{files}}` joins with `", "`) |

Rules:
- Argument names match `^[A-Za-z_][A-Za-z0-9_-]*$` and cannot shadow built-in
  variables (`agent`, `profile`, `model`, `project`, `branch`, `repo`, `date`)
  or `mako`.
- Hyphenated or JS-reserved argument names (e.g. `my-file`, `default`) are read
  as `args["my-file"]`.

## 4. Markup, Control Flow & `{@use}` Composition

- **Interpolation**: `{{name}}` inserts an argument or built-in variable;
  `{{expression}}` evaluates a JavaScript expression (supports `await`). Plain
  text stays text, `null`/`undefined` becomes empty, and objects serialize to JSON.
- **Conditionals**: `{#if cond} ... {:else if cond2} ... {:else} ... {/if}`
- **Loops**: `{#each list as item, i} ... {:else} ... {/each}` (`list` can be
  any iterable, including `files`/`list` args, or an integer count).
- **Local bindings**: `{@const x = expr}` (scoped to its enclosing block).
- **Snippets**: `{#snippet name(a, b)} ... {/snippet}` invoked with `{@render name(1, 2)}`.
- **Composition (`{@use}`)**: `{@use targetName key=expr flag=true}` invokes
  another resolved meta prompt (`await mako.use(...)`) and inserts its rendered
  output inline. Enforces max nesting depth 4 and cycle detection.
- **Exhaustive Match (`{#match subject}`)**:
  - Patterns: bare word, `"quoted"`, numeric ranges (`1..=3`, `1..3`, `3..`,
    `..=10`), `|` alternation, `_` / `{:else}`.
  - **Must be exhaustive**: every `select` option or both `true`/`false` must be
    covered (or include `{:else}`). Impossible patterns are rejected at validation time.
- **Raw blocks**: `{#raw} ... {/raw}` preserves literal `{{...}}`, Svelte tags,
  and ` ```js ` fences (supports nested `{#raw}`/`{/raw}` pairs).
- Standalone lines containing only tags are stripped so control blocks leave no
  blank lines.

## 5. Common Pitfalls

- Using legacy `type: choice` instead of `type: select` -> rejected in v2.
- Non-exhaustive `{#match}` on a `select` or `boolean` arg -> rejected.
- Setting `rest: true` on a non-last argument or on an unsupported type -> rejected.
- Adding unknown frontmatter keys (outside `description`, `agents`, `tags`, `mode`, `args`) -> rejected.
- Shadowing a built-in variable or `mako` with an argument name -> rejected.
<!-- mako-managed-skill -->
