// The forge's side of the source control panel: the repository's pull
// requests, issues and Actions runs on GitHub, Forgejo or Gitea, listed, and
// one of them shown in full, to read, comment on, review, check out, run
// again, or hand to an agent. What the window asks the panel to show comes
// through the hidden open command.

import type { RunCommandResponse } from "@mako/plugin";
import type {
  AgentProfile,
  ForgeCheck,
  ForgeComment,
  ForgeDoneEvent,
  ForgeFilter,
  ForgeItem,
  ForgeItemState,
  ForgeKind,
  ForgeServiceFailedLogsRequest,
  ForgeServiceFailedLogsResponse,
  ForgeServiceListRequest,
  ForgeServiceListResponse,
  ForgeServiceRunRequest,
  ForgeServiceRunResponse,
  ForgeServiceViewRequest,
  ForgeServiceViewResponse,
  GitServiceDraftTextRequest,
  GitServiceDraftTextResponse,
  KeptForgeItem,
  Mako,
  MergeMethod,
  PanelState,
  PanelView,
  ScopeContext,
  SessionEvent,
  StackInfo,
  Tone,
  Translator,
} from "./types.js";
import type {
  CoreJobMeta,
  LiveGuideState,
  StackPrsEntry,
  StoredGuideRecord,
  ViewedJobPayload,
} from "./state.js";
import { listAvailableAgents, selectFallbackAgent, tailUtf8, utf8Length } from "./autofix.js";
import { lastLines, shortHash } from "./i18n.js";
import {
  GUIDE_SCHEMA,
  GUIDE_TIMEOUT_MS,
  MAX_PROMPT_BYTES,
  MAX_STACK,
  baseRef,
  fitPrompt,
  guidePrompt,
  isViewed,
  loadGuide,
  markViewed,
  missingBranches,
  readGuide,
  saveGuide,
  sectionPrompt,
  settleViewed,
  stackOf,
  viewedDone,
  viewedPending,
} from "./review.js";
import {
  asRuntimeState,
  attachStateSerializer,
  clearNote,
  closeDialog,
  ensureJobs,
  forgeRevalidated,
  lightReload,
  openDialog,
  rememberLocale,
  setBusy,
  setNote,
  settleBusy,
  translator,
  truncateRunes,
  unsaved,
} from "./state.js";

// The panel's tabs, in order; those of the forge list a kind of item.
export const VIEWS: readonly PanelView[] = ["changes", "history", "issues", "prs", "actions"];
export const FORGE_KINDS: Partial<Record<PanelView, ForgeKind>> = { prs: "pr", issues: "issue", actions: "run" };
const KIND_VIEWS: Record<ForgeKind, PanelView> = { pr: "prs", issue: "issues", run: "actions" };
export const FILTERS: readonly ForgeFilter[] = ["open", "closed", "all"];

export interface NavOption {
  view: PanelView;
  label: string;
  count: string;
}

export interface ItemLook {
  label: string;
  tone: Tone;
  icon: string;
}

export interface CommitCheckLook extends ItemLook {
  number: number;
}

export interface RunGroup {
  key: string;
  head: string;
  headOid: string;
  title: string;
  event: string;
  updated: string;
  runs: ForgeItem[];
}

interface PendingOpen {
  arg: string;
  at: number;
}

interface GuideTag {
  guide: number;
  gen: number;
  scope: string;
  head: string;
}

function isPanelView(v: string): v is PanelView {
  return (VIEWS as readonly string[]).includes(v);
}

function isForgeKind(v: string): v is ForgeKind {
  return v === "pr" || v === "issue" || v === "run";
}

function isForgeFilter(v: string): v is ForgeFilter {
  return (FILTERS as readonly string[]).includes(v);
}

function isViewedJobPayload(v: CoreJobMeta["viewed"]): v is ViewedJobPayload {
  return Boolean(v && typeof v === "object" && "n" in v && "seqs" in v);
}

// A list or an item is read again once it is this old, and while the panel
// shows the forge it loads at least every FORGE_POLL_SECONDS.
const LIST_TTL_MS = 30_000;
const ITEM_TTL_MS = 30_000;
// QUIET_TTL_MS is how long a list another view reads beside its own keeps.
const QUIET_TTL_MS = 120_000;
const PENDING_TTL_MS = 25_000;
export const FORGE_POLL_SECONDS = 30;
// REVALIDATE_SECONDS is how soon the timed load after a click that showed
// the forge as last read comes: the host's soonest.
export const REVALIDATE_SECONDS = 15;
// CLICK_STALE_MS is how old a list or an item a click shows as it was last
// read, the next timed load reading it again: the network is not waited on
// while the user is at the panel. Older than that, the click reads it.
const CLICK_STALE_MS = 2 * 60_000;
// ITEMS_KEPT is how many pull requests, issues and runs read in full a
// panel keeps, to show again at once when opened again.
const ITEMS_KEPT = 20;
const FORGE_SEEN_MS = 2 * 60_000;

// How much of what the forge wrote the panel shows.
const MAX_BODY_RUNES = 16_000;
const MAX_COMMENT_RUNES = 4_000;

// forgeSeenByScope maps scopeKey to when that panel last showed the forge;
// pending maps a folder scope to what the open command asked of its panel,
// which the panel's next load takes up.
const forgeSeenByScope = new Map<string, number>();
const pending = new Map<string, PendingOpen>();

export function forgeShown(scopeKey?: string, now = Date.now()): boolean {
  for (const [key, at] of forgeSeenByScope) {
    if (now - at >= FORGE_SEEN_MS) forgeSeenByScope.delete(key);
  }
  if (scopeKey !== undefined) {
    return forgeSeenByScope.has(String(scopeKey));
  }
  return forgeSeenByScope.size > 0;
}

type ForgeCallCtx = Partial<Pick<ScopeContext, "scopeKey" | "forge">> | null | undefined;

function callForgeList(
  ctx: ForgeCallCtx,
  mako: Mako,
  req: ForgeServiceListRequest = {},
): Promise<ForgeServiceListResponse> {
  if (ctx && ctx.forge && typeof ctx.forge.list === "function") {
    return ctx.forge.list(req);
  }
  return mako.forge.list({ target: { scope: ctx ? ctx.scopeKey : "" }, ...req });
}

function callForgeView(
  ctx: ForgeCallCtx,
  mako: Mako,
  req: ForgeServiceViewRequest = {},
): Promise<ForgeServiceViewResponse> {
  if (ctx && ctx.forge && typeof ctx.forge.view === "function") {
    return ctx.forge.view(req);
  }
  return mako.forge.view({ target: { scope: ctx ? ctx.scopeKey : "" }, ...req });
}

function callForgeRun(
  ctx: ForgeCallCtx,
  mako: Mako,
  req: ForgeServiceRunRequest = {},
): Promise<ForgeServiceRunResponse> {
  if (ctx && ctx.forge && typeof ctx.forge.run === "function") {
    return ctx.forge.run(req);
  }
  return mako.forge.run({ target: { scope: ctx ? ctx.scopeKey : "" }, ...req });
}

function callForgeFailedLogs(
  ctx: ForgeCallCtx,
  mako: Mako,
  req: ForgeServiceFailedLogsRequest = {},
): Promise<ForgeServiceFailedLogsResponse> {
  if (ctx && ctx.forge && typeof ctx.forge.failedLogs === "function") {
    return ctx.forge.failedLogs(req);
  }
  return mako.forge.failedLogs({ target: { scope: ctx ? ctx.scopeKey : "" }, ...req });
}

function errMsg(err: unknown): string {
  if (err && typeof err === "object" && "message" in err && (err as { message?: unknown }).message) {
    return String((err as { message?: unknown }).message);
  }
  return String(err || "");
}

// forgeLabel names a forge as its users do.
export function forgeLabel(forge: string | null | undefined): string {
  switch (forge) {
    case "forgejo":
      return "Forgejo";
    case "gitea":
      return "Gitea";
    default:
      return "GitHub";
  }
}

// forgeIcon is a forge's icon.
export function forgeIcon(forge: string | null | undefined): string {
  return !forge || forge === "github" ? "github" : "git-merge";
}

// hasForge says the panel's repository is on a forge, or may be: its tabs
// show until the branch's status says there is none.
export function hasForge(s: Pick<PanelState, "forgeName" | "forgeChecked">): boolean {
  return Boolean(s.forgeName) || !s.forgeChecked;
}

// navOptions are the panel's tabs, each its view, its label, and the count
// beside it: the changes' is how many files changed.
export function navOptions(s: PanelState, t: Translator): NavOption[] {
  const files = (s.status && s.status.files) || [];
  const labels: Record<PanelView, string> = {
    changes: t("Changes (tab)"),
    history: t("History"),
    prs: t("PRs"),
    issues: t("Issues"),
    actions: t("Actions"),
  };
  const counts: Partial<Record<PanelView, string>> = {
    changes: files.length > 0 ? String(files.length) : "",
  };
  const forge = hasForge(s);
  return VIEWS.filter((v) => forge || !FORGE_KINDS[v]).map((v) => ({ view: v, label: labels[v], count: counts[v] || "" }));
}

// itemNumber reads a number the forge or an argument gives: a whole number
// at least 0, or -1.
function itemNumber(v: unknown): number {
  const n = Number(v);
  return Number.isFinite(n) && n >= 0 && n === Math.trunc(n) ? n : -1;
}

function itemOf(fields: ForgeItemState): ForgeItemState {
  return unsaved({ ...fields }, { kind: fields.kind, number: fields.number, detail: null, err: "", at: 0 });
}

// keptItems are the items a panel read in full, newest last, kept with the
// panel's state but not saved with it.
function keptItems(s: PanelState): KeptForgeItem[] {
  const rs = asRuntimeState(s);
  if (!rs.keptItems || !Array.isArray(rs.keptItems.list)) rs.keptItems = unsaved({ list: [] }, undefined);
  return rs.keptItems.list;
}

function keepItem(s: PanelState, it: ForgeItemState): void {
  if (!it.detail || it.err || it.number <= 0) return;
  const list = keptItems(s);
  const i = list.findIndex((x) => x.kind === it.kind && x.number === it.number);
  if (i >= 0) list.splice(i, 1);
  list.push({ kind: it.kind, number: it.number, detail: it.detail, at: it.at });
  if (list.length > ITEMS_KEPT) list.splice(0, list.length - ITEMS_KEPT);
}

export function openItem(s: PanelState, kind: string, number: number | string): void {
  const n = itemNumber(number);
  if (!isForgeKind(kind) || !FORGE_KINDS[KIND_VIEWS[kind]] || n < 0) return;
  s.view = KIND_VIEWS[kind];
  if (!s.item || s.item.kind !== kind || s.item.number !== n) {
    // One read before shows at once, read again as it goes stale.
    const kept = n > 0 ? keptItems(s).find((x) => x.kind === kind && x.number === n) : null;
    s.item = itemOf(kept
      ? { kind, number: n, detail: kept.detail, err: "", at: kept.at }
      : { kind, number: n, detail: null, err: "", at: 0 });
    s.comment = "";
    const rs = asRuntimeState(s);
    rs.descOpen = null;
    rs.allPrFiles = false;
  }
}

export function closeItem(s: PanelState): void {
  s.item = null;
  s.comment = "";
}

export function openPrDialog(s: PanelState): void {
  openDialog(s, { kind: "pr", title: "", body: "", base: "", draft: false, err: "" });
}

// applyOpen shows what the open command's argument names.
export function applyOpen(s: PanelState, arg: string | null | undefined): void {
  const raw = String(arg || "").trim();
  const [what, rest] = raw.includes(":") ? [raw.slice(0, raw.indexOf(":")), raw.slice(raw.indexOf(":") + 1)] : [raw, ""];
  switch (what) {
    case "view":
      if (isPanelView(rest)) {
        s.view = rest;
        s.item = null;
        if (FORGE_KINDS[rest]) s.listForce = true;
      }
      return;
    case "pr":
    case "issue":
      openItem(s, what, rest || 0);
      return;
    case "run":
      if (itemNumber(rest) > 0) {
        openItem(s, "run", rest);
      } else {
        s.view = "actions";
        s.item = null;
        s.listForce = true;
      }
      return;
    case "commit":
      // A commit by its whole hash, opened in the history.
      if (/^[0-9a-f]{40}([0-9a-f]{24})?$/.test(rest)) {
        s.view = "history";
        s.item = null;
        if (!s.commit || s.commit.hash !== rest) {
          asRuntimeState(s).commitAllFiles = false;
          s.commit = { hash: rest, info: null, loading: true, err: "" };
        }
      }
      return;
    case "create_pr":
      s.view = "prs";
      if (!s.dialog || s.dialog.kind !== "pr") openPrDialog(s);
  }
}

// queueOpen keeps what the open command asked for the folder's panel, for
// its next load, should the panel not be showing yet.
export function queueOpen(scopeKey: string, arg: string): void {
  pending.set(String(scopeKey || ""), { arg: String(arg || ""), at: Date.now() });
}

// loadForge reads what the panel's view shows of the forge as it goes
// stale. A click's load (click) reads only what it has not read yet, or
// read long ago, and leaves the rest to the next timed load.
export async function loadForge(
  s: PanelState,
  ctx: ScopeContext,
  mako: Mako,
  click?: boolean,
): Promise<void> {
  attachStateSerializer(s);
  rememberLocale(s, ctx);
  const key = (ctx && ctx.scopeKey) || (s && s.scopeKey) || "";
  const asked = pending.get(key);
  if (asked) {
    pending.delete(key);
    if (Date.now() - asked.at < PENDING_TTL_MS) applyOpen(s, asked.arg);
  }
  const kind = FORGE_KINDS[s.view];
  if (!click) forgeRevalidated(key);
  if (!hasForge(s)) {
    forgeSeenByScope.delete(key);
    return;
  }
  if (s.view === "history") {
    forgeSeenByScope.delete(key);
    // The history says how each commit's runs went: the runs, quietly.
    await loadList(s, ctx, mako, "run", true, Boolean(click));
    return;
  }
  if (!kind) {
    forgeSeenByScope.delete(key);
    return;
  }
  forgeSeenByScope.set(key, Date.now());
  if (s.item && s.item.kind === kind) {
    await loadItem(s, ctx, mako, Boolean(click));
    if (kind === "pr") {
      // The stack it is one of is told from the open pull requests.
      await loadStackPrs(s, ctx, mako, Boolean(click));
      await loadPrGuide(s, ctx, mako);
    }
  } else {
    if (s.item) s.item = null;
    await loadList(s, ctx, mako, kind, false, Boolean(click));
  }
}

async function loadList(
  s: PanelState,
  ctx: ScopeContext,
  mako: Mako,
  kind: ForgeKind,
  quiet: boolean,
  click: boolean,
): Promise<void> {
  const filter: ForgeFilter = kind === "run" ? "all" : (s.filters && s.filters[kind]) || "open";
  if (!s.lists || typeof s.lists !== "object") s.lists = {};
  const cur = s.lists[kind];
  const age = cur && cur.filter === filter ? Date.now() - cur.at : Infinity;
  // What another view shows beside its own is read as seldom as it keeps.
  if (age < (quiet ? QUIET_TTL_MS : LIST_TTL_MS) && (quiet || !s.listForce)) return;
  if (click && age < CLICK_STALE_MS && (quiet || !s.listForce)) return;
  if (!quiet) s.listForce = false;
  const at = Date.now();
  try {
    const res = await callForgeList(ctx, mako, { kind, state: filter, max: kind === "run" ? 40 : 50 });
    s.lists[kind] = unsaved({
      filter,
      forge: (res && res.forge) || "",
      ops: (res && Array.isArray(res.ops)) ? res.ops : [],
      items: (res && Array.isArray(res.items)) ? res.items : [],
      err: "",
      at,
    }, undefined);
    if (res && res.forge) s.forgeName = res.forge;
  } catch (err) {
    const keep = cur && cur.filter === filter ? cur : { filter, forge: "", ops: [], items: [] };
    s.lists[kind] = unsaved({ ...keep, err: errMsg(err), at }, undefined);
  }
}

// loadStackPrs reads the open pull requests, which a pull request's stack is
// told from, as seldom as another view's list: the list shown, when it
// lists the open ones.
async function loadStackPrs(
  s: PanelState,
  ctx: ScopeContext,
  mako: Mako,
  click: boolean,
): Promise<void> {
  const shown = s.lists && s.lists.pr;
  if (shown && shown.filter === "open" && !shown.err && Date.now() - shown.at < QUIET_TTL_MS) return;
  const rs = asRuntimeState(s);
  const cur = rs.stackPrs;
  const age = cur ? Date.now() - Math.max(cur.at || 0, cur.triedAt || 0) : Infinity;
  if (age < QUIET_TTL_MS || (click && cur)) return;
  try {
    await readStackPrs(s, ctx, mako);
  } catch {
    // Read when it was, tried again only as seldom.
    rs.stackPrs = unsaved({
      items: cur ? cur.items : [],
      at: cur ? cur.at : 0,
      full: Boolean(cur && cur.full),
      triedAt: Date.now(),
    }, undefined);
  }
}

// STACK_LIST_MAX is how many open pull requests a stack is told among: a
// list as long may have left out a part of one.
const STACK_LIST_MAX = 100;

async function readStackPrs(s: PanelState, ctx: ScopeContext, mako: Mako): Promise<StackPrsEntry> {
  const res = await callForgeList(ctx, mako, { kind: "pr", state: "open", max: STACK_LIST_MAX });
  const items = (res && Array.isArray(res.items)) ? res.items : [];
  const entry: StackPrsEntry = unsaved({ items, at: Date.now(), full: items.length >= STACK_LIST_MAX }, undefined);
  asRuntimeState(s).stackPrs = entry;
  return entry;
}

// openPrs are the open pull requests the panel read last: the list shown
// of them, or the one read beside it, whichever is newer.
export function openPrs(s: PanelState): ForgeItem[] {
  const shown = s.lists && s.lists.pr;
  const a = shown && shown.filter === "open" && !shown.err && Array.isArray(shown.items) ? shown : null;
  const rs = asRuntimeState(s);
  const b = rs.stackPrs && Array.isArray(rs.stackPrs.items) ? rs.stackPrs : null;
  if (a && (!b || (Number(a.at) || 0) >= (Number(b.at) || 0))) return a.items;
  return b ? b.items : [];
}

// prStack is the stack of the pull request shown, null for none.
export function prStack(s: PanelState): StackInfo | null {
  const d = s.item && s.item.kind === "pr" && s.item.detail;
  if (!d || !d.item) return null;
  return stackOf(openPrs(s), d.item);
}

// loadPrGuide reads the review guide kept of the pull request shown, once.
async function loadPrGuide(s: PanelState, ctx: ScopeContext, mako: Mako): Promise<void> {
  const n = s.item ? s.item.number : 0;
  const rs = asRuntimeState(s);
  if (!(n > 0) || (rs.guide && rs.guide.pr === n)) return;
  // One being written still, which the panel went away from and back.
  const run = rs.guideRuns && rs.guideRuns[n];
  if (run) {
    rs.guide = run;
    return;
  }
  const rec = await loadGuide(ctx, mako, (ctx && ctx.scopeKey) || "", n);
  if (s.item && s.item.number === n && !(rs.guide && rs.guide.pr === n)) {
    rs.guide = unsaved<LiveGuideState>({ pr: n, status: rec ? "done" : "", rec, err: "" }, undefined);
  }
}

async function loadItem(s: PanelState, ctx: ScopeContext, mako: Mako, click: boolean): Promise<void> {
  const it = s.item;
  if (!it) return;
  const age = it.detail ? Date.now() - it.at : Infinity;
  if (age < ITEM_TTL_MS && !s.itemForce) return;
  if (click && age < CLICK_STALE_MS && !s.itemForce) return;
  s.itemForce = false;
  const at = Date.now();
  try {
    const res = await callForgeView(ctx, mako, { kind: it.kind, number: it.number });
    if (s.item !== it) return;
    const next = itemOf({ ...it, detail: res || {}, err: "", at });
    // The branch's pull request, asked for as number 0, goes by its own.
    if (it.kind === "pr" && it.number === 0 && res && res.item && Number(res.item.number) > 0) {
      next.number = Number(res.item.number);
    }
    s.item = next;
    keepItem(s, next);
    if (next.kind === "pr") settleViewed(s, next.number, at);
  } catch (err) {
    if (s.item !== it) return;
    s.item = itemOf({ ...it, err: errMsg(err), at });
  }
}

// Prompts handed to agents ---------------------------------------------------

function where(c: ForgeComment): string {
  if (!c.path) return "";
  return Number(c.line) > 0 ? `${c.path}:${c.line}` : c.path;
}

// reviewPrompt asks an agent to address a pull request's review: its
// reviews' bodies and its comments on lines, the conversation left out.
export function reviewPrompt(detail: ForgeServiceViewResponse | null | undefined): string {
  const it: ForgeItem = (detail && detail.item) || {};
  const lines = [`Address the review of pull request #${it.number}: ${it.title || ""}`, it.url || ""];
  for (const c of (detail && detail.comments) || []) {
    if (!c.path && !c.review) continue;
    lines.push(`- ${where(c) || c.review} (${c.author}): ${String(c.body || "").trim()}`);
  }
  return fitPrompt(lines.join("\n").trim());
}

// issuePrompt asks an agent to resolve an issue.
export function issuePrompt(detail: ForgeServiceViewResponse | null | undefined): string {
  const it: ForgeItem = (detail && detail.item) || {};
  return fitPrompt(`Resolve issue #${it.number}: ${it.title || ""}\n${it.url || ""}\n\n${(detail && detail.body) || ""}`.trim());
}

// conflictPrompt asks an agent to resolve a conflicted file.
export function conflictPrompt(path: string, operation?: string): string {
  const op = operation || "merge";
  return `Resolve the ${op} conflict in ${path}: keep what both sides meant, remove the conflict markers, and run the tests. Do not continue or abort the ${op} yourself.`;
}

// logsPrompt asks an agent to fix a failed run, its failed steps' logs
// given.
export function logsPrompt(
  run: Pick<ForgeItem, "workflow" | "head" | "url">,
  logs: string,
): string {
  const head = `The ${run.workflow || "CI"} run on ${run.head || "the branch"} failed: ${run.url || ""}\nFix what failed. The failed steps' logs end:\n\`\`\`\n`;
  const tail = "\n```";
  // The logs keep their end, where the failure is.
  const room = MAX_PROMPT_BYTES - utf8Length(head) - utf8Length(tail);
  return head + tailUtf8(logs, Math.max(room, 0)) + tail;
}

// Handlers -------------------------------------------------------------------

function sendStringIntent(
  ctx: ScopeContext | null | undefined,
  mako: Mako,
  uiMethod: "openUrl" | "copy" | "draftMessage",
  cmdId: string,
  arg: string,
): Promise<RunCommandResponse> {
  if (ctx && ctx.ui && typeof ctx.ui[uiMethod] === "function") {
    return ctx.ui[uiMethod](arg);
  }
  return mako.commands.runCommand({ id: cmdId, arg });
}

function sendObjectIntent(
  ctx: ScopeContext | null | undefined,
  mako: Mako,
  uiMethod: "openDiff" | "newSession",
  cmdId: string,
  arg: Record<string, unknown>,
): Promise<RunCommandResponse> {
  if (ctx && ctx.ui && typeof ctx.ui[uiMethod] === "function") {
    return ctx.ui[uiMethod](arg);
  }
  return mako.commands.runCommand({ id: cmdId, arg: JSON.stringify(arg || {}) });
}

function findListItem(s: PanelState, kind: ForgeKind, number: number | string): ForgeItem | null {
  const list = s.lists && s.lists[kind];
  const n = Number(number);
  return ((list && list.items) || []).find((it) => Number(it.number) === n) || null;
}

function shownItem(s: PanelState, kind: string, number: number | string): ForgeItem | null {
  if (!isForgeKind(kind)) return null;
  const n = Number(number);
  if (s.item && s.item.kind === kind && s.item.detail && s.item.detail.item && Number(s.item.detail.item.number) === n) {
    return s.item.detail.item;
  }
  return findListItem(s, kind, n);
}

export function createForgeActions(mako: Mako, getCtx: (s?: PanelState) => ScopeContext) {
  // What the forge's tabs show is read without the work tree again.
  function reload(s: PanelState): void {
    lightReload(s, mako);
  }

  async function runForge(
    s: PanelState,
    req: ForgeServiceRunRequest,
    label: string,
    meta: CoreJobMeta = {},
  ): Promise<void> {
    if (s.busy) return;
    const ctx = getCtx();
    rememberLocale(s, ctx);
    setBusy(s, label);
    clearNote(s);
    try {
      const res = await callForgeRun(ctx, mako, req);
      const job = res && res.job ? String(res.job) : "";
      const jobs = ensureJobs(s);
      if (job) jobs[job] = { op: req.op, forge: true, ...meta };
    } catch (err) {
      setBusy(s, "");
      setNote(s, errMsg(err), true);
    }
  }

  // runForgeQuiet runs what needs no spinner, as marking a file viewed: the
  // panel shows it done at once, and says so only if the forge refuses.
  async function runForgeQuiet(
    s: PanelState,
    req: ForgeServiceRunRequest,
    meta: CoreJobMeta = {},
  ): Promise<boolean> {
    try {
      const ctx = getCtx();
      rememberLocale(s, ctx);
      const res = await callForgeRun(ctx, mako, req);
      const job = res && res.job ? String(res.job) : "";
      const jobs = ensureJobs(s);
      if (job) jobs[job] = { op: req.op, forge: true, quiet: true, ...meta };
      return true;
    } catch (err) {
      setNote(s, errMsg(err), true);
      return false;
    }
  }

  function prDetail(s: PanelState): (ForgeServiceViewResponse & { item: ForgeItem }) | null {
    const d = s.item && s.item.kind === "pr" && s.item.detail;
    return d && d.item && Number(d.item.number) > 0 ? { ...d, item: d.item } : null;
  }

  // stackToMove reads the open pull requests again and is the stack of the
  // one shown among them as they are now, before what moves it; null,
  // saying why, when it cannot tell the whole stack.
  async function stackToMove(s: PanelState): Promise<StackInfo | null> {
    const d = prDetail(s);
    if (!d) return null;
    const ctx = getCtx();
    rememberLocale(s, ctx);
    const t = ctx.t;
    let read: StackPrsEntry;
    try {
      read = await readStackPrs(s, ctx, mako);
    } catch (err) {
      setNote(s, errMsg(err), true);
      return null;
    }
    if (read.full) {
      setNote(s, t("There are too many open pull requests to be sure of the whole stack."), true);
      return null;
    }
    const st = stackOf(read.items, d.item);
    if (!st) {
      setNote(s, t("This pull request is no longer one of a stack."), true);
      return null;
    }
    if (st.truncated) {
      setNote(s, t("This stack has more than {max} pull requests and cannot be moved as a whole.", { max: MAX_STACK }), true);
      return null;
    }
    return st;
  }

  // endGuide ends guide run g, its status and error as said: whatever of
  // it comes back after is dropped.
  function endGuide(
    s: PanelState,
    g: LiveGuideState,
    status: LiveGuideState["status"],
    err: string,
  ): void {
    g.status = status;
    g.err = err;
    g.requestId = "";
    const rs = asRuntimeState(s);
    if (rs.guideRuns && rs.guideRuns[g.pr] === g) delete rs.guideRuns[g.pr];
  }

  // liveGuide is the guide run of pull request n that gen started, while it
  // has not ended: null for one ended, or another's.
  function liveGuide(s: PanelState | null | undefined, n: number, gen: number | undefined): LiveGuideState | null {
    const rs = s ? asRuntimeState(s) : null;
    const g = rs && rs.guideRuns && rs.guideRuns[n];
    return g && g.gen === gen ? g : null;
  }

  const on = {
    setView(s: PanelState, label?: string): void {
      const opt = navOptions(s, getCtx().t).find((o) => o.label === String(label || ""));
      if (!opt || opt.view === s.view) return;
      s.view = opt.view;
      s.item = null;
      s.comment = "";
      // The changes are read already; another tab's list is read as it
      // goes stale, shown meanwhile as it was.
      if (opt.view !== "changes") reload(s);
    },

    openItem(s: PanelState, kind?: string, number?: number | string): void {
      openItem(s, String(kind || ""), number ?? -1);
      reload(s);
    },

    closeItem(s: PanelState): void {
      closeItem(s);
      reload(s);
    },

    refreshForge(s: PanelState): void {
      s.listForce = true;
      s.itemForce = true;
      s.forgeForce = true;
      // The branch's status is read with the work tree's: a full load.
      mako.blocks.reload("panel");
    },

    setFilter(s: PanelState, kind?: string, filter?: string): void {
      const f = String(filter || "");
      if (!isForgeFilter(f) || (kind !== "pr" && kind !== "issue")) return;
      if (!s.filters || typeof s.filters !== "object") s.filters = { pr: "open", issue: "open" };
      s.filters[kind] = f;
      s.listForce = true;
      reload(s);
    },

    async openUrl(_s: PanelState, url?: string): Promise<void> {
      const u = String(url || "");
      if (!/^https?:\/\//.test(u)) return;
      await sendStringIntent(getCtx(), mako, "openUrl", "mako.openUrl", u);
    },

    async copyLink(_s: PanelState, url?: string): Promise<void> {
      if (!url) return;
      await sendStringIntent(getCtx(), mako, "copy", "mako.copyText", String(url));
    },

    // Opens a pull request's or run's URL, found by its number, from a row's
    // context menu.
    async openItemOnForge(s: PanelState, kind?: string, number?: number | string): Promise<void> {
      const it = shownItem(s, String(kind || ""), number ?? -1);
      if (it && it.url) await on.openUrl(s, it.url);
    },

    async copyItemLink(s: PanelState, kind?: string, number?: number | string): Promise<void> {
      const it = shownItem(s, String(kind || ""), number ?? -1);
      if (it && it.url) await on.copyLink(s, it.url);
    },

    async openPrFile(s: PanelState, path?: string): Promise<void> {
      const d = s.item && s.item.kind === "pr" && s.item.detail;
      const it = d && d.item;
      const f = ((d && d.files) || []).find((x) => x.path === path);
      if (!it || !f || !it.headOid) return;
      const ctx = getCtx();
      const repo = (s.status && s.status.root) || ctx.folder || "";
      await sendObjectIntent(ctx, mako, "openDiff", "mako.openDiff", {
        repo,
        path: f.path || "",
        from: f.from || "",
        status: f.status || "",
        added: Number(f.added) || 0,
        removed: Number(f.removed) || 0,
        binary: Boolean(f.binary),
        commit: it.headOid,
        pull: Number(it.number) || 0,
        preview: true,
      });
    },

    async checkoutPr(s: PanelState, number?: number | string): Promise<void> {
      const n = itemNumber(number);
      if (n <= 0) return;
      await runForge(s, { op: "pr_checkout", number: n }, getCtx().t("Checking out…"));
    },

    async newPrSession(s: PanelState, number?: number | string): Promise<void> {
      const it = shownItem(s, "pr", number ?? -1);
      if (!it) return;
      await sendObjectIntent(getCtx(), mako, "newSession", "mako.newSession", {
        worktree: true,
        branch: `pr-${it.number}`,
        base: it.base || "",
        pull: Number(it.number) || 0,
      });
    },

    async sendReview(s: PanelState): Promise<void> {
      const d = s.item && s.item.kind === "pr" && s.item.detail;
      if (!d || !d.item) return;
      await sendStringIntent(getCtx(), mako, "draftMessage", "mako.draftMessage", reviewPrompt(d));
    },

    async startOnIssue(s: PanelState): Promise<void> {
      const d = s.item && s.item.kind === "issue" && s.item.detail;
      if (!d || !d.item) return;
      await sendObjectIntent(getCtx(), mako, "newSession", "mako.newSession", { prompt: issuePrompt(d) });
    },

    async resolveConflict(s: PanelState, path?: string): Promise<void> {
      if (!path) return;
      const op = (s.status && s.status.operation) || "merge";
      await sendStringIntent(getCtx(), mako, "draftMessage", "mako.draftMessage", conflictPrompt(String(path), op));
    },

    showAllPrFiles(s: PanelState): void {
      asRuntimeState(s).allPrFiles = true;
    },

    // Viewed files ------------------------------------------------------

    toggleViewedFiles(s: PanelState, open?: unknown): void {
      asRuntimeState(s).viewedOpen = Boolean(open);
    },

    async toggleViewed(s: PanelState, path?: string, val?: unknown): Promise<void> {
      const d = prDetail(s);
      if (!d || !path) return;
      const n = Number(d.item.number);
      const f = (d.files || []).find((x) => x.path === path);
      if (!f) return;
      const viewed = val === "on" || val === true || val === "true";
      const seqs = markViewed(s, n, [path], viewed);
      const ok = await runForgeQuiet(
        s,
        { op: viewed ? "file_viewed" : "file_unviewed", number: n, paths: [path] },
        { viewed: { n, seqs } },
      );
      if (!ok) viewedDone(s, n, seqs, false);
    },

    async markAllViewed(s: PanelState): Promise<void> {
      const d = prDetail(s);
      if (!d) return;
      const n = Number(d.item.number);
      const paths = (d.files || [])
        .filter((f) => !isViewed(s, n, f))
        .map((f) => String(f.path || ""))
        .filter(Boolean)
        .slice(0, 300);
      if (paths.length === 0) return;
      const seqs = markViewed(s, n, paths, true);
      const ok = await runForgeQuiet(s, { op: "file_viewed", number: n, paths }, { viewed: { n, seqs } });
      if (!ok) viewedDone(s, n, seqs, false);
    },

    // Stacks -----------------------------------------------------------

    async askRestack(s: PanelState, push?: unknown): Promise<void> {
      const st = await stackToMove(s);
      if (!st) return;
      const t = getCtx().t;
      const missing = missingBranches(s.status, st.prs);
      if (missing.length > 0) {
        setNote(s, t("Check out {branch} here first: a restack moves the stack's branches in this work tree.", { branch: missing[0] }), true);
        return;
      }
      const d = prDetail(s);
      const base = baseRef(s.status, st.base, (d && d.remote) || "");
      openDialog(s, {
        kind: "confirm",
        op: "restack",
        branches: st.prs.map((p) => String(p.head || "")),
        branch: base,
        force: Boolean(push),
        variant: "",
        titleKey: push ? "Restack and push {count} branches?" : "Restack {count} branches?",
        titleParams: { count: st.prs.length },
        bodyKey: push
          ? "Each branch is rebased onto the one below it, the bottom onto {base}, and each is pushed to its own branch on the remote with --force-with-lease, unless the remote has commits of it not taken in here. Their commits are rewritten."
          : "Each branch is rebased onto the one below it, the bottom onto {base}. Their commits are rewritten; push them after.",
        bodyParams: { base },
        actionKey: push ? "Restack and push" : "Restack",
        busyKey: "Restacking…",
      });
    },

    // askMerge asks how to merge the pull request shown, or its stack up to
    // it, bottom first.
    async askMerge(s: PanelState, whole?: unknown): Promise<void> {
      const d = prDetail(s);
      if (!d) return;
      const st = whole ? await stackToMove(s) : null;
      if (whole && !st) return;
      const prs = st ? st.prs.slice(0, st.index + 1) : [d.item];
      const heads = prs.map((p) => String(p.headOid || ""));
      if (whole && heads.some((h) => !/^[0-9a-f]{7,64}$/.test(h))) {
        setNote(s, getCtx().t("The forge did not say the head of each pull request of the stack."), true);
        return;
      }
      openDialog(s, {
        kind: "merge",
        numbers: prs.map((p) => Number(p.number)),
        titles: prs.map((p) => String(p.title || "")),
        heads,
        base: st ? st.base : String(d.item.base || ""),
        method: "merge",
      });
    },

    setMergeMethod(s: PanelState, label?: string): void {
      const d = asRuntimeState(s).dialog;
      if (!d || d.kind !== "merge" || d.numbers.length > 1) return;
      const t = getCtx().t;
      const methods: Record<string, MergeMethod> = {
        [t("Merge commit")]: "merge",
        [t("Squash")]: "squash",
        [t("Rebase")]: "rebase",
      };
      const m = methods[String(label || "")];
      if (m) d.method = m;
    },

    async submitMerge(s: PanelState): Promise<void> {
      const d = asRuntimeState(s).dialog;
      if (!d || d.kind !== "merge") return;
      const t = getCtx().t;
      if (s.busy) {
        const msg = t("Wait for the current operation to finish.");
        d.err = msg;
        setNote(s, msg, true);
        return;
      }
      closeDialog(s);
      const heads = Array.isArray(d.heads) ? d.heads : [];
      if (d.numbers.length === 1) {
        const req: ForgeServiceRunRequest = { op: "pr_merge", number: d.numbers[0], method: d.method };
        if (/^[0-9a-f]{7,64}$/.test(heads[0] || "")) req.heads = [heads[0]];
        await runForge(s, req, t("Merging…"));
      } else {
        // A stack merges by merge commits only, as the dialog says.
        await runForge(s, { op: "stack_merge", numbers: d.numbers, heads, base: d.base, method: "merge" }, t("Merging the stack…"));
      }
    },

    // Review guides ----------------------------------------------------

    // reviewGuide has an agent write a guide to the pull request shown, in a
    // checkout of its head, fetched first.
    async reviewGuide(s: PanelState): Promise<void> {
      const d = prDetail(s);
      if (!d || s.busy) return;
      const ctx = getCtx();
      const t = ctx.t;
      const n = Number(d.item.number);
      if (!ctx.projectId) {
        setNote(s, t("Add this folder to a project to have an agent write a review guide."), true);
        return;
      }
      const rs = asRuntimeState(s);
      if (!rs.guideRuns || typeof rs.guideRuns !== "object") rs.guideRuns = unsaved({}, undefined);
      if (rs.guideRuns[n]) return; // being written already
      const prev = rs.guide && rs.guide.pr === n ? rs.guide.rec : null;
      const gen = (Number(rs.guideGen) || 0) + 1;
      rs.guideGen = gen;
      const g = unsaved<LiveGuideState>({
        pr: n, gen, status: "fetching", rec: prev, err: "", requestId: "",
        project: ctx.projectId, root: ctx.folder || "", scopeKey: ctx.scopeKey || "",
      }, undefined);
      rs.guide = g;
      rs.guideRuns[n] = g;
      rs.guideOpen = {};
      await runForge(s, { op: "pr_fetch", number: n }, t("Fetching the pull request…"), { guide: n, gen });
      const waiting = Object.values(rs.jobs || {}).some((j) => j && j.guide === n && j.gen === gen);
      if (!waiting && g.status === "fetching") endGuide(s, g, "error", (s.note && s.note.text) || "");
    },

    // cancelGuide stops the guide being written of the pull request shown:
    // at once in the panel, whatever of it comes back after dropped.
    async cancelGuide(s: PanelState): Promise<void> {
      const rs = asRuntimeState(s);
      const g = rs.guide;
      if (!g || !rs.guideRuns || rs.guideRuns[g.pr] !== g) return;
      const requestId = g.requestId;
      endGuide(s, g, g.rec ? "done" : "", "");
      if (!requestId) return;
      try {
        await mako.agents.cancelAsk({ requestId });
      } catch {
        // Gone already.
      }
    },

    toggleGuideSection(s: PanelState, i?: number | string, open?: unknown): void {
      const rs = asRuntimeState(s);
      if (!rs.guideOpen || typeof rs.guideOpen !== "object") rs.guideOpen = {};
      rs.guideOpen[String(i)] = Boolean(open);
    },

    async askAboutSection(s: PanelState, i?: number | string): Promise<void> {
      const d = prDetail(s);
      const rs = asRuntimeState(s);
      const g = rs.guide && rs.guide.rec && rs.guide.rec.guide;
      const sec = g && g.sections[Number(i)];
      if (!d || !sec) return;
      await sendStringIntent(getCtx(), mako, "draftMessage", "mako.draftMessage", sectionPrompt(d, sec));
    },

    async startOnIssueRow(s: PanelState, number?: number | string): Promise<void> {
      const it = shownItem(s, "issue", number ?? -1);
      if (!it) return;
      await sendObjectIntent(getCtx(), mako, "newSession", "mako.newSession", { prompt: issuePrompt({ item: it, body: "" }) });
    },

    toggleDesc(s: PanelState, open?: unknown): void {
      asRuntimeState(s).descOpen = Boolean(open);
    },

    setComment(s: PanelState, val?: unknown): void {
      s.comment = String(val ?? "");
    },

    async comment(s: PanelState, submitted?: unknown): Promise<void> {
      const it = s.item;
      if (!it || (it.kind !== "pr" && it.kind !== "issue") || !(it.number > 0)) return;
      const vals = mako.blocks.values("panel") || {};
      const body = String(submitted !== undefined ? submitted : (vals["forge-comment"] !== undefined ? vals["forge-comment"] : s.comment) || "");
      s.comment = body;
      if (!body.trim()) {
        setNote(s, getCtx().t("Write a comment first."), true);
        return;
      }
      await runForge(s, { op: "comment", kind: it.kind, number: it.number, body }, getCtx().t("Commenting…"), { clearComment: true });
    },

    async review(s: PanelState, verdict?: string): Promise<void> {
      const it = s.item;
      if (!it || it.kind !== "pr" || !(it.number > 0)) return;
      const v = String(verdict || "");
      if (!["approve", "request_changes", "comment"].includes(v)) return;
      const vals = mako.blocks.values("panel") || {};
      const body = String((vals["forge-comment"] !== undefined ? vals["forge-comment"] : s.comment) || "");
      s.comment = body;
      if (v !== "approve" && !body.trim()) {
        setNote(s, getCtx().t("Write a comment first."), true);
        return;
      }
      await runForge(s, { op: "review", number: it.number, review: v, body }, getCtx().t("Reviewing…"), { clearComment: true });
    },

    // From a run's context menu, its ID comes last.
    async rerunFromMenu(s: PanelState, failed?: unknown, number?: number | string): Promise<void> {
      await on.rerunRun(s, number, failed);
    },

    async rerunRun(s: PanelState, number?: number | string, failed?: unknown): Promise<void> {
      const n = itemNumber(number);
      if (n <= 0) return;
      await runForge(s, { op: "run_rerun", number: n, failed: Boolean(failed) }, getCtx().t("Starting the run again…"));
    },

    async cancelRun(s: PanelState, number?: number | string): Promise<void> {
      const n = itemNumber(number);
      if (n <= 0) return;
      await runForge(s, { op: "run_cancel", number: n }, getCtx().t("Cancelling…"));
    },

    async sendFailedLogs(s: PanelState, number?: number | string): Promise<void> {
      const n = itemNumber(number);
      if (n <= 0 || s.busy) return;
      const ctx = getCtx();
      const run: ForgeItem = shownItem(s, "run", n) || { number: n };
      setBusy(s, ctx.t("Reading the logs…"));
      clearNote(s);
      let res: ForgeServiceFailedLogsResponse;
      try {
        res = await callForgeFailedLogs(ctx, mako, { runId: n });
      } catch (err) {
        setBusy(s, "");
        setNote(s, errMsg(err), true);
        return;
      }
      setBusy(s, "");
      const logs = String((res && res.logs) || "").trim();
      if (!logs) {
        setNote(s, ctx.t("The run left no logs of failed steps."), true);
        return;
      }
      await sendStringIntent(ctx, mako, "draftMessage", "mako.draftMessage", logsPrompt({
        workflow: (res && res.workflow) || run.workflow,
        head: (res && res.head) || run.head,
        url: (res && res.url) || run.url,
      }, logs));
    },

    askCreatePR(s: PanelState): void {
      openPrDialog(s);
    },

    setPrDialogField(s: PanelState, field?: string, val?: unknown): void {
      const d = asRuntimeState(s).dialog;
      if (!d || d.kind !== "pr") return;
      if (field === "draft") {
        d.draft = val === "on" || val === true || val === "true";
      } else if (field === "title" || field === "body" || field === "base") {
        d[field] = String(val ?? "");
        d.draftGen = (d.draftGen || 0) + 1;
        d.confirmReplace = false;
      }
    },

    cancelPrDraftReplace(s: PanelState): void {
      const d = asRuntimeState(s).dialog;
      if (!d || d.kind !== "pr") return;
      d.confirmReplace = false;
    },

    async generatePrDraft(s: PanelState, mode?: unknown): Promise<void> {
      const d = asRuntimeState(s).dialog;
      if (!d || d.kind !== "pr") return;
      const ctx = getCtx();
      const t = ctx.t;
      if (s.busy || d.drafting) return;

      const vals = mako.blocks.values("panel") || {};
      const pick = (key: string, fallback: string) => String(vals[key] !== undefined ? vals[key] : fallback || "");
      d.title = pick("pr-title", d.title);
      d.body = pick("pr-body", d.body);
      d.base = pick("pr-base", d.base);

      const force = mode === "force" || mode === true;
      if (!force && (d.title.trim() !== "" || d.body.trim() !== "")) {
        d.confirmReplace = true;
        return;
      }

      const gen = (d.draftGen || 0) + 1;
      d.draftGen = gen;
      const reqId = (d.draftReqId || 0) + 1;
      d.draftReqId = reqId;
      d.drafting = true;
      d.confirmReplace = false;
      d.err = "";
      const snapRoot = s.root;
      const snapScope = s.scopeKey;
      const snapTitle = d.title;
      const snapBody = d.body;
      const snapBase = d.base;
      const dialogRef = d;

      let res: GitServiceDraftTextResponse;
      try {
        const draftReq: GitServiceDraftTextRequest = { kind: "pr", base: d.base.trim() };
        if (ctx && ctx.git && typeof ctx.git.draftText === "function") {
          res = await ctx.git.draftText(draftReq);
        } else {
          res = await mako.git.draftText({ target: { scope: ctx ? ctx.scopeKey : "" }, ...draftReq });
        }
      } catch (err) {
        if (asRuntimeState(s).dialog === dialogRef && d.draftGen === gen && s.root === snapRoot && s.scopeKey === snapScope) {
          d.err = errMsg(err);
        }
        return;
      } finally {
        if (asRuntimeState(s).dialog === dialogRef && d.draftReqId === reqId) {
          d.drafting = false;
        }
      }

      // Drop stale response if user edited fields, changed base, closed the dialog, or switched repo.
      if (asRuntimeState(s).dialog !== dialogRef || d.draftGen !== gen || s.root !== snapRoot || s.scopeKey !== snapScope) {
        return;
      }
      const latestVals = mako.blocks.values("panel") || {};
      const latestTitle = latestVals["pr-title"] !== undefined ? String(latestVals["pr-title"]) : d.title;
      const latestBody = latestVals["pr-body"] !== undefined ? String(latestVals["pr-body"]) : d.body;
      const latestBase = latestVals["pr-base"] !== undefined ? String(latestVals["pr-base"]) : d.base;
      if (latestTitle !== snapTitle || latestBody !== snapBody || latestBase !== snapBase) {
        return;
      }
      if (!res || !res.available || res.error) {
        d.err = (res && res.error) || t("Could not generate pull request description.");
        return;
      }
      const nextTitle = String(res.title || "").trim();
      const nextBody = String(res.body || "").trim();
      if (!nextTitle && !nextBody) {
        d.err = t("Model returned an empty pull request draft.");
        return;
      }
      d.title = nextTitle;
      d.body = nextBody;
      const resolvedBase = String(res.resolvedBase || "").trim();
      if (resolvedBase && d.base.trim() === "") {
        d.base = resolvedBase;
      }
      d.err = "";
    },

    async submitPrDialog(s: PanelState): Promise<void> {
      const d = asRuntimeState(s).dialog;
      if (!d || d.kind !== "pr") return;
      const t = getCtx().t;
      if (s.busy) {
        const msg = t("Wait for the current operation to finish.");
        d.err = msg;
        setNote(s, msg, true);
        return;
      }
      const vals = mako.blocks.values("panel") || {};
      const pick = (key: string, fallback: string) => String(vals[key] !== undefined ? vals[key] : fallback || "");
      const req: ForgeServiceRunRequest = {
        op: "pr_create",
        title: pick("pr-title", d.title).trim(),
        body: pick("pr-body", d.body),
        base: pick("pr-base", d.base).trim(),
        draft: vals["pr-draft"] !== undefined ? vals["pr-draft"] === "on" : Boolean(d.draft),
      };
      closeDialog(s);
      await runForge(s, req, t("Opening the pull request…"));
    },
  };

  // handleForgeDone takes up a forge job's outcome, in the panel of its
  // folder.
  async function handleForgeDone(ev: ForgeDoneEvent): Promise<void> {
    const scopeKey = (ev && ev.scopeKey) || "";
    const s = mako.blocks.state<PanelState>("panel", scopeKey);
    if (!s) return;
    if (scopeKey) s.scopeKey = scopeKey;
    const rs = asRuntimeState(s);
    const t = translator(mako, s);
    const job = ev && ev.job ? String(ev.job) : "";
    const meta: CoreJobMeta = (job && rs.jobs && rs.jobs[job]) || {};
    if (job && rs.jobs) delete rs.jobs[job];
    settleBusy(s);
    if (meta.quiet) {
      // A file marked viewed shows so already; only a refusal is told.
      // Once none is on its way, what the forge has is read again.
      const v = isViewedJobPayload(meta.viewed) ? meta.viewed : null;
      if (v) viewedDone(s, v.n, v.seqs, Boolean(ev && ev.ok));
      if (!ev || !ev.ok) setNote(s, (ev && ev.error) || t("The forge refused it."), true, null, scopeKey);
      if (v && !viewedPending(s)) s.itemForce = true;
      mako.blocks.reload("panel", scopeKey);
      return;
    }
    const op = (ev && ev.op) || meta.op || "";
    if (meta.guide) {
      const g = liveGuide(s, meta.guide, meta.gen);
      if (g && ev && ev.ok) {
        clearNote(s, scopeKey);
        await startGuide(s, scopeKey, g, lastLines(ev.output || "", 1).trim());
      } else if (g) {
        endGuide(s, g, "error", (ev && ev.error) || "");
      }
      lightReload(s, mako, scopeKey);
      return;
    }
    if (!ev || !ev.ok) {
      setNote(s, (ev && ev.error) || t("The forge refused it."), true, null, scopeKey);
    } else {
      setNote(s, lastLines(ev.output || "", 2), false, null, scopeKey);
      if (meta.clearComment) s.comment = "";
      if (op === "pr_create") {
        // The forge answers with the new pull request's address,
        // …/pull/n or …/pulls/n, last.
        const addr = lastLines(ev.output || "", 1);
        const n = Number(addr.slice(addr.lastIndexOf("/") + 1));
        if (Number.isFinite(n) && n > 0) openItem(s, "pr", n);
        s.forgeForce = true;
      }
      if (op === "pr_checkout") s.fingerprint = "";
      if (op === "pr_merge" || op === "stack_merge" || op === "pr_base") {
        s.forgeForce = true;
        rs.stackPrs = null;
      }
    }
    s.listForce = true;
    s.itemForce = true;
    mako.blocks.reload("panel", scopeKey);
  }

  // open is the hidden command the window runs to show something of the
  // folder's forge in its panel.
  function openCommand(ctx: ScopeContext, arg: string): void {
    const scopeKey = (ctx && ctx.scopeKey) || "";
    if (!scopeKey.startsWith("folder:")) return;
    // Shown at once by a panel already loaded, and again by the panel's
    // next load, which a panel only now opening may restore its state for.
    const s = mako.blocks.state<PanelState>("panel", scopeKey);
    if (s) {
      rememberLocale(s, ctx);
      applyOpen(s, arg);
    }
    queueOpen(scopeKey, arg);
    lightReload(s, mako, scopeKey);
  }

  // startGuide asks an agent for the guide of pull request g.pr, at commit
  // head, fetched: the pull request read again and its change read whole,
  // each of head, and the agent run in a checkout of head, in the folder
  // the head was fetched in.
  async function startGuide(
    s: PanelState,
    scopeKey: string,
    g: LiveGuideState,
    head: string,
  ): Promise<void> {
    const t = translator(mako, s);
    const live = () => liveGuide(s, g.pr, g.gen) === g;
    const fail = (why: string) => {
      if (!live()) return;
      endGuide(s, g, "error", why);
      mako.blocks.reload("panel", scopeKey);
    };
    if (!/^[0-9a-f]{7,64}$/.test(head)) return fail(t("The forge did not say the pull request's head."));
    const moved = t("The pull request got new commits as its guide was starting: write it again.");
    const at: ForgeCallCtx = { scopeKey };
    g.status = "asking";
    g.head = head;
    let d: ForgeServiceViewResponse;
    let diff = "";
    let truncated = false;
    try {
      // The files, the diff and the checkout all of head.
      d = await callForgeView(at, mako, { kind: "pr", number: g.pr });
      if (!d || !d.item || d.item.headOid !== head) return fail(moved);
      const res = await mako.forge.diff({ target: { scope: scopeKey }, number: g.pr, max: 512 * 1024 });
      diff = String((res && res.diff) || "");
      truncated = Boolean(res && res.truncated);
      const after = await callForgeView(at, mako, { kind: "pr", number: g.pr, noFiles: true });
      if (!after || !after.item || after.item.headOid !== head) return fail(moved);
    } catch (err) {
      return fail(errMsg(err));
    }
    if (!live()) return;
    g.files = (d.files || []).map((f) => String(f.path || ""));
    const agents = (await listAvailableAgents(mako)).filter((a: AgentProfile) => a.askable !== false);
    const chosen = selectFallbackAgent(agents, "");
    if (!chosen) return fail(t("No agent on this node may be asked for a review guide."));
    g.agent = chosen.label || chosen.agent;
    // In the folder itself, whose repository has head: never in another
    // folder of the project, which may be another repository.
    let res;
    try {
      res = await mako.agents.askAgent({
        agent: chosen.agent,
        profile: chosen.profile || "",
        project: g.project,
        root: g.root,
        prompt: guidePrompt(d, diff, truncated),
        format: "json",
        jsonSchema: JSON.stringify(GUIDE_SCHEMA),
        timeoutMs: GUIDE_TIMEOUT_MS,
        title: t("Write a review guide to pull request #{number}", { number: g.pr }),
        tag: JSON.stringify({ guide: g.pr, gen: g.gen, scope: scopeKey, head }),
        checkout: head,
      });
    } catch (err) {
      return fail(t("Review guides are written in this folder, on this computer: {error}", { error: errMsg(err) }));
    }
    const requestId = (res && res.requestId) || "";
    if (!live()) {
      // Cancelled as it was being asked.
      if (requestId) mako.agents.cancelAsk({ requestId }).catch(() => {});
      return;
    }
    g.requestId = requestId;
    g.asked = Boolean(res && res.asked);
    mako.blocks.reload("panel", scopeKey);
  }

  function guideTag(ev: SessionEvent | null | undefined): GuideTag | null {
    try {
      const parsed: unknown = JSON.parse((ev && ev.tag) || "");
      if (parsed && typeof parsed === "object" && Number((parsed as Partial<GuideTag>).guide) > 0) {
        return parsed as GuideTag;
      }
      return null;
    } catch {
      return null;
    }
  }

  // guideOfEvent is the live guide run an agent's event is of, null for one
  // ended or superseded; and the panel's state, null when the folder's
  // panel has none.
  function guideOfEvent(
    ev: SessionEvent | null | undefined,
    tag: GuideTag,
  ): { s: PanelState | null; g: LiveGuideState | null } {
    const s = mako.blocks.state<PanelState>("panel", tag.scope) || null;
    let g = s ? liveGuide(s, tag.guide, tag.gen) : null;
    if (g && g.requestId && ev && ev.requestId && g.requestId !== ev.requestId) g = null;
    return { s, g };
  }

  // handleAgentAnswered takes a guide an agent wrote, kept with the folder
  // whether or not its panel still shows the pull request, unless the run
  // was cancelled or another started since.
  async function handleAgentAnswered(ev: SessionEvent): Promise<boolean> {
    const tag = guideTag(ev);
    if (!tag) return false;
    const { s, g } = guideOfEvent(ev, tag);
    if (s && !g) return true;
    const guide = readGuide(ev.output, g && Array.isArray(g.files) ? g.files : null);
    const t = translator(mako, s);
    if (!guide) {
      if (s && g) {
        endGuide(s, g, "error", t("The agent's answer was not a guide."));
        mako.blocks.reload("panel", tag.scope);
      }
      return true;
    }
    const rec: StoredGuideRecord = { head: tag.head, at: Date.now(), agent: (g && g.agent) || "", guide };
    await saveGuide(null, mako, tag.scope, tag.guide, rec);
    if (s && g) {
      g.rec = rec;
      endGuide(s, g, "done", "");
      mako.blocks.reload("panel", tag.scope);
    }
    return true;
  }

  function handleAgentAskFailed(ev: SessionEvent): boolean {
    const tag = guideTag(ev);
    if (!tag) return false;
    const { s, g } = guideOfEvent(ev, tag);
    if (s && g) {
      const canceled = ev.code === "canceled";
      endGuide(s, g, canceled ? (g.rec ? "done" : "") : "error", canceled ? "" : String(ev.error || ev.code || ""));
      mako.blocks.reload("panel", tag.scope);
    }
    return true;
  }

  function handleAgentAskStarted(ev: SessionEvent): boolean {
    const tag = guideTag(ev);
    if (!tag) return false;
    const { g } = guideOfEvent(ev, tag);
    if (g) {
      g.asked = false;
      mako.blocks.reload("panel", tag.scope);
    }
    return true;
  }

  return { on, handleForgeDone, openCommand, handleAgentAnswered, handleAgentAskFailed, handleAgentAskStarted };
}

// What lists and items show of themselves ------------------------------------

// stateLook is how an item's state is said and toned.
export function stateLook(it: ForgeItem | null | undefined, t: Translator): ItemLook {
  if (!it) return { label: "", tone: "muted", icon: "circle" };
  if (it.kind === "run") {
    if (it.state !== "completed") {
      return it.state === "queued"
        ? { label: t("Queued"), tone: "warning", icon: "clock" }
        : { label: t("Running"), tone: "warning", icon: "loader-circle" };
    }
    switch (it.checks) {
      case "success":
        return { label: t("Succeeded"), tone: "success", icon: "circle-check" };
      case "cancelled":
        return { label: t("Cancelled"), tone: "muted", icon: "circle-slash" };
      case "skipped":
        return { label: t("Skipped"), tone: "muted", icon: "circle-slash" };
      default:
        return { label: t("Failed"), tone: "danger", icon: "circle-x" };
    }
  }
  const state = String(it.state || "").toUpperCase();
  if (it.kind === "issue") {
    return state === "OPEN"
      ? { label: t("Open"), tone: "success", icon: "circle-dot" }
      : { label: t("Closed"), tone: "accent", icon: "circle-check" };
  }
  if (it.draft && state === "OPEN") return { label: t("Draft"), tone: "muted", icon: "git-pull-request" };
  if (state === "OPEN") return { label: t("Open"), tone: "success", icon: "git-pull-request" };
  if (state === "MERGED") return { label: t("Merged"), tone: "accent", icon: "git-merge" };
  return { label: t("Closed"), tone: "danger", icon: "git-pull-request" };
}

// checksLook is how a pull request's rolled up checks are said, or null.
export function checksLook(checks: string | null | undefined, t: Translator): ItemLook | null {
  switch (String(checks || "").toLowerCase()) {
    case "success":
      return { label: t("Passed"), tone: "success", icon: "circle-check" };
    case "failure":
      return { label: t("Failed"), tone: "danger", icon: "circle-x" };
    case "pending":
      return { label: t("Running"), tone: "warning", icon: "clock" };
    default:
      return null;
  }
}

// checkLook is how one check or job is said.
export function checkLook(c: ForgeCheck, t: Translator): ItemLook {
  if (c.status && c.status !== "completed") {
    return { label: t("Running"), tone: "warning", icon: "clock" };
  }
  switch (c.conclusion) {
    case "success":
      return { label: t("Passed"), tone: "success", icon: "circle-check" };
    case "skipped":
    case "neutral":
      return { label: t("Skipped"), tone: "muted", icon: "circle-slash" };
    case "cancelled":
      return { label: t("Cancelled"), tone: "muted", icon: "circle-slash" };
    default:
      return { label: t("Failed"), tone: "danger", icon: "circle-x" };
  }
}

export function isFailedRun(it: ForgeItem | null | undefined): boolean {
  return Boolean(it && it.state === "completed" && !["success", "skipped", "cancelled", "neutral"].includes(it.checks || ""));
}

// commitChecks is how the runs of each commit went, by its hash: what the
// history marks its commits with. A commit with a run still under way is
// pending, one with a failed run failed, and any other passed.
export function commitChecks(s: PanelState, t: Translator): Map<string, CommitCheckLook> {
  const out = new Map<string, CommitCheckLook>();
  const list = s.lists && s.lists.run;
  for (const g of runGroups((list && list.items) || [])) {
    if (!g.headOid) continue;
    let roll = "success";
    if (g.runs.some((r) => r.state !== "completed")) roll = "pending";
    else if (g.runs.some(isFailedRun)) roll = "failure";
    else if (!g.runs.some((r) => r.checks === "success")) continue;
    const look = checksLook(roll, t);
    if (look) out.set(g.headOid, { ...look, number: Number(g.runs[0].number) || 0 });
  }
  return out;
}

// runGroups gathers runs by the commit they ran on, newest first: one row
// a commit, its workflows its chips.
export function runGroups(items: readonly ForgeItem[] | null | undefined): RunGroup[] {
  const groups: RunGroup[] = [];
  const byHead = new Map<string, RunGroup>();
  for (const it of items || []) {
    const key = it.headOid || `run-${it.number}`;
    let g = byHead.get(key);
    if (!g) {
      g = { key, head: it.head || "", headOid: it.headOid || "", title: it.title || "", event: it.event || "", updated: it.updated || "", runs: [] };
      byHead.set(key, g);
      groups.push(g);
    }
    g.runs.push(it);
  }
  return groups;
}

export function clip(text: string | null | undefined, max: number): string {
  return truncateRunes(String(text || ""), max);
}

export function clipBody(text: string | null | undefined): string {
  return clip(text, MAX_BODY_RUNES);
}

export function clipComment(text: string | null | undefined): string {
  return clip(text, MAX_COMMENT_RUNES);
}

export { shortHash };
