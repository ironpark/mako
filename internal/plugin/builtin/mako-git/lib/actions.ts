// Event handlers (block `on`) and async `gitDone` handler for mako-git.

import type { RunCommandResponse } from "@mako/plugin";
import type {
  AgentOption,
  DiffScope,
  ForgeBranchState,
  GitDoneEvent,
  GitFile,
  GitServiceDraftTextRequest,
  GitServiceDraftTextResponse,
  GitServiceRunRequest,
  GitServiceRunResponse,
  Mako,
  PanelState,
  ScopeContext,
  SectionOpenState,
  Translator,
} from "./types.js";
import type { CoreJobMeta, GitAuthRetry, PanelAuthRetry } from "./state.js";
import {
  MAX_ATTEMPT_CHOICES,
  MAX_BACKGROUND_PRS,
  autoFixAvailable,
  canEnableAnotherPr,
  disableAutoFix as turnOffAutoFix,
  enableAutoFix as turnOnAutoFix,
  evaluateAutoFix,
  formatAgentChoice,
  hydrateBackgroundRecords,
  isPrOpen,
  listAvailableAgents,
  loadAutoFixState,
  readAutoFixDefault,
  resetAutoFix as startAttemptsAgain,
  saveAutoFixState,
  wakeViews,
} from "./autofix.js";
import { effectiveTurnSession, setFolderCommitDraft } from "./data.js";
import { lastLines, shortHash } from "./i18n.js";
import { createForgeActions, openItem, openPrDialog } from "./forge.js";
import {
  applyPRPick,
  asRuntimeState,
  canCommit,
  changedPaths,
  clearNote,
  closeDialog,
  commitPaths,
  ensureJobs,
  isRepo,
  joinRepoPath,
  lightReload,
  openDialog,
  pickedCount,
  rememberLocale,
  setBusy,
  setNote,
  settleBusy,
  translator,
} from "./state.js";
import { buildGitTree, dirGroups, findTreeItem, itemPaths } from "./tree.js";

function callGitRun(
  ctx: ScopeContext | null | undefined,
  mako: Mako,
  req: GitServiceRunRequest = {},
): Promise<GitServiceRunResponse> {
  if (ctx && ctx.git && typeof ctx.git.run === "function") {
    return ctx.git.run(req);
  }
  return mako.git.run({ target: { scope: ctx ? ctx.scopeKey : "" }, ...req });
}

function callGitDraftText(
  ctx: ScopeContext | null | undefined,
  mako: Mako,
  req: GitServiceDraftTextRequest = {},
): Promise<GitServiceDraftTextResponse> {
  if (ctx && ctx.git && typeof ctx.git.draftText === "function") {
    return ctx.git.draftText(req);
  }
  return mako.git.draftText({ target: { scope: ctx ? ctx.scopeKey : "" }, ...req });
}

function sendStringIntent(
  ctx: ScopeContext | null | undefined,
  mako: Mako,
  uiMethod: "copy" | "toast",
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
  uiMethod: "openDiff" | "searchDiff" | "openFile" | "showRepository" | "openSession",
  cmdId: string,
  arg: Record<string, unknown>,
): Promise<RunCommandResponse> {
  if (ctx && ctx.ui && typeof ctx.ui[uiMethod] === "function") {
    return ctx.ui[uiMethod](arg);
  }
  return mako.commands.runCommand({ id: cmdId, arg: JSON.stringify(arg || {}) });
}

function errMsg(err: unknown): string {
  if (err && typeof err === "object" && "message" in err && (err as { message?: unknown }).message) {
    return String((err as { message?: unknown }).message);
  }
  return String(err || "");
}

function repoLocation(s: PanelState, ctx: ScopeContext | null | undefined): { node: string; folder: string; repo: string } {
  const node = (s.status && s.status.node) || (ctx && ctx.node) || "";
  const folder = (ctx && ctx.folder) || (s.status && s.status.root) || "";
  const repo = (s.status && s.status.root) || folder;
  return { node, folder, repo };
}

function isTruthyCheck(val: unknown): boolean {
  return val === "on" || val === true || val === "true";
}

type AutoFixSwitchKey =
  | "enabled"
  | "fixCi"
  | "fixReviews"
  | "replyOnGitHub"
  | "anyAuthor"
  | "ownComments"
  | "allowYolo";

// The Auto-fix dialog's switches, each a field of the record.
const AUTOFIX_SWITCHES: readonly AutoFixSwitchKey[] = [
  "enabled",
  "fixCi",
  "fixReviews",
  "replyOnGitHub",
  "anyAuthor",
  "ownComments",
  "allowYolo",
];

function isAutoFixSwitch(field: string): field is AutoFixSwitchKey {
  return (AUTOFIX_SWITCHES as readonly string[]).includes(field);
}

function isGitAuthRetry(r: PanelAuthRetry | null | undefined): r is GitAuthRetry {
  return Boolean(r && typeof r === "object" && "op" in r && typeof r.op === "string");
}

// hasAutoFixPr says the panel shows a pull request Auto-fix can work on: of
// a folder of this node's.
function hasAutoFixPr(
  s: PanelState,
  ctx: ScopeContext,
): s is PanelState & { forge: ForgeBranchState & { hasPr: true; prNumber: number } } {
  return Boolean(s.forge && s.forge.hasPr && s.forge.prNumber && autoFixAvailable(ctx));
}

function isHTTPSAuthError(msg: string | null | undefined): boolean {
  const s = String(msg || "").toLowerCase();
  if (!s) return false;
  return [
    "could not read username",
    "could not read password",
    "terminal prompts disabled",
    "authentication failed",
    "invalid username or password",
    "invalid username or token",
    "credentials rejected",
    "logon failed",
    "returned error: 401",
    "returned error: 403",
    "http 401",
    "http 403",
    "http basic: access denied",
  ].some((needle) => s.includes(needle));
}

interface RefUpdate {
  range: string;
  from: string;
  to: string;
}

// refUpdates are the refs git says a push or fetch moved, as
// "   f3164b37..94c34e3d  main -> main".
function refUpdates(output: string | null | undefined): RefUpdate[] {
  const out: RefUpdate[] = [];
  for (const line of String(output || "").split(/\r?\n/)) {
    const m = /^\s*[+*=!-]?\s*(\S+\.\.\.?\S+|\[[a-z ]+\])\s+(\S+)\s+->\s+(\S+)/.exec(line);
    if (m) out.push({ range: m[1], from: m[2], to: m[3] });
  }
  return out;
}

// shortRange is a "a..b" range with its hashes cut to seven.
function shortRange(range: string): string {
  return String(range).replace(/\b[0-9a-f]{8,40}\b/g, (h) => h.slice(0, 7));
}

// syncSummary is a push's or pull's output said in a line, or "" for
// what is said as git said it.
export function syncSummary(
  op: string,
  output: string | null | undefined,
  upstream: string | null | undefined,
  t: Translator,
): string {
  const text = String(output || "");
  if (op === "push") {
    if (/Everything up-to-date/i.test(text)) return t("Nothing to push.");
    const ups = refUpdates(text);
    if (ups.length === 0) return "";
    const u = ups[0];
    const [remote, ...rest] = String(upstream || "").split("/");
    const to = remote && rest.join("/") === u.to ? `${remote}/${u.to}` : u.to;
    const what = u.range.startsWith("[") ? t("new branch") : shortRange(u.range);
    return `${t("Pushed {from} → {to}", { from: u.from, to })} · ${what}`;
  }
  if (op === "pull") {
    if (/Already up.to.date/i.test(text)) return t("Already up to date.");
    const updating = /Updating\s+(\S+)/.exec(text);
    if (!updating) return "";
    const changed = /\d+ files? changed[^\n]*/.exec(text);
    return [t("Pulled {range}", { range: shortRange(updating[1]) }), changed ? changed[0].trim() : ""].filter(Boolean).join(" · ");
  }
  return "";
}

function isRemoteSyncOp(op: string): boolean {
  return op === "fetch" || op === "pull" || op === "push" || op === "pull_request";
}

function busyLabelForOp(t: Translator, op: string): string {
  switch (op) {
    case "fetch":
      return t("Fetching…");
    case "pull":
      return t("Pulling…");
    case "push":
      return t("Pushing…");
    case "pull_request":
      return t("Opening a pull request…");
    default:
      return t("Loading…");
  }
}

export function createActions(mako: Mako) {
  function getCtx(s?: PanelState): ScopeContext {
    const ctx = mako.blocks.context("panel");
    if (s) rememberLocale(s, ctx);
    return ctx;
  }
  const forge = createForgeActions(mako, getCtx);

  async function runGit(
    s: PanelState,
    req: GitServiceRunRequest,
    label: string,
    meta: CoreJobMeta = {},
  ): Promise<void> {
    if (!isRepo(s) || s.busy) return;
    const ctx = getCtx(s);
    setBusy(s, label);
    clearNote(s);
    try {
      const res = await callGitRun(ctx, mako, req);
      const job = res && res.job ? String(res.job) : "";
      const jobs = ensureJobs(s);
      if (job) {
        jobs[job] = { op: req.op, ...meta };
      }
    } catch (err) {
      setBusy(s, "");
      setNote(s, errMsg(err), true);
    }
  }

  function activeScopeFiles(s: PanelState): GitFile[] {
    const scope = s.diffScope || "uncommitted";
    if (scope === "latest_turn" || scope === "branch") {
      return (s.scoped && Array.isArray(s.scoped.files)) ? s.scoped.files : [];
    }
    if (scope === "commits") {
      return (s.scopeCommit && s.scopeCommit.info && Array.isArray(s.scopeCommit.info.files))
        ? s.scopeCommit.info.files
        : [];
    }
    return (s.status && s.status.files) || [];
  }

  function findChangedFile(s: PanelState, path: string | null | undefined): GitFile | null {
    const files = activeScopeFiles(s);
    return files.find((f) => f.path === path) || null;
  }

  function findCommitFile(s: PanelState, path: string | null | undefined): GitFile | null {
    const files = (s.commit && s.commit.info && s.commit.info.files) || [];
    return files.find((f) => f.path === path) || null;
  }

  function diffScopePayload(s: PanelState, ctx: ScopeContext): {
    diffScope: string;
    commit: string;
    base: string;
    checkpoint: string;
    sessionId: string;
  } {
    const scope = s.diffScope || "uncommitted";
    if (scope === "latest_turn") {
      const sid = effectiveTurnSession(s, ctx);
      return {
        diffScope: "latest_turn",
        commit: "",
        base: "",
        // Keep symbolic session requests symbolic so a failed capture on the
        // current turn never falls back to a cached SHA from a prior turn.
        checkpoint: sid ? "" : ((s.scoped && s.scoped.checkpoint) || ""),
        sessionId: sid,
      };
    }
    if (scope === "commits") {
      return {
        diffScope: "commit",
        commit: s.scopeCommitHash || "",
        base: "",
        checkpoint: "",
        sessionId: "",
      };
    }
    if (scope === "branch") {
      return {
        diffScope: "branch",
        commit: "",
        base: (s.scoped && s.scoped.resolvedBase) || s.base || "auto",
        checkpoint: "",
        sessionId: "",
      };
    }
    return {
      diffScope: "uncommitted",
      commit: "",
      base: "",
      checkpoint: "",
      sessionId: "",
    };
  }

  async function openWorkingDiff(s: PanelState, file: GitFile | null, preview: boolean): Promise<void> {
    if (!file) return;
    const ctx = getCtx();
    const loc = repoLocation(s, ctx);
    const sp = diffScopePayload(s, ctx);
    await sendObjectIntent(ctx, mako, "openDiff", "mako.openDiff", {
      node: loc.node,
      folder: loc.folder,
      repo: loc.repo,
      path: file.path || "",
      from: file.from || "",
      status: file.status || "",
      added: Number(file.added) || 0,
      removed: Number(file.removed) || 0,
      binary: Boolean(file.binary),
      commit: sp.commit,
      base: sp.base,
      diffScope: sp.diffScope,
      checkpoint: sp.checkpoint,
      sessionId: sp.sessionId,
      preview: Boolean(preview),
    });
  }

  const on = {
    // Sections & tree disclosure ---------------------------------------------
    toggleSection(s: PanelState, section: keyof SectionOpenState, nextOpen?: unknown): void {
      if (!s.open || typeof s.open !== "object") {
        s.open = { changes: true, stashes: false, branches: false, history: true };
      }
      if (typeof nextOpen === "boolean") {
        s.open[section] = nextOpen;
      } else {
        s.open[section] = !s.open[section];
      }
    },

    showAllChanges(s: PanelState): void {
      s.allChanges = true;
      s.changesPage = 0;
    },

    setChangesPage(s: PanelState, page?: number | string): void {
      s.changesPage = Math.max(0, Math.floor(Number(page) || 0));
    },

    setBranchPage(s: PanelState, kind?: string, page?: number | string): void {
      if (kind !== "local" && kind !== "remote") return;
      if (!s.branchPage || typeof s.branchPage !== "object") s.branchPage = { local: 0, remote: 0 };
      s.branchPage[kind] = Math.max(0, Math.floor(Number(page) || 0));
    },

    // Refresh & base toggle --------------------------------------------------
    refresh(s: PanelState): void {
      s.fingerprint = "";
      asRuntimeState(s).statusFresh = true;
      s.forgeForce = true;
      s.listForce = true;
      s.itemForce = true;
      mako.blocks.reload("panel");
    },

    refreshHistory(s: PanelState): void {
      s.fingerprint = "";
      mako.blocks.reload("panel");
    },

    toggleBase(s: PanelState): void {
      const base = (s.status && s.status.worktree && s.status.worktree.base) || "";
      if (!base) return;
      if (s.diffScope === "branch") {
        s.diffScope = "uncommitted";
        s.base = "";
      } else {
        s.diffScope = "branch";
        s.base = base;
      }
      s.scoped = null;
      s.scopedErr = "";
      s.allChanges = false;
      s.changesPage = 0;
      mako.blocks.reload("panel");
    },

    setDiffScope(s: PanelState, next?: string): void {
      const scope = String(next || "") as DiffScope;
      if (scope !== "uncommitted" && scope !== "latest_turn" && scope !== "commits" && scope !== "branch") {
        return;
      }
      if (s.diffScope === scope && (scope === "branch" || !s.base)) return;
      s.diffScope = scope;
      if (scope !== "branch") {
        s.base = "";
      }
      s.allChanges = false;
      s.changesPage = 0;
      if (scope === "latest_turn" || scope === "branch") {
        s.scoped = null;
        s.scopedErr = "";
      }
      mako.blocks.reload("panel");
    },

    selectTurnSession(s: PanelState, sessionId?: string): void {
      const sid = String(sessionId || "");
      if (!sid || s.turnSessionId === sid) return;
      s.turnSessionId = sid;
      s.scoped = null;
      s.scopedErr = "";
      s.allChanges = false;
      s.changesPage = 0;
      mako.blocks.reload("panel");
    },

    selectScopeCommit(s: PanelState, hash?: string): void {
      const h = String(hash || "");
      if (!h || s.scopeCommitHash === h) return;
      s.scopeCommitHash = h;
      s.scopeCommit = { hash: h, info: null, loading: true, err: "" };
      s.allChanges = false;
      s.changesPage = 0;
      mako.blocks.reload("panel");
    },

    async searchDiff(s: PanelState): Promise<void> {
      if (!isRepo(s)) return;
      const ctx = getCtx(s);
      const loc = repoLocation(s, ctx);
      const sp = diffScopePayload(s, ctx);
      if (sp.diffScope === "commit" && !sp.commit) return;
      if (sp.diffScope === "branch" && (s.scopedErr || (s.scoped && s.scoped.diffScope === "branch" && s.scoped.disabledReason))) return;
      if (sp.diffScope === "latest_turn" && (s.scopedErr || (s.scoped && s.scoped.diffScope === "latest_turn" && (!s.scoped.hasTurnCheckpoint || s.scoped.disabledReason)))) return;
      await sendObjectIntent(ctx, mako, "searchDiff", "mako.searchDiff", {
        node: loc.node,
        folder: loc.folder,
        repo: loc.repo,
        diffScope: sp.diffScope,
        base: sp.base,
        commit: sp.commit,
        checkpoint: sp.checkpoint,
        sessionId: sp.sessionId,
      });
    },

    dismissNote(s: PanelState): void {
      clearNote(s);
    },

    // Changes tree: pick, diff, open file, ignore, copy ----------------------
    pick(s: PanelState, key?: string, nextVal?: unknown): void {
      const files = (s.status && s.status.files) || [];
      const tree = buildGitTree(files);
      const item = findTreeItem(tree, String(key || ""));
      if (!item) return;
      const paths = itemPaths(item, []);
      if (!s.skip || typeof s.skip !== "object") s.skip = {};
      const take = isTruthyCheck(nextVal);
      for (const p of paths) {
        if (take) {
          delete s.skip[p];
        } else {
          s.skip[p] = true;
        }
      }
      s.commitMsgGen = (s.commitMsgGen || 0) + 1;
    },

    async openFile(s: PanelState, key?: string): Promise<void> {
      const file = findChangedFile(s, key);
      if (!file) return;
      await openWorkingDiff(s, file, true);
    },

    async openFileDiff(s: PanelState, key?: string): Promise<void> {
      const file = findChangedFile(s, key);
      if (!file) return;
      await openWorkingDiff(s, file, false);
    },

    async openInEditor(s: PanelState, key?: string): Promise<void> {
      if (!key) return;
      const ctx = getCtx();
      const loc = repoLocation(s, ctx);
      await sendObjectIntent(ctx, mako, "openFile", "mako.openFile", {
        node: loc.node,
        path: joinRepoPath(loc.repo, key),
      });
    },

    async ignorePath(s: PanelState, key?: string): Promise<void> {
      if (!key) return;
      const t = getCtx().t;
      await runGit(s, { op: "ignore", paths: [String(key)] }, t("Ignoring…"));
    },

    // showRepository has the window show another of the project's folders
    // in this panel.
    async showRepository(_s: PanelState, folder?: string): Promise<void> {
      const ctx = getCtx();
      if (!folder || folder === ctx.folder) return;
      await sendObjectIntent(ctx, mako, "showRepository", "mako.showRepository", { node: ctx.node || "", folder: String(folder) });
    },

    async copyPath(_s: PanelState, key?: string): Promise<void> {
      if (!key) return;
      await sendStringIntent(getCtx(), mako, "copy", "mako.copyText", String(key));
    },

    // Commit box -------------------------------------------------------------
    setMessage(s: PanelState, val?: unknown): void {
      s.message = String(val ?? "");
      s.commitMsgGen = (s.commitMsgGen || 0) + 1;
      setFolderCommitDraft(getCtx(s).scopeKey, s.message);
    },

    toggleAmend(s: PanelState, val?: unknown): void {
      s.amend = isTruthyCheck(val);
      s.commitMsgGen = (s.commitMsgGen || 0) + 1;
    },

    async generateCommitMessage(s: PanelState, mode?: unknown): Promise<void> {
      const ctx = getCtx(s);
      const t = ctx.t;
      if (s.busy || s.draftingCommit) return;
      const files = (s.status && s.status.files) || [];
      if (files.some((f) => f.status === "conflicted")) {
        setNote(s, t("Resolve conflicts before committing."), true);
        return;
      }
      const amend = Boolean(s.amend);
      const count = pickedCount(files, s.skip);
      if (!amend && count === 0) {
        setNote(s, t("No changes to describe."), true);
        return;
      }
      const force = mode === "force" || mode === true;
      const vals = mako.blocks.values("panel") || {};
      const liveMsg = String(vals["commit-msg"] !== undefined ? vals["commit-msg"] : (s.message || ""));
      s.message = liveMsg;
      if (!force && liveMsg.trim() !== "") {
        openDialog(s, {
          kind: "confirm",
          op: "generate_commit_message",
          titleKey: "Replace commit message?",
          bodyKey: "Generating a new commit message will replace your current draft.",
          actionKey: "Replace",
          busyKey: "",
        });
        return;
      }

      const gen = (s.commitMsgGen || 0) + 1;
      s.commitMsgGen = gen;
      const reqId = (s.commitDraftReqId || 0) + 1;
      s.commitDraftReqId = reqId;
      const snapRoot = s.root;
      const snapScope = s.scopeKey;
      const snapMsg = liveMsg;
      const paths = commitPaths(files, s.skip);
      const draftReq: GitServiceDraftTextRequest = { kind: "commit", amend };
      if (paths !== undefined) {
        draftReq.paths = paths;
      }
      s.draftingCommit = true;
      clearNote(s);

      let res: GitServiceDraftTextResponse;
      try {
        res = await callGitDraftText(ctx, mako, draftReq);
      } catch (err) {
        if (s.commitMsgGen === gen && s.root === snapRoot && s.scopeKey === snapScope) {
          setNote(s, err && typeof err === "object" && "message" in err ? String((err as { message?: unknown }).message) : String(err), true);
        }
        return;
      } finally {
        if (s.commitDraftReqId === reqId) {
          s.draftingCommit = false;
        }
      }

      // Drop stale response if user edited the box, changed selection/amend, or switched repo while generating.
      if (s.commitMsgGen !== gen || s.root !== snapRoot || s.scopeKey !== snapScope) {
        return;
      }
      const latestVals = mako.blocks.values("panel") || {};
      const latestLive = latestVals["commit-msg"] !== undefined ? String(latestVals["commit-msg"]) : s.message;
      if (latestLive !== snapMsg) {
        return;
      }
      if (!res || !res.available || res.error) {
        setNote(s, (res && res.error) || t("Could not generate commit message."), true);
        return;
      }
      const title = String(res.title || "").trim();
      const body = String(res.body || "").trim();
      const drafted = body ? `${title}\n\n${body}` : title;
      if (!drafted) {
        setNote(s, t("Model returned an empty commit message."), true);
        return;
      }
      s.message = drafted;
      setFolderCommitDraft(ctx.scopeKey, drafted);
    },

    async commit(s: PanelState, submittedText?: unknown): Promise<void> {
      const ctx = getCtx(s);
      const t = ctx.t;
      const files = (s.status && s.status.files) || [];
      if (files.some((f) => f.status === "conflicted")) {
        setNote(s, t("Resolve conflicts before committing."), true);
        return;
      }
      const vals = mako.blocks.values("panel") || {};
      const raw = submittedText !== undefined
        ? submittedText
        : (vals["commit-msg"] !== undefined ? vals["commit-msg"] : s.message);
      s.message = String(raw ?? "");
      s.commitMsgGen = (s.commitMsgGen || 0) + 1;
      const count = pickedCount(files, s.skip);
      const trimmed = s.message.trim();
      if (!canCommit(count, trimmed, s.amend)) {
        if (trimmed === "" && ((!s.amend && count > 0) || (s.amend && count === 0))) {
          setNote(s, t("Enter a commit message."), true);
        }
        return;
      }
      const paths = commitPaths(files, s.skip);
      const req: GitServiceRunRequest = { op: "commit", message: trimmed, amend: Boolean(s.amend) };
      if (paths !== undefined) req.paths = paths;
      await runGit(s, req, t("Committing…"), { clearCommit: true });
    },

    // Sync & worktree ops ----------------------------------------------------
    async fetch(s: PanelState): Promise<void> {
      await runGit(s, { op: "fetch" }, getCtx().t("Fetching…"));
    },

    async pull(s: PanelState): Promise<void> {
      await runGit(s, { op: "pull" }, getCtx().t("Pulling…"));
    },

    async pullRebase(s: PanelState): Promise<void> {
      await runGit(s, { op: "pull", rebase: true }, getCtx().t("Pulling…"), { rebase: true });
    },

    async push(s: PanelState): Promise<void> {
      await runGit(s, { op: "push" }, getCtx().t("Pushing…"));
    },

    async worktreeOp(s: PanelState, op?: string): Promise<void> {
      const t = getCtx().t;
      const opName = String(op || "");
      const labels: Record<string, string> = {
        merge: t("Merging…"),
        pull_request: t("Opening a pull request…"),
        remove_worktree: t("Removing the worktree…"),
      };
      await runGit(s, { op: opName, worktree: true }, labels[opName] || t("Loading…"), { worktree: true });
    },

    // The forge, in the panel's own tabs ------------------------------------
    createPR(s: PanelState): void {
      s.view = "prs";
      s.item = null;
      openPrDialog(s);
      lightReload(s, mako);
    },

    openForgePR(s: PanelState, number?: number | string): void {
      openItem(s, "pr", Number(number) || 0);
      lightReload(s, mako);
    },

    // pickPR has the panel act on the branch's pull request number: its
    // checks, Auto-fix and settings. Each keeps its own Auto-fix record.
    async pickPR(s: PanelState, number?: number | string): Promise<void> {
      const n = Number(number) || 0;
      const prs = s.forge && Array.isArray(s.forge.prs) ? s.forge.prs : [];
      if (!n || !s.forge || !prs.some((p) => p.number === n)) return;
      s.prPick = n === s.forge.primaryNumber ? 0 : n;
      applyPRPick(s);
      const ctx = getCtx();
      if (hasAutoFixPr(s, ctx)) {
        await loadAutoFixState(s, ctx, mako, s.forge.prNumber);
      } else {
        s.autofix = null;
      }
    },

    togglePRList(s: PanelState): void {
      s.prsOpen = !s.prsOpen;
    },

    openForgeRuns(s: PanelState, number?: number | string): void {
      const n = Number(number) || 0;
      if (n > 0) {
        openItem(s, "run", n);
      } else {
        s.view = "actions";
        s.item = null;
      }
      lightReload(s, mako);
    },

    // Pull request Auto-fix ---------------------------------------------------
    async toggleAutoFix(s: PanelState): Promise<void> {
      const ctx = getCtx();
      const t = ctx.t;
      if (!hasAutoFixPr(s, ctx) || !isPrOpen(s.forge.prState)) return;
      const af = await loadAutoFixState(s, ctx, mako, s.forge.prNumber);
      if (!af) return;
      if (af.enabled) {
        turnOffAutoFix(af);
        await saveAutoFixState(s, ctx, mako);
        return;
      }
      await hydrateBackgroundRecords(mako);
      if (!canEnableAnotherPr(af)) {
        setNote(s, t("Auto-fix limit reached ({max} pull requests).", { max: MAX_BACKGROUND_PRS }), true);
        return;
      }
      turnOnAutoFix(af);
      await saveAutoFixState(s, ctx, mako);
      wakeViews(mako, af);
      const res = await evaluateAutoFix(s, ctx, mako, { manual: false });
      if (res && res.dispatched) {
        await sendStringIntent(ctx, mako, "toast", "mako.toast", t("Auto-fix sent a fix for PR #{number}.", { number: s.forge.prNumber }));
      }
    },

    async disableAutoFix(s: PanelState): Promise<void> {
      const ctx = getCtx();
      if (!hasAutoFixPr(s, ctx)) return;
      const af = await loadAutoFixState(s, ctx, mako, s.forge.prNumber);
      if (!af) return;
      turnOffAutoFix(af);
      await saveAutoFixState(s, ctx, mako);
    },

    async fixNow(s: PanelState): Promise<void> {
      const ctx = getCtx();
      const t = ctx.t;
      if (!hasAutoFixPr(s, ctx) || !isPrOpen(s.forge.prState)) return;
      if (s.dialog && s.dialog.kind === "autofix") closeDialog(s);
      const res = await evaluateAutoFix(s, ctx, mako, { manual: true });
      if (res && res.dispatched) {
        await sendStringIntent(ctx, mako, "toast", "mako.toast", t("Auto-fix sent a fix for PR #{number}.", { number: s.forge.prNumber }));
      } else if (res && res.reason === "starting") {
        setNote(s, t("An Auto-fix agent is starting for this pull request."), false);
      } else if (res && res.reason === "nothing_to_fix") {
        setNote(s, t("Checks pass and no review comments are open."), false);
      } else if (res && res.reason === "busy") {
        setNote(s, t("Auto-fix is already checking this pull request."), false);
      } else if (res && res.error) {
        setNote(s, res.error, true);
      }
    },

    async resetAutoFix(s: PanelState): Promise<void> {
      const ctx = getCtx();
      if (!hasAutoFixPr(s, ctx)) return;
      const af = await loadAutoFixState(s, ctx, mako, s.forge.prNumber);
      if (!af) return;
      startAttemptsAgain(af);
      await saveAutoFixState(s, ctx, mako);
      if (af.enabled) await evaluateAutoFix(s, ctx, mako, { manual: false });
    },

    async openAutoFixSession(_s: PanelState, sessionId?: string): Promise<void> {
      const sid = String(sessionId || "");
      if (!sid) return;
      await sendObjectIntent(getCtx(), mako, "openSession", "mako.openSession", { sessionId: sid });
    },

    async openAutoFixSettings(s: PanelState): Promise<void> {
      const ctx = getCtx();
      if (!hasAutoFixPr(s, ctx)) return;
      const af = await loadAutoFixState(s, ctx, mako, s.forge.prNumber);
      if (!af) return;
      const defaultEnabled = await readAutoFixDefault(ctx, mako);
      const agentOptions: AgentOption[] = [{ value: "", label: ctx.t("Auto (default agent)") }];
      for (const a of await listAvailableAgents(mako)) {
        if (!a || !a.agent || a.agent === "shell" || a.installed === false) continue;
        const value = formatAgentChoice(a.agent, a.profile || "");
        const label = a.label || (a.profile ? `${a.agent} (${a.profile})` : a.agent);
        if (!agentOptions.some((o) => o.value === value)) agentOptions.push({ value, label });
      }
      openDialog(s, {
        kind: "autofix",
        prNumber: s.forge.prNumber,
        enabled: Boolean(af.enabled),
        defaultEnabled,
        fixCi: af.fixCi !== false,
        fixReviews: af.fixReviews !== false,
        replyOnGitHub: af.replyOnGitHub !== false,
        anyAuthor: Boolean(af.anyAuthor),
        ownComments: Boolean(af.ownComments),
        allowYolo: Boolean(af.allowYolo),
        maxAttempts: Number(af.maxAttempts) || 3,
        preferredAgent: af.preferredAgent || "",
        instructions: af.instructions || "",
        agentOptions,
      });
    },

    setAutoFixDialogField(s: PanelState, field?: string, val?: unknown): void {
      const d = asRuntimeState(s).dialog;
      if (!d || d.kind !== "autofix") return;
      const key = String(field || "");
      if (isAutoFixSwitch(key)) {
        d[key] = isTruthyCheck(val);
      } else if (key === "maxAttempts") {
        const n = Number(val);
        if (MAX_ATTEMPT_CHOICES.includes(n)) d.maxAttempts = n;
      } else if (key === "preferredAgentLabel") {
        const opts = Array.isArray(d.agentOptions) ? d.agentOptions : [];
        const found = opts.find((o) => o.label === String(val || ""));
        d.preferredAgent = found ? found.value : "";
      } else if (key === "instructions") {
        d.instructions = String(val ?? "");
      }
    },

    async saveAutoFixSettings(s: PanelState): Promise<void> {
      const d = asRuntimeState(s).dialog;
      if (!d || d.kind !== "autofix") return;
      const ctx = getCtx();
      const vals = mako.blocks.values("panel") || {};
      const instructions = vals["af-instructions"] !== undefined
        ? String(vals["af-instructions"])
        : String(d.instructions || "");
      const af = await loadAutoFixState(s, ctx, mako, d.prNumber);
      if (!af) return;
      af.fixCi = Boolean(d.fixCi);
      af.fixReviews = Boolean(d.fixReviews);
      af.replyOnGitHub = Boolean(d.replyOnGitHub);
      af.anyAuthor = Boolean(d.anyAuthor);
      af.ownComments = Boolean(d.ownComments);
      af.allowYolo = Boolean(d.allowYolo);
      af.maxAttempts = MAX_ATTEMPT_CHOICES.includes(Number(d.maxAttempts)) ? Number(d.maxAttempts) : 3;
      af.preferredAgent = String(d.preferredAgent || "");
      af.instructions = instructions.trim();
      const wasOn = af.enabled;
      if (d.enabled) {
        if (!wasOn) {
          await hydrateBackgroundRecords(mako);
          if (!canEnableAnotherPr(af)) {
            closeDialog(s);
            setNote(s, ctx.t("Auto-fix limit reached ({max} pull requests).", { max: MAX_BACKGROUND_PRS }), true);
            return;
          }
        }
        turnOnAutoFix(af);
      } else {
        turnOffAutoFix(af);
      }
      closeDialog(s);
      await saveAutoFixState(s, ctx, mako);
      if (af.enabled && !wasOn) wakeViews(mako, af);
      if (af.enabled) await evaluateAutoFix(s, ctx, mako, { manual: false });
    },

    // Branches ---------------------------------------------------------------
    async checkout(s: PanelState, branch?: string): Promise<void> {
      const name = String(branch || "");
      if (!name || (s.status && s.status.branch === name)) return;
      await runGit(s, { op: "checkout", branch: name }, getCtx().t("Switching branch…"));
    },

    async trackBranch(s: PanelState, branch?: string): Promise<void> {
      const name = String(branch || "");
      if (!name) return;
      await runGit(s, { op: "track", branch: name }, getCtx().t("Checking out…"));
    },

    async mergeBranch(s: PanelState, branch?: string): Promise<void> {
      const name = String(branch || "");
      if (!name) return;
      await runGit(s, { op: "merge_branch", branch: name }, getCtx().t("Merging…"));
    },

    async rebaseBranch(s: PanelState, branch?: string): Promise<void> {
      const name = String(branch || "");
      if (!name) return;
      await runGit(s, { op: "rebase", branch: name }, getCtx().t("Rebasing…"));
    },

    async copyBranch(_s: PanelState, branch?: string): Promise<void> {
      if (!branch) return;
      await sendStringIntent(getCtx(), mako, "copy", "mako.copyText", String(branch));
    },

    // Stashes ----------------------------------------------------------------
    async stashPop(s: PanelState, index?: number | string): Promise<void> {
      await runGit(s, { op: "stash_pop", stash: Number(index) || 0 }, getCtx().t("Popping…"));
    },

    async stashApply(s: PanelState, index?: number | string): Promise<void> {
      await runGit(s, { op: "stash_apply", stash: Number(index) || 0 }, getCtx().t("Applying…"));
    },

    // Operation banner (merge/rebase/cherry-pick/revert) ---------------------
    askAbort(s: PanelState): void {
      openDialog(s, {
        kind: "confirm",
        op: "abort",
        variant: "danger",
        titleKey: "Abort the operation?",
        bodyKey: "The work tree goes back to where it was before it began.",
        actionKey: "Abort",
        busyKey: "Aborting…",
      });
    },

    async continueOp(s: PanelState): Promise<void> {
      const files = (s.status && s.status.files) || [];
      const conflicts = files.filter((f) => f.status === "conflicted").length;
      if (conflicts === 0) {
        await runGit(s, { op: "continue" }, getCtx().t("Continuing…"));
        return;
      }
      openDialog(s, {
        kind: "confirm",
        op: "continue",
        variant: "",
        titleKey: "Mark the conflicts resolved?",
        bodyKey: conflicts === 1
          ? "1 file is still marked as conflicted. Continuing takes it as it is now."
          : "{count} files are still marked as conflicted. Continuing takes them as they are now.",
        bodyParams: { count: conflicts },
        actionKey: "Continue",
        busyKey: "Continuing…",
      });
    },

    // History & commit detail ------------------------------------------------
    selectCommit(s: PanelState, hash?: string): void {
      const h = String(hash || "");
      asRuntimeState(s).commitAllFiles = false;
      // The selected commit, picked again, closes.
      if (!h || (s.commit && s.commit.hash === h)) {
        s.commit = { hash: "", info: null, loading: false, err: "" };
        return;
      }
      // Opened at once, its detail loading: read after it shows.
      s.commit = { hash: h, info: null, loading: true, err: "" };
      lightReload(s, mako);
    },

    showAllCommitFiles(s: PanelState): void {
      asRuntimeState(s).commitAllFiles = true;
    },

    closeCommit(s: PanelState): void {
      s.commit = { hash: "", info: null, loading: false, err: "" };
    },

    async openCommitFile(s: PanelState, path?: string): Promise<void> {
      const file = findCommitFile(s, path);
      if (!file || !s.commit || !s.commit.hash) return;
      const ctx = getCtx();
      const loc = repoLocation(s, ctx);
      await sendObjectIntent(ctx, mako, "openDiff", "mako.openDiff", {
        node: loc.node,
        folder: loc.folder,
        repo: loc.repo,
        path: file.path || "",
        from: file.from || "",
        status: file.status || "",
        added: Number(file.added) || 0,
        removed: Number(file.removed) || 0,
        binary: Boolean(file.binary),
        commit: s.commit.hash,
        base: "",
        preview: true,
      });
    },

    async cherryPick(s: PanelState, hash?: string): Promise<void> {
      const h = String(hash || "");
      if (!h) return;
      await runGit(s, { op: "cherry_pick", commit: h }, getCtx().t("Cherry-picking…"));
    },

    async revertCommit(s: PanelState, hash?: string): Promise<void> {
      const h = String(hash || "");
      if (!h) return;
      await runGit(s, { op: "revert", commit: h }, getCtx().t("Reverting…"));
    },

    async copyCommitHash(s: PanelState, hash?: string): Promise<void> {
      const h = String(hash || (s.commit && s.commit.hash) || "");
      if (!h) return;
      await sendStringIntent(getCtx(), mako, "copy", "mako.copyText", h);
    },

    async copyCommitSubject(s: PanelState, hash?: string): Promise<void> {
      const h = String(hash || "");
      const commits = (s.history && s.history.commits) || [];
      const found = commits.find((c) => c.hash === h);
      const subject = (found && found.subject) || (s.commit && s.commit.info && s.commit.info.commit && s.commit.info.commit.subject) || "";
      if (!subject) return;
      await sendStringIntent(getCtx(), mako, "copy", "mako.copyText", subject);
    },

    // Dialog openers ---------------------------------------------------------
    askBranch(s: PanelState, commit?: unknown): void {
      openDialog(s, {
        kind: "branch",
        commit: typeof commit === "string" ? commit : "",
        value: "",
        err: "",
      });
    },

    askStash(s: PanelState): void {
      openDialog(s, {
        kind: "stash",
        value: "",
        err: "",
      });
    },

    askTag(s: PanelState, commit?: string): void {
      const h = String(commit || "");
      if (!h) return;
      openDialog(s, {
        kind: "tag",
        commit: h,
        value: "",
        err: "",
      });
    },

    askDiscard(s: PanelState, key?: string): void {
      const k = String(key || "");
      const files = (s.status && s.status.files) || [];
      const file = files.find((f) => f.path === k);
      if (file) {
        const paths = changedPaths([file]);
        if (paths.length === 0) return;
        const slash = k.lastIndexOf("/");
        const name = slash >= 0 ? k.slice(slash + 1) : k;
        openDialog(s, {
          kind: "confirm",
          op: "discard_files",
          paths,
          variant: "danger",
          titleKey: "Discard changes to {what}?",
          titleParams: { what: name },
          bodyKey: "The changes are lost, and new files deleted. This cannot be undone.",
          actionKey: "Discard",
          busyKey: "Discarding…",
        });
        return;
      }
      // Folder discard matches the flat direct-parent dirGroups displayed in changes.js.
      const listed = files.filter((f) => f.status !== "conflicted");
      const group = dirGroups(listed).find((g) => g.dir === k);
      if (!group || group.files.length === 0) return;
      const paths = changedPaths(group.files);
      if (paths.length === 0) return;
      const count = group.files.length;
      openDialog(s, {
        kind: "confirm",
        op: "discard_files",
        paths,
        variant: "danger",
        titleKey: count === 1
          ? "Discard changes to {dir} (1 file)?"
          : "Discard changes to {dir} ({count} files)?",
        titleParams: { dir: group.dir, count },
        bodyKey: count === 1
          ? "This discards 1 file directly in {dir}. The changes are lost, and new files deleted. This cannot be undone."
          : "This discards {count} files directly in {dir}. The changes are lost, and new files deleted. This cannot be undone.",
        bodyParams: { dir: group.dir, count },
        actionKey: "Discard",
        busyKey: "Discarding…",
      });
    },

    askDiscardAll(s: PanelState): void {
      const files = (s.status && s.status.files) || [];
      if (files.length === 0) return;
      const t = getCtx().t;
      openDialog(s, {
        kind: "confirm",
        op: "discard_files",
        paths: changedPaths(files),
        variant: "danger",
        titleKey: "Discard changes to {what}?",
        titleParams: { what: t("{count} files", { count: files.length }) },
        bodyKey: "The changes are lost, and new files deleted. This cannot be undone.",
        actionKey: "Discard",
        busyKey: "Discarding…",
      });
    },

    askDropStash(s: PanelState, index?: number | string): void {
      openDialog(s, {
        kind: "confirm",
        op: "stash_drop",
        stash: Number(index) || 0,
        variant: "danger",
        titleKey: "Drop this stash?",
        bodyKey: "Its changes are lost.",
        actionKey: "Drop",
        busyKey: "Dropping…",
      });
    },

    askDeleteBranch(s: PanelState, branch?: string): void {
      const name = String(branch || "");
      if (!name) return;
      openDialog(s, {
        kind: "confirm",
        op: "delete_branch",
        branch: name,
        force: false,
        variant: "danger",
        titleKey: "Delete branch {name}?",
        titleParams: { name },
        bodyKey: "A branch not merged anywhere is refused; delete it anyway to lose its commits.",
        actionKey: "Delete",
        busyKey: "Deleting branch…",
      });
    },

    askForceDeleteBranch(s: PanelState, branch?: string): void {
      const name = String(branch || "");
      if (!name) return;
      openDialog(s, {
        kind: "confirm",
        op: "delete_branch",
        branch: name,
        force: true,
        variant: "danger",
        titleKey: "Delete branch {name}?",
        titleParams: { name },
        bodyKey: "Its commits are lost unless another branch has them.",
        actionKey: "Delete",
        busyKey: "Deleting branch…",
      });
    },

    askDetach(s: PanelState, hash?: string): void {
      const h = String(hash || "");
      if (!h) return;
      openDialog(s, {
        kind: "confirm",
        op: "detach",
        commit: h,
        variant: "",
        titleKey: "Check out {hash}?",
        titleParams: { hash: shortHash(h) },
        bodyKey: "The work tree leaves its branch for this commit, on no branch. Changes that conflict stop it.",
        actionKey: "Check out",
        busyKey: "Checking out…",
      });
    },

    // Dialog controls --------------------------------------------------------
    askAuth(s: PanelState): void {
      const noteRetry = asRuntimeState(s).note.authRetry;
      const retry: PanelAuthRetry = noteRetry || { op: "fetch", rebase: false, worktree: false };
      openDialog(s, {
        kind: "auth",
        username: "",
        save: true,
        err: "",
        retry,
      });
    },

    setAuthUsername(s: PanelState, val?: unknown): void {
      const d = asRuntimeState(s).dialog;
      if (!d || d.kind !== "auth") return;
      d.username = String(val ?? "");
      d.err = "";
    },

    toggleAuthSave(s: PanelState, val?: unknown): void {
      const d = asRuntimeState(s).dialog;
      if (!d || d.kind !== "auth") return;
      d.save = isTruthyCheck(val);
    },

    setDialogValue(s: PanelState, val?: unknown): void {
      const d = asRuntimeState(s).dialog;
      if (!d) return;
      if (d.kind === "branch" || d.kind === "stash" || d.kind === "tag") {
        d.value = String(val ?? "");
      }
      d.err = "";
    },

    closeDialog(s: PanelState): void {
      closeDialog(s);
    },

    async submitDialog(s: PanelState, submittedVal?: unknown): Promise<void> {
      const d = asRuntimeState(s).dialog;
      if (!d) return;
      const ctx = getCtx(s);
      const t = ctx.t;
      if (s.busy) {
        const msg = t("Wait for the current operation to finish.");
        d.err = msg;
        setNote(s, msg, true);
        return;
      }
      const vals = mako.blocks.values("panel") || {};

      if (d.kind === "auth") {
        const username = String(vals["dialog-auth-user"] !== undefined ? vals["dialog-auth-user"] : (d.username || "")).trim();
        const rawPass = vals["dialog-auth-pass"] !== undefined ? vals["dialog-auth-pass"] : "";
        const password = String(rawPass || "");
        const save = vals["dialog-auth-save"] !== undefined ? isTruthyCheck(vals["dialog-auth-save"]) : d.save !== false;
        d.username = username;
        d.save = save;
        if (!password) {
          d.err = t("Enter a password or personal access token.");
          return;
        }
        try {
          await callGitRun(ctx, mako, {
            op: "auth",
            message: JSON.stringify({ username, password, save }),
            force: save,
          });
        } catch (err) {
          d.err = errMsg(err);
          return;
        }
        const retry: GitAuthRetry = isGitAuthRetry(d.retry)
          ? d.retry
          : { op: "fetch", rebase: false, worktree: false };
        closeDialog(s);
        const req: GitServiceRunRequest = { op: retry.op };
        if (retry.rebase) req.rebase = true;
        if (retry.worktree) req.worktree = true;
        await runGit(s, req, busyLabelForOp(t, retry.op), {
          rebase: Boolean(retry.rebase),
          worktree: Boolean(retry.worktree),
        });
        return;
      }

      if (d.kind !== "branch" && d.kind !== "stash" && d.kind !== "tag") return;

      const raw = submittedVal !== undefined
        ? submittedVal
        : (vals["dialog-input"] !== undefined ? vals["dialog-input"] : d.value);
      const value = String(raw || "").trim();
      d.value = value;

      if (d.kind === "branch") {
        if (!value) {
          d.err = t("Enter a name.");
          return;
        }
        const branches = (s.status && s.status.branches) || [];
        if (branches.includes(value)) {
          d.err = t("That branch already exists.");
          return;
        }
        const commit = d.commit || "";
        closeDialog(s);
        const req: GitServiceRunRequest = { op: "branch", branch: value };
        if (commit) req.commit = commit;
        await runGit(s, req, t("Making branch…"));
        return;
      }

      if (d.kind === "stash") {
        closeDialog(s);
        await runGit(s, { op: "stash", message: value }, t("Stashing…"));
        return;
      }

      if (d.kind === "tag") {
        if (!value) {
          d.err = t("Enter a name.");
          return;
        }
        const commit = d.commit || "";
        closeDialog(s);
        await runGit(s, { op: "tag", tag: value, commit }, t("Tagging…"));
      }
    },

    async confirmDialog(s: PanelState): Promise<void> {
      const d = asRuntimeState(s).dialog;
      if (!d || d.kind !== "confirm") return;
      const t = getCtx(s).t;
      if (s.busy) {
        const msg = t("Wait for the current operation to finish.");
        d.err = msg;
        setNote(s, msg, true);
        return;
      }
      closeDialog(s);
      if (d.op === "generate_commit_message") {
        await on.generateCommitMessage(s, "force");
        return;
      }
      const req: GitServiceRunRequest = { op: d.op };
      if (d.paths) req.paths = d.paths;
      if (d.branch) req.branch = d.branch;
      if (Array.isArray(d.branches)) req.branches = d.branches;
      if (d.commit) req.commit = d.commit;
      if (d.stash !== undefined) req.stash = Number(d.stash) || 0;
      if (d.force) req.force = true;
      await runGit(s, req, t(d.busyKey || "Loading…"));
    },
  };

  function handleGitDone(ev: GitDoneEvent): void {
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
    if (!ev || !ev.ok) {
      const errText = (ev && ev.error) || t("Git operation failed");
      const op = (ev && ev.op) || meta.op || "";
      if (isRemoteSyncOp(op) && isHTTPSAuthError(errText)) {
        const retry: GitAuthRetry = {
          op,
          rebase: Boolean(meta.rebase),
          worktree: Boolean(meta.worktree),
        };
        setNote(s, errText, true, retry, scopeKey);
        openDialog(s, {
          kind: "auth",
          username: "",
          save: true,
          err: "",
          retry,
        });
      } else {
        setNote(s, errText, true, null, scopeKey);
      }
    } else {
      const op = (ev && ev.op) || meta.op || "";
      const upstream = (s.status && s.status.upstream) || "";
      setNote(s, syncSummary(op, ev.output, upstream, t) || lastLines(ev.output || "", 4), false, null, scopeKey);
      if (meta.clearCommit || ev.op === "commit") {
        s.message = "";
        setFolderCommitDraft(scopeKey, "");
        s.amend = false;
        s.skip = {};
      }
      if (ev.op === "restack") {
        // The pull requests of the branches moved say so once read again.
        s.itemForce = true;
        s.listForce = true;
        rs.stackPrs = null;
      }
    }
    s.fingerprint = "";
    mako.blocks.reload("panel", scopeKey);
  }

  for (const name of Object.keys(forge.on)) {
    if (Object.prototype.hasOwnProperty.call(on, name)) throw new Error(`handler ${name} twice`);
  }
  const combinedOn = Object.assign(on, forge.on);

  return {
    on: combinedOn,
    handleGitDone,
    handleForgeDone: forge.handleForgeDone,
    openCommand: forge.openCommand,
    handleAgentAnswered: forge.handleAgentAnswered,
    handleAgentAskFailed: forge.handleAgentAskFailed,
    handleAgentAskStarted: forge.handleAgentAskStarted,
  };
}
