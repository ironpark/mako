# Changelog

Highlights for mako users. See [GitHub Releases](https://github.com/ironpark/mako/releases) for downloads, full release notes and versions before v0.23.0.

## [v0.40.1] — 2027-01-01

### Multi-hop relayed computers on Android and daemon

- Fixed starting a new session on a relayed computer in the Android app: opening **New session here** from a relayed computer now keeps that computer selected instead of falling back to a directly linked peer, and relayed computers are selectable in the computer picker (labeled with their relay path).
- Enabled relayed computers consistently across Android **Account usage**, **Routines**, **Search**, project session launch actions, multi-node indicators and the background connection count.
- Backfilled missing relayed node agents, projects and protocol revision during daemon peer merges even when a local mDNS or untrusted sighting carried a newer timestamp, and fired watch updates when relayed metadata arrives.

## [v0.40.0] — 2027-01-01

### Agents across projects and computers

- Agents can message agents in another project once you allow it, both on this computer and on another (`#380`, `#383`, `#387`).
- Agents can start a new agent in another project once you allow it, locally (`#388`) and on another computer (`#390`). Before anything runs, the desktop and Android cards show the target computer, folder, agent, profile, model, worktree branch and base, sandbox mode, YOLO warning and task, and re-verify the launch settings right before start.
- Detached approval cards stay attached to their session until answered (`#381`), and permanent cross-project permissions can be reviewed and revoked in **Settings**.

### Multi-computer mesh and reliability

- Replaced hop-only route expiration with Babel-style route sequence numbers (`route_seq`, protocol rev 113) so a computer that goes away drops within a second instead of counting up to eight hops, and confirm unchanged state on keepalive pings without resending snapshots.
- Multiplexed peer streams over a 2-lane fair wire mux, and guarded live inbound control links so silent or discarded fallback legs cannot supersede an active LAN or overlay connection.
- Stopped counting daemon-shutdown render cancellations as consecutive plugin crashes, and preserved shell whitespace in policy parsing.

### Desktop GUI, Git and settings

- Fixed a stack overflow when opening a remote node's file browser, kept draft attachment strips to one row (`#382`), kept agent row titles in place (`#384`), refined Git tab rules and list notes (`#385`), wrapped provider host and variable lines (`#386`), and made provider variables selectable while capping long model labels (`#389`).

### Dependencies and CI

- Updated `ggui` to v0.49.0 (`cmd/ggui` v0.29.0, `ggfx` / `ggwd` v0.13.0 under `github.com/ggstaxx`, `zzfx` native renderer and macOS webview file picker `#357`), `ggcode` to v0.4.0, `homun` to v0.17.0, `creack/pty` to v1.1.25 and `omp-rpc`.
- Upgraded CI test tooling to `ggstaxx/tools@v0.6.0` with schema v4 incremental indexing.

## [v0.39.0] — 2026-12-31

### Several computers: less sent between them

- A computer tells the others what changed since they last heard from it, rather than its whole state each time. With 100 sessions, a fifth of them working, that is 0.6 KB instead of 12 KB (`#373`).
- Sessions of a computer the others reach themselves are no longer passed on to them. Eight computers linked to one another sent a third as many updates and a fifth as much data; the more computers, the more it saves. When a direct link goes, the sessions stay listed while another computer takes over (`#376`).
- A reply being written on another computer is sent as what is new of it. An 8 KB reply took 17 KB instead of 688 KB (`#372`).

### Conversations and terminals of other computers

- A long conversation opens with its last messages at once, on the desktop and on Android, and the rest follows (`#374`).
- A terminal tab of another computer that has been out of sight for 30 seconds stops receiving what its program draws. Opened again it shows at once and catches up. What a program copies meanwhile reaches the clipboard when the tab shows again, unless much was printed since (`#375`).

Update every computer to get all of this. Those still on an older version keep working with the new one, and are sent what they were before.

### Files

- A large file no longer loses its syntax colours on a slow or busy computer (`#377`).

## [v0.38.0] — 2026-12-31

### Android: a new design

- Rebuilt the app around four places (**Now**, **Projects**, **Computers** and **Settings**) over one bar. **Now** lists what waits for you, what is working and what ended since you last looked, and answers approvals and simple questions where they are listed.
- An answer is held for four seconds and can be taken back. A call that cannot be undone says so, is allowed by holding the button down, and is no longer allowed from its notification.
- **Computers** draws the way to each computer, including those reached through another. A project of several folders narrows to one of them, and its folders can be edited as on the desktop.
- Chat, terminal and changes are views under the session's name, and what the agent waits for stands over the composer. A new session starts from a prompt and a sentence whose words you tap to change.
- Titles, notes and actions share one header that shrinks as you scroll. Spacing, corners and shadows follow one set of measures in the light and dark themes.

### Android: changes, code and gestures

- A changed file unfolds in its list into what changed in it, with line numbers. Code is coloured in diffs, code blocks and the file viewer.
- Swipe between a project's views. In **Now**, swipe a session right to pin it, or one that ended left to mark it as seen.

### Android: languages

- Added Japanese, Simplified Chinese, Spanish and German to English and Korean. Choose one in **Settings ▸ Language** on Android 13 and later; earlier versions follow the phone.

## [v0.37.0] — 2026-12-30

### Branding and icons

- Refreshed desktop, system tray, Android adaptive/monochrome launcher, and Android notification icons with the new optically centered Mako twin-tail mark in the aurora gradient on dark slate (`#0B1120`).

### GUI and mathematics

- Moved TeX mathematics typesetting from the embedded `texmath` crate/package to `ggstaxx/ggtex`, removing the bundled `ratex.wasm`, KaTeX fonts, and Rust toolchain requirement (`#369`).
- Added accessible names to custom icon/spinner buttons to satisfy `ggui vet` `missingname` checks.

### Dependencies and CI

- Updated `ggui` to v0.46.0 (bringing `svgx` v0.6.0 adaptive SVG media queries, reactive helpers, and broad rendering/UI performance and safety improvements) and `cmd/ggui` to v0.27.1.
- Migrated GitHub Actions workflows and test tooling to `ggstaxx/tools@v0.3.0` with unified `.github/testtools.yaml` (`#371`).

## [v0.36.0] — 2026-12-30

### Agent instructions

- Added managed agent instruction templates (`~/.mako/instructions/*.md`) in **Settings ▸ Agents ▸ Instructions** with pure template control flow, `{@use}` partials, P2P sync, assembled preview, and native prompt delivery for Claude Code, Codex, Antigravity, Pi, and OMP (`#364`).
- Deliver instructions to resumed conversations (`#366`), keep built-in instruction text current when switched off (`#367`), and preserve a project's own Codex `developer_instructions` (`#368`).

### Sidebar, teams, and sessions

- Call meta prompts directly from a new session's first prompt (`#341`), archive chats and projects from the foot of the sidebar (`#345`, `#352`), and highlight finished and merged agent rows (`#344`, `#346`).
- Show, reorder, and join agent teams in the sidebar by dragging, and move sessions while they are working (`#343`, `#347`–`#351`, `#355`, `#358`).
- Added permission-mode selection for Claude cloud sessions (`#353`) and refined loose-chat handling and notifications (`#354`, `#362`).

### Chat, media, and syntax

- Report which remote node and stage failed when a request cannot reach a peer, automatically retry failed chat reads with backoff, and settle "Sent" messages accurately across sliding transcript windows (`#370`).
- Adopted streaming GIF, APNG, and WebP playback from `ggui` v0.44.0 (removing `imganim`), smoothed chat movement when attaching images (`#363`), and moved 18 core syntax highlighters to `ggstaxx/ggcode`.
- Treat Antigravity's non-blocking `reviewing` artifact state as idle so incoming inter-agent messages deliver without waiting for artifact dismissal.

### Performance, reliability, and dependencies

- Cut daemon and GUI allocation/polling overhead across watch polls, compositor offload layers, COW snapshots, and bounded message histories; hardened p2p dial/close handling and session-store leases (`#356`, `#360`).
- Updated `ggui` to v0.44.0, `ggfx` to v0.22.0, `ggcode` to v0.1.1, `ggpdf` (`#361`), `ivnp` to v0.21.0, `elegant-mermaid` to v0.2.0, and `omp-rpc`.

## [v0.35.0] — 2026-12-28

### Claude cloud and agent teams

- Start `claude cloud` sessions from a new session or directly from agents (`#333`), attach files to cloud sessions (`#337`), and display cloud session progress in the sidebar row (`#336`, `#339`).
- Stack spawned agent threads into a collapsible **Team** group below the main agent with live progress updates (`#338`), and fill agent rows with job progress and remaining time (`#310`, `#312`).
- Agents check whether another agent has already claimed a pull request before taking it (`#318`).

### Workspace, files, and chat

- Preview PDFs directly in file tabs (`#334`), and keep separate file tabs for each folder of a merged project.
- Preserve unstarted new sessions across restarts (`#326`), drag and group new sessions in the sidebar alongside agents (`#304`, `#317`), and display slash commands together with their output as one row.
- Show picked agent avatars in the agent menu under a chat (`#335`), bring the right details panel, image viewer, and scoped dialogs to secondary Space windows, and let plugins ship icons for their own blocks (`#309`).
- Set default app icons for desktop and Android.

### Performance and memory

- Lowered `mako-gui` memory retention and allocation churn: coalesced daemon watch polls, isolated sidebar project tree and per-row agent updates, shared cached offloaded dock borders, bounded unmounted chat transcripts, plugin block caches, SVG flipbooks, and GPU image caches, allocated large preview and backdrop textures unmanaged, and expired idle browser profile cookie caches.
- Improved responsiveness across incremental syntax highlighting, streamed Markdown replies, bulk git discards/stats, remote SSH file reads (`#330`), and Android conversation updates.

### Reliability and dependencies

- Hardened daemon, plugin, git, SSH, p2p, ACP, Codex, and Android error handling, UTF-8/emoji boundary safety, workspace and settings durability, and secret redaction in diagnostics.
- Updated `ggui` to v0.37.1, `ggfx` to v0.18.0, and `ggui` CLI to v0.26.1.

## [v0.34.0] — 2026-12-26

### Search and navigation

- Pull down over the sidebar (on macOS trackpads and Wayland), press `Cmd+Shift+K` / `Ctrl+Shift+K`, or run **Search chats** from the command palette to search across every chat and jump directly to matching messages.
- Hold `Cmd` and scroll the wheel on macOS to move between spaces, while web views, zooming blocks (`graph`, `timeline`, `canvas`), dialogs, and an open chat search keep the wheel.

### Sessions, projects, and spaces

- Sessions stay in the space they were started in — including branches, forks, rewinds, races, and subagents — stored in a dedicated `sessions` CRDT field shared across the desktop app, `mako layout`, and Android.
- Dragging a chat to another project previews the move right away; busy chats (working, waiting, running background commands, or with active subagents) queue and move automatically once quiet for two seconds, with **Cancel move** in the menu, notice, or by dropping back on the original project (protocol revision 98 `busy` error code).
- Agents now offer **Delete chat** in their menu with an **Undo** notice, prompting first whenever Undo would lose active work, child sessions, or non-reopenable chats.
- Chats outside any project are grouped under **No project**, offered first in the new session folder menu (with **Home folder** on SSH hosts), and local chats can be moved out via **Take out of project**.
- `Cmd+Z` / `Ctrl+Z` now also undoes removing folders, projects, owners, ungrouping, and deleting spaces in order, while leaving undo to focused plugin and panel web views.

### Chat and dependencies

- Show an **"Image copied"** notice when copying an image from chat.
- Updated `ggui` to v0.36.0, `ivnp` to v0.20.0, and `omp-rpc`.

## [v0.33.0] — 2026-12-26

### Settings

- Rebuilt the settings window with clearer groups and wider pages: background, effects, Chat and Terminal are under **Appearance**.
- Profiles inherit their agent's settings unless they set their own, with inherit, on and off for each switch.
- Agents and profiles can have an avatar of their own: a bot in a colour, or a picture.
- The settings' search finds installed plugins.

### Sessions and sidebar

- Drag a session onto another project to move it there with its conversation. Claude Code, Codex and agy resume it; other agents have it handed off.
- `Cmd+Z` brings back the session closed last, `Cmd+R` renames the one you are in, and `Cmd+1` to `Cmd+9` go to the sidebar's agents. Press an agent's number again to hide it.
- Drag the sidebar's pages and agents into your own order, and its list of pages taller.
- Automatic session titles follow the current topic and stay short.
- Each space keeps its picked project.

### Chat

- Draw and comment on attached images before sending them, and attach files dropped anywhere on a chat or a new session.
- Choose whether a message to a working agent steers its turn or waits for the next one, under **Settings ▸ General ▸ Messages to working agents**. `Cmd+Enter` does the opposite for one message.
- Images that tools give back show in the chat, and can be copied with `Cmd+C`.
- Chats stay at the latest message, with a setting for auto-scroll.
- Force click a word to look it up on macOS, in a conversation or the message box.

### Agents and plugins

- Claude Code reports its turn state, permission mode, model and effort directly, and agy takes messages through hooks instead of a sidecar.
- Swipe between a plugin's options and a panel's tabs. Plugins show their own icon on tabs and badges.
- ACP agents report tokens for each model call (`acp-go` v0.10.0). Input and output tokens of agents that only report them at the end of a turn are not counted until those agents are updated.

### Terminal

- Updated `gostty` to v0.2.0 (Ghostty `vt-1.1.0`): fixes crashes and hangs when resizing or scrolling a screen full of graphemes or hyperlinks, and starts on Linux arm64 with glibc 2.17 and newer. On macOS, `clear` no longer leaves the old screen in the scrollback, and a triple click selects the whole line, spaces included.
- Shaders stay inside their own surface instead of showing over the tabs above a terminal.

### Fixes

- Typing and swipes keep going while agents work.
- A plugin's web view and an agent's browser tab are drawn in one place at a time, so neither goes blank.
- Two peers that dial each other at once keep the winning connection.
- Android offers the release page when its update check fails.

## [v0.32.3] — 2026-12-24

### Reliability

- Fixed daemon watch stream teardown (`streamHangup.finish`) to use graceful `Close()` instead of abortive `Hangup()`/`Reset()` on normal or domain-error completion, preventing IVNP `FlagReset` from dropping in-flight terminal frames (such as `BlockUpdate{Gone: true}` or `WriteError`) before remote peers read them (superseding unpublished `v0.32.2`).

## [v0.32.2] — 2026-12-24

### Dependencies and reliability

- Updated core Go dependencies: `github.com/ironpark/ggui` to v0.35.5 (WebView input/focus fixes), `github.com/ironpark/ggrep` to v0.10.0, `github.com/ironpark/homun` to v0.16.1, `github.com/ironpark/svgx` to v0.5.0, `gosuda.org/ivnp` to v0.19.1, `dot2svg` to v0.2.3, `go-mermaid` to v0.4.3, `elegant-mermaid`, and `omp-rpc`.
- Skipped background WebExtension profile initialization on startup when no browser extensions are enabled, avoiding unnecessary WebView controller setup and UI posts.
- Updated the release workflow to verify and warn instead of blocking publication when GitHub Actions cancels `smoke-macos` before any step starts due to hosted macOS arm64 runner capacity shortages (superseding unpublished `v0.32.1`).

## [v0.32.1] — 2026-12-22

### In-app browser

- Added native macOS 15.4+ WebExtension (MV2/MV3) support for the in-app browser under **Settings ▸ General ▸ Browser extensions** via `ggui` v0.35.3: install unpacked extension directories or `.zip`/`.xpi`/`.crx` archives, toggle extensions, inspect permissions/errors, open options pages, and launch extension action popups directly from the browser toolbar.
- Updated `github.com/ironpark/ggui` to v0.35.3 with Chrome/Firefox WebExtension compatibility shims (`runtime.onUpdateAvailable`, `storage.session`, `browser`/`chrome` global protection, and `tabs.getCurrent()` popup context fix) so password managers like Proton Pass render at their intended popup dimensions.

### Packaging and reliability

- Replaced `modernc.org/sqlite` in `internal/sys/browserprofile` with zero-CGo system `libsqlite3` loading via `purego` (`/usr/lib/libsqlite3.dylib`, `libsqlite3.so.0`, `winsqlite3.dll`), keeping `mako-gui` lightweight and restoring `TestDependencyBoundaries` (superseding the unpublished `v0.32.0` tag).

## [v0.32.0] — 2026-12-21

### In-app browser

- Added external browser login profile sync under **Settings ▸ General ▸ Browser login profile**: select a profile from Zen, Firefox, Chrome, Chrome Canary, Brave, Arc, Microsoft Edge, Chromium, or Vivaldi to inject non-expired login cookies (including `HttpOnly`, `Secure`, and `SameSite`) directly into Mako's in-app WebView via `ggui` v0.34.0.
- Supports isolated read-only cookie DB snapshots (no browser lock contention), optional domain suffix filtering, automatic sync on tab open, manual sync/clear actions, and an opt-in **Share with agent browser** toggle that preserves per-tab proxy and loopback isolation.
- Kept inline session browser panels open when switching between Terminal and Chat modes, and preserved Terminal mode when docking a browser tab back to a session.

### Shaders and appearance

- Added WGSL post-processing shader chains independently configurable for Terminals, Chat, and Window under **Settings ▸ Appearance ▸ Shaders**, including 49 built-in presets (Mako presets plus ported `tron-terminal` WGSL shaders), `previous(uv)` feedback frame support, terminal cursor telemetry for cursor-reactive effects, and custom `.wgsl` file loading.

### Networking

- Updated `gosuda.org/ivnp` to v0.16.5 and `github.com/ironpark/ggui` to v0.34.0.

## [v0.31.2] — 2026-12-20

### Android

- Fixed the Settings → App updates screen failing with an oversized response error (`update_too_large`) when checking for updates: the updater now queries GitHub's single-release `releases/latest` endpoint first (~90 KiB) instead of listing 30 releases (which exceeded the 2 MiB limit), falling back to a 10-release list (8 MiB limit) only if the latest release omits an Android APK.

## [v0.31.1] — 2026-12-20

### Reliability and UI

- Updated `ggui` to v0.33.2 with extensive concurrency, focus, drag/scroll, overlay and webview fixes, and updated chat/diff find jump tracking to rely on `ScrollController.JumpToKey` convergence without cancelling deferred offset updates mid-paint.
- Fenced evicted and cleared QuickJS compiled cache handles (`qnggcache`) against late background AOT RegExp JIT writes during plugin shutdown and cache clearing.
- Unified plugin and built-in GUI workspace context, block chrome hooks, sidebar page registry and Space-window `file`/`diff` open intents so Space windows open plugin files and diffs locally in the active window.

### Code search and architecture

- Updated `ggrep` to v0.5.0 (AVX-512 byte-search kernels, batched `RefreshStrict` and zero-copy Windows mmap index generations) and included `.idx.head` files in `codesearch.Pool.ClearCache`.
- Streamlined internal `agent`, `metaprompt`, `plugin` and `blockview` interfaces and consolidated E2E suites under `e2e/core` and `e2e/gui`.

## [v0.31.0] — 2026-12-19

### Git and reliability

- Git status, history and scoped changes now load together in a single bundled snapshot (`GitSnapshot`), and remote Forge branch status fetches pull requests and CI runs in a single peer RPC (`ForgeBranchStatus`).
- The Git panel now renders local Git state immediately while loading Forge status, commit details and Auto-fix asynchronously in a separate pass, preventing slow or stalled Forge/Git backends from tripping the plugin wall-time limit and restarting `mako-git`.
- All plugin host Git, Forge, HTTP and decision I/O is now strictly bounded inside each call's wall-time budget.

### Code exploration and performance

- Added `mako.fs.grep` to both Code Mode (`run_mako_script` / `search_mako_api`) and Meta Prompts (`//name`), backed by `github.com/ironpark/ggrep` v0.3.0 with a persistent mmap trigram index cache and project-root sandboxing.
- Switched internal regular expression matching to `ggrep` and enabled Go SIMD builds (`GOEXPERIMENT=simd`) across desktop and Android targets.

### Settings and UI

- Unified agent and GUI settings handling and moved JavaScript compiled script cache management to the daemon.
- Fixed SVG text labels so they scale only with image zoom rather than double-scaling with UI zoom.

## [v0.30.0] — 2026-12-19

### Before upgrading

- If you still use v1 prompt templates or plugins, run `mako meta migrate` or `mako plugins migrate` with v0.29.0 before upgrading. This release removes both commands and the built-in `migrate` meta prompt.

### Chat and agents

- Adjust the font size of conversations and the message box under Appearance → Interface. The setting leaves terminal text and the rest of the interface unchanged.
- See the active model and reasoning effort in chat, and choose planner and executor models for agy Orchestrator.
- Agent and profile settings now align fields and switches and collapse unused space when options are hidden.
- Review requests to save meta prompts or change the layout in approval cards while the session continues.

### Code Mode and JavaScript

- Run Code Mode scripts from files, chain operations with pipeline helpers and search multiple API namespaces together.
- Adjust JavaScript runtime limits and clear the compiled script cache in Developer settings.

## [v0.29.0] — 2026-12-19

### Android

- Open active sessions directly from Home, search sessions, and choose a folder on the target computer when starting a session.
- Preview a running service in the in-app browser, edit files, inspect Git history and branches, and manage worktrees and routines.
- Resume or hand off sessions, message other agents, inspect running processes, and choose how much tool activity appears in chat.
- See which computer relays a session. A failed direct connection no longer marks a session offline while another route is available.

### Desktop and agents

- Open links in the built-in browser or your external browser. Agents can use browser tools and embed a browser in a chat block.
- Choose the model, reasoning effort, permission mode, session name and worktree base when starting a session.
- Use [Code Mode](docs/agent-mcp.md#code-mode-agent_mcp_mode) to script agent operations with JavaScript. Configure it globally or for an agent or profile.

### Connectivity and reliability

- Local peers can use verified LAN addresses. An authenticated incoming connection now completes a pending connection attempt to the same peer.
- Chat requests and session updates try the active LAN route first. If a new stream stalls, the client tries other available routes before sending the request.
- Switching agents now checks the target's sandbox restrictions before carrying over SSH access from the previous session.

## [v0.28.2] — 2026-12-17

### Reliability & Security

- Shell policy checks now treat trailing-line and comment-only commands as non-simple so allow rules never auto-approve commented lines.
- Session approval completion now requires an active approval on a running session, preventing empty-ID completion calls from altering idle or exited session status.
- Serialized concurrent session title updates and handoff acknowledgements through the store commit path, and preserved concurrent same-sequence and initial checkpoints across disk writes.
- Hardened cron routine scheduling against large-step integer overflow, preserved shorthand schedule strings (`@hourly`, `@daily`, `@weekly`), and fixed pre-1970 `@every` alignment.
- Fixed layout document parsing when retiring blocks inside rows or columns, rejected `NaN`/`Inf` resize values in patches, and clamped out-of-bounds rope offsets and columns safely.

### Dependencies

- Upgraded `acp-go` to `v0.9.0` (including ACP v2 optional usage patches), `ggui` to `v0.32.0` (CLI `v0.25.0`), `ggfx` to `v0.14.0`, `ggwd` to `v0.10.0`, `homun` to `v0.6.0`, `svgx` to `v0.2.1`, and other Go dependencies.

## [v0.28.1] — 2026-12-17

### Android

- Sending from the chat no longer fails with `client_id … is another front-end's` after the route to a computer changes, for example when the phone starts reaching it through another computer. The terminal was not affected.
- A computer that is offline no longer disrupts the session you are viewing on another one. Sessions of a computer that can't be reached stay listed as it last reported them, and a project's offline screen names only the computers that project is on.
- Loading the workspace from a computer whose link silently dropped no longer delays session and node updates. The workspace from a computer that goes out of reach stays shown, read-only, instead of regrouping every project.

### Connectivity

- A computer that is retried in the background shows as disconnected and retrying, instead of switching between connecting and disconnected on each attempt. Connecting is shown for the first attempt and when you choose Reconnect.
- The stale SSH control connection check now verifies that it removes the same socket it inspected.

## [v0.28.0] — 2026-12-16

### Chat

- Choose how much tool activity to show in **Settings → Appearance → Tool activity**. The new default, **Balanced**, groups calls between agent messages. Select **Verbose** to keep the previous detailed log, **Compact** to group consecutive calls of the same kind, **Quiet** to put a summary below each answer, or **Ghost** to hide routine calls. Questions, approvals and errors stay visible.
- Use the list button above a conversation to override the default for that chat. Expand a summary to inspect individual calls.
- Search loaded tool calls and their output in the main chat with `⌘F` or `Ctrl+F`. Prefix the query with `tool:`, as in `tool:go test`. Each matching call appears once, even in Ghost. Closing search restores the selected view.
- Removed redundant tooltips from the model and effort selectors.
- Copy any code block in chat or Markdown pages from the button in its top-right corner.

### Appearance

- Window and session backgrounds now support colour overlays as well as image overlays over text and controls, with adjustable opacity and eight blend modes. Images stay behind the interface by default.
- Animated SVG (SMIL and CSS `@keyframes`), animated GIF, and animated WebP images now play smoothly in Markdown pages, chat thumbnails and attachments, the Files preview pane, and the zoomable image viewer. Playback pauses automatically when scrolled offscreen or under reduced-motion settings.
- Upgraded `ggui` to `v0.31.0` and switched WebP decoding to pure-Go `go-webp/v2`.

### Sync

- Fixed fractional rank reordering (`crdt.Rerank`) to ignore non-canonical rank anchors, ensuring strict canonical ordering across workspace sync merges.

### Connectivity

- Peer session handoffs and reconnects now keep node standing steady without brief status drops, revalidate links after sleep or wake without tearing down healthy sessions, and avoid resetting overlay connections on secondary interface changes.
- Multi-path routing prefers IPv4 over virtual interfaces for mDNS and Tailscale discovery, probes local address hints in the background, and automatically upgrades `i2p` fallback links to direct LAN or overlay paths when reachable.
- Peers configured by hostname and port now resolve the hostname again after a disconnect, so they can reconnect when an address or key changes.
- SSH reconnects now check for stale control connections and limit how long those checks can block. A temporary loss of contact with the daemon triggers a recheck before sessions are reset.
- Android refreshes peer discovery when the app returns to the foreground, reconnects overlay links across WAN changes without dropping live LAN sessions, limits background `MulticastLock` holds to active discovery windows, and keeps persistent rotating node logs (`node.log` and `node.prev.log`). Connecting or disconnecting a split-tunnel VPN no longer resets all connections when the default route stays the same.
- Pairing links created in `relayed_only` mode now omit local addresses.

## [v0.27.1] — 2026-12-16

- Fixed a startup crash in the signed macOS app and restored execution of Wasmtime plugins.

## [v0.27.0] — 2026-12-16

- Added `mako doctor`, redacted diagnostic bundles, crash dumps and `mako config check` to help troubleshoot installations.
- Added `mako api`, layout controls and streaming events in NDJSON. Remote client actions require explicit opt-in.
- Added `mako open` with automatic forwarding for localhost URLs, atomic file transfers with `mako cp`, and forwarding for ports, sockets and SSH agents.
- Added OS service installation, idle-aware shutdown and resource limits for the daemon.
- Added JavaScript custom actions, cross-device command palette prompts, multi-step shortcuts and modal key bindings.
- Added ACP presets and session discovery, skill management through `mako skill`, and optional automatic session naming.
- Fixed theme colors in the desktop chat rail, context ring and status indicators. Android now typesets math in messages.

## [v0.26.1] — 2026-12-14

- Kept LAN sessions connected when the internet connection changed and restored discovery of disconnected Android peers.

## [v0.26.0] — 2026-12-14

- Type `@` in chat to choose project files and folders at the cursor. Selected paths appear as emphasized names and can be deleted in one keystroke.
- Open chat images in a zoomable viewer. Pinch to zoom on macOS and double-click or double-tap to reset the view.
- The Files tab shows Git status for files and folders. Issue and pull request descriptions open expanded and display embedded images.
- Moved message actions below the text on hover and improved spacing in compact chat, narrow windows and the Sonar process table.
- Fixed a Codex issue where the next message could go unanswered after an interrupt.
- Added chat search, message actions and zoomable image previews on Android.

## [v0.25.0] — 2026-12-14

- Added typeset TeX math in chat and Markdown pages, and updated Mermaid rendering with diagram controls.
- Fixed Markdown images in chat when the image lives on the session’s node.

## [v0.24.0] — 2026-12-14

- Added compact chat and adjustable conversation width. Repeated tool calls now share a row, and code highlighting stays stable while replies stream.
- Saved agent sessions can wake up to receive local or relayed messages.

## [v0.23.0] — 2026-12-14

- Introduced **Sonar** to inspect a session’s processes, identify background commands and stop tasks.
- Added a session dock with agent status and context usage. Open a spawned agent’s conversation alongside its parent chat.
- Grouped tool calls into a work log with call durations, structured command output and previews of images read by the agent.
- Added document previews and session search on Android, and preserved unsynced drafts.

[Unreleased]: https://github.com/ironpark/mako/compare/v0.40.1...HEAD
[v0.40.1]: https://github.com/ironpark/mako/releases/tag/v0.40.1
[v0.40.0]: https://github.com/ironpark/mako/releases/tag/v0.40.0
[v0.39.0]: https://github.com/ironpark/mako/releases/tag/v0.39.0
[v0.38.0]: https://github.com/ironpark/mako/releases/tag/v0.38.0
[v0.37.0]: https://github.com/ironpark/mako/releases/tag/v0.37.0
[v0.36.0]: https://github.com/ironpark/mako/releases/tag/v0.36.0
[v0.35.0]: https://github.com/ironpark/mako/releases/tag/v0.35.0
[v0.34.0]: https://github.com/ironpark/mako/releases/tag/v0.34.0
[v0.33.0]: https://github.com/ironpark/mako/releases/tag/v0.33.0
[v0.32.3]: https://github.com/ironpark/mako/releases/tag/v0.32.3
[v0.32.0]: https://github.com/ironpark/mako/releases/tag/v0.32.0
[v0.31.2]: https://github.com/ironpark/mako/releases/tag/v0.31.2
[v0.31.1]: https://github.com/ironpark/mako/releases/tag/v0.31.1
[v0.31.0]: https://github.com/ironpark/mako/releases/tag/v0.31.0
[v0.30.0]: https://github.com/ironpark/mako/releases/tag/v0.30.0
[v0.29.0]: https://github.com/ironpark/mako/releases/tag/v0.29.0
[v0.28.2]: https://github.com/ironpark/mako/releases/tag/v0.28.2
[v0.28.1]: https://github.com/ironpark/mako/releases/tag/v0.28.1
[v0.28.0]: https://github.com/ironpark/mako/releases/tag/v0.28.0
[v0.27.1]: https://github.com/ironpark/mako/releases/tag/v0.27.1
[v0.27.0]: https://github.com/ironpark/mako/releases/tag/v0.27.0
[v0.26.1]: https://github.com/ironpark/mako/releases/tag/v0.26.1
[v0.26.0]: https://github.com/ironpark/mako/releases/tag/v0.26.0
[v0.25.0]: https://github.com/ironpark/mako/releases/tag/v0.25.0
[v0.24.0]: https://github.com/ironpark/mako/releases/tag/v0.24.0
[v0.23.0]: https://github.com/ironpark/mako/releases/tag/v0.23.0
