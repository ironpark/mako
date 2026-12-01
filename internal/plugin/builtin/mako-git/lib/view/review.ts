// What reviewing a pull request shows of it: its files with what the reader
// viewed, the stack it is one of, and the review guide an agent wrote.

import type { ForgeServiceViewResponse, GitFile, PanelState, ScopeContext, StackInfo, Tone, Translator, Ui, UiNode } from "../types.js";
import type { Message, NodeOptions } from "@mako/plugin";
import { checksLook, clip, stateLook } from "../forge.js";
import { ago, shortHash } from "../i18n.js";
import { isViewed } from "../review.js";
import { isRepo, safeKey, sanitizeText, stack } from "../state.js";
import { countTexts, statusLetter } from "./changes.js";
import { note, sectionTitle } from "./parts.js";

type ReviewState = PanelState & {
  allPrFiles?: boolean;
  viewedOpen?: boolean;
  guideOpen?: Record<string, boolean>;
};

export interface DisplayGuide {
  pr: number;
  status: string;
  asked: boolean;
  agent?: string;
  err: string;
  rec?: {
    head: string;
    at: number;
    agent: string;
    guide: { summary: string; sections: GuideSection[] };
  } | null;
}

interface GuideSection {
  title: string;
  kind: string;
  other?: boolean;
  explain: string;
  focus: string[];
  files: string[];
}

// PR_FILES_SHOWN is how many of a pull request's files not viewed show
// before the rest are summed up.
const PR_FILES_SHOWN = 4;

// FILE_ROWS bounds the rows of files a pull request's detail shows, its
// files, those viewed and its guide's together: each row is up to 7 nodes,
// keeping the combined tree (checks + stack + guide + files + comments)
// safely below uiblock.maxNodes (2,000). What is folded is not built.
const FILE_ROWS = 100;

// rowBudget is what a detail's renderers take their rows of files from.
export function rowBudget() {
  return { left: FILE_ROWS };
}

// take is as many of list as budget has room for left, taken from it.
function take<T>(budget: ReturnType<typeof rowBudget>, list: T[]) {
  const n = Math.min(list.length, Math.max(budget.left, 0));
  budget.left -= n;
  return list.slice(0, n);
}

function moreRow(ui: Ui, t: Translator, key: string, count: number, onTap: Message | null) {
  const opts: NodeOptions = { key, size: "small" };
  if (onTap) opts.onTap = onTap;
  return ui.row([
    ui.text(t("{count} more files", { count }), { key: "label", size: "small", tone: "muted", grow: 1 }),
  ], opts);
}

// Files -----------------------------------------------------------------------

function fileRow(s: PanelState, ui: Ui, t: Translator, n: number, f: GitFile, canMark: boolean) {
  const path = String(f.path || "");
  const viewed = canMark && isViewed(s, n, f);
  const st = statusLetter(f.status);
  const kids = [];
  if (canMark) {
    kids.push(ui.checkbox(viewed ? "on" : "off", "", {
      key: "vw",
      size: "small",
      placeholder: t("Viewed"),
      onChange: ["toggleViewed", path],
    }));
  }
  kids.push(
    ui.text(st.letter, { key: "st", variant: "mono", size: "small", tone: st.tone }),
    ui.text(sanitizeText(path), { key: "path", grow: 1, tone: viewed ? "muted" : undefined }),
  );
  if (canMark && !viewed && f.viewed === "DISMISSED") {
    kids.push(ui.pill(t("Changed since viewed"), { key: "dismissed", variant: "soft", tone: "warning" }));
  }
  if (f.binary) kids.push(ui.text(t("binary"), { key: "bin", size: "small", tone: "faint" }));
  else kids.push(...countTexts(ui, "n", f.added, f.removed));
  return ui.row(kids, { key: safeKey("pf", path), size: "small", gap: 8, onTap: ["openPrFile", path] });
}

// renderPrFiles are a pull request's files: those the reader has not
// viewed first, the first few and the rest summed up, then those viewed,
// folded. A file a push changed since it was viewed is not viewed again.
export function renderPrFiles(s: ReviewState, ui: Ui, ctx: ScopeContext, detail: ForgeServiceViewResponse, budget = rowBudget()): UiNode[] {
  const t = ctx.t;
  const files = Array.isArray(detail.files) ? detail.files : [];
  if (files.length === 0) return [];
  const n = Number(detail.item?.number) || 0;
  const canMark = n > 0 && (detail.ops || []).includes("file_viewed");
  let added = 0;
  let removed = 0;
  for (const f of files) {
    added += Number(f.added) || 0;
    removed += Number(f.removed) || 0;
  }
  const viewed = canMark ? files.filter((f) => isViewed(s, n, f)) : [];
  const left = canMark ? files.filter((f) => !isViewed(s, n, f)) : files;
  const trailing = [];
  if (canMark) {
    trailing.push(ui.text(t("{done}/{all} viewed", { done: viewed.length, all: files.length }), { key: "files-viewed", size: "small", tone: "muted" }));
  }
  trailing.push(
    ui.text(`+${added}`, { key: "files-added", variant: "mono", size: "small", tone: "success" }),
    ui.text(`−${removed}`, { key: "files-removed", variant: "mono", size: "small", tone: "danger" }),
  );
  if (canMark && left.length > 0) {
    trailing.push(ui.button("", {
      key: "files-all-viewed",
      icon: "check",
      variant: "ghost",
      size: "small",
      placeholder: t("Mark all viewed"),
      onTap: ["markAllViewed"],
    }));
  }
  const rows = [ui.divider({ key: "files-div" }), sectionTitle(ui, "files-head", t("Files"), files.length, trailing)];
  const shown = take(budget, s.allPrFiles ? left : left.slice(0, PR_FILES_SHOWN));
  const fileRows = shown.map((f) => fileRow(s, ui, t, n, f, canMark));
  if (left.length > shown.length) {
    fileRows.push(moreRow(ui, t, "pr-files-more", left.length - shown.length, s.allPrFiles ? null : ["showAllPrFiles"]));
  }
  if (fileRows.length > 0) rows.push(stack(ui, fileRows, { key: "pr-files" }));
  if (viewed.length > 0) {
    // Built only while open.
    const open = s.viewedOpen === true;
    const some = open ? take(budget, viewed) : [];
    const kids = some.map((f) => fileRow(s, ui, t, n, f, canMark));
    if (open && viewed.length > some.length) kids.push(moreRow(ui, t, "pr-viewed-more", viewed.length - some.length, null));
    rows.push(ui.collapsible(t("Viewed {count}", { count: viewed.length }), open ? [
      stack(ui, kids, { key: "pr-viewed-rows" }),
    ] : [], {
      key: "pr-viewed",
      icon: "check",
      checked: s.viewedOpen === true,
      onChange: ["toggleViewedFiles"],
    }));
  }
  rows.push(ui.text("", { key: "files-end", size: "small" }));
  return rows;
}

// Stacks ----------------------------------------------------------------------

// renderStack is the stack pull request detail is one of, st: its pull
// requests top first down to the branch the bottom merges into, each
// opened by a tap, and what moves the stack.
export function renderStack(s: PanelState, ui: Ui, ctx: ScopeContext, detail: ForgeServiceViewResponse, st: StackInfo): UiNode[] {
  const t = ctx.t;
  const me = Number(detail.item?.number);
  const ops = Array.isArray(detail.ops) ? detail.ops : [];
  const busy = Boolean(s.busy);
  const rows = [...st.prs].reverse().map((p) => {
    const n = Number(p.number) || 0;
    const look = stateLook(p, t);
    const roll = checksLook(p.checks, t);
    const kids = [
      ui.icon(look.icon, { key: "state", size: "small", tone: look.tone as Tone, placeholder: look.label }),
      ui.text(`#${n}`, { key: "num", variant: "mono", size: "small", tone: "muted" }),
      ui.text(clip(sanitizeText(p.title || p.head || ""), 120), { key: "title", grow: 1, weight: n === me ? "semibold" : undefined }),
    ];
    if (n === me) kids.push(ui.pill(t("This one"), { key: "me", variant: "soft", tone: "accent" }));
    if (roll) kids.push(ui.icon(roll.icon, { key: "checks", size: "small", tone: roll.tone as Tone, placeholder: roll.label }));
    const opts: NodeOptions = { key: `st-${n}`, size: "small", gap: 8 };
    if (n !== me) opts.onTap = ["openItem", "pr", n];
    return ui.row(kids, opts);
  });
  rows.push(ui.row([
    ui.icon("git-branch", { key: "icon", size: "small", tone: "muted" }),
    ui.text(clip(sanitizeText(st.base), 60), { key: "base", variant: "mono", size: "small", tone: "muted", grow: 1 }),
  ], { key: "st-base", size: "small", gap: 8 }));
  const acts = [
    ui.menu(t("Restack"), [
      ui.menuItem(t("Restack"), { key: "restack", disabled: busy || !isRepo(s), onTap: ["askRestack", false] }),
      ui.menuItem(t("Restack and push"), { key: "restack-push", disabled: busy || !isRepo(s), onTap: ["askRestack", true] }),
    ], { key: "stack-restack", variant: "outline", icon: "layers", placeholder: t("Rebase each branch onto the one below it") }),
  ];
  if (ops.includes("stack_merge") && st.index > 0 && String(detail.item?.state).toUpperCase() === "OPEN") {
    acts.push(ui.button(t("Merge up to #{number}…", { number: me }), {
      key: "stack-merge",
      variant: "outline",
      size: "small",
      disabled: busy,
      onTap: ["askMerge", true],
    }));
  }
  return [
    ui.divider({ key: "stack-div" }),
    sectionTitle(ui, "stack-head", t("Stack"), st.prs.length),
    stack(ui, rows, { key: "stack-rows" }),
    ui.card([ui.wrap(acts, { key: "stack-acts", gap: 6 })], { key: "stack-acts-pad", variant: "section", gap: 0 }),
  ];
}

// Review guides ---------------------------------------------------------------

const KIND_LOOK: Record<string, { icon: string; tone: Tone; label: string }> = {
  core: { icon: "circle-dot", tone: "accent", label: "Core" },
  design: { icon: "shield-alert", tone: "warning", label: "Look closely" },
  mechanical: { icon: "layers", tone: "muted", label: "Mechanical" },
  tests: { icon: "circle-check", tone: "success", label: "Tests" },
  docs: { icon: "file-text", tone: "muted", label: "Docs" },
  config: { icon: "tag", tone: "muted", label: "Config" },
};

// FOLDED are the kinds of section a guide shows folded: skimmed.
const FOLDED = new Set(["mechanical", "docs", "config"]);

function guideSection(s: ReviewState, ui: Ui, t: Translator, detail: ForgeServiceViewResponse, sec: GuideSection, i: number, budget: ReturnType<typeof rowBudget>) {
  const open = s.guideOpen && typeof s.guideOpen[String(i)] === "boolean" ? s.guideOpen[String(i)] : !FOLDED.has(sec.kind) && !sec.other;
  const n = Number(detail.item?.number) || 0;
  const look = KIND_LOOK[sec.kind] || KIND_LOOK.core;
  const files = new Map((detail.files || []).map((f) => [f.path, f]));
  const kids = [ui.wrap([
    ui.pill(t(look.label), { key: "kind", variant: "soft", tone: look.tone === "muted" ? "muted" : look.tone }),
    ui.text(t("{count} files", { count: sec.files.length }), { key: "count", size: "small", tone: "muted" }),
  ], { key: "meta", gap: 6 })];
  if (sec.explain) kids.push(ui.markdown(sec.explain, { key: "explain" }));
  if (sec.focus && sec.focus.length > 0) {
    kids.push(ui.markdown(sec.focus.map((f) => `- ${f}`).join("\n"), { key: "focus" }));
  }
  const some = open ? take(budget, sec.files) : [];
  if (some.length > 0 || sec.files.length > 0) {
    const fileRows = some.map((path) => {
      const f = files.get(path) || { path };
      const viewed = f.viewed !== undefined && isViewed(s, n, f);
      const rowKids = [
        ui.icon(viewed ? "check" : "file-text", { key: "ic", size: "small", tone: viewed ? "success" : "muted" }),
        ui.text(sanitizeText(path), { key: "path", grow: 1, size: "small", tone: viewed ? "muted" : undefined }),
      ];
      if (files.has(path)) rowKids.push(...countTexts(ui, "n", f.added, f.removed));
      return ui.row(rowKids, { key: safeKey("gf", path), size: "small", gap: 8, onTap: ["openPrFile", path] });
    });
    if (sec.files.length > some.length) fileRows.push(moreRow(ui, t, "files-more", sec.files.length - some.length, null));
    kids.push(stack(ui, fileRows, { key: "files" }));
  }
  kids.push(ui.row([
    ui.text("", { key: "sp", grow: 1 }),
    ui.button(t("Ask in a session…"), { key: "ask", variant: "ghost", size: "small", icon: "sparkles", onTap: ["askAboutSection", i] }),
  ], { key: "acts", gap: 6 }));
  const title = sec.other ? t("Other files") : sec.title;
  // Built only while open.
  return ui.collapsible(`${i + 1}. ${title}`, open ? [ui.column(kids, { key: "body", gap: 8 })] : [], {
    key: safeKey("gs", `${i}`),
    icon: look.icon,
    tone: look.tone === "muted" ? undefined : look.tone,
    checked: open,
    onChange: ["toggleGuideSection", i],
  });
}

// renderGuide is the review guide of the pull request detail shows: being
// written, failed, or written, at the head it was written at.
export function renderGuide(s: ReviewState, ui: Ui, ctx: ScopeContext, detail: ForgeServiceViewResponse, budget = rowBudget()): UiNode[] {
  const t = ctx.t;
  const n = Number(detail.item?.number) || 0;
  const g: DisplayGuide | null = s.guide && s.guide.pr === n ? s.guide : null;
  if (!g || (!g.rec && !g.status)) return [];
  const rows = [ui.divider({ key: "guide-div" })];
  if (g.status === "fetching" || g.status === "asking") {
    const text = g.status === "fetching"
      ? t("Fetching the pull request…")
      : g.asked
        ? t("Waiting for you to let {agent} write it…", { agent: g.agent || t("the agent") })
        : t("{agent} is reading the change and writing a review guide…", { agent: g.agent || t("An agent") });
    rows.push(sectionTitle(ui, "guide-head", t("Review guide"), 0));
    rows.push(ui.card([ui.row([
      ui.progress(0, { key: "spin", variant: "spinner", text }),
      ui.text("", { key: "sp", grow: 1 }),
      ui.button(t("Cancel"), { key: "cancel", variant: "ghost", size: "small", onTap: ["cancelGuide"] }),
    ], { key: "guide-busy-row", gap: 8 })], { key: "guide-busy", variant: "section", gap: 0 }));
    return rows;
  }
  if (g.status === "error") {
    rows.push(sectionTitle(ui, "guide-head", t("Review guide"), 0, [
      ui.button(t("Try again"), { key: "guide-retry", variant: "ghost", size: "small", icon: "refresh-cw", onTap: ["reviewGuide"] }),
    ]));
    rows.push(note(ui, "guide-err", sanitizeText(g.err || t("The agent could not write a review guide.")), "danger"));
    if (!g.rec) return rows;
  }
  const rec = g.rec;
  if (!rec || !rec.guide) return rows;
  if (g.status !== "error") {
    rows.push(sectionTitle(ui, "guide-head", t("Review guide"), rec.guide.sections.length, [
      ui.button("", { key: "guide-again", variant: "ghost", size: "small", icon: "refresh-cw", placeholder: t("Write it again"), onTap: ["reviewGuide"] }),
    ]));
  }
  const top = [];
  const about = [rec.agent, ago(rec.at ? new Date(rec.at).toISOString() : "", t), shortHash(rec.head)].filter(Boolean);
  const meta = [ui.text(about.map((x) => sanitizeText(x)).join(" · "), { key: "about", size: "small", tone: "muted", grow: 1 })];
  const head = detail.item && detail.item.headOid;
  if (head && rec.head && head !== rec.head) {
    meta.push(ui.pill(t("New commits since"), { key: "stale", variant: "soft", tone: "warning" }));
  }
  top.push(ui.row(meta, { key: "guide-meta", gap: 6 }));
  if (rec.guide.summary) top.push(ui.markdown(rec.guide.summary, { key: "guide-summary" }));
  rows.push(ui.card(top, { key: "guide-top", variant: "section", gap: 6 }));
  rows.push(ui.card(rec.guide.sections.map((sec, i) => guideSection(s, ui, t, detail, sec, i, budget)), { key: "guide-sections", variant: "section", gap: 4 }));
  return rows;
}
