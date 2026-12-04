package apigen

import (
	"fmt"
	"strings"
)

// genJS writes the bindings: hostApi(call) builds mako.<group>.<method>,
// each calling call(name, request), which the runtime's prelude makes a
// call into the daemon (internal/plugin/prelude.js). Nothing is checked
// here: the daemon checks every call, so the bindings are a convenience
// and no boundary.
func genJS(a *api) []byte {
	var b strings.Builder
	b.WriteString("// " + a.header() + "\n\n")
	if a.Version == V2 {
		writeCodec(&b, a)
		b.WriteString("// Bind once per invocation. Detached promises keep this invocation's token.\n")
		b.WriteString("export function hostApi(call, token) {\n  return Object.freeze({\n    Error: MakoError,\n")
	} else {
		b.WriteString("// hostApi builds the Host API's bindings over call(method, request), which\n")
		b.WriteString("// returns a promise of the method's response.\n")
		b.WriteString("export function hostApi(call) {\n  return Object.freeze({\n")
	}
	for _, s := range a.services {
		fmt.Fprintf(&b, "    %s: Object.freeze({\n", s.js)
		for _, m := range s.methods {
			if a.Version == V2 {
				fmt.Fprintf(&b, "      %s: (req) => invoke(call, token, %q, %q, %q, req),\n", m.js, m.key(), m.in.name, m.out.name)
			} else {
				fmt.Fprintf(&b, "      %s: (req) => call(%q, req),\n", m.js, m.key())
			}
		}
		b.WriteString("    }),\n")
	}
	b.WriteString("  });\n}\n")
	return []byte(b.String())
}

// genDTS writes the types of the bindings, after what a plugin module,
// its blocks and the UI vocabulary are (dtsPreamble).
func genDTS(a *api) []byte {
	var b strings.Builder
	b.WriteString("// " + a.header() + "\n")
	if a.Version == V1 {
		b.WriteString(dtsPreamble)
	} else {
		b.WriteString(v2Declarations)
	}
	fmt.Fprintf(&b, "\n// The Host API, from proto/mako/plugin/%s. A method that needs a permission\n", a.Version)
	b.WriteString("// fails unless the plugin's manifest asks for it and the user allowed it.\n\n")
	b.WriteString("export interface HostApi {\n")
	if a.Version == V2 {
		b.WriteString("  readonly Error: typeof MakoError;\n")
	}
	for _, s := range a.services {
		prefixed(&b, "  ", "/** ", oneLine(s.doc))
		fmt.Fprintf(&b, "  readonly %s: %sApi;\n", s.js, s.short)
	}
	b.WriteString("}\n")
	for _, s := range a.services {
		b.WriteString("\n")
		jsdoc(&b, "", s.doc)
		fmt.Fprintf(&b, "export interface %sApi {\n", s.short)
		for _, m := range s.methods {
			doc := m.doc
			need := "Needs no permission."
			switch {
			case m.perm == "net":
				need = "Needs net:<host> for the URL's host."
			case m.perm != PermNone:
				need = "Needs " + m.perm + "."
			}
			if m.unavailable {
				need += " Not available in this version of mako: it fails."
			}
			if doc != "" {
				doc += "\n\n"
			}
			jsdoc(&b, "  ", doc+need)
			optional := "?"
			if a.Version == V2 && m.in.requiresInput() {
				optional = ""
			}
			fmt.Fprintf(&b, "  %s(req%s: %s): Promise<%s>;\n", m.js, optional, m.in.name, m.out.name)
		}
		b.WriteString("}\n")
	}
	for _, e := range a.enums {
		b.WriteString("\n")
		jsdoc(&b, "", e.doc)
		quoted := make([]string, len(e.values))
		for i, v := range e.values {
			if a.Version == V2 {
				v = EnumCase(e.name, v)
			}
			quoted[i] = fmt.Sprintf("%q", v)
		}
		fmt.Fprintf(&b, "export type %s = %s;\n", e.name, strings.Join(quoted, " | "))
	}
	for _, m := range a.messages {
		b.WriteString("\n")
		jsdoc(&b, "", m.doc)
		if len(m.variants) > 0 {
			fmt.Fprintf(&b, "export type %s = {\n", m.name)
		} else {
			fmt.Fprintf(&b, "export interface %s {\n", m.name)
		}
		for _, f := range m.fields {
			if f.group != nil {
				continue
			}
			jsdoc(&b, "  ", f.doc)
			optional := "?"
			if a.Version == V2 && f.requiredEnum() {
				optional = ""
			}
			fmt.Fprintf(&b, "  %s%s: %s;\n", f.json, optional, tsType(f))
		}
		b.WriteString("}")
		for _, g := range m.variants {
			var cases []string
			for _, arm := range g.arms {
				typ := strings.TrimSuffix(tsType(arm), " | null")
				if arm.topic != nil {
					cases = append(cases, fmt.Sprintf("{ topic: %q; payload: %s }", arm.topic.name, typ))
				} else {
					cases = append(cases, fmt.Sprintf("{ kind: %q; value: %s }", snakeToKebab(arm.name), typ))
				}
			}
			if g.arms[0].topic != nil {
				fmt.Fprintf(&b, " & (\n  %s\n)", strings.Join(cases, " |\n  "))
			} else {
				optional := ""
				if g.optional {
					optional = "?"
				}
				fmt.Fprintf(&b, " & { %s%s:\n  %s\n}", lowerCamel(snakeToCamel(g.name)), optional, strings.Join(cases, " |\n  "))
			}
		}
		if len(m.variants) > 0 {
			b.WriteString(";")
		}
		b.WriteString("\n")
	}
	return []byte(b.String())
}

func (f *field) requiredEnum() bool {
	return f.enum != nil && !f.optional && !f.repeated && f.group == nil
}

func (m *message) requiresInput() bool {
	for _, g := range m.variants {
		if !g.optional {
			return true
		}
	}
	for _, f := range m.fields {
		if f.requiredEnum() {
			return true
		}
	}
	return false
}

func tsType(f *field) string {
	if f.mapVal != nil {
		return "Record<string, " + tsType(f.mapVal) + ">"
	}
	var t string
	switch {
	case f.msg != nil:
		t = f.msg.name
	case f.enum != nil:
		t = f.enum.name
	case f.scalar == "string":
		t = "string"
	case f.scalar == "bytes":
		t = "string /* base64 */"
	case f.scalar == "bool":
		t = "boolean"
	default:
		t = "number"
	}
	if f.repeated {
		return t + "[]"
	}
	if f.msg != nil {
		return t + " | null"
	}
	return t
}

func jsdoc(b *strings.Builder, indent, doc string) {
	if doc == "" {
		return
	}
	lines := docLines(doc)
	if len(lines) == 1 {
		b.WriteString(indent + "/** " + lines[0] + " */\n")
		return
	}
	b.WriteString(indent + "/**\n")
	prefixed(b, indent, " * ", doc)
	b.WriteString(indent + " */\n")
}

// oneLine is a doc's first sentence or line, for a property's comment.
func oneLine(doc string) string {
	lines := docLines(doc)
	if len(lines) == 0 {
		return ""
	}
	return lines[0] + " */"
}

// dtsPreamble is what the schema does not say: a plugin's module, its
// blocks and commands, and the UI vocabulary, which the runtime's prelude
// carries out and internal/plugin/uitree checks.
const dtsPreamble = `//
// The types of a mako plugin's JavaScript: its module, what it is given,
// and the Host API. See docs/plugins.md.

/** A plugin's entry module exports a plugin as its default. */
export interface Plugin {
  /** Runs when the plugin starts: register the blocks and commands here. */
  activate(mako: Mako): void | Promise<void>;
  /**
   * The handlers of the events the plugin subscribed to with
   * mako.sessions.subscribe, by kind: the daemon calls the one of an
   * event's kind, starting the plugin for it if it is not running.
   */
  on?: PluginEvents;
}

/** What a plugin does on each kind of event it subscribed to or requested. */
export interface PluginEvents {
  sessionStarted?(event: SessionEvent): void | Promise<void>;
  sessionEnded?(event: SessionEvent): void | Promise<void>;
  sessionSlept?(event: SessionEvent): void | Promise<void>;
  sessionStatus?(event: SessionEvent): void | Promise<void>;
  agentMessage?(event: SessionEvent): void | Promise<void>;
  agentStarted?(event: SessionEvent): void | Promise<void>;
  agentRefused?(event: SessionEvent): void | Promise<void>;
  layoutChanged?(event: SessionEvent): void | Promise<void>;
  layoutRefused?(event: SessionEvent): void | Promise<void>;
  /** Fired when an asynchronous mako.decision.submit evaluation completes. */
  decisionAnswered?(event: SessionEvent): void | Promise<void>;
  /** Fired when an asynchronous mako.decision.submit evaluation fails. */
  decisionFailed?(event: SessionEvent): void | Promise<void>;
  /** Fired when a previously pending mako.agents.ask question is approved by the user and starts running. */
  agentAskStarted?(event: SessionEvent): void | Promise<void>;
  /** Fired when an asynchronous mako.agents.ask question completes. */
  agentAnswered?(event: SessionEvent): void | Promise<void>;
  /** Fired when an asynchronous mako.agents.ask question fails, is refused, or is canceled. */
  agentAskFailed?(event: SessionEvent): void | Promise<void>;
  /** Fired when CRDT-synced SQLite rows arrive from a trusted peer node. */
  dbSync?(event: DbSyncEvent): void | Promise<void>;
  /** Fired when an asynchronous mako.git.run operation finishes. */
  gitDone?(event: GitDoneEvent): void | Promise<void>;
  /** Fired when an asynchronous mako.forge.run operation finishes. */
  forgeDone?(event: ForgeDoneEvent): void | Promise<void>;
  /** Fired on a scheduled background tick for bundled plugins. */
  tick?(event: TickEvent): void | Promise<void>;
}

/** Event delivered to on.gitDone when a git.run job completes. */
export interface GitDoneEvent {
  readonly job: string;
  readonly scopeKey: string;
  readonly op: string;
  readonly ok: boolean;
  readonly output: string;
  readonly error: string;
}

/** Event delivered to on.forgeDone when a forge.run job completes. */
export interface ForgeDoneEvent {
  readonly job: string;
  readonly scopeKey: string;
  readonly op: string;
  readonly number: number;
  readonly ok: boolean;
  readonly output: string;
  readonly error: string;
}

/** Event delivered to on.tick on scheduled daemon background ticks. */
export interface TickEvent {
  readonly intervalMs: number;
  readonly watched: boolean;
  readonly embedded: boolean;
  readonly budgetMs: number;
  readonly maxPerTick: number;
  readonly watchedScopes?: readonly string[];
}

/** Background tick scheduler exposed on mako.background for bundled plugins. */
export interface BackgroundApi {
  set(spec: { interval: number; scopes: readonly string[] }): void;
  clear(): void;
}

/** Event delivered to on.dbSync when remote peers merge synced SQLite rows. */
export interface DbSyncEvent {
  readonly scope: PluginScope;
  readonly scopeKey: string;
  readonly tables: readonly string[];
  readonly rows: number;
}

/** Nested or flat map of translation keys to template strings. */
export type I18nMessages = { readonly [key: string]: string | I18nMessages };

/** Plugin localization helper exposed on mako.i18n. */
export interface I18nApi {
  /** Registers or merges locale catalogs keyed by BCP-47 tag (e.g. "en", "ko", "ko-KR"). */
  register(catalog: Record<string, I18nMessages>): void;
  /** Looks up key with fallback (exact tag -> primary subtag -> "en" -> key) and replaces {name} placeholders. */
  t(key: string, params?: Record<string, string | number | boolean>, locale?: string): string;
}

/** Decision model helper exposed on mako.decision (needs decision permission). */
export interface DecisionHelpers {
  status(): Promise<StatusResponse>;
  evaluate(request: Record<string, any> | string, opts?: { timeoutMs?: number }): Promise<Record<string, any>>;
  tryEvaluate(request: Record<string, any> | string, opts?: { timeoutMs?: number }): Promise<
    { ok: true; result: Record<string, any> } | { ok: false; unavailable: boolean; error: string }
  >;
  submit(request: Record<string, any> | string, opts?: { timeoutMs?: number; tag?: string }): Promise<SubmitResponse>;
  score(state: any, instructions: string, levels: readonly string[], opts?: { timeoutMs?: number }): Promise<Record<string, any>>;
  choice(state: any, instructions: string, options: readonly string[], opts?: { timeoutMs?: number }): Promise<Record<string, any>>;
  yes(state: any, instructions: string, opts?: { timeoutMs?: number }): Promise<boolean>;
}

/** One-shot agent ask helper exposed on mako.agents (needs agents:ask permission). */
export interface AgentsHelpers {
  list(): Promise<AgentProfile[]>;
  ask(req: Omit<AskAgentRequest, "jsonSchema"> & { jsonSchema?: string | Record<string, any> }): Promise<AskAgentResponse>;
  cancel(requestId: string | CancelAskRequest): Promise<CancelAskResponse>;
}

/** Scoped one-shot agent ask helper bound to a ScopeContext's projectId and first root. */
export interface ScopedAgentsApi {
  list(): Promise<AgentProfile[]>;
  ask(req: Omit<AskAgentRequest, "jsonSchema"> & { jsonSchema?: string | Record<string, any> }): Promise<AskAgentResponse>;
  cancel(requestId: string | CancelAskRequest): Promise<CancelAskResponse>;
}

/** What activate is given: the Host API, and the plugin's blocks, commands, tools, and i18n. */
export interface Mako extends Omit<HostApi, "decision" | "agents"> {
  readonly blocks: Blocks;
  readonly commands: CommandsApi & Commands;
  readonly tools: Tools;
  readonly i18n: I18nApi;
  readonly decision: DecisionHelpers;
  readonly agents: AgentsApi & AgentsHelpers;
  readonly background?: BackgroundApi;
}

/** Declared scope kind of a plugin block, tool, or setting. */
export type PluginScope = "global" | "space" | "project" | "session" | "folder";

/** Scoped storage helper bound to a ScopeContext's scopeKey. */
export interface ScopedStorageApi {
  getItem(key: string): Promise<GetItemResponse>;
  setItem(key: string, value: string): Promise<SetItemResponse>;
  deleteItem(key: string): Promise<DeleteItemResponse>;
  listKeys(prefix?: string): Promise<ListKeysResponse>;
}

/** Scoped settings helper bound to a ScopeContext's scopeKey. */
export interface ScopedSettingsApi {
  getSetting(key: string): Promise<GetSettingResponse>;
  listSettings(): Promise<ListSettingsResponse>;
}

/** Query result row object mapped from columns and JSON cell values. */
export interface ScopedDbQueryResult {
  readonly columns: readonly string[];
  readonly rows: readonly Record<string, any>[];
  readonly truncated: boolean;
}

/** Scoped SQLite and CRDT sync helper bound to a ScopeContext's scopeKey. */
export interface ScopedDbApi {
  query(sql: string, params?: readonly any[]): Promise<ScopedDbQueryResult>;
  exec(sql: string, params?: readonly any[]): Promise<ExecResponse>;
  batch(statements: readonly { sql: string; params?: readonly any[] }[]): Promise<BatchResponse>;
  stats(): Promise<StatsResponse>;
  syncEnable(table: string): Promise<SyncEnableResponse>;
  syncPut(table: string, id: string, doc: Record<string, any> | string): Promise<SyncPutResponse>;
  syncDelete(table: string, id: string): Promise<SyncDeleteResponse>;
}

/** Scoped private data-directory file helper bound to a ScopeContext's scopeKey. */
export interface ScopedDatafsApi {
  read(path: string, opts?: { offset?: number; length?: number }): Promise<ReadDataResponse>;
  write(path: string, content: string | { text?: string; data?: string; makeDirs?: boolean }, opts?: { makeDirs?: boolean }): Promise<WriteDataResponse>;
  list(path?: string, opts?: { recursive?: boolean }): Promise<ListDataResponse>;
  stat(path: string): Promise<StatDataResponse>;
  mkdir(path: string): Promise<MkdirDataResponse>;
  delete(path: string, opts?: { recursive?: boolean }): Promise<DeleteDataResponse>;
  move(fromPath: string, toPath: string, opts?: { makeDirs?: boolean }): Promise<MoveDataResponse>;
  stats(): Promise<DataStatsResponse>;
}

/** Scoped Git helper bound to a ScopeContext's target folder/scope. */
export interface ScopedGitApi {
  status(req?: GitServiceStatusRequest): Promise<GitServiceStatusResponse>;
  scopedChanges(req?: GitServiceScopedChangesRequest): Promise<GitServiceScopedChangesResponse>;
  history(req?: GitServiceHistoryRequest): Promise<GitServiceHistoryResponse>;
  showCommit(req?: string | GitServiceShowCommitRequest): Promise<GitServiceShowCommitResponse>;
  watch(req?: GitServiceWatchRequest): Promise<GitServiceWatchResponse>;
  unwatch(req?: GitServiceUnwatchRequest): Promise<GitServiceUnwatchResponse>;
  run(req?: GitServiceRunRequest): Promise<GitServiceRunResponse>;
  draftText(req?: GitServiceDraftTextRequest): Promise<GitServiceDraftTextResponse>;
}

/** Scoped Forge helper bound to a ScopeContext's target folder/scope. */
export interface ScopedForgeApi {
  branchStatus(req?: string | ForgeServiceBranchStatusRequest): Promise<ForgeServiceBranchStatusResponse>;
  pullRequestDetail(req?: number | ForgeServicePullRequestDetailRequest): Promise<ForgeServicePullRequestDetailResponse>;
  failedLogs(req?: number | ForgeServiceFailedLogsRequest): Promise<ForgeServiceFailedLogsResponse>;
  list(req?: string | ForgeServiceListRequest): Promise<ForgeServiceListResponse>;
  view(req?: ForgeServiceViewRequest): Promise<ForgeServiceViewResponse>;
  run(req?: ForgeServiceRunRequest): Promise<ForgeServiceRunResponse>;
  diff(req?: number | ForgeServiceDiffRequest): Promise<ForgeServiceDiffResponse>;
}

/** Scoped window intent helpers bound to a ScopeContext's node/folder/scope. */
export interface ScopedUiApi {
  openDiff(opts: Record<string, any>): Promise<RunCommandResponse>;
  searchDiff(opts?: Record<string, any>): Promise<RunCommandResponse>;
  openFile(opts: string | Record<string, any>): Promise<RunCommandResponse>;
  openTab(opts: string | Record<string, any>): Promise<RunCommandResponse>;
  closeTab(opts?: string | Record<string, any>): Promise<RunCommandResponse>;
  openSession(opts: string | Record<string, any>): Promise<RunCommandResponse>;
  copy(text: string): Promise<RunCommandResponse>;
  openForge(opts: Record<string, any>): Promise<RunCommandResponse>;
  showRepository(opts: string | Record<string, any>): Promise<RunCommandResponse>;
  createPullRequest(opts?: Record<string, any>): Promise<RunCommandResponse>;
  newSession(opts?: Record<string, any>): Promise<RunCommandResponse>;
  draftMessage(text: string): Promise<RunCommandResponse>;
  toast(msg: string): Promise<RunCommandResponse>;
  openUrl(url: string): Promise<RunCommandResponse>;
}

/** Session attached to a folder scope (revision 64). */
export interface FolderSession {
  readonly id: string;
  readonly name: string;
  readonly agent: string;
  readonly status: string;
  readonly hasCheckpoint?: boolean;
}

/** Active workspace scope context passed to block lifecycle hooks and scoped tools. */
export interface ScopeContext {
  readonly scope: PluginScope;
  readonly scopeKey: string;
  readonly spaceId: string;
  readonly spaceName: string;
  readonly projectId: string;
  readonly projectName: string;
  readonly sessionId: string;
  /** Sessions currently associated with this folder scope (revision 64). */
  readonly sessions?: readonly FolderSession[];
  readonly node: string;
  readonly folder: string;
  readonly view: { readonly standalone: boolean };
  readonly tab: { readonly key: string; readonly params: Readonly<Record<string, any>> } | null;
  readonly roots: readonly string[];
  /** For a folder scope, the project's folders on its node when it has several (revision 58). */
  readonly folders: readonly string[];
  /** True when the app runs against an embedded in-process daemon. */
  readonly embedded: boolean;
  /** Active BCP-47 language tag from the front-end (defaults to "en"). */
  readonly locale: string;
  /** Translates a key using the context's locale with {name} placeholder interpolation. */
  t(key: string, params?: Record<string, string | number | boolean>): string;
  readonly storage: ScopedStorageApi;
  readonly settings: ScopedSettingsApi;
  readonly db: ScopedDbApi;
  readonly datafs: ScopedDatafsApi;
  readonly agents: ScopedAgentsApi;
  readonly git: ScopedGitApi;
  readonly forge: ScopedForgeApi;
  readonly ui: ScopedUiApi;
}

export interface Blocks {
  /** Registers a block the manifest declares under contributes.block. */
  register<S extends object>(id: string, block: Block<S>): void;
  /** The state of a block registered, optionally for a specific scopeKey. */
  state<S extends object = any>(id: string, scopeKey?: string): S;
  /** Latest form field values carried by the current block event, keyed by node id and key. */
  values(id: string, scopeKey?: string): Record<string, string>;
  /** Has a block's load run again once the current call ends, optionally for a specific scopeKey. */
  reload(id: string, scopeKey?: string): void;
  /** Returns the active ScopeContext for the block currently being invoked. */
  context(id: string): ScopeContext;
}

export interface Commands {
  /** Registers what a command the manifest declares does. */
  register(id: string, run: (ctx: ScopeContext, arg: string) => void | Promise<void>): void;
}

export interface Tools {
  /** Registers an MCP tool declared under contributes.tool for running agents to call. */
  register(id: string, run: (args: Record<string, any>, ctx: ScopeContext) => any | Promise<any>): void;
}

/** A block: state, loaded and drawn as render says, changed by on's messages. */
export interface Block<S extends object> {
  /** The state it starts with; JSON. */
  state: S;
  /** Fills the state: when the block is first shown, and every refresh seconds while it shows. */
  load?(state: S, ctx: ScopeContext): void | Promise<void>;
  /** Seconds between loads while the block shows; at least 15. */
  refresh?: number;
  /** Draws the state, as a tree of the UI vocabulary. It may not call the Host API. */
  render(state: S, ui: Ui, ctx: ScopeContext): UiNode;
  /** What each message a node sends does to the state. */
  on?: Record<string, (state: S, ...args: any[]) => void | Promise<void>>;
}

/** A colour, as a token of the theme; never a value. */
export type Tone = "" | "muted" | "faint" | "accent" | "success" | "warning" | "danger";

/** Visual style variant token, interpreted by node kind. */
export type Variant =
  | ""
  | "primary"
  | "secondary"
  | "outline"
  | "ghost"
  | "danger"
  | "soft"
  | "solid"
  | "spinner"
  | "ring"
  | "follow"
  | "badge"
  | "cards"
  | "toolbar"
  | "segmented"
  | "section"
  | "dashed"
  | "context"
  | "mono"
  | "caption"
  | "heading"
  | "search"
  | "password"
  | "pills"
  | "underline"
  | "compact"
  | "striped"
  | "unified"
  | "split"
  | "text"
  | "rect"
  | "circle";

/** Checkbox / tree-item tri-state value. */
export type CheckState = "" | "on" | "off" | "mixed" | boolean;

/** Badge descriptor for tree_item, dag rows, and graph nodes. */
export type UiBadge = string | { text: string; tone?: Tone; variant?: Variant; icon?: string };

/** Row descriptor for a commit DAG node. */
export interface DagRow {
  id: string;
  parents?: readonly string[];
  text: string;
  detail?: string;
  meta?: string;
  badges?: readonly UiBadge[];
  tone?: Tone;
  strong?: boolean;
  icon?: string;
  metaBadges?: readonly UiBadge[];
}

/** Line descriptor for a diff node. */
export interface DiffLine {
  kind?: string;
  text: string;
  oldLine?: number;
  newLine?: number;
}

/** A message a node sends: its name in on, then arguments, JSON. */
export type Message = [string, ...any[]];

export interface NodeOptions {
  /** Tells siblings apart across renders; a node's id is its keys' path. */
  key?: string | number;
  /** Optional label text (e.g. beside a progress spinner). */
  text?: string;
  tone?: Tone;
  /** Style variant for button or card nodes. */
  variant?: Variant;
  weight?: "medium" | "semibold";
  size?: "small" | "large";
  /** Shares out a row's or column's room left. */
  grow?: number;
  /** Room between a container's children, in px. */
  gap?: number;
  /** Column count (1..6) for a grid container. */
  columns?: number;
  /** Initial primary pane ratio (0.1..0.9) for a split container. */
  ratio?: number;
  /** On a root column, row, or split, skips outer auto-scroll so inner scroll panes can fill. */
  fill?: boolean;
  /** A bundled icon for an icon, button, collapsible, or tree_item node. */
  icon?: string;
  /** Initial expanded/selected state for toggle, collapsible, or tree_item. */
  checked?: boolean;
  /** Secondary/meta text on tree_item, or focused node ID on graph. */
  value?: string;
  disabled?: boolean;
  onTap?: Message;
  onDoubleTap?: Message;
  /** Sent with the new value last: toggle/collapsible/tree_item (bool), select/tabs/input/textarea/breadcrumb index/graph node ID (string). */
  onChange?: Message;
  /** Sent with an input's or textarea's text last when Return is pressed. */
  onSubmit?: Message;
  /** On markdown, sent with the clicked link target last. */
  onLink?: Message;
  /** Payload carried when this node is dragged onto a drop target. */
  drag?: string;
  /** Optional drag group tag matched against a target's dropAccept. */
  dragGroup?: string;
  /** Sent with the dragged node's drag payload last when dropped on this node. */
  onDrop?: Message;
  /** Restricts this drop target to drags whose dragGroup is in the list. */
  dropAccept?: string[];
  /** Scroll or split container direction: "vertical", "horizontal", or "auto" (split). */
  direction?: "vertical" | "horizontal" | "auto";
  /** Maximum height in px for scroll (0..4000) or graph canvas (120..1200). */
  maxHeight?: number;
  layout?: string;
  minimap?: boolean;
  placeholder?: string;
  /** A chart's or graph's caption, said above it and read out with it. */
  caption?: string;
  /** A chart's names of its points/slices, or a table's column headers. */
  labels?: (string | number)[];
  badges?: readonly UiBadge[];
  check?: CheckState;
  onCheck?: Message;
  contextMenu?: string;
  contextArg?: string;
  rows?: readonly DagRow[];
  min?: number;
  max?: number;
  step?: number;
  diffLines?: readonly DiffLine[];
  diffFrom?: string;
  diffTo?: string;
  language?: string;
  width?: number;
  height?: number;
  pan?: boolean;
  zoom?: boolean;
}

/** A series of a chart: at most 200 finite numbers (1..16 non-negative for donut/pie), its colour a token. */
export interface ChartSeries {
  name?: string;
  values: number[];
  tone?: Tone;
}

/** A node in a declarative interactive graph canvas. */
export interface GraphNode {
  id: string;
  label: string;
  group?: string;
  tone?: Tone;
  subtitle?: string;
  /** Positive finite weight (> 0); defaults to 1. */
  weight?: number;
  shape?: string;
  icon?: string;
  status?: string;
  badges?: readonly UiBadge[];
  x?: number;
  y?: number;
  hasPos?: boolean;
  pinned?: boolean;
  contextMenu?: string;
  contextArg?: string;
}

/** An edge connecting two GraphNodes by id. */
export interface GraphEdge {
  from: string;
  to: string;
  label?: string;
  tone?: Tone;
  dashed?: boolean;
  active?: boolean;
  animated?: boolean;
  kind?: string;
}

/** A node of a block's tree; its methods set what NodeOptions do. */
export interface UiNode {
  key(k: string | number): this;
  tone(t: Tone): this;
  variant(v: Variant): this;
  weight(w: "medium" | "semibold"): this;
  size(s: "small" | "large"): this;
  grow(n?: number): this;
  gap(px: number): this;
  columns(n: number): this;
  ratio(r: number): this;
  fill(on?: boolean): this;
  icon(name: string): this;
  checked(on?: boolean): this;
  value(v: string): this;
  disabled(on?: boolean): this;
  badges(list: readonly UiBadge[]): this;
  check(state: CheckState): this;
  onCheck(name: string, ...args: any[]): this;
  contextMenu(key: string, arg?: string): this;
  contextArg(arg: string): this;
  onTap(name: string, ...args: any[]): this;
  onDoubleTap(name: string, ...args: any[]): this;
  onChange(name: string, ...args: any[]): this;
  layout(mode: string): this;
  minimap(on?: boolean): this;
  onSubmit(name: string, ...args: any[]): this;
  onLink(name: string, ...args: any[]): this;
  drag(payload: string, group?: string): this;
  onDrop(name: string, ...args: any[]): this;
  dropAccept(...groups: string[]): this;
  placeholder(p: string): this;
  language(lang: string): this;
  min(v: number): this;
  max(v: number): this;
  step(v: number): this;
  diffFrom(s: string): this;
  diffTo(s: string): this;
  width(w: number): this;
  height(h: number): this;
  pan(on?: boolean): this;
  zoom(on?: boolean): this;
}

/** The UI vocabulary: the only nodes a block draws. */
export interface Ui {
  column(children: UiNode[], opts?: NodeOptions): UiNode;
  row(children: UiNode[], opts?: NodeOptions): UiNode;
  toolbar(children: UiNode[], opts?: NodeOptions): UiNode;
  stack(children: UiNode[], opts?: NodeOptions): UiNode;
  card(children: UiNode[], opts?: NodeOptions): UiNode;
  scroll(children: UiNode[], opts?: NodeOptions): UiNode;
  wrap(children: UiNode[], opts?: NodeOptions): UiNode;
  grid(columns: number, children: UiNode[], opts?: NodeOptions): UiNode;
  grid(children: UiNode[], opts?: NodeOptions): UiNode;
  split(first: UiNode, second: UiNode, opts?: NodeOptions): UiNode;
  split(children: [UiNode, UiNode], opts?: NodeOptions): UiNode;
  collapsible(title: string, children: UiNode[], opts?: NodeOptions): UiNode;
  breadcrumb(segments: string[], opts?: NodeOptions): UiNode;
  tree(items: UiNode[], opts?: NodeOptions): UiNode;
  treeItem(label: string, opts?: NodeOptions): UiNode;
  treeItem(label: string, children: UiNode[], opts?: NodeOptions): UiNode;
  menu(face: string | { text?: string; icon?: string }, items: UiNode[], opts?: NodeOptions): UiNode;
  contextMenu(key: string, items: UiNode[], opts?: NodeOptions): UiNode;
  menuItem(text: string, opts?: NodeOptions): UiNode;
  checkbox(state: CheckState | null | undefined, label: string, opts?: NodeOptions): UiNode;
  dialog(title: string, items: UiNode[], opts?: NodeOptions): UiNode;
  dag(rows: readonly DagRow[], opts?: NodeOptions): UiNode;
  dag(rows: readonly DagRow[], detail: UiNode[], opts?: NodeOptions): UiNode;
  diff(lines: readonly DiffLine[], opts?: NodeOptions): UiNode;
  alert(title: string, opts?: NodeOptions): UiNode;
  alert(title: string, children: UiNode[], opts?: NodeOptions): UiNode;
  empty(title: string, opts?: NodeOptions): UiNode;
  empty(title: string, children: UiNode[], opts?: NodeOptions): UiNode;
  stat(label: string, value: string | number, opts?: NodeOptions): UiNode;
  radio(value: string, options: string[], opts?: NodeOptions): UiNode;
  slider(value: string | number | null | undefined, opts?: NodeOptions): UiNode;
  kbd(keys: string | string[], opts?: NodeOptions): UiNode;
  skeleton(opts?: NodeOptions): UiNode;
  spacer(opts?: NodeOptions): UiNode;
  text(text: string, opts?: NodeOptions): UiNode;
  icon(name: string, opts?: NodeOptions): UiNode;
  pill(text: string, opts?: NodeOptions): UiNode;
  chip(text: string, opts?: NodeOptions): UiNode;
  button(text: string, opts?: NodeOptions): UiNode;
  list<T>(items: readonly T[], row: (item: T, index: number) => UiNode, opts?: NodeOptions): UiNode;
  input(value: string, opts?: NodeOptions): UiNode;
  textarea(value: string, opts?: NodeOptions): UiNode;
  toggle(checked: boolean, label: string, opts?: NodeOptions): UiNode;
  select(value: string, options: string[], opts?: NodeOptions): UiNode;
  tabs(value: string, options: string[], opts?: NodeOptions): UiNode;
  table(headers: string[], rows: UiNode[], opts?: NodeOptions): UiNode;
  markdown(text: string, opts?: NodeOptions): UiNode;
  code(text: string, language?: string, opts?: NodeOptions): UiNode;
  progress(value: number, opts?: NodeOptions): UiNode;
  progress(opts?: NodeOptions): UiNode;
  divider(opts?: NodeOptions): UiNode;
  /** A line, bar, sparkline, donut or pie chart; up to 4 series (600 points), or 1 series of 1..16 non-negative slices with matching labels for donut/pie. */
  chart(type: "line" | "bar" | "sparkline" | "donut" | "pie" | "area" | "stacked-bar" | "heatmap", series: ChartSeries[], opts?: NodeOptions): UiNode;
  canvas(commands: readonly Record<string, any>[], opts?: NodeOptions): UiNode;
  timeline(items: readonly Record<string, any>[], opts?: NodeOptions): UiNode;
  /** A declarative interactive node-edge graph canvas (up to 120 nodes, 400 edges); onChange fires clicked node ID. */
  graph(nodes: GraphNode[], edges: GraphEdge[], opts?: NodeOptions): UiNode;
}
`

const v2Declarations = `
export type HostErrorCode = ErrorCode;
export class MakoError extends Error {
  constructor(error: HostError);
  readonly code: HostErrorCode;
  readonly reason: string;
  readonly retryAfterMs?: number;
}
export function hostApi(call: (method: string, request: unknown, token: string) => Promise<
  {ok: true; value: unknown} | {ok: false; error: unknown}
>, token: string): HostApi;
export function decodePluginEvent(wire: unknown): PluginEvent;
`

func writeCodec(b *strings.Builder, a *api) {
	b.WriteString("const enums = {\n")
	for _, e := range a.enums {
		fmt.Fprintf(b, "  %s: {", e.name)
		for _, v := range e.values {
			fmt.Fprintf(b, "%q: %q, ", EnumCase(e.name, v), v)
		}
		b.WriteString("},\n")
	}
	b.WriteString("};\nconst records = {\n")
	for _, m := range a.messages {
		fmt.Fprintf(b, "  %s: {", m.name)
		for _, f := range m.fields {
			t := f
			modifier := ""
			switch {
			case f.mapVal != nil:
				t = f.mapVal
				modifier = "map"
			case f.repeated:
				modifier = "list"
			}
			name := ""
			if t.enum != nil {
				name = t.enum.name
			}
			if t.msg != nil {
				name = t.msg.name
			}
			if name == "" && f.group == nil {
				continue
			}
			fmt.Fprintf(b, "%s: [%q, %q", f.json, name, modifier)
			if g := f.group; g != nil {
				tag := snakeToKebab(f.name)
				if f.topic != nil {
					tag = f.topic.name
				}
				fmt.Fprintf(b, ", %q, %q, %t, %t, %q", lowerCamel(snakeToCamel(g.name)), tag, f.topic != nil, g.optional, f.name)
			}
			b.WriteString("], ")
		}
		b.WriteString("},\n")
	}
	b.WriteString("};\n")
	b.WriteString(v2Codec)
}

const v2Codec = `
export class MakoError extends Error {
  constructor(error) {
    super(error.message ?? "");
    this.name = "MakoError";
    this.code = error.code;
    this.reason = error.reason ?? "";
    this.retryAfterMs = error.retryAfterMs;
  }
}

function convert(type, input, encode) {
  if (type === "" || input == null) return input;
  if (Object.hasOwn(enums, type)) {
    const cases = enums[type];
    if (encode && Object.hasOwn(cases, input)) return cases[input];
    if (!encode) {
      for (const [tag, wire] of Object.entries(cases)) if (wire === input) return tag;
    }
    throw new TypeError("Invalid " + type + ": " + input);
  }

  const out = {...input};
  const required = new Set();
  const selected = new Set();
  for (const [field, [child, shape, group, tag, event, optional, protoName]] of Object.entries(records[type])) {
    let value = input[field];
    if (group) {
      if (!optional || (encode && input[group] != null)) required.add(group);
      delete out[field];
      if (encode) {
        delete out[protoName];
        delete out[group];
        if (event) delete out.topic;
        if ((event ? input.topic : input[group]?.kind) !== tag) continue;
        value = event ? input.payload : input[group].value;
      } else if (value == null) continue;
      if (selected.has(group) || value == null) throw new TypeError("Invalid " + group);
      selected.add(group);
      const payload = convert(child, value, encode);
      if (encode) out[field] = payload;
      else if (event) { out.topic = tag; out.payload = payload; }
      else out[group] = {kind: tag, value: payload};
    } else if (value != null) {
      if (shape === "list") out[field] = value.map(v => convert(child, v, encode));
      else if (shape === "map") out[field] = Object.fromEntries(
        Object.entries(value).map(([k,v]) => [k, convert(child, v, encode)]));
      else out[field] = convert(child, value, encode);
    }
  }
  for (const group of required) {
    if (!selected.has(group)) throw new TypeError("Missing or unknown " + type + "." + group);
  }
  return out;
}

export function decodePluginEvent(wire) { return convert("PluginEvent", wire, false); }

async function invoke(call, token, method, request, response, req) {
  const result = await call(method, convert(request, req ?? {}, true), token);
  if (!result.ok) throw new MakoError(convert("HostError", result.error, false));
  return convert(response, result.value, false);
}

`
