// Pull request Auto-fix gesture handlers.

import type { GestureContext } from "@mako/plugin";
import type {
  AgentOption,
  ForgeBranchState,
  PanelState,
  ScopeContext,
} from "../types.js";
import {
  MAX_ATTEMPT_CHOICES,
  MAX_BACKGROUND_PRS,
  autoFixAvailable,
  enableAutoFix as turnOnAutoFix,
  formatAgentChoice,
  isPrOpen,
  listAvailableAgents,
  readAutoFixDefault,
} from "../autofix.js";
import type { PanelRuntime } from "../data.js";
import { closeDialog, ephemeralOf, openDialog, setNote } from "../state.js";
import { isTruthyCheck } from "./helpers.js";

type AutoFixSwitchKey =
  | "enabled"
  | "fixCi"
  | "fixReviews"
  | "replyOnGitHub"
  | "anyAuthor"
  | "ownComments"
  | "allowYolo";

// The Auto-fix dialog's switches, each a field of the record.
const AUTOFIX_SWITCHES: readonly AutoFixSwitchKey[] = [
  "enabled",
  "fixCi",
  "fixReviews",
  "replyOnGitHub",
  "anyAuthor",
  "ownComments",
  "allowYolo",
];

function isAutoFixSwitch(field: string): field is AutoFixSwitchKey {
  return (AUTOFIX_SWITCHES as readonly string[]).includes(field);
}

// hasAutoFixPr says the panel shows a pull request Auto-fix can work on: of
// a folder of this node's.
export function hasAutoFixPr(
  s: PanelState,
  ctx: ScopeContext,
): s is PanelState & { forge: ForgeBranchState & { hasPr: true; prNumber: number } } {
  return Boolean(s.forge && s.forge.hasPr && s.forge.prNumber && autoFixAvailable(ctx));
}

export function createAutoFixActions(runtime: PanelRuntime) {
  const { mako, autoFix } = runtime;

  const on = {
    async toggleAutoFix(s: PanelState, ctx: GestureContext): Promise<void> {
      const t = ctx.t;
      if (!hasAutoFixPr(s, ctx) || !isPrOpen(s.forge.prState)) return;
      const af = await autoFix.loadAutoFixState(s, ctx, s.forge.prNumber);
      if (!af) return;
      if (af.enabled) {
        autoFix.disableAutoFix(af);
        await autoFix.saveAutoFixState(s, ctx);
        return;
      }
      await autoFix.hydrateBackgroundRecords();
      if (!autoFix.canEnableAnotherPr(af)) {
        setNote(s, t("Auto-fix limit reached ({max} pull requests).", { max: MAX_BACKGROUND_PRS }), true);
        return;
      }
      turnOnAutoFix(af);
      await autoFix.saveAutoFixState(s, ctx);
      autoFix.wakeViews(af);
      const res = await autoFix.evaluateAutoFix(s, ctx, { manual: false });
      if (res && res.dispatched) {
        ctx.toast(t("Auto-fix sent a fix for PR #{number}.", { number: s.forge.prNumber }));
      }
    },

    async disableAutoFix(s: PanelState, ctx: GestureContext): Promise<void> {
      if (!hasAutoFixPr(s, ctx)) return;
      const af = await autoFix.loadAutoFixState(s, ctx, s.forge.prNumber);
      if (!af) return;
      autoFix.disableAutoFix(af);
      await autoFix.saveAutoFixState(s, ctx);
    },

    async fixNow(s: PanelState, ctx: GestureContext): Promise<void> {
      const t = ctx.t;
      if (!hasAutoFixPr(s, ctx) || !isPrOpen(s.forge.prState)) return;
      if (s.dialog && s.dialog.kind === "autofix") closeDialog(s);
      const res = await autoFix.evaluateAutoFix(s, ctx, { manual: true });
      if (res && res.dispatched) {
        ctx.toast(t("Auto-fix sent a fix for PR #{number}.", { number: s.forge.prNumber }));
      } else if (res && res.reason === "starting") {
        setNote(s, t("An Auto-fix agent is starting for this pull request."), false);
      } else if (res && res.reason === "nothing_to_fix") {
        setNote(s, t("Checks pass and no review comments are open."), false);
      } else if (res && res.reason === "busy") {
        setNote(s, t("Auto-fix is already checking this pull request."), false);
      } else if (res && res.error) {
        setNote(s, res.error, true);
      }
    },

    async resetAutoFix(s: PanelState, ctx: GestureContext): Promise<void> {
      if (!hasAutoFixPr(s, ctx)) return;
      const af = await autoFix.loadAutoFixState(s, ctx, s.forge.prNumber);
      if (!af) return;
      autoFix.resetAutoFix(af);
      await autoFix.saveAutoFixState(s, ctx);
      if (af.enabled) await autoFix.evaluateAutoFix(s, ctx, { manual: false });
    },

    async undoAutoFix(s: PanelState, ctx: GestureContext): Promise<void> {
      if (!hasAutoFixPr(s, ctx)) return;
      const af = await autoFix.loadAutoFixState(s, ctx, s.forge.prNumber);
      if (!af) return;
      if (!autoFix.undoAutoFix(af)) return;
      await autoFix.saveAutoFixState(s, ctx);
      s.forgeForce = true;
    },

    toggleAutoFixActivity(s: PanelState): void {
      const ep = ephemeralOf(s);
      ep.afActivityOpen = !ep.afActivityOpen;
    },

    toggleAutoFixDialogActivity(s: PanelState): void {
      const ep = ephemeralOf(s);
      ep.afDialogActivityOpen = !ep.afDialogActivityOpen;
    },

    async openAutoFixSession(_s: PanelState, ctx: GestureContext, sessionId?: string): Promise<void> {
      const sid = String(sessionId || "");
      if (!sid) return;
      await ctx.window.openSession({ sessionId: sid });
    },

    async openAutoFixSettings(s: PanelState, ctx: GestureContext): Promise<void> {
      if (!hasAutoFixPr(s, ctx)) return;
      const af = await autoFix.loadAutoFixState(s, ctx, s.forge.prNumber);
      if (!af) return;
      const defaultEnabled = await readAutoFixDefault(ctx, mako);
      const agentOptions: AgentOption[] = [{ value: "", label: ctx.t("Auto (default agent)") }];
      for (const a of await listAvailableAgents(mako)) {
        if (!a || !a.agent || a.agent === "shell" || a.installed === false) continue;
        const value = formatAgentChoice(a.agent, a.profile || "");
        const label = a.label || (a.profile ? `${a.agent} (${a.profile})` : a.agent);
        if (!agentOptions.some((o) => o.value === value)) agentOptions.push({ value, label });
      }
      openDialog(s, {
        kind: "autofix",
        prNumber: s.forge.prNumber,
        enabled: Boolean(af.enabled),
        defaultEnabled,
        fixCi: af.fixCi !== false,
        fixReviews: af.fixReviews !== false,
        replyOnGitHub: af.replyOnGitHub !== false,
        anyAuthor: Boolean(af.anyAuthor),
        ownComments: Boolean(af.ownComments),
        allowYolo: Boolean(af.allowYolo),
        maxAttempts: Number(af.maxAttempts) || 3,
        preferredAgent: af.preferredAgent || "",
        instructions: af.instructions || "",
        agentOptions,
      });
    },

    setAutoFixDialogField(s: PanelState, _ctx: GestureContext, field?: string, val?: unknown): void {
      const d = s.dialog;
      if (!d || d.kind !== "autofix") return;
      const key = String(field || "");
      if (isAutoFixSwitch(key)) {
        d[key] = isTruthyCheck(val);
      } else if (key === "maxAttempts") {
        const n = Number(val);
        if (MAX_ATTEMPT_CHOICES.includes(n)) d.maxAttempts = n;
      } else if (key === "preferredAgentLabel") {
        const opts = Array.isArray(d.agentOptions) ? d.agentOptions : [];
        const found = opts.find((o) => o.label === String(val || ""));
        d.preferredAgent = found ? found.value : "";
      } else if (key === "instructions") {
        d.instructions = String(val ?? "");
      }
    },

    async saveAutoFixSettings(s: PanelState, ctx: GestureContext): Promise<void> {
      const d = s.dialog;
      if (!d || d.kind !== "autofix") return;
      const vals = ctx.values;
      const instructions = vals["af-instructions"] !== undefined
        ? String(vals["af-instructions"])
        : String(d.instructions || "");
      const af = await autoFix.loadAutoFixState(s, ctx, d.prNumber);
      if (!af) return;
      af.fixCi = Boolean(d.fixCi);
      af.fixReviews = Boolean(d.fixReviews);
      af.replyOnGitHub = Boolean(d.replyOnGitHub);
      af.anyAuthor = Boolean(d.anyAuthor);
      af.ownComments = Boolean(d.ownComments);
      af.allowYolo = Boolean(d.allowYolo);
      af.maxAttempts = MAX_ATTEMPT_CHOICES.includes(Number(d.maxAttempts)) ? Number(d.maxAttempts) : 3;
      af.preferredAgent = String(d.preferredAgent || "");
      af.instructions = instructions.trim();
      const wasOn = af.enabled;
      if (d.enabled) {
        if (!wasOn) {
          await autoFix.hydrateBackgroundRecords();
          if (!autoFix.canEnableAnotherPr(af)) {
            closeDialog(s);
            setNote(s, ctx.t("Auto-fix limit reached ({max} pull requests).", { max: MAX_BACKGROUND_PRS }), true);
            return;
          }
        }
        turnOnAutoFix(af);
      } else {
        autoFix.disableAutoFix(af);
      }
      closeDialog(s);
      await autoFix.saveAutoFixState(s, ctx);
      if (af.enabled && !wasOn) autoFix.wakeViews(af);
      if (af.enabled) await autoFix.evaluateAutoFix(s, ctx, { manual: false });
    },
  };

  return { on };
}
