// Status lines between the toolbar and main body:
// - Forge PR & CI status line (matching internal/gui/forge.go:1087-1118)
// - Busy spinner / dismissible git output note (matching gitops.go:250-264)
// - Conflict / in-progress operation banner (matching gitactions.go:345-392)

import type { AutoFixEvent, AutoFixRecord, ForgePR, PanelState, ScopeContext, Tone, Translator, Ui, UiBadge, UiNode } from "../types.js";
import type { Message } from "@mako/plugin";
import { MAX_AUTO_RUNS, autoFixAvailable, isPrOpen } from "../autofix.js";
import { forgeIcon, forgeLabel } from "../forge.js";
import { ago, shortHash } from "../i18n.js";
import { ephemeralOf, isDefaultBranch, isRepo, safeKey, sanitizeText, truncateRunes } from "../state.js";

type DisplayAutoFix = Omit<AutoFixRecord, "phase"> & {
  phase: AutoFixRecord["phase"] | "waiting_ci" | "waiting_session" | "paused";
};

type IconTone = { icon: string; tone: Tone };

function prIconInfo(state: string | undefined): IconTone {
  switch (String(state || "").toUpperCase()) {
    case "MERGED":
      return { icon: "git-merge", tone: "accent" };
    case "CLOSED":
      return { icon: "git-pull-request", tone: "danger" };
    case "DRAFT":
      return { icon: "git-pull-request", tone: "faint" };
    default:
      return { icon: "git-pull-request", tone: "success" };
  }
}

function checkRollup(checks: string | undefined): (IconTone & { labelKey: string }) | null {
  switch (String(checks || "").toLowerCase()) {
    case "success":
      return { icon: "circle-check", tone: "success", labelKey: "Passed" };
    case "failure":
      return { icon: "circle-x", tone: "danger", labelKey: "Failed" };
    case "pending":
      return { icon: "loader-circle", tone: "warning", labelKey: "Running" };
    default:
      return null;
  }
}

// autoFixLook is how an enabled Auto-fix shows in each phase: the forge line
// button's badge, and the strip's icon, tone, and headline.
function autoFixLook(af: DisplayAutoFix, t: Translator): IconTone & { badge: string; headline: string } {
  const count = { used: af.attempts, max: af.maxAttempts };
  switch (af.phase) {
    case "starting":
      return { icon: "loader-circle", tone: "warning", badge: t("Working"), headline: t("Auto-fix: starting an agent") };
    case "asking":
      return { icon: "clock", tone: "warning", badge: t("Waiting"), headline: t("Auto-fix: waiting for you to allow the agent") };
    case "fixing":
      return {
        icon: "loader-circle",
        tone: "warning",
        badge: t("Working"),
        headline: af.lastTrigger === "reviews"
          ? t("Auto-fix: addressing review comments")
          : t("Auto-fix: fixing CI ({used}/{max})", count),
      };
    case "waiting_ci":
      return { icon: "clock", tone: "warning", badge: t("On"), headline: t("Auto-fix: waiting for CI") };
    case "waiting_session":
      return { icon: "clock", tone: "warning", badge: t("On"), headline: t("Auto-fix: waiting for the agent to finish its turn") };
    case "paused":
      return {
        icon: "shield-alert",
        tone: "warning",
        badge: t("Paused"),
        headline: af.pauseReason === "runs"
          ? t("Auto-fix: paused after {count} fixes", { count: MAX_AUTO_RUNS })
          : t("Auto-fix: CI fixes paused ({used}/{max})", count),
      };
    case "error":
      return { icon: "shield-alert", tone: "danger", badge: t("Error"), headline: t("Auto-fix: needs attention") };
    default: {
      let headline = t("Auto-fix: on");
      if (af.fixCi && af.fixReviews) headline = t("Auto-fix: watching CI and reviews");
      else if (af.fixCi) headline = t("Auto-fix: watching CI");
      else if (af.fixReviews) headline = t("Auto-fix: watching reviews");
      return { icon: "sparkles", tone: "accent", badge: t("On"), headline };
    }
  }
}

function renderAutoFixButton(af: AutoFixRecord | null, ui: Ui, t: Translator, number = 0) {
  const on = af && af.enabled;
  const look = on ? autoFixLook(af, t) : null;
  // Of a branch with several pull requests, the button names the one it is
  // for.
  const btn = ui.button(number > 0 ? t("Auto-fix #{number}", { number }) : t("Auto-fix"), {
    key: "forge-autofix",
    icon: look ? look.icon : "sparkles",
    tone: look ? look.tone : "muted",
    variant: "ghost",
    size: "small",
    placeholder: look ? look.headline : t("Fix failing checks and review comments automatically"),
    onTap: ["toggleAutoFix"],
  });
  if (look) btn.badges([{ text: look.badge, tone: look.tone, variant: "soft" }]);
  return btn;
}

export function formatBackgroundCheck(af: Partial<Pick<AutoFixRecord, "lastBgCheckAt" | "lastBgResult" | "lastBgSummary">> | null, t: Translator) {
  if (!af || !(Number(af.lastBgCheckAt) > 0)) return "";
  const when = ago(new Date(Number(af.lastBgCheckAt)).toISOString(), t);
  const summary = sanitizeText(af.lastBgSummary || "");
  let result = "";
  switch (af.lastBgResult) {
    case "dispatched":
      result = summary ? t("sent fix ({summary})", { summary }) : t("sent a fix");
      break;
    case "nothing_to_fix":
      result = t("no new issues");
      break;
    case "ci_pending":
      result = t("waiting for CI");
      break;
    case "session_busy":
      result = t("waiting for agent");
      break;
    case "in_flight":
    case "starting":
      result = t("fix in progress");
      break;
    case "paused":
    case "held":
      result = t("paused");
      break;
    case "pr_closed":
      result = summary || t("PR closed");
      break;
    case "backoff":
      result = t("backing off after forge error");
      break;
    case "wrong_branch":
      result = summary ? t("skipped ({summary})", { summary: truncateRunes(summary, 80) }) : t("different branch checked out");
      break;
    case "not_repo":
    case "repo_unavailable":
      result = t("repository unavailable");
      break;
    case "external_pr":
      result = t("skipped external PR");
      break;
    case "yolo_skipped":
      result = t("skipped YOLO session");
      break;
    case "git_error":
      result = summary ? t("git error ({error})", { error: truncateRunes(summary, 80) }) : t("git error");
      break;
    case "detail_error":
    case "error":
      result = summary ? t("forge error ({error})", { error: truncateRunes(summary, 80) }) : t("forge error");
      break;
    default:
      result = t("checked");
      break;
  }
  return when
    ? t("Background check ({when}): {result}", { when, result })
    : t("Background check: {result}", { result });
}

const MAX_AF_TIMELINE_EVENTS = 15;

export function renderAutoFixTimeline(
  rawEvents: readonly AutoFixEvent[] | null | undefined,
  open: boolean,
  toggleAction: Message,
  ui: Ui,
  t: Translator,
  keyPrefix: string,
): UiNode | null {
  const all = Array.isArray(rawEvents) ? rawEvents : [];
  if (all.length === 0) return null;
  const shown = all.slice(-MAX_AF_TIMELINE_EVENTS).reverse();
  const rows = shown.map((ev, idx) => {
    const when = ago(ev.at, t);
    const text = when ? `${sanitizeText(ev.summary || "")} (${when})` : sanitizeText(ev.summary || "");
    const icon = ev.kind === "undo" ? "undo-2" : ev.ok ? "circle-check" : "circle-x";
    const tone: Tone = ev.kind === "undo" ? "accent" : ev.ok ? "success" : "danger";
    const rowKids: UiNode[] = [
      ui.icon(icon, {
        key: safeKey(`${keyPrefix}-ic`, `${idx}-${ev.at}`),
        size: "small",
        tone,
      }),
      ui.text(text, {
        key: safeKey(`${keyPrefix}-tx`, `${idx}-${ev.at}`),
        size: "small",
        tone: ev.ok ? "muted" : "danger",
        grow: 1,
      }),
    ];
    if (ev.sessionId) {
      rowKids.push(ui.button(truncateRunes(sanitizeText(ev.sessionName || t("Session")), 16), {
        key: safeKey(`${keyPrefix}-sess`, `${idx}-${ev.at}`),
        icon: "bot",
        variant: "ghost",
        size: "small",
        tone: "accent",
        placeholder: t("Open the Auto-fix session"),
        onTap: ["openAutoFixSession", ev.sessionId],
      }));
    }
    return ui.row(rowKids, { key: safeKey(`${keyPrefix}-ev`, `${idx}-${ev.at}`), gap: 6 });
  });
  return ui.collapsible(t("Activity ({count})", { count: all.length }), [
    ui.column(rows, { key: `${keyPrefix}-list`, gap: 4 }),
  ], {
    key: `${keyPrefix}-activity`,
    checked: open,
    onChange: toggleAction,
  });
}

function renderAutoFixStrip(s: PanelState, ui: Ui, ctx: ScopeContext) {
  const f = s.forge;
  const af: DisplayAutoFix | null = s.autofix;
  if (!f || !f.hasPr || !f.prNumber || !af) return null;
  if (!af.enabled && af.phase !== "error") return null;

  const t = ctx.t;
  const look = autoFixLook(af, t);
  const headRow = [
    ui.icon(look.icon, { key: "af-icon", size: "small", tone: look.tone }),
    ui.text(look.headline, { key: "af-status", size: "small", weight: "medium", tone: look.tone, grow: 1 }),
  ];

  if (af.activeSessionId) {
    headRow.push(ui.button(truncateRunes(sanitizeText(af.activeSessionName || t("Session")), 18), {
      key: "af-session",
      icon: "bot",
      variant: "ghost",
      size: "small",
      tone: "accent",
      placeholder: t("Open the Auto-fix session"),
      onTap: ["openAutoFixSession", af.activeSessionId],
    }));
  }

  if (af.phase === "paused" || (af.phase === "error" && af.hold)) {
    headRow.push(ui.button(t("Reset"), {
      key: "af-reset",
      variant: "ghost",
      size: "small",
      placeholder: t("Start the attempts again"),
      onTap: ["resetAutoFix"],
    }));
  }

  if (af.undo) {
    headRow.push(ui.button(t("Undo last action"), {
      key: "af-undo",
      icon: "undo-2",
      variant: "ghost",
      size: "small",
      placeholder: t("Restore Auto-fix state from before the last fix"),
      onTap: ["undoAutoFix"],
    }));
  }

  headRow.push(
    ui.button("", {
      key: "af-fix-now",
      icon: "send-horizontal",
      variant: "ghost",
      size: "small",
      placeholder: t("Fix now"),
      disabled: af.phase === "starting" || af.phase === "asking",
      onTap: ["fixNow"],
    }),
    ui.button("", {
      key: "af-settings",
      icon: "sliders-horizontal",
      variant: "ghost",
      size: "small",
      placeholder: t("Auto-fix settings"),
      onTap: ["openAutoFixSettings"],
    }),
    ui.button("", {
      key: "af-off",
      icon: "x",
      variant: "ghost",
      size: "small",
      placeholder: t("Turn off Auto-fix"),
      onTap: ["disableAutoFix"],
    }),
  );

  const cardKids = [ui.row(headRow, { key: "af-row", gap: 4 })];
  if (af.lastError) {
    cardKids.push(ui.text(sanitizeText(af.lastError), { key: "af-detail", size: "small", tone: "danger" }));
  } else if (af.lastSummary) {
    cardKids.push(ui.text(t("Last sent: {summary}", { summary: sanitizeText(af.lastSummary) }), {
      key: "af-detail",
      size: "small",
      tone: "muted",
    }));
  } else if (af.enabled) {
    cardKids.push(ui.text(t("A failing check or a new review comment goes to this folder's agent session."), {
      key: "af-detail",
      size: "small",
      tone: "muted",
    }));
  }
  const bgCheck = formatBackgroundCheck(af, t);
  if (bgCheck) {
    cardKids.push(ui.text(bgCheck, { key: "af-bg-check", size: "small", tone: "faint" }));
  }
  const timeline = renderAutoFixTimeline(
    af.events,
    Boolean(ephemeralOf(s).afActivityOpen),
    ["toggleAutoFixActivity"],
    ui,
    t,
    "af-strip",
  );
  if (timeline) {
    cardKids.push(timeline);
  }

  return ui.card([
    ui.card(cardKids, { key: "af-card", variant: "soft", tone: look.tone, gap: 4 }),
  ], { key: "af-strip", variant: "ghost", gap: 0 });
}

// statusButton is a status said in its tone, icon and label both, that
// opens what it is the status of.
function statusButton(ui: Ui, key: string, look: IconTone, label: string, onTap: Message, tip?: string) {
  const row = ui.row([
    ui.icon(look.icon, { key: "ic", size: "small", tone: look.tone, placeholder: tip || undefined }),
    ui.text(label, { key: "label", size: "small", tone: look.tone }),
  ], { key, size: "small", gap: 4, onTap });
  return row;
}

// reviewLook is how a pull request's review decision shows, null for none.
function reviewLook(review: string | undefined): (IconTone & { labelKey: string }) | null {
  switch (review) {
    case "approved":
      return { icon: "check", tone: "success", labelKey: "Approved" };
    case "changes-requested":
      return { icon: "file-diff", tone: "danger", labelKey: "Changes requested" };
    case "review-required":
      return { icon: "clock", tone: "warning", labelKey: "Review required" };
    default:
      return null;
  }
}

// renderPRRow is one of a branch's several pull requests: tapped, the panel
// acts on it; its open button opens it.
function renderPRRow(pr: ForgePR, picked: boolean, ui: Ui, t: Translator) {
  const n = pr.number;
  const params = n === undefined ? undefined : { number: n };
  const pi = prIconInfo(pr.draft && pr.state === "open" ? "DRAFT" : pr.state);
  const title = truncateRunes(sanitizeText(pr.title || ""), 60);
  const btn = ui.button(`#${n} ${title}`.trim(), {
    key: `forge-pr-${n}`,
    icon: pi.icon,
    tone: pi.tone,
    variant: picked ? "secondary" : "ghost",
    weight: picked ? "medium" : undefined,
    size: "small",
    grow: 1,
    placeholder: t("Use #{number} for Auto-fix and checks", params),
    onTap: ["pickPR", n],
  });
  const badges: UiBadge[] = [];
  if (pr.state === "merged") badges.push({ text: t("Merged"), tone: "accent", variant: "soft" });
  else if (pr.state === "closed") badges.push({ text: t("Closed"), tone: "danger", variant: "soft" });
  else if (pr.draft) badges.push({ text: t("Draft"), tone: "muted", variant: "soft" });
  if (pr.base) badges.push({ text: t("into {base}", { base: truncateRunes(sanitizeText(pr.base), 24) }), tone: "muted", variant: "soft" });
  if (pr.fork && pr.headOwner) {
    badges.push({ text: truncateRunes(sanitizeText(pr.headOwner), 24), tone: "muted", variant: "soft", icon: "git-fork" });
  } else if (pr.author) {
    badges.push({ text: truncateRunes(sanitizeText(pr.author), 24), tone: "muted", variant: "soft", icon: "user" });
  }
  const roll = checkRollup(pr.checks);
  if (roll) badges.push({ text: t(roll.labelKey), tone: roll.tone, variant: "soft", icon: roll.icon });
  const rv = reviewLook(pr.review);
  if (rv) badges.push({ text: t(rv.labelKey), tone: rv.tone, variant: "soft", icon: rv.icon });
  if (badges.length > 0) btn.badges(badges);
  return ui.row([
    btn,
    ui.button("", {
      key: `forge-pr-open-${n}`,
      icon: "external-link",
      variant: "ghost",
      size: "small",
      placeholder: t("Open #{number}", params),
      onTap: ["openForgePR", n],
    }),
  ], { key: `forge-pr-row-${n}`, gap: 2 });
}

// renderForgeLine is the repository's line on its forge, always in view: the
// branch's pull request and its checks, with Auto-fix, or, with none, the
// forge, the branch's runs, and opening a pull request. Each opens in the
// panel's forge tabs.
export function renderForgeLine(s: PanelState, ui: Ui, ctx: ScopeContext): UiNode | null {
  if (!isRepo(s) || !s.forge || !s.forge.forge) return null;
  const t = ctx.t;
  const f = s.forge;
  const parts = [];
  const prs = Array.isArray(f.prs) ? f.prs : [];
  const hasPr = f.hasPr && (f.prNumber ?? 0) > 0;
  const several = hasPr && prs.length > 1;

  if (several) {
    // A branch with several pull requests: their count folds the list of
    // them below, where each is picked to act on, or opened.
    parts.push(ui.button(t("{count} pull requests", { count: prs.length }), {
      key: "forge-prs-toggle",
      icon: s.prsOpen ? "chevron-down" : "chevron-right",
      variant: "ghost",
      size: "small",
      grow: 1,
      placeholder: t("Show or hide the branch's pull requests"),
      onTap: ["togglePRList"],
    }));
  } else if (hasPr) {
    const pi = prIconInfo(f.prState);
    const title = truncateRunes(sanitizeText(f.prTitle || ""), 60);
    const prBtn = ui.button(`#${f.prNumber} ${title}`.trim(), {
      key: "forge-pr",
      icon: pi.icon,
      tone: pi.tone,
      variant: "ghost",
      size: "small",
      grow: 1,
      onTap: ["openItem", "pr", f.prNumber],
    });
    parts.push(prBtn);
    // One status for the pull request: its checks, opening it.
    const roll = checkRollup(f.prChecks) || checkRollup(f.runsState);
    if (roll) {
      parts.push(statusButton(ui, "forge-runs", roll, t(roll.labelKey), ["openItem", "pr", f.prNumber]));
    }
  } else {
    const where = String(f.url || "").replace(/^https?:\/\//, "");
    parts.push(
      ui.icon(where ? "globe" : forgeIcon(f.forge), { key: "forge-icon", size: "small", tone: "muted" }),
      ui.text(where ? sanitizeText(where) : forgeLabel(f.forge), { key: "forge-name", size: "small", tone: "muted", grow: 1 }),
    );
  }

  if (f.runs && f.runs > 0 && !hasPr) {
    const roll = checkRollup(f.runsState) || { icon: "circle-slash", tone: "muted" as const, labelKey: "Actions" };
    const tip = f.runHead
      ? t("{count} runs of {head}", { count: f.runs, head: shortHash(f.runHead) })
      : t("Actions");
    const runId = f.runId;
    parts.push(statusButton(ui, "forge-runs", roll, t(roll.labelKey),
      runId ? ["openItem", "run", runId] : ["setView", t("Actions")], tip));
  }

  // The default branch is where pull requests go, not one to open them from.
  if (!hasPr && !isDefaultBranch(s.status)) {
    parts.push(ui.button(t("Create pull request"), {
      key: "forge-create-pr",
      icon: "git-pull-request",
      variant: "ghost",
      size: "small",
      weight: "medium",
      onTap: ["askCreatePR"],
    }));
  }

  // Auto-fix sends to this node's sessions: a peer's folder has none here.
  const autoFix = hasPr && isPrOpen(f.prState) && autoFixAvailable(ctx);
  const strip = autoFix ? renderAutoFixStrip(s, ui, ctx) : null;
  // Once on, Auto-fix has its strip below; off, the line offers it.
  if (autoFix && !strip) {
    parts.push(renderAutoFixButton(s.autofix, ui, t, several ? f.prNumber : 0));
  }

  const rows = [ui.row(parts, { key: "forge-row", gap: 4 })];
  if (several && s.prsOpen) {
    rows.push(ui.column(prs.map((pr) => renderPRRow(pr, pr.number === f.prNumber, ui, t)), { key: "forge-prs", gap: 1 }));
  }
  const colKids = [
    ui.card([
      ui.card(rows, { key: "forge-box", variant: "soft", size: "small", gap: several && s.prsOpen ? 2 : 0 }),
    ], { key: "forge-pad", variant: "ghost", gap: 0 }),
  ];
  if (strip) colKids.push(strip);

  return ui.column(colKids, { key: "forge-line", gap: 0 });
}

export function renderStatusLine(s: PanelState, ui: Ui, ctx: ScopeContext): UiNode | null {
  const t = ctx.t;
  if (s.busy) {
    return ui.column([
      ui.card([
        ui.row([
          ui.progress(0, { key: "busy-spinner", variant: "spinner", text: s.busy }),
        ], { key: "busy-row", gap: 6 }),
      ], { key: "busy-pad", variant: "ghost", gap: 0 }),
      ui.divider({ key: "busy-div" }),
    ], { key: "status-line", gap: 0 });
  }
  if (!s.note || !s.note.text) return null;
  const ok = !s.note.err && !s.note.authRetry;
  const noteRow = [];
  // What went well is said in a line under the header, and goes soon;
  // what failed stays, as git said it, until dismissed.
  if (ok) noteRow.push(ui.icon("check", { key: "note-ok", size: "small", tone: "success" }));
  noteRow.push(ui.text(sanitizeText(s.note.text, true), {
    key: "note-text",
    size: "small",
    tone: s.note.err ? "danger" : "muted",
    grow: 1,
  }));
  if (s.note.authRetry) {
    noteRow.push(ui.button(t("Authenticate…"), {
      key: "note-auth",
      icon: "lock",
      variant: "outline",
      size: "small",
      onTap: ["askAuth"],
    }));
  }
  noteRow.push(ui.button("", {
    key: "note-dismiss",
    icon: "x",
    variant: "ghost",
    size: "small",
    placeholder: t("Dismiss"),
    onTap: ["dismissNote"],
  }));
  const line = ui.card([
    ui.row(noteRow, { key: "note-row", gap: 6 }),
  ], { key: "note-pad", variant: "ghost", gap: 0 });
  return ui.column(ok ? [line] : [line, ui.divider({ key: "note-div" })], { key: "status-line", gap: 0 });
}

export function renderOperationBanner(s: PanelState, ui: Ui, ctx: ScopeContext): UiNode | null {
  if (!isRepo(s) || !s.status?.operation) return null;
  const t = ctx.t;
  const op = s.status.operation;
  const names: Record<string, string> = {
    "merge": t("A merge"),
    "rebase": t("A rebase"),
    "cherry-pick": t("A cherry-pick"),
    "revert": t("A revert"),
  };
  const what = names[op] || op;
  const files = s.status.files || [];
  const conflicts = files.filter((f) => f.status === "conflicted").length;
  const headline = conflicts > 0
    ? (conflicts === 1
      ? t("{what} stopped on 1 conflict.", { what })
      : t("{what} stopped on {count} conflicts.", { what, count: conflicts }))
    : t("{what} is under way.", { what });
  const msgKids = [
    ui.text(headline, { key: "op-msg", weight: "semibold" }),
  ];
  if (conflicts > 0) {
    msgKids.push(ui.text(t("Resolve them, then continue, or abort."), { key: "op-hint", size: "small", tone: "muted" }));
  }
  const busy = Boolean(s.busy);

  return ui.column([
    ui.card([
      ui.card([
        ui.row([
          ui.icon("shield-alert", { key: "op-icon", size: "large", tone: "warning" }),
          ui.column(msgKids, { key: "op-msg-col", grow: 1, gap: 1 }),
          ui.row([
            ui.button(t("Abort"), {
              key: "op-abort",
              variant: "ghost",
              weight: "medium",
              disabled: busy,
              onTap: ["askAbort"],
            }),
            ui.button(t("Continue"), {
              key: "op-continue",
              variant: "primary",
              weight: "semibold",
              disabled: busy || conflicts > 0,
              onTap: ["continueOp"],
            }),
          ], { key: "op-actions", gap: 4 }),
        ], { key: "op-head", gap: 10 }),
      ], { key: "op-card", variant: "soft", tone: "warning", gap: 0 }),
    ], { key: "op-pad", variant: "ghost", gap: 0 }),
  ], { key: "op-banner", gap: 0 });
}
