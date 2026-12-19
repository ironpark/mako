// Git worktree, changes, commit, branch, stash, history, and git job result handlers.

import type { BlockContext, GestureContext, Job } from "@mako/plugin";
import type {
  DiffScope,
  GitAuthRetry,
  GitConflictSide,
  GitServiceDraftTextRequest,
  GitServiceDraftTextResponse,
  GitServiceRunRequest,
  PanelState,
  SectionOpenState,
} from "../types.js";
import { type PanelRuntime, setFolderCommitDraft } from "../data.js";
import { lastLines } from "../i18n.js";
import {
  canCommit,
  clearNote,
  commitPaths,
  currentWorktreeHead,
  ephemeralOf,
  isRepo,
  joinRepoPath,
  lightReload,
  openDialog,
  pickedCount,
  rememberLocale,
  setNote,
} from "../state.js";
import { buildGitTree, dirGroups, findTreeItem, itemPaths } from "../tree.js";
import {
  type GitRunner,
  diffScopePayload,
  findChangedFile,
  findCommitFile,
  isHTTPSAuthError,
  isRemoteSyncOp,
  isTruthyCheck,
  openWorkingDiff,
  repoLocation,
  syncSummary,
} from "./helpers.js";

// Git ops that move HEAD or remote tracking refs and therefore require
// refreshing forge branchStatus/CI checks even when 500-commit history is
// lazy-loaded and ahead/behind counts stay unchanged (e.g. amend, rebase, reset).
const HEAD_MOVING_OPS = new Set([
  "commit",
  "push",
  "pull",
  "fetch",
  "checkout",
  "track",
  "branch",
  "merge-branch",
  "merge",
  "rebase",
  "cherry-pick",
  "revert",
  "detach",
  "continue",
  "abort",
  "restack",
  "reset",
]);

export function createGitActions(runtime: PanelRuntime, runGit: GitRunner) {
  const on = {
    // Sections & tree disclosure ---------------------------------------------
    toggleSection(s: PanelState, _ctx: GestureContext, section: keyof SectionOpenState, nextOpen?: unknown): void {
      if (!s.open || typeof s.open !== "object") {
        s.open = { changes: true, stashes: false, branches: false, worktrees: false, history: true };
      }
      if (typeof nextOpen === "boolean") {
        s.open[section] = nextOpen;
      } else {
        s.open[section] = !s.open[section];
      }
    },

    toggleDirCollapse(s: PanelState, _ctx: GestureContext, dir?: string): void {
      const key = String(dir ?? "");
      if (!key) return;
      const ep = ephemeralOf(s);
      if (ep.collapsedDirs[key]) delete ep.collapsedDirs[key];
      else ep.collapsedDirs[key] = true;
    },

    setChangesFilter(s: PanelState, _ctx: GestureContext, val?: unknown): void {
      ephemeralOf(s).changesFilter = String(val ?? "");
      s.changesPage = 0;
    },

    setBranchesFilter(s: PanelState, _ctx: GestureContext, val?: unknown): void {
      ephemeralOf(s).branchesFilter = String(val ?? "");
      if (s.branchPage) {
        s.branchPage.local = 0;
        s.branchPage.remote = 0;
      }
    },

    setHistoryFilter(s: PanelState, _ctx: GestureContext, val?: unknown): void {
      ephemeralOf(s).historyFilter = String(val ?? "");
    },

    showAllChanges(s: PanelState, _ctx: GestureContext): void {
      s.allChanges = true;
      s.changesPage = 0;
    },

    setChangesPage(s: PanelState, _ctx: GestureContext, page?: number | string): void {
      s.changesPage = Math.max(0, Math.floor(Number(page) || 0));
    },

    setBranchPage(s: PanelState, _ctx: GestureContext, kind?: string, page?: number | string): void {
      if (kind !== "local" && kind !== "remote") return;
      if (!s.branchPage || typeof s.branchPage !== "object") s.branchPage = { local: 0, remote: 0 };
      s.branchPage[kind] = Math.max(0, Math.floor(Number(page) || 0));
    },

    // Refresh & base toggle --------------------------------------------------
    refresh(s: PanelState, ctx: GestureContext): void {
      s.fingerprint = "";
      const ep = ephemeralOf(s);
      ep.statusFresh = true;
      ep.forgePhase = false;
      s.forgeForce = true;
      s.listForce = true;
      s.itemForce = true;
      ctx.reload();
    },

    refreshHistory(s: PanelState, ctx: GestureContext): void {
      s.fingerprint = "";
      const ep = ephemeralOf(s);
      ep.historyStale = true;
      ep.forgePhase = false;
      ctx.reload();
    },

    toggleBase(s: PanelState, ctx: GestureContext): void {
      const base = (s.status && s.status.worktree && s.status.worktree.base) || "";
      if (!base) return;
      if (s.diffScope === "branch") {
        s.diffScope = "uncommitted";
        s.base = "";
      } else {
        s.diffScope = "branch";
        s.base = base;
      }
      s.scoped = null;
      s.scopedErr = "";
      s.allChanges = false;
      s.changesPage = 0;
      ephemeralOf(s).forgePhase = false;
      ctx.reload();
    },

    setDiffScope(s: PanelState, ctx: GestureContext, next?: string): void {
      const scope = String(next || "") as DiffScope;
      if (scope !== "uncommitted" && scope !== "latest-turn" && scope !== "commits" && scope !== "branch") {
        return;
      }
      if (s.diffScope === scope && (scope === "branch" || !s.base)) return;
      s.diffScope = scope;
      if (scope !== "branch") {
        s.base = "";
      }
      s.allChanges = false;
      s.changesPage = 0;
      if (scope === "latest-turn" || scope === "branch") {
        s.scoped = null;
        s.scopedErr = "";
      }
      ephemeralOf(s).forgePhase = false;
      ctx.reload();
    },

    selectTurnSession(s: PanelState, ctx: GestureContext, sessionId?: string): void {
      const sid = String(sessionId || "");
      if (!sid || s.turnSessionId === sid) return;
      s.turnSessionId = sid;
      s.scoped = null;
      s.scopedErr = "";
      s.allChanges = false;
      s.changesPage = 0;
      ephemeralOf(s).forgePhase = false;
      ctx.reload();
    },

    selectScopeCommit(s: PanelState, ctx: GestureContext, hash?: string): void {
      const h = String(hash || "");
      if (!h || s.scopeCommitHash === h) return;
      s.scopeCommitHash = h;
      s.scopeCommit = { hash: h, info: null, loading: true, err: "" };
      s.allChanges = false;
      s.changesPage = 0;
      lightReload(s, ctx);
    },

    async searchDiff(s: PanelState, ctx: GestureContext): Promise<void> {
      if (!isRepo(s)) return;
      rememberLocale(s, ctx);
      const loc = repoLocation(s, ctx);
      const sp = diffScopePayload(s, ctx);
      if (sp.diffScope === "commit" && !sp.commit) return;
      if (sp.diffScope === "branch" && (s.scopedErr || (s.scoped && s.scoped.diffScope === "branch" && s.scoped.disabledReason))) return;
      if (sp.diffScope === "latest-turn" && (s.scopedErr || (s.scoped && s.scoped.diffScope === "latest-turn" && (!s.scoped.hasTurnCheckpoint || s.scoped.disabledReason)))) return;
      await ctx.window.searchDiff({
        node: loc.node,
        folder: loc.folder,
        repo: loc.repo,
        diffScope: sp.diffScope,
        base: sp.base,
        commit: sp.commit,
        checkpoint: sp.checkpoint,
        sessionId: sp.sessionId,
      });
    },

    dismissNote(s: PanelState, _ctx: GestureContext): void {
      clearNote(s);
    },

    // Changes tree: pick, diff, open file, ignore, copy ----------------------
    pick(s: PanelState, _ctx: GestureContext, key?: string, nextVal?: unknown): void {
      const files = (s.status && s.status.files) || [];
      const tree = buildGitTree(files);
      const item = findTreeItem(tree, String(key || ""));
      if (!item) return;
      const paths = itemPaths(item, []);
      if (!s.skip || typeof s.skip !== "object") s.skip = {};
      const take = isTruthyCheck(nextVal);
      for (const p of paths) {
        if (take) {
          delete s.skip[p];
        } else {
          s.skip[p] = true;
        }
      }
      const ep = ephemeralOf(s);
      ep.commitMsgGen = (ep.commitMsgGen || 0) + 1;
    },

    pickAll(s: PanelState, _ctx: GestureContext, nextVal?: unknown): void {
      const files = ((s.status && s.status.files) || []).filter((f) => f.status !== "conflicted");
      if (!s.skip || typeof s.skip !== "object") s.skip = {};
      const curPicked = pickedCount(files, s.skip);
      // Clicking an indeterminate or off checkbox selects all; clicking on unselects all.
      const take = nextVal === undefined ? curPicked < files.length : isTruthyCheck(nextVal);
      for (const f of files) {
        const p = f.path || "";
        if (!p) continue;
        if (take) delete s.skip[p];
        else s.skip[p] = true;
      }
      const ep = ephemeralOf(s);
      ep.commitMsgGen = (ep.commitMsgGen || 0) + 1;
    },

    pickDir(s: PanelState, _ctx: GestureContext, dir?: string, nextVal?: unknown): void {
      const targetDir = dir === "." ? "" : String(dir ?? "");
      const files = ((s.status && s.status.files) || []).filter((f) => f.status !== "conflicted");
      const group = dirGroups(files).find((g) => g.dir === targetDir);
      if (!group || group.files.length === 0) return;
      if (!s.skip || typeof s.skip !== "object") s.skip = {};
      const curPicked = pickedCount(group.files, s.skip);
      const take = nextVal === undefined ? curPicked < group.files.length : isTruthyCheck(nextVal);
      for (const f of group.files) {
        const p = f.path || "";
        if (!p) continue;
        if (take) delete s.skip[p];
        else s.skip[p] = true;
      }
      const ep = ephemeralOf(s);
      ep.commitMsgGen = (ep.commitMsgGen || 0) + 1;
    },

    async resolveConflictSide(s: PanelState, ctx: GestureContext, side?: string, path?: string): Promise<void> {
      const chosen = String(side || "") as GitConflictSide;
      const targetPath = String(path || "");
      if ((chosen !== "ours" && chosen !== "theirs") || !targetPath) return;
      await runGit(
        s,
        ctx,
        { op: "resolve-conflict", paths: [targetPath], conflictSide: chosen },
        ctx.t("Resolving conflict…"),
      );
    },

    async resolveAllConflicts(s: PanelState, ctx: GestureContext): Promise<void> {
      const conflicted = ((s.status && s.status.files) || [])
        .filter((f) => f.status === "conflicted" && f.path)
        .map((f) => String(f.path));
      if (conflicted.length === 0) return;
      const op = (s.status && s.status.operation) || "merge";
      const list = conflicted.map((p) => `- ${p}`).join("\n");
      const text = `Resolve all ${op} conflicts in the following files: keep what both sides meant, remove all conflict markers, and run the tests. Do not continue or abort the ${op} yourself.\n\nConflicted files:\n${list}`;
      await ctx.window.draftMessage({ text });
    },

    async openWorktree(s: PanelState, ctx: GestureContext, wtPath?: string): Promise<void> {
      await on.showRepository(s, ctx, wtPath);
    },

    async undoLastCommit(s: PanelState, ctx: GestureContext): Promise<void> {
      if (!isRepo(s) || s.busy) return;
      const t = ctx.t;
      // Read HEAD commit subject+body so we can restore it into CommitBox after soft reset.
      // Prefer the fresh worktree HEAD from status.worktrees; only fall back to s.history
      // when history is not stale (lazy-loaded tabs may hold an older s.history after commit).
      let restoreCommitMsg = "";
      const wtHead = currentWorktreeHead(s.status);
      const historyFresh = !ephemeralOf(s).historyStale;
      const headCommit = historyFresh
        ? ((s.history && s.history.commits) || []).find(
          (c) => Array.isArray(c.refs) && c.refs.some((r) => r === "HEAD" || String(r).startsWith("HEAD -> ")),
        )
        : undefined;
      const headHash = wtHead || (headCommit && headCommit.hash) || (historyFresh && s.history && s.history.current) || "";
      if (headHash) {
        try {
          const info = await ctx.git.showCommit({ hash: headHash });
          const subj = String((info && info.commit && info.commit.subject) || (headCommit && headCommit.subject) || "").trim();
          const body = String((info && info.body) || "").trim();
          restoreCommitMsg = body ? `${subj}\n\n${body}` : subj;
        } catch {
          if (headCommit && (!wtHead || headCommit.hash === wtHead)) {
            restoreCommitMsg = String(headCommit.subject || "").trim();
          }
        }
      }
      await runGit(
        s,
        ctx,
        { op: "reset", commit: "HEAD~1", resetMode: "soft" },
        t("Undoing last commit…"),
        restoreCommitMsg ? { restoreCommitMsg } : {},
      );
    },

    async openFile(s: PanelState, ctx: GestureContext, key?: string): Promise<void> {
      const file = findChangedFile(s, key);
      if (!file) return;
      await openWorkingDiff(s, ctx, file, true);
    },

    async openFileDiff(s: PanelState, ctx: GestureContext, key?: string): Promise<void> {
      const file = findChangedFile(s, key);
      if (!file) return;
      await openWorkingDiff(s, ctx, file, false);
    },

    async openInEditor(s: PanelState, ctx: GestureContext, key?: string): Promise<void> {
      if (!key) return;
      const loc = repoLocation(s, ctx);
      await ctx.window.openFile({
        node: loc.node,
        path: joinRepoPath(loc.repo, key),
      });
    },

    async ignorePath(s: PanelState, ctx: GestureContext, key?: string): Promise<void> {
      if (!key) return;
      const t = ctx.t;
      await runGit(s, ctx, { op: "ignore", paths: [String(key)] }, t("Ignoring…"));
    },

    // showRepository has the window show another of the project's folders
    // in this panel.
    async showRepository(_s: PanelState, ctx: GestureContext, folder?: string): Promise<void> {
      if (!folder || folder === ctx.folder) return;
      await ctx.window.showRepository({ node: ctx.node || "", folder: String(folder) });
    },

    async copyPath(_s: PanelState, ctx: GestureContext, key?: string): Promise<void> {
      if (!key) return;
      await ctx.window.copyText({ text: String(key) });
    },

    // Commit box -------------------------------------------------------------
    setMessage(s: PanelState, ctx: GestureContext, val?: unknown): void {
      s.message = String(val ?? "");
      const ep = ephemeralOf(s);
      ep.commitMsgGen = (ep.commitMsgGen || 0) + 1;
      setFolderCommitDraft(runtime, ctx.scopeKey, s.message);
    },

    toggleAmend(s: PanelState, _ctx: GestureContext, val?: unknown): void {
      s.amend = isTruthyCheck(val);
      const ep = ephemeralOf(s);
      ep.commitMsgGen = (ep.commitMsgGen || 0) + 1;
    },

    async generateCommitMessage(s: PanelState, ctx: GestureContext, mode?: unknown): Promise<void> {
      rememberLocale(s, ctx);
      const t = ctx.t;
      const ep = ephemeralOf(s);
      if (s.busy || ep.draftingCommit) return;
      const files = (s.status && s.status.files) || [];
      if (files.some((f) => f.status === "conflicted")) {
        setNote(s, t("Resolve conflicts before committing."), true);
        return;
      }
      const amend = Boolean(s.amend);
      const count = pickedCount(files, s.skip);
      if (!amend && count === 0) {
        setNote(s, t("No changes to describe."), true);
        return;
      }
      const force = mode === "force" || mode === true;
      const vals = ctx.values;
      const liveMsg = String(vals["commit-msg"] !== undefined ? vals["commit-msg"] : (s.message || ""));
      s.message = liveMsg;
      if (!force && liveMsg.trim() !== "") {
        openDialog(s, {
          kind: "confirm",
          op: "generate_commit_message",
          titleKey: "Replace commit message?",
          bodyKey: "Generating a new commit message will replace your current draft.",
          actionKey: "Replace",
          busyKey: "",
        });
        return;
      }

      const gen = (ep.commitMsgGen || 0) + 1;
      ep.commitMsgGen = gen;
      const reqId = (ep.commitDraftReqId || 0) + 1;
      ep.commitDraftReqId = reqId;
      const snapRoot = s.root;
      const snapScope = s.scopeKey;
      const snapMsg = liveMsg;
      const paths = commitPaths(files, s.skip);
      const draftReq: GitServiceDraftTextRequest = { kind: "commit", amend };
      if (paths !== undefined) {
        draftReq.paths = paths;
      }
      ep.draftingCommit = true;
      clearNote(s);

      let res: GitServiceDraftTextResponse;
      try {
        res = await ctx.git.draftText(draftReq);
      } catch (err) {
        if (ep.commitMsgGen === gen && s.root === snapRoot && s.scopeKey === snapScope) {
          setNote(s, err && typeof err === "object" && "message" in err ? String((err as { message?: unknown }).message) : String(err), true);
        }
        return;
      } finally {
        if (ep.commitDraftReqId === reqId) {
          ep.draftingCommit = false;
        }
      }

      // Drop stale response if user edited the box, changed selection/amend, or switched repo while generating.
      if (ep.commitMsgGen !== gen || s.root !== snapRoot || s.scopeKey !== snapScope) {
        return;
      }
      const latestVals = ctx.values;
      const latestLive = latestVals["commit-msg"] !== undefined ? String(latestVals["commit-msg"]) : s.message;
      if (latestLive !== snapMsg) {
        return;
      }
      if (!res || !res.available || res.error) {
        setNote(s, (res && res.error) || t("Could not generate commit message."), true);
        return;
      }
      const title = String(res.title || "").trim();
      const body = String(res.body || "").trim();
      const drafted = body ? `${title}\n\n${body}` : title;
      if (!drafted) {
        setNote(s, t("Model returned an empty commit message."), true);
        return;
      }
      s.message = drafted;
      setFolderCommitDraft(runtime, ctx.scopeKey, drafted);
    },

    async commit(s: PanelState, ctx: GestureContext, submittedText?: unknown): Promise<void> {
      rememberLocale(s, ctx);
      const t = ctx.t;
      const files = (s.status && s.status.files) || [];
      if (files.some((f) => f.status === "conflicted")) {
        setNote(s, t("Resolve conflicts before committing."), true);
        return;
      }
      const vals = ctx.values;
      const raw = submittedText !== undefined
        ? submittedText
        : (vals["commit-msg"] !== undefined ? vals["commit-msg"] : s.message);
      s.message = String(raw ?? "");
      const ep = ephemeralOf(s);
      ep.commitMsgGen = (ep.commitMsgGen || 0) + 1;
      const count = pickedCount(files, s.skip);
      const trimmed = s.message.trim();
      if (!canCommit(count, trimmed, s.amend)) {
        if (trimmed === "" && ((!s.amend && count > 0) || (s.amend && count === 0))) {
          setNote(s, t("Enter a commit message."), true);
        }
        return;
      }
      const paths = commitPaths(files, s.skip);
      const req: GitServiceRunRequest = { op: "commit", commitMessage: trimmed, amend: Boolean(s.amend) };
      if (paths !== undefined) req.paths = paths;
      await runGit(s, ctx, req, t("Committing…"), { clearCommit: true });
    },

    // Sync & worktree ops ----------------------------------------------------
    async fetch(s: PanelState, ctx: GestureContext): Promise<void> {
      await runGit(s, ctx, { op: "fetch" }, ctx.t("Fetching…"));
    },

    async pull(s: PanelState, ctx: GestureContext): Promise<void> {
      await runGit(s, ctx, { op: "pull" }, ctx.t("Pulling…"));
    },

    async pullRebase(s: PanelState, ctx: GestureContext): Promise<void> {
      await runGit(s, ctx, { op: "pull", rebase: true }, ctx.t("Pulling…"), { rebase: true });
    },

    async push(s: PanelState, ctx: GestureContext): Promise<void> {
      await runGit(s, ctx, { op: "push" }, ctx.t("Pushing…"));
    },

    async worktreeOp(s: PanelState, ctx: GestureContext, op?: string): Promise<void> {
      const t = ctx.t;
      const opName = String(op || "");
      if (opName !== "merge" && opName !== "pull-request" && opName !== "remove-worktree") return;
      const labels: Record<string, string> = {
        merge: t("Merging…"),
        "pull-request": t("Opening a pull request…"),
        "remove-worktree": t("Removing the worktree…"),
      };
      await runGit(s, ctx, { op: opName, worktree: true }, labels[opName] || t("Loading…"), { worktree: true });
    },

    // Branches ---------------------------------------------------------------
    async checkout(s: PanelState, ctx: GestureContext, branch?: string): Promise<void> {
      const name = String(branch || "");
      if (!name || (s.status && s.status.branch === name)) return;
      await runGit(s, ctx, { op: "checkout", branch: name }, ctx.t("Switching branch…"));
    },

    async trackBranch(s: PanelState, ctx: GestureContext, branch?: string): Promise<void> {
      const name = String(branch || "");
      if (!name) return;
      await runGit(s, ctx, { op: "track", branch: name }, ctx.t("Checking out…"));
    },

    async mergeBranch(s: PanelState, ctx: GestureContext, branch?: string): Promise<void> {
      const name = String(branch || "");
      if (!name) return;
      await runGit(s, ctx, { op: "merge-branch", branch: name }, ctx.t("Merging…"));
    },

    async rebaseBranch(s: PanelState, ctx: GestureContext, branch?: string): Promise<void> {
      const name = String(branch || "");
      if (!name) return;
      await runGit(s, ctx, { op: "rebase", branch: name }, ctx.t("Rebasing…"));
    },

    async copyBranch(_s: PanelState, ctx: GestureContext, branch?: string): Promise<void> {
      if (!branch) return;
      await ctx.window.copyText({ text: String(branch) });
    },

    // Stashes ----------------------------------------------------------------
    selectStash(s: PanelState, ctx: GestureContext, index?: number | string): void {
      const idx = Math.max(0, Math.floor(Number(index) || 0));
      const ep = ephemeralOf(s);
      if (ep.selectedStash && ep.selectedStash.index === idx) {
        ep.selectedStash = null;
        return;
      }
      ep.selectedStash = { index: idx, info: null, loading: true, err: "" };
      lightReload(s, ctx);
    },

    async openStashFile(s: PanelState, ctx: GestureContext, index?: number | string, path?: string): Promise<void> {
      const idx = Math.max(0, Math.floor(Number(index) || 0));
      const ep = ephemeralOf(s);
      const files = (ep.selectedStash && ep.selectedStash.index === idx && ep.selectedStash.info && ep.selectedStash.info.files) || [];
      const file = files.find((f) => f.path === path);
      if (!file) return;
      const loc = repoLocation(s, ctx);
      await ctx.window.openDiff({
        node: loc.node,
        folder: loc.folder,
        repo: loc.repo,
        path: file.path || "",
        from: file.from || "",
        status: file.status,
        added: Number(file.added) || 0,
        removed: Number(file.removed) || 0,
        binary: Boolean(file.binary),
        commit: `stash@{${idx}}`,
        base: "",
        preview: true,
      });
    },

    async stashPop(s: PanelState, ctx: GestureContext, index?: number | string): Promise<void> {
      ephemeralOf(s).selectedStash = null;
      await runGit(s, ctx, { op: "stash-pop", stash: Number(index) || 0 }, ctx.t("Popping…"));
    },

    async stashApply(s: PanelState, ctx: GestureContext, index?: number | string): Promise<void> {
      await runGit(s, ctx, { op: "stash-apply", stash: Number(index) || 0 }, ctx.t("Applying…"));
    },

    // History & commit detail ------------------------------------------------
    selectCommit(s: PanelState, ctx: GestureContext, hash?: string): void {
      const h = String(hash || "");
      ephemeralOf(s).commitAllFiles = false;
      // The selected commit, picked again, closes.
      if (!h || (s.commit && s.commit.hash === h)) {
        s.commit = { hash: "", info: null, loading: false, err: "" };
        return;
      }
      // Opened at once, its detail loading: read after it shows.
      s.commit = { hash: h, info: null, loading: true, err: "" };
      lightReload(s, ctx);
    },

    showAllCommitFiles(s: PanelState, _ctx: GestureContext): void {
      ephemeralOf(s).commitAllFiles = true;
    },

    closeCommit(s: PanelState, _ctx: GestureContext): void {
      s.commit = { hash: "", info: null, loading: false, err: "" };
    },

    async openCommitFile(s: PanelState, ctx: GestureContext, path?: string): Promise<void> {
      const file = findCommitFile(s, path);
      if (!file || !s.commit || !s.commit.hash) return;
      const loc = repoLocation(s, ctx);
      await ctx.window.openDiff({
        node: loc.node,
        folder: loc.folder,
        repo: loc.repo,
        path: file.path || "",
        from: file.from || "",
        status: file.status,
        added: Number(file.added) || 0,
        removed: Number(file.removed) || 0,
        binary: Boolean(file.binary),
        commit: s.commit.hash,
        base: "",
        preview: true,
      });
    },

    async cherryPick(s: PanelState, ctx: GestureContext, hash?: string): Promise<void> {
      const h = String(hash || "");
      if (!h) return;
      await runGit(s, ctx, { op: "cherry-pick", commit: h }, ctx.t("Cherry-picking…"));
    },

    async revertCommit(s: PanelState, ctx: GestureContext, hash?: string): Promise<void> {
      const h = String(hash || "");
      if (!h) return;
      await runGit(s, ctx, { op: "revert", commit: h }, ctx.t("Reverting…"));
    },

    async copyCommitHash(s: PanelState, ctx: GestureContext, hash?: string): Promise<void> {
      const h = String(hash || (s.commit && s.commit.hash) || "");
      if (!h) return;
      await ctx.window.copyText({ text: h });
    },

    async copyCommitSubject(s: PanelState, ctx: GestureContext, hash?: string): Promise<void> {
      const h = String(hash || "");
      const commits = (s.history && s.history.commits) || [];
      const found = commits.find((c) => c.hash === h);
      const subject = (found && found.subject) || (s.commit && s.commit.info && s.commit.info.commit && s.commit.info.commit.subject) || "";
      if (!subject) return;
      await ctx.window.copyText({ text: subject });
    },
  };

  function handleGitJob(s: PanelState, ctx: BlockContext, job: Job): void {
    if (job.status !== "completed" && job.status !== "failed") return;
    const meta = runtime.jobs.finish(job.jobId || "");
    const op = meta.op || job.tag || "";
    const output = job.result?.kind === "git" ? job.result.value.output || "" : "";
    if (job.status === "failed") {
      const errText = job.error?.message || ctx.t("Git operation failed");
      if (isRemoteSyncOp(op) && isHTTPSAuthError(errText)) {
        const retry: GitAuthRetry = {
          op,
          rebase: Boolean(meta.rebase),
          worktree: Boolean(meta.worktree),
        };
        setNote(s, errText, true, retry);
        openDialog(s, {
          kind: "auth",
          username: "",
          save: true,
          err: "",
          retry,
        });
      } else {
        setNote(s, errText, true);
      }
    } else {
      const upstream = (s.status && s.status.upstream) || "";
      setNote(s, syncSummary(op, output, upstream, ctx.t) || lastLines(output, 4));
      if (meta.clearCommit || op === "commit") {
        s.message = "";
        setFolderCommitDraft(runtime, ctx.scopeKey, "");
        s.amend = false;
        s.skip = {};
      }
      if (op === "reset" && meta.restoreCommitMsg) {
        s.message = meta.restoreCommitMsg;
        setFolderCommitDraft(runtime, ctx.scopeKey, s.message);
      }
      if (op === "stash-drop" || op === "stash-pop") {
        ephemeralOf(s).selectedStash = null;
      }
      if (op === "restack") {
        // The pull requests of the branches moved say so once read again.
        s.itemForce = true;
        s.listForce = true;
        ephemeralOf(s).stackPrs = null;
      }
      if (HEAD_MOVING_OPS.has(op)) {
        s.forgeForce = true;
      }
    }
    s.fingerprint = "";
    const ep = ephemeralOf(s);
    ep.historyStale = true;
    ep.forgePhase = false;
    ctx.reload();
  }

  return { on, handleGitJob };
}
