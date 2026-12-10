// Panel gesture actions assembler and origin-routed Git/Forge/Guide job handlers.

import type { PanelRuntime } from "./data.js";
import { createAutoFixActions } from "./actions/autofix.js";
import { createDialogActions } from "./actions/dialogs.js";
import { createForgeActions } from "./actions/forge.js";
import { createGitActions } from "./actions/git.js";
import { createGitRunner, syncSummary } from "./actions/helpers.js";

export { syncSummary };

function mergeHandlers<A extends Record<string, unknown>, B extends Record<string, unknown>>(
  target: A,
  source: B,
): A & B {
  for (const name of Object.keys(source)) {
    if (Object.prototype.hasOwnProperty.call(target, name)) {
      throw new Error(`handler ${name} twice`);
    }
  }
  return Object.assign(target, source);
}

export function createActions(runtime: PanelRuntime) {
  const runGit = createGitRunner(runtime);
  const git = createGitActions(runtime, runGit);
  const forge = createForgeActions(runtime);
  const autofix = createAutoFixActions(runtime);
  const dialogs = createDialogActions({
    runGit,
    generateCommitMessage: git.on.generateCommitMessage,
    deleteRelease: forge.on.deleteRelease,
  });

  const combinedOn = mergeHandlers(
    mergeHandlers(
      mergeHandlers({ ...git.on }, autofix.on),
      dialogs.on,
    ),
    forge.on,
  );

  return {
    on: combinedOn,
    handleGitJob: git.handleGitJob,
    handleForgeJob: forge.handleForgeJob,
    openCommand: forge.openCommand,
    handleGuideJob: forge.handleGuideJob,
  };
}
