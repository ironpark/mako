// Shared types and constants for PR Auto-fix.

import type { HostErrorCode, ScopedStorageApi } from "@mako/plugin";
import type {
  AgentProfile,
  AutoFixEvent,
  AutoFixPhase,
  AutoFixRecord,
  AutoFixUndo,
  ForgeBranchState,
  ForgeCheck,
  ForgeComment,
  ForgeServiceFailedLogsResponse,
  GitServiceStatusResponse,
  PanelState,
  ScopeContext,
  Session,
} from "../types.js";

// AutoFixRuntimePhase is every phase a record takes at runtime: the shared
// AutoFixPhase, and the idle sub-phases idlePhase and evaluate set, which the
// panel's strip shows (lib/view/lines.js).
export type AutoFixRuntimePhase = AutoFixPhase | "waiting_ci" | "waiting_session" | "paused";

// AutoFixRuntimeEvent is an event as appendEvent writes it: its time is an
// ISO 8601 string (the panel's ago() reads it so); records saved by other
// versions may carry a number.
export interface AutoFixRuntimeEvent extends Omit<AutoFixEvent, "at"> {
  at: string | number;
}

// UndoField names what a dispatch changes that a refused start takes back.
export type UndoField =
  | "lastHandledCiKey"
  | "attempts"
  | "autoRuns"
  | "handledCommentKeys"
  | "lastTrigger"
  | "lastSummary";

// AutoFixUndoSnapshot is what snapshot() keeps of a record before a start:
// the UNDO_FIELDS alone (an AutoFixUndo of older records still fits).
export type AutoFixUndoSnapshot = Partial<Pick<AutoFixRecord, UndoField>> | AutoFixUndo;

// AutoFixRec is an Auto-fix record as this module keeps it: an
// AutoFixRecord whose phase, events, and undo are as wide as at runtime. An
// AutoFixRecord (PanelState.autofix) is assignable to it.
export interface AutoFixRec extends Omit<AutoFixRecord, "phase" | "events" | "undo"> {
  phase: AutoFixRuntimePhase;
  events: AutoFixRuntimeEvent[];
  undo: AutoFixUndoSnapshot | null;
}

// AutoFixPanelState is what Auto-fix reads of a panel's state (PanelState),
// or of the state a background evaluation builds for a record.
export interface AutoFixPanelState {
  status?: GitServiceStatusResponse | null;
  forge?: ForgeBranchState | null;
  forgeAt?: number;
  autofix: AutoFixRec | null;
}

// AutoFixContext is what Auto-fix reads of a block's ScopeContext, or of the
// context a background evaluation builds for a record. A ScopeContext is
// assignable to it.
export interface AutoFixContext {
  scope?: string;
  scopeKey?: string;
  node?: string;
  folder?: string;
  projectId?: string;
  sessionId?: string;
  tab?: { readonly key: string } | null;
  storage?: Pick<ScopedStorageApi, "getItem">;
}

export type Ctx = AutoFixContext | null | undefined;

// AutoFixSession is a session as listSessions and session events give it.
// The branch is optional: a host that does not know it leaves it out.
export type AutoFixSession = Session & { branch?: string };

// TargetSession is a session selectTargetSession may send to: it has an ID.
export type TargetSession = AutoFixSession & { id: string };

// BackgroundIndexEntry names a record that a tick or session event may resume.
export interface BackgroundIndexEntry {
  scopeKey: string;
  prNumber: number;
}

// CommentTrust is whose review comments may start a fix.
export interface CommentTrust {
  viewer?: string;
  anyAuthor?: boolean;
  ownComments?: boolean;
}

// PrAuthorInfo is what tells who opened a pull request, as a branch's
// status (pr* fields) or a pull request's detail gives it.
export interface PrAuthorInfo {
  author?: string;
  fork?: boolean;
  association?: string;
  prAuthor?: string;
  prFork?: boolean;
  prAssociation?: string;
}

export interface ExternalPrOptions {
  requireViewer?: boolean;
}

// ActionableComment is a review comment that may start a fix, with its
// fingerprint.
export interface ActionableComment extends ForgeComment {
  _fp: string;
}

export interface ActionableComments {
  all: ActionableComment[];
  unhandled: ActionableComment[];
}

export interface SelectSessionOptions {
  allowYolo?: boolean;
  branch?: string;
}

// SessionPick is the session selectTargetSession picked, if any.
export interface SessionPick {
  session: TargetSession | null;
  busy: boolean;
  skippedYolo: boolean;
  waitingSessionIds?: string[];
}

// AgentChoice is an agent and profile, as the preferredAgent setting names
// them ("agent|profile").
export interface AgentChoice {
  agent: string;
  profile: string;
}

// FallbackAgent is an agent selectFallbackAgent may start: it has a name.
export type FallbackAgent = AgentProfile & { agent: string };

export interface AutoFixPromptInput {
  forge?: string;
  prNumber?: number;
  prTitle?: string;
  prUrl?: string;
  branch?: string;
  base?: string;
  headOid?: string;
  runId?: string;
  failedChecks?: readonly ForgeCheck[] | null;
  failedLogs?: ForgeServiceFailedLogsResponse | null;
  newComments?: readonly ForgeComment[] | null;
  instructions?: string;
  replyOnGitHub?: boolean;
  manual?: boolean;
}

export interface LoadAutoFixOptions {
  applyDefault?: boolean;
}

export interface EnableAutoFixOptions {
  auto?: boolean;
}

export interface EvaluateOptions {
  manual?: boolean;
  fresh?: boolean;
  background?: boolean;
  pollMs?: number;
  record?: AutoFixRec;
}

export interface EvaluateOtherOptions {
  fresh?: boolean;
}

export type DispatchFailReason = "send_failed" | "no_agent" | "start_failed";

// EvaluateReason says why an evaluation sent no fix, or "dispatched"-like
// outcomes of a background one.
export type EvaluateReason =
  | "no_pr"
  | "remote"
  | "pr_closed"
  | "disabled"
  | "busy"
  | "not_ready"
  | "starting"
  | "in_flight"
  | "held"
  | "backoff"
  | "throttled"
  | "detail_error"
  | "wrong_branch"
  | "viewer_unknown"
  | "external_pr"
  | "ci_pending"
  | "paused"
  | "nothing_to_fix"
  | "cooldown"
  | "session_busy"
  | "yolo_skipped"
  | "not_repo"
  | "repo_unavailable"
  | "git_error"
  | DispatchFailReason;

// EvaluateResult is what an evaluation did: whether it sent a fix, and how
// (mode), or why not (reason).
export interface EvaluateResult {
  dispatched: boolean;
  reason?: EvaluateReason;
  mode?: "session" | "start";
  sessionId?: string;
  requestId?: string;
  asked?: boolean;
  held?: boolean;
  summary?: string;
  error?: string;
}

// LiveBranchResult is what checkLiveBackgroundBranch read of the folder's
// checkout.
export type LiveBranchResult =
  | { ok: true; status: GitServiceStatusResponse }
  | { ok: false; reason: "git_error" | "not_repo" | "wrong_branch"; summary?: string; error?: string; code?: HostErrorCode };

export interface AutoFixEventInput {
  kind?: string;
  summary?: string;
  sessionId?: string;
  sessionName?: string;
  ok?: boolean;
}

export interface IdleCi {
  pendingCi: boolean;
  failed: boolean;
}

// What the panel and the host hand this module must fit the narrower types
// it reads them as: checked here, at no cost at runtime.
type Assert<T extends true> = T;
export type AutoFixTypeChecks = [
  Assert<ScopeContext extends AutoFixContext ? true : false>,
  Assert<PanelState extends AutoFixPanelState ? true : false>,
  Assert<AutoFixRecord extends AutoFixRec ? true : false>,
  Assert<Session extends AutoFixSession ? true : false>,
];

// ---------------------------------------------------------------------------
// Constants
// ---------------------------------------------------------------------------

export const STORAGE_PREFIX = "autofix:pr:";
// INDEX_KEY keeps the records to poll or resume on session events in
// global storage so the daemon can resume polling them with no open panel.
export const INDEX_KEY = "autofix:index";
// BG_CURSOR_KEY remembers where round-robin background evaluation stopped so
// multi-PR schedules advance fairly across ticks and runtime sleeps.
export const BG_CURSOR_KEY = "autofix:bg-cursor";
// MAX_BACKGROUND_PRS bounds how many pull requests may be enabled at once so
// autofix_default or open panels cannot register an unbounded polling queue.
export const MAX_BACKGROUND_PRS = 16;
// A pending start's record is named, in global storage, under its request,
// for the event that tells how it went, which may come after the runtime
// slept and forgot the records.
export const REQUEST_PREFIX = "autofix:req:";
export const MAX_HANDLED_COMMENTS = 300;
export const MAX_EVENTS = 10;
export const MAX_PROMPT_COMMENTS = 30;
export const MAX_PROMPT_CHECKS = 30;
export const MAX_COMMENT_RUNES = 2000;
export const MAX_INSTRUCTION_RUNES = 4000;
// The user's instructions take at most MAX_INSTRUCTION_BYTES of UTF-8, and
// never so much that comments and logs keep less than MIN_DATA_BYTES.
export const MAX_INSTRUCTION_BYTES = 8 * 1024;
export const MIN_DATA_BYTES = 10 * 1024;
export const MAX_LOG_BYTES = 14_000;
// A prompt fits in a message, which sessions:write bounds at 32 KiB of
// UTF-8: what the forge wrote is cut to fit.
export const MAX_PROMPT_BYTES = 30 * 1024;
// A CI fix waits a little after the last one, against fix-and-fail loops.
export const MIN_CI_COOLDOWN_MS = 20_000;
// After FREE_AUTO_RUNS automatic fixes, each next one waits longer, and
// after MAX_AUTO_RUNS Auto-fix pauses until the user resets it or fixes now:
// a flood of comments, or an agent that forgets REPLY_MARKER, cannot keep
// an agent busy.
export const FREE_AUTO_RUNS = 3;
export const AUTO_BACKOFF_MS = 30_000;
export const MAX_AUTO_BACKOFF_MS = 10 * 60_000;
export const MAX_AUTO_RUNS = 10;
// A session still idle this soon after a dispatch has not picked it up yet.
export const PICKUP_GRACE_MS = 90_000;
// A start that tells nothing this long after is taken for lost: longer when
// the user is asked first, for the ask waits ten minutes for an answer.
export const START_TIMEOUT_MS = 3 * 60_000;
export const ASK_TIMEOUT_MS = 13 * 60_000;
// A panel that has not loaded this long is taken for closed.
export const VIEW_STALE_MS = 3 * 60_000;

// The panel loads every POLL_SECONDS while an Auto-fix is on, and reads the
// pull request at each load: DETAIL_POLL_MS is a little shorter, so that a
// load a little early still reads it.
export const POLL_SECONDS = 20;
export const DETAIL_POLL_MS = (POLL_SECONDS - 5) * 1000;
// Forge errors back off exponentially from 2x the poll interval up to 10m.
export const FORGE_BACKOFF_BASE_MS = POLL_SECONDS * 2 * 1000;
export const MAX_FORGE_BACKOFF_MS = 10 * 60_000;

// REPLY_MARKER ends every reply the agent posts, so that its own replies are
// never taken for new review comments.
export const REPLY_MARKER = "<!-- mako-autofix -->";

export const MAX_ATTEMPT_CHOICES = [1, 2, 3, 5];

// The fields a dispatch changes that a start the user refused takes back.
export const UNDO_FIELDS: readonly UndoField[] = [
  "lastHandledCiKey",
  "attempts",
  "autoRuns",
  "handledCommentKeys",
  "lastTrigger",
  "lastSummary",
];
