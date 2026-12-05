# Agent Map (`agent-map`)

One place to see every agent on every machine: which ones need you, what the
rest are doing, and how they relate. It opens from the left sidebar and fills
the central area; while it is open, the window's right panel shows the
plugin's second block, the **Agent Inspector**, in place of Files and Source
Control.

## What it is for

- **Triage.** The inspector queues the agents that are blocked on you (an
  approval, a question, an error), longest wait first, with one click to the
  session. The palette command **Open the Agent Waiting Longest** does the same
  from anywhere.
- **Four views of the same sessions.**
  - **Map**: projects → agents → subagents as cards, a project a box around
    its own, with live status, branch/profile/approval badges, and the
    messages agents send each other as edges. Machines get a card each once
    there is more than one. The map opens whole; its own controls switch the
    layout and zoom. Drag a card to pin it; double-click to open its session.
  - **Board**: columns for *Needs you*, *Working*, *Idle* (and *Saved*).
  - **Timeline**: what each agent was doing when, with how long agents worked
    and how long they waited on you in the last 1h / 6h / 24h.
  - **Sessions**: a sortable table.
- **Facets and search.** Tabs with counts filter all four views (*Active* by
  default, so saved sessions stay out of the way); the search box matches
  session, agent, project, branch and machine.
- **An inspector** beside the views, in the window's right panel: the queue
  until something is picked, then the selected agent: why it is blocked, its
  latest conversation turns, details, lineage, and a field to message it in
  place. You can also start a subagent under it, and stop agents this plugin
  started.

Sessions that run without permission prompts take a plugin's message only if
you allowed that. For those, the text is put in the session's composer for you
to send.

## What it demonstrates

- **A sidebar view with an aside** (`aside = "inspector"` in `plugin.toml`):
  the map fills the central area and names the block the window shows beside
  it. In `main.ts` the two are one `block(aside)` registered twice, sharing
  sessions, events and actions; what is selected and the filter are kept in
  `shared`, which a handler of one block publishes and the other's `load`
  adopts.
- **A multi-module TypeScript entry** (`main.ts` + `lib/*.ts`): `lib/model.ts`
  is the logic without UI (merging, facets, history), `lib/views.ts` renders,
  `lib/i18n.ts` holds the EN/KO catalogs.
- **Plugin-wide events that wake the plugin** (`[[contributes.events]]`,
  `wake = true`, `mako.events.on`): status changes are recorded to `storage`
  while the block is closed, which is what the timeline draws.
- **Block subscriptions and refresh** (`subscribes`, `onEvent`, `refresh`) for
  a view that follows sessions as they change.
- **Sessions and mesh** (`sessions:read`): `mako.sessions.listSessions`,
  `mako.mesh.listNodes` / `listSessions`, `mako.sessions.readTranscript`.
- **Acting on sessions** (`sessions:write`, `fs:project`): `sendMessage` with a
  `ctx.window.draftMessage` fallback, `startAgent` with `parentSessionId`,
  `stopAgent` for sessions the plugin owns, `job.completed` to learn which
  those are.
- **UI vocabulary**: a toolbar lifted into the dock chrome
  (`chrome = "toolbar"`), `ui.graph` cards with per-node context menus,
  `ui.split`, `ui.tabs` with counts, `ui.table` data rows with sorting,
  `ui.timeline`, `ui.chart`, `ui.kv`, `ui.dialog`.
- **Untrusted text**: names come from agents and repositories, so everything
  shown is stripped of control and reordering characters and cut to the
  host's limits (see `sanitizeText`).

## Install

Copy this folder to `<plugin_dir>/agent-map/` and grant it:

```sh
mako plugins grant agent-map
```

The timeline starts recording from the moment the plugin is granted; time
before that shows as *before tracking*.
