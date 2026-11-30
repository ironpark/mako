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
    closed: {},
    dialog: null,
    jobs: {},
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
  s.dialog = dlg;
}

export function closeDialog(s) {
  if (s.dialog && s.dialog.kind === "auth") {
    s.dialog.password = "";
    s.dialog.username = "";
  }
  s.dialog = null;
}

export function setBusy(s, label) {
  s.busy = String(label || "");
}

// settleBusy ends the panel's spinner once no job it waits on is left: the
// quiet ones, as a file marked viewed, it never waited on.
export function settleBusy(s) {
  const jobs = s.jobs && typeof s.jobs === "object" ? Object.values(s.jobs) : [];
  if (!jobs.some((j) => j && !j.quiet)) setBusy(s, "");
}

export function setNote(s, text, err = false, authRetry = null) {
  s.note = { text: String(text || ""), err: Boolean(err), authRetry: authRetry || null };
}

export function clearNote(s) {
  s.note = { text: "", err: false, authRetry: null };
}

export function resetForNewRepo(s, nextRoot) {
  s.root = nextRoot || "";
  s.base = "";
  s.skip = {};
  s.message = "";
  s.amend = false;
  s.closed = {};
  s.fingerprint = "";
  s.history = null;
  s.historyErr = "";
  s.forge = null;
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

// canCommit matches native gitops.go:178.
export function canCommit(count, msg, amend) {
  return Boolean(amend) || (String(msg || "").trim() !== "" && count > 0);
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

// commitPaths returns the paths for a commit of picked files, or undefined when
// all files are picked (matching native gitops.go:131).
export function commitPaths(files, skip) {
  const list = files || [];
  const sk = skip || {};
  if (pickedCount(list, sk) === list.length) {
    return undefined;
  }
  const paths = [];
  for (const f of list) {
    if (sk[f.path]) continue;
    if (f.path) paths.push(f.path);
    if (f.from) paths.push(f.from);
  }
  return paths;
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
  forgeRevalidate = true;
  if (scopeKey) mako.blocks.reload("panel", scopeKey);
  else mako.blocks.reload("panel");
}

// forgeRevalidate is that a click showed the forge as it was last read:
// the panel's next timed load comes soon, and reads what went stale.
let forgeRevalidate = false;

export function forgeRevalidating() {
  return forgeRevalidate;
}

export function forgeRevalidated() {
  forgeRevalidate = false;
}
