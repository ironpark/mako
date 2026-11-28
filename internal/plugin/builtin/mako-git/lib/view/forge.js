// The forge's tabs of the source control panel: pull requests, issues and
// Actions runs listed, and one of them in full.

import {
  FILTERS,
  checkLook,
  checksLook,
  clip,
  clipBody,
  clipComment,
  forgeLabel,
  isFailedRun,
  runGroups,
  stateLook,
} from "../forge.js";
import { ago, lineCount, shortHash } from "../i18n.js";
import { safeKey, sanitizeText } from "../state.js";
import { fileBadges, statusIcon } from "../tree.js";

// PR_FILES_SHOWN is how many of a pull request's files show before the
// rest are summed up.
const PR_FILES_SHOWN = 8;

function makeContextMenu(ui, key, items) {
  if (typeof ui.contextMenu === "function") return ui.contextMenu(key, items);
  return ui.menu("", items, { key, variant: "context" });
}

function note(ui, key, text, tone = "muted") {
  return ui.card([ui.text(text, { key: `${key}-text`, size: "small", tone })], { key, variant: "ghost", gap: 0 });
}

function sectionTitle(ui, key, title, count) {
  const btn = ui.text(title, { key: `${key}-title`, size: "small", weight: "semibold", tone: "muted" });
  const kids = [btn];
  if (count > 0) kids.push(ui.text(String(count), { key: `${key}-count`, size: "small", tone: "faint" }));
  return ui.card([ui.row(kids, { key: `${key}-row`, gap: 6 })], { key, variant: "ghost", gap: 0 });
}

const KIND_OF_VIEW = { prs: "pr", issues: "issue", actions: "run" };

// Context menus of the lists' rows, declared once: a pull request's and a
// run's, their number the argument.
export function renderForgeContextMenus(s, ui, ctx) {
  const t = ctx.t;
  const busy = Boolean(s.busy);
  const forge = forgeLabel(s.forgeName);
  return [
    makeContextMenu(ui, "forge-pr", [
      ui.menuItem(t("Check out"), { key: "checkout", disabled: busy, onTap: ["checkoutPr"] }),
      ui.menuItem(t("New session in a worktree…"), { key: "session", onTap: ["newPrSession"] }),
      ui.divider({ key: "fp-div" }),
      ui.menuItem(t("Open on {forge}", { forge }), { key: "open", onTap: ["openItemOnForge", "pr"] }),
      ui.menuItem(t("Copy link"), { key: "copy", onTap: ["copyItemLink", "pr"] }),
    ]),
    makeContextMenu(ui, "forge-run", [
      ui.menuItem(t("Run again"), { key: "rerun", disabled: busy, onTap: ["rerunFromMenu", false] }),
      ui.menuItem(t("Run failed jobs again"), { key: "rerun-failed", disabled: busy, onTap: ["rerunFromMenu", true] }),
      ui.menuItem(t("Send failed logs to session"), { key: "logs", disabled: busy, onTap: ["sendFailedLogs"] }),
      ui.divider({ key: "fr-div" }),
      ui.menuItem(t("Open on {forge}", { forge }), { key: "open", onTap: ["openItemOnForge", "run"] }),
      ui.menuItem(t("Copy link"), { key: "copy", onTap: ["copyItemLink", "run"] }),
    ]),
  ];
}

export function renderForgeView(s, ui, ctx) {
  const kind = KIND_OF_VIEW[s.view];
  if (s.item && s.item.kind === kind) return renderItem(s, ui, ctx);
  return renderList(s, ui, ctx, kind);
}

// Lists ----------------------------------------------------------------------

function filterLabel(t, f) {
  return { open: t("Open"), closed: t("Closed"), all: t("All") }[f] || f;
}

function renderListHeader(s, ui, ctx, kind) {
  const t = ctx.t;
  const kids = [];
  if (kind !== "run") {
    const filter = (s.filters && s.filters[kind]) || "open";
    kids.push(ui.menu(filterLabel(t, filter), FILTERS.map((f) => ui.menuItem(filterLabel(t, f), {
      key: `filter-${f}`,
      checked: f === filter,
      onTap: ["setFilter", kind, f],
    })), { key: "list-filter", variant: "ghost", placeholder: t("Which to list") }));
  }
  kids.push(ui.text("", { key: "list-spacer", grow: 1 }));
  if (kind === "pr") {
    kids.push(ui.button("", {
      key: "list-new-pr",
      icon: "plus",
      variant: "ghost",
      size: "small",
      placeholder: t("New pull request…"),
      onTap: ["askCreatePR"],
    }));
  }
  kids.push(ui.button("", {
    key: "list-refresh",
    icon: "refresh-cw",
    variant: "ghost",
    size: "small",
    placeholder: t("Refresh"),
    onTap: ["refreshForge"],
  }));
  return ui.card([ui.row(kids, { key: "list-head-row", gap: 2 })], { key: "list-head", variant: "ghost", gap: 0 });
}

function itemRow(s, ui, ctx, it) {
  const t = ctx.t;
  const look = stateLook(it, t);
  const n = Number(it.number) || 0;
  const titleRow = [
    ui.text(clip(sanitizeText(it.title), 200), { key: "title", weight: "medium", grow: 1 }),
  ];
  const roll = it.kind === "pr" ? checksLook(it.checks, t) : null;
  if (roll) titleRow.push(ui.icon(roll.icon, { key: "checks", size: "small", tone: roll.tone }));
  const when = ago(it.updated, t);
  if (when) titleRow.push(ui.text(when, { key: "when", size: "small", tone: "faint" }));
  const meta = [ui.pill(`#${n}`, { key: "num", variant: "soft", tone: "muted" })];
  if (it.draft && String(it.state).toUpperCase() === "OPEN") meta.push(ui.pill(t("Draft"), { key: "draft", variant: "outline", tone: "muted" }));
  const about = it.kind === "pr" ? [it.author, it.head].filter(Boolean).join(" · ") : it.author || "";
  meta.push(ui.text(sanitizeText(about), { key: "about", size: "small", tone: "muted", grow: 1 }));
  if (it.kind === "issue" && String(it.state).toUpperCase() === "OPEN") {
    meta.push(ui.button(t("Start a session on it…"), {
      key: "start",
      variant: "outline",
      size: "small",
      onTap: ["startOnIssueRow", n],
    }));
  }
  const row = ui.card([
    ui.row([
      ui.icon(look.icon, { key: "state", tone: look.tone }),
      ui.column([
        ui.row(titleRow, { key: "title-row", gap: 6 }),
        ui.row(meta, { key: "meta-row", gap: 6 }),
      ], { key: "text", grow: 1, gap: 4 }),
    ], { key: "row", gap: 9 }),
  ], { key: safeKey(`it-${it.kind}`, String(n)), variant: "ghost", gap: 0, onTap: ["openItem", it.kind, n] });
  if (it.kind === "pr") row.contextMenu("forge-pr", String(n));
  return row;
}

function runGroupRow(s, ui, ctx, g, idx) {
  const t = ctx.t;
  const head = [
    ui.text(clip(sanitizeText(g.title), 200), { key: "title", weight: "medium", grow: 1 }),
  ];
  const when = ago(g.updated, t);
  if (when) head.push(ui.text(when, { key: "when", size: "small", tone: "faint" }));
  const meta = [];
  if (g.head) meta.push(ui.pill(clip(sanitizeText(g.head), 32), { key: "branch", variant: "soft", tone: "muted" }));
  if (g.event) meta.push(ui.text(sanitizeText(g.event), { key: "event", size: "small", tone: "faint" }));
  meta.push(ui.text("", { key: "meta-spacer", grow: 1 }));
  // The commit's workflows, in a steady order, at the row's end.
  const runs = g.runs.slice().sort((a, b) => String(a.workflow || "").localeCompare(String(b.workflow || "")));
  const chips = runs.map((r) => {
    const look = stateLook(r, t);
    const chip = ui.chip(clip(sanitizeText(r.workflow || r.title), 32), {
      key: safeKey("run", String(r.number)),
      icon: look.icon,
      tone: look.tone,
      variant: "outline",
      onTap: ["openItem", "run", Number(r.number) || 0],
    });
    chip.contextMenu("forge-run", String(Number(r.number) || 0));
    return chip;
  });
  const kids = [
    ui.row(head, { key: "head", gap: 6 }),
    ui.row(meta.concat(chips), { key: "meta", gap: 6 }),
  ];
  const failed = g.runs.find(isFailedRun);
  if (failed) {
    const id = Number(failed.number) || 0;
    kids.push(ui.card([
      ui.wrap([
        ui.button(t("Send failed logs to session"), {
          key: "logs",
          icon: "send-horizontal",
          variant: "outline",
          size: "small",
          disabled: Boolean(s.busy),
          onTap: ["sendFailedLogs", id],
        }),
        ui.button(t("Run failed jobs again"), {
          key: "rerun",
          icon: "refresh-cw",
          variant: "ghost",
          size: "small",
          disabled: Boolean(s.busy),
          onTap: ["rerunRun", id, true],
        }),
      ], { key: "fail-actions", gap: 6 }),
    ], { key: "fail", variant: "soft", tone: "danger", gap: 0 }));
  }
  return ui.column([
    ui.card(kids, { key: "body", variant: "ghost", gap: 6 }),
    ui.divider({ key: "div" }),
  ], { key: safeKey("grp", `${idx}-${g.key}`), gap: 0 });
}

function renderList(s, ui, ctx, kind) {
  const t = ctx.t;
  const list = s.lists && s.lists[kind];
  const head = renderListHeader(s, ui, ctx, kind);
  let body;
  if (!list) {
    body = ui.card([ui.progress(0, { key: "list-loading", variant: "spinner", text: t("Loading…") })], { key: "list-loading-pad", variant: "ghost", gap: 0 });
  } else if (list.items.length === 0) {
    if (list.err) {
      body = note(ui, "list-err", sanitizeText(list.err), "danger");
    } else {
      const empty = { pr: t("No pull requests."), issue: t("No issues."), run: t("No runs.") }[kind];
      const icon = { pr: "git-pull-request", issue: "circle-dot", run: "circle-check" }[kind];
      body = ui.empty(empty, { key: "list-empty", icon });
    }
  } else {
    const rows = [];
    if (list.err) rows.push(note(ui, "list-err", sanitizeText(list.err), "danger"));
    if (kind === "run") {
      runGroups(list.items).forEach((g, i) => rows.push(runGroupRow(s, ui, ctx, g, i)));
    } else {
      for (const it of list.items) rows.push(itemRow(s, ui, ctx, it));
    }
    body = ui.column(rows, { key: "list-rows", gap: 0 });
  }
  return ui.column([
    head,
    ui.divider({ key: "list-div" }),
    ui.scroll([body], { key: "list-scroll", grow: 1, gap: 0 }),
  ], { key: "forge-list", grow: 1, gap: 0 });
}

// An item in full ------------------------------------------------------------

function renderItemHeader(s, ui, ctx, it, detail) {
  const t = ctx.t;
  const number = it.number || (detail && detail.item && Number(detail.item.number)) || 0;
  let label = number > 0 ? `#${number}` : t("PRs");
  if (it.kind === "run") label = clip(sanitizeText((detail && detail.item && detail.item.workflow) || t("Run")), 40);
  const kids = [
    ui.button(label, {
      key: "item-back",
      icon: "arrow-left",
      variant: "ghost",
      size: "small",
      weight: "medium",
      placeholder: t("Back"),
      onTap: ["closeItem"],
    }),
    ui.text("", { key: "item-spacer", grow: 1 }),
  ];
  const item = detail && detail.item;
  if (item && item.url) {
    kids.push(ui.button("", {
      key: "item-open",
      icon: "external-link",
      variant: "ghost",
      size: "small",
      placeholder: t("Open on {forge}", { forge: forgeLabel(detail.forge || s.forgeName) }),
      onTap: ["openUrl", item.url],
    }));
    const menu = [ui.menuItem(t("Copy link"), { key: "copy", onTap: ["copyLink", item.url] })];
    if (it.kind === "pr") {
      menu.unshift(ui.menuItem(t("New session in a worktree…"), { key: "session", onTap: ["newPrSession", Number(item.number) || 0] }));
    }
    kids.push(ui.menu("", menu, { key: "item-more", icon: "ellipsis", variant: "ghost", placeholder: t("More") }));
  }
  kids.push(ui.button("", {
    key: "item-refresh",
    icon: "refresh-cw",
    variant: "ghost",
    size: "small",
    placeholder: t("Refresh"),
    onTap: ["refreshForge"],
  }));
  return ui.card([ui.row(kids, { key: "item-head-row", gap: 2 })], { key: "item-head", variant: "ghost", gap: 0 });
}

function itemActions(s, ui, ctx, it, detail) {
  const t = ctx.t;
  const item = detail.item || {};
  const busy = Boolean(s.busy);
  const ops = Array.isArray(detail.ops) ? detail.ops : [];
  const n = Number(item.number) || 0;
  const btns = [];
  if (it.kind === "pr") {
    btns.push(ui.button(t("Check out"), { key: "act-checkout", icon: "git-branch", variant: "primary", size: "small", disabled: busy, onTap: ["checkoutPr", n] }));
    btns.push(ui.button(t("New session in a worktree…"), { key: "act-session", variant: "outline", size: "small", onTap: ["newPrSession", n] }));
    const reviewed = (detail.comments || []).some((c) => c.path || c.review === "CHANGES_REQUESTED");
    if (reviewed) {
      btns.push(ui.button(t("Send review to session"), { key: "act-review", icon: "send-horizontal", variant: "outline", size: "small", onTap: ["sendReview"] }));
    }
  } else if (it.kind === "issue") {
    btns.push(ui.button(t("Start a session on it…"), { key: "act-start", icon: "sparkles", variant: "primary", size: "small", onTap: ["startOnIssue"] }));
  } else if (it.kind === "run" && ops.includes("run_rerun")) {
    if (item.state !== "completed") {
      btns.push(ui.button(t("Cancel run"), { key: "act-cancel", variant: "outline", size: "small", disabled: busy, onTap: ["cancelRun", n] }));
    } else if (isFailedRun(item)) {
      btns.push(ui.button(t("Send failed logs to session"), { key: "act-logs", icon: "send-horizontal", variant: "primary", size: "small", disabled: busy, onTap: ["sendFailedLogs", n] }));
      btns.push(ui.button(t("Run failed jobs again"), { key: "act-rerun-failed", variant: "outline", size: "small", disabled: busy, onTap: ["rerunRun", n, true] }));
    } else {
      btns.push(ui.button(t("Run again"), { key: "act-rerun", variant: "outline", size: "small", disabled: busy, onTap: ["rerunRun", n, false] }));
    }
  }
  return btns.length > 0 ? ui.wrap(btns, { key: "item-actions", gap: 6 }) : null;
}

function renderComment(ui, t, c, i) {
  const head = [sanitizeText(c.author || "")];
  const review = { APPROVED: t("approved"), CHANGES_REQUESTED: t("requested changes"), COMMENTED: t("reviewed") }[c.review];
  if (review) head.push(review);
  if (c.path) head.push(c.line > 0 ? `${sanitizeText(c.path)}:${c.line}` : sanitizeText(c.path));
  const when = ago(c.time, t);
  if (when) head.push(when);
  const tone = c.review === "APPROVED" ? "success" : c.review === "CHANGES_REQUESTED" ? "warning" : "faint";
  const kids = [
    ui.row([
      ui.icon(c.review ? "circle-check" : "message-square", { key: "ic", size: "small", tone }),
      ui.text(head.join(" · "), { key: "who", size: "small", tone: "muted", grow: 1 }),
    ], { key: "head", gap: 6 }),
  ];
  const body = clipComment(sanitizeText(c.body, true)).trim();
  if (body) kids.push(ui.markdown(body, { key: "body" }));
  return ui.card(kids, { key: safeKey("cm", `${i}-${c.time || ""}`), variant: "ghost", gap: 6 });
}

function renderComposer(s, ui, ctx, it) {
  const t = ctx.t;
  const busy = Boolean(s.busy);
  const btns = [ui.text("", { key: "cmp-spacer", grow: 1 })];
  if (it.kind === "pr") {
    btns.push(ui.menu(t("Review"), [
      ui.menuItem(t("Approve"), { key: "approve", disabled: busy, onTap: ["review", "approve"] }),
      ui.menuItem(t("Request changes"), { key: "request", disabled: busy, onTap: ["review", "request_changes"] }),
      ui.menuItem(t("Comment as a review"), { key: "comment", disabled: busy, onTap: ["review", "comment"] }),
    ], { key: "cmp-review", variant: "ghost", placeholder: t("Review") }));
  }
  btns.push(ui.button(t("Comment"), { key: "cmp-comment", variant: "outline", disabled: busy, onTap: ["comment"] }));
  return ui.card([
    ui.textarea(s.comment || "", {
      key: "forge-comment",
      size: "small",
      placeholder: t("Leave a comment"),
      disabled: busy,
      onChange: ["setComment"],
      onSubmit: ["comment"],
    }),
    ui.row(btns, { key: "cmp-actions", gap: 6 }),
  ], { key: "composer", variant: "ghost", gap: 8 });
}

function renderItem(s, ui, ctx) {
  const t = ctx.t;
  const it = s.item;
  const detail = it.detail;
  const head = renderItemHeader(s, ui, ctx, it, detail);
  let body;
  if (!detail) {
    body = it.err
      ? note(ui, "item-err", sanitizeText(it.err), "danger")
      : ui.card([ui.progress(0, { key: "item-loading", variant: "spinner", text: t("Loading…") })], { key: "item-loading-pad", variant: "ghost", gap: 0 });
  } else if (detail.none) {
    body = ui.empty(t("This branch has no pull request."), {
      key: "item-none",
      icon: "git-pull-request",
    });
    body = ui.column([
      body,
      ui.row([
        ui.text("", { key: "item-none-l", grow: 1 }),
        ui.button(t("New pull request…"), { key: "item-none-new", icon: "git-pull-request", variant: "outline", onTap: ["askCreatePR"] }),
        ui.text("", { key: "item-none-r", grow: 1 }),
      ], { key: "item-none-pad", gap: 0 }),
    ], { key: "item-none-col", gap: 8 });
  } else {
    const item = detail.item || {};
    const look = stateLook(item, t);
    const meta = [ui.pill(look.label, { key: "state", tone: look.tone, variant: "soft", icon: look.icon })];
    if (it.kind === "pr") {
      if (item.head) meta.push(ui.pill(clip(sanitizeText(item.head), 32), { key: "head", variant: "soft", tone: "muted" }));
      if (item.base) {
        meta.push(ui.icon("arrow-right", { key: "to", size: "small", tone: "faint" }));
        meta.push(ui.pill(clip(sanitizeText(item.base), 32), { key: "base", variant: "soft", tone: "muted" }));
      }
    } else if (it.kind === "run" && item.head) {
      meta.push(ui.pill(clip(sanitizeText(item.head), 32), { key: "head", variant: "soft", tone: "muted", icon: "git-branch" }));
    }
    const about = it.kind === "run" ? [item.event, shortHash(item.headOid)] : [item.author, ago(item.updated, t)];
    meta.push(ui.text(about.filter(Boolean).map((x) => sanitizeText(x)).join(" · "), { key: "about", size: "small", tone: "muted" }));
    const top = [
      ui.text(clip(sanitizeText(item.title), 400), { key: "item-title", size: "large", weight: "semibold" }),
      ui.wrap(meta, { key: "item-meta", gap: 6 }),
    ];
    const labels = Array.isArray(item.labels) ? item.labels.slice(0, 12) : [];
    if (labels.length > 0) {
      top.push(ui.wrap(labels.map((l, i) => ui.pill(clip(sanitizeText(l), 32), { key: `lbl-${i}`, variant: "outline", tone: "muted" })), { key: "item-labels", gap: 4 }));
    }
    const acts = itemActions(s, ui, ctx, it, detail);
    if (acts) top.push(acts);
    const rows = [ui.card(top, { key: "item-top", variant: "ghost", gap: 10 })];

    const checks = Array.isArray(detail.checks) ? detail.checks : [];
    if (checks.length > 0) {
      rows.push(ui.divider({ key: "checks-div" }), sectionTitle(ui, "checks-head", it.kind === "run" ? t("Jobs") : t("Checks"), checks.length));
      rows.push(ui.column(checks.slice(0, 100).map((c, i) => {
        const look = checkLook(c, t);
        const name = c.workflow && it.kind !== "run" ? `${c.workflow} / ${c.name}` : c.name;
        return ui.row([
          ui.button(clip(sanitizeText(name), 120), {
            key: "name",
            icon: look.icon,
            tone: look.tone,
            variant: "ghost",
            size: "small",
            grow: 1,
            onTap: ["openUrl", c.url || ""],
          }),
          ui.text(look.label, { key: "state", size: "small", tone: look.tone === "success" ? "muted" : look.tone }),
          ui.text("", { key: "pad", size: "small" }),
        ], { key: safeKey("ck", `${i}-${name}`), gap: 6 });
      }), { key: "checks", gap: 1 }));
    }

    const files = Array.isArray(detail.files) ? detail.files : [];
    if (files.length > 0) {
      let added = 0;
      let removed = 0;
      for (const f of files) {
        added += Number(f.added) || 0;
        removed += Number(f.removed) || 0;
      }
      rows.push(ui.divider({ key: "files-div" }), ui.card([ui.row([
        ui.text(t("Files"), { key: "files-title", size: "small", weight: "semibold", tone: "muted" }),
        ui.text(String(files.length), { key: "files-count", size: "small", tone: "faint", grow: 1 }),
        ui.text(`+${lineCount(added)}`, { key: "files-added", size: "small", tone: "success" }),
        ui.text(`−${lineCount(removed)}`, { key: "files-removed", size: "small", tone: "danger" }),
      ], { key: "files-head-row", gap: 6 })], { key: "files-head", variant: "ghost", gap: 0 }));
      // The first files, the rest summed up in a row that shows them.
      const shown = s.allPrFiles ? files.slice(0, 300) : files.slice(0, PR_FILES_SHOWN);
      rows.push(ui.column(shown.map((f) => {
        const si = statusIcon(f.status);
        const btn = ui.button(sanitizeText(f.path || ""), {
          key: safeKey("pf", f.path || ""),
          icon: si.icon,
          tone: si.tone,
          variant: "ghost",
          size: "small",
          onTap: ["openPrFile", f.path || ""],
        });
        btn.badges(fileBadges(f, t));
        return btn;
      }), { key: "pr-files", gap: 1 }));
      if (files.length > shown.length) {
        rows.push(ui.card([ui.button(t("{count} more files", { count: files.length - shown.length }), {
          key: "pr-files-more",
          variant: "ghost",
          size: "small",
          onTap: ["showAllPrFiles"],
        })], { key: "pr-files-more-pad", variant: "ghost", gap: 0 }));
      }
    }

    // The description follows what is checked and changed, open while it
    // is short.
    const text = clipBody(sanitizeText(detail.body, true)).trim();
    if (text) {
      rows.push(ui.divider({ key: "body-div" }), ui.card([
        ui.collapsible(t("Description"), [ui.markdown(text, { key: "item-body" })], {
          key: "item-desc",
          icon: "file-text",
          checked: typeof s.descOpen === "boolean" ? s.descOpen : text.length <= 600,
          onChange: ["toggleDesc"],
        }),
      ], { key: "item-body-pad", variant: "ghost", gap: 0 }));
    }

    if (it.kind !== "run") {
      const comments = Array.isArray(detail.comments) ? detail.comments : [];
      rows.push(ui.divider({ key: "conv-div" }), sectionTitle(ui, "conv-head", t("Conversation"), comments.length));
      comments.forEach((c, i) => rows.push(renderComment(ui, t, c, i)));
      rows.push(renderComposer(s, ui, ctx, it));
    }
    if (it.err) rows.push(note(ui, "item-err", sanitizeText(it.err), "danger"));
    body = ui.column(rows, { key: "item-rows", gap: 0 });
  }
  return ui.column([
    head,
    ui.divider({ key: "item-div" }),
    ui.scroll([body], { key: "item-scroll", grow: 1, gap: 0 }),
  ], { key: "forge-item", grow: 1, gap: 0 });
}
