// The forge's side of the source control panel: the repository's pull
// requests, issues and Actions runs on GitHub, Forgejo or Gitea, listed, and
// one of them shown in full, to read, comment on, review, check out, run
// again, or hand to an agent. What the window asks the panel to show comes
// through the hidden open command.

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
export const VIEWS = ["changes", "history", "issues", "prs", "actions"];
export const FORGE_KINDS = { prs: "pr", issues: "issue", actions: "run" };
const KIND_VIEWS = { pr: "prs", issue: "issues", run: "actions" };
export const FILTERS = ["open", "closed", "all"];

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
const forgeSeenByScope = new Map();
const pending = new Map();

export function forgeShown(scopeKey, now = Date.now()) {
  for (const [key, at] of forgeSeenByScope) {
    if (now - at >= FORGE_SEEN_MS) forgeSeenByScope.delete(key);
  }
  if (scopeKey !== undefined) {
    return forgeSeenByScope.has(String(scopeKey));
  }
  return forgeSeenByScope.size > 0;
}

function callForge(ctx, mako, method, req) {
  if (ctx && ctx.forge && typeof ctx.forge[method] === "function") {
    return ctx.forge[method](req || {});
  }
  return mako.forge[method]({ target: { scope: ctx ? ctx.scopeKey : "" }, ...(req || {}) });
}

function errMsg(err) {
  return err && err.message ? String(err.message) : String(err || "");
}

// forgeLabel names a forge as its users do.
export function forgeLabel(forge) {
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
export function forgeIcon(forge) {
  return !forge || forge === "github" ? "github" : "git-merge";
}

// hasForge says the panel's repository is on a forge, or may be: its tabs
// show until the branch's status says there is none.
export function hasForge(s) {
  return Boolean(s.forgeName) || !s.forgeChecked;
}

// navOptions are the panel's tabs, each its view, its label, and the count
// beside it: the changes' is how many files changed.
export function navOptions(s, t) {
  const files = (s.status && s.status.files) || [];
  const labels = {
    changes: t("Changes (tab)"),
    history: t("History"),
    prs: t("PRs"),
    issues: t("Issues"),
    actions: t("Actions"),
  };
  const counts = { changes: files.length > 0 ? String(files.length) : "" };
  const forge = hasForge(s);
  return VIEWS.filter((v) => forge || !FORGE_KINDS[v]).map((v) => ({ view: v, label: labels[v], count: counts[v] || "" }));
}

// itemNumber reads a number the forge or an argument gives: a whole number
// at least 0, or -1.
function itemNumber(v) {
  const n = Number(v);
  return Number.isFinite(n) && n >= 0 && n === Math.trunc(n) ? n : -1;
}

function itemOf(fields) {
  return unsaved({ ...fields }, { kind: fields.kind, number: fields.number, detail: null, err: "", at: 0 });
}

// keptItems are the items a panel read in full, newest last, kept with the
// panel's state but not saved with it.
function keptItems(s) {
  if (!s.keptItems || !Array.isArray(s.keptItems.list)) s.keptItems = unsaved({ list: [] }, undefined);
  return s.keptItems.list;
}

function keepItem(s, it) {
  if (!it.detail || it.err || it.number <= 0) return;
  const list = keptItems(s);
  const i = list.findIndex((x) => x.kind === it.kind && x.number === it.number);
  if (i >= 0) list.splice(i, 1);
  list.push({ kind: it.kind, number: it.number, detail: it.detail, at: it.at });
  if (list.length > ITEMS_KEPT) list.splice(0, list.length - ITEMS_KEPT);
}

export function openItem(s, kind, number) {
  const n = itemNumber(number);
  if (!FORGE_KINDS[KIND_VIEWS[kind]] || n < 0) return;
  s.view = KIND_VIEWS[kind];
  if (!s.item || s.item.kind !== kind || s.item.number !== n) {
    // One read before shows at once, read again as it goes stale.
    const kept = n > 0 ? keptItems(s).find((x) => x.kind === kind && x.number === n) : null;
    s.item = itemOf(kept
      ? { kind, number: n, detail: kept.detail, err: "", at: kept.at }
      : { kind, number: n, detail: null, err: "", at: 0 });
    s.comment = "";
    s.descOpen = null;
    s.allPrFiles = false;
  }
}

export function closeItem(s) {
  s.item = null;
  s.comment = "";
}

export function openPrDialog(s) {
  openDialog(s, { kind: "pr", title: "", body: "", base: "", draft: false, err: "" });
}

// applyOpen shows what the open command's argument names.
export function applyOpen(s, arg) {
  const raw = String(arg || "").trim();
  const [what, rest] = raw.includes(":") ? [raw.slice(0, raw.indexOf(":")), raw.slice(raw.indexOf(":") + 1)] : [raw, ""];
  switch (what) {
    case "view":
      if (VIEWS.includes(rest)) {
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
          s.commitAllFiles = false;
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
export function queueOpen(scopeKey, arg) {
  pending.set(String(scopeKey || ""), { arg: String(arg || ""), at: Date.now() });
}

// loadForge reads what the panel's view shows of the forge as it goes
// stale. A click's load (click) reads only what it has not read yet, or
// read long ago, and leaves the rest to the next timed load.
export async function loadForge(s, ctx, mako, click) {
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
    await loadList(s, ctx, mako, "run", true, click);
    return;
  }
  if (!kind) {
    forgeSeenByScope.delete(key);
    return;
  }
  forgeSeenByScope.set(key, Date.now());
  if (s.item && s.item.kind === kind) {
    await loadItem(s, ctx, mako, click);
    if (kind === "pr") {
      // The stack it is one of is told from the open pull requests.
      await loadStackPrs(s, ctx, mako, click);
      await loadPrGuide(s, ctx, mako);
    }
  } else {
    if (s.item) s.item = null;
    await loadList(s, ctx, mako, kind, false, click);
  }
}

async function loadList(s, ctx, mako, kind, quiet, click) {
  const filter = kind === "run" ? "all" : (s.filters && s.filters[kind]) || "open";
  if (!s.lists || typeof s.lists !== "object") s.lists = {};
  const cur = s.lists[kind];
  const age = cur && cur.filter === filter ? Date.now() - cur.at : Infinity;
  // What another view shows beside its own is read as seldom as it keeps.
  if (age < (quiet ? QUIET_TTL_MS : LIST_TTL_MS) && (quiet || !s.listForce)) return;
  if (click && age < CLICK_STALE_MS && (quiet || !s.listForce)) return;
  if (!quiet) s.listForce = false;
  const at = Date.now();
  try {
    const res = await callForge(ctx, mako, "list", { kind, state: filter, max: kind === "run" ? 40 : 50 });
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
async function loadStackPrs(s, ctx, mako, click) {
  const shown = s.lists && s.lists.pr;
  if (shown && shown.filter === "open" && !shown.err && Date.now() - shown.at < QUIET_TTL_MS) return;
  const cur = s.stackPrs;
  const age = cur ? Date.now() - Math.max(cur.at || 0, cur.triedAt || 0) : Infinity;
  if (age < QUIET_TTL_MS || (click && cur)) return;
  try {
    await readStackPrs(s, ctx, mako);
  } catch {
    // Read when it was, tried again only as seldom.
    s.stackPrs = unsaved({ items: cur ? cur.items : [], at: cur ? cur.at : 0, full: Boolean(cur && cur.full), triedAt: Date.now() }, undefined);
  }
}

// STACK_LIST_MAX is how many open pull requests a stack is told among: a
// list as long may have left out a part of one.
const STACK_LIST_MAX = 100;

async function readStackPrs(s, ctx, mako) {
  const res = await callForge(ctx, mako, "list", { kind: "pr", state: "open", max: STACK_LIST_MAX });
  const items = (res && Array.isArray(res.items)) ? res.items : [];
  s.stackPrs = unsaved({ items, at: Date.now(), full: items.length >= STACK_LIST_MAX }, undefined);
  return s.stackPrs;
}

// openPrs are the open pull requests the panel read last: the list shown
// of them, or the one read beside it, whichever is newer.
export function openPrs(s) {
  const shown = s.lists && s.lists.pr;
  const a = shown && shown.filter === "open" && !shown.err && Array.isArray(shown.items) ? shown : null;
  const b = s.stackPrs && Array.isArray(s.stackPrs.items) ? s.stackPrs : null;
  if (a && (!b || (Number(a.at) || 0) >= (Number(b.at) || 0))) return a.items;
  return b ? b.items : [];
}

// prStack is the stack of the pull request shown, null for none.
export function prStack(s) {
  const d = s.item && s.item.kind === "pr" && s.item.detail;
  if (!d || !d.item) return null;
  return stackOf(openPrs(s), d.item);
}

// loadPrGuide reads the review guide kept of the pull request shown, once.
async function loadPrGuide(s, ctx, mako) {
  const n = s.item && s.item.number;
  if (!(n > 0) || (s.guide && s.guide.pr === n)) return;
  // One being written still, which the panel went away from and back.
  const run = s.guideRuns && s.guideRuns[n];
  if (run) {
    s.guide = run;
    return;
  }
  const rec = await loadGuide(ctx, mako, (ctx && ctx.scopeKey) || "", n);
  if (s.item && s.item.number === n && !(s.guide && s.guide.pr === n)) {
    s.guide = unsaved({ pr: n, status: rec ? "done" : "", rec, err: "" }, undefined);
  }
}

async function loadItem(s, ctx, mako, click) {
  const it = s.item;
  const age = it.detail ? Date.now() - it.at : Infinity;
  if (age < ITEM_TTL_MS && !s.itemForce) return;
  if (click && age < CLICK_STALE_MS && !s.itemForce) return;
  s.itemForce = false;
  const at = Date.now();
  try {
    const res = await callForge(ctx, mako, "view", { kind: it.kind, number: it.number });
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

function where(c) {
  if (!c.path) return "";
  return c.line > 0 ? `${c.path}:${c.line}` : c.path;
}

// reviewPrompt asks an agent to address a pull request's review: its
// reviews' bodies and its comments on lines, the conversation left out.
export function reviewPrompt(detail) {
  const it = (detail && detail.item) || {};
  const lines = [`Address the review of pull request #${it.number}: ${it.title || ""}`, it.url || ""];
  for (const c of (detail && detail.comments) || []) {
    if (!c.path && !c.review) continue;
    lines.push(`- ${where(c) || c.review} (${c.author}): ${String(c.body || "").trim()}`);
  }
  return fitPrompt(lines.join("\n").trim());
}

// issuePrompt asks an agent to resolve an issue.
export function issuePrompt(detail) {
  const it = (detail && detail.item) || {};
  return fitPrompt(`Resolve issue #${it.number}: ${it.title || ""}\n${it.url || ""}\n\n${(detail && detail.body) || ""}`.trim());
}

// conflictPrompt asks an agent to resolve a conflicted file.
export function conflictPrompt(path, operation) {
  const op = operation || "merge";
  return `Resolve the ${op} conflict in ${path}: keep what both sides meant, remove the conflict markers, and run the tests. Do not continue or abort the ${op} yourself.`;
}

// logsPrompt asks an agent to fix a failed run, its failed steps' logs
// given.
export function logsPrompt(run, logs) {
  const head = `The ${run.workflow || "CI"} run on ${run.head || "the branch"} failed: ${run.url || ""}\nFix what failed. The failed steps' logs end:\n\`\`\`\n`;
  const tail = "\n```";
  // The logs keep their end, where the failure is.
  const room = MAX_PROMPT_BYTES - utf8Length(head) - utf8Length(tail);
  return head + tailUtf8(logs, Math.max(room, 0)) + tail;
}

// Handlers -------------------------------------------------------------------

function sendIntent(ctx, mako, uiMethod, cmdId, arg) {
  if (ctx && ctx.ui && typeof ctx.ui[uiMethod] === "function") {
    return ctx.ui[uiMethod](arg);
  }
  const encoded = typeof arg === "string" ? arg : JSON.stringify(arg || {});
  return mako.commands.runCommand({ id: cmdId, arg: encoded });
}

function findListItem(s, kind, number) {
  const list = s.lists && s.lists[kind];
  const n = Number(number);
  return ((list && list.items) || []).find((it) => Number(it.number) === n) || null;
}

function shownItem(s, kind, number) {
  const n = Number(number);
  if (s.item && s.item.kind === kind && s.item.detail && s.item.detail.item && Number(s.item.detail.item.number) === n) {
    return s.item.detail.item;
  }
  return findListItem(s, kind, n);
}

export function createForgeActions(mako, getCtx) {
  // What the forge's tabs show is read without the work tree again.
  function reload(s) {
    lightReload(s, mako);
  }

  async function runForge(s, req, label, meta = {}) {
    if (s.busy) return;
    const ctx = getCtx();
    rememberLocale(s, ctx);
    setBusy(s, label);
    clearNote(s);
    try {
      const res = await callForge(ctx, mako, "run", req);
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
  async function runForgeQuiet(s, req, meta = {}) {
    try {
      const ctx = getCtx();
      rememberLocale(s, ctx);
      const res = await callForge(ctx, mako, "run", req);
      const job = res && res.job ? String(res.job) : "";
      const jobs = ensureJobs(s);
      if (job) jobs[job] = { op: req.op, forge: true, quiet: true, ...meta };
      return true;
    } catch (err) {
      setNote(s, errMsg(err), true);
      return false;
    }
  }

  function prDetail(s) {
    const d = s.item && s.item.kind === "pr" && s.item.detail;
    return d && d.item && Number(d.item.number) > 0 ? d : null;
  }

  // stackToMove reads the open pull requests again and is the stack of the
  // one shown among them as they are now, before what moves it; null,
  // saying why, when it cannot tell the whole stack.
  async function stackToMove(s) {
    const d = prDetail(s);
    if (!d) return null;
    const ctx = getCtx();
    rememberLocale(s, ctx);
    const t = ctx.t;
    let read;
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
  function endGuide(s, g, status, err) {
    g.status = status;
    g.err = err;
    g.requestId = "";
    if (s.guideRuns && s.guideRuns[g.pr] === g) delete s.guideRuns[g.pr];
  }

  // liveGuide is the guide run of pull request n that gen started, while it
  // has not ended: null for one ended, or another's.
  function liveGuide(s, n, gen) {
    const g = s && s.guideRuns && s.guideRuns[n];
    return g && g.gen === gen ? g : null;
  }

  const on = {
    setView(s, label) {
      const opt = navOptions(s, getCtx().t).find((o) => o.label === String(label || ""));
      if (!opt || opt.view === s.view) return;
      s.view = opt.view;
      s.item = null;
      s.comment = "";
      // The changes are read already; another tab's list is read as it
      // goes stale, shown meanwhile as it was.
      if (opt.view !== "changes") reload(s);
    },

    openItem(s, kind, number) {
      openItem(s, String(kind || ""), number);
      reload(s);
    },

    closeItem(s) {
      closeItem(s);
      reload(s);
    },

    refreshForge(s) {
      s.listForce = true;
      s.itemForce = true;
      s.forgeForce = true;
      // The branch's status is read with the work tree's: a full load.
      mako.blocks.reload("panel");
    },

    setFilter(s, kind, filter) {
      if (!FILTERS.includes(filter) || (kind !== "pr" && kind !== "issue")) return;
      if (!s.filters || typeof s.filters !== "object") s.filters = { pr: "open", issue: "open" };
      s.filters[kind] = filter;
      s.listForce = true;
      reload(s);
    },

    async openUrl(_s, url) {
      const u = String(url || "");
      if (!/^https?:\/\//.test(u)) return;
      await sendIntent(getCtx(), mako, "openUrl", "mako.openUrl", u);
    },

    async copyLink(_s, url) {
      if (!url) return;
      await sendIntent(getCtx(), mako, "copy", "mako.copyText", String(url));
    },

    // Opens a pull request's or run's URL, found by its number, from a row's
    // context menu.
    async openItemOnForge(s, kind, number) {
      const it = shownItem(s, String(kind || ""), number);
      if (it && it.url) await on.openUrl(s, it.url);
    },

    async copyItemLink(s, kind, number) {
      const it = shownItem(s, String(kind || ""), number);
      if (it && it.url) await on.copyLink(s, it.url);
    },

    async openPrFile(s, path) {
      const d = s.item && s.item.kind === "pr" && s.item.detail;
      const it = d && d.item;
      const f = ((d && d.files) || []).find((x) => x.path === path);
      if (!it || !f || !it.headOid) return;
      const ctx = getCtx();
      const repo = (s.status && s.status.root) || ctx.folder || "";
      await sendIntent(ctx, mako, "openDiff", "mako.openDiff", {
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

    async checkoutPr(s, number) {
      const n = itemNumber(number);
      if (n <= 0) return;
      await runForge(s, { op: "pr_checkout", number: n }, getCtx().t("Checking out…"));
    },

    async newPrSession(s, number) {
      const it = shownItem(s, "pr", number);
      if (!it) return;
      await sendIntent(getCtx(), mako, "newSession", "mako.newSession", {
        worktree: true,
        branch: `pr-${it.number}`,
        base: it.base || "",
        pull: Number(it.number) || 0,
      });
    },

    async sendReview(s) {
      const d = s.item && s.item.kind === "pr" && s.item.detail;
      if (!d || !d.item) return;
      await sendIntent(getCtx(), mako, "draftMessage", "mako.draftMessage", reviewPrompt(d));
    },

    async startOnIssue(s) {
      const d = s.item && s.item.kind === "issue" && s.item.detail;
      if (!d || !d.item) return;
      await sendIntent(getCtx(), mako, "newSession", "mako.newSession", { prompt: issuePrompt(d) });
    },

    async resolveConflict(s, path) {
      if (!path) return;
      const op = (s.status && s.status.operation) || "merge";
      await sendIntent(getCtx(), mako, "draftMessage", "mako.draftMessage", conflictPrompt(String(path), op));
    },

    showAllPrFiles(s) {
      s.allPrFiles = true;
    },

    // Viewed files ------------------------------------------------------

    toggleViewedFiles(s, open) {
      s.viewedOpen = Boolean(open);
    },

    async toggleViewed(s, path, val) {
      const d = prDetail(s);
      if (!d) return;
      const n = Number(d.item.number);
      const f = (d.files || []).find((x) => x.path === path);
      if (!f) return;
      const viewed = val === "on" || val === true || val === "true";
      const seqs = markViewed(s, n, [path], viewed);
      const ok = await runForgeQuiet(s, { op: viewed ? "file_viewed" : "file_unviewed", number: n, paths: [path] }, { viewed: { n, seqs } });
      if (!ok) viewedDone(s, n, seqs, false);
    },

    async markAllViewed(s) {
      const d = prDetail(s);
      if (!d) return;
      const n = Number(d.item.number);
      const paths = (d.files || []).filter((f) => !isViewed(s, n, f)).map((f) => f.path).slice(0, 300);
      if (paths.length === 0) return;
      const seqs = markViewed(s, n, paths, true);
      const ok = await runForgeQuiet(s, { op: "file_viewed", number: n, paths }, { viewed: { n, seqs } });
      if (!ok) viewedDone(s, n, seqs, false);
    },

    // Stacks -----------------------------------------------------------

    async askRestack(s, push) {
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
        branches: st.prs.map((p) => p.head),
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
    async askMerge(s, whole) {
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

    setMergeMethod(s, label) {
      if (!s.dialog || s.dialog.kind !== "merge" || s.dialog.numbers.length > 1) return;
      const t = getCtx().t;
      const m = { [t("Merge commit")]: "merge", [t("Squash")]: "squash", [t("Rebase")]: "rebase" }[String(label || "")];
      if (m) s.dialog.method = m;
    },

    async submitMerge(s) {
      if (!s.dialog || s.dialog.kind !== "merge") return;
      const d = s.dialog;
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
        const req = { op: "pr_merge", number: d.numbers[0], method: d.method };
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
    async reviewGuide(s) {
      const d = prDetail(s);
      if (!d || s.busy) return;
      const ctx = getCtx();
      const t = ctx.t;
      const n = Number(d.item.number);
      if (!ctx.projectId) {
        setNote(s, t("Add this folder to a project to have an agent write a review guide."), true);
        return;
      }
      if (!s.guideRuns || typeof s.guideRuns !== "object") s.guideRuns = unsaved({}, undefined);
      if (s.guideRuns[n]) return; // being written already
      const prev = s.guide && s.guide.pr === n ? s.guide.rec : null;
      const gen = (Number(s.guideGen) || 0) + 1;
      s.guideGen = gen;
      const g = unsaved({
        pr: n, gen, status: "fetching", rec: prev, err: "", requestId: "",
        project: ctx.projectId, root: ctx.folder || "", scopeKey: ctx.scopeKey || "",
      }, undefined);
      s.guide = g;
      s.guideRuns[n] = g;
      s.guideOpen = {};
      await runForge(s, { op: "pr_fetch", number: n }, t("Fetching the pull request…"), { guide: n, gen });
      const waiting = Object.values(s.jobs || {}).some((j) => j && j.guide === n && j.gen === gen);
      if (!waiting && g.status === "fetching") endGuide(s, g, "error", (s.note && s.note.text) || "");
    },

    // cancelGuide stops the guide being written of the pull request shown:
    // at once in the panel, whatever of it comes back after dropped.
    async cancelGuide(s) {
      const g = s.guide;
      if (!g || !s.guideRuns || s.guideRuns[g.pr] !== g) return;
      const requestId = g.requestId;
      endGuide(s, g, g.rec ? "done" : "", "");
      if (!requestId) return;
      try {
        await mako.agents.cancelAsk({ requestId });
      } catch {
        // Gone already.
      }
    },

    toggleGuideSection(s, i, open) {
      if (!s.guideOpen || typeof s.guideOpen !== "object") s.guideOpen = {};
      s.guideOpen[String(i)] = Boolean(open);
    },

    async askAboutSection(s, i) {
      const d = prDetail(s);
      const g = s.guide && s.guide.rec && s.guide.rec.guide;
      const sec = g && g.sections[Number(i)];
      if (!d || !sec) return;
      await sendIntent(getCtx(), mako, "draftMessage", "mako.draftMessage", sectionPrompt(d, sec));
    },

    async startOnIssueRow(s, number) {
      const it = shownItem(s, "issue", number);
      if (!it) return;
      await sendIntent(getCtx(), mako, "newSession", "mako.newSession", { prompt: issuePrompt({ item: it, body: "" }) });
    },

    toggleDesc(s, open) {
      s.descOpen = Boolean(open);
    },

    setComment(s, val) {
      s.comment = String(val ?? "");
    },

    async comment(s, submitted) {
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

    async review(s, verdict) {
      const it = s.item;
      if (!it || it.kind !== "pr" || !(it.number > 0)) return;
      if (!["approve", "request_changes", "comment"].includes(verdict)) return;
      const vals = mako.blocks.values("panel") || {};
      const body = String((vals["forge-comment"] !== undefined ? vals["forge-comment"] : s.comment) || "");
      s.comment = body;
      if (verdict !== "approve" && !body.trim()) {
        setNote(s, getCtx().t("Write a comment first."), true);
        return;
      }
      await runForge(s, { op: "review", number: it.number, review: verdict, body }, getCtx().t("Reviewing…"), { clearComment: true });
    },

    // From a run's context menu, its ID comes last.
    async rerunFromMenu(s, failed, number) {
      await on.rerunRun(s, number, failed);
    },

    async rerunRun(s, number, failed) {
      const n = itemNumber(number);
      if (n <= 0) return;
      await runForge(s, { op: "run_rerun", number: n, failed: Boolean(failed) }, getCtx().t("Starting the run again…"));
    },

    async cancelRun(s, number) {
      const n = itemNumber(number);
      if (n <= 0) return;
      await runForge(s, { op: "run_cancel", number: n }, getCtx().t("Cancelling…"));
    },

    async sendFailedLogs(s, number) {
      const n = itemNumber(number);
      if (n <= 0 || s.busy) return;
      const ctx = getCtx();
      const run = shownItem(s, "run", n) || { number: n };
      setBusy(s, ctx.t("Reading the logs…"));
      clearNote(s);
      let res;
      try {
        res = await callForge(ctx, mako, "failedLogs", { runId: n });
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
      await sendIntent(ctx, mako, "draftMessage", "mako.draftMessage", logsPrompt({
        workflow: (res && res.workflow) || run.workflow,
        head: (res && res.head) || run.head,
        url: (res && res.url) || run.url,
      }, logs));
    },

    askCreatePR(s) {
      openPrDialog(s);
    },

    setPrDialogField(s, field, val) {
      if (!s.dialog || s.dialog.kind !== "pr") return;
      if (field === "draft") {
        s.dialog.draft = val === "on" || val === true || val === "true";
      } else if (field === "title" || field === "body" || field === "base") {
        s.dialog[field] = String(val ?? "");
      }
    },

    async submitPrDialog(s) {
      if (!s.dialog || s.dialog.kind !== "pr") return;
      const d = s.dialog;
      const t = getCtx().t;
      if (s.busy) {
        const msg = t("Wait for the current operation to finish.");
        d.err = msg;
        setNote(s, msg, true);
        return;
      }
      const vals = mako.blocks.values("panel") || {};
      const pick = (key, fallback) => String(vals[key] !== undefined ? vals[key] : fallback || "");
      const req = {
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
  async function handleForgeDone(ev) {
    const scopeKey = (ev && ev.scopeKey) || "";
    const s = mako.blocks.state("panel", scopeKey);
    if (!s) return;
    if (scopeKey) s.scopeKey = scopeKey;
    const t = translator(mako, s);
    const job = ev && ev.job ? String(ev.job) : "";
    const meta = (job && s.jobs && s.jobs[job]) || {};
    if (job && s.jobs) delete s.jobs[job];
    settleBusy(s);
    if (meta.quiet) {
      // A file marked viewed shows so already; only a refusal is told.
      // Once none is on its way, what the forge has is read again.
      const v = meta.viewed;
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
        s.stackPrs = null;
      }
    }
    s.listForce = true;
    s.itemForce = true;
    mako.blocks.reload("panel", scopeKey);
  }

  // open is the hidden command the window runs to show something of the
  // folder's forge in its panel.
  function openCommand(ctx, arg) {
    const scopeKey = (ctx && ctx.scopeKey) || "";
    if (!scopeKey.startsWith("folder:")) return;
    // Shown at once by a panel already loaded, and again by the panel's
    // next load, which a panel only now opening may restore its state for.
    const s = mako.blocks.state("panel", scopeKey);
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
  async function startGuide(s, scopeKey, g, head) {
    const t = translator(mako, s);
    const live = () => liveGuide(s, g.pr, g.gen) === g;
    const fail = (why) => {
      if (!live()) return;
      endGuide(s, g, "error", why);
      mako.blocks.reload("panel", scopeKey);
    };
    if (!/^[0-9a-f]{7,64}$/.test(head)) return fail(t("The forge did not say the pull request's head."));
    const moved = t("The pull request got new commits as its guide was starting: write it again.");
    const at = { scopeKey };
    g.status = "asking";
    g.head = head;
    let d;
    let diff = "";
    let truncated = false;
    try {
      // The files, the diff and the checkout all of head.
      d = await callForge(at, mako, "view", { kind: "pr", number: g.pr });
      if (!d || !d.item || d.item.headOid !== head) return fail(moved);
      const res = await mako.forge.diff({ target: { scope: scopeKey }, number: g.pr, max: 512 * 1024 });
      diff = String((res && res.diff) || "");
      truncated = Boolean(res && res.truncated);
      const after = await callForge(at, mako, "view", { kind: "pr", number: g.pr, noFiles: true });
      if (!after || !after.item || after.item.headOid !== head) return fail(moved);
    } catch (err) {
      return fail(errMsg(err));
    }
    if (!live()) return;
    g.files = (d.files || []).map((f) => String(f.path || ""));
    const agents = (await listAvailableAgents(mako)).filter((a) => a.askable !== false);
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

  function guideTag(ev) {
    try {
      const tag = JSON.parse((ev && ev.tag) || "");
      return tag && Number(tag.guide) > 0 ? tag : null;
    } catch {
      return null;
    }
  }

  // guideOfEvent is the live guide run an agent's event is of, null for one
  // ended or superseded; and the panel's state, null when the folder's
  // panel has none.
  function guideOfEvent(ev, tag) {
    const s = mako.blocks.state("panel", tag.scope);
    let g = s ? liveGuide(s, tag.guide, tag.gen) : null;
    if (g && g.requestId && ev && ev.requestId && g.requestId !== ev.requestId) g = null;
    return { s, g };
  }

  // handleAgentAnswered takes a guide an agent wrote, kept with the folder
  // whether or not its panel still shows the pull request, unless the run
  // was cancelled or another started since.
  async function handleAgentAnswered(ev) {
    const tag = guideTag(ev);
    if (!tag) return false;
    const { s, g } = guideOfEvent(ev, tag);
    if (s && !g) return true;
    const guide = readGuide(ev.output, g && Array.isArray(g.files) ? g.files : null);
    const t = translator(mako, s);
    if (!guide) {
      if (g) {
        endGuide(s, g, "error", t("The agent's answer was not a guide."));
        mako.blocks.reload("panel", tag.scope);
      }
      return true;
    }
    const rec = { head: tag.head, at: Date.now(), agent: (g && g.agent) || "", guide };
    await saveGuide(null, mako, tag.scope, tag.guide, rec);
    if (g) {
      g.rec = rec;
      endGuide(s, g, "done", "");
      mako.blocks.reload("panel", tag.scope);
    }
    return true;
  }

  function handleAgentAskFailed(ev) {
    const tag = guideTag(ev);
    if (!tag) return false;
    const { s, g } = guideOfEvent(ev, tag);
    if (g) {
      const canceled = ev.code === "canceled";
      endGuide(s, g, canceled ? (g.rec ? "done" : "") : "error", canceled ? "" : String(ev.error || ev.code || ""));
      mako.blocks.reload("panel", tag.scope);
    }
    return true;
  }

  function handleAgentAskStarted(ev) {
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
export function stateLook(it, t) {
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
export function checksLook(checks, t) {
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
export function checkLook(c, t) {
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

export function isFailedRun(it) {
  return it && it.state === "completed" && !["success", "skipped", "cancelled", "neutral"].includes(it.checks);
}

// commitChecks is how the runs of each commit went, by its hash: what the
// history marks its commits with. A commit with a run still under way is
// pending, one with a failed run failed, and any other passed.
export function commitChecks(s, t) {
  const out = new Map();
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
export function runGroups(items) {
  const groups = [];
  const byHead = new Map();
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

export function clip(text, max) {
  return truncateRunes(String(text || ""), max);
}

export function clipBody(text) {
  return clip(text, MAX_BODY_RUNES);
}

export function clipComment(text) {
  return clip(text, MAX_COMMENT_RUNES);
}

export { shortHash };
