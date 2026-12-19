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
	b.WriteString("// " + generatedHeader + "\n\n")
	writeCodec(&b, a)
	b.WriteString("// Bind once per invocation. Detached promises keep this invocation's token.\n")
	b.WriteString("export function hostApi(call, token) {\n  return Object.freeze({\n    Error: MakoError,\n")
	for _, s := range a.services {
		fmt.Fprintf(&b, "    %s: Object.freeze({\n", s.js)
		for _, m := range s.methods {
			fmt.Fprintf(&b, "      %s: (req) => invoke(call, token, %q, %q, %q, req),\n", m.js, m.key(), m.in.name, m.out.name)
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
	b.WriteString("// " + generatedHeader + "\n")
	b.WriteString(dtsPreamble)
	b.WriteString(v2Declarations)
	b.WriteString("\n// The Host API, from proto/mako/plugin/v2. A method that needs a permission\n")
	b.WriteString("// fails unless the plugin's manifest asks for it and the user allowed it.\n\n")
	b.WriteString("export interface HostApi {\n")
	b.WriteString("  readonly Error: typeof MakoError;\n")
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
			if doc != "" {
				doc += "\n\n"
			}
			jsdoc(&b, "  ", doc+need)
			optional := "?"
			if m.in.requiresInput() {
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
			v = EnumCase(e.name, v)
			quoted[i] = fmt.Sprintf("%q", v)
		}
		fmt.Fprintf(&b, "export type %s = %s;\n", e.name, strings.Join(quoted, " | "))
	}
	for _, m := range a.messages {
		if m.name == "BlockSubscription" || m.name == "ScopeContext" {
			continue
		}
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
			if f.requiredEnum() {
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
}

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
  schedule(spec: { interval: number; scopes: readonly string[] }): void;
  onTick(handler: (event: TickEvent) => void | Promise<void>): void;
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
}

/** Scoped one-shot agent ask helper bound to a ScopeContext's projectId and first root. */
export interface ScopedAgentsApi {
  list(): Promise<AgentProfile[]>;
  ask(req: Omit<AskAgentRequest, "jsonSchema"> & { jsonSchema?: string | Record<string, any> }): Promise<AskAgentResponse>;
}

/** What activate is given: the Host API, and the plugin's blocks, commands, tools, and i18n. */
export interface Mako extends Omit<HostApi, "decision" | "agents" | "events" | "jobs"> {
  readonly blocks: Blocks;
  readonly commands: Commands;
  readonly tools: Tools;
  readonly i18n: I18nApi;
  readonly decision: DecisionHelpers;
  readonly agents: AgentsApi & AgentsHelpers;
  readonly events: {
    on(topic: string, handler: (ev: PluginEvent, ctx: ScopeContext) => void | Promise<void>): () => void;
    enable(id: string, opts?: {filter?: EventFilter}): Promise<EnableSubscriptionResponse>;
    disable(id: string): Promise<DisableSubscriptionResponse>;
    list(): Promise<ListSubscriptionsResponse>;
  };
  readonly jobs: {
    list(req?: ListJobsRequest): Promise<ListJobsResponse>;
    get(idOrReq: string | GetJobRequest): Promise<GetJobResponse>;
    cancel(idOrReq: string | CancelJobRequest): Promise<CancelJobResponse>;
  };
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
  snapshot(req?: GitServiceSnapshotRequest): Promise<GitServiceSnapshotResponse>;
  scopedChanges(req?: GitServiceScopedChangesRequest): Promise<GitServiceScopedChangesResponse>;
  history(req?: GitServiceHistoryRequest): Promise<GitServiceHistoryResponse>;
  showCommit(req?: string | GitServiceShowCommitRequest): Promise<GitServiceShowCommitResponse>;
  authenticate(req?: AuthenticateRequest): Promise<AuthenticateResponse>;
  run(req?: GitServiceRunRequest): Promise<GitServiceRunResponse>;
  draftText(req?: GitServiceDraftTextRequest): Promise<GitServiceDraftTextResponse>;
}

/** Scoped Forge helper bound to a ScopeContext's target folder/scope. */
export interface ScopedForgeApi {
  branchStatus(req?: string | ForgeServiceBranchStatusRequest): Promise<ForgeServiceBranchStatusResponse>;
  pullRequestDetail(req?: number | ForgeServicePullRequestDetailRequest): Promise<ForgeServicePullRequestDetailResponse>;
  failedLogs(req?: string | ForgeServiceFailedLogsRequest): Promise<ForgeServiceFailedLogsResponse>;
  list(req?: string | ForgeServiceListRequest): Promise<ForgeServiceListResponse>;
  view(req?: ForgeServiceViewRequest): Promise<ForgeServiceViewResponse>;
  run(req?: ForgeServiceRunRequest): Promise<ForgeServiceRunResponse>;
  diff(req?: number | ForgeServiceDiffRequest): Promise<ForgeServiceDiffResponse>;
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
}

export interface Blocks {
  /** Registers a block the manifest declares under contributes.block. */
  register<S extends object>(id: string, block: Block<S>): void;
  /** Has a block's load run again once the current call ends, optionally for a specific scopeKey. */
  reload(id: string, scopeKey?: string): void;
}

export interface Commands {
  /** Registers what a command the manifest declares does. */
  register(id: string, run: (ctx: GestureContext, arg: string) => void | Promise<void>): void;
}

export interface Tools {
  /** Registers an MCP tool declared under contributes.tool for running agents to call. */
  register(id: string, run: (args: Record<string, any>, ctx: ScopeContext) => any | Promise<any>): void;
}

/** A block: state, loaded and drawn as render says, changed by on's messages. */
export interface Block<S extends object> {
  state: S;
  subscribes?: readonly BlockSubscription[] | ((state: S, ctx: BlockContext) => readonly BlockSubscription[]);
  refresh?: number | ((state: S, ctx: BlockContext) => number);
  load?(state: S, ctx: BlockContext): void | Promise<void>;
  render(state: S, ui: Ui, ctx: BlockContext): UiNode;
  onEvent?(state: S, ctx: BlockContext, ev: PluginEvent): void | Promise<void>;
  on?: Record<string, (state: S, ctx: GestureContext, ...args: any[]) => void | Promise<void>>;
}

export interface BlockSubscription {
  readonly topic: string;
  readonly target?: string;
  readonly filter?: EventFilter;
  readonly reload?: boolean;
}

export interface BlockContext extends ScopeContext {
  readonly values: Readonly<Record<string, string>>;
  reload(): void;
  toast(message: string): void;
}

export interface GestureContext extends BlockContext {
  readonly window: WindowApi;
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
  op?: "@" | " " | "+" | "-";
  kind?: string;
  text: string;
  oldLine?: number;
  newLine?: number;
}

/** Line descriptor for a virtualized log node (up to 4,000 lines). */
export type LogLine = string | {
  id?: string;
  text: string;
  tone?: Tone;
  prefix?: string;
  ts?: string;
};

/** Key-value metadata row descriptor for a kv node (up to 64 items). */
export interface KVItem {
  key: string;
  value: string;
  tone?: Tone;
  icon?: string;
  mono?: boolean;
  copyable?: boolean;
}

/** Virtualized data-driven row descriptor for a table node (up to 2,000 rows). */
export interface TableDataRow {
  id: string;
  cells: readonly string[];
  tone?: Tone;
  badges?: readonly UiBadge[];
}

/** Theme colour token accepted by 2D canvas drawing commands (never raw hex). */
export type CanvasTone =
  | ""
  | "muted"
  | "faint"
  | "accent"
  | "success"
  | "warning"
  | "danger"
  | "surface"
  | "surfaceAlt"
  | "border"
  | "text"
  | "ink";

export interface CanvasCommandBase {
  alpha?: number;
  hitId?: string;
}

export interface CanvasRoundRectCommand extends CanvasCommandBase {
  op: "roundRect";
  x: number;
  y: number;
  w: number;
  h: number;
  r?: number;
  fillTone?: CanvasTone;
  strokeTone?: CanvasTone;
  strokeWidth?: number;
}

export interface CanvasCircleCommand extends CanvasCommandBase {
  op: "circle";
  x: number;
  y: number;
  r: number;
  fillTone?: CanvasTone;
  strokeTone?: CanvasTone;
  strokeWidth?: number;
}

export interface CanvasLineCommand extends CanvasCommandBase {
  op: "line";
  x1: number;
  y1: number;
  x2: number;
  y2: number;
  strokeTone?: CanvasTone;
  strokeWidth?: number;
}

export interface CanvasBezierCommand extends CanvasCommandBase {
  op: "bezier";
  x1: number;
  y1: number;
  cx1: number;
  cy1: number;
  cx2: number;
  cy2: number;
  x2: number;
  y2: number;
  strokeTone?: CanvasTone;
  strokeWidth?: number;
}

export interface CanvasTextCommand extends CanvasCommandBase {
  op: "text";
  x: number;
  y: number;
  text: string;
  size?: "small" | "medium" | "large" | number;
  tone?: CanvasTone;
}

export interface CanvasIconCommand extends CanvasCommandBase {
  op: "icon";
  x: number;
  y: number;
  icon: string;
  size?: "small" | "medium" | "large" | number;
  tone?: CanvasTone;
}

/** Sandboxed 2D vector drawing primitive inside a ui.canvas node. */
export type CanvasCommand =
  | CanvasRoundRectCommand
  | CanvasCircleCommand
  | CanvasLineCommand
  | CanvasBezierCommand
  | CanvasTextCommand
  | CanvasIconCommand;

/** Timed interval bar inside a ui.timeline lane. */
export interface TimelineSpan {
  id: string;
  startMs: number;
  endMs: number;
  label: string;
  subtitle?: string;
  tone?: Tone;
  kind?: string;
}

/** Grouped track lane inside a ui.timeline node. */
export interface TimelineLane {
  id: string;
  label: string;
  spans: readonly TimelineSpan[];
}

/** Flat timed span with an inline lane name, grouped automatically by ui.timeline. */
export interface FlatTimelineSpan extends TimelineSpan {
  lane?: string;
}

/** A message a node sends: its name in on, then arguments, JSON. */
export type Message = [string, ...any[]];

/** Shared base options accepted by every UI node. */
export interface BaseNodeOptions {
  /** Tells siblings apart across renders; a node's id is its keys' path. */
  key?: string | number;
  tone?: Tone;
  /** Shares out a row's or column's room left. */
  grow?: number;
  disabled?: boolean;
  /** Explicit tooltip text shown on hover. */
  tooltip?: string;
  contextMenu?: string;
  contextArg?: string;
}

/** Drag-and-drop options for in-block reordering and outbound OS file drags. */
export interface DragDropOptions {
  /** Payload carried when this node is dragged onto a drop target. */
  drag?: string;
  /** Optional drag group tag matched against a target's dropAccept. */
  dragGroup?: string;
  /** Absolute local file or folder path for outbound OS file dragging (mutually exclusive with drag). */
  dragFile?: string;
  /** Sent with the dragged node's drag payload last when dropped on this node. */
  onDrop?: Message;
  /** Restricts this drop target to drags whose dragGroup is in the list. */
  dropAccept?: string[];
}

export interface ColumnOptions extends BaseNodeOptions, DragDropOptions {
  gap?: number;
  fill?: boolean;
  onTap?: Message;
}

export interface RowOptions extends BaseNodeOptions, DragDropOptions {
  variant?: "" | "toolbar" | "segmented";
  size?: "small" | "large";
  gap?: number;
  fill?: boolean;
  onTap?: Message;
}

export interface StackOptions extends BaseNodeOptions, DragDropOptions {
  gap?: number;
  onTap?: Message;
}

export interface CardOptions extends BaseNodeOptions, DragDropOptions {
  text?: string;
  description?: string;
  icon?: string;
  variant?: "" | "primary" | "secondary" | "outline" | "ghost" | "danger" | "soft" | "section" | "dashed";
  size?: "small" | "large";
  gap?: number;
  badges?: readonly UiBadge[];
  onTap?: Message;
}

export interface ScrollOptions extends BaseNodeOptions {
  variant?: "" | "follow";
  direction?: "vertical" | "horizontal";
  maxHeight?: number;
  gap?: number;
}

export interface WrapOptions extends BaseNodeOptions {
  gap?: number;
}

export interface GridOptions extends BaseNodeOptions {
  columns?: number;
  gap?: number;
}

export interface SplitOptions extends BaseNodeOptions {
  direction?: "vertical" | "horizontal" | "auto";
  ratio?: number;
  fill?: boolean;
}

export interface CollapsibleOptions extends BaseNodeOptions {
  icon?: string;
  description?: string;
  checked?: boolean;
  gap?: number;
  badges?: readonly UiBadge[];
  onChange?: Message;
}

export interface BreadcrumbOptions extends BaseNodeOptions {
  onChange?: Message;
}

export interface TreeOptions extends BaseNodeOptions {
  gap?: number;
}

export interface TreeItemOptions extends BaseNodeOptions, DragDropOptions {
  icon?: string;
  variant?: "" | "badge";
  value?: string;
  checked?: boolean;
  check?: CheckState;
  placeholder?: string;
  badges?: readonly UiBadge[];
  onTap?: Message;
  onChange?: Message;
  onCheck?: Message;
}

export interface MenuOptions extends BaseNodeOptions {
  variant?: "" | "ghost" | "outline" | "context";
  icon?: string;
  weight?: "medium" | "semibold";
  size?: "small" | "large";
  placeholder?: string;
}

export interface ContextMenuOptions {
  key?: string | number;
}

export interface MenuItemOptions extends BaseNodeOptions {
  icon?: string;
  checked?: boolean;
  shortcut?: string;
  badges?: readonly UiBadge[];
  onTap?: Message;
}

export interface CheckboxOptions extends BaseNodeOptions {
  size?: "small" | "large";
  placeholder?: string;
  onChange?: Message;
}

export interface DialogOptions extends BaseNodeOptions {
  variant?: "" | "danger";
  description?: string;
  onChange?: Message;
}

export interface DagOptions extends BaseNodeOptions {
  value?: string;
  maxHeight?: number;
  description?: string;
  onChange?: Message;
}

export interface DiffOptions extends BaseNodeOptions {
  text?: string;
  description?: string;
  variant?: "" | "unified" | "split";
  diffFrom?: string;
  diffTo?: string;
  language?: string;
  placeholder?: string;
  maxHeight?: number;
  onChange?: Message;
}

export interface AlertOptions extends BaseNodeOptions {
  variant?: "" | "soft" | "outline" | "solid";
  icon?: string;
  value?: string;
  description?: string;
  placeholder?: string;
  onChange?: Message;
}

export interface EmptyOptions extends BaseNodeOptions {
  icon?: string;
  value?: string;
  description?: string;
  placeholder?: string;
}

export interface StatOptions extends BaseNodeOptions {
  icon?: string;
  size?: "small" | "large";
  description?: string;
  placeholder?: string;
  badges?: readonly UiBadge[];
  onTap?: Message;
}

export interface RadioOptions extends BaseNodeOptions {
  direction?: "vertical" | "horizontal";
  placeholder?: string;
  onChange?: Message;
}

export interface SliderOptions extends BaseNodeOptions {
  text?: string;
  min?: number;
  max?: number;
  step?: number;
  placeholder?: string;
  onChange?: Message;
}

export interface KbdOptions extends BaseNodeOptions {
  size?: "small" | "large";
}

export interface SkeletonOptions extends BaseNodeOptions {
  variant?: "" | "text" | "rect" | "circle";
  size?: "small" | "large";
  maxHeight?: number;
}

export interface SpacerOptions extends BaseNodeOptions {}

export interface TextOptions extends BaseNodeOptions, DragDropOptions {
  variant?: "" | "mono" | "caption" | "heading";
  weight?: "medium" | "semibold";
  size?: "small" | "large";
  badges?: readonly UiBadge[];
  onTap?: Message;
}

export interface IconOptions extends BaseNodeOptions {
  size?: "small" | "large";
  placeholder?: string;
  onTap?: Message;
}

export interface PillChipOptions extends BaseNodeOptions, DragDropOptions {
  variant?: "" | "soft" | "solid" | "outline";
  icon?: string;
  size?: "small" | "large";
  placeholder?: string;
  badges?: readonly UiBadge[];
  onTap?: Message;
}

export interface ButtonOptions extends BaseNodeOptions, DragDropOptions {
  variant?: "" | "primary" | "secondary" | "outline" | "ghost" | "danger";
  icon?: string;
  weight?: "medium" | "semibold";
  size?: "small" | "large";
  placeholder?: string;
  shortcut?: string;
  badges?: readonly UiBadge[];
  onTap?: Message;
}

export interface ListOptions extends BaseNodeOptions {
  gap?: number;
}

export interface InputOptions extends BaseNodeOptions {
  variant?: "" | "search" | "password";
  icon?: string;
  text?: string;
  placeholder?: string;
  autoFocus?: boolean;
  debounceMs?: number;
  onChange?: Message;
  onSubmit?: Message;
}

export interface TextareaOptions extends BaseNodeOptions {
  variant?: "" | "mono";
  size?: "small" | "large";
  text?: string;
  placeholder?: string;
  autoFocus?: boolean;
  debounceMs?: number;
  onChange?: Message;
  onSubmit?: Message;
}

export interface ToggleOptions extends BaseNodeOptions {
  onChange?: Message;
}

export interface SelectOptions extends BaseNodeOptions {
  placeholder?: string;
  onChange?: Message;
}

export interface ComboboxOptions extends BaseNodeOptions {
  placeholder?: string;
  autoFocus?: boolean;
  debounceMs?: number;
  onChange?: Message;
  onSubmit?: Message;
}

export interface TabsOptions extends BaseNodeOptions {
  variant?: "" | "pills" | "underline";
  labels?: (string | number)[];
  onChange?: Message;
}

export interface TableOptions extends BaseNodeOptions {
  variant?: "" | "compact" | "striped";
  value?: string;
  description?: string;
  maxHeight?: number;
  onChange?: Message;
  onTap?: Message;
}

export interface LogOptions extends BaseNodeOptions {
  caption?: string;
  text?: string;
  description?: string;
  variant?: "" | "follow";
  maxHeight?: number;
  fill?: boolean;
}

export interface KVOptions extends BaseNodeOptions {
  text?: string;
  description?: string;
  variant?: "" | "compact" | "striped";
}

export interface MarkdownOptions extends BaseNodeOptions {
  onLink?: Message;
}

export interface CodeOptions extends BaseNodeOptions {
  maxHeight?: number;
}

export interface ProgressOptions extends BaseNodeOptions {
  text?: string;
  variant?: "" | "spinner" | "ring";
  size?: "small" | "large";
}

export interface DividerOptions extends BaseNodeOptions {}

export interface ChartOptions extends BaseNodeOptions {
  caption?: string;
  description?: string;
  labels?: (string | number)[];
  maxHeight?: number;
  fill?: boolean;
  onChange?: Message;
}

export interface CanvasOptions extends BaseNodeOptions {
  caption?: string;
  description?: string;
  width?: number;
  height?: number;
  maxHeight?: number;
  pan?: boolean;
  zoom?: boolean;
  fill?: boolean;
  onChange?: Message;
}

export interface TimelineOptions extends BaseNodeOptions {
  caption?: string;
  description?: string;
  maxHeight?: number;
  fill?: boolean;
  onChange?: Message;
}

export interface GraphOptions extends BaseNodeOptions {
  caption?: string;
  description?: string;
  variant?: "" | "cards";
  layout?: "" | "force" | "hierarchy" | "radial";
  minimap?: boolean;
  value?: string;
  maxHeight?: number;
  fill?: boolean;
  onChange?: Message;
  onDoubleTap?: Message;
  onDrop?: Message;
}

/** Broad union-compatible options object accepted by generic UI helper wrappers. */
export interface NodeOptions extends BaseNodeOptions, DragDropOptions {
  /** Optional label text (e.g. beside a progress spinner). */
  text?: string;
  description?: string;
  /** Style variant for button or card nodes. */
  variant?: Variant;
  weight?: "medium" | "semibold";
  size?: "small" | "large";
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
  autoFocus?: boolean;
  shortcut?: string;
  debounceMs?: number;
  onTap?: Message;
  onDoubleTap?: Message;
  /** Sent with the new value last: toggle/collapsible/tree_item (bool), select/tabs/input/textarea/combobox/breadcrumb index/graph node ID (string). */
  onChange?: Message;
  /** Sent with an input's, textarea's, or combobox's text last when Return is pressed. */
  onSubmit?: Message;
  /** On markdown, sent with the clicked link target last. */
  onLink?: Message;
  /** Scroll or split container direction: "vertical", "horizontal", or "auto" (split). */
  direction?: "vertical" | "horizontal" | "auto";
  /** Maximum height in px for scroll/log/table (0..4000) or graph canvas (120..1200). */
  maxHeight?: number;
  layout?: "" | "force" | "hierarchy" | "radial";
  minimap?: boolean;
  placeholder?: string;
  /** A chart's, graph's, canvas's, timeline's, or log's caption. */
  caption?: string;
  /** A chart's names of its points/slices, a table's column headers, or tab counts. */
  labels?: (string | number)[];
  badges?: readonly UiBadge[];
  check?: CheckState;
  onCheck?: Message;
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
  logLines?: readonly LogLine[];
  kvItems?: readonly KVItem[];
  tableRows?: readonly TableDataRow[];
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
  dragFile(path: string): this;
  onDrop(name: string, ...args: any[]): this;
  dropAccept(...groups: string[]): this;
  placeholder(p: string): this;
  tooltip(t: string): this;
  description(d: string): this;
  autoFocus(on?: boolean): this;
  shortcut(keys: string): this;
  debounceMs(ms: number): this;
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
  column(children: UiNode[], opts?: ColumnOptions): UiNode;
  row(children: UiNode[], opts?: RowOptions): UiNode;
  toolbar(children: UiNode[], opts?: RowOptions): UiNode;
  stack(children: UiNode[], opts?: StackOptions): UiNode;
  card(children: UiNode[], opts?: CardOptions): UiNode;
  scroll(children: UiNode[], opts?: ScrollOptions): UiNode;
  wrap(children: UiNode[], opts?: WrapOptions): UiNode;
  grid(columns: number, children: UiNode[], opts?: GridOptions): UiNode;
  grid(children: UiNode[], opts?: GridOptions): UiNode;
  split(first: UiNode, second: UiNode, opts?: SplitOptions): UiNode;
  split(children: [UiNode, UiNode], opts?: SplitOptions): UiNode;
  collapsible(title: string, children: UiNode[], opts?: CollapsibleOptions): UiNode;
  breadcrumb(segments: string[], opts?: BreadcrumbOptions): UiNode;
  tree(items: UiNode[], opts?: TreeOptions): UiNode;
  treeItem(label: string, opts?: TreeItemOptions): UiNode;
  treeItem(label: string, children: UiNode[], opts?: TreeItemOptions): UiNode;
  menu(face: string | { text?: string; icon?: string }, items: UiNode[], opts?: MenuOptions): UiNode;
  contextMenu(key: string, items: UiNode[], opts?: ContextMenuOptions): UiNode;
  menuItem(text: string, opts?: MenuItemOptions): UiNode;
  checkbox(state: CheckState | null | undefined, label: string, opts?: CheckboxOptions): UiNode;
  dialog(title: string, items: UiNode[], opts?: DialogOptions): UiNode;
  dag(rows: readonly DagRow[], opts?: DagOptions): UiNode;
  dag(rows: readonly DagRow[], detail: UiNode[], opts?: DagOptions): UiNode;
  diff(lines: readonly DiffLine[], opts?: DiffOptions): UiNode;
  alert(title: string, opts?: AlertOptions): UiNode;
  alert(title: string, children: UiNode[], opts?: AlertOptions): UiNode;
  empty(title: string, opts?: EmptyOptions): UiNode;
  empty(title: string, children: UiNode[], opts?: EmptyOptions): UiNode;
  stat(label: string, value: string | number, opts?: StatOptions): UiNode;
  radio(value: string, options: string[], opts?: RadioOptions): UiNode;
  slider(value: string | number | null | undefined, opts?: SliderOptions): UiNode;
  kbd(keys: string | string[], opts?: KbdOptions): UiNode;
  skeleton(opts?: SkeletonOptions): UiNode;
  spacer(opts?: SpacerOptions): UiNode;
  text(text: string, opts?: TextOptions): UiNode;
  icon(name: string, opts?: IconOptions): UiNode;
  pill(text: string, opts?: PillChipOptions): UiNode;
  chip(text: string, opts?: PillChipOptions): UiNode;
  button(text: string, opts?: ButtonOptions): UiNode;
  list<T>(items: readonly T[], row: (item: T, index: number) => UiNode, opts?: ListOptions): UiNode;
  input(value: string, opts?: InputOptions): UiNode;
  textarea(value: string, opts?: TextareaOptions): UiNode;
  toggle(checked: boolean, label: string, opts?: ToggleOptions): UiNode;
  select(value: string, options: string[], opts?: SelectOptions): UiNode;
  combobox(value: string, options: readonly string[], opts?: ComboboxOptions): UiNode;
  tabs(value: string, options: string[], opts?: TabsOptions): UiNode;
  table(headers: string[], rows: readonly UiNode[] | readonly TableDataRow[], opts?: TableOptions): UiNode;
  /** A virtualized rich-text log/output viewer (up to 4,000 lines) with multi-line selection and optional tail-follow. */
  log(lines: readonly LogLine[], opts?: LogOptions): UiNode;
  /** A structured key-value metadata table (up to 64 rows) with aligned values and optional 1-click copy. */
  kv(items: readonly KVItem[], opts?: KVOptions): UiNode;
  markdown(text: string, opts?: MarkdownOptions): UiNode;
  code(text: string, language?: string, opts?: CodeOptions): UiNode;
  progress(value: number, opts?: ProgressOptions): UiNode;
  progress(opts?: ProgressOptions): UiNode;
  divider(opts?: DividerOptions): UiNode;
  /** A line, bar, sparkline, donut, pie, area, stacked-bar, or heatmap chart. */
  chart(type: "line" | "bar" | "sparkline" | "donut" | "pie" | "area" | "stacked-bar" | "heatmap", series: ChartSeries[], opts?: ChartOptions): UiNode;
  canvas(commands: readonly CanvasCommand[], opts?: CanvasOptions): UiNode;
  timeline(items: readonly TimelineLane[] | readonly FlatTimelineSpan[], opts?: TimelineOptions): UiNode;
  /** A declarative interactive node-edge graph canvas (up to 120 nodes, 400 edges); onChange fires clicked node ID. */
  graph(nodes: GraphNode[], edges: GraphEdge[], opts?: GraphOptions): UiNode;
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
