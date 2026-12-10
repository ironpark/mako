// Declarative dialogs for name prompts (branch, stash, tag) and destructive
// confirmations (discard, drop stash, delete branch, detach, abort, continue).

import type { AutoFixDialog, AutoFixRecord, IssueCreateDialog, MergeDialog, PanelState, PrEditDialog, PullRequestDialog, ReleaseDialog, ScopeContext, Translator, Ui, UiNode } from "../types.js";
import { MAX_ATTEMPT_CHOICES } from "../autofix.js";
import { labelTone, parseCsvNames } from "../forge_filter.js";
import { shortHash } from "../i18n.js";
import { ephemeralOf, safeKey, sanitizeText } from "../state.js";
import { formatBackgroundCheck, renderAutoFixTimeline } from "./lines.js";

function renderAutoFixDialog(s: PanelState, d: AutoFixDialog, ui: Ui, ctx: ScopeContext) {
  const t = ctx.t;
  const af: Partial<AutoFixRecord> = s.autofix || {};
  const agentOptions = Array.isArray(d.agentOptions) && d.agentOptions.length > 0
    ? d.agentOptions
    : [{ value: "", label: t("Auto (default agent)") }];
  const optionLabels = agentOptions.map((o) => o.label);
  const currentOpt = agentOptions.find((o) => o.value === (d.preferredAgent || "")) || agentOptions[0];

  const children = [
    ui.toggle(Boolean(d.enabled), t("Auto-fix this pull request"), {
      key: "af-enabled",
      onChange: ["setAutoFixDialogField", "enabled"],
    }),
    ui.text(t("While the pull request is open, a check that fails or a new review comment goes to the agent session in this folder, or to a new agent. The agent pushes clear fixes and asks you about unclear comments. Closing the Git panel does not pause Auto-fix."), {
      key: "af-desc",
      size: "small",
      tone: "muted",
    }),
    ui.text(
      ctx && ctx.embedded
        ? t("This app is using the embedded daemon, so Auto-fix stops when you quit the app. Run a separate makod to keep watching after you close the app.")
        : t("Auto-fix keeps watching in the daemon with no window open. If you switch to the app's embedded daemon, Auto-fix stops when you quit the app."),
      {
        key: "af-daemon-note",
        size: "small",
        tone: "faint",
      },
    ),
    ui.text(
      d.defaultEnabled
        ? t("Auto-fix is on by default for new pull requests (Settings ▸ Plugins ▸ mako-git).")
        : t("To turn on Auto-fix by default for new pull requests, enable it in Settings ▸ Plugins ▸ mako-git."),
      {
        key: "af-default-note",
        size: "small",
        tone: "faint",
      },
    ),
    ui.column([
      ui.checkbox(d.fixCi ? "on" : "off", t("Fix failing CI checks"), {
        key: "af-fix-ci",
        onChange: ["setAutoFixDialogField", "fixCi"],
      }),
      ui.checkbox(d.fixReviews ? "on" : "off", t("Address review comments"), {
        key: "af-fix-reviews",
        onChange: ["setAutoFixDialogField", "fixReviews"],
      }),
      ui.checkbox(d.replyOnGitHub ? "on" : "off", t("Reply to the comments it addressed"), {
        key: "af-reply",
        onChange: ["setAutoFixDialogField", "replyOnGitHub"],
      }),
    ], { key: "af-triggers", gap: 6 }),
    ui.column([
      ui.checkbox(d.anyAuthor ? "on" : "off", t("Answer comments from people outside the repository"), {
        key: "af-any-author",
        onChange: ["setAutoFixDialogField", "anyAuthor"],
      }),
      ui.text(t("When this is off, only comments of the repository's owners, members, and collaborators, and of Claude's bot, start a fix. Forgejo and Gitea do not say who those are."), {
        key: "af-any-author-note",
        size: "small",
        tone: "muted",
      }),
      ui.checkbox(d.ownComments ? "on" : "off", t("Answer my own comments"), {
        key: "af-own",
        onChange: ["setAutoFixDialogField", "ownComments"],
      }),
      ui.checkbox(d.allowYolo ? "on" : "off", t("Let a new agent act without asking (YOLO)"), {
        key: "af-yolo",
        onChange: ["setAutoFixDialogField", "allowYolo"],
      }),
    ], { key: "af-trust", gap: 6 }),
    ui.row([
      ui.column([
        ui.text(t("CI fix attempts in a row"), { key: "af-max-lbl", size: "small", weight: "medium" }),
        ui.select(String(d.maxAttempts || 3), MAX_ATTEMPT_CHOICES.map(String), {
          key: "af-max-attempts",
          onChange: ["setAutoFixDialogField", "maxAttempts"],
        }),
      ], { key: "af-max-col", grow: 1, gap: 4 }),
      ui.column([
        ui.text(t("Agent for a new session"), { key: "af-agent-lbl", size: "small", weight: "medium" }),
        ui.select(currentOpt.label, optionLabels, {
          key: "af-agent",
          onChange: ["setAutoFixDialogField", "preferredAgentLabel"],
        }),
      ], { key: "af-agent-col", grow: 1, gap: 4 }),
    ], { key: "af-options-row", gap: 8 }),
    ui.text(t("Custom instructions"), { key: "af-inst-lbl", size: "small", weight: "medium" }),
    ui.textarea(d.instructions || "", {
      key: "af-instructions",
      size: "small",
      placeholder: t("For example: only fix lint and test failures, and run the tests before you push."),
      onChange: ["setAutoFixDialogField", "instructions"],
    }),
  ];

  const bgCheck = formatBackgroundCheck(af, t);
  if (bgCheck) {
    children.push(ui.text(bgCheck, { key: "af-dlg-bg-check", size: "small", tone: "muted" }));
  }

  const timeline = renderAutoFixTimeline(
    af.events,
    Boolean(ephemeralOf(s).afDialogActivityOpen),
    ["toggleAutoFixDialogActivity"],
    ui,
    t,
    "af-dlg",
  );
  if (timeline) {
    children.push(
      ui.divider({ key: "af-hist-div" }),
      timeline,
    );
  }

  const footer = [];
  if (af.undo) {
    footer.push(ui.button(t("Undo last action"), {
      key: "af-dlg-undo",
      icon: "undo-2",
      variant: "ghost",
      size: "small",
      onTap: ["undoAutoFix"],
    }));
  }
  if ((af.attempts ?? 0) > 0) {
    footer.push(ui.button(t("Reset attempts"), {
      key: "af-dlg-reset",
      variant: "ghost",
      size: "small",
      onTap: ["resetAutoFix"],
    }));
  }
  footer.push(
    ui.button(t("Fix now"), {
      key: "af-dlg-now",
      icon: "send-horizontal",
      variant: "outline",
      size: "small",
      onTap: ["fixNow"],
    }),
    ui.text("", { key: "dlg-spacer", grow: 1 }),
    ui.button(t("Cancel"), { key: "dlg-cancel", variant: "outline", onTap: ["closeDialog"] }),
    ui.button(t("Save"), { key: "dlg-save", variant: "primary", onTap: ["saveAutoFixSettings"] }),
  );
  children.push(ui.row(footer, { key: "dlg-actions", gap: 6 }));

  return ui.dialog(t("Auto-fix PR #{number}", { number: d.prNumber }), children, {
    key: "git-dialog",
    onChange: ["closeDialog"],
  });
}

// renderPullRequestDialog opens a pull request of the branch checked out.
function renderPullRequestDialog(s: PanelState, d: PullRequestDialog, ui: Ui, t: Translator) {
  const branch = (s.status && s.status.branch) || "";
  const kids = [
    ui.text(t("Title"), { key: "pr-title-lbl", size: "small", weight: "medium" }),
    ui.input(d.title || "", {
      key: "pr-title",
      placeholder: t("From the commits, when left empty"),
      onChange: ["setPrDialogField", "title"],
      onSubmit: ["submitPrDialog"],
    }),
    ui.text(t("Description"), { key: "pr-body-lbl", size: "small", weight: "medium" }),
    ui.textarea(d.body || "", {
      key: "pr-body",
      size: "small",
      placeholder: t("Optional"),
      onChange: ["setPrDialogField", "body"],
    }),
    ui.text(t("Base branch"), { key: "pr-base-lbl", size: "small", weight: "medium" }),
    ui.input(d.base || "", {
      key: "pr-base",
      placeholder: t("The repository's default branch"),
      onChange: ["setPrDialogField", "base"],
      onSubmit: ["submitPrDialog"],
    }),
    ui.checkbox(d.draft ? "on" : "off", t("Open as a draft"), {
      key: "pr-draft",
      onChange: ["setPrDialogField", "draft"],
    }),
    ui.text(branch
      ? t("{branch} is pushed first, its upstream set if it has none.", { branch: sanitizeText(branch) })
      : t("The branch is pushed first, its upstream set if it has none."), { key: "pr-note", size: "small", tone: "muted" }),
  ];
  if (d.confirmReplace) {
    kids.push(ui.row([
      ui.text(t("Replace the current title and description?"), { key: "pr-replace-msg", size: "small", tone: "warning", grow: 1 }),
      ui.button(t("Keep"), { key: "pr-replace-keep", variant: "ghost", size: "small", onTap: ["cancelPrDraftReplace"] }),
      ui.button(t("Replace"), { key: "pr-replace-ok", variant: "outline", size: "small", disabled: Boolean(s.busy || d.drafting), onTap: ["generatePrDraft", "force"] }),
    ], { key: "pr-replace-row", gap: 8 }));
  }
  if (d.err) kids.push(ui.text(sanitizeText(d.err), { key: "dlg-err", size: "small", tone: "danger" }));
  kids.push(ui.row([
    ui.button(d.drafting ? t("Generating…") : t("Generate"), {
      key: "pr-generate",
      variant: "outline",
      disabled: Boolean(s.busy || d.drafting),
      onTap: ["generatePrDraft"],
    }),
    ui.text("", { key: "dlg-spacer", grow: 1 }),
    ui.button(t("Cancel"), { key: "dlg-cancel", variant: "outline", onTap: ["closeDialog"] }),
    ui.button(t("Create pull request"), { key: "dlg-submit", variant: "primary", disabled: Boolean(s.busy || d.drafting), onTap: ["submitPrDialog"] }),
  ], { key: "dlg-actions", gap: 8 }));
  return ui.dialog(t("New pull request"), kids, { key: "git-dialog", onChange: ["closeDialog"] });
}

// renderReleaseDialog creates a new release on the repository's forge.
function renderReleaseDialog(s: PanelState, d: ReleaseDialog, ui: Ui, t: Translator) {
  const isGitHub = !s.forgeName || s.forgeName === "github";
  const kids = [
    ui.text(t("Tag name"), { key: "rel-tag-lbl", size: "small", weight: "medium" }),
    ui.input(d.tag || "", {
      key: "rel-tag",
      placeholder: "v1.0.0",
      onChange: ["setReleaseDialogField", "tag"],
      onSubmit: ["submitReleaseDialog"],
    }),
    ui.text(t("Target"), { key: "rel-target-lbl", size: "small", weight: "medium" }),
    ui.input(d.target || "", {
      key: "rel-target",
      placeholder: t("Branch or commit (defaults to default branch)"),
      onChange: ["setReleaseDialogField", "target"],
      onSubmit: ["submitReleaseDialog"],
    }),
    ui.text(t("Title"), { key: "rel-title-lbl", size: "small", weight: "medium" }),
    ui.input(d.title || "", {
      key: "rel-title",
      placeholder: t("Defaults to the tag name"),
      onChange: ["setReleaseDialogField", "title"],
      onSubmit: ["submitReleaseDialog"],
    }),
    ui.text(t("Release notes"), { key: "rel-body-lbl", size: "small", weight: "medium" }),
    ui.textarea(d.body || "", {
      key: "rel-body",
      size: "small",
      placeholder: t("Describe what changed in this release"),
      onChange: ["setReleaseDialogField", "body"],
    }),
    ui.column([
      ui.checkbox(d.draft ? "on" : "off", t("Save as a draft"), {
        key: "rel-draft",
        onChange: ["setReleaseDialogField", "draft"],
      }),
      ui.checkbox(d.prerelease ? "on" : "off", t("Mark as a pre-release"), {
        key: "rel-prerelease",
        onChange: ["setReleaseDialogField", "prerelease"],
      }),
      isGitHub
        ? ui.checkbox(d.generateNotes ? "on" : "off", t("Generate release notes automatically"), {
          key: "rel-gen-notes",
          onChange: ["setReleaseDialogField", "generateNotes"],
        })
        : null,
    ].filter((node): node is UiNode => node !== null), { key: "rel-opts", gap: 6 }),
  ];
  if (d.err) kids.push(ui.text(sanitizeText(d.err), { key: "dlg-err", size: "small", tone: "danger" }));
  kids.push(ui.row([
    ui.text("", { key: "dlg-spacer", grow: 1 }),
    ui.button(t("Cancel"), { key: "dlg-cancel", variant: "outline", onTap: ["closeDialog"] }),
    ui.button(t("Create release"), { key: "dlg-submit", variant: "primary", disabled: Boolean(s.busy), onTap: ["submitReleaseDialog"] }),
  ], { key: "dlg-actions", gap: 8 }));
  return ui.dialog(t("New release"), kids, { key: "git-dialog", onChange: ["closeDialog"] });
}

// renderMergeDialog asks how to merge a pull request, or a stack of them
// bottom first.
function renderMergeDialog(s: PanelState, d: MergeDialog, ui: Ui, t: Translator) {
  const methods = [["merge", t("Merge commit")], ["squash", t("Squash")], ["rebase", t("Rebase")]];
  const cur = (methods.find((m) => m[0] === d.method) || methods[0])[1];
  const many = d.numbers.length > 1;
  const kids = [
    ui.column(d.numbers.map((n, i) => ui.row([
      ui.text(`#${n}`, { key: "num", variant: "mono", size: "small", tone: "muted" }),
      ui.text(sanitizeText(d.titles[i] || ""), { key: "title", size: "small", grow: 1 }),
    ], { key: safeKey("mg", String(n)), gap: 8 })), { key: "merge-prs", gap: 4 }),
    // A stack merges by merge commits: squashing or rebasing one would
    // rewrite what the one above it was made on.
    many ? null : ui.tabs(cur, methods.map((m) => m[1]), { key: "merge-method", variant: "pills", onChange: ["setMergeMethod"] }),
    ui.text(many
      ? t("Bottom first, each is moved onto {base}, then merged there by a merge commit: squashing or rebasing one would rewrite what the one above it was made on. It stops at the first the forge will not merge, or any with new commits since.", { base: sanitizeText(d.base) })
      : t("Merged into {base} on the forge.", { base: sanitizeText(d.base) }), { key: "merge-note", size: "small", tone: "muted" }),
    d.err ? ui.text(sanitizeText(d.err), { key: "dlg-err", size: "small", tone: "danger" }) : null,
    ui.row([
      ui.text("", { key: "dlg-spacer", grow: 1 }),
      ui.button(t("Cancel"), { key: "dlg-cancel", variant: "outline", onTap: ["closeDialog"] }),
      ui.button(many ? t("Merge {count}", { count: d.numbers.length }) : t("Merge"), {
        key: "dlg-submit",
        variant: "primary",
        tone: "success",
        disabled: Boolean(s.busy),
        onTap: ["submitMerge"],
      }),
    ], { key: "dlg-actions", gap: 8 }),
  ].filter(node => node !== null);
  const title = many
    ? t("Merge {count} pull requests?", { count: d.numbers.length })
    : t("Merge pull request #{number}?", { number: d.numbers[0] });
  return ui.dialog(title, kids, { key: "git-dialog", onChange: ["closeDialog"] });
}

function renderLabelSuggestions(
  ui: Ui,
  suggestions: readonly string[],
  currentCsv: string,
  action: "toggleIssueDialogLabel" | "togglePrEditDialogLabel",
): UiNode | null {
  if (!Array.isArray(suggestions) || suggestions.length === 0) return null;
  const active = new Set(parseCsvNames(currentCsv).map((l) => l.toLowerCase()));
  return ui.wrap(suggestions.slice(0, 12).map((lbl) => {
    const on = active.has(lbl.toLowerCase());
    return ui.pill(sanitizeText(lbl), {
      key: safeKey("sug-lbl", lbl),
      variant: on ? "soft" : "outline",
      tone: on ? labelTone(lbl) : "muted",
      onTap: [action, lbl],
    });
  }), { key: "dlg-label-suggestions", gap: 4 });
}

function renderIssueCreateDialog(s: PanelState, d: IssueCreateDialog, ui: Ui, t: Translator) {
  const children: UiNode[] = [
    ui.text(t("Title"), { key: "issue-title-lbl", size: "small", weight: "medium" }),
    ui.input(d.title || "", {
      key: "issue-title",
      placeholder: t("Issue title"),
      onChange: ["setIssueDialogField", "title"],
      onSubmit: ["submitIssueDialog"],
    }),
    ui.text(t("Description"), { key: "issue-body-lbl", size: "small", weight: "medium" }),
    ui.textarea(d.body || "", {
      key: "issue-body",
      size: "small",
      placeholder: t("Describe the issue (optional)"),
      onChange: ["setIssueDialogField", "body"],
    }),
    ui.text(t("Labels"), { key: "issue-labels-lbl", size: "small", weight: "medium" }),
    ui.input(d.labels || "", {
      key: "issue-labels",
      placeholder: t("Comma-separated labels (optional)"),
      onChange: ["setIssueDialogField", "labels"],
    }),
  ];
  const sug = renderLabelSuggestions(ui, d.suggestions, d.labels, "toggleIssueDialogLabel");
  if (sug) children.push(sug);
  children.push(
    ui.text(t("Assignees"), { key: "issue-assignees-lbl", size: "small", weight: "medium" }),
    ui.input(d.assignees || "", {
      key: "issue-assignees",
      placeholder: t("Comma-separated usernames (optional)"),
      onChange: ["setIssueDialogField", "assignees"],
    }),
  );
  if (d.err) {
    children.push(ui.text(sanitizeText(d.err), { key: "dlg-err", size: "small", tone: "danger" }));
  }
  children.push(ui.row([
    ui.text("", { key: "dlg-spacer", grow: 1 }),
    ui.button(t("Cancel"), { key: "dlg-cancel", variant: "outline", onTap: ["closeDialog"] }),
    ui.button(t("Create issue"), {
      key: "dlg-submit",
      variant: "primary",
      disabled: Boolean(s.busy),
      onTap: ["submitIssueDialog"],
    }),
  ], { key: "dlg-actions", gap: 8 }));
  return ui.dialog(t("New issue"), children, {
    key: "git-dialog",
    onChange: ["closeDialog"],
  });
}

function renderPrEditDialog(s: PanelState, d: PrEditDialog, ui: Ui, t: Translator) {
  const children: UiNode[] = [
    ui.text(t("Title"), { key: "pr-edit-title-lbl", size: "small", weight: "medium" }),
    ui.input(d.title || "", {
      key: "pr-edit-title",
      placeholder: t("Pull request title"),
      onChange: ["setPrEditDialogField", "title"],
      onSubmit: ["submitPrEditDialog"],
    }),
    ui.text(t("Description"), { key: "pr-edit-body-lbl", size: "small", weight: "medium" }),
    ui.textarea(d.body || "", {
      key: "pr-edit-body",
      size: "small",
      placeholder: t("Describe your changes"),
      onChange: ["setPrEditDialogField", "body"],
    }),
    ui.text(t("Labels"), { key: "pr-edit-labels-lbl", size: "small", weight: "medium" }),
    ui.input(d.labels || "", {
      key: "pr-edit-labels",
      placeholder: t("Comma-separated labels (optional)"),
      onChange: ["setPrEditDialogField", "labels"],
    }),
  ];
  const sug = renderLabelSuggestions(ui, d.suggestions, d.labels, "togglePrEditDialogLabel");
  if (sug) children.push(sug);
  if (d.err) {
    children.push(ui.text(sanitizeText(d.err), { key: "dlg-err", size: "small", tone: "danger" }));
  }
  children.push(ui.row([
    ui.text("", { key: "dlg-spacer", grow: 1 }),
    ui.button(t("Cancel"), { key: "dlg-cancel", variant: "outline", onTap: ["closeDialog"] }),
    ui.button(t("Save"), {
      key: "dlg-submit",
      variant: "primary",
      disabled: Boolean(s.busy),
      onTap: ["submitPrEditDialog"],
    }),
  ], { key: "dlg-actions", gap: 8 }));
  return ui.dialog(t("Edit pull request #{number}", { number: d.number }), children, {
    key: "git-dialog",
    onChange: ["closeDialog"],
  });
}

export function renderDialog(s: PanelState, ui: Ui, ctx: ScopeContext): UiNode | null {
  const d = s.dialog;
  if (!d) return null;
  const t = ctx.t;

  if (d.kind === "autofix") {
    return renderAutoFixDialog(s, d, ui, ctx);
  }

  if (d.kind === "pr") {
    return renderPullRequestDialog(s, d, ui, t);
  }

  if (d.kind === "release") {
    return renderReleaseDialog(s, d, ui, t);
  }

  if (d.kind === "issue-create") {
    return renderIssueCreateDialog(s, d, ui, t);
  }

  if (d.kind === "pr-edit") {
    return renderPrEditDialog(s, d, ui, t);
  }

  if (d.kind === "merge") {
    return renderMergeDialog(s, d, ui, t);
  }

  if (d.kind === "confirm") {
    const title = t(d.titleKey || "", d.titleParams);
    const body = t(d.bodyKey || "", d.bodyParams);
    const actionLabel = t(d.actionKey || "Continue");
    const isDanger = d.variant === "danger";
    const confirmKids = [
      ui.text(sanitizeText(body, true), { key: "dlg-body", size: "small", tone: "muted" }),
    ];
    if (d.err) {
      confirmKids.push(ui.text(sanitizeText(d.err, true), { key: "dlg-err", size: "small", tone: "danger" }));
    }
    confirmKids.push(ui.row([
      ui.text("", { key: "dlg-spacer", grow: 1 }),
      ui.button(t("Cancel"), { key: "dlg-cancel", variant: "outline", onTap: ["closeDialog"] }),
      ui.button(actionLabel, {
        key: "dlg-confirm",
        variant: isDanger ? "danger" : "primary",
        disabled: Boolean(s.busy),
        onTap: ["confirmDialog"],
      }),
    ], { key: "dlg-actions", gap: 8 }));

    return ui.dialog(title, confirmKids, {
      key: "git-dialog",
      variant: isDanger ? "danger" : "",
      onChange: ["closeDialog"],
    });
  }

  if (d.kind === "auth") {
    const authKids = [
      ui.text(t("Username (optional)"), { key: "dlg-auth-user-lbl", size: "small", weight: "medium" }),
      ui.input(d.username || "", {
        key: "dialog-auth-user",
        placeholder: "x-access-token",
        onChange: ["setAuthUsername"],
        onSubmit: ["submitDialog"],
      }),
      ui.text(t("Password or token"), { key: "dlg-auth-pass-lbl", size: "small", weight: "medium" }),
      ui.input("", {
        key: "dialog-auth-pass",
        variant: "password",
        placeholder: t("Personal access token or password"),
        onSubmit: ["submitDialog"],
      }),
      ui.checkbox(d.save !== false ? "on" : "off", t("Save in Git credential store"), {
        key: "dialog-auth-save",
        onChange: ["toggleAuthSave"],
      }),
    ];
    if (d.err) {
      authKids.push(ui.text(sanitizeText(d.err, true), { key: "dlg-err", size: "small", tone: "danger" }));
    }
    authKids.push(ui.text(
      t("Leave username blank to use a personal access token. Credentials are not written to .git/config."),
      { key: "dlg-note", size: "small", tone: "muted" },
    ));
    authKids.push(ui.row([
      ui.text("", { key: "dlg-spacer", grow: 1 }),
      ui.button(t("Cancel"), { key: "dlg-cancel", variant: "outline", onTap: ["closeDialog"] }),
      ui.button(t("Sign in & retry"), { key: "dlg-submit", variant: "primary", disabled: Boolean(s.busy), onTap: ["submitDialog"] }),
    ], { key: "dlg-actions", gap: 8 }));

    return ui.dialog(t("HTTPS authentication"), authKids, {
      key: "git-dialog",
      onChange: ["closeDialog"],
    });
  }

  let title = "";
  let fieldLabel = "";
  let placeholder = "";
  let note = "";
  let actionLabel = "";

  if (d.kind === "branch") {
    title = t("New branch");
    fieldLabel = t("Branch name");
    placeholder = "feature/name";
    note = d.commit
      ? t("The branch starts at {hash}.", { hash: shortHash(d.commit) })
      : t("The branch starts at the current commit, and your changes come along.");
    actionLabel = t("Create branch");
  } else if (d.kind === "stash") {
    const partial = Array.isArray(d.paths) && d.paths.length > 0;
    title = partial ? t("Stash {count} selected files", { count: d.paths!.length }) : t("Stash changes");
    fieldLabel = t("Message");
    placeholder = t("Optional");
    note = partial
      ? t("Only the selected files are stashed; other changes stay in the work tree.")
      : t("Every change, new files too, is put aside and the work tree left clean.");
    actionLabel = t("Stash");
  } else if (d.kind === "tag") {
    title = t("New tag");
    fieldLabel = t("Tag name");
    placeholder = "v1.0.0";
    note = t("The tag marks {hash}.", { hash: shortHash(d.commit || "") });
    actionLabel = t("Create tag");
  } else {
    return null;
  }

  const children = [
    ui.text(fieldLabel, { key: "dlg-label", size: "small", weight: "medium" }),
    ui.input(d.value || "", {
      key: "dialog-input",
      placeholder,
      onChange: ["setDialogValue"],
      onSubmit: ["submitDialog"],
    }),
  ];

  if (d.err) {
    children.push(ui.text(sanitizeText(d.err), { key: "dlg-err", size: "small", tone: "danger" }));
  }
  if (note) {
    children.push(ui.text(note, { key: "dlg-note", size: "small", tone: "muted" }));
  }

  children.push(ui.row([
    ui.text("", { key: "dlg-spacer", grow: 1 }),
    ui.button(t("Cancel"), { key: "dlg-cancel", variant: "outline", onTap: ["closeDialog"] }),
    ui.button(actionLabel, { key: "dlg-submit", variant: "primary", onTap: ["submitDialog"] }),
  ], { key: "dlg-actions", gap: 8 }));

  return ui.dialog(title, children, {
    key: "git-dialog",
    onChange: ["closeDialog"],
  });
}
