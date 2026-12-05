# Mako Plugin UI Component Catalog & Validation Rules (Plugin API v2)

All trees are validated strictly by `internal/wire/uiblock`. Raw hex colors are forbidden;
use tone tokens: `""`, `"muted"`, `"faint"`, `"accent"`, `"success"`, `"warning"`, `"danger"`.
All `ui.*` builders have strict per-component TypeScript option types in `@mako/plugin` (`mako.d.ts`).

## 1. Layout & Containers

- `ui.column(children, { gap, fill, ... })` / `ui.row(children, { gap, fill, variant, ... })` / `ui.stack(children)`
  - **`fill: true`** (root `column`/`row`/`split` ONLY): skips the outer frame scroll so you can pin a sticky top toolbar and scroll an inner `ui.scroll([...], { grow: 1 })`.
- `ui.toolbar(children, opts)` — shorthand for `ui.row(children, { variant: "toolbar", ... })`. Lifted into the window's chrome when it is the root's first child; drawn inline elsewhere.
- Revision 57 panel pieces: `ui.row(controls, { variant: "segmented" })` joins menus/buttons into one control; `ui.row(children, { onTap, size: "small" })` is a close-set list row; `ui.card(children, { variant: "section" })` is a frameless inset part of a panel (`size: "small"` for a heading) and `variant: "dashed"` a dashed "more" frame; `ui.tabs(value, options, { variant: "underline", labels })` shows a count beside each option; a `primary` button with `tone` is filled in the tone and a `secondary` one washed in it; `ui.checkbox(state, label, { tone, size: "small" })` colours and shrinks the box. A `ui.column`'s `gap: 0` is its default gap: use `ui.list(children, (c) => c)` for children with nothing between them.
- `ui.wrap(children, { gap })` — flex-wrap container (use for tags, chips, and link pills so they never clip horizontally).
- `ui.grid(columns, children, { gap })` — 1..6 equal columns per row (great for KPI stat cards).
- `ui.split(first, second, { direction: "horizontal"|"vertical"|"auto", ratio: 0.35 })` — resizable 2-pane split (`ratio` 0.1..0.9; `direction: "auto"` switches between horizontal at ≥ 640 px and vertical below).
- `ui.card(children, { gap, text, description, icon, tone, variant, badges, onTap, drag, dragGroup, dragFile, onDrop, dropAccept })` — `variant`: `"" | "primary" | "secondary" | "outline" | "ghost" | "danger" | "soft" | "section" | "dashed"`.
- `ui.scroll(children, { direction: "vertical"|"horizontal", maxHeight, grow, gap, variant })` — `variant: "follow"` pins scroll to the end (Revision 45).
- `ui.spacer({ grow })` — flexible empty space inside a `row` or `column` (defaults to `grow: 1`).
- `ui.list(items, (item, i) => node, { gap })`
- `ui.table(headers, rows, { variant, value, description, maxHeight, fill, contextMenu, onChange, onTap })`:
  - **Node rows**: `rows` is an array of `ui.row(...)` nodes (`variant`: `"compact"` | `"striped"`, sortable headers via `onChange` + `value: "<col>:asc|desc"`).
  - **Virtualized data rows (Revision 70)**: pass `TableDataRow[]` (`{ id, cells, tone?, badges? }`, up to 2 000 rows, ≤ 16 columns) as `rows` to render a virtualized gutter-scrolled table without burning the 2 000-node budget; `onTap` fires with the clicked row's `id`, `onChange` fires with the clicked column header, and `contextMenu` passes the row's `id` as `contextArg`.

## 2. Navigation, Menus, Dialogs & Disclosure

- `ui.tabs(activeValue, options, { key, variant, labels, onChange })` — `variant`: `""` (segmented), `"pills"`, `"underline"`; `labels` supplies per-tab count badges on `"underline"`.
- `ui.breadcrumb(segments, { key, onChange })` — clicking an ancestor fires `onChange` with its 0-based index string (`"0"`, `"1"`, ...).
- `ui.collapsible(title, children, { key, description, icon, tone, checked, onChange })` — `checked` = initial open state; `onChange` receives boolean.
- `ui.tree(items, { key, gap })` + `ui.treeItem(label, children?, { key, value, icon, tone, variant, checked, check, onCheck, badges, contextMenu, contextArg, onTap, onChange, drag, dragGroup, dragFile, onDrop, dropAccept })` — native tree with vertical indent guides, expand/collapse chevrons (`onChange` receives boolean), tap, `variant: "badge"` (tone on icon only + badge pill for `value`), tri-state checkbox (`check: "on"|"off"|"mixed"` + `onCheck`), trailing `badges`, `contextMenu`/`contextArg`, and drag-and-drop / outbound OS file drag.
- `ui.menu(face, items, { key, variant })` + `ui.menuItem(text, { key, icon, tone, disabled, checked, shortcut, onTap })`:
  - `face` is a label string or `{ text, icon }`; `variant`: `"" | "ghost" | "outline"`. Children must be `menu_item`, `divider`, or nested `menu` (max depth 2).
- `ui.contextMenu(key, items)`:
  - Declares a reusable non-rendered context menu (`menu` with `variant: "context"`, unique `key` across the tree). Reference it from any node via `{ contextMenu: key, contextArg: arg }` or `.contextMenu(key, arg)`; when an item is tapped, `contextArg` (or a `dag` / data-`table` row's `id`) is appended as the last argument to `onTap`.
- `ui.dialog(title, children, { key, description, variant, onChange })`:
  - Declarative modal dialog (`variant: "danger"` for destructive confirms; at most one per tree). `onChange` fires with `"dismiss"` on Escape or close; form values ride with button taps.

## 3. Controls, Text, Feedback & Structured Views

- `ui.text(str, { size: "small"|""|"large", weight: ""|"medium"|"semibold", variant: ""|"mono"|"caption"|"heading", tone, grow, badges, tooltip, dragFile, onTap })`
- `ui.icon(name, { size, tone, tooltip })` — use bundled Lucide names only (e.g. `book-open`, `folder`, `folder-open`, `folder-plus`, `file-text`, `search`, `plus`, `x`, `check`, `circle-check`, `shield-alert`, `network`, `tag`, `layers`, `sparkles`, `refresh-cw`, `arrow-left`, `chevron-right`, `chevron-down`, `git-branch`, `external-link`, `terminal`, `copy`). Avoid unbundled names like `alert-triangle`.
- `ui.pill(text, { tone, icon, variant, tooltip, dragFile })` / `ui.chip(text, { tone, icon, variant, badges, tooltip, dragFile, onTap })` — `variant`: `"soft" | "solid" | "outline"`.
- `ui.button(text, { key, icon, size: "small"|""|"large", variant: "primary"|"secondary"|"outline"|"ghost"|"danger", tone, weight, badges, disabled, tooltip, shortcut, dragFile, onTap })` — `text: ""` with `icon` renders a compact icon-only button.
- `ui.checkbox(state, label, { key, tone, size, disabled, onChange })` — tri-state checkbox (`"on" | "off" | "mixed"` or boolean; `onChange` fires `"on"` or `"off"`).
- `ui.radio(value, options, { key, direction: "vertical"|"horizontal", disabled, onChange })` — 1..32 options.
- `ui.slider(value, { key, min, max, step, text, disabled, onChange })` — numeric range (`min < max`).
- `ui.input(val, { key, placeholder, icon, variant: ""|"search"|"password", grow, autoFocus, debounceMs, onChange, onSubmit })`
- `ui.textarea(val, { key, placeholder, size: "small"|""|"large", variant: ""|"mono", autoFocus, debounceMs, onChange, onSubmit })` (`size: "large"` gives 14 lines).
- `ui.toggle(checked, label, { key, onChange })` / `ui.select(val, options, { key, onChange })`
- `ui.combobox(val, options, { key, placeholder, autoFocus, debounceMs, disabled, onChange, onSubmit })` (Revision 70):
  - Searchable filterable dropdown supporting up to 500 options. Typing filters inline; clicking an option fires `onChange`; pressing Enter snaps to the best match and fires `onSubmit`.
- `ui.log(lines, { key, caption, description, variant: ""|"follow", maxHeight, fill })` (Revision 70):
  - Virtualized rich-text log/output viewer (`widget.LinesKeyed`) supporting up to 4 000 `LogLine` entries (`{ id?, ts?, prefix?, text, tone? }`), cross-line selection & copy, local filter bar, copy-all button, and tail-follow (`variant: "follow"`).
- `ui.kv(items, { key, text, description, variant: ""|"compact"|"striped" })` (Revision 70):
  - Structured key-value metadata table supporting up to 64 `KVItem` rows (`{ key, value, tone?, icon?, mono?, copyable? }`) with `OverflowTooltip` and 1-click clipboard copy.
- `ui.alert(title, children?, { key, description, icon, tone, variant: "soft"|"outline"|"solid", onChange })` — callout banner (`onChange` shows a dismiss button firing `"dismiss"`).
- `ui.empty(title, children?, { key, description, icon, tone })` — centered empty-state placeholder.
- `ui.stat(label, value, { key, description, icon, tone, size, badges, onTap })` — metric/KPI tile.
- `ui.kbd(keys, opts)` — keyboard keycap(s) (`string` or up to 8 `string[]`).
- `ui.skeleton({ variant: "text"|"rect"|"circle", size, maxHeight })` — shimmering loading placeholder.
- `ui.progress(0..1, { variant: ""|"ring"|"spinner", tone, text })` / `ui.divider()` / `ui.code(text, lang, { maxHeight })`
- `ui.diff(lines, { key, diffFrom, diffTo, description, language, variant: "unified"|"split", maxHeight, onChange })` — inline syntax-highlighted diff viewer (up to 2 000 `DiffLine`: `{ op: "+"|"-"|" "|"@", text, oldLine?, newLine? }`; `onChange` fires with 0-based line index).
- `ui.markdown(md, { key, onLink })`:
  - Renders Markdown + local pure-Go Mermaid diagrams (zero network).
  - `onLink: ["handler"]` intercepts non-`http(s)://` links (e.g. `[Target](myplugin:path)`) and passes the target string to your handler, while `http(s)://` links open externally.

## 4. Universal & Interactive Node Options (Revision 70)

- **`tooltip` / `.tooltip(text)`**: explicit hover tooltip on any node (up to 512 runes, preferred over `placeholder`).
- **`description` / `.description(text)`**: explicit secondary description text on `alert`, `empty`, `stat`, `card`, `collapsible`, `dialog`, `diff`, `log`, `kv`, `table`, `chart`, `graph`, `canvas`, `timeline` (preferred over overloading `placeholder`).
- **`autoFocus` / `.autoFocus(on?)`**: focuses an `input`, `textarea`, or `combobox` once on initial mount (great for dialogs and search views).
- **`shortcut` / `.shortcut(spec)`**: keyboard chord on `button` or `menu_item` (e.g. `"mod+k"`, `"ctrl+shift+enter"`, `"f5"` — `"mod"` maps to `⌘` on macOS and `Ctrl` elsewhere). Dispatches `onTap` when pressed and appends a formatted shortcut hint to tooltips/menus.
- **`debounceMs` / `.debounceMs(ms)`**: client-side `onChange` debounce (0..5000 ms) on `input`, `textarea`, `combobox`. Typing fires debounced live `onChange` without flooding RPCs; pressing Enter cancels any pending debounce and dispatches `onSubmit` immediately.
- **`dragFile` / `.dragFile(path)`**: enables native outbound OS file drag (Finder / Explorer / X11 file manager) on `tree_item`, `card`, `row`, `button`, `chip`, `pill`, or `text`. Requires a clean absolute local path without `..` traversal segments; mutually exclusive with in-app `drag`.
- **Trailing badges & fluent node methods**: any node accepts `badges` (up to 8 `{ text, tone?, variant?, icon? }`, `variant` in `"soft" | "solid" | "outline" | "mono"`, text ≤ 32 runes), plus fluent methods `.badges([...])`, `.check(state)`, `.onCheck(name, ...args)`, `.contextMenu(key, arg?)`.

## 5. Visualization

- `ui.chart(type, series, { key, caption, description, labels, maxHeight, fill, onChange })`:
  - `type`: `"line"`, `"area"`, `"bar"`, `"stacked-bar"`, `"heatmap"`, `"sparkline"`, `"donut"`, `"pie"`.
  - Each series: `{ name, tone, values: [...] }` (1..4 series of up to 200 values; `heatmap` up to 16 series; `"donut"` / `"pie"`: 1 series of 1..16 non-negative values matching `labels.length`, labels ≤ 32 UTF-8 bytes).
- `ui.graph(nodes, edges, { key, caption, description, value, layout, minimap, maxHeight, onChange, onDoubleTap })`:
  - Interactive node-edge canvas (`layout`: `"force"` | `"hierarchy"` | `"radial"`, optional `minimap: true`, pan/zoom, click `onChange` with `node.id`, `onDoubleTap`).
  - `nodes`: `[{ id, label, group?, tone?, subtitle?, weight?, x?, y? }]` (≤ 120 unique IDs); `edges`: `[{ from, to, label?, tone?, dashed? }]` (≤ 400 edges).
- `ui.canvas(commands, { key, caption, description, width, height, maxHeight, fill, pan, zoom, onChange })`:
  - Sandboxed 2D vector canvas (up to 1 000 discriminated `CanvasCommand` objects: `roundRect`, `circle`, `line`, `bezier`, `text`, `icon`) using theme `CanvasTone` tokens only; `onChange` fires with clicked `hitId`.
- `ui.timeline(lanesOrSpans, { key, caption, description, value, maxHeight, fill, onChange })`:
  - Time-axis execution timeline (up to 64 `TimelineLane`s and 500 `TimelineSpan`s); zoom/pan ruler, `onChange` fires with clicked span `id`.
- `ui.dag(rows, detailNodes?, { key, value, contextMenu, maxHeight, onChange })`:
  - Virtualized commit/DAG graph with topological lanes and Bezier merges (up to 1 000 rows, keeping trees well under the 2 000-node limit!).
  - `rows`: `[{ id, parents, text, detail?, meta?, badges?, metaBadges?, tone?, strong?, icon? }]` (unique `id` ≤ 64 chars, ≤ 8 parents, `text`/`detail` ≤ 320 chars, `meta` ≤ 128 chars, ≤ 6 badges per row). `detailNodes` (up to 8 nodes) render beneath the selected `value` row.

## 6. Common Pitfalls & Validation Rules

- **Keys**: must NOT contain `/` or `#`, and must be ≤ 128 bytes. Always sanitize paths with a `safeKey(prefix, raw)` helper.
- **Form values**: inside `on[name](state, ctx, ...args)` submit handlers (including dialog confirm buttons), read live values from `ctx.values` by node path or unique trailing key because users may click Save without blurring an input first.
- **Context menus**: declare `ui.contextMenu(key, items)` once in the tree (unique `key`, never nested inside another menu) and reference it by `key` from rows/items instead of repeating menus per row; unknown `contextMenu` references are rejected.
- **Large datasets**: prefer data-driven virtualized components (`ui.log` up to 4 000 lines, `ui.table` with `TableDataRow[]` up to 2 000 rows, `ui.dag` up to 1 000 rows, `ui.kv` up to 64 rows) instead of building hundreds of `ui.row`/`ui.text` nodes to stay well within the 2 000-node / 512 KiB tree JSON limits.
- **Gesture-only calls**: use the current gesture handler's or command's `ctx.git.run(request)` and `ctx.window.*` for user actions. Read data in `load` and keep `render` free of Host API calls.
- **Chart/Graph byte limits**: truncate labels by UTF-8 byte length (`<= 32` bytes for chart labels; `<= 32` runes for badges), not just JS string `.length` (Korean characters are 3 bytes each in UTF-8!).
- **Root `fill: true`**: always pair `fill: true` with an inner `ui.scroll([...], { grow: 1 })` or `ui.split(..., { grow: 1 })` so tall content scrolls cleanly below your sticky header.
- **No external images**: `ui.markdown` blocks remote images for security; never depend on external image URLs.
<!-- mako-managed-skill -->
