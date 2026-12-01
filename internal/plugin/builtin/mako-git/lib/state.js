// Per-folder-instance state and pure helpers for mako-git.

export function initialState() {
  return {
    status: null,
    statusErr: "",
    root: "",
    base: "",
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
export function unsaved(obj, saved) {
  if (obj && typeof obj === "object") {
    Object.defineProperty(obj, "toJSON", { value: () => saved, enumerable: false, configurable: true });
  }
  return obj;
}

function serializeViewed(v) {
  if (!v || typeof v !== "object" || !v.marks || typeof v.marks !== "object") return undefined;
  const marks = {};
  let count = 0;
  for (const [p, m] of Object.entries(v.marks)) {
    if (m && typeof m === "object" && Number(m.doneAt) > 0) {
      marks[p] = m;
      count++;
    }
  }
  if (count === 0) return undefined;
  return { pr: v.pr, marks, seq: Number(v.seq) || 0 };
}

// attachStateSerializer ensures save() (JSON.stringify(state)) never persists
// ephemeral in-flight state (busy spinner, active jobs, open dialogs, or
// unacknowledged viewed-file marks) across sleep()/reload().
export function attachStateSerializer(s) {
  if (!s || typeof s !== "object") return s;
  if (typeof s.toJSON === "function") return s;
  Object.defineProperty(s, "toJSON", {
    enumerable: false,
    configurable: true,
    value() {
      const out = {};
      for (const [k, v] of Object.entries(this)) {
        if (k === "busy") {
          out.busy = "";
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

export function rememberLocale(s, ctx) {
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

export function translator(mako, s, fallbackCtx) {
  const locale = (s && s.locale) || (fallbackCtx && fallbackCtx.locale) || "en";
  if (mako && mako.i18n && typeof mako.i18n.t === "function") {
    return (key, params) => mako.i18n.t(key, params, locale);
  }
  if (fallbackCtx && typeof fallbackCtx.t === "function") {
    return fallbackCtx.t;
  }
  return (key) => String(key ?? "");
}

export function isRepo(s) {
  return Boolean(s && s.status && s.status.root && !s.status.notRepo);
}

export function folderName(path) {
  const p = String(path || "").replace(/[/\\]+$/, "");
  if (!p) return "";
  const idx = Math.max(p.lastIndexOf("/"), p.lastIndexOf("\\"));
  return idx >= 0 ? p.slice(idx + 1) : p;
}

export function joinRepoPath(root, rel) {
  const base = String(root || "").replace(/[/\\]+$/, "");
  const child = String(rel || "").replace(/^[/\\]+/, "");
  if (!base) return child;
  if (!child) return base;
  return `${base}/${child}`;
}

export function openDialog(s, dlg) {
  attachStateSerializer(s);
  s.dialog = dlg ? unsaved(dlg, null) : null;
}

export function closeDialog(s) {
  if (s.dialog && s.dialog.kind === "auth") {
    s.dialog.username = "";
  }
  s.dialog = null;
}

export function setBusy(s, label) {
  attachStateSerializer(s);
  s.busy = String(label || "");
}

export function ensureJobs(s) {
  attachStateSerializer(s);
  if (!s.jobs || typeof s.jobs !== "object") {
    s.jobs = unsaved({}, {});
  } else if (typeof s.jobs.toJSON !== "function") {
    unsaved(s.jobs, {});
  }
  return s.jobs;
}

// settleBusy ends the panel's spinner once no job it waits on is left: the
// quiet ones, as a file marked viewed, it never waited on.
export function settleBusy(s) {
  const jobs = s.jobs && typeof s.jobs === "object" ? Object.values(s.jobs) : [];
  if (!jobs.some((j) => j && !j.quiet)) setBusy(s, "");
}

export function setNote(s, text, err = false, authRetry = null, scopeKey) {
  const at = Date.now();
  const msg = String(text || "");
  s.note = { text: msg, err: Boolean(err), authRetry: authRetry || null, at };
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

const lastOkNotes = new Map();

// noteExpiring is that a note of what went well is up, for the panel to
// load again once it is due to go.
export function noteExpiring(now = Date.now(), scopeKey) {
  for (const [key, at] of lastOkNotes) {
    if (now - at >= 2 * NOTE_KEEP_MS) lastOkNotes.delete(key);
  }
  if (scopeKey !== undefined) {
    return lastOkNotes.has(String(scopeKey));
  }
  return lastOkNotes.size > 0;
}

export function expireNote(s, now = Date.now()) {
  const n = s && s.note;
  // A second's slack: the host's timed load comes 15 seconds after the
  // load the note was set before, a moment before it is 15 seconds old.
  if (n && n.text && !n.err && !n.authRetry && n.at && now - n.at >= NOTE_KEEP_MS - 1000) clearNote(s);
}

// isDefaultBranch is that branch is one pull requests go into: the
// remote's default as the clone knows it, or main or master, a clone's
// idea of the default being as old as its clone or last set-head.
export function isDefaultBranch(st) {
  const b = (st && st.branch) || "";
  if (!b) return false;
  return b === st.defaultBranch || b === "main" || b === "master";
}

export function clearNote(s, scopeKey) {
  s.note = { text: "", err: false, authRetry: null };
  const key = String(scopeKey !== undefined ? scopeKey : (s && s.scopeKey) || "");
  lastOkNotes.delete(key);
}

export function resetForNewRepo(s, nextRoot) {
  s.root = nextRoot || "";
  s.base = "";
  s.skip = {};
  s.message = "";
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
export function normalizePRs(res) {
  const out = [];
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
export function applyPRPick(s) {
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
export function stack(ui, children, opts) {
  return ui.list(children, (c) => c, opts);
}

export function pickedCount(files, skip) {
  const list = files || [];
  const sk = skip || {};
  let n = 0;
  for (const f of list) {
    if (!sk[f.path]) n++;
  }
  return n;
}

// canCommit requires at least one file and a message for normal commits,
// or at least one file or a message for an amend commit (0-file amend with
// a message amends only the commit message).
export function canCommit(count, msg, amend) {
  const hasMsg = String(msg || "").trim() !== "";
  if (amend) return count > 0 || hasMsg;
  return hasMsg && count > 0;
}

// changedPaths collects each file's path plus its rename origin ("from").
export function changedPaths(files) {
  const out = [];
  for (const f of files || []) {
    if (f.path) out.push(f.path);
    if (f.from) out.push(f.from);
  }
  return out;
}

// commitPaths returns an explicit snapshot of picked file paths whenever at
// least one file is selected (preventing races with newly created files), or
// undefined when 0 files are selected (for message-only amend).
export function commitPaths(files, skip) {
  const list = files || [];
  const sk = skip || {};
  const paths = [];
  for (const f of list) {
    if (sk[f.path]) continue;
    if (f.path) paths.push(f.path);
    if (f.from) paths.push(f.from);
  }
  return paths.length > 0 ? paths : undefined;
}

// safeKey builds a deterministic, collision-free UI node key containing no
// "/" or "#" and bounded well below the 128-byte uiblock limit.
export function safeKey(prefix, raw) {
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
export function truncateRunes(str, max) {
  const s = String(str || "");
  if (s.length <= max) return s;
  const chars = [...s];
  if (chars.length <= max) return s;
  return max > 1 ? chars.slice(0, max - 1).join("") + "…" : chars.slice(0, max).join("");
}

// sanitizeText removes C0 control characters (except \n and \t) and BiDi
// reordering marks so untrusted git subjects/paths never fail uiblock checks.
export function sanitizeText(str, allowNewline = false) {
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
export function lightReload(s, mako, scopeKey) {
  if (s) s.lightLoad = true;
  const key = String(scopeKey !== undefined ? scopeKey : (s && s.scopeKey) || "");
  forgeRevalidates.set(key, Date.now());
  if (scopeKey) mako.blocks.reload("panel", scopeKey);
  else mako.blocks.reload("panel");
}

// forgeRevalidates tracks per-scope clicks that showed cached forge data:
// the panel's next timed load comes soon, and reads what went stale.
const FORGE_REVALIDATE_TTL_MS = 2 * 60_000;
const forgeRevalidates = new Map();

export function forgeRevalidating(scopeKey, now = Date.now()) {
  for (const [key, at] of forgeRevalidates) {
    if (now - at >= FORGE_REVALIDATE_TTL_MS) forgeRevalidates.delete(key);
  }
  if (scopeKey !== undefined) {
    return forgeRevalidates.has(String(scopeKey));
  }
  return forgeRevalidates.size > 0;
}

export function forgeRevalidated(scopeKey) {
  if (scopeKey !== undefined) {
    forgeRevalidates.delete(String(scopeKey));
  } else {
    forgeRevalidates.clear();
  }
}
