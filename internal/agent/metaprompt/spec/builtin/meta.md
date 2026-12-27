---
description: Have the agent write a Meta Prompt (v2) from your description, and save it as you allow
agents: [agy, claude, codex, pi, omo, opencode]
tags: [builtin, authoring]
args:
  - name: text
    type: text
    required: true
    rest: true
    description: What the meta prompt is for, in your words
---
Write a high-signal, reusable Mako Meta Prompt (v2) from the description below,
and save it with the `save_meta_prompt` tool of the `mako` MCP server.

If existing meta prompts might overlap or be composed via `{#raw}{@use ...}{/raw}`, call
`list_meta_prompts` first. If the `mako` skill is available in your environment,
consult its Meta Prompts v2 references for additional patterns.

The description:

{{text}}

Design principles:

- **Decide without asking**: make one focused, well-scoped meta prompt that
  nails the description without bloating it with unrelated options.
- **Name, description, tags, and mode**:
  - Use 1–3 lowercase words joined by hyphens (e.g. `review-go`, `release-notes`),
    called as `//name` (`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`).
  - Write a crisp one-line `description` shown beside its name in Chat's `//` menu.
  - Add concise lowercase `tags` (e.g. `[review, git]`; `^[a-z0-9][a-z0-9_-]{0,31}$`,
    at most 16) when helpful for search and filtering.
  - Leave `mode` out (defaults to `prompt`) unless the meta prompt is an
    orchestrated multi-step workflow whose scripts perform the work via `mako.*`
    and may emit no final chat message (`mode: workflow`).
- **Minimal, well-typed arguments**:
  - Only turn things that genuinely vary per call into arguments; omit anything
    scripts or the agent can inspect directly via `mako.git.*`, `mako.fs.*`, or
    `mako.session.*`.
  - Use domain types whenever they fit: `file`, `files`, `branch`, `agent`,
    `list` — alongside `select` (never `choice`, which was removed in v2),
    `string`, `text`, `integer`, `number`, and `boolean`.
  - Mark only indispensable inputs `required: true`, give optional ones a
    sensible `default`, and write a clear `description` for every argument.
  - When the last argument accepts free-form text or a list of files/items, set
    `rest: true` (`string`, `text`, `files`, or `list`).
  - Leave `agents` out unless the description specifically targets certain agents
    or profiles.
- **Strong body & clean v2 scripting**:
  - Match the language of the description (e.g. Korean description → Korean
    prompt instructions).
  - Structure the output clearly: objective, concrete steps or constraints, and
    expected output format.
  - Prefer plain variable interpolation and conditional/`match` blocks over
    JavaScript blocks unless data gathering (`mako.git`, `mako.fs`,
    `mako.session`), composition (`{#raw}{@use}{/raw}` / `mako.use`), or orchestration
    (`mako.ask`, `mako.spawn`, `mako.decide`, `mako.tool`) is genuinely required.
  - In `js run` blocks, declare shared state with normal top-level `const`,
    `let`, `function`, or `class` — every later expression, tag, and block reads
    them directly (no `globalThis` workaround). Never `return` at top level of
    `js run`; use `if`/`else` or a value `js` block to emit a computed value.
  - Call `mako.status("...")` before slow `mako.*` calls so the user sees live
    progress.
- **Validate and save**:
  - Call `save_meta_prompt` with `name`, `content` (YAML front matter + body),
    `scope: "user"` (default) or `scope: "project"` (when the description asks
    for a repository-shared meta prompt under `.mako/meta-prompts/`), and
    `replace: true` only when updating an existing meta prompt or overriding a
    built-in.
  - If `save_meta_prompt` returns a syntax or validation error, fix the exact
    error and call `save_meta_prompt` again automatically.
  - Once saved, reply with the exact invocation syntax (`//name ...`). Note that
    project-scoped scripted meta prompts require repository trust approval
    (`mako repo-trust allow` or GUI trust modal) before running. If
    `save_meta_prompt` is unavailable, print the complete file and instruct the
    user to add it in Settings ▸ Automation ▸ Meta prompts.

## The Meta Prompt (v2) language

{#raw}
A Meta Prompt is a Markdown file named for how it is called: `review.md` is
`//review`. A name must match `^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`. Meta prompts
are resolved across three scopes in priority order: project
(`<repo>/.mako/meta-prompts/*.md`), user (`~/.mako/meta-prompts/*.md`), and
built-in (`//meta`, `//plugin`).

YAML front matter declares metadata and typed arguments; the body uses
Svelte-style markup with values in double braces `{{...}}` so single braces in
JSON and code stay plain text.

```markdown
---
description: Review changed files against a base branch
agents: [claude, codex:fast]   # agent or agent:profile; omit for every agent
tags: [review, git]            # lowercase [a-z0-9_-], up to 16
mode: prompt                   # prompt (default) or workflow
args:
  - name: files
    type: files
    description: Files to focus on (comma-separated or JSON array)
  - name: base
    type: branch
    default: main
  - name: depth
    type: integer
    default: 2
  - name: tone
    type: select
    options: [kind, blunt]
    default: kind
---
Review {{files}} against {{base}} ({{depth}} levels deep, {{tone}} tone).
You are {{agent}} ({{model}}) working in {{project}} on {{branch}}.
```

### Front matter & argument types

Allowed front matter fields are `description`, `agents`, `tags`, `mode`, and
`args`; unknown fields are rejected. Each argument supports `name`, `type`,
`description`, `required`, `default`, `options`, and `rest`.

- Argument names match `^[A-Za-z_][A-Za-z0-9_-]*$` and cannot shadow built-in
  variables or `mako`.
- Scalar types:
  - `string` (default): single line of text
  - `text`: multi-line text
  - `integer`: whole number (JS `number`)
  - `number`: floating-point number (JS `number`)
  - `boolean`: `true`/`false`, `yes`/`no`, `on`/`off`, `1`/`0` (JS `boolean`)
  - `select`: one of `options` (`choice` was removed in v2; always use `select`)
  - `file`: single file path (single line, trimmed)
  - `branch`: git branch name (single line, trimmed)
  - `agent`: agent or `agent:profile` target (single line, trimmed)
- Multi-value types (JS `Array<string>`):
  - `files`: list of file paths
  - `list`: list of strings
  - Pass as comma-separated items (`a.go,b.go`, quoting items containing commas
    like `"a,b.go",c.go`) or a JSON string array (`["a.go","b.go"]`).
  - With `rest: true` on the last argument (`string`, `text`, `files`, or
    `list`), `files`/`list` split on whitespace and/or commas outside quotes
    (or decode a JSON array).
  - Interpolating a multi-value argument by bare name (`{{files}}`) joins its
    items with `", "`; iterating with `{#each files as f}` iterates the array
    directly.

Built-in variables available in every meta prompt: `agent`, `profile`, `model`,
`project`, `branch`, `repo`, and `date`.

### Markup, control flow, and composition

`{{name}}` inserts an argument or built-in variable; `{{expression}}` evaluates
a JavaScript expression (supporting `await`) reading arguments by name or
`args["..."]` and built-ins by name or `vars["..."]`. Text is inserted as-is,
`undefined`/`null` as empty, and objects as JSON.

```svelte
{#if depth > 2}
Read every line.
{:else if depth === 2}
Read it carefully.
{:else}
Skim it.
{/if}

{#each files as file, i}
  {@const base = file.split("/").pop()}
  {{i + 1}}. {{base}}
{:else}
No files specified.
{/each}

{#snippet rules(strict)}
- Keep functions focused.
{#if strict}
- No TODOs.
{/if}
{/snippet}
{@render rules(true)}

{@use checklist target=base strict=true}
```

- `{#match subject}` matches a name or expression against `{:pattern}` arms
  (`word`, `"quoted"`, numeric ranges `1..=3` / `1..3` / `3..` / `..=10`, `_`,
  joined by `|`) and `{:else}`. Every possible value of a `select` or `boolean`
  argument must be covered.
- `{@const decl}` binds a constant in the current block scope.
- `{#snippet name(params)}...{/snippet}` and `{@render name(args)}` define and
  call reusable async markup helpers.
- `{@use name key=expr ...}` composes another meta prompt (`await mako.use(...)`)
  with typed arguments (max nesting depth 4, cycle-checked).
- `{#raw}...{/raw}` preserves its contents literally (nesting pairs of `{#raw}`
  and `{/raw}` match each other).
- Standalone lines containing only tags are stripped so control blocks leave no
  extra blank lines.

### Shared-scope JavaScript / TypeScript blocks

Fenced `js`, `javascript`, `ts`, or `typescript` blocks execute in a shared
outer `async` scope:

- **` ```js run ` (or `ts run`)**: executes statements directly in the shared
  scope and emits no output. Top-level `const`, `let`, `var`, `function`, and
  `class` declarations are directly visible to all subsequent `{{...}}` holes,
  control tags, `{@use}` arguments, and script blocks.
  - Top-level `return` is forbidden in `js run` (use `if`/`else` or a value
    `js` block instead).
  - Duplicate top-level `const`/`let`/`class` redeclarations (including
    colliding with an argument or built-in variable in the same scope) are
    rejected at compile time.
- **` ```js ` (value block, without `run`)**: evaluates and inserts its result
  into the output. If it uses top-level `return` or `await`, it runs as an
  `async` IIFE closing over all outer `const`/`let` variables; otherwise its
  last expression's completion value is inserted.

````markdown
```js run
mako.status("Checking repository status...");
const status = await mako.git.status();
const diff = await mako.git.diff({ staged: true });
```

Branch: {{status.branch}} (clean: {{status.clean}})

```js
return diff ? "```diff\n" + diff + "\n```" : "No staged changes.";
```
````

### Host API (`mako.*`)

Inside scripts and expressions, the frozen `mako` host object provides:

- `await mako.agents(agentOrOpts?)` — lists configured agents, profiles
  (`allowMetaPrompt`), models, and effort levels (`{ nodeId, agents }`).
- `await mako.spawn(optsOrPrompt)` — spawns a Mako sub-agent session and returns
  `{ sessionId, agent, profile, name, project }`.
- `await mako.ask(optsOrPrompt)` — runs a one-off non-interactive prompt
  (`{ agent, profile, target, model, effort, yolo, project, prompt, format, schema }`).
  Set `format: "json"` or `schema` for structured JSON output.
- `await mako.decide(opts)` — calls the configured decision model; shorthands:
  `mako.decide.choice(state, optionsOrCriteria, extra?)`,
  `mako.decide.yes(state, instructions?, extra?)`,
  `mako.decide.noul(state, instructions?, extra?)`,
  `mako.decide.score(state, levelsOrCriteria, extra?)`.
- `await mako.git.status()` — returns `{ branch, head, clean, files: [{ path, index, worktree }] }`.
- `await mako.git.diff(opts?)` — returns diff text (`{ staged, base, paths, maxBytes }`, default cap 128 KiB).
- `await mako.git.log(opts?)` — returns commits `[{ hash, shortHash, author, date, subject }]` (`{ limit, base, path }`, default 10, max 100).
- `await mako.fs.read(path, opts?)` — reads a regular file inside the project root sandbox (default cap 256 KiB; symlinks escaping the repo and special files are blocked).
- `await mako.fs.glob(pattern)` — lists sorted regular files inside the project root matching a glob including `**` (max 500 results; throws rather than look through more than 500 000 files and folders).
- `await mako.fs.grep(patternOrOpts, opts?)` — fast cached code search across the project root powered by `ggrep` (with persistent mmap trigram index; accepts `(pattern, opts?)` or `{ pattern, paths, types, typesNot, globs, fixedStrings, ignoreCase, caseSensitive, wordRegexp, hidden, noIgnore, context, before, after, maxMatches, maxPerFile, filesOnly }`, returns `{ matches, files, count, truncated, cached }`; `.git` and paths outside the project root are blocked).
- `await mako.session.info()` — returns `{ sessionId, nodeId, agent, profile, model, project, branch }`.
- `await mako.session.recent(limit?)` — returns recent turns `[{ role, text }]` (default 6, max 30).
- `await mako.use(name, args?)` — renders another meta prompt (max depth 4, cycle-checked).
- `mako.status(message)` — emits a real-time progress message to the client.
- `await mako.tool(name, args?)` — invokes a Plugin API v2 contributed MCP tool.

### Sandbox, Dry-Run, and Trust

Scripts execute in a sandboxed QuickJS runtime (5s CPU budget, 64 MiB heap, 5m
wall timeout for host calls). Plain meta prompts (text and bare argument/built-in
placeholders only) run in pure Go without QuickJS and need no trust approval.
Project-scoped meta prompts containing scripts, expressions, control flow, or
`{@use}` require repository trust (`mako repo-trust allow`) before execution.
Dry-run previews execute read-only `mako.*` calls while stubbing side-effectful
calls (`spawn`, `ask`, `decide`, `tool`) and recording a call trace.
{/raw}
