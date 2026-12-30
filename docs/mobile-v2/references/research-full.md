# Mobile clients for coding agents: competitive and design references (as of 2026-12-30)

**How this was verified.** Product facts come from official docs, changelogs, repos and App Store metadata fetched today. UI observations marked *(screenshot)* come from store screenshots I downloaded and viewed; these are marketing renders, not hands-on use. Vendor-written comparisons are flagged as such.

**Images.** `mzstatic.com` URLs are App Store screenshots. Swap the trailing `320x480bb.jpg` for another size; `400x870bb.jpg` worked for all 50 I pulled. Those 400px copies are in `shots/`, which is not committed. URLs marked *(resolved)* were built from relative paths and not fetched individually.

---

## 1. Mobile clients and remote controls for coding agents

### 1.1 Claude app: Code tab and Remote Control (Anthropic)
- **Links:** [mobile docs](https://code.claude.com/docs/en/mobile) · [Remote Control docs](https://code.claude.com/docs/en/remote-control)
- **Platforms:** iOS, Android, web (claude.ai/code). Closed source.
- **Connection:** the local session makes outbound HTTPS only and polls the Anthropic API; the transcript is stored on Anthropic servers while connected.
- **IA:** one Code tab lists cloud sessions, Projects and Remote Control sessions (computer icon plus green dot when online).
- **Starting sessions:** from the phone only if the host runs server mode (`claude remote-control`, `--spawn same-dir|worktree`, default capacity 32) or the Desktop app allows it.
- **Sub-agents:** on connect, the device shows running subagents and workflows and can stop them.
- **Composer:** per-session model picker; permission modes Manual, Accept edits, Plan, Auto (no Bypass); photo and file attachments land on the host; voice-call button.
- **Deep links:** `claude.ai/code/new?repo=&branch=&mode=&model=&q=` prefill a session.
- **Notifications:** push on "finished" or "needs a decision", skipped while you type at the connected terminal (a presence file extends this).
- **Complaints:**
  - A mobile approval that never reaches the host hangs the session until Ctrl+C ([#61177](https://github.com/anthropics/claude-code/issues/61177), closed as duplicate of #52084).
  - A Sept 2026 update removed the list-level Approve control; a user running 5–9 parallel sessions found each approval went from one interaction to three, and it was fixed within days ([#93985](https://github.com/anthropics/claude-code/issues/93985)).
  - Launch-thread users reported being unable to interrupt and a "clunky" prerelease ([HN mirror](https://hn.nuxt.dev/item/47148454), via search summary).
  - `/resume` does not work from the app, and server mode exits after about 10 minutes of network outage.
- **Related:** [Channels](https://code.claude.com/docs/en/channels) relays prompts to Telegram, Discord and iMessage.
- **Image** (general app, not Code-specific): `https://is1-ssl.mzstatic.com/image/thumb/PurpleSource211/v4/b8/b2/99/b8b29919-4701-93b0-cb6e-757e6316c71e/Tools.png/392x696bb.png`

### 1.2 Codex in ChatGPT mobile (OpenAI)
- **Links:** [announcement, 2026-05-14](https://openai.com/index/work-with-codex-from-anywhere/) · [remote connections docs](https://learn.chatgpt.com/docs/remote-connections)
- **Platforms:** iOS, Android, inside ChatGPT. Closed source.
- **Connection:** "secure relay"; QR pairing from the desktop app, and each phone pairs with each host separately.
- **Features:** switch between hosts and chats, start chats in host projects, steer mid-run, approve commands.
- **Review:** diffs, test results, terminal output and screenshots stream to the phone.
- **Notifications:** on complete or needs attention. No Live Activity confirmed.
- **Limits:** host must be awake (a lid-closed Mac needs an external display); no handoff to Codex cloud.
- **Complaints:**
  - One hands-on warns the small screen makes it "easy to approve a diff you only skimmed" ([dev.to](https://dev.to/pickuma/codex-in-the-chatgpt-mobile-app-what-a-pocket-coding-agent-actually-changes-515)).
  - The late-2026 ChatGPT redesign with a customisable bottom bar drew clutter complaints ([Android Authority](https://androidauthority.com/chatgpt-mobile-redesign-user-complaints-3743460)).

### 1.3 Grok Build, formerly Cursor (X Corp. / SpaceX)
- **Status:** renamed 2026-11-30 ([MacObserver](https://www.macobserver.com/news/spacex-renames-cursor-to-grok-build-with-a-faster-interface-and-new-ai-coding-tools/)); cursor.com docs now redirect to docs.grok.com.
- **Links:** [mobile docs](https://docs.grok.com/build/agents-window/cloud-agent/mobile.md) · [launch post](https://cursor.com/blog/ios-mobile-app) · [App Store](https://apps.apple.com/us/app/grok-build/id6767085653)
- **Platforms:** iOS 26+, Android 9+. Closed source.
- **Connection:** cloud agents, "My Machines" workers, or Remote Control of a local session (`/remote-control`, with a "Keep this computer awake" setting).
- **IA:** an inbox of all agents (desktop and web included), cached for fast load; iPad gets sidebar plus review panel.
- **List** *(screenshot)*: "All Workspaces" grouped Pinned / Today / per repo; rows show a status dot and `Passed · +8 −23`; the composer ("Plan, ask, build…") is docked on the list itself.
- **Composer:** model picker, live-transcribed dictation, voice chat, camera and files, slash commands, MCP selection at launch, and Design Mode (numbered pins drawn on a screenshot).
- **Review:** diffs, checks, deployments and demo videos, then squash-merge.
- **Live Activities:** up to eight agents on Lock Screen and Dynamic Island; *(screenshot)* a "5 Active" stack plus a "Finished … Review" card.
- **Weaknesses (docs):** "not an IDE", with no editor, terminal or full file browser; secrets, MCP and usage settings are web-only; requires cloud data storage.
- **Images:**
  - `https://is1-ssl.mzstatic.com/image/thumb/PurpleSource211/v4/b3/d3/7e/b3d37ef3-c52f-60cd-88a9-d6274b00618b/1.png/320x480bb.jpg`
  - `https://is1-ssl.mzstatic.com/image/thumb/PurpleSource221/v4/2e/a0/99/2ea099e1-325b-8ffc-f30b-038035b897fe/3.png/320x480bb.jpg`
  - `https://is1-ssl.mzstatic.com/image/thumb/PurpleSource211/v4/64/57/06/645706e2-e2ba-10de-8481-e3bc0ddd5ec8/5.png/320x480bb.jpg`
  - `https://is1-ssl.mzstatic.com/image/thumb/PurpleSource211/v4/91/7b/83/917b83a6-2ca6-9f44-a7e3-ac1da2d79260/6.png/320x480bb.jpg`

### 1.4 GitHub Mobile: Copilot cloud agent and remote control
- **Links:** [Copilot tab and session logs](https://github.blog/changelog/2026-04-01-github-mobile-stay-in-flow-with-a-refreshed-copilot-tab-and-native-session-logs) · [remote control GA, 2026-05-18](https://github.blog/news-insights/product-news/take-your-local-github-sessions-anywhere/) · [live notifications](https://github.blog/changelog/2026-07-08-github-mobile-live-notifications-for-copilot-cli-sessions) · [docs](https://docs.github.com/en/copilot/how-tos/use-copilot-agents/cloud-agent/use-cloud-agent-on-mobile)
- **Platforms:** iOS, Android. Closed source.
- **Connection:** cloud agent, or `/remote on` in the CLI, VS Code or JetBrains.
- **IA:** dedicated Copilot tab with a Home view; real-time session list with state filters; native session logs; stop a session or create a PR from it.
- **New Session sheet:** environment, repo, base branch, model and reasoning level, custom agent, dictation.
- **Remote sessions:** watch plans, files and commands; steer; approve or deny permission requests.
- **Live notifications:** iOS Live Activities (17.2+) and Android 16 Live Updates, with states in progress / waiting for input / idle / finished; a tap opens the logs; the first one carries a "Disable Live Updates" button.
- **Diff** *(screenshot)*: unified, word-level highlights, per-file collapse with a viewed checkbox, "Show next lines", floating "Finish Review".
- **Images:**
  - `https://is1-ssl.mzstatic.com/image/thumb/PurpleSource221/v4/5d/6d/bf/5d6dbf80-c92a-da4f-68f1-cc38d333226c/iPhone_17_Pro_Max-1-Inbox.png/320x480bb.jpg`
  - `https://is1-ssl.mzstatic.com/image/thumb/PurpleSource211/v4/f2/2a/f0/f22af0c8-52c5-9170-fc66-4683c6237ad2/iPhone_17_Pro_Max-3-FilesChanged.png/320x480bb.jpg`
  - *(resolved)* `https://github.blog/wp-content/uploads/2026/04/Android-inline-1.png`
  - *(resolved)* `https://github.blog/wp-content/uploads/2026/07/LiveNotifications_NewRelease_Header_Mobile.jpg`

### 1.5 Google Antigravity mobile
- **Links:** [official post, 2026-12-21](https://antigravity.google/blog/antigravity-mobile/) · [9to5Google](https://9to5google.com/2026/12/21/google-antigravity-android-iphone/) · [TNW](https://thenextweb.com/news/antigravity-mobile-app-android-ios-europe)
- **Platforms:** Android 14+, iOS 26+. Closed source. Not available in the EEA, UK or Switzerland.
- **Connection:** Google-hosted Remote Agents, or encrypted QR-paired Remote Control of the desktop app or CLI.
- **IA:** a switcher at the top of Home (All devices / Remote Agents / each paired machine); awaiting-decision items first; a "Needs you" filter.
- **List** *(screenshot)*: sections Pinned / Unread / Running / Idle; each row shows a cloud or laptop icon, repo and machine name; an "Ask anything, or start a run" composer sits on the list.
- **Approvals** *(screenshot)*: a card docked above the composer with a title question, the exact command in mono, the working directory, an edit pencil, and Deny / Allow.
- **Thread:** tool calls fold to "Used Tool, Edit file, and 1 more ›"; a "Steer or ask" composer with a stop button; progress shown as checklists, not logs.
- **Review:** plans open full-screen with inline comments; syntax-highlighted diffs; live app previews.
- **Notifications:** push only when blocked or finished.
- **Large screens:** two-pane on foldables and tablets.
- **Jules:** read-only since Nov 11 and shutting down Dec 31, 2026 (per TNW).
- **Images:**
  - `https://is1-ssl.mzstatic.com/image/thumb/PurpleSource211/v4/53/87/cd/5387cd60-7440-8ae0-2993-7993ac1c76ac/APP_IPHONE_67-1.png/320x480bb.jpg`
  - `https://is1-ssl.mzstatic.com/image/thumb/PurpleSource211/v4/a8/93/c6/a893c6d1-5d1c-3ae1-8b6c-15eb74f43dd6/APP_IPHONE_67-4.png/320x480bb.jpg`
  - `https://9to5google.com/wp-content/uploads/sites/4/2026/12/Google-Antigravity-Android-1.jpg?quality=82&strip=all&w=512`
  - `https://antigravity.google/assets/image/blog/antigravity-mobile-wide.png?v=cd1bda78`

### 1.6 Devin (Cognition)
- **Links:** [TechCrunch, 2026-12-22](https://techcrunch.com/2026/12/22/cognition-brings-its-ai-coding-agent-devin-to-iphone-and-ipad/) · [App Store](https://apps.apple.com/us/app/devin/id6803634474)
- **Platforms:** iOS and iPadOS 26+; Android in open testing. Closed source, cloud only.
- **"Needs you"** *(screenshot)*: a card stack with previous/next arrows; each card carries a summary, a PR chip with ± counts, a screenshot thumbnail, and "Mark as done" / "View PR".
- **Chat:** "Worked for 31s ›" collapses the work; the result is a PR card.
- **Devin Review:** tabs Changes / Summary / Bugs / Commits, an AI analysis, and changes grouped into numbered sections with "View explanation".
- **Voice:** live voice mode with a timer.
- **Weakness:** in-app prices are higher than on the web.
- **Images:**
  - `https://is1-ssl.mzstatic.com/image/thumb/PurpleSource221/v4/97/64/a0/9764a0b1-e2ae-8a95-7d31-52e0c826da76/2.jpg/320x480bb.jpg`
  - `https://is1-ssl.mzstatic.com/image/thumb/PurpleSource211/v4/b8/30/ee/b830eea5-1fa9-af39-a9fa-edb8d63ea56e/4.jpg/320x480bb.jpg`
  - `https://techcrunch.com/wp-content/uploads/2026/12/IMG_0533.jpg?w=314`

### 1.7 Happy
- **Links:** [repo](https://github.com/slopus/happy) · [App Store](https://apps.apple.com/us/app/happy-codex-claude-code-app/id6748571505)
- **Platforms:** iOS 26+, Android, web, desktop. MIT. App Store rating 4.86 from 1,079 ratings.
- **Stack:** now native Swift/UIKit and Kotlin/Compose, with its own push worker replacing Expo push.
- **Connection:** end-to-end encrypted relay (`happy-server`); QR pairing with Happy Desktop or the `happy` CLI.
- **Home** *(screenshot)*: a workspace/server switcher pill at the top; sections for Artifacts, Activity and Todos; bots; chats with `+45 −7` stats and indented sub-rows; a floating bottom search, voice and compose.
- **Model picker** *(screenshot)*: grouped by provider and by account (Personal / Work), with usage percent and weekly reset shown before you pick.
- **Other features:** voice calls, approvals, coloured diffs, drafts that sync between devices, multiplayer sessions, a plugin store.
- **Weaknesses:** host must stay awake; a competitor notes the E2EE has no public audit ([Grass, vendor](https://codeongrass.com/blog/best-app-to-control-coding-agents-from-mobile/)); scope has grown from "Claude Code remote" to a team workspace.
- **Images:**
  - `https://is1-ssl.mzstatic.com/image/thumb/PurpleSource221/v4/ad/16/68/ad1668b9-0de4-7fef-813a-9e30ba167e5e/iphone-01.png/320x480bb.jpg`
  - `https://is1-ssl.mzstatic.com/image/thumb/PurpleSource221/v4/96/f7/1a/96f71a45-04f5-c540-baf0-69a026e5173f/iphone-03.png/320x480bb.jpg`

### 1.8 Paseo
- **Links:** [repo](https://github.com/getpaseo/paseo) · [site](https://paseo.sh) · [Show HN](https://news.ycombinator.com/item?id=47530027)
- **Platforms:** iOS 16.4+, Android, web, desktop, CLI. Rating 4.94 from 150 ratings.
- **Licence:** the README says Apache-2.0; the HN post said AGPL-3.0. Check the repo.
- **Stack:** Expo; the author had to write platform-specific code for gestures, audio and scroll.
- **Connection:** a daemon on the host, reached directly (SSH, Tailscale, TCP) or through an optional E2EE relay.
- **Home** *(screenshot)*: grouped by state (Needs input / Ready to review / Working / Done) with a Usage row on top, a floating bottom-left pill (search, settings, more) and a green "+" button.
- **Chat** *(screenshot)*: tool calls as one-line rows of icon, verb and path (`Edit packages/…`, `Shell npx vitest…`); a footer with "Worked for 1m 3s" and chips for `Deploys` and `+72 −11`.
- **Composer:** "Message, @files, /commands", a model and effort label, a mic, and a voice-mode button.
- **Diff:** Files / Changes tabs, a branch → base selector, and a "Jump to file" tree sheet with per-file ± counts.
- **Terminal:** a two-row key grid (Esc, Tab, Ctrl, ↑, Shift / Alt, Paste, ←, ↓, →, Enter).
- **Other:** worktrees per task, plugins, on-device voice.
- **Images:**
  - `https://is1-ssl.mzstatic.com/image/thumb/PurpleSource221/v4/b0/2d/e9/b02de9c1-4477-c06d-d137-70511f7936bc/iphone-01-sidebar.png/320x480bb.jpg`
  - `https://is1-ssl.mzstatic.com/image/thumb/PurpleSource221/v4/06/bd/41/06bd41df-c98a-2364-5ae9-b38b2209d01e/iphone-02-chat.png/320x480bb.jpg`
  - `https://is1-ssl.mzstatic.com/image/thumb/PurpleSource221/v4/8d/d4/85/8dd485dd-1c06-eccd-d805-43ea20c223c8/iphone-04-review.png/320x480bb.jpg`
  - `https://is1-ssl.mzstatic.com/image/thumb/PurpleSource221/v4/cb/55/e1/cb55e1ed-76e9-bc30-623e-cfb715927b92/iphone-05-terminal.png/320x480bb.jpg`
  - *(resolved)* `https://raw.githubusercontent.com/getpaseo/paseo/main/assets/readme-screenshots/iphone.png`

### 1.9 T3 Code
- **Links:** [repo](https://github.com/pingdotgg/t3code) · [third-party walkthrough](https://botmonster.com/coding/t3-code-control-coding-agents-from-your-phone/) · [App Store](https://apps.apple.com/us/app/t3-code-remote-claude-more/id6787819824)
- **Platforms:** iOS 18+, Android, web, desktop. MIT. React Native / Expo. Rating 4.82.
- **Connection:** QR pairing over LAN or Tailscale (`npx t3 pair`), or the managed T3 Connect relay.
- **Inbox** *(screenshot)*: each row shows a project icon, title, `branch · machine name`, and a right-aligned text status ("Working" in blue, "Approval" in orange).
- **Triage sections** *(screenshot)*: "Unsent — Sends on reconnect" (an offline prompt queue), "Snoozed (2)", "Settled (3)".
- **Environments** *(screenshot)*: one toggle per machine showing its address and state; a T3 Connect group reads "Available · Relay online".
- **Chat:** header icons jump to terminal, files and git.
- **Terminal:** a key row (esc, tab, ctrl, arrows, `|`, `~`) plus a "Port 5173 is live · forwarded → Open" card.
- **Diff:** unified, with viewed checkboxes and a sticky "Ready to merge · Request changes / Approve & merge" bar.
- **Live Activity** *(screenshot)*: "3 active agents · 2 need attention", with one row per agent and coloured Approval / Input / Working / Done labels.
- **Weaknesses:** app and server versions must match ("Client not supported" errors); a pairing URL behaves like a password; release notes fixed a bug where returning to the Chats tab reopened the last chat instead of the list.
- **Images:**
  - `https://is1-ssl.mzstatic.com/image/thumb/PurpleSource211/v4/39/2d/b9/392db9ac-cf3b-ab66-245c-cb0d1f4d0de3/01-sessions.png/320x480bb.jpg`
  - `https://is1-ssl.mzstatic.com/image/thumb/PurpleSource221/v4/6b/63/99/6b639953-6895-8028-6b60-20ec09406174/02-environments.png/320x480bb.jpg`
  - `https://is1-ssl.mzstatic.com/image/thumb/PurpleSource211/v4/b9/44/cb/b944cba9-4e48-c44a-710e-7249d9fc95f3/04-terminal.png/320x480bb.jpg`
  - `https://is1-ssl.mzstatic.com/image/thumb/PurpleSource211/v4/e0/38/6d/e0386d4f-5aa0-7f4e-d7d7-cc49e318c754/05-diff.png/320x480bb.jpg`
  - `https://is1-ssl.mzstatic.com/image/thumb/PurpleSource221/v4/6a/2e/37/6a2e378d-bd66-ee3a-44d9-eca7f3c3d726/06-live-activity.png/320x480bb.jpg`

### 1.10 Sozoro, formerly CC Pocket
- **Links:** [repo](https://github.com/K9i-0/ccpocket) · [author write-up](https://dev.to/k9i/i-built-a-mobile-app-to-control-claude-code-and-codex-from-my-phone-4d84) · [App Store](https://apps.apple.com/us/app/sozoro-mobile-first-ade/id6759188790)
- **Platforms:** iOS, Android. Flutter. Described as open source; licence not checked.
- **Connection:** a WebSocket bridge on the host over the same Wi-Fi (mDNS) or Tailscale; no relay.
- **Header** *(screenshot)*: machine name with "Connected over Tailscale", plus a strip of per-provider 5-hour usage meters.
- **Approvals in the list** *(screenshot)*: a card shows the command with Reject / This Session / Approve; plan cards offer "Accept & Clear" / "Accept Plan" with a feedback field.
- **Workers:** sub-agent workers appear as chips on the parent card.
- **Chat:** a Tasks checklist card with a 3/5 progress bar.
- **Composer toolbar:** `/`, indent, `@`, `$`, image, history, mic, stop.
- **Diff:** image diffs (side-by-side, slider, overlay) and "attach hunk to chat".
- **Images:**
  - `https://is1-ssl.mzstatic.com/image/thumb/PurpleSource211/v4/23/fa/a2/23faa2f6-f289-0308-c564-1081b6e0e6e6/01_running_sessions.png/320x480bb.jpg`
  - `https://is1-ssl.mzstatic.com/image/thumb/PurpleSource211/v4/05/85/1e/05851e37-3ede-f0c7-84b1-5a954761a8a7/03_task_progress.png/320x480bb.jpg`
  - `https://is1-ssl.mzstatic.com/image/thumb/PurpleSource211/v4/3d/4b/76/3d4b7612-2bbd-1d52-0943-c9b7825be81e/04_approval_list.png/320x480bb.jpg`
  - `https://dev-to-uploads.s3.amazonaws.com/uploads/articles/jr72h9oat9zcygrmfhlp.png` (diff viewer)

### 1.11 OpenCode mobile (official)
- **Links:** [product page](https://opencode.ai/mobile) · [App Store](https://apps.apple.com/us/app/opencode/id6788226734) · [Google Play](https://play.google.com/store/apps/details?id=ai.opencode.mobilecode)
- **Platforms:** iOS 26+, Android. Rating 4.5 from 49 ratings. Whether the app's source is public was not checked.
- **Connection:** `opencode pair --remote` prints a one-time QR that expires in 5 minutes; it connects through an OpenTunnel address or directly over LAN or Tailscale. No app account and no analytics.
- **"Catch Up":** one queue of every unread and waiting session.
- **Voice:** call a session with live captions, or dictate.
- **Other:** diffs and shell output on demand; model and effort switching mid-session.
- **Visual** *(screenshot)*: pure black; a centred title pill with the project as subtitle; "Used 7 tools" as a single grey line; the composer shows the model label, a mic and a send button.
- **Images:**
  - `https://is1-ssl.mzstatic.com/image/thumb/PurpleSource211/v4/04/cf/12/04cf12ca-fdec-27d6-11c7-a8d26cbbc9a5/01.png/320x480bb.jpg`
  - `https://is1-ssl.mzstatic.com/image/thumb/PurpleSource211/v4/08/be/67/08be67ef-b6e6-488c-9cb5-bd2190487289/02.png/320x480bb.jpg`

### 1.12 Moshi (terminal-first agent client)
- **Links:** [vendor comparison article](https://getmoshi.app/articles/best-ios-terminal-app-coding-agent) · [App Store](https://apps.apple.com/us/app/moshi-herdr-tmux-on-ssh-mosh/id6757859949)
- **Platforms:** iOS, iPadOS, watchOS only. Closed source. Rating 4.73 from 674 ratings.
- **Connection:** direct Mosh or SSH to the host, plus a `moshi-hook` service for agent events.
- **Agents feed** *(screenshot)*: grouped NEEDS YOU / WORKING / DONE / ARCHIVED; each card shows the question, a one-line detail, and project and model chips; provider usage bars sit at the bottom.
- **Approve without opening the app** *(screenshot)*: a Live Activity card reading "Deploy to production? Bash wants to run wrangler deploy --env prod" with Deny / Approve. The vendor also lists Apple Watch approvals.
- **Workspace drawer** *(screenshot)*: project → sessions, each with a status dot, model and context percent.
- **Usage:** Home Screen widgets ("Limit reached · resets in 1h 58m").
- **Other:** four voice engines; image paste to a host path; diff viewer; localhost preview through an SSH forward; a tmux-aware key bar with swipe to switch windows.
- **Images:**
  - `https://is1-ssl.mzstatic.com/image/thumb/PurpleSource211/v4/96/2a/b4/962ab4bc-59e2-fcbf-4621-7c5474de101b/01-en-US-approve-from-anywhere.png/320x480bb.jpg`
  - `https://is1-ssl.mzstatic.com/image/thumb/PurpleSource221/v4/5b/1d/ab/5b1daba3-fcc0-0f3d-0340-7165b34816ca/02-en-US-every-agent-one-inbox.png/320x480bb.jpg`
  - `https://is1-ssl.mzstatic.com/image/thumb/PurpleSource221/v4/b6/94/5a/b6945a0d-f609-ddd7-4579-4e6424f2b5a5/04-en-US-keep-agents-running.png/320x480bb.jpg`
  - `https://is1-ssl.mzstatic.com/image/thumb/PurpleSource211/v4/2f/c4/51/2fc451d4-d675-6a7c-4cac-d503b9e4a0d6/06-en-US-show-agent-usage.png/320x480bb.jpg`
  - *(resolved)* `https://getmoshi.app/docs/screens/agents-inbox.webp`
  - *(resolved)* `https://getmoshi.app/features/keyboard-tmux.webp`
  - *(resolved)* `https://getmoshi.app/features/watch.webp`

### 1.13 Nimbalyst, formerly Crystal
- **Links:** [mobile page](https://nimbalyst.com/mobile-agent-management/) · [App Store](https://apps.apple.com/us/app/nimbalyst/id6756393105)
- **Platforms:** iOS 18+ only. MIT by its own account. SwiftUI. Requires the desktop app.
- **Connection:** a sync server with AES-256-GCM end-to-end encryption; cached transcripts are readable offline.
- **Session list** *(screenshot)*: grouped by date; an agent chip; a context-percent figure that turns amber then red; an unread dot; a desktop-online indicator.
- **Review:** swipe-through diffs with per-file approve or reject and comments; resume a stalled session with a voice note.
- **Notifications:** deep-linked pushes and a Live Activity.
- **Bugs fixed in recent release notes:** duplicate Live Activity cards, and the transcript jumping back or losing your place.
- **Images:**
  - `https://is1-ssl.mzstatic.com/image/thumb/PurpleSource211/v4/d1/f0/81/d1f081ff-f2be-6bb1-4abe-76a67af07f1c/iphone_6_5_sessions.png/320x480bb.jpg`
  - *(resolved)* `https://nimbalyst.com/_astro/mobile-feature-diff-review.DbjlZ1tI_ZMH891.webp`

### 1.14 Bionic by LM Studio
- **Links:** [launch post, 2026-12-22](https://lmstudio.ai/blog/bionic-ios)
- **Platforms:** iOS 18.5+; no Android. Closed source.
- **Connection:** LM Link, an end-to-end encrypted transport built with Tailscale; no open ports.
- **Multi-machine:** a sidebar "Devices" list of linked machines and their projects, and a "Recents" list merging active runs across machines.
- **Resilience:** keeps an encrypted local transcript copy while the connection recovers.
- **Voice:** dictation goes into the draft and never auto-sends; transcription runs on the phone or streams to a linked computer.
- **Notifications:** on finish or when a run pauses for permission.
- **Images:**
  - `https://lmstudio.ai/assets/marketing/blog/bionic-features/remote-projects-hero.webp`
  - `https://lmstudio.ai/assets/marketing/blog/bionic-features/background-work-hero.webp`
  - `https://is1-ssl.mzstatic.com/image/thumb/PurpleSource211/v4/09/bb/e8/09bbe823-2b5c-9a3d-a5b9-3980a7d9f97e/02-drawer.png/320x480bb.jpg`

### 1.15 Shorter confirmed entries

| Product | Platforms / licence | Connection | Notable mobile pattern |
|---|---|---|---|
| [HAPI](https://github.com/tiann/hapi) | PWA, Telegram Mini App, native; AGPL-3.0 per a directory listing | Self-hosted hub embedded in the CLI; WireGuard+TLS relay, Cloudflare Tunnel or Tailscale | Local↔remote handoff (double-space in the terminal regains control); Telegram as the notification and approval surface |
| [Amp](https://ampcode.com/docs/macos-and-ios) | iOS 26+ TestFlight; Android 13+ APK; closed | Hosted "orbs" | Suggested replies above the composer; "Call Puck" voice; five-account switcher. Android has no notifications ([Flavio Copes](https://flaviocopes.com/coding-agents-from-phone/)) |
| [Replit](https://docs.replit.com/platforms/mobile-app) | iOS, Android; closed | Cloud | Swipe between Agent / Tools / Tasks panes; bottom artifact drawer; Live Activities on iPhone, Mac and Watch |
| [Tactic Remote](https://apps.apple.com/us/app/tactic-remote-ai-coding/id6758008464) | iOS; closed | Own computer, LAN discovery | Chat plus native terminal; two accessory rows (colour-coded keys, then slash-command chips); also drives Amp and [Factory Droid](https://tacticremote.com/blog/2026-08-09-run-factory-droid-from-iphone/) |
| [Paradev](https://paradev.com/compare/superset-vs-conductor), formerly Superset | iOS 26+, Android; Pro plan $20/user/mo | Cloud workspaces or own hosts | Workspace terminals and diff review on the phone |
| Conductor | iOS | Cloud workspaces; experimental remote control of a local Mac | Joining Meta (Nov 2026); sources conflict on its cloud's future, so treat as unstable |
| [Omnara](https://github.com/omnara-ai/omnara) | Status unclear | Was a cloud relay | Legacy repo archived 2026-02-02; the team said the CLI wrapper was "unfeasible to maintain" and pivoted to voice-first. Its App Store ID returned nothing in today's US lookup |
| [Linear Mobile coding sessions](https://linear.app/changelog/2026-07-30-coding-sessions-on-mobile) | iOS 26+, Android | Cloud | See section 3 |

Tactic Remote images:
- `https://is1-ssl.mzstatic.com/image/thumb/PurpleSource211/v4/12/f6/3f/12f63f1f-a34f-fbdc-6838-7159e975e699/03_8a8f9914-56a6-473b-a1ef-3586a0d882ab_03-terminal.png/320x480bb.jpg`
- `https://is1-ssl.mzstatic.com/image/thumb/PurpleSource221/v4/03/1f/6e/031f6e42-a652-7402-2857-b12ce13de0d1/06_8415eba9-b76f-4c82-ab1e-34130ac2e2c0_06-computers.png/320x480bb.jpg`

Amp images: `https://static.ampcode.com/docs/apps-iphone-dark.webp` · `https://static.ampcode.com/docs/apps-android-dark.webp`

**Seen but not examined:** Kibbler (iOS, needs a JetBrains plugin, last updated Feb 2026, no ratings), CodeVibe, MobileCLI, Cmd+Ctrl, VibeTunnel (browser terminal, open source), and [Beep](https://raw.githubusercontent.com/flashmind-labs/beep/main/README.md), whose README describes a signed iroh/QUIC mesh of desktops, phones and nodes. Beep is the closest architectural analogue to a mesh-based tool.

**Dropped or unconfirmed:**
- **Warp:** no native mobile app found; marketing mentions "phone" without detail.
- **Jules:** shutting down.
- **Vibe Kanban:** company closed April 2026; mobile browser only.
- **Sculptor and Claude Squad:** no mobile client.
- **Terragon:** status unknown.
- **CodeRemote:** not found.
- **Factory:** no first-party mobile app found.
- **Vercel:** no official app; third-party Zeitgeist only.

---

## 2. Mobile terminal and SSH apps: touch patterns to borrow

- **Termius** ([design post](https://termius.com/blog/new-touch-terminal-on-ios)):
  - Long-press Space and drag to send arrow keys, with three speed "gears"; long-press the terminal does the same.
  - An extra-keys panel modelled on the emoji keyboard holds special keys, snippets, shell history and appearance, with an Edit button to customise.
  - Image (not viewed): `https://is1-ssl.mzstatic.com/image/thumb/PurpleSource211/v4/65/c2/b1/65c2b1da-50c8-50e3-105b-79a17649ce55/6.5in_2.jpg/320x480bb.jpg`
- **Prompt 3** ([keyboard docs](https://help.panic.com/prompt/prompt-keyboard/)):
  - A customisable Extra Keyboard Row.
  - "Clips": one-tap snippets, global or per server.
- **Blink Shell** ([docs](https://docs.blink.sh)):
  - Two-finger tap opens a new shell; horizontal swipe switches shells.
  - The Smart Keys bar hides when a hardware keyboard is attached.
  - Open source.
- **Termux** ([extra keys guide](https://mobile-coding-hub.github.io/termux/customisation/extra_keys)):
  - The extra-keys row is declared in a config file, with swipe-up popup keys for a second action.
  - Borrow the idea of a user-editable key bar definition.
- **La Terminal** ([App Store](https://apps.apple.com/us/app/la-terminal-mosh-ssh-client/id1629902861)):
  - Shows whether a remote program is running, waiting for input, finished or failed.
  - Sends a local notification when it needs you; keeps SSH alive in the background on iOS 26.
- **Echo** ([App Store](https://apps.apple.com/us/app/echo-ssh-mosh-client/id6758669847)): Ghostty-backed and minimal; a visual reference only (not viewed).
- **Inside agent clients:**
  - Paseo: two-row key grid.
  - T3 Code: single key row plus a port-forward card.
  - Tactic Remote: slash-command chips as a second row.
  - Moshi: tmux-prefix shortcuts and swipe between windows.

---

## 3. Adjacent mobile UX worth borrowing

- **Linear Mobile:**
  - The Inbox has Priority and Other tabs ([changelog](https://linear.app/changelog/2026-09-03-priority-inbox)).
  - *(screenshot)* A partial swipe reveals a coloured "Unread" action.
  - *(screenshot)* Agent events sit in the same inbox as human ones ("Codex needs input: Would you like to proceed with option 1 or option 2?").
  - Tap a diff line to add it to your steering message ([coding sessions](https://linear.app/changelog/2026-07-30-coding-sessions-on-mobile)).
  - Guided Reviews split a large PR into sections sized for a phone; viewed state syncs with desktop ([Mobile Diffs](https://linear.app/now/mobile-diffs)).
  - Images:
    - `https://is1-ssl.mzstatic.com/image/thumb/PurpleSource221/v4/7f/ee/d8/7feed884-5d24-9a29-4850-a1301f0f761a/inbox.png/320x480bb.jpg`
    - `https://is1-ssl.mzstatic.com/image/thumb/PurpleSource221/v4/a8/f6/5e/a8f65e4f-b0e7-c142-cd2e-38d4b295391f/agent.png/320x480bb.jpg`
- **Linear's Liquid Glass write-up** ([post](https://linear.app/now/linear-liquid-glass)):
  - They built their own glass (blur, gradient, shader specular highlight) and skipped refraction for readability in dense UI.
  - A custom tab bar can exceed five items.
  - Touch "lifts" an element; highlights move with interaction.
  - A solid-outline fallback applies under Increase Contrast.
  - Framed as "Aqua vs ProKit": expressive material, professional discipline.
- **GitHub Mobile:** the small-screen diff conventions in 1.4.
- **Tailscale** ([iOS redesign](https://tailscale.com/blog/reimagining-tailscale-for-ios)):
  - The device list mirrors the admin console's status language.
  - Long-press a device to copy its IP or ping it.
  - The last-used exit node is remembered as a one-tap toggle.
  - Devices can be pinned to the top ([Windows GUI post](https://tailscale.com/blog/windows-gui-features-1106)).
  - Image: `https://cdn.sanity.io/images/w77i7m8x/production/e4f26bd45af7bdd2200d96f5057033c88ae594d0-3404x2340.png`
- **Home Assistant:**
  - The default dashboard is organised into Favorites, Areas and Summaries ([PCWorld](https://www.pcworld.com/article/3053761/home-assistants-default-dashboard-got-a-major-glow-up.html)).
  - Summary cards appear on mobile without extra taps ([2026.1 release](https://www.home-assistant.io/blog/2026/01/07/release-20261/)).
- **Railway** ([App Store](https://apps.apple.com/us/app/railway/id6755712493), not viewed): services, logs, metrics and one-tap rollback. **Zeitgeist** (third-party, for Vercel) lets you configure notifications per project and limit them to production.
- **Lock-screen progress:**
  - [Android 16 progress-centric notifications](https://developer.android.com/about/versions/16/features/progress-centric-notifications): segments for phases, points for milestones, action buttons; promotion to a Live Update is a separate step.
  - [Android Live Updates sample](https://github.com/android/platform-samples/tree/main/samples/user-interface/live-updates).
  - [Just Eat Takeaway write-up](https://medium.com/justeattakeaway-tech/live-updates-and-progress-notifications-for-android-16-at-jet-b0c87eab17b4): promoted visibility and status-bar chips.
  - [Apple Live Activities guidelines](https://developer.apple.com/design/human-interface-guidelines/live-activities): the page did not render through my fetcher, so read it directly.
- **Not verified with current sources (omitted):** Slack, Discord, Things 3, Arc Search and Telegram. Searches returned only old or secondary material.

---

## 4. Design write-ups and guidelines

- **Agent inbox and ambient agents:**
  - [UX for Agents, Part 2: Ambient](https://www.langchain.com/blog/ux-for-agents-part-2-ambient): human on the loop, an expandable step timeline, a prioritised inbox, "ask for input, not drafts".
  - [Introducing ambient agents](https://www.langchain.com/blog/introducing-ambient-agents): the notify / question / review triad.
- **Roundups:**
  - [Flavio Copes](https://flaviocopes.com/coding-agents-from-phone/), updated 2026-12-28; the broadest neutral table.
  - Vendor-written, useful for complaints: [Nimbalyst](https://nimbalyst.com/blog/best-mobile-apps-for-claude-code-2026/), [Grass](https://codeongrass.com/blog/best-app-to-control-coding-agents-from-mobile/), [Moshi](https://getmoshi.app/articles/best-ios-terminal-app-coding-agent).
- **iOS 26:**
  - Apple's WWDC25 sessions on adopting the new design ([284](https://developer.apple.com/videos/play/wwdc2025/284/), [323](https://developer.apple.com/videos/play/wwdc2025/323/)): floating tab bars that minimise on scroll, scroll-edge effects, inset glass sheets (via search summary).
  - Linear's post above is the best dev-tool interpretation.
- **Material 3 Expressive:**
  - [Motion spec](https://m3.material.io/styles/motion/overview) (not opened).
  - [Material Components Android motion docs](https://raw.githubusercontent.com/material-components/material-components-android/master/docs/theming/Motion.md): six spring tokens (via search summary).

---

## 5. Synthesis

### 5.1 Strongest patterns

1. **Home grouped by what needs you**, not by recency: Needs input → Working → Ready to review → Done. *Paseo, Moshi, Antigravity, Devin.*
2. **Approve from the list** without opening the session. *Sozoro; Claude's brief removal shows the cost for parallel users.*
3. **Approval card docked above the composer**, showing the exact command, the working directory and a scope choice (once / this session). *Antigravity, Sozoro.*
4. **One aggregate lock-screen surface**: "3 active · 2 need attention" with per-agent state. *T3 Code, Grok Build, GitHub (also Android Live Updates).* Moshi adds Approve / Deny on the card itself.
5. **Notify only on blocked or finished**, and suppress when the user is at the desk. *Antigravity; Claude's presence rule.*
6. **Fold tool calls** to one line ("Used 7 tools", "Worked for 2m ›") with drill-down. *OpenCode, T3, Devin, Antigravity.* Paseo's verb-plus-path rows are the best medium density.
7. **Machine as a first-class dimension**: a top switcher, the machine name on every row, an environments screen with health. *Antigravity, T3 Code, Bionic, Sozoro.*
8. **Composer on the home screen** with target chips (machine or cloud, repo, branch, model). *Antigravity, Grok Build.*
9. **Composer power row**: `/` commands, `@` files, image, history, mic. *Sozoro, Paseo.* Tactic puts slash chips above the keyboard.
10. **Two voice modes**: dictation into the draft with no auto-send, and a live call. *Bionic; OpenCode, Devin, Happy, Amp.*
11. **Phone-sized diff review**: unified view, per-file collapse plus viewed checkbox, a jump-to-file sheet, a sticky merge bar. *GitHub, Paseo, T3.* Tap-a-line-to-steer and guided sections are *Linear's*.
12. **Offline honesty**: an "Unsent — sends on reconnect" queue and cached transcripts. *T3 Code, Nimbalyst, Bionic.*
13. **Usage limits where decisions happen**: in the model picker per account, on the home strip, in widgets. *Happy, Sozoro, Moshi; Nimbalyst for context percent.*
14. **Terminal as a peer of chat**: a compact key bar, a port-forward card, drag-for-arrows. *T3 Code, Paseo, Termius.*
15. **Evidence over logs**: walkthrough video, screenshots, preview links, checklists. *Grok Build, Devin, Antigravity, Linear.*
16. **Triage verbs**: pin, snooze, settle or archive. *T3 Code, Antigravity, Linear.*

### 5.2 Failures to avoid

- **Unreliable approval transport.** Approvals that never arrive hang a session for hours. Approvals need acknowledgement state, timeouts, idempotency and first-answer-wins across devices.
- **Forcing a session open to approve.** This turns parallel work into serial work.
- **Ambiguous host state.** Claude's docs concede a "Can't reach" message does not tell you whether the agent is still working. Show host health separately from session state.
- **Version skew and wrapper fragility.** T3's "Client not supported" errors and Omnara's abandonment of CLI wrapping are the cautionary cases.
- **Wrong extremes.** A mirrored terminal with no mobile adaptation, or no terminal or file browser at all (Grok Build's stated limit).
- **Skim-approval.** Small screens invite it. One Reddit user (quoted by Grass, about the PhoneCMD app) wanted a clear record of what ran and an easy way to stop it.
- **Scroll and navigation regressions.** Transcripts that jump, a tab that reopens the last chat, duplicate Live Activity cards, a cluttered customisable bar.
- **Security shortcuts.** Pairing URLs that act as passwords; relays that hold transcripts; unaudited E2EE claims.
- **Gating.** Region locks, plan locks and mandatory cloud storage for what is nominally a local remote.

### 5.3 Visual and motion trends for a dark developer app

- **Near-black monochrome with one accent.** Paseo (green), Sozoro (orange), Moshi (lime) and OpenCode (white on black) all use backgrounds near #000–#111, hairline borders and low-contrast secondary text.
- **Colour means status only.** Orange or amber for needs-you, blue for working, green for done. Status is a small dot plus a right-aligned text label, not a large badge.
- **Monospace is rationed** to code, paths, branch chips and commands.
- **Floating glass chrome.** Circular back buttons, a centred title pill with a subtitle, and a floating bottom bar with a detached compose button (Linear, OpenCode, Happy, Devin). Many apps now require iOS 26.
- **For dense tools, follow Linear:** translucency and specular highlight without refraction, and a solid fallback for accessibility.
- **Everything actionable is bottom-anchored:** composer, approval card, merge bar, jump-to-file sheet.
- **Motion:** springs rather than fixed durations on Android (per the Material docs); touch-lift and moving highlights on iOS (Linear); fades under reduced motion.
- **Android specifics:** Live Update chips, segmented progress, two-pane layouts on foldables (Antigravity).
- **Native rewrites signal quality.** Happy moved from Expo to Swift and Kotlin; Nimbalyst markets "no web wrapper". Paseo, T3 Code (React Native) and Sozoro (Flutter) show cross-platform can still rate 4.8+.

### 5.4 Gaps a multi-machine, mesh-based, multi-agent tool could own

1. **A real fleet view.** Most products pair a phone to hosts one at a time. None show cross-machine topology, move a session between machines, or reach a sleeping host through an awake peer.
2. **Private by construction.** First-party clients route through, and often store transcripts on, vendor clouds. Direct or mesh transport with self-hosting and verifiable E2EE is only partly served (Paseo, HAPI, OpenCode, Bionic).
3. **Sub-agent supervision.** Lists are flat. Happy indents, Sozoro uses chips, Claude lists stoppable subagents. Nobody offers a navigable agent tree with per-node stop, approve and usage on a phone.
4. **Approval policy and audit.** Missing everywhere: batch-approve similar requests, risk tiers, per-machine rules, and a log of what was approved from which device, with undo or stop.
5. **Host health and wake.** "Keep awake" toggles exist. Battery, lid, network and remote wake through a mesh peer do not.
6. **Cross-provider, cross-machine usage with forecasting.** Moshi and Happy come closest, but per device or per account only.
7. **Android parity.** Only GitHub confirmed Android Live Updates. Moshi, Nimbalyst and Bionic are iOS-only.
8. **Chat and terminal as equals.** Only Paseo and T3 Code attempt it. Add La Terminal-style program status and Termius-grade input.
9. **Guided review for local agents.** Sectioned review and tap-a-line-to-steer exist only for cloud PRs (Linear, Devin).
10. **Multi-client semantics.** No product explains what happens when phone, desktop and terminal all drive one session.