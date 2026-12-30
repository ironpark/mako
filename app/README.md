# mako for Android

The Android app puts a phone on the mesh: it lists every session on your
computers, says when an agent there waits for an approval or has finished,
and opens a session's conversation and its terminal.

```
 ┌─────────── phone ───────────┐          ┌─────────── laptop ───────────┐
 │ app (Kotlin, Compose)       │          │ makod                        │
 │  └─socket─▶ node (Go, AAR) ─┼──IVNP───▶│ ├ claude  ~/api   (waiting)  │
 └─────────────────────────────┘          └──────────────────────────────┘
```

## How it works

- **A node of its own.** The app runs the same daemon `makod` is, built
  with gomobile from [`mobile`](mobile), its configuration and key in the
  app's private files. The phone joins the mesh over IVNP in outbound-only
  client mode (`ParticipationClient`, zero listening sockets): found by mDNS
  on the same Wi-Fi, or linked by `.b32.i2p` or a `host:port` address you
  add, such as a Tailscale name.
- **The protocol, as the desktop speaks it.** The app talks to its node on
  the node's Unix socket, in the protocol's frames
  ([docs/protocol.md](../docs/protocol.md)), with messages generated from
  [`proto/mako/v2`](../proto/mako/v2) as Java lite
  ([`buf.gen.yaml`](android/buf.gen.yaml)).
- **Trust, one way.** A computer serves the phone once it lets the phone's
  key in. **Ask to join** in the app's list of computers sends the request,
  which mako's window on that computer, or `mako allow <node>`, allows.
  Or **Scan QR code** reads the pairing code the computer shows in
  Settings ▸ Your devices ▸ Phones (or `mako pair` prints): the computer lets
  the phone in at once, and the phone keeps its address.
  The phone lets no one in: nothing on the mesh can run anything on it.
- **Chat on the phone.** Subagents start folded into one compact row showing
  active and ended counts. Expand it to open a subagent's conversation and
  tool activity, with active agents first, then go back to the main conversation. Type `/` to browse
  the session's slash commands; tapping one inserts it for you to send.
  Drafts survive tab switches, and a failed send keeps the text.
  Assistant messages render Markdown tables, clickable links, nested lists,
  quotes and code; wide tables and code blocks scroll horizontally.
  Mathematics written in TeX is typeset as on the desktop: `$x^2$` or
  `\(x^2\)` in a line of text, and `$$…$$`, `\[…\]` or a ```` ```math ````
  block for a formula on lines of its own, which scrolls sideways when it
  is wider than the message. A formula that is not TeX shows as written.
  Tool calls are a line each, an edit with how many lines it adds and takes
  out, and a run of three or more folds into a line that counts them and
  names their tools, as on the desktop: all but the last run start folded.
  An edit by itself is shown as what it changed (`ui/DiffCard.kt`). How much
  of this shows is set from the session's menu, which searches the
  conversation too.
- **Attach files.** The + under the composer picks files or photos,
  sends them to the session's computer (where they are kept for a day, as
  files dropped on the desktop are), and puts their paths in the draft for
  the agent. Images show as thumbnails over the composer, and in your
  messages, and open full size when tapped.
- **Links in the conversation.** A link to a path, absolute or relative to
  the session's project (`src/main.go:12`, `README.md#L40`), opens that file
  from the session's computer: images previewed, text at its line, folders
  in Project files. An address on that computer's loopback, such as
  `http://localhost:5173`, is forwarded through a tunnel to the same port
  on the phone (another, when that is taken) and opens in the browser; an
  image there is previewed in the app. Other addresses open as they are.
- **Answer questions.** A pending question opens the agent's live input in
  a panel over Chat. Tap to type, or use Enter, arrows and Space in the key
  bar for choices and multiple selections. The session menu's **Answer the
  agent** opens the panel when automatic detection is unavailable. Close
  the panel to return to the conversation without discarding the draft.
- **Project files.** Open **Project files** from the session menu to browse
  folders on that computer, show hidden files, preview text, Markdown and
  images, and copy a file path. Search by name or contents across the project;
  a content match opens at its line. **Git changes** lists changed files and
  opens a colored diff, including renames and deletions. Large text files and
  images have explicit preview limits.
- **Four places.** The app opens on **Now**; **Projects**, **Computers**
  and **Settings** are beside it in a bar at the bottom that neither moves
  nor changes, with how many sessions wait for you on the first and a new
  session next to it. A search over them all finds projects, sessions and
  the rest. The look is one set of tokens (`ui/Theme.kt`): colour says a
  status and nothing else, what you can do is in ink, and lists are type
  and space rather than cards.
- **Now** is what is worth opening the app for: what waits for you, the
  first of it open to be answered and the rest a line each; what is at
  work, with how far its agent says it is; what ended since you looked,
  gone through one at a time with **Catch up**, which shows the last reply
  and the pull requests the agent told of; and the rest, the pinned first.
- **An answer is held for a moment.** Allowed or denied, from Now or in the
  session, it goes out after four seconds, or as the app is left, and can be
  taken back until then (`AnswerQueue.kt`): nothing has run yet. A call that
  deletes, discards, publishes, runs as the administrator or runs what it
  downloads says so and is held down for instead of tapped, is not answered
  by a swipe, and is allowed from the app rather than from its notification.
  That is the app's own reading of the command (`ApprovalRisk.kt`), as the
  protocol says nothing of it: it only ever adds a step, and what it does
  not recognise is not called safe.
- **Projects** are the desktop's, where a workspace (docs/protocol.md,
  Workspaces) holds spaces, projects, names, looks and pins, one space at a
  time or all. A project opens on its sessions, its files and what has
  changed in them on each computer, and its panels. One put together of
  several folders narrows to any of them, and lists them all with the
  computers each is on, where one can be taken out again and agents given
  them all or not. Folders are put together on the desktop.
- **A session** has its name over it, which opens the others: those that
  wait elsewhere first, then those of its project. What it waits for is
  over the composer, in reach of the thumb. Its conversation, its terminal
  and what has changed in its folder are three views of it. Its menu is a
  sheet, with pinning, renaming, putting it to sleep and **Stop**, which
  ends its agent on its computer, after asking, over the rest.
- **A new session** is a prompt and a sentence under it that says where it
  starts, with whom and how: each word underlined is pressed to change it.
- **Computers** draws the way to each and lists them: linked directly, or
  through another that lets the phone further. A node says how many daemons
  a request goes through and which it goes to first (`hops`, `via`), so
  those between are counted, not named (`ui/Routes.kt`). A computer opens on
  that way stop by stop, its sessions, panels, usage and routines.
- **Spaces and projects, as the desktop reads them.** Without a
  workspace, or one new enough, the projects are the folders and
  repositories the sessions are in, each marked with the look its key
  draws.
  The phone's node lets no one in, so it shares no computer's workspace:
  the app reads one through it (`get_workspace` with the computer's
  `node_id`), and gives its edits, pins and a project's folders, to that computer (`workspace` with
  `to_node`), which takes edits from a node it lets in from revision 25
  on; against an older one the pins are read only. Of the computers that
  let the phone in, the first by node ID holding a workspace is shown;
  they normally hold the same one. If the phone's own node holds one, as
  it does once someone has made it and a computer let each other in,
  that comes first. With none, or none new enough, the projects are the
  folders, as above. The app reads the workspace again when the computers come
  or go, and when one's record says its workspace changed; a computer
  that does not say, reached through another or older, is read again
  with the sessions while the app is on screen.
  The reading is a port of `internal/wire/workspace/view.go` and the
  desktop's grouping (`workspace/`, `ui/SessionGroups.kt`), the projects
  made of it are `ui/Projects.kt`, and the edits
  (`workspace/Edits.kt`) are the deltas a desktop window gives; the computer stamps them. The
  unit tests check both against fixtures the Go tests make
  (`src/test/resources/workspace`): `go test ./internal/wire/workspace
  ./internal/app/gui -run Android` fails while they differ from what the Go
  code makes, and with `MAKO_ANDROID_FIXTURES=1` writes them again.
- **Panels.** A project lists the panels beside it, the plugins'
  of the space shown and those its sessions' agents show, and the projects
  start with those of the computer whose workspace shows, for them all: the blocks its plugins draw, as its
  window lays them out for the space shown, and the blocks its agents
  show (`show_ui`), each opening a page of its own, framed with the
  plugin or the agent it comes from: the page's top bar holds the app's
  own words, and the block's title, the block's to choose, sits in the
  frame's strip after its origin. A computer from revision 35 on lists its
  panels by their titles (`list_panels`), which the lists, the projects' row and
  a page's frame show before the block says its own; a plugin the computer
  lacks is listed last, dimmed, saying so. A block's charts, line, bar and
  sparkline, are drawn on the phone, their bounds checked again there
  (`ui/BlockChart.kt`); a kind newer than the app says it cannot be shown
  rather than leave a hole. A page coming back from the background
  with the link down keeps the tree it showed, under a note that it is
  reconnecting; a block whose plugin the computer does not have says so,
  and is not tried again until the page shows anew. The phone does not
  lay a window out: it shows the blocks of the document's
  `variants.compact`, or of the document folded, in order
  (docs/protocol.md, "Layout documents");
  it has screens of its own for the window's other panels. Taps, toggles,
  choices and a form's submit go to the computer, and the block's
  changes come back as they happen. The computer serves them to a node
  it lets in from revision 30 on. Allowing a plugin, enabling it or
  starting it again stays the computer's: a block that waits says so.
  The ops that change a block's tree are applied with a port of the
  daemon's (`blocks/UiOps.kt`), and the pages read with a port of
  `internal/wire/layoutdoc` (`workspace/WindowLayout.kt`, its JSON read as
  Go's encoding/json reads it, `workspace/Json.kt`), both checked
  against fixtures the Go tests make (`src/test/resources/blocks`):
  `go test ./internal/wire/uiblock ./internal/wire/layoutdoc -run Android` fails
  while they differ, and with `MAKO_ANDROID_FIXTURES=1` writes them
  again.
- **Notifications.** **Settings** controls approval,
  waiting and completed-turn alerts separately, including whether they appear
  while the app is open. Choices persist and take effect immediately. Android
  permissions and system notification settings are accessible there too.
- **Changes.** A changed file unfolds where it is listed into what changed in
  it, with its line numbers and the code in colour; one long diff is cut, and
  opens whole on a page of its own. The colours ([`CodeInk.kt`](android/app/src/main/java/dev/ironpark/mako/ui/CodeInk.kt))
  are those of code blocks in a conversation and of the file viewer.
- **Languages.** English, Korean, Japanese, Simplified Chinese, Spanish and
  German, from `res/values*`. The app follows the phone, or, on Android 13 and
  later, the language chosen in **Settings → Language**. A string added to
  `values` is added to each of them: lint fails on one that is missing.
- **App updates.** **Settings → App updates** checks stable `v*`
  GitHub releases carrying an Android APK (`mako-<version>-android.apk`), downloads it with progress, and verifies its SHA-256,
  package, version and signing certificate before opening Android's installer.
  Android asks for install permission if needed. Debug builds cannot be
  updated with the differently signed release APK.
- **Touch controls.** Swipe horizontally between Chat and Terminal; the
  next view follows your finger before you release. Swipe right again
  from Chat to what the session was opened from, as it was left; from the
  right edge of the four places a swipe brings the last session back. The
  views are named under the session's name, too, where what has changed is the third. The name stays
  in place between them; only the view under it moves. A project's views are
  swiped between the same way. On the first tab a session swiped right is
  pinned, or unpinned, and one that ended is marked as seen by a swipe left;
  pulling any of the lists down asks for it again. The terminal scrolls back with one finger vertically;
  use two fingers to pan or pinch to zoom, and double-tap to reset zoom and
  return to the live screen. Agent icons match the desktop throughout the app.
- **The terminal** bundles D2Coding 1.4.0 (the standard, non-ligature
  build) for rendering and measuring character cells, including Korean.
  The original font is from [NAVER's release](https://github.com/naver/d2-coding-font/releases/tag/VER1.4.0);
  its [SIL Open Font License](android/app/src/main/assets/licenses/D2Coding-OFL.txt)
  ships in the APK. Termux's emulator and renderer are fed the session's
  attach stream. It draws the session at the size its desktop window gave
  it, fitted to the phone's width, with pinch to zoom and drag to scroll
  back; **Fit to this screen** resizes the session itself.
- **Mathematics** is laid out by [RaTeX](https://github.com/erweixin/RaTeX),
  as on the desktop, here through its Android library, and drawn in
  KaTeX's fonts. RaTeX's [MIT license](android/app/src/main/assets/licenses/RaTeX-MIT.txt)
  and the fonts' [notice](android/app/src/main/assets/licenses/KaTeX-fonts-NOTICE.txt)
  and [SIL Open Font License](android/app/src/main/assets/licenses/KaTeX-fonts-OFL.txt)
  ship in the APK.
- **Staying linked.** A foreground service keeps the node running while
  the app is away, and notifies of approvals, with **Allow** and **Deny**
  on the notification, and of turns that end. **Disconnect** on its
  notification stops it.

## Building

Go, gomobile (`go install golang.org/x/mobile/cmd/gomobile@latest`), a JDK
17 or later, and the Android SDK with an NDK and platform 37.

```sh
make android     # the node's AAR, then the debug APK
make install     # and onto the connected device
(cd android && ./gradlew :app:testDebugUnitTest)   # the unit tests, on the JVM
```

`make core` builds the node alone and `make proto` generates the messages
again after a schema change. The app's sources are in
[`android/app/src/main/java/dev/ironpark/mako`](android/app/src/main/java/dev/ironpark/mako):

    MakoApp, Mesh      the node and what the app knows of the mesh
    MeshService        the foreground service, and notifications
    blocks/            a block's tree followed, its ops applied, its form
    net/               frames on the node's socket, and its requests
    term/              an attached session, its terminal, and the keyboard
    ui/                the screens: the four places (Root), a project, a session, a new session, panels, files
    workspace/         the workspace as the desktop reads it, its window layouts, and the edits the app gives

## Trying it on the emulator

The emulator reaches the computer it runs on at `10.0.2.2`. Run a daemon
there on a port of its own, add `10.0.2.2:<port>` as an address in the
app, tap **Ask to join**, and allow it:

```sh
MAKO_HOME=/tmp/mako-dev makod -listen :4300 &
MAKO_HOME=/tmp/mako-dev mako allow <the phone's node>
```

## CI releases

Android builds, tests, lint, and APK packaging are part of the unified release
workflow (`.github/workflows/release.yml`). Pushing a `vX.Y.Z` tag builds and
publishes the signed `mako-X.Y.Z-android.apk` alongside desktop packages and
CLI/daemon archives with shared SHA-256 checksums and SLSA v1.0 attestations.
The tag sets `versionName`; `1000 + github.run_number` sets `versionCode`.

Release signing uses repository secrets `ANDROID_KEYSTORE_BASE64` (a base64
PKCS12 keystore containing alias `mako`) and `ANDROID_KEYSTORE_PASSWORD`.
Keep a secure backup of this key: subsequent APKs need the same signature.
Local release builds remain unsigned unless `ANDROID_KEYSTORE_PATH` and
`ANDROID_KEYSTORE_PASSWORD` are set; debug builds use Android's debug key.
