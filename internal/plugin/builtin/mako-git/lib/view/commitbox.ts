// Commit message textarea, Amend checkbox, and primary Commit button.
// Hidden when not a repo or comparing against a worktree base; while an
// operation's conflicts stand, it shows but takes no commit.

import type { PanelState, ScopeContext, Ui, UiNode } from "../types.js";
import { isRepo, pickedCount } from "../state.js";

export function renderCommitBox(s: PanelState, ui: Ui, ctx: ScopeContext): UiNode | null {
  if (!isRepo(s) || (s.diffScope && s.diffScope !== "uncommitted")) {
    return null;
  }
  const t = ctx.t;
  const files = (s.status && s.status.files) || [];
  const count = pickedCount(files, s.skip);
  const busy = Boolean(s.busy);
  const drafting = Boolean(s.ephemeral?.draftingCommit);
  const amend = Boolean(s.amend);

  let label;
  if (amend) {
    label = t("Amend last commit");
  } else if (count === 1) {
    label = t("Commit 1 file");
  } else {
    label = t("Commit {count} files", { count });
  }

  // Keep the button clickable whenever there is something to commit (or Amend)
  // so users can type a message and immediately click Commit without first
  // blurring the textarea; on.commit reads the live form value and validates.
  // A merge, rebase, cherry-pick or revert stopped on conflicts takes no
  // commit until they are resolved.
  const conflicted = files.some((f) => f.status === "conflicted");
  const disabled = busy || conflicted || (!amend && count === 0);
  const canGenerate = !busy && !drafting && !conflicted && (amend || count > 0);
  const canUndo = !busy && !conflicted && (Number(s.status?.ahead) || 0) > 0;

  const actionRow: UiNode[] = [
    ui.checkbox(amend ? "on" : "off", "", {
      key: "commit-amend",
      tone: "success",
      size: "small",
      placeholder: t("Amend"),
      disabled: busy,
      onChange: ["toggleAmend"],
    }),
    ui.text(t("Amend"), { key: "commit-amend-label", size: "small", tone: "muted", grow: 1 }),
  ];
  if (canUndo) {
    actionRow.push(ui.button("", {
      key: "commit-undo",
      icon: "undo-2",
      variant: "ghost",
      size: "small",
      tone: "muted",
      placeholder: t("Undo last commit and keep its changes staged"),
      onTap: ["undoLastCommit"],
    }));
  }
  actionRow.push(
    ui.button(drafting ? t("Generating…") : t("Generate"), {
      key: "commit-generate",
      icon: "sparkles",
      variant: "outline",
      size: "small",
      disabled: !canGenerate,
      onTap: ["generateCommitMessage"],
    }),
  );

  return ui.column([
    ui.divider({ key: "commit-div" }),
    ui.card([
      ui.textarea(s.message || "", {
        key: "commit-msg",
        size: "small",
        placeholder: t("Commit message"),
        disabled: busy || conflicted,
        onChange: ["setMessage"],
        onSubmit: ["commit"],
      }),
      ui.row(actionRow, { key: "commit-actions", gap: 6 }),
      ui.button(label, {
        key: "commit-btn",
        variant: "primary",
        tone: "success",
        weight: "semibold",
        disabled,
        onTap: ["commit"],
      }),
    ], { key: "commit-inner", variant: "section", size: "large", gap: 8 }),
  ], { key: "commit-box", gap: 0 });
}
