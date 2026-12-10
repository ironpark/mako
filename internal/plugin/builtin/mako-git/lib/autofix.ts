// Barrel re-export for PR Auto-fix modules.

export type {
  ActionableComment,
  ActionableComments,
  AgentChoice,
  AutoFixContext,
  AutoFixPanelState,
  AutoFixPromptInput,
  AutoFixRec,
  AutoFixRuntimeEvent,
  AutoFixRuntimePhase,
  AutoFixSession,
  AutoFixTypeChecks,
  AutoFixUndoSnapshot,
  BackgroundIndexEntry,
  CommentTrust,
  EnableAutoFixOptions,
  EvaluateOptions,
  EvaluateOtherOptions,
  EvaluateReason,
  EvaluateResult,
  ExternalPrOptions,
  FallbackAgent,
  LoadAutoFixOptions,
  PrAuthorInfo,
  SelectSessionOptions,
  SessionPick,
  TargetSession,
  UndoField,
} from "./autofix/types.js";

export {
  DETAIL_POLL_MS,
  FORGE_BACKOFF_BASE_MS,
  MAX_ATTEMPT_CHOICES,
  MAX_AUTO_RUNS,
  MAX_BACKGROUND_PRS,
  MAX_FORGE_BACKOFF_MS,
  POLL_SECONDS,
  REPLY_MARKER,
} from "./autofix/types.js";

export {
  autoFixAvailable,
  commentFingerprint,
  computeCiKey,
  expectedLocalBranch,
  findActionableComments,
  findFailedChecks,
  formatAgentChoice,
  hasPendingChecks,
  isActionableReviewComment,
  isBackgroundReady,
  isBotAuthor,
  isExternalOrNonAuthorPr,
  isFailedConclusion,
  isPrOpen,
  isTrustedAuthor,
  listAvailableAgents,
  normalizePath,
  parsePreferredAgent,
  selectFallbackAgent,
  selectTargetSession,
  sessionBusy,
} from "./autofix/policy.js";

export {
  buildAutoFixPrompt,
  forgeName,
  headUtf8,
  tailUtf8,
  utf8Length,
  wellFormed,
} from "./autofix/prompt.js";

export {
  defaultAutoFix,
  enableAutoFix,
  normalizeAutoFix,
  readAutoFixDefault,
} from "./autofix/store.js";

export { createAutoFix } from "./autofix/engine.js";
