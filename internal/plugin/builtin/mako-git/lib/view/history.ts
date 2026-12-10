// Commit history (data-driven `dag` node), the selected commit's detail
// beneath its own row.

import type { ButtonOptions, DagOptions } from "@mako/plugin";
import type { DagRow, GitCommit, GitServiceHistoryResponse, PanelState, ScopeContext, Tone, Translator, Ui, UiBadge, UiNode } from "../types.js";
import { checksLook, commitChecks } from "../forge.js";
import { ago, lineCount, shortHash } from "../i18n.js";
import { safeKey, sanitizeText, truncateRunes } from "../state.js";
import { renderSectionHeader } from "./changes.js";
import { makeContextMenu } from "./parts.js";

interface HistoryMarks {
  unpushed: Set<string>;
  checks: Map<string, { icon: string; tone: Tone }>;
  pr: { hash: string; number: number } | null;
}

export function renderCommitContextMenu(s: PanelState, ui: Ui, t: Translator): UiNode {
  const busy = Boolean(s.busy);
  return makeContextMenu(ui, "commit", [
    ui.menuItem(t("Check out"), { key: "detach", disabled: busy, onTap: ["askDetach"] }),
    ui.menuItem(t("Create branch here…"), { key: "branch", disabled: busy, onTap: ["askBranch"] }),
    ui.menuItem(t("Create tag…"), { key: "tag", disabled: busy, onTap: ["askTag"] }),
    ui.divider({ key: "cm-div-1" }),
    ui.menuItem(t("Cherry-pick"), { key: "cherry-pick", disabled: busy, onTap: ["cherryPick"] }),
    ui.menuItem(t("Revert"), { key: "revert", disabled: busy, onTap: ["revertCommit"] }),
    ui.divider({ key: "cm-div-reset" }),
    ui.menuItem(t("Reset branch here (keep changes)…"), { key: "reset-soft", tone: "danger", disabled: busy, onTap: ["askReset", "soft"] }),
    ui.menuItem(t("Reset branch here (unstage)…"), { key: "reset-mixed", tone: "danger", disabled: busy, onTap: ["askReset", "mixed"] }),
    ui.divider({ key: "cm-div-2" }),
    ui.menuItem(t("Copy hash"), { key: "copy-hash", onTap: ["copyCommitHash"] }),
    ui.menuItem(t("Copy subject"), { key: "copy-subject", onTap: ["copyCommitSubject"] }),
  ]);
}

function refBadges(refs: string[] | undefined) {
  const list = Array.isArray(refs) ? refs : [];
  const out: UiBadge[] = [];
  for (let i = 0; i < list.length; i++) {
    const raw = sanitizeText(list[i]);
    if (!raw) continue;
    let text = raw;
    let tone: Tone = "muted";
    let icon;
    if (raw.startsWith("HEAD -> ")) {
      text = raw.slice(8);
      tone = "success";
    } else if (raw === "HEAD") {
      tone = "success";
    } else if (raw.startsWith("tag: ")) {
      text = raw.slice(5);
      icon = "tag";
    }
    if (!text) continue;
    out.push({ text: truncateRunes(text, 32), tone, variant: "soft", icon });
  }
  return out;
}

// mergedPr is the pull request a merge commit's subject names, or 0.
function mergedPr(subject: string | undefined) {
  const m = /^Merge pull request #(\d{1,9})\b/.exec(String(subject || ""));
  return m ? Number(m[1]) : 0;
}

function commitBadges(c: GitCommit, m: HistoryMarks) {
  const out: UiBadge[] = [];
  const merged = mergedPr(c.subject);
  if (merged > 0) out.push({ text: `#${merged}`, tone: "accent", variant: "soft" });
  else if (m.pr && m.pr.hash === c.hash) out.push({ text: `#${m.pr.number}`, tone: "accent", variant: "soft" });
  return out.concat(refBadges(c.refs)).slice(0, 6);
}

function isHeadCommit(refs: string[] | undefined) {
  return Array.isArray(refs) && refs.some((r) => r === "HEAD" || String(r).startsWith("HEAD -> "));
}

// headHash is the commit checked out, of those listed: "" when it is not
// among them.
function headHash(commits: GitCommit[] | undefined) {
  const c = (commits || []).find((x) => isHeadCommit(x.refs));
  return c ? c.hash : "";
}

// unpushedOf is the commits HEAD is ahead of its upstream by, along its
// first parents.
function unpushedOf(commits: GitCommit[] | undefined, head: string | undefined, ahead: number) {
  const out = new Set<string>();
  if (!head || !(ahead > 0)) return out;
  const byHash = new Map<string | undefined, GitCommit>();
  for (const c of commits || []) byHash.set(c.hash, c);
  let h = head;
  while (h && out.size < ahead) {
    const c = byHash.get(h);
    if (!c) break;
    out.add(h);
    h = Array.isArray(c.parents) ? c.parents[0] : "";
  }
  return out;
}

// marksOf are what the forge and the upstream say of commits: those not
// pushed yet, how each commit's runs went, and the branch's pull request.
function marksOf(s: PanelState, t: Translator) {
  const h = s.history || {};
  const st = s.status || {};
  const f = s.forge;
  const head = headHash(h.commits);
  const marks: HistoryMarks = { unpushed: unpushedOf(h.commits, head, Number(st.ahead) || 0), checks: commitChecks(s, t), pr: null };
  if (f && f.runHead && !marks.checks.has(f.runHead)) {
    const look = checksLook(f.runsState, t);
    if (look) marks.checks.set(f.runHead, look as { icon: string; tone: Tone });
  }
  if (f && f.hasPr && f.prNumber && f.prNumber > 0 && head) marks.pr = { hash: head, number: f.prNumber };
  return marks;
}

function toDagRows(commits: GitCommit[] | undefined, t: Translator, marks: HistoryMarks) {
  const out: DagRow[] = [];
  const seen = new Set<string>();
  const m: HistoryMarks = marks || { unpushed: new Set(), checks: new Map(), pr: null };
  for (const c of commits || []) {
    const id = String(c.hash || "").slice(0, 64);
    if (!id || seen.has(id)) continue;
    seen.add(id);
    const when = ago(c.time, t);
    const author = sanitizeText(c.author || "");
    const detail = when ? (author ? `${author} · ${when}` : when) : author;
    // Beside its hash: that it is not pushed yet, or how its runs went.
    const metaBadges: UiBadge[] = [];
    const unpushed = m.unpushed.has(c.hash || "");
    if (unpushed) metaBadges.push({ text: t("Not pushed"), tone: "warning" });
    const check = m.checks.get(c.hash || "");
    if (check) metaBadges.push({ text: "", icon: check.icon, tone: check.tone });
    out.push({
      id,
      parents: Array.isArray(c.parents)
        ? c.parents.map((p) => String(p || "").slice(0, 64)).filter(Boolean).slice(0, 8)
        : [],
      text: truncateRunes(sanitizeText(c.subject || ""), 320),
      detail: truncateRunes(detail, 320),
      meta: shortHash(id),
      metaBadges,
      badges: commitBadges(c, m),
      // A commit not pushed yet is a ring; with none, the one checked out is.
      strong: m.unpushed.size > 0 ? unpushed : isHeadCommit(c.refs),
    });
  }
  return out;
}

// rowsKept are the history's rows as last made, by the history read: made
// again only when what marks them changes too. A history of hundreds of
// commits is most of what drawing the panel costs.
const rowsKept = new WeakMap<GitServiceHistoryResponse, { key: string; commits: GitCommit[]; rows: DagRow[] }>();

const MINUTE_MS = 60_000;
const HOUR_MS = 60 * MINUTE_MS;
const DAY_MS = 24 * HOUR_MS;

// dagTimeBucket picks the coarsest clock bucket that still refreshes relative
// timestamps in `ago()`: minute when any commit is < 1 hour old, hour when
// < 24 hours old, and day otherwise.
export function dagTimeBucket(commits: readonly GitCommit[] | undefined, now = Date.now()): string {
  let newestMs = -Infinity;
  for (const c of commits || []) {
    if (!c || !c.time) continue;
    const ms = Date.parse(c.time);
    if (Number.isFinite(ms) && ms > newestMs) newestMs = ms;
  }
  if (!Number.isFinite(newestMs)) return `d:${Math.floor(now / DAY_MS)}`;
  const ageMs = Math.max(0, now - newestMs);
  if (ageMs < HOUR_MS) return `m:${Math.floor(now / MINUTE_MS)}`;
  if (ageMs < DAY_MS) return `h:${Math.floor(now / HOUR_MS)}`;
  return `d:${Math.floor(now / DAY_MS)}`;
}

export function dagRowsOf(
  s: PanelState,
  h: GitServiceHistoryResponse,
  commits: GitCommit[],
  t: Translator,
  now = Date.now(),
): DagRow[] {
  const marks = marksOf(s, t);
  const checks = [];
  for (const [hash, c] of marks.checks) checks.push(`${hash}:${c.icon}:${c.tone}`);
  const key = [
    t("Not pushed"),
    Array.from(marks.unpushed).join(","),
    checks.join(","),
    marks.pr ? `${marks.pr.hash}#${marks.pr.number}` : "",
    // Adaptive clock bucket: avoid rebuilding 500 rows every minute when the
    // newest commit is already hours or days old.
    dagTimeBucket(commits, now),
  ].join("|");
  const kept = rowsKept.get(h);
  if (kept && kept.key === key && kept.commits === commits) return kept.rows;
  const rows = toDagRows(commits, t, marks);
  rowsKept.set(h, { key, commits, rows });
  return rows;
}

export function renderHistoryHeader(s: PanelState, ui: Ui, ctx: ScopeContext, standalone: boolean | "tab"): UiNode {
  const t = ctx.t;
  const refreshBtn = ui.button("", {
    key: "hist-refresh",
    icon: "refresh-cw",
    variant: "ghost",
    size: "small",
    placeholder: t("Refresh"),
    onTap: ["refreshHistory"],
  });

  if (standalone) {
    // In its own tab the history needs no title: how much of it shows says
    // what it is.
    const count = ((s.history && s.history.commits) || []).length;
    const title = standalone === "tab" ? t("Showing the newest {count} commits.", { count }) : t("History");
    return ui.card([
      ui.row([
        ui.text(title, { key: "hist-title", size: "small", weight: standalone === "tab" ? undefined : "semibold", tone: standalone === "tab" ? "faint" : "muted", grow: 1 }),
        refreshBtn,
      ], { key: "hist-head", gap: 6 }),
    ], { key: "hist-head-pad", variant: "ghost", gap: 0 });
  }

  return renderSectionHeader(ui, {
    key: "sec-history",
    title: t("History"),
    count: 0,
    open: Boolean(s.open && s.open.history),
    toggleSection: "history",
    action: refreshBtn,
    t,
  });
}

// COMMIT_FILES_SHOWN is how many of a commit's files show before the rest
// are summed up.
const COMMIT_FILES_SHOWN = 3;

// renderCommitDetail is the selected commit's detail, shown beneath its
// row: what can be done with it, and the files it changed.
function renderCommitDetail(s: PanelState, ui: Ui, ctx: ScopeContext) {
  const t = ctx.t;
  const cv = s.commit || { hash: "", info: null, loading: false, err: "" };
  const busy = Boolean(s.busy);
  const act = (key: string, label: string, handler: string, variant: ButtonOptions["variant"] = "outline") => ui.button(label, {
    key: `cd-${key}`, variant, size: "small", tone: variant === "ghost" ? "muted" : undefined,
    disabled: busy && key !== "copy", onTap: [handler, cv.hash],
  });
  const isHead = headHash((s.history && s.history.commits) || []) === cv.hash;
  const unpushedHead = isHead && (Number(s.status?.ahead) || 0) > 0;
  const actionButtons: UiNode[] = [
    act("detach", t("Check out"), "askDetach"),
    act("branch", t("Create branch here…"), "askBranch"),
    act("tag", t("Create tag…"), "askTag"),
    act("cherry-pick", t("Cherry-pick"), "cherryPick"),
    act("revert", t("Revert"), "revertCommit"),
  ];
  if (unpushedHead) {
    actionButtons.push(ui.button(t("Undo last commit"), {
      key: "cd-undo",
      icon: "undo-2",
      variant: "outline",
      size: "small",
      disabled: busy,
      onTap: ["undoLastCommit"],
    }));
  }
  actionButtons.push(act("copy", t("Copy hash"), "copyCommitHash", "ghost"));
  const kids = [
    ui.wrap(actionButtons, { key: "cd-actions", gap: 5 }),
  ];

  if (cv.loading) {
    kids.push(ui.progress(0, { key: "cd-loading", variant: "spinner", text: t("Loading…") }));
  } else if (cv.err) {
    kids.push(ui.text(sanitizeText(cv.err), { key: "cd-err", size: "small", tone: "danger" }));
  } else if (cv.info) {
    const info = cv.info;
    // The message's first paragraph, in brief: the files are what the
    // detail is for.
    const lead = sanitizeText(String(info.body || "").split(/\n\s*\n/)[0]).replace(/\s+/g, " ").trim();
    if (lead) {
      kids.push(ui.text(truncateRunes(lead, 160), { key: "cd-body", size: "small", tone: "muted" }));
    }
    const files = Array.isArray(info.files) ? info.files : [];
    if (files.length === 0) {
      kids.push(ui.text(t("No files changed."), { key: "cd-no-files", size: "small", tone: "muted" }));
    } else {
      let added = 0;
      let removed = 0;
      for (const f of files) {
        added += Number(f.added) || 0;
        removed += Number(f.removed) || 0;
      }
      const shown = s.ephemeral?.commitAllFiles ? files.slice(0, 300) : files.slice(0, COMMIT_FILES_SHOWN);
      const rows = shown.map((f) => {
        const changed = (Number(f.added) || 0) + (Number(f.removed) || 0);
        const btn = ui.button(sanitizeText(f.path || ""), {
          key: safeKey("cf", f.path || ""),
          variant: "ghost",
          size: "small",
          onTap: ["openCommitFile", f.path || ""],
        });
        btn.badges([f.binary
          ? { text: t("binary"), tone: "faint", variant: "mono" }
          : { text: lineCount(changed), tone: "faint", variant: "mono" }]);
        return btn;
      });
      const sum = t("{count} files · +{added} −{removed}", { count: files.length, added, removed });
      rows.push(files.length > shown.length
        ? ui.button(sum, { key: "cd-files-all", variant: "ghost", size: "small", tone: "faint", onTap: ["showAllCommitFiles"] })
        : ui.button(sum, { key: "cd-files-sum", variant: "ghost", size: "small", tone: "faint", disabled: true }));
      kids.push(ui.column(rows, { key: "cd-files", gap: 0 }));
    }
  }
  return ui.card(kids, { key: "commit-detail", gap: 8 });
}

function matchesHistoryFilter(c: GitCommit, query: string): boolean {
  if (!query) return true;
  const q = query.toLowerCase();
  if (String(c.subject || "").toLowerCase().includes(q)) return true;
  if (String(c.author || "").toLowerCase().includes(q)) return true;
  if (String(c.hash || "").toLowerCase().includes(q)) return true;
  if (Array.isArray(c.refs) && c.refs.some((r) => String(r || "").toLowerCase().includes(q))) return true;
  return false;
}

export function renderHistoryPane(s: PanelState, ui: Ui, ctx: ScopeContext, standalone: boolean | "tab"): UiNode {
  const t = ctx.t;
  const h = s.history;
  const commits = (h && h.commits) || [];
  const head = renderHistoryHeader(s, ui, ctx, standalone);
  const filterVal = s.ephemeral?.historyFilter || "";
  const query = filterVal.trim();
  const filteredCommits = query ? commits.filter((c) => matchesHistoryFilter(c, query)) : commits;

  let filterBar: UiNode | null = null;
  if (commits.length > 0 || filterVal) {
    const filterRow: UiNode[] = [
      ui.input(filterVal, {
        key: "history-filter",
        placeholder: t("Filter commits…"),
        grow: 1,
        onChange: ["setHistoryFilter"],
      }),
    ];
    if (filterVal) {
      filterRow.push(
        ui.text(t("Showing {shown} of {total}", { shown: filteredCommits.length, total: commits.length }), {
          key: "history-filter-count",
          size: "small",
          tone: "faint",
        }),
        ui.button("", {
          key: "history-filter-clear",
          icon: "x",
          variant: "ghost",
          size: "small",
          placeholder: t("Clear"),
          onTap: ["setHistoryFilter", ""],
        }),
      );
    }
    filterBar = ui.card([ui.row(filterRow, { key: "history-filter-row", gap: 4 })], {
      key: "history-filter-bar",
      variant: "ghost",
      size: "small",
      gap: 0,
    });
  }

  let listContent;
  if (s.historyErr && commits.length === 0) {
    listContent = ui.card([
      ui.text(sanitizeText(s.historyErr), { key: "hist-err", size: "small", tone: "danger" }),
    ], { key: "hist-err-pad", variant: "section", gap: 0 });
  } else if (!h) {
    listContent = ui.card([
      ui.progress(0, { key: "hist-loading", variant: "spinner", text: t("Loading…") }),
    ], { key: "hist-loading-pad", variant: "section", gap: 0 });
  } else if (commits.length === 0) {
    listContent = ui.card([
      ui.text(t("No commits yet."), { key: "hist-empty", size: "small", tone: "muted" }),
    ], { key: "hist-empty-pad", variant: "section", gap: 0 });
  } else if (filteredCommits.length === 0) {
    listContent = ui.card([
      ui.row([
        ui.text(t("No matching commits."), { key: "hist-filter-empty", size: "small", tone: "muted", grow: 1 }),
        ui.button(t("Clear"), { key: "hist-filter-clear-empty", variant: "ghost", size: "small", onTap: ["setHistoryFilter", ""] }),
      ], { key: "hist-filter-empty-row", gap: 6 }),
    ], { key: "hist-filter-empty-pad", variant: "section", gap: 0 });
  } else {
    const rows = dagRowsOf(s, h, filteredCommits, t);
    const selHash = (s.commit && s.commit.hash) || "";
    const selectedValid = selHash && rows.some((r) => r.id === selHash);
    const opts: DagOptions = {
      key: "history-dag",
      value: selectedValid ? selHash : "",
      grow: 1,
      onChange: ["selectCommit"],
    };
    // The selected commit opens beneath its own row.
    const dag = selectedValid ? ui.dag(rows, [renderCommitDetail(s, ui, ctx)], opts) : ui.dag(rows, opts);
    dag.contextMenu("commit");

    if (h.more && standalone !== "tab" && !query) {
      listContent = ui.column([
        dag,
        ui.card([
          ui.text(t("Showing the newest {count} commits.", { count: commits.length }), {
            key: "hist-more",
            size: "small",
            tone: "faint",
          }),
        ], { key: "hist-more-pad", variant: "ghost", gap: 0 }),
      ], { key: "hist-dag-wrap", grow: 1, gap: 0 });
    } else {
      listContent = dag;
    }
  }

  const paneKids: UiNode[] = [head];
  if (filterBar) paneKids.push(filterBar);
  paneKids.push(listContent);
  return ui.column(paneKids, { key: "history-list", grow: 1, gap: 0 });
}
