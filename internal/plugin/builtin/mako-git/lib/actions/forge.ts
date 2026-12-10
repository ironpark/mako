// Forge tab gestures, PR/issue/run/release operations, review guides, and forge job results.

import type { BlockContext, GestureContext, Job } from "@mako/plugin";
import type {
  AgentProfile,
  ForgeItem,
  ForgeListFilterState,
  ForgeServiceFailedLogsResponse,
  ForgeServiceRunRequest,
  ForgeServiceViewResponse,
  GitServiceDraftTextRequest,
  GitServiceDraftTextResponse,
  MergeMethod,
  PanelState,
  PendingJobMeta,
  PrStatusFilter,
  ReviewGuideState,
  StackInfo,
  StackPrsCache,
  ViewedJobPayload,
} from "../types.js";
import type { PanelRuntime } from "../data.js";
import { listAvailableAgents, selectFallbackAgent } from "../autofix.js";
import { emptyListFilter, parseCsvNames } from "../forge_filter.js";
import {
  closeItem,
  keptItems,
  openIssueCreateDialog,
  openItem,
  openPrDialog,
  openPrEditDialog,
  openReleaseDialog,
  prDetail,
  shownItem,
} from "../forge/cache.js";
import {
  conflictPrompt,
  errMsg,
  isForgeFilter,
  issuePrompt,
  itemNumber,
  logsPrompt,
  navOptions,
  reviewPrompt,
} from "../forge/meta.js";
import { readStackPrs } from "../forge/stack.js";
import { lastLines } from "../i18n.js";
import {
  GUIDE_SCHEMA,
  GUIDE_TIMEOUT_MS,
  MAX_STACK,
  baseRef,
  guidePrompt,
  isViewed,
  markViewed,
  missingBranches,
  readGuide,
  saveGuide,
  sectionPrompt,
  stackOf,
  viewedDone,
  viewedPending,
} from "../review.js";
import {
  applyPRPick,
  clearNote,
  closeDialog,
  ephemeralOf,
  lightReload,
  openDialog,
  rememberLocale,
  setBusy,
  setNote,
  translator,
} from "../state.js";
import { hasAutoFixPr } from "./autofix.js";

interface GuideTag {
  guide: number;
  gen: number;
  scope: string;
  head: string;
}

function isViewedJobPayload(v: PendingJobMeta["viewed"]): v is ViewedJobPayload {
  return Boolean(v && typeof v === "object" && "n" in v && "seqs" in v);
}

export function createForgeActions(runtime: PanelRuntime) {
  const { mako, autoFix } = runtime;

  async function runForge(
    s: PanelState,
    ctx: GestureContext,
    op: ForgeServiceRunRequest["op"],
    label: string,
    meta: PendingJobMeta = {},
  ): Promise<void> {
    if (s.busy) return;
    rememberLocale(s, ctx);
    setBusy(s, label);
    clearNote(s);
    try {
      const res = await ctx.forge.run({ op, tag: op.kind });
      const job = res.jobId;
      if (!job) throw new Error("Missing Forge job ID");
      runtime.jobs.track(s, job, { op: op.kind, forge: true, ...meta });
    } catch (err) {
      setBusy(s, "");
      setNote(s, errMsg(err), true);
    }
  }

  // runForgeQuiet runs what needs no spinner, as marking a file viewed: the
  // panel shows it done at once, and says so only if the forge refuses.
  async function runForgeQuiet(
    s: PanelState,
    ctx: GestureContext,
    op: ForgeServiceRunRequest["op"],
    meta: PendingJobMeta = {},
  ): Promise<boolean> {
    try {
      rememberLocale(s, ctx);
      const res = await ctx.forge.run({ op, tag: op.kind });
      const job = res.jobId;
      if (!job) throw new Error("Missing Forge job ID");
      runtime.jobs.track(s, job, { op: op.kind, forge: true, quiet: true, ...meta });
      return true;
    } catch (err) {
      setNote(s, errMsg(err), true);
      return false;
    }
  }

  // stackToMove reads the open pull requests again and is the stack of the
  // one shown among them as they are now, before what moves it; null,
  // saying why, when it cannot tell the whole stack.
  async function stackToMove(s: PanelState, ctx: GestureContext): Promise<StackInfo | null> {
    const d = prDetail(s);
    if (!d) return null;
    rememberLocale(s, ctx);
    const t = ctx.t;
    let read: StackPrsCache;
    try {
      read = await readStackPrs(s, ctx);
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
    g: ReviewGuideState,
    status: ReviewGuideState["status"],
    err: string,
  ): void {
    g.status = status;
    g.err = err;
    g.requestId = "";
    const ep = ephemeralOf(s);
    if (ep.guideRuns[g.pr] === g) delete ep.guideRuns[g.pr];
  }

  // liveGuide is the guide run of pull request n that gen started, while it
  // has not ended: null for one ended, or another's.
  function liveGuide(s: PanelState | null | undefined, n: number, gen: number | undefined): ReviewGuideState | null {
    const g = s?.ephemeral?.guideRuns?.[n];
    return g && g.gen === gen ? g : null;
  }

  const on = {
    // Branch-level forge entry points ---------------------------------------
    createPR(s: PanelState, ctx: GestureContext): void {
      s.view = "prs";
      s.item = null;
      openPrDialog(s);
      lightReload(s, ctx);
    },

    openForgePR(s: PanelState, ctx: GestureContext, number?: number | string): void {
      openItem(s, "pr", Number(number) || 0);
      lightReload(s, ctx);
    },

    // pickPR has the panel act on the branch's pull request number: its
    // checks, Auto-fix and settings. Each keeps its own Auto-fix record.
    async pickPR(s: PanelState, ctx: GestureContext, number?: number | string): Promise<void> {
      const n = Number(number) || 0;
      const prs = s.forge && Array.isArray(s.forge.prs) ? s.forge.prs : [];
      if (!n || !s.forge || !prs.some((p) => p.number === n)) return;
      s.prPick = n === s.forge.primaryNumber ? 0 : n;
      applyPRPick(s);
      if (hasAutoFixPr(s, ctx)) {
        await autoFix.loadAutoFixState(s, ctx, s.forge.prNumber);
      } else {
        s.autofix = null;
      }
    },

    togglePRList(s: PanelState, _ctx: GestureContext): void {
      s.prsOpen = !s.prsOpen;
    },

    openForgeRuns(s: PanelState, ctx: GestureContext, number?: number | string): void {
      if (number && String(number) !== "0") {
        openItem(s, "run", number);
      } else {
        s.view = "actions";
        s.item = null;
      }
      lightReload(s, ctx);
    },

    // Navigation & list filters ---------------------------------------------
    setView(s: PanelState, ctx: GestureContext, label?: string): void {
      const opt = navOptions(s, ctx.t).find((o) => o.label === String(label || ""));
      if (!opt || opt.view === s.view) return;
      s.view = opt.view;
      s.item = null;
      s.comment = "";
      // The changes are read already; another tab's list or stale history is
      // read via lightReload without re-fetching worktree status.
      if (opt.view !== "changes") lightReload(s, ctx);
    },

    openItem(s: PanelState, ctx: GestureContext, kind?: string, number?: number | string): void {
      openItem(s, String(kind || ""), number ?? -1);
      lightReload(s, ctx);
    },

    closeItem(s: PanelState, ctx: GestureContext): void {
      closeItem(s);
      lightReload(s, ctx);
    },

    refreshForge(s: PanelState, ctx: GestureContext): void {
      s.listForce = true;
      s.itemForce = true;
      s.forgeForce = true;
      // The branch's status is read with the work tree's: a full load.
      ctx.reload();
    },

    setFilter(s: PanelState, ctx: GestureContext, kind?: string, filter?: string): void {
      const f = String(filter || "");
      if (!isForgeFilter(f) || (kind !== "pr" && kind !== "issue")) return;
      if (!s.filters || typeof s.filters !== "object") s.filters = { pr: "open", issue: "open" };
      s.filters[kind] = f;
      s.listForce = true;
      lightReload(s, ctx);
    },

    async openUrl(_s: PanelState, ctx: GestureContext, url?: string): Promise<void> {
      const u = String(url || "");
      if (!/^https?:\/\//.test(u)) return;
      await ctx.window.openUrl({ url: u });
    },

    async copyLink(_s: PanelState, ctx: GestureContext, url?: string): Promise<void> {
      if (!url) return;
      await ctx.window.copyText({ text: String(url) });
    },

    // Opens a pull request's or run's URL, found by its number, from a row's
    // context menu.
    async openItemOnForge(s: PanelState, ctx: GestureContext, kind?: string, number?: number | string): Promise<void> {
      const it = shownItem(s, String(kind || ""), number ?? -1);
      if (it && it.url) await on.openUrl(s, ctx, it.url);
    },

    async copyItemLink(s: PanelState, ctx: GestureContext, kind?: string, number?: number | string): Promise<void> {
      const it = shownItem(s, String(kind || ""), number ?? -1);
      if (it && it.url) await on.copyLink(s, ctx, it.url);
    },

    async openPrFile(s: PanelState, ctx: GestureContext, path?: string): Promise<void> {
      const d = s.item && s.item.kind === "pr" && s.item.detail;
      const it = d && d.item;
      const f = ((d && d.files) || []).find((x) => x.path === path);
      if (!it || !f || !it.headOid) return;
      const repo = (s.status && s.status.root) || ctx.folder || "";
      await ctx.window.openDiff({
        repo,
        path: f.path || "",
        from: f.from || "",
        status: f.status,
        added: Number(f.added) || 0,
        removed: Number(f.removed) || 0,
        binary: Boolean(f.binary),
        commit: it.headOid,
        pull: Number(it.number) || 0,
        preview: true,
      });
    },

    async checkoutPr(s: PanelState, ctx: GestureContext, number?: number | string): Promise<void> {
      const n = itemNumber(number);
      if (n <= 0) return;
      await runForge(s, ctx, { kind: "pr-checkout", value: { number: n } }, ctx.t("Checking out…"));
    },

    async newPrSession(s: PanelState, ctx: GestureContext, number?: number | string): Promise<void> {
      const it = shownItem(s, "pr", number ?? -1);
      if (!it) return;
      await ctx.window.newSession({
        worktree: true,
        branch: `pr-${it.number}`,
        base: it.base || "",
        pull: Number(it.number) || 0,
      });
    },

    async sendReview(s: PanelState, ctx: GestureContext): Promise<void> {
      const d = s.item && s.item.kind === "pr" && s.item.detail;
      if (!d || !d.item) return;
      await ctx.window.draftMessage({ text: reviewPrompt(d) });
    },

    async startOnIssue(s: PanelState, ctx: GestureContext): Promise<void> {
      const d = s.item && s.item.kind === "issue" && s.item.detail;
      if (!d || !d.item) return;
      await ctx.window.newSession({ prompt: issuePrompt(d) });
    },

    async resolveConflict(s: PanelState, ctx: GestureContext, path?: string): Promise<void> {
      if (!path) return;
      const op = (s.status && s.status.operation) || "merge";
      await ctx.window.draftMessage({ text: conflictPrompt(String(path), op) });
    },

    showAllPrFiles(s: PanelState, _ctx: GestureContext): void {
      ephemeralOf(s).allPrFiles = true;
    },

    // Viewed files ----------------------------------------------------------
    toggleViewedFiles(s: PanelState, _ctx: GestureContext, open?: unknown): void {
      ephemeralOf(s).viewedOpen = Boolean(open);
    },

    async toggleViewed(s: PanelState, ctx: GestureContext, path?: string, val?: unknown): Promise<void> {
      const d = prDetail(s);
      if (!d || !path) return;
      const n = Number(d.item.number);
      const f = (d.files || []).find((x) => x.path === path);
      if (!f) return;
      const viewed = val === "on" || val === true || val === "true";
      const seqs = markViewed(s, n, [path], viewed);
      const ok = await runForgeQuiet(
        s,
        ctx,
        { kind: viewed ? "file-viewed" : "file-unviewed", value: { number: n, paths: [path] } },
        { viewed: { n, seqs } },
      );
      if (!ok) viewedDone(s, n, seqs, false);
    },

    async markAllViewed(s: PanelState, ctx: GestureContext): Promise<void> {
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
      const ok = await runForgeQuiet(s, ctx, { kind: "file-viewed", value: { number: n, paths } }, { viewed: { n, seqs } });
      if (!ok) viewedDone(s, n, seqs, false);
    },

    // Stacks ----------------------------------------------------------------
    async askRestack(s: PanelState, ctx: GestureContext, push?: unknown): Promise<void> {
      const st = await stackToMove(s, ctx);
      if (!st) return;
      const t = ctx.t;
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
    async askMerge(s: PanelState, ctx: GestureContext, whole?: unknown): Promise<void> {
      const d = prDetail(s);
      if (!d) return;
      const st = whole ? await stackToMove(s, ctx) : null;
      if (whole && !st) return;
      const prs = st ? st.prs.slice(0, st.index + 1) : [d.item];
      const heads = prs.map((p) => String(p.headOid || ""));
      if (whole && heads.some((h) => !/^[0-9a-f]{7,64}$/.test(h))) {
        setNote(s, ctx.t("The forge did not say the head of each pull request of the stack."), true);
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

    setMergeMethod(s: PanelState, ctx: GestureContext, label?: string): void {
      const d = s.dialog;
      if (!d || d.kind !== "merge" || d.numbers.length > 1) return;
      const t = ctx.t;
      const methods: Record<string, MergeMethod> = {
        [t("Merge commit")]: "merge",
        [t("Squash")]: "squash",
        [t("Rebase")]: "rebase",
      };
      const m = methods[String(label || "")];
      if (m) d.method = m;
    },

    async submitMerge(s: PanelState, ctx: GestureContext): Promise<void> {
      const d = s.dialog;
      if (!d || d.kind !== "merge") return;
      const t = ctx.t;
      if (s.busy) {
        const msg = t("Wait for the current operation to finish.");
        d.err = msg;
        setNote(s, msg, true);
        return;
      }
      closeDialog(s);
      const heads = Array.isArray(d.heads) ? d.heads : [];
      if (d.numbers.length === 1) {
        const req: ForgeServiceRunRequest["op"] = {
          kind: "pr-merge",
          value: { number: d.numbers[0], method: d.method, head: heads[0] || undefined },
        };
        await runForge(s, ctx, req, t("Merging…"));
      } else {
        // A stack merges by merge commits only, as the dialog says.
        await runForge(s, ctx, { kind: "stack-merge", value: { numbers: d.numbers, heads, base: d.base, method: "merge" } }, t("Merging the stack…"));
      }
    },

    // Review guides ---------------------------------------------------------
    // reviewGuide has an agent write a guide to the pull request shown, in a
    // checkout of its head, fetched first.
    async reviewGuide(s: PanelState, ctx: GestureContext): Promise<void> {
      const d = prDetail(s);
      if (!d || s.busy) return;
      const t = ctx.t;
      const n = Number(d.item.number);
      if (!ctx.projectId) {
        setNote(s, t("Add this folder to a project to have an agent write a review guide."), true);
        return;
      }
      const ep = ephemeralOf(s);
      if (ep.guideRuns[n]) return; // being written already
      const prev = ep.guide && ep.guide.pr === n ? ep.guide.rec : null;
      const gen = (Number(ep.guideGen) || 0) + 1;
      ep.guideGen = gen;
      const g: ReviewGuideState = {
        pr: n, gen, status: "fetching", rec: prev, err: "", requestId: "",
        project: ctx.projectId, root: ctx.folder || "", scopeKey: ctx.scopeKey || "",
      };
      ep.guide = g;
      ep.guideRuns[n] = g;
      ep.guideOpen = {};
      await runForge(s, ctx, { kind: "pr-fetch", value: { number: n } }, t("Fetching the pull request…"), { guide: n, gen });
      const waiting = Object.values(s.jobs || {}).some((j) => j && j.guide === n && j.gen === gen);
      if (!waiting && g.status === "fetching") endGuide(s, g, "error", (s.note && s.note.text) || "");
    },

    // cancelGuide stops the guide being written of the pull request shown:
    // at once in the panel, whatever of it comes back after dropped.
    async cancelGuide(s: PanelState, _ctx: GestureContext): Promise<void> {
      const ep = ephemeralOf(s);
      const g = ep.guide;
      if (!g || ep.guideRuns[g.pr] !== g) return;
      const requestId = g.requestId;
      endGuide(s, g, g.rec ? "done" : "", "");
      if (!requestId) return;
      try {
        await mako.jobs.cancel(requestId);
      } catch {
        // Gone already.
      }
    },

    toggleGuideSection(s: PanelState, _ctx: GestureContext, i?: number | string, open?: unknown): void {
      const ep = ephemeralOf(s);
      ep.guideOpen[String(i)] = Boolean(open);
    },

    async askAboutSection(s: PanelState, ctx: GestureContext, i?: number | string): Promise<void> {
      const d = prDetail(s);
      const ep = ephemeralOf(s);
      const g = ep.guide && ep.guide.rec && ep.guide.rec.guide;
      const sec = g && g.sections[Number(i)];
      if (!d || !sec) return;
      await ctx.window.draftMessage({ text: sectionPrompt(d, sec) });
    },

    async startOnIssueRow(s: PanelState, ctx: GestureContext, number?: number | string): Promise<void> {
      const it = shownItem(s, "issue", number ?? -1);
      if (!it) return;
      await ctx.window.newSession({ prompt: issuePrompt({ item: it, body: "" }) });
    },

    // Client-side list filters (PR & Issue tabs) ----------------------------
    setListQuery(s: PanelState, _ctx: GestureContext, kind?: string, val?: unknown): void {
      if (kind !== "pr" && kind !== "issue") return;
      const ep = ephemeralOf(s);
      const cur: ForgeListFilterState = ep.listFilters[kind] || emptyListFilter();
      ep.listFilters[kind] = { ...cur, query: String(val ?? "") };
    },

    toggleListLabel(s: PanelState, _ctx: GestureContext, kind?: string, label?: string): void {
      if (kind !== "pr" && kind !== "issue") return;
      const name = String(label || "").trim();
      if (!name) return;
      const ep = ephemeralOf(s);
      const cur: ForgeListFilterState = ep.listFilters[kind] || emptyListFilter();
      const lower = name.toLowerCase();
      const exists = cur.labels.some((l) => l.toLowerCase() === lower);
      const labels = exists
        ? cur.labels.filter((l) => l.toLowerCase() !== lower)
        : [...cur.labels, name];
      ep.listFilters[kind] = { ...cur, labels };
    },

    setListAuthor(s: PanelState, _ctx: GestureContext, kind?: string, author?: string): void {
      if (kind !== "pr" && kind !== "issue") return;
      const ep = ephemeralOf(s);
      const cur: ForgeListFilterState = ep.listFilters[kind] || emptyListFilter();
      ep.listFilters[kind] = { ...cur, author: String(author || "").trim() };
    },

    setListPrStatus(s: PanelState, _ctx: GestureContext, status?: string): void {
      const valid: readonly PrStatusFilter[] = ["all", "ready", "draft", "checks_failed", "needs_review", "approved"];
      const next: PrStatusFilter = (valid as readonly string[]).includes(String(status || ""))
        ? (status as PrStatusFilter)
        : "all";
      const ep = ephemeralOf(s);
      const cur: ForgeListFilterState = ep.listFilters.pr || emptyListFilter();
      ep.listFilters.pr = { ...cur, prStatus: next };
    },

    clearListFilters(s: PanelState, _ctx: GestureContext, kind?: string): void {
      if (kind !== "pr" && kind !== "issue") return;
      const ep = ephemeralOf(s);
      ep.listFilters[kind] = emptyListFilter();
    },

    // Issue create, PR draft toggle, PR edit --------------------------------
    askCreateIssue(s: PanelState): void {
      openIssueCreateDialog(s);
    },

    setIssueDialogField(s: PanelState, _ctx: GestureContext, field?: string, val?: unknown): void {
      const d = s.dialog;
      if (!d || d.kind !== "issue-create") return;
      if (field === "title" || field === "body" || field === "labels" || field === "assignees") {
        d[field] = String(val ?? "");
      }
      d.err = "";
    },

    toggleIssueDialogLabel(s: PanelState, _ctx: GestureContext, label?: string): void {
      const d = s.dialog;
      if (!d || d.kind !== "issue-create") return;
      const name = String(label || "").trim();
      if (!name) return;
      const cur = parseCsvNames(d.labels);
      const lower = name.toLowerCase();
      const next = cur.some((l) => l.toLowerCase() === lower)
        ? cur.filter((l) => l.toLowerCase() !== lower)
        : [...cur, name];
      d.labels = next.join(", ");
      d.err = "";
    },

    async submitIssueDialog(s: PanelState, ctx: GestureContext): Promise<void> {
      const d = s.dialog;
      if (!d || d.kind !== "issue-create" || s.busy) return;
      const vals = ctx.values;
      const title = String(vals["issue-title"] !== undefined ? vals["issue-title"] : d.title).trim();
      const body = String(vals["issue-body"] !== undefined ? vals["issue-body"] : d.body);
      const labelsRaw = String(vals["issue-labels"] !== undefined ? vals["issue-labels"] : d.labels);
      const assigneesRaw = String(vals["issue-assignees"] !== undefined ? vals["issue-assignees"] : d.assignees);
      d.title = title;
      d.body = body;
      d.labels = labelsRaw;
      d.assignees = assigneesRaw;
      if (!title) {
        d.err = ctx.t("Enter an issue title.");
        return;
      }
      const labels = parseCsvNames(labelsRaw);
      const assignees = parseCsvNames(assigneesRaw);
      closeDialog(s);
      await runForge(s, ctx, {
        kind: "issue-create",
        value: { title, body, labels, assignees },
      }, ctx.t("Creating issue…"));
    },

    async togglePrDraft(s: PanelState, ctx: GestureContext, number?: number | string, draft?: unknown): Promise<void> {
      const n = itemNumber(number);
      if (!(n > 0) || s.busy) return;
      const wantDraft = Boolean(draft);
      await runForge(s, ctx, {
        kind: "pr-draft",
        value: { number: n, draft: wantDraft },
      }, wantDraft ? ctx.t("Converting to draft…") : ctx.t("Marking ready for review…"));
    },

    askEditPr(s: PanelState): void {
      const d = prDetail(s);
      if (!d) return;
      openPrEditDialog(s, d);
    },

    setPrEditDialogField(s: PanelState, _ctx: GestureContext, field?: string, val?: unknown): void {
      const d = s.dialog;
      if (!d || d.kind !== "pr-edit") return;
      if (field === "title" || field === "body" || field === "labels") {
        d[field] = String(val ?? "");
      }
      d.err = "";
    },

    togglePrEditDialogLabel(s: PanelState, _ctx: GestureContext, label?: string): void {
      const d = s.dialog;
      if (!d || d.kind !== "pr-edit") return;
      const name = String(label || "").trim();
      if (!name) return;
      const cur = parseCsvNames(d.labels);
      const lower = name.toLowerCase();
      const next = cur.some((l) => l.toLowerCase() === lower)
        ? cur.filter((l) => l.toLowerCase() !== lower)
        : [...cur, name];
      d.labels = next.join(", ");
      d.err = "";
    },

    async submitPrEditDialog(s: PanelState, ctx: GestureContext): Promise<void> {
      const d = s.dialog;
      if (!d || d.kind !== "pr-edit" || s.busy) return;
      const vals = ctx.values;
      const title = String(vals["pr-edit-title"] !== undefined ? vals["pr-edit-title"] : d.title).trim();
      const body = String(vals["pr-edit-body"] !== undefined ? vals["pr-edit-body"] : d.body);
      const labelsRaw = String(vals["pr-edit-labels"] !== undefined ? vals["pr-edit-labels"] : d.labels);
      d.title = title;
      d.body = body;
      d.labels = labelsRaw;
      if (!title) {
        d.err = ctx.t("Enter a title.");
        return;
      }
      const labels = parseCsvNames(labelsRaw);
      const num = d.number;
      closeDialog(s);
      await runForge(s, ctx, {
        kind: "pr-edit",
        value: { number: num, title, body, labels, updateLabels: true },
      }, ctx.t("Updating pull request…"));
    },

    toggleDesc(s: PanelState, _ctx: GestureContext, open?: unknown): void {
      ephemeralOf(s).descOpen = Boolean(open);
    },

    setComment(s: PanelState, _ctx: GestureContext, val?: unknown): void {
      s.comment = String(val ?? "");
    },

    async comment(s: PanelState, ctx: GestureContext, submitted?: unknown): Promise<void> {
      const it = s.item;
      if (!it || (it.kind !== "pr" && it.kind !== "issue") || !(it.number > 0)) return;
      const vals = ctx.values;
      const body = String(submitted !== undefined ? submitted : (vals["forge-comment"] !== undefined ? vals["forge-comment"] : s.comment) || "");
      s.comment = body;
      if (!body.trim()) {
        setNote(s, ctx.t("Write a comment first."), true);
        return;
      }
      await runForge(s, ctx, { kind: "comment", value: { kind: it.kind, number: it.number, body } }, ctx.t("Commenting…"), { clearComment: true });
    },

    async review(s: PanelState, ctx: GestureContext, verdict?: string): Promise<void> {
      const it = s.item;
      if (!it || it.kind !== "pr" || !(it.number > 0)) return;
      const v = String(verdict || "");
      if (v !== "approve" && v !== "request-changes" && v !== "comment") return;
      const vals = ctx.values;
      const body = String((vals["forge-comment"] !== undefined ? vals["forge-comment"] : s.comment) || "");
      s.comment = body;
      if (v !== "approve" && !body.trim()) {
        setNote(s, ctx.t("Write a comment first."), true);
        return;
      }
      await runForge(s, ctx, { kind: "review", value: { number: it.number, review: v, body } }, ctx.t("Reviewing…"), { clearComment: true });
    },

    // From a run's context menu, its ID comes last.
    async rerunFromMenu(s: PanelState, ctx: GestureContext, failed?: unknown, runId?: string): Promise<void> {
      await on.rerunRun(s, ctx, runId, failed);
    },

    async rerunRun(s: PanelState, ctx: GestureContext, runId?: string, failed?: unknown): Promise<void> {
      if (!runId) return;
      await runForge(s, ctx, { kind: "run-rerun", value: { runId, failed: Boolean(failed) } }, ctx.t("Starting the run again…"));
    },

    async cancelRun(s: PanelState, ctx: GestureContext, runId?: string): Promise<void> {
      if (!runId) return;
      await runForge(s, ctx, { kind: "run-cancel", value: { runId } }, ctx.t("Cancelling…"));
    },

    async sendFailedLogs(s: PanelState, ctx: GestureContext, runId?: string): Promise<void> {
      if (!runId || s.busy) return;
      const run: ForgeItem = shownItem(s, "run", runId) || { kind: "run", runId };
      setBusy(s, ctx.t("Reading the logs…"));
      clearNote(s);
      let res: ForgeServiceFailedLogsResponse;
      try {
        res = await ctx.forge.failedLogs({ runId });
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
      await ctx.window.draftMessage({ text: logsPrompt({
        workflow: (res && res.workflow) || run.workflow,
        head: (res && res.head) || run.head,
        url: (res && res.url) || run.url,
      }, logs) });
    },

    // PR & Release creation dialogs -----------------------------------------
    askCreatePR(s: PanelState, _ctx: GestureContext): void {
      openPrDialog(s);
    },

    setPrDialogField(s: PanelState, _ctx: GestureContext, field?: string, val?: unknown): void {
      const d = s.dialog;
      if (!d || d.kind !== "pr") return;
      if (field === "draft") {
        d.draft = val === "on" || val === true || val === "true";
      } else if (field === "title" || field === "body" || field === "base") {
        d[field] = String(val ?? "");
        d.draftGen = (d.draftGen || 0) + 1;
        d.confirmReplace = false;
      }
    },

    cancelPrDraftReplace(s: PanelState, _ctx: GestureContext): void {
      const d = s.dialog;
      if (!d || d.kind !== "pr") return;
      d.confirmReplace = false;
    },

    async generatePrDraft(s: PanelState, ctx: GestureContext, mode?: unknown): Promise<void> {
      const d = s.dialog;
      if (!d || d.kind !== "pr") return;
      const t = ctx.t;
      if (s.busy || d.drafting) return;

      const vals = ctx.values;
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
        res = await ctx.git.draftText(draftReq);
      } catch (err) {
        if (s.dialog === dialogRef && d.draftGen === gen && s.root === snapRoot && s.scopeKey === snapScope) {
          d.err = errMsg(err);
        }
        return;
      } finally {
        if (s.dialog === dialogRef && d.draftReqId === reqId) {
          d.drafting = false;
        }
      }

      // Drop stale response if user edited fields, changed base, closed the dialog, or switched repo.
      if (s.dialog !== dialogRef || d.draftGen !== gen || s.root !== snapRoot || s.scopeKey !== snapScope) {
        return;
      }
      const latestVals = ctx.values;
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

    async submitPrDialog(s: PanelState, ctx: GestureContext): Promise<void> {
      const d = s.dialog;
      if (!d || d.kind !== "pr") return;
      const t = ctx.t;
      if (s.busy) {
        const msg = t("Wait for the current operation to finish.");
        d.err = msg;
        setNote(s, msg, true);
        return;
      }
      const vals = ctx.values;
      const pick = (key: string, fallback: string) => String(vals[key] !== undefined ? vals[key] : fallback || "");
      const req: ForgeServiceRunRequest["op"] = {
        kind: "pr-create",
        value: {
          title: pick("pr-title", d.title).trim(),
          body: pick("pr-body", d.body),
          base: pick("pr-base", d.base).trim(),
          draft: vals["pr-draft"] !== undefined ? vals["pr-draft"] === "on" : Boolean(d.draft),
        },
      };
      closeDialog(s);
      await runForge(s, ctx, req, t("Opening the pull request…"));
    },

    askCreateRelease(s: PanelState, _ctx: GestureContext): void {
      openReleaseDialog(s);
    },

    setReleaseDialogField(s: PanelState, _ctx: GestureContext, field?: string, val?: unknown): void {
      const d = s.dialog;
      if (!d || d.kind !== "release") return;
      if (field === "draft" || field === "prerelease" || field === "generateNotes") {
        d[field] = val === "on" || val === true || val === "true";
      } else if (field === "tag" || field === "target" || field === "title" || field === "body") {
        d[field] = String(val ?? "");
      }
      d.err = "";
    },

    async submitReleaseDialog(s: PanelState, ctx: GestureContext): Promise<void> {
      const d = s.dialog;
      if (!d || d.kind !== "release") return;
      const t = ctx.t;
      if (s.busy) {
        const msg = t("Wait for the current operation to finish.");
        d.err = msg;
        setNote(s, msg, true);
        return;
      }
      const vals = ctx.values;
      const pick = (key: string, fallback: string) => String(vals[key] !== undefined ? vals[key] : fallback || "");
      const check = (key: string, fallback: boolean) => vals[key] !== undefined ? vals[key] === "on" : Boolean(fallback);
      const tag = pick("rel-tag", d.tag).trim();
      const target = pick("rel-target", d.target).trim();
      const title = pick("rel-title", d.title).trim();
      const body = pick("rel-body", d.body);
      const draft = check("rel-draft", d.draft);
      const prerelease = check("rel-prerelease", d.prerelease);
      const generateNotes = check("rel-gen-notes", d.generateNotes);
      d.tag = tag;
      d.target = target;
      d.title = title;
      d.body = body;
      d.draft = draft;
      d.prerelease = prerelease;
      d.generateNotes = generateNotes;
      if (!tag) {
        d.err = t("Enter a tag name.");
        return;
      }
      if (tag.startsWith("-") || /\s/.test(tag)) {
        d.err = t("Tag name cannot start with '-' or contain spaces.");
        return;
      }
      closeDialog(s);
      await runForge(s, ctx, {
        kind: "release-create",
        value: { tag, target, title, body, draft, prerelease, generateNotes },
      }, t("Creating release…"));
    },

    askDeleteRelease(s: PanelState, _ctx: GestureContext, releaseId?: string): void {
      const id = String(releaseId || (s.item?.kind === "release" ? s.item.releaseId : "") || "");
      if (!id) return;
      const it = shownItem(s, "release", id);
      const tag = (it && (it.tag || it.title)) || `#${id}`;
      openDialog(s, {
        kind: "confirm",
        op: "release-delete",
        forge: true,
        releaseId: id,
        variant: "danger",
        titleKey: "Delete release {tag}?",
        titleParams: { tag },
        bodyKey: "This deletes the release on the forge. The Git tag is not removed.",
        actionKey: "Delete",
        busyKey: "Deleting release…",
      });
    },

    async deleteRelease(s: PanelState, ctx: GestureContext, releaseId?: string): Promise<void> {
      const id = String(releaseId || "");
      if (!id) return;
      await runForge(s, ctx, { kind: "release-delete", value: { releaseId: id } }, ctx.t("Deleting release…"), { releaseId: id });
    },
  };

  async function handleForgeJob(s: PanelState, ctx: BlockContext, job: Job): Promise<void> {
    if (job.status !== "completed" && job.status !== "failed") return;
    const meta = runtime.jobs.finish(job.jobId || "");
    const ok = job.status === "completed";
    const result = job.result?.kind === "forge" ? job.result.value : undefined;
    const error = job.error?.message || ctx.t("The forge refused it.");
    if (meta.quiet) {
      const v = meta.viewed;
      if (isViewedJobPayload(v)) {
        viewedDone(s, v.n, v.seqs, ok);
        if (!viewedPending(s)) s.itemForce = true;
      }
      if (!ok) setNote(s, error, true);
    } else if (meta.guide) {
      const g = liveGuide(s, meta.guide, meta.gen);
      if (g && ok) {
        clearNote(s);
        await startGuide(s, ctx, g, lastLines(result?.output || "", 1).trim());
      } else if (g) {
        endGuide(s, g, "error", error);
      }
      lightReload(s, ctx);
      return;
    } else {
      if (ok) {
        setNote(s, lastLines(result?.output || "", 2));
        if (meta.clearComment) s.comment = "";
        switch (meta.op || job.tag) {
          case "pr-create": {
            const url = lastLines(result?.output || "", 1).trim();
            const number = result?.number || Number(/\/pulls?\/(\d+)\/?$/.exec(url)?.[1]);
            if (number > 0) openItem(s, "pr", number);
            s.forgeForce = true;
            break;
          }
          case "issue-create": {
            const url = lastLines(result?.output || "", 1).trim();
            const number = result?.number || Number(/\/issues\/(\d+)\/?$/.exec(url)?.[1]);
            if (number > 0) openItem(s, "issue", number);
            break;
          }
          case "pr-draft":
          case "pr-edit":
            s.forgeForce = true;
            break;
          case "pr-checkout":
            s.fingerprint = "";
            s.forgeForce = true;
            ephemeralOf(s).historyStale = true;
            break;
          case "pr-merge":
          case "stack-merge":
          case "pr-base":
            s.forgeForce = true;
            ephemeralOf(s).stackPrs = null;
            break;
          case "release-delete": {
            const deletedId = meta.releaseId || "";
            if (s.item?.kind === "release" && (!deletedId || s.item.releaseId === deletedId)) {
              closeItem(s);
            }
            if (deletedId) {
              const kept = keptItems(s);
              const idx = kept.findIndex((x) => x.kind === "release" && x.releaseId === deletedId);
              if (idx >= 0) kept.splice(idx, 1);
            }
            break;
          }
        }
      } else {
        setNote(s, error, true);
      }
      s.listForce = true;
      s.itemForce = true;
    }
    ctx.reload();
  }

  function openCommand(ctx: GestureContext, arg: string): void {
    if (ctx.scope !== "folder") return;
    runtime.pendingOpens.set(ctx.scopeKey, { arg, at: Date.now() });
    mako.blocks.reload("panel", ctx.scopeKey);
  }

  // startGuide asks an agent for the guide of pull request g.pr, at commit
  // head, fetched: the pull request read again and its change read whole,
  // each of head, and the agent run in a checkout of head, in the folder
  // the head was fetched in.
  async function startGuide(
    s: PanelState,
    ctx: BlockContext,
    g: ReviewGuideState,
    head: string,
  ): Promise<void> {
    const scopeKey = ctx.scopeKey;
    const t = ctx.t;
    const live = () => liveGuide(s, g.pr, g.gen) === g;
    const fail = (why: string) => {
      if (!live()) return;
      endGuide(s, g, "error", why);
      ctx.reload();
    };
    if (!/^[0-9a-f]{7,64}$/.test(head)) return fail(t("The forge did not say the pull request's head."));
    const moved = t("The pull request got new commits as its guide was starting: write it again.");
    g.status = "asking";
    g.head = head;
    let d: ForgeServiceViewResponse;
    let diff = "";
    let truncated = false;
    try {
      // The files, the diff and the checkout all of head.
      d = await ctx.forge.view({ kind: "pr", number: g.pr });
      if (!d || !d.item || d.item.headOid !== head) return fail(moved);
      const res = await ctx.forge.diff({ number: g.pr, max: 512 * 1024 });
      diff = String((res && res.diff) || "");
      truncated = Boolean(res && res.truncated);
      const after = await ctx.forge.view({ kind: "pr", number: g.pr, noFiles: true });
      if (!after || !after.item || after.item.headOid !== head) return fail(moved);
    } catch (err) {
      return fail(errMsg(err));
    }
    if (!live()) return;
    g.files = (d.files || []).map((f) => String(f.path || ""));
    const agents = (await listAvailableAgents(ctx)).filter((a: AgentProfile) => a.askable !== false);
    const chosen = selectFallbackAgent(agents, "");
    if (!chosen) return fail(t("No agent on this node may be asked for a review guide."));
    g.agent = chosen.label || chosen.agent;
    // In the folder itself, whose repository has head: never in another
    // folder of the project, which may be another repository.
    let res;
    try {
      res = await ctx.agents.ask({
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
    const requestId = res.jobId;
    if (!requestId) return fail("Missing review guide job ID");
    if (!live()) {
      // Cancelled as it was being asked.
      if (requestId) mako.jobs.cancel(requestId).catch(() => {});
      return;
    }
    g.requestId = requestId;
    g.asked = true;
    ctx.reload();
  }

  function guideTag(job: Job): GuideTag | null {
    try {
      const tag: Partial<GuideTag> | null = JSON.parse(job.tag || "");
      if (!tag || typeof tag.guide !== "number" || tag.guide <= 0 || typeof tag.gen !== "number"
          || typeof tag.scope !== "string" || typeof tag.head !== "string") return null;
      return { guide: tag.guide, gen: tag.gen, scope: tag.scope, head: tag.head };
    } catch {
      return null;
    }
  }

  async function handleGuideJob(job: Job, s?: PanelState, ctx?: BlockContext): Promise<void> {
    const tag = guideTag(job);
    if (!tag) return;
    const g = liveGuide(s, tag.guide, tag.gen);
    if (s && (!g || (g.requestId && g.requestId !== job.jobId))) return;
    if (job.status === "running") {
      if (g) g.asked = false;
    } else if (job.status === "failed") {
      if (s && g) {
        const canceled = job.error?.code === "canceled";
        endGuide(s, g, canceled ? (g.rec ? "done" : "") : "error", canceled ? "" : job.error?.message || "");
      }
    } else if (job.result?.kind === "agent-ask") {
      const guide = readGuide(job.result.value.output, g?.files || null);
      if (guide) {
        const rec = { head: tag.head, at: Date.now(), agent: g?.agent || "", guide };
        await saveGuide(null, mako, tag.scope, tag.guide, rec);
        if (s && g) {
          g.rec = rec;
          endGuide(s, g, "done", "");
        }
      } else if (s && g) {
        endGuide(s, g, "error", translator(mako, s)("The agent's answer was not a guide."));
      }
    }
    ctx?.reload();
  }

  return { on, handleForgeJob, openCommand, handleGuideJob };
}
