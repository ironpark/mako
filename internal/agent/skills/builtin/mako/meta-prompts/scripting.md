# Mako Meta Prompt (v2) Scripting & Host API

Use this reference when a Meta Prompt needs shared-scope JavaScript/TypeScript
blocks, repository/session inspection (`mako.git`, `mako.fs`, `mako.session`),
streaming progress (`mako.status`), composition (`mako.use`), plugin tools
(`mako.tool`), decision triage (`mako.decide`), or multi-agent orchestration
(`mako.ask`, `mako.spawn`).

## 1. Shared-Scope JavaScript / TypeScript Blocks

In Meta Prompts v2, the entire prompt compiles into a single outer `async`
function body. Fenced `js`, `javascript`, `ts`, or `typescript` blocks share
lexical scope directly:

- **` ```js run ` (or `ts run`)**: executes statements directly in the shared
  outer scope and emits no output.
  - Top-level `const`, `let`, `var`, `function`, and `class` declarations are
    immediately visible to every subsequent `{{...}}` interpolation, control
    tag (`{#if}`, `{#each}`, `{#match}`, `{@const}`, `{@use}`), and script block.
  - Do **NOT** use `globalThis.x = ...` workarounds (legacy v1 pattern).
  - **Top-level `return` is forbidden** in `js run` (compile-time error); use
    `if`/`else` for conditional logic or a value `js` block to emit output.
  - Duplicate top-level `const`/`let`/`class` redeclarations (including
    colliding with an argument or built-in variable) are rejected at compile time.
- **` ```js ` (value block, without `run`)**: evaluates and inserts its result
  into the prompt output.
  - If it contains top-level `return` or `await`, it runs inside an `async` IIFE
    that closes over all outer `const`/`let` variables.
  - Otherwise, its final expression's completion value is inserted.
- Inside script blocks, `{{...}}` is NOT interpolated; read arguments and
  built-ins directly by name or via `args` / `vars`.

````markdown
```js run
mako.status("Reading repository status and staged diff...");
const status = await mako.git.status();
const diff = await mako.git.diff({ staged: true, maxBytes: 65536 });
const changed = status.files.map(f => f.path);
```

Branch: `{{status.branch}}` ({{changed.length}} changed files)

```js
return diff ? "```diff\n" + diff + "\n```" : "No staged changes.";
```
````

## 2. Host API (`mako.*`)

A frozen `mako` object is available inside scripts, `{{...}}`, `{@const}`,
`{#if}`, `{#each}`, `{#match}`, and `{@use}` arguments when executed by `makod`:

### Repository, Filesystem & Session Context (Read-Only)
- `await mako.git.status()` -> `{ branch, head, clean, files: [{ path, index, worktree }] }`
- `await mako.git.diff(opts?)` -> unified diff string. Options: `{ staged, base, paths, maxBytes }` (default cap 128 KiB, max 1 MiB; paths must stay relative inside repo, base/paths cannot start with `-`).
- `await mako.git.log(opts?)` -> `[{ hash, shortHash, author, date, subject }]`. Pass a limit number or `{ limit, base, path }` (default 10, max 100).
- `await mako.fs.read(path, opts?)` -> file text confined to the project root sandbox (pass `maxBytes` number or `{ maxBytes }`, default 256 KiB, max 1 MiB; symlinks escaping root and special files are blocked).
- `await mako.fs.glob(pattern)` -> sorted array of project-relative regular file paths matching glob including `**` (max 500 results; throws rather than look through more than 500 000 files and folders).
- `await mako.fs.grep(patternOrOpts, opts?)` -> `{ matches, files, count, truncated, cached }` fast cached code search across the project root powered by `ggrep` (persistent mmap trigram index; pass `(pattern, opts?)` or `{ pattern, paths, types, typesNot, globs, fixedStrings, ignoreCase, caseSensitive, wordRegexp, hidden, noIgnore, context, before, after, maxMatches, maxPerFile, filesOnly }`; `.git` and paths outside the project root are blocked).
- `await mako.session.info()` -> `{ sessionId, nodeId, agent, profile, model, project, branch }`
- `await mako.session.recent(limit?)` -> recent turns `[{ role, text }]` (default 6, max 30).

### Composition, Progress & Plugin Tools
- `await mako.use(name, args?)` -> renders another resolved meta prompt (max nesting depth 4, cycle-checked; same engine as `{@use name key=expr}`).
- `mako.status(message)` -> streams a real-time progress message frame to the GUI progress bar or CLI `stderr` (call before slow host calls).
- `await mako.tool(name, args?)` -> invokes a Plugin API v2 contributed MCP tool.

### Multi-Agent & Decision Orchestration
- `await mako.agents(agentOrOpts?)` -> `{ nodeId, agents }` where each agent/profile includes `allowMetaPrompt`, models, and effort levels. Pass `"claude"` or `{ agent: "claude", refresh: true }`.
- `await mako.spawn(optsOrPrompt)` -> spawns a Mako sub-agent session and returns `{ sessionId, agent, profile, name, project }`. Accepts `{ agent, profile, target, model, effort, yolo, name, project, prompt }` or shorthand `mako.spawn("claude:worker", "Prompt...")`. Rejects profiles with `allow_meta_prompt: false`.
- `await mako.ask(optsOrPrompt)` -> one-off non-interactive prompt without keeping a session alive (`{ agent, profile, target, model, effort, yolo, project, prompt, format, schema }`, shorthand `mako.ask("codex:fast", "...")`). Pass `format: "json"` or `schema` to receive a parsed JSON value directly. (Legacy `mako.prompt` was removed in v2.)
- `await mako.decide(opts)` -> calls the configured decision model (`{ state, type, options, criteria, levels, questions, provider, model }`). Shorthands:
  - `await mako.decide.choice(state, optionsOrCriteria, extra?)`
  - `await mako.decide.yes(state, instructions?, extra?)` (alias `mako.decide.noul`)
  - `await mako.decide.score(state, levelsOrCriteria, extra?)`

## 3. Workflow Mode (`mode: workflow`)

Set `mode: workflow` in front matter for orchestration meta prompts that perform
their work via `mako.spawn`, `mako.ask`, `mako.decide`, or `mako.tool` and do
not need to force an empty chat turn into the active session. When `mode` is
`workflow`, Chat clears the draft, attaches any spawned sessions, and surfaces
non-empty `output` as a summary notification instead of submitting a user turn.

## 4. Sandbox, Dry-Run & Repository Trust

- **Sandbox limits**: QuickJS (`qngg`), no direct OS/network access, 10s CPU
  budget (excluding `await mako.*` host wait), 128 MiB heap, 2 MiB stack, 5m
  wall timeout, 16 concurrent host calls (overridable in Developer settings).
- **Dry-run previews (`--dry-run` / Settings ▸ Automation ▸ Meta prompts preview)**:
  - Read-only host calls (`mako.agents`, `mako.git.*`, `mako.fs.*`,
    `mako.session.*`, `mako.status`, and nested `mako.use`) run live.
  - Side-effectful calls (`mako.spawn`, `mako.ask`, `mako.decide`, `mako.tool`)
    return deterministic stubs without executing side effects.
  - Every host call is recorded in the returned `trace` (`method`, `summary`,
    `stubbed`, `durationMs`).
- **Project `repotrust` gate**:
  - Static project meta prompts (`<repo>/.mako/meta-prompts/*.md` with text and
    bare variable substitutions only) run immediately without trust approval.
  - Project meta prompts with scripts, JS expressions, control flow, or `{@use}`
    are blocked (even in dry-run!) until approved via the GUI trust modal or
    `mako repo-trust allow <path>`. Trust is pinned to the file's SHA-256 hash.
<!-- mako-managed-skill -->
