// Dialog openers and submit/confirm handlers for Git worktree operations.

import type { GestureContext } from "@mako/plugin";
import type {
  GitAuthRetry,
  GitResetMode,
  GitServiceRunRequest,
  PanelState,
} from "../types.js";
import { shortHash } from "../i18n.js";
import {
  changedPaths,
  closeDialog,
  commitPaths,
  folderName,
  isDefaultBranch,
  openDialog,
  rememberLocale,
  setNote,
} from "../state.js";
import { dirGroups } from "../tree.js";
import {
  type GitRunner,
  busyLabelForOp,
  errMsg,
  isRemoteSyncOp,
  isTruthyCheck,
} from "./helpers.js";

export interface DialogActionDeps {
  runGit: GitRunner;
  generateCommitMessage: (s: PanelState, ctx: GestureContext, mode?: unknown) => Promise<void>;
  deleteRelease: (s: PanelState, ctx: GestureContext, releaseId?: string) => Promise<void>;
}

export function createDialogActions(deps: DialogActionDeps) {
  const { runGit } = deps;

  const on = {
    // Operation banner (merge/rebase/cherry-pick/revert) ---------------------
    askAbort(s: PanelState, _ctx: GestureContext): void {
      openDialog(s, {
        kind: "confirm",
        op: "abort",
        variant: "danger",
        titleKey: "Abort the operation?",
        bodyKey: "The work tree goes back to where it was before it began.",
        actionKey: "Abort",
        busyKey: "Aborting…",
      });
    },

    async continueOp(s: PanelState, ctx: GestureContext): Promise<void> {
      const files = (s.status && s.status.files) || [];
      const conflicts = files.filter((f) => f.status === "conflicted").length;
      if (conflicts === 0) {
        await runGit(s, ctx, { op: "continue" }, ctx.t("Continuing…"));
        return;
      }
      openDialog(s, {
        kind: "confirm",
        op: "continue",
        variant: "",
        titleKey: "Mark the conflicts resolved?",
        bodyKey: conflicts === 1
          ? "1 file is still marked as conflicted. Continuing takes it as it is now."
          : "{count} files are still marked as conflicted. Continuing takes them as they are now.",
        bodyParams: { count: conflicts },
        actionKey: "Continue",
        busyKey: "Continuing…",
      });
    },

    // Dialog openers ---------------------------------------------------------
    askBranch(s: PanelState, _ctx: GestureContext, commit?: unknown): void {
      openDialog(s, {
        kind: "branch",
        commit: typeof commit === "string" ? commit : "",
        value: "",
        err: "",
      });
    },

    askStash(s: PanelState, _ctx: GestureContext): void {
      openDialog(s, {
        kind: "stash",
        value: "",
        err: "",
      });
    },

    askStashSelected(s: PanelState, _ctx: GestureContext): void {
      const files = ((s.status && s.status.files) || []).filter((f) => f.status !== "conflicted");
      const paths = commitPaths(files, s.skip);
      if (!paths || paths.length === 0) return;
      openDialog(s, {
        kind: "stash",
        value: "",
        paths,
        err: "",
      });
    },

    askDiscardSelected(s: PanelState, ctx: GestureContext): void {
      const files = ((s.status && s.status.files) || []).filter((f) => f.status !== "conflicted");
      const selected = files.filter((f) => !(s.skip && s.skip[f.path || ""]));
      const paths = changedPaths(selected);
      if (paths.length === 0) return;
      const t = ctx.t;
      openDialog(s, {
        kind: "confirm",
        op: "discard-files",
        paths,
        variant: "danger",
        titleKey: "Discard changes to {what}?",
        titleParams: { what: selected.length === 1 ? (selected[0].path || "") : t("{count} files", { count: selected.length }) },
        bodyKey: "The changes are lost, and new files deleted. This cannot be undone.",
        actionKey: "Discard",
        busyKey: "Discarding…",
      });
    },

    askForcePush(s: PanelState, _ctx: GestureContext): void {
      if (!s.status || isDefaultBranch(s.status) || (Number(s.status.ahead) || 0) <= 0) return;
      const branch = s.status.branch || "";
      openDialog(s, {
        kind: "confirm",
        op: "push",
        force: true,
        variant: "danger",
        titleKey: "Force push {branch}?",
        titleParams: { branch },
        bodyKey: "This pushes with --force-with-lease, rewriting the remote branch unless it has commits you have not fetched.",
        actionKey: "Force push",
        busyKey: "Force pushing…",
      });
    },

    askReset(s: PanelState, _ctx: GestureContext, mode?: string, hash?: string): void {
      const resetMode = String(mode || "") as GitResetMode;
      const h = String(hash || "");
      if ((resetMode !== "soft" && resetMode !== "mixed") || !h) return;
      const short = shortHash(h);
      openDialog(s, {
        kind: "confirm",
        op: "reset",
        commit: h,
        resetMode,
        variant: "danger",
        titleKey: resetMode === "soft"
          ? "Reset branch to {hash} (keep changes staged)?"
          : "Reset branch to {hash} (unstage changes)?",
        titleParams: { hash: short },
        bodyKey: resetMode === "soft"
          ? "Moves the branch pointer to {hash} and keeps all changes after it in the working tree."
          : "Moves the branch pointer to {hash} and unstages all changes after it.",
        bodyParams: { hash: short },
        actionKey: "Reset",
        busyKey: "Resetting…",
      });
    },

    askRemoveWorktree(s: PanelState, _ctx: GestureContext, wtPath?: string): void {
      const p = String(wtPath || "");
      if (!p) return;
      const name = folderName(p) || p;
      openDialog(s, {
        kind: "confirm",
        op: "remove-worktree",
        worktree: true,
        worktreePath: p,
        variant: "danger",
        titleKey: "Remove worktree {name}?",
        titleParams: { name },
        bodyKey: "Removes the linked worktree directory if it has no uncommitted changes.",
        actionKey: "Remove",
        busyKey: "Removing the worktree…",
      });
    },

    askTag(s: PanelState, _ctx: GestureContext, commit?: string): void {
      const h = String(commit || "");
      if (!h) return;
      openDialog(s, {
        kind: "tag",
        commit: h,
        value: "",
        err: "",
      });
    },

    askDiscard(s: PanelState, _ctx: GestureContext, key?: string): void {
      const k = String(key || "");
      const files = (s.status && s.status.files) || [];
      const file = files.find((f) => f.path === k);
      if (file) {
        const paths = changedPaths([file]);
        if (paths.length === 0) return;
        const slash = k.lastIndexOf("/");
        const name = slash >= 0 ? k.slice(slash + 1) : k;
        openDialog(s, {
          kind: "confirm",
          op: "discard-files",
          paths,
          variant: "danger",
          titleKey: "Discard changes to {what}?",
          titleParams: { what: name },
          bodyKey: "The changes are lost, and new files deleted. This cannot be undone.",
          actionKey: "Discard",
          busyKey: "Discarding…",
        });
        return;
      }
      // Folder discard matches the flat direct-parent dirGroups displayed in changes.js.
      const listed = files.filter((f) => f.status !== "conflicted");
      const group = dirGroups(listed).find((g) => g.dir === k);
      if (!group || group.files.length === 0) return;
      const paths = changedPaths(group.files);
      if (paths.length === 0) return;
      const count = group.files.length;
      openDialog(s, {
        kind: "confirm",
        op: "discard-files",
        paths,
        variant: "danger",
        titleKey: count === 1
          ? "Discard changes to {dir} (1 file)?"
          : "Discard changes to {dir} ({count} files)?",
        titleParams: { dir: group.dir, count },
        bodyKey: count === 1
          ? "This discards 1 file directly in {dir}. The changes are lost, and new files deleted. This cannot be undone."
          : "This discards {count} files directly in {dir}. The changes are lost, and new files deleted. This cannot be undone.",
        bodyParams: { dir: group.dir, count },
        actionKey: "Discard",
        busyKey: "Discarding…",
      });
    },

    askDiscardAll(s: PanelState, ctx: GestureContext): void {
      const files = (s.status && s.status.files) || [];
      if (files.length === 0) return;
      const t = ctx.t;
      openDialog(s, {
        kind: "confirm",
        op: "discard-files",
        paths: changedPaths(files),
        variant: "danger",
        titleKey: "Discard changes to {what}?",
        titleParams: { what: t("{count} files", { count: files.length }) },
        bodyKey: "The changes are lost, and new files deleted. This cannot be undone.",
        actionKey: "Discard",
        busyKey: "Discarding…",
      });
    },

    askDropStash(s: PanelState, _ctx: GestureContext, index?: number | string): void {
      openDialog(s, {
        kind: "confirm",
        op: "stash-drop",
        stash: Number(index) || 0,
        variant: "danger",
        titleKey: "Drop this stash?",
        bodyKey: "Its changes are lost.",
        actionKey: "Drop",
        busyKey: "Dropping…",
      });
    },

    askDeleteBranch(s: PanelState, _ctx: GestureContext, branch?: string): void {
      const name = String(branch || "");
      if (!name) return;
      openDialog(s, {
        kind: "confirm",
        op: "delete-branch",
        branch: name,
        force: false,
        variant: "danger",
        titleKey: "Delete branch {name}?",
        titleParams: { name },
        bodyKey: "A branch not merged anywhere is refused; delete it anyway to lose its commits.",
        actionKey: "Delete",
        busyKey: "Deleting branch…",
      });
    },

    askForceDeleteBranch(s: PanelState, _ctx: GestureContext, branch?: string): void {
      const name = String(branch || "");
      if (!name) return;
      openDialog(s, {
        kind: "confirm",
        op: "delete-branch",
        branch: name,
        force: true,
        variant: "danger",
        titleKey: "Delete branch {name}?",
        titleParams: { name },
        bodyKey: "Its commits are lost unless another branch has them.",
        actionKey: "Delete",
        busyKey: "Deleting branch…",
      });
    },

    askDetach(s: PanelState, _ctx: GestureContext, hash?: string): void {
      const h = String(hash || "");
      if (!h) return;
      openDialog(s, {
        kind: "confirm",
        op: "detach",
        commit: h,
        variant: "",
        titleKey: "Check out {hash}?",
        titleParams: { hash: shortHash(h) },
        bodyKey: "The work tree leaves its branch for this commit, on no branch. Changes that conflict stop it.",
        actionKey: "Check out",
        busyKey: "Checking out…",
      });
    },

    // Dialog controls --------------------------------------------------------
    askAuth(s: PanelState, _ctx: GestureContext): void {
      const noteRetry = s.note.authRetry;
      const retry: GitAuthRetry = noteRetry && isRemoteSyncOp(noteRetry.op) ? noteRetry : { op: "fetch", rebase: false, worktree: false };
      openDialog(s, {
        kind: "auth",
        username: "",
        save: true,
        err: "",
        retry,
      });
    },

    setAuthUsername(s: PanelState, _ctx: GestureContext, val?: unknown): void {
      const d = s.dialog;
      if (!d || d.kind !== "auth") return;
      d.username = String(val ?? "");
      d.err = "";
    },

    toggleAuthSave(s: PanelState, _ctx: GestureContext, val?: unknown): void {
      const d = s.dialog;
      if (!d || d.kind !== "auth") return;
      d.save = isTruthyCheck(val);
    },

    setDialogValue(s: PanelState, _ctx: GestureContext, val?: unknown): void {
      const d = s.dialog;
      if (!d) return;
      if (d.kind === "branch" || d.kind === "stash" || d.kind === "tag") {
        d.value = String(val ?? "");
      }
      d.err = "";
    },

    closeDialog(s: PanelState, _ctx: GestureContext): void {
      closeDialog(s);
    },

    async submitDialog(s: PanelState, ctx: GestureContext, submittedVal?: unknown): Promise<void> {
      const d = s.dialog;
      if (!d) return;
      rememberLocale(s, ctx);
      const t = ctx.t;
      if (s.busy) {
        const msg = t("Wait for the current operation to finish.");
        d.err = msg;
        setNote(s, msg, true);
        return;
      }
      const vals = ctx.values;

      if (d.kind === "auth") {
        const username = String(vals["dialog-auth-user"] !== undefined ? vals["dialog-auth-user"] : (d.username || "")).trim();
        const rawPass = vals["dialog-auth-pass"] !== undefined ? vals["dialog-auth-pass"] : "";
        const password = String(rawPass || "");
        const save = vals["dialog-auth-save"] !== undefined ? isTruthyCheck(vals["dialog-auth-save"]) : d.save !== false;
        d.username = username;
        d.save = save;
        if (!password) {
          d.err = t("Enter a password or personal access token.");
          return;
        }
        try {
          await ctx.git.authenticate({ username, password, save });
        } catch (err) {
          d.err = errMsg(err);
          return;
        }
        const retry: GitAuthRetry = d.retry && isRemoteSyncOp(d.retry.op)
          ? d.retry
          : { op: "fetch", rebase: false, worktree: false };
        closeDialog(s);
        const req: GitServiceRunRequest = { op: retry.op };
        if (retry.rebase) req.rebase = true;
        if (retry.worktree) req.worktree = true;
        await runGit(s, ctx, req, busyLabelForOp(t, retry.op), {
          rebase: Boolean(retry.rebase),
          worktree: Boolean(retry.worktree),
        });
        return;
      }

      if (d.kind !== "branch" && d.kind !== "stash" && d.kind !== "tag") return;

      const raw = submittedVal !== undefined
        ? submittedVal
        : (vals["dialog-input"] !== undefined ? vals["dialog-input"] : d.value);
      const value = String(raw || "").trim();
      d.value = value;

      if (d.kind === "branch") {
        if (!value) {
          d.err = t("Enter a name.");
          return;
        }
        const branches = (s.status && s.status.branches) || [];
        if (branches.includes(value)) {
          d.err = t("That branch already exists.");
          return;
        }
        const commit = d.commit || "";
        closeDialog(s);
        const req: GitServiceRunRequest = { op: "branch", branch: value };
        if (commit) req.commit = commit;
        await runGit(s, ctx, req, t("Making branch…"));
        return;
      }

      if (d.kind === "stash") {
        const paths = Array.isArray(d.paths) && d.paths.length > 0 ? d.paths : undefined;
        closeDialog(s);
        const req: GitServiceRunRequest = { op: "stash", stashMessage: value };
        if (paths) req.paths = paths;
        await runGit(s, ctx, req, t("Stashing…"));
        return;
      }

      if (d.kind === "tag") {
        if (!value) {
          d.err = t("Enter a name.");
          return;
        }
        const commit = d.commit || "";
        closeDialog(s);
        await runGit(s, ctx, { op: "tag", gitTag: value, commit }, t("Tagging…"));
      }
    },

    async confirmDialog(s: PanelState, ctx: GestureContext): Promise<void> {
      const d = s.dialog;
      if (!d || d.kind !== "confirm") return;
      const t = ctx.t;
      if (s.busy) {
        const msg = t("Wait for the current operation to finish.");
        d.err = msg;
        setNote(s, msg, true);
        return;
      }
      closeDialog(s);
      if (d.op === "generate_commit_message") {
        await deps.generateCommitMessage(s, ctx, "force");
        return;
      }
      if (d.op === "release-delete") {
        await deps.deleteRelease(s, ctx, d.releaseId);
        return;
      }
      const req: GitServiceRunRequest = { op: d.op };
      if (d.paths) req.paths = d.paths;
      if (d.branch) req.branch = d.branch;
      if (Array.isArray(d.branches)) req.branches = d.branches;
      if (d.commit) req.commit = d.commit;
      if (d.resetMode) req.resetMode = d.resetMode;
      if (d.stash !== undefined) req.stash = Number(d.stash) || 0;
      if (d.force) req.force = true;
      if (d.worktree) req.worktree = true;
      if (d.worktreePath) {
        req.target = { path: d.worktreePath, node: (s.status && s.status.node) || ctx.node || "" };
      }
      await runGit(s, ctx, req, t(d.busyKey || "Loading…"), d.restoreCommitMsg ? { restoreCommitMsg: d.restoreCommitMsg } : {});
    },
  };

  return { on };
}
