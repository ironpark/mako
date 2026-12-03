// Per-folder-instance state and pure helpers for mako-git.

import type { NodeOptions } from "@mako/plugin";
import type {
  AuthDialog,
  AuthRetryInfo,
  AutoFixDialog,
  BranchDialog,
  ConfirmDialog,
  ForgeBranchPullRequest,
  ForgeKind,
  ForgeServiceBranchStatusResponse,
  GitFile,
  GitServiceStatusResponse,
  KeptForgeItem,
  Mako,
  MergeDialog,
  PanelNote,
  PanelState,
  PullRequestDialog,
  ScopeContext,
  StackPrsCache,
  StashDialog,
  TagDialog,
  Translator,
  Ui,
  UiNode,
  ViewedMark,
  ViewedState,
} from "./types.js";

export interface GitAuthRetry {
  op: string;
  rebase: boolean;
  worktree: boolean;
}

export type PanelAuthRetry = AuthRetryInfo | GitAuthRetry;

export interface CorePanelNote extends Omit<PanelNote, "authRetry"> {
  authRetry: PanelAuthRetry | null;
  at?: number;
}

export interface CoreMergeDialog extends Omit<MergeDialog, "stack" | "number"> {
  stack?: boolean;
  number?: number;
  titles: string[];
}

export interface CoreAuthDialog extends Omit<AuthDialog, "retry"> {
  retry?: PanelAuthRetry | null;
}

export type CorePanelDialog =
  | AutoFixDialog
  | PullRequestDialog
  | CoreMergeDialog
  | ConfirmDialog
  | CoreAuthDialog
  | BranchDialog
  | StashDialog
  | TagDialog;

export interface KeptItemsBox {
  list: KeptForgeItem[];
}

export interface StackPrsEntry extends StackPrsCache {
  triedAt?: number;
}

export interface ViewedJobPayload {
  n: number;
  seqs: Record<string, number>;
}

export interface CoreJobMeta {
  op?: string;
  label?: string;
  clearCommit?: boolean;
  rebase?: boolean;
  checkout?: boolean;
  kind?: ForgeKind;
  number?: number;
  path?: string;
  seq?: number;
  forge?: boolean;
  quiet?: boolean;
  worktree?: boolean;
  clearComment?: boolean;
  guide?: number;
  gen?: number;
  viewed?: boolean | ViewedJobPayload;
  [key: string]: unknown;
}

export type GuideKind = "core" | "design" | "mechanical" | "tests" | "docs" | "config";

export interface GuideSection {
  title: string;
  kind: GuideKind;
  explain: string;
  focus: string[];
  files: string[];
  other?: boolean;
}

export interface GuideData {
  summary: string;
  sections: GuideSection[];
}

export interface StoredGuideRecord {
  head: string;
  at: number;
  agent: string;
  guide: GuideData;
}

export interface LiveGuideState {
  pr: number;
  gen?: number;
  status: "" | "fetching" | "asking" | "done" | "error";
  rec: StoredGuideRecord | null;
  err: string;
  requestId?: string;
  asked?: boolean;
  project?: string;
  root?: string;
  scopeKey?: string;
  head?: string;
  files?: string[];
  agent?: string;
}

export interface NormalizedBranchPR extends ForgeBranchPullRequest {
  number: number;
  title: string;
  state: string;
  checks: string;
  draft: boolean;
  base: string;
  head: string;
  author: string;
  fork: boolean;
  headOwner: string;
  url: string;
  review: string;
  association: string;
}

export interface PanelRuntimeState
  extends Omit<PanelState, "note" | "dialog" | "jobs" | "keptItems" | "stackPrs" | "guide"> {
  note: CorePanelNote;
  dialog: CorePanelDialog | null;
  jobs: Record<string, CoreJobMeta>;
  lightLoad?: boolean;
  statusFresh?: boolean;
  commitAllFiles?: boolean;
  descOpen?: boolean | null;
  allPrFiles?: boolean;
  viewedOpen?: boolean;
  keptItems?: KeptItemsBox;
  stackPrs?: StackPrsEntry | null;
  guide?: LiveGuideState | null;
  guideRuns?: Record<number, LiveGuideState>;
  guideGen?: number;
  guideOpen?: Record<string, boolean>;
}

export function asRuntimeState(s: PanelState): PanelRuntimeState {
  return s as unknown as PanelRuntimeState;
}

export function initialState(): PanelState {
  return {
    status: null,
    statusErr: "",
    root: "",
    base: "",
    diffScope: "uncommitted",
    turnSessionId: "",
    scoped: null,
    scopedErr: "",
    branchCommits: null,
    branchCommitsErr: "",
    scopeCommitHash: "",
    scopeCommit: { hash: "", info: null, loading: false, err: "" },
    history: null,
    fingerprint: "",
    historyErr: "",
    forge: null,
    forgeErr: "",
    forgeKey: "",
    forgeBranch: "",
    forgeAt: 0,
    forgeForce: false,
    // prPick is the number of the branch's pull request the user picked
    // to act on, 0 for the one the forge picked for the branch; prsOpen
    // shows the list of the branch's pull requests when it has several.
    prPick: 0,
    prsOpen: true,
    // autofix is the pull request's Auto-fix record, shared with the other
    // panels of the folder (autofix.js).
    autofix: null,
    commit: { hash: "", info: null, loading: false, err: "" },
    skip: {},
    message: "",
    amend: false,
    busy: "",
    note: { text: "", err: false, authRetry: null },
    open: { changes: true, stashes: false, branches: false, history: true },
    allChanges: false,
    changesPage: 0,
    branchPage: { local: 0, remote: 0 },
    dialog: null,
    jobs: {},
    locale: "",
    scopeKey: "",
    // view is the panel's tab: changes, history, prs, issues, or actions.
    view: "changes",
    // forgeName is the forge the branch status found ("" for none) once
    // forgeChecked; lists hold each kind's list (pr, issue, run), filters
    // which of pull requests and issues are listed.
    forgeName: "",
    forgeChecked: false,
    lists: {},
    filters: { pr: "open", issue: "open" },
    listForce: false,
    // item is the pull request, issue, or run shown in full: { kind,
    // number, detail, err, at }, or null.
    item: null,
    itemForce: false,
    comment: "",
  };
}

// unsaved marks an object so JSON.stringify serializes it as saved instead of
// its live in-memory fields.
export function unsaved<T extends object>(obj: T, saved: unknown): T {
  if (obj && typeof obj === "object") {
    Object.defineProperty(obj, "toJSON", { value: () => saved, enumerable: false, configurable: true });
  }
  return obj;
}

function serializeViewed(v: unknown): ViewedState | undefined {
  if (!v || typeof v !== "object") return undefined;
  const viewed = v as Partial<ViewedState>;
  if (!viewed.marks || typeof viewed.marks !== "object") return undefined;
  const marks: Record<string, ViewedMark> = {};
  let count = 0;
  for (const [p, m] of Object.entries(viewed.marks)) {
    if (m && typeof m === "object" && Number(m.doneAt) > 0) {
      marks[p] = m;
      count++;
    }
  }
  if (count === 0) return undefined;
  return { pr: Number(viewed.pr) || 0, marks, seq: Number(viewed.seq) || 0 };
}

// attachStateSerializer ensures save() (JSON.stringify(state)) never persists
// ephemeral in-flight state (busy spinner, active jobs, open dialogs, or
// unacknowledged viewed-file marks) across sleep()/reload().
export function attachStateSerializer<T extends PanelState | null | undefined>(s: T): T {
  if (!s || typeof s !== "object") return s;
  if (typeof s.toJSON === "function") return s;
  Object.defineProperty(s, "toJSON", {
    enumerable: false,
    configurable: true,
    value(this: Record<string, unknown>) {
      const out: Record<string, unknown> = {};
      for (const [k, v] of Object.entries(this)) {
        if (k === "busy") {
          out.busy = "";
        } else if (k === "draftingCommit" || k === "commitMsgGen" || k === "commitDraftReqId") {
          continue;
        } else if (k === "jobs") {
          out.jobs = {};
        } else if (k === "dialog") {
          out.dialog = null;
        } else if (k === "viewed") {
          const sv = serializeViewed(v);
          if (sv !== undefined) out.viewed = sv;
        } else {
          out[k] = v;
        }
      }
      return out;
    },
  });
  return s;
}

export function rememberLocale(
  s: PanelState | null | undefined,
  ctx?: Partial<Pick<ScopeContext, "scopeKey" | "locale">> | null,
): void {
  if (!s || typeof s !== "object") return;
  if (ctx && typeof ctx.scopeKey === "string" && ctx.scopeKey) {
    s.scopeKey = ctx.scopeKey;
  }
  if (ctx && typeof ctx.locale === "string" && ctx.locale.trim()) {
    s.locale = ctx.locale.trim();
  } else if (!s.locale) {
    s.locale = "en";
  }
}

export function translator(
  mako: Pick<Mako, "i18n"> | null | undefined,
  s?: Pick<PanelState, "locale"> | null,
  fallbackCtx?: { locale?: string; t?: Translator } | null,
): Translator {
  const locale = (s && s.locale) || (fallbackCtx && fallbackCtx.locale) || "en";
  if (mako && mako.i18n && typeof mako.i18n.t === "function") {
    return (key, params) => mako.i18n.t(key, params, locale);
  }
  if (fallbackCtx && typeof fallbackCtx.t === "function") {
    return fallbackCtx.t;
  }
  return (key) => String(key ?? "");
}

export function isRepo(s: Pick<PanelState, "status"> | null | undefined): boolean {
  return Boolean(s && s.status && s.status.root && !s.status.notRepo);
}

export function folderName(path: string | null | undefined): string {
  const p = String(path || "").replace(/[/\\]+$/, "");
  if (!p) return "";
  const idx = Math.max(p.lastIndexOf("/"), p.lastIndexOf("\\"));
  return idx >= 0 ? p.slice(idx + 1) : p;
}

export function joinRepoPath(root: string | null | undefined, rel: string | null | undefined): string {
  const base = String(root || "").replace(/[/\\]+$/, "");
  const child = String(rel || "").replace(/^[/\\]+/, "");
  if (!base) return child;
  if (!child) return base;
  return `${base}/${child}`;
}

export function openDialog(s: PanelState, dlg: CorePanelDialog | null): void {
  attachStateSerializer(s);
  asRuntimeState(s).dialog = dlg ? unsaved(dlg, null) : null;
}

export function closeDialog(s: PanelState): void {
  const rs = asRuntimeState(s);
  if (rs.dialog && rs.dialog.kind === "auth") {
    rs.dialog.username = "";
  }
  rs.dialog = null;
}

export function setBusy(s: PanelState, label: string): void {
  attachStateSerializer(s);
  s.busy = String(label || "");
}

export function ensureJobs(s: PanelState): Record<string, CoreJobMeta> {
  attachStateSerializer(s);
  const rs = asRuntimeState(s);
  if (!rs.jobs || typeof rs.jobs !== "object") {
    rs.jobs = unsaved({}, {});
  } else if (typeof (rs.jobs as { toJSON?: unknown }).toJSON !== "function") {
    unsaved(rs.jobs, {});
  }
  return rs.jobs;
}

// settleBusy ends the panel's spinner once no job it waits on is left: the
// quiet ones, as a file marked viewed, it never waited on.
export function settleBusy(s: PanelState): void {
  const rs = asRuntimeState(s);
  const jobs = rs.jobs && typeof rs.jobs === "object" ? Object.values(rs.jobs) : [];
  if (!jobs.some((j) => j && !j.quiet)) setBusy(s, "");
}

export function setNote(
  s: PanelState,
  text: string,
  err = false,
  authRetry: PanelAuthRetry | null = null,
  scopeKey?: string,
): void {
  const at = Date.now();
  const msg = String(text || "");
  asRuntimeState(s).note = { text: msg, err: Boolean(err), authRetry: authRetry || null, at };
  const key = String(scopeKey !== undefined ? scopeKey : (s && s.scopeKey) || "");
  if (!err && !authRetry && msg) {
    lastOkNotes.set(key, at);
  } else {
    lastOkNotes.delete(key);
  }
}

// NOTE_KEEP_SECONDS is how long a note of what went well stays at the
// least: the panel's first load after it clears it, the host loading a
// block again 15 seconds apart at the most often. One of what failed stays
// until dismissed.
export const NOTE_KEEP_SECONDS = 15;
const NOTE_KEEP_MS = NOTE_KEEP_SECONDS * 1000;

const lastOkNotes = new Map<string, number>();

// noteExpiring is that a note of what went well is up, for the panel to
// load again once it is due to go.
export function noteExpiring(now = Date.now(), scopeKey?: string): boolean {
  for (const [key, at] of lastOkNotes) {
    if (now - at >= 2 * NOTE_KEEP_MS) lastOkNotes.delete(key);
  }
  if (scopeKey !== undefined) {
    return lastOkNotes.has(String(scopeKey));
  }
  return lastOkNotes.size > 0;
}

export function expireNote(s: PanelState | null | undefined, now = Date.now()): void {
  const n = s ? asRuntimeState(s).note : null;
  // A second's slack: the host's timed load comes 15 seconds after the
  // load the note was set before, a moment before it is 15 seconds old.
  if (s && n && n.text && !n.err && !n.authRetry && n.at && now - n.at >= NOTE_KEEP_MS - 1000) clearNote(s);
}

// isDefaultBranch is that branch is one pull requests go into: the
// remote's default as the clone knows it, or main or master, a clone's
// idea of the default being as old as its clone or last set-head.
export function isDefaultBranch(
  st: Pick<GitServiceStatusResponse, "branch" | "defaultBranch"> | null | undefined,
): boolean {
  const b = (st && st.branch) || "";
  if (!b) return false;
  return b === (st && st.defaultBranch) || b === "main" || b === "master";
}

export function clearNote(s: PanelState, scopeKey?: string): void {
  asRuntimeState(s).note = { text: "", err: false, authRetry: null };
  const key = String(scopeKey !== undefined ? scopeKey : (s && s.scopeKey) || "");
  lastOkNotes.delete(key);
}

export function resetForNewRepo(s: PanelState, nextRoot: string): void {
  s.root = nextRoot || "";
  s.base = "";
  s.diffScope = "uncommitted";
  s.turnSessionId = "";
  s.scoped = null;
  s.scopedErr = "";
  s.branchCommits = null;
  s.branchCommitsErr = "";
  s.scopeCommitHash = "";
  s.scopeCommit = { hash: "", info: null, loading: false, err: "" };
  s.skip = {};
  s.message = "";
  s.draftingCommit = false;
  s.commitMsgGen = (s.commitMsgGen || 0) + 1;
  s.commitDraftReqId = (s.commitDraftReqId || 0) + 1;
  s.amend = false;
  s.allChanges = false;
  s.changesPage = 0;
  s.branchPage = { local: 0, remote: 0 };
  s.fingerprint = "";
  s.history = null;
  s.historyErr = "";
  s.forge = null;
  s.forgeErr = "";
  s.forgeKey = "";
  s.forgeBranch = "";
  s.forgeAt = 0;
  s.forgeForce = false;
  s.prPick = 0;
  s.autofix = null;
  s.commit = { hash: "", info: null, loading: false, err: "" };
  s.dialog = null;
  s.forgeName = "";
  s.forgeChecked = false;
  s.lists = {};
  s.item = null;
  s.comment = "";
}

// normalizePRs is the pull requests of a branch status, the one picked for
// the branch first: its prs, or, from a host that lists none, the one its
// pr fields describe.
export function normalizePRs(res: ForgeServiceBranchStatusResponse | null | undefined): NormalizedBranchPR[] {
  const out: NormalizedBranchPR[] = [];
  const list = res && Array.isArray(res.prs) ? res.prs : [];
  for (const p of list) {
    const number = Number(p && p.number) || 0;
    if (!number || out.some((x) => x.number === number)) continue;
    out.push({
      number,
      title: String(p.title || ""),
      state: String(p.state || "").toUpperCase(),
      checks: String(p.checks || ""),
      draft: Boolean(p.draft),
      base: String(p.base || ""),
      head: String(p.head || ""),
      author: String(p.author || ""),
      fork: Boolean(p.fork),
      headOwner: String(p.headOwner || ""),
      url: String(p.url || ""),
      review: String(p.review || "").toUpperCase(),
      association: String(p.association || ""),
    });
  }
  const primary = Number(res && res.prNumber) || 0;
  if (res && res.hasPr && primary > 0 && !out.some((x) => x.number === primary)) {
    out.unshift({
      number: primary,
      title: String(res.prTitle || ""),
      state: String(res.prState || "").toUpperCase(),
      checks: String(res.prChecks || ""),
      draft: false,
      base: "",
      head: "",
      author: String(res.prAuthor || ""),
      fork: Boolean(res.prFork),
      headOwner: "",
      url: "",
      review: "",
      association: String(res.prAssociation || ""),
    });
  }
  return out;
}

// applyPRPick points the forge status's pr fields at the pull request the
// user picked, while the branch still has it; else at the one picked for
// the branch, and forgets the pick.
export function applyPRPick(s: PanelState | null | undefined): void {
  const f = s && s.forge;
  if (!f) return;
  const prs = Array.isArray(f.prs) ? f.prs : [];
  let pr = prs.find((p) => p.number === s.prPick);
  if (!pr) {
    s.prPick = 0;
    pr = prs[0];
  }
  if (!pr) return;
  f.hasPr = true;
  f.prNumber = pr.number;
  f.prTitle = pr.title;
  f.prState = pr.state;
  f.prChecks = pr.checks;
  f.prAuthor = pr.author || "";
  f.prFork = Boolean(pr.fork);
  f.prAssociation = pr.association || "";
}

// pickedCount returns how many changed files are included in the next commit.
// stack sets children one under another with nothing between them: a
// column's gap of none is its default, a list's is none.
export function stack(ui: Ui, children: readonly UiNode[], opts?: NodeOptions): UiNode {
  return ui.list(children, (c) => c, opts);
}

export function pickedCount(
  files: readonly GitFile[] | null | undefined,
  skip: Record<string, boolean> | null | undefined,
): number {
  const list = files || [];
  const sk = skip || {};
  let n = 0;
  for (const f of list) {
    if (!sk[f.path || ""]) n++;
  }
  return n;
}

// canCommit requires at least one file and a message for normal commits,
// or at least one file or a message for an amend commit (0-file amend with
// a message amends only the commit message).
export function canCommit(count: number, msg: string | null | undefined, amend: boolean): boolean {
  const hasMsg = String(msg || "").trim() !== "";
  if (amend) return count > 0 || hasMsg;
  return hasMsg && count > 0;
}

// changedPaths collects each file's path plus its rename origin ("from").
export function changedPaths(files: readonly GitFile[] | null | undefined): string[] {
  const out: string[] = [];
  for (const f of files || []) {
    if (f.path) out.push(f.path);
    if (f.from) out.push(f.from);
  }
  return out;
}

// commitPaths returns an explicit snapshot of picked file paths whenever at
// least one file is selected (preventing races with newly created files), or
// undefined when 0 files are selected (for message-only amend).
export function commitPaths(
  files: readonly GitFile[] | null | undefined,
  skip: Record<string, boolean> | null | undefined,
): string[] | undefined {
  const list = files || [];
  const sk = skip || {};
  const paths: string[] = [];
  for (const f of list) {
    if (sk[f.path || ""]) continue;
    if (f.path) paths.push(f.path);
    if (f.from) paths.push(f.from);
  }
  return paths.length > 0 ? paths : undefined;
}

// safeKey builds a deterministic, collision-free UI node key containing no
// "/" or "#" and bounded well below the 128-byte uiblock limit.
export function safeKey(prefix: string, raw: string | number | null | undefined): string {
  const str = String(raw || "");
  let h = 0x811c9dc5;
  for (let i = 0; i < str.length; i++) {
    h ^= str.charCodeAt(i);
    h = Math.imul(h, 0x01000193) >>> 0;
  }
  const slug = str.replace(/[^A-Za-z0-9._-]/g, "_").slice(0, 64);
  return `${prefix}-${slug}-${h.toString(16)}`;
}

// truncateRunes bounds s to at most max Unicode code points.
export function truncateRunes(str: string | null | undefined, max: number): string {
  const s = String(str || "");
  if (s.length <= max) return s;
  const chars = [...s];
  if (chars.length <= max) return s;
  return max > 1 ? chars.slice(0, max - 1).join("") + "…" : chars.slice(0, max).join("");
}

// sanitizeText removes C0 control characters (except \n and \t) and BiDi
// reordering marks so untrusted git subjects/paths never fail uiblock checks.
export function sanitizeText(str: string | null | undefined, allowNewline = false): string {
  const s = String(str || "");
  let out = "";
  for (let i = 0; i < s.length; i++) {
    const c = s.charCodeAt(i);
    if (c < 0x20) {
      if (allowNewline && (c === 0x0a || c === 0x09)) out += s[i];
      continue;
    }
    if (c === 0x7f || (c >= 0x80 && c <= 0x9f)) continue;
    if ((c >= 0x202a && c <= 0x202e) || (c >= 0x2066 && c <= 0x2069) || c === 0x200e || c === 0x200f || c === 0x061c) {
      continue;
    }
    out += s[i];
  }
  return out;
}

// lightReload loads the panel again for what only the panel's own view
// asks, its forge's list or item or a commit's detail: the work tree and
// the history are left as they were read, the watch reloading them when
// they change. A full load still comes first for a panel not yet read.
export function lightReload(
  s: PanelState | null | undefined,
  mako: Pick<Mako, "blocks">,
  scopeKey?: string,
): void {
  if (s) asRuntimeState(s).lightLoad = true;
  const key = String(scopeKey !== undefined ? scopeKey : (s && s.scopeKey) || "");
  forgeRevalidates.set(key, Date.now());
  if (scopeKey) mako.blocks.reload("panel", scopeKey);
  else mako.blocks.reload("panel");
}

// forgeRevalidates tracks per-scope clicks that showed cached forge data:
// the panel's next timed load comes soon, and reads what went stale.
const FORGE_REVALIDATE_TTL_MS = 2 * 60_000;
const forgeRevalidates = new Map<string, number>();

export function forgeRevalidating(scopeKey?: string, now = Date.now()): boolean {
  for (const [key, at] of forgeRevalidates) {
    if (now - at >= FORGE_REVALIDATE_TTL_MS) forgeRevalidates.delete(key);
  }
  if (scopeKey !== undefined) {
    return forgeRevalidates.has(String(scopeKey));
  }
  return forgeRevalidates.size > 0;
}

export function forgeRevalidated(scopeKey?: string): void {
  if (scopeKey !== undefined) {
    forgeRevalidates.delete(String(scopeKey));
  } else {
    forgeRevalidates.clear();
  }
}
