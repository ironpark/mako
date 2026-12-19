// Source control for a folder, including its work tree, forge, and PR Auto-fix.
import type { BlockContext, BlockSubscription, Plugin, PluginEvent, ScopeContext } from "@mako/plugin";
import { createActions } from "./lib/actions.js";
import { POLL_SECONDS, autoFixAvailable } from "./lib/autofix.js";
import { BRANCH_PENDING_POLL_SECONDS, createPanelRuntime, hasPendingBranchChecks, loadPanel, setFolderCommitDraft } from "./lib/data.js";
import { FORGE_KINDS, FORGE_POLL_SECONDS, REVALIDATE_SECONDS, hasForge } from "./lib/forge.js";
import { catalog } from "./lib/i18n.js";
import { NOTE_KEEP_SECONDS, ephemeralOf, initialState, isRepo } from "./lib/state.js";
import type { PanelState } from "./lib/types.js";
import { renderLayout } from "./lib/view/layout.js";

const plugin: Plugin = {
  activate(mako) {
    mako.i18n.register(catalog);
    const runtime = createPanelRuntime(mako);
    const { autoFix } = runtime;
    const actions = createActions(runtime);
    mako.commands.register("open", actions.openCommand);

    // Release the original panel's job and finish durable work when its tab closes.
    async function fallback(ev: PluginEvent, ctx: ScopeContext): Promise<void> {
      if (ev.topic !== "job.started" && ev.topic !== "job.completed" && ev.topic !== "job.failed") return;
      const job = ev.payload;
      if (job.kind === "agent-start") return autoFix.handleStartJob(job);
      if (job.kind === "agent-ask") return actions.handleGuideJob(job);
      if (job.kind !== "git" && job.kind !== "forge") return;
      if (ev.topic === "job.started") return;
      runtime.jobs.finish(job.jobId || "");
      const scope = job.origin?.scope || ev.scope || ctx.scopeKey;
      if (ev.topic === "job.failed" && job.error?.message) {
        await mako.window.toast({ message: job.error.message });
      }
      if (!scope) return;
      if (job.kind === "git" && job.tag === "commit" && ev.topic === "job.completed") setFolderCommitDraft(runtime, scope, "");
      mako.blocks.reload("panel", scope);
    }
    for (const topic of ["job.started", "job.completed", "job.failed"]) mako.events.on(topic, fallback);
    for (const topic of ["session.status", "session.ended", "session.turnCompleted"]) {
      mako.events.on(topic, autoFix.handleSessionEvent);
    }
    mako.background?.onTick(autoFix.handleTick);

    mako.blocks.register<PanelState>("panel", {
      state: initialState(),
      refresh(state: PanelState, ctx: BlockContext): number {
        if (state.note.at && state.note.text && !state.note.err && !state.note.authRetry) return NOTE_KEEP_SECONDS;
        if (!isRepo(state)) return 0;
        if (hasPendingBranchChecks(state)) return BRANCH_PENDING_POLL_SECONDS;
        if (state.revalidateForge) return REVALIDATE_SECONDS;
        if (autoFixAvailable(ctx) && (state.autofix?.enabled || state.otherAutoFixEnabled)) return POLL_SECONDS;
        return hasForge(state) && FORGE_KINDS[state.view] ? FORGE_POLL_SECONDS : 0;
      },
      subscribes(_state: PanelState, ctx: BlockContext): readonly BlockSubscription[] {
        return ctx.scopeKey ? [
          { topic: "git.changed", target: ctx.scopeKey, reload: true },
          { topic: "settings.changed", reload: true },
        ] : [];
      },
      load: (state, ctx) => loadPanel(state, ctx, runtime),
      render: renderLayout,
      on: actions.on,
      async onEvent(state: PanelState, ctx: BlockContext, ev: PluginEvent): Promise<void> {
        if (ev.topic === "git.changed") {
          ephemeralOf(state).forgePhase = false;
          return;
        }
        if (ev.topic === "settings.changed") {
          ephemeralOf(state).settingsChanged = true;
          return;
        }
        if (ev.topic !== "job.started" && ev.topic !== "job.completed" && ev.topic !== "job.failed") return;
        const job = ev.payload;
        switch (job.kind) {
          case "git": return actions.handleGitJob(state, ctx, job);
          case "forge": return actions.handleForgeJob(state, ctx, job);
          case "agent-ask": return actions.handleGuideJob(job, state, ctx);
          case "agent-start": return autoFix.handleStartJob(job);
        }
      },
    });
  },
};

export default plugin;
