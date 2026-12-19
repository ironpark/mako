// Shared TypeScript types for the bundled mako-git source control plugin.
// Imported with `import type` (erased by qngg/typescript at runtime) and
// checked by TypeScript 7 (exits) in `go test ./internal/plugin/builtin/...`.

import type {
  AgentProfile,
  BlockContext,
  DagRow,
  FolderSession,
  ForgeAssetEntry,
  ForgeBranchPullRequest,
  ForgeCheckEntry,
  ForgeCommentEntry,
  ForgeItemEntry,
  ForgeServiceBranchStatusResponse,
  ForgeServiceDiffRequest,
  ForgeServiceDiffResponse,
  ForgeServiceFailedLogsRequest,
  ForgeServiceFailedLogsResponse,
  ForgeServiceListRequest,
  ForgeServiceListResponse,
  ForgeServicePullRequestDetailRequest,
  ForgeServicePullRequestDetailResponse,
  ForgeServiceRunRequest,
  ForgeServiceRunResponse,
  ForgeServiceViewRequest,
  ForgeServiceViewResponse,
  ForgeStepEntry,
  GitConflictSide,
  GitOperation,
  GitCommitEntry,
  GitFileEntry,
  GitResetMode,
  GitServiceDraftTextRequest,
  GitServiceDraftTextResponse,
  GitServiceHistoryRequest,
  GitServiceHistoryResponse,
  GitServiceRunRequest,
  GitServiceRunResponse,
  GitServiceScopedChangesRequest,
  GitServiceScopedChangesResponse,
  GitServiceShowCommitRequest,
  GitServiceShowCommitResponse,
  GitServiceSnapshotRequest,
  GitServiceSnapshotResponse,
  GitServiceStatusRequest,
  GitServiceStatusResponse,
  GitStashEntry,
  GitTarget,
  GitWorktreeInfo,
  GitWorktreeListEntry,
  Mako,
  ScopeContext,
  Session,
  TickEvent,
  Tone,
  Ui,
  UiBadge,
  UiNode,
  Variant,
} from "@mako/plugin";

export type {
  AgentProfile,
  BlockContext,
  DagRow,
  FolderSession,
  ForgeAssetEntry,
  ForgeBranchPullRequest,
  ForgeCheckEntry,
  ForgeCommentEntry,
  ForgeItemEntry,
  ForgeServiceBranchStatusResponse,
  ForgeServiceDiffRequest,
  ForgeServiceDiffResponse,
  ForgeServiceFailedLogsRequest,
  ForgeServiceFailedLogsResponse,
  ForgeServiceListRequest,
  ForgeServiceListResponse,
  ForgeServicePullRequestDetailRequest,
  ForgeServicePullRequestDetailResponse,
  ForgeServiceRunRequest,
  ForgeServiceRunResponse,
  ForgeServiceViewRequest,
  ForgeServiceViewResponse,
  ForgeStepEntry,
  GitCommitEntry,
  GitConflictSide,
  GitFileEntry,
  GitResetMode,
  GitServiceDraftTextRequest,
  GitServiceDraftTextResponse,
  GitServiceHistoryRequest,
  GitServiceHistoryResponse,
  GitServiceRunRequest,
  GitServiceRunResponse,
  GitServiceScopedChangesRequest,
  GitServiceScopedChangesResponse,
  GitServiceShowCommitRequest,
  GitServiceShowCommitResponse,
  GitServiceSnapshotRequest,
  GitServiceSnapshotResponse,
  GitServiceStatusRequest,
  GitServiceStatusResponse,
  GitStashEntry,
  GitTarget,
  GitWorktreeInfo,
  GitWorktreeListEntry,
  Mako,
  ScopeContext,
  Session,
  TickEvent,
  Tone,
  Ui,
  UiBadge,
  UiNode,
  Variant,
};

export type GitFile = GitFileEntry;
export type GitCommit = GitCommitEntry;
export type GitStash = GitStashEntry;
export type ForgeItem = ForgeItemEntry;
export type ForgeAsset = ForgeAssetEntry;
export type ForgeComment = ForgeCommentEntry;
export type ForgeCheck = ForgeCheckEntry;
export type ForgeStep = ForgeStepEntry;
export type ForgePR = ForgeBranchPullRequest;

export type Translator = (key: string, params?: Record<string, string | number | boolean>) => string;

export type PanelView = "changes" | "history" | "prs" | "issues" | "actions" | "releases";
export type DiffScope = "uncommitted" | "latest-turn" | "commits" | "branch";
export type ForgeKind = "pr" | "issue" | "run" | "release";
export type ForgeFilter = "open" | "closed" | "all";
export type MergeMethod = "merge" | "squash" | "rebase";

export type AutoFixPhase =
  | "off"
  | "watching"
  | "waiting_ci"
  | "waiting_session"
  | "asking"
  | "starting"
  | "fixing"
  | "paused"
  | "error"
  | "closed";

export interface AutoFixEvent {
  at: string;
  kind: string;
  summary: string;
  sessionId?: string;
  sessionName?: string;
  ok?: boolean;
}

export interface AutoFixUndo {
  lastHandledCiKey?: string;
  handledCommentKeys?: string[];
  attempts?: number;
  autoRuns?: number;
  lastTrigger?: string;
  lastSummary?: string;
  lastHeadOid?: string;
  lastHint?: string;
  lastDispatchAt?: number;
}

export interface AutoFixRecord {
  prNumber: number;
  scopeKey: string;
  node: string;
  folder: string;
  root: string;
  branch: string;
  localBranch: string;
  prHead: string;
  projectId: string;
  forge: string;
  prTitle: string;
  prAuthor: string;
  prFork: boolean;
  prAssociation: string;
  runId: string;
  runHead: string;
  enabled: boolean;
  autoEnabled: boolean;
  authorVerified: boolean;
  configured: boolean;
  fixCi: boolean;
  fixReviews: boolean;
  replyOnGitHub: boolean;
  anyAuthor: boolean;
  ownComments: boolean;
  allowYolo: boolean;
  maxAttempts: number;
  preferredAgent: string;
  instructions: string;
  phase: AutoFixPhase;
  pauseReason: string;
  attempts: number;
  autoRuns: number;
  lastTrigger: string;
  lastHeadOid: string;
  lastHint: string;
  lastHandledCiKey: string;
  handledCommentKeys: string[];
  baselinePending: boolean;
  waitingSessionIds?: string[];
  activeSessionId: string;
  activeSessionName: string;
  pendingRequestId: string;
  asked: boolean;
  undo: AutoFixUndo | null;
  hold: boolean;
  inFlight: boolean;
  sawBusy: boolean;
  lastDispatchAt: number;
  lastCheckAt: number;
  forgeErrors: number;
  dispatchErrors: number;
  viewerMisses: number;
  viewerRetryAt: number;
  viewerMissAt: number;
  notRepoStrikes: number;
  nextCheckAt: number;
  sharedAt: number;
  lastBgCheckAt: number;
  lastBgResult: string;
  lastBgSummary: string;
  lastSummary: string;
  lastError: string;
  events: AutoFixEvent[];
}

export interface NormalizedBranchPR extends ForgeBranchPullRequest {
  number: number;
  title: string;
  checks: string;
  draft: boolean;
  base: string;
  head: string;
  author: string;
  fork: boolean;
  headOwner: string;
  url: string;
  association: string;
}

export interface ForgeBranchState extends ForgeServiceBranchStatusResponse {
  primaryNumber?: number;
  prAuthor?: string;
  prFork?: boolean;
  prAssociation?: string;
}

export interface CommitSelectionState {
  hash: string;
  info: GitServiceShowCommitResponse | null;
  loading: boolean;
  err: string;
}

export interface StashPreviewState {
  index: number;
  info: GitServiceShowCommitResponse | null;
  loading: boolean;
  err: string;
}

export interface GitAuthRetry {
  op: "fetch" | "pull" | "push" | "pull-request";
  rebase: boolean;
  worktree: boolean;
}

export interface PanelNote {
  at?: number;
  text: string;
  err: boolean;
  authRetry: GitAuthRetry | null;
}

export interface SectionOpenState {
  changes: boolean;
  stashes: boolean;
  branches: boolean;
  worktrees: boolean;
  history: boolean;
}

export interface BranchPageState {
  local: number;
  remote: number;
}

export interface ViewedJobPayload {
  n: number;
  seqs: Record<string, number>;
}

export interface PendingJobMeta {
  op?: string;
  label?: string;
  clearCommit?: boolean;
  rebase?: boolean;
  checkout?: boolean;
  kind?: ForgeKind;
  number?: number;
  releaseId?: string;
  path?: string;
  seq?: number;
  forge?: boolean;
  quiet?: boolean;
  worktree?: boolean;
  clearComment?: boolean;
  guide?: number;
  gen?: number;
  viewed?: boolean | ViewedJobPayload;
  restoreCommitMsg?: string;
  [key: string]: unknown;
}

export interface ForgeListEntry {
  items: ForgeItem[];
  forge: string;
  ops: string[];
  filter: ForgeFilter | "";
  at: number;
  err: string;
  loading?: boolean;
}

export interface ForgeItemState {
  kind: ForgeKind;
  runId?: string;
  releaseId?: string;
  number: number;
  detail: ForgeServiceViewResponse | null;
  err: string;
  at: number;
  loading?: boolean;
  prHead?: string;
}

export interface KeptForgeItem {
  kind: ForgeKind;
  runId?: string;
  releaseId?: string;
  number: number;
  detail: ForgeServiceViewResponse;
  at: number;
}

export interface ViewedMark {
  val: boolean;
  seq: number;
  doneAt: number;
}

export interface ViewedState {
  pr: number;
  marks: Record<string, ViewedMark>;
  seq: number;
}

export interface StackPrsCache {
  items: ForgeItem[];
  at: number;
  full: boolean;
  triedAt?: number;
}

export type GuideKind = "core" | "design" | "mechanical" | "tests" | "docs" | "config";

export interface ReviewGuideSection {
  title: string;
  kind: GuideKind;
  explain: string;
  focus: string[];
  files: string[];
  other?: boolean;
}

export interface ReviewGuideData {
  summary: string;
  sections: ReviewGuideSection[];
}

export interface StoredGuideRecord {
  head: string;
  at: number;
  agent: string;
  guide: ReviewGuideData;
}

export interface ReviewGuideState {
  pr: number;
  gen?: number;
  status: "" | "fetching" | "asking" | "done" | "error";
  rec: StoredGuideRecord | null;
  err: string;
  requestId?: string;
  asked?: boolean;
  project?: string;
  root?: string;
  scopeKey?: string;
  head?: string;
  files?: string[];
  agent?: string;
}

export interface StackInfo {
  prs: ForgeItem[];
  base: string;
  index: number;
  truncated: boolean;
}

export interface DirGroup {
  dir: string;
  files: GitFile[];
  added: number;
  removed: number;
  cut?: boolean;
}

export interface TreeItem {
  key: string;
  name: string;
  dir: boolean;
  file: GitFile | null;
  children: TreeItem[];
  count: number;
  added: number;
  removed: number;
}

export interface AgentOption {
  value: string;
  label: string;
}

// Discriminated union for panel dialogs.
// Note: AuthDialog intentionally omits any `password` field so credentials are
// never stored in block state, serialized on sleep(), or echoed in UiNode.Value.
export interface AutoFixDialog {
  kind: "autofix";
  prNumber: number;
  enabled: boolean;
  defaultEnabled: boolean;
  fixCi: boolean;
  fixReviews: boolean;
  replyOnGitHub: boolean;
  anyAuthor: boolean;
  ownComments: boolean;
  allowYolo: boolean;
  maxAttempts: number;
  preferredAgent: string;
  instructions: string;
  agentOptions: AgentOption[];
  err?: string;
}

export interface PullRequestDialog {
  kind: "pr";
  title: string;
  body: string;
  base: string;
  draft: boolean;
  drafting?: boolean;
  draftGen?: number;
  draftReqId?: number;
  confirmReplace?: boolean;
  err?: string;
}

export interface ReleaseDialog {
  kind: "release";
  tag: string;
  target: string;
  title: string;
  body: string;
  draft: boolean;
  prerelease: boolean;
  generateNotes: boolean;
  err?: string;
}

export interface IssueCreateDialog {
  kind: "issue-create";
  title: string;
  body: string;
  labels: string;
  assignees: string;
  suggestions: string[];
  err?: string;
}

export interface PrEditDialog {
  kind: "pr-edit";
  number: number;
  title: string;
  body: string;
  labels: string;
  suggestions: string[];
  err?: string;
}

export type PrStatusFilter = "all" | "ready" | "draft" | "checks_failed" | "needs_review" | "approved";

export interface ForgeListFilterState {
  query: string;
  labels: string[];
  author: string;
  prStatus: PrStatusFilter;
}

export interface MergeDialog {
  kind: "merge";
  stack?: boolean;
  number?: number;
  numbers: number[];
  titles: string[];
  heads: string[];
  base: string;
  method: MergeMethod;
  err?: string;
}

export interface ConfirmDialog {
  kind: "confirm";
  op: GitOperation | "generate_commit_message" | "release-delete";
  forge?: boolean;
  paths?: string[];
  branch?: string;
  branches?: string[];
  stash?: number;
  commit?: string;
  resetMode?: GitResetMode;
  restoreCommitMsg?: string;
  force?: boolean;
  worktree?: boolean;
  worktreePath?: string;
  number?: number;
  releaseId?: string;
  base?: string;
  variant?: Variant;
  titleKey: string;
  titleParams?: Record<string, string | number | boolean>;
  bodyKey: string;
  bodyParams?: Record<string, string | number | boolean>;
  actionKey: string;
  busyKey: string;
  err?: string;
}

export interface AuthDialog {
  kind: "auth";
  username: string;
  save: boolean;
  retry?: GitAuthRetry | null;
  err?: string;
}

export interface BranchDialog {
  kind: "branch";
  commit?: string;
  value: string;
  err?: string;
}

export interface StashDialog {
  kind: "stash";
  value: string;
  paths?: string[];
  err?: string;
}

export interface TagDialog {
  kind: "tag";
  commit: string;
  value: string;
  err?: string;
}

export type PanelDialog =
  | AutoFixDialog
  | PullRequestDialog
  | ReleaseDialog
  | IssueCreateDialog
  | PrEditDialog
  | MergeDialog
  | ConfirmDialog
  | AuthDialog
  | BranchDialog
  | StashDialog
  | TagDialog;

// Non-persisted runtime state attached to a panel instance. Omitted wholesale
// by attachStateSerializer() on save()/sleep() so it never bloats or leaks
// across reloads.
export interface PanelEphemeralState {
  lightLoad: boolean;
  statusFresh: boolean;
  forgePhase: boolean;
  settingsChanged: boolean;
  historyStale: boolean;
  draftingCommit: boolean;
  commitMsgGen: number;
  commitDraftReqId: number;
  commitAllFiles: boolean;
  allPrFiles: boolean;
  viewedOpen: boolean;
  keptItems: KeptForgeItem[];
  stackPrs: StackPrsCache | null;
  guide: ReviewGuideState | null;
  guideRuns: Record<number, ReviewGuideState>;
  guideGen: number;
  guideOpen: Record<string, boolean>;
  collapsedDirs: Record<string, boolean>;
  selectedStash: StashPreviewState | null;
  changesFilter: string;
  branchesFilter: string;
  historyFilter: string;
  listFilters: Partial<Record<"pr" | "issue", ForgeListFilterState>>;
  viewer: string;
  afActivityOpen: boolean;
  afDialogActivityOpen: boolean;
}

export interface PanelState {
  status: GitServiceStatusResponse | null;
  statusErr: string;
  root: string;
  base: string;
  diffScope: DiffScope;
  turnSessionId: string;
  scoped: GitServiceScopedChangesResponse | null;
  scopedErr: string;
  branchCommits: GitServiceHistoryResponse | null;
  branchCommitsErr: string;
  scopeCommitHash: string;
  scopeCommit: CommitSelectionState;
  history: GitServiceHistoryResponse | null;
  fingerprint: string;
  historyErr: string;
  forge: ForgeBranchState | null;
  forgeErr: string;
  forgeKey: string;
  forgeBranch: string;
  forgeAt: number;
  forgeForce: boolean;
  prPick: number;
  prsOpen: boolean;
  autofix: AutoFixRecord | null;
  commit: CommitSelectionState;
  skip: Record<string, boolean>;
  message: string;
  amend: boolean;
  busy: string;
  note: PanelNote;
  open: SectionOpenState;
  allChanges: boolean;
  changesPage: number;
  branchPage: BranchPageState;
  dialog: PanelDialog | null;
  jobs: Record<string, PendingJobMeta>;
  locale: string;
  scopeKey: string;
  view: PanelView;
  forgeName: string;
  forgeChecked: boolean;
  lists: Partial<Record<ForgeKind, ForgeListEntry>>;
  filters: { pr: ForgeFilter; issue: ForgeFilter };
  listForce: boolean;
  item: ForgeItemState | null;
  itemForce: boolean;
  comment: string;
  viewed?: ViewedState;
  revalidateForge?: boolean;
  otherAutoFixEnabled?: boolean;
  ephemeral?: PanelEphemeralState;
  toJSON?: () => Record<string, unknown>;
}
