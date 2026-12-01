// Bundled first-party source control plugin (mako-git).
// The window's source control tab: a folder's work tree (changes, commit,
// stashes, branches, history) and its repository's forge (pull requests,
// issues, Actions runs, and pull request Auto-fix) in one panel, tabbed
// compact or standalone wide, in English and Korean, its git and forge
// operations asynchronous.

import type {
  ForgeDoneEvent,
  GitDoneEvent,
  Mako,
  Plugin,
  ScopeContext,
  SessionEvent,
  TickEvent,
  Ui,
} from "@mako/plugin";
import type { PanelState } from "./lib/types.js";
import { createActions } from "./lib/actions.js";
import {
  POLL_SECONDS,
  anyAutoFixEnabled,
  createAutoFixEventHandlers,
} from "./lib/autofix.js";
import {
  BRANCH_PENDING_POLL_SECONDS,
  anyPendingBranchChecks,
  loadPanel,
} from "./lib/data.js";
import { FORGE_POLL_SECONDS, REVALIDATE_SECONDS, forgeShown } from "./lib/forge.js";
import { catalog } from "./lib/i18n.js";
import { NOTE_KEEP_SECONDS, forgeRevalidating, initialState, noteExpiring } from "./lib/state.js";
import { renderLayout } from "./lib/view/layout.js";

type ActionsBundle = ReturnType<typeof createActions>;
type AutoFixEventHandlers = ReturnType<typeof createAutoFixEventHandlers>;

let gitDoneHandler: ActionsBundle["handleGitDone"] | null = null;
let forgeDoneHandler: ActionsBundle["handleForgeDone"] | null = null;
let autoFixHandlers: AutoFixEventHandlers | null = null;
let askHandlers: ActionsBundle | null = null;

const plugin: Plugin = {
  activate(mako: Mako): void {
    mako.i18n.register(catalog);
    const actions = createActions(mako);
    const { on, handleGitDone, handleForgeDone, openCommand } = actions;
    gitDoneHandler = handleGitDone;
    forgeDoneHandler = handleForgeDone;
    askHandlers = actions;
    autoFixHandlers = createAutoFixEventHandlers(mako);
    mako.commands.register("open", openCommand);

    mako.blocks.register<PanelState>("panel", {
      state: initialState(),
      // The host reads refresh before each load: the panel polls the pull
      // request's checks and comments while an Auto-fix is on, the forge
      // soon after a click showed it as last read, and while a panel shows
      // its tabs, and loads on Git's changes alone otherwise.
      get refresh(): number {
        // A note of what went well goes on the next load, as soon as the
        // host loads again (15 seconds at the least).
        if (noteExpiring()) return NOTE_KEEP_SECONDS;
        if (anyPendingBranchChecks()) return BRANCH_PENDING_POLL_SECONDS;
        if (anyAutoFixEnabled()) return POLL_SECONDS;
        // A click showed the forge as last read: what went stale is read
        // soon, by a timed load, not while the user waits on the click.
        if (forgeRevalidating()) return REVALIDATE_SECONDS;
        return forgeShown() ? FORGE_POLL_SECONDS : 0;
      },
      load(s: PanelState, ctx: ScopeContext): Promise<void> {
        return loadPanel(s, ctx, mako);
      },
      render(s: PanelState, ui: Ui, ctx: ScopeContext) {
        return renderLayout(s, ui, ctx);
      },
      on,
    });
  },

  on: {
    gitDone(ev: GitDoneEvent): void {
      if (typeof gitDoneHandler === "function") {
        gitDoneHandler(ev);
      }
    },
    forgeDone(ev: ForgeDoneEvent): void | Promise<void> {
      if (typeof forgeDoneHandler === "function") {
        return forgeDoneHandler(ev);
      }
    },
    agentStarted(ev: SessionEvent): void | Promise<void> {
      if (autoFixHandlers) return autoFixHandlers.handleAgentStarted(ev);
    },
    agentRefused(ev: SessionEvent): void | Promise<void> {
      if (autoFixHandlers) return autoFixHandlers.handleAgentRefused(ev);
    },
    sessionStatus(ev: SessionEvent): void | Promise<void> {
      if (autoFixHandlers) return autoFixHandlers.handleSessionEvent(ev);
    },
    sessionEnded(ev: SessionEvent): void | Promise<void> {
      if (autoFixHandlers) return autoFixHandlers.handleSessionEvent(ev);
    },
    // A review guide's agent: its answer, or why none.
    agentAskStarted(ev: SessionEvent): void {
      if (askHandlers) askHandlers.handleAgentAskStarted(ev);
    },
    agentAnswered(ev: SessionEvent): void | Promise<void> {
      if (askHandlers) return askHandlers.handleAgentAnswered(ev).then(() => undefined);
    },
    agentAskFailed(ev: SessionEvent): void {
      if (askHandlers) askHandlers.handleAgentAskFailed(ev);
    },
    tick(ev: TickEvent): void | Promise<void> {
      if (autoFixHandlers) return autoFixHandlers.handleTick(ev);
    },
  },
};

export default plugin;
