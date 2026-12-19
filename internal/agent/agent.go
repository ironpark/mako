// Package agent is what mako asks of an agent it works with: what it is,
// how its command line picks a conversation, how it takes MCP servers and
// hooks, what its hooks report, and how its logs read. Each agent answers
// in a driver of its own, in a package under this one, and the agents
// package lists them. Only Info is asked of every driver; the rest are
// capabilities a driver has or lacks, and mako follows of an agent what
// its driver has.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"image/color"
	"time"

	"github.com/ironpark/gostty/input"

	"github.com/ironpark/mako/internal/agent/detect"
	"github.com/ironpark/mako/internal/dev/mcp"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// Driver is one agent mako knows.
type Driver interface {
	Info() Info
}

// Info is what an agent is.
type Info struct {
	Name string // as a launch target names it: claude
	// Programs are the executables that are the agent, without a
	// Windows .exe: a launch runs the agent when it runs one of them.
	Programs []string
	Command  []string // the command line a fresh configuration launches it with
	// Dirs are the folders, under the home folder, its own installer puts
	// it in, as well as the ones installers share (Find).
	Dirs  []string
	Icon  string // the GUI's glyph for it
	Color color.NRGBA
}

// Launcher reads and writes the command-line options that pick the
// conversation a launch starts or continues.
type Launcher interface {
	// ArgumentID is the conversation command explicitly picks, "" for none
	// or for a fork's source, which is not the new process's.
	ArgumentID(command []string) string
	// Picks reports whether command already picks its conversation.
	Picks(command []string) bool
	// Pin starts command as conversation id, chosen before the agent writes
	// anything; false for an agent that always picks its own.
	Pin(command []string, id string) ([]string, bool)
	// Resume is command continuing conversation id: its settings kept, its
	// prompt and the options that picked another conversation dropped.
	Resume(command []string, id string) []string
	// Isolate is a flag that keeps the log's writer in the session's process
	// tree, so a session binds without guessing; "" for none. Not every
	// version of an agent need have it.
	Isolate() string
}

// FreshLauncher is implemented by launchers that can strip old conversation
// pickers and initial prompts while keeping runtime settings for a fresh
// handoff launch.
type FreshLauncher interface {
	Fresh(command []string) []string
}

// Prompter gives a newly launched interactive agent its initial task.
type Prompter interface{ PromptArgs(text string) []string }

// DirTaker is an agent that works in folders besides its own: DirArgs are
// the arguments that give it dirs, none when this one takes none.
type DirTaker interface{ DirArgs(dirs []string) []string }

// DirTruster is an agent that prompts the user to trust directories before
// working in them: TrustDirs marks dirs (the session's working directory and
// any extra --add-dir directories) as trusted for launch l so the agent starts
// without blocking on interactive folder-trust dialogs.
type DirTruster interface {
	TrustDirs(l *Launch, dirs []string) error
}

// Launch is how mako starts an agent: its command line, the variables
// it adds to the agent's environment, and optionally the working directory it
// will run in. Readying a launch changes Command and Env.
type Launch struct {
	Command []string
	Env     map[string]string
	Dir     string
}

// SetEnv sets an environment variable of the launch.
func (l *Launch) SetEnv(key, value string) {
	if l.Env == nil {
		l.Env = map[string]string{}
	}
	l.Env[key] = value
}

// Server is an MCP server, as a launch gives it to an agent: one it runs
// with Command, or one it reaches at URL over streamable HTTP, sending
// BearerToken. A server may give both, and an agent that speaks HTTP takes
// the URL, which spares a process for each session.
type Server = mcp.Launch

// Servers gives an agent MCP servers as it starts.
type Servers interface {
	// WithServers gives l servers, and returns what to clean up after the
	// session. Any file it writes goes in dir, named for session.
	WithServers(l *Launch, servers []Server, dir, session string) (func(), error)
}

// SharedMCPConfig is an optional capability for Servers drivers that store
// MCP server definitions in a single configuration shared across all sessions
// rather than per-session files or flags, so secret shims must read the
// session ID from the agent's process environment.
type SharedMCPConfig interface {
	SharesMCPConfig() bool
}

// LeasedMCPConfig is implemented by SharedMCPConfig drivers whose shared MCP
// config file is managed via per-session daemon leases so entries are written
// on launch/refresh, checked for cross-session conflicts before spawning,
// restored across daemon reattach, and removed on session exit only when
// untouched by the user.
type LeasedMCPConfig interface {
	SharedMCPConfig
	MCPConfigPath(env map[string]string) (string, error)
	FormatMCPServers(l *Launch, servers []Server) (entries map[string]json.RawMessage, hasLoopbackHTTP bool, err error)
	ApplyMCPConfigDiff(path string, upsert map[string]json.RawMessage, ownedHashes map[string]string, removeIfHashMatches map[string]string) (owned map[string]string, err error)
}

// SidecarInstaller is an optional capability for drivers whose runtime
// supervises a managed sidecar process alongside unsandboxed agent sessions.
type SidecarInstaller interface {
	EnsureSidecar(env map[string]string, binary string, args []string) error
	// RefreshSidecar points an installed sidecar at binary and args, and
	// installs none. The daemon calls it as it starts.
	RefreshSidecar(env map[string]string, binary string, args []string) error
}

// ErrDeliveryUncertain marks a native message delivery failure after request
// bytes or a delivery subprocess already started, where the backend may have
// accepted the message before the acknowledgment was lost or timed out.
var ErrDeliveryUncertain = errors.New("delivery uncertain: prompt was sent but acknowledgment was lost; check the conversation before resending")

// ErrDeliveryUnsupported marks a native message delivery attempt that cannot
// reach the target session's runtime (for example, missing language-server
// credentials, mismatched runtime/home, or a conversation not hosted by the
// target language server), so the daemon should keep messages pending or fall
// back to PTY delivery without treating the attempt as a transport error.
var ErrDeliveryUnsupported = errors.New("native message delivery unsupported for this session")

// MessageDeliverer is an agent that can receive incoming messages natively
// without typing into its PTY (for example, via agy's agentapi send-message).
type MessageDeliverer interface {
	DeliverMessage(ctx context.Context, conversationID, title, text string, env map[string]string) error
}

// Hooks has the agent run mako's hook on the events mako follows it by.
type Hooks interface {
	// WithHooks has l run the shell command hook on the agent's events,
	// alongside the user's own hooks, and status as its status line unless
	// status is "" or the agent has none. false when l brings settings of
	// its own that mako's would replace. Any file it writes goes in dir.
	WithHooks(l *Launch, hook, status, dir string) bool
	// Event reads what the agent hands the hook. false for input it cannot
	// read, an event mako does not follow, or a subagent's.
	Event(input []byte) (Event, bool)
	// Reply is what the hook answers an approval with: decision is
	// protocol's allow or deny, and message why it denies.
	Reply(decision, message string) []byte
}

// PreToolHooks is an optional capability for Hooks drivers that gate tool
// executions synchronously via a pre-tool hook (such as agy's PreToolUse).
type PreToolHooks interface {
	// PreToolReply formats a PreTool policy verdict as hook stdout bytes.
	PreToolReply(decision, reason string) []byte
	// PreToolPassReply returns the non-interfering pass-through stdout bytes
	// when no policy rule matched or the tool is interactive.
	PreToolPassReply() []byte
	// PreToolFallbackReply returns the fail-closed stdout bytes when policy
	// evaluation cannot safely complete (unreadable rules or malformed payload).
	PreToolFallbackReply(reason string) []byte
}

// PreToolValidator is an optional capability for PreToolHooks drivers to
// validate tool arguments before policy evaluation (e.g. rejecting malformed
// file:// URIs or missing required path/command subjects). Returning a
// non-empty reason causes servePreToolHook to fail closed with VerdictFallback.
type PreToolValidator interface {
	ValidatePreTool(name string, args json.RawMessage) string
}

// StatusLine is an agent that runs mako as its status line, which tells
// what its own logs do not.
type StatusLine interface {
	// Status is what the status line's input says of the session's tokens.
	Status(input []byte) *protocol.Usage
	// UserStatusLine is the status line command the user's own settings
	// name, given the status line's input; "" for none.
	UserStatusLine(input []byte) string
}

// StatusLineEvents is an optional interface for StatusLine drivers whose
// status line payload also reports live agent state (such as tool confirmation
// pending, working/idle state, or conversation/transcript IDs) that lifecycle
// hooks may not emit.
type StatusLineEvents interface {
	StatusHookEvent(input []byte) (Event, bool)
}

// StatusLineSubAgentFilter is an optional interface for StatusLine drivers
// whose statusLine payloads can explicitly identify subagent/worker sessions so
// the daemon discards the entire payload (including usage metrics) before
// applying it to the parent session.
type StatusLineSubAgentFilter interface {
	IsSubAgentStatus(input []byte) bool
}

// Logs is an agent that writes its conversations down, a JSON record a
// line, one conversation a file.
type Logs interface {
	Place() Place
	// LogName is the file name of conversation id's log, or a glob of the
	// names it may have, holding the ID; "" when no name says whose the log
	// is: then a log path a hook reports is not trusted.
	LogName(id string) string
	// Identity reads a log's line for whose it is: its conversation's ID,
	// working directory and creation time. done is false to read on, and
	// true at the line that says, or that says the log is not one mako
	// reads, with no ID.
	Identity(line []byte) (id, cwd string, created time.Time, done bool)
	// NewDecoder reads one pass over a log's lines.
	NewDecoder() Decoder
	// NewUsage counts one log's tokens, line by line.
	NewUsage() Usage
}

// LogStatus is a driver whose log records explicit turn boundaries,
// including cancellations which do not necessarily run a Stop hook.
type LogStatus interface {
	StatusEvent(line []byte) (protocol.AgentStatus, time.Time)
}

// LogAuthEvent describes a provider authentication failure or recovery
// observed on a single line of an agent's native conversation log.
type LogAuthEvent struct {
	// AuthError is non-nil when the line records an explicit top-level
	// provider authentication failure (never quoted conversation text or
	// subagent/sidechain noise).
	AuthError *protocol.AuthError
	// Cleared is true when the line records a subsequent successful top-level
	// assistant reply or turn that supersedes an earlier failure.
	Cleared bool
	// At is the record's timestamp; zero if the record carries none.
	At time.Time
}

// LogAuthErrors is an optional capability for Logs drivers whose native logs
// record structured provider authentication failures and subsequent recoveries.
type LogAuthErrors interface {
	AuthErrorEvent(line []byte) LogAuthEvent
}

// Screen is an agent whose state shows on its screen: its rules read the
// dialogs it asks in, which no hook may tell of, and the prompt it waits
// at once a turn ended unreported.
type Screen interface{ ScreenRules() *detect.Rules }

// ScreenLive is an agent whose in-flight assistant reply can be extracted
// from its terminal screen while it works, before its transcript log writes
// the completed step.
type ScreenLive interface {
	// ExtractLive returns the currently streaming assistant text from screen,
	// excluding chrome, tool boxes, and text already recorded as lastLogged.
	// It returns "" when no new assistant text is streaming.
	ExtractLive(screen, lastLogged string) string
}

// ScreenLiveBaseline is optionally implemented alongside ScreenLive to extract
// the last completed assistant text visible on an idle screen, so the poller
// can suppress stale pre-turn screen contents during the brief window after a
// new message is submitted before the TUI redraws the new turn.
type ScreenLiveBaseline interface {
	ExtractBaseline(screen string) string
}

// ScreenLivePrompt is optionally implemented alongside ScreenLive by an agent
// whose screen cannot always tell the echo of a user prompt from the reply
// below it by layout alone. ForPrompt returns the extractors (ScreenLive,
// and ScreenLiveBaseline and ScreenLiveTurn where the agent has them) to use
// while prompt, as the transcript logged it, is the user's latest: they take
// an echo of exactly that prompt as the user's, whatever it holds, and read
// nothing below an echo they cannot tell the end of. answered says the
// prompt was answered before the turn on screen began, so that turn's own
// prompt, if it has one, is not logged yet.
type ScreenLivePrompt interface {
	ForPrompt(prompt string, answered bool) ScreenLive
}

// ScreenLiveTurn is optionally implemented alongside ScreenLive to report the
// count of rendered user prompt turns and the latest prompt's text on screen,
// so the poller can reliably detect when a newly submitted user turn has not
// yet been painted into the conversation scrollback.
type ScreenLiveTurn interface {
	ExtractTurn(screen string) (turns int, prompt string)
}

// ScreenLiveStatus is optionally implemented alongside ScreenLive to extract
// the agent's current live activity label (e.g. "Reading file…",
// "Running command…", "Thinking…") shown next to its working spinner.
type ScreenLiveStatus interface {
	ExtractStatus(screen string) string
}

// ScreenLiveActivity is optionally implemented alongside ScreenLive to extract
// active background Swarm/Agent status rows shown in the agent's terminal
// chrome even while the main prompt is idle (excluding foreground spinners).
type ScreenLiveActivity interface {
	ExtractActivity(screen string) string
}

// ScreenGhost is optionally implemented by agents that render dimmed inline
// prompt suggestions ("ghost text") inside their terminal prompt box when
// idle. Daemons poll it as a fallback when no native push channel (such as a
// live mod's prompt.suggest hook) is active for the session.
type ScreenGhost interface {
	// ExtractGhost reads the styled VT terminal screen (with SGR escape
	// sequences) and returns the active ghost text suggestion, or "" if none.
	ExtractGhost(styledScreen string) string
}

// ConversationRole classifies whether a conversation reported by a hook or
// statusLine belongs to the foreground interactive session, a background
// subagent/worker, or cannot be determined yet (e.g. transcript missing,
// empty, or partially written).
type ConversationRole int

const (
	ConversationUnknown ConversationRole = iota
	ConversationForeground
	ConversationSubAgent
)

// SubAgentHooks is optionally implemented by Hooks drivers whose subagents
// fire lifecycle hooks under their own conversation ID rather than an explicit
// agent_id field. IsSubAgent reports whether childID belongs to a subagent of
// parentID, and ClassifyConversation distinguishes confirmed foreground
// conversations from confirmed subagents and unclassified/unwritten candidates.
type SubAgentHooks interface {
	IsSubAgent(parentID, parentLog, childID, childLog string) bool
	ClassifyConversation(parentID, parentLog, convID, convLog string) ConversationRole
}

// Interrupter is an agent whose turn is stopped from its terminal by
// other than Escape, which stops most: Interrupt is what is typed there to
// stop the turn it is on, as a person would at its prompt.
type Interrupter interface{ Interrupt() []byte }

// Recaller is an agent whose terminal can show a view over its own prompt,
// as a subagent's or its transcript, where text typed would go to another
// agent or be lost. Recall is what is typed to take it a step back toward
// its own prompt from the screen shown, nil once it is there or the screen
// shows nothing it knows.
type Recaller interface{ Recall(screen string) []byte }

// HookAnswers is an agent whose question tool its PermissionRequest hook
// answers: AnswerReply is what the hook prints to answer the call of
// input with answers, one for each of its questions.
type HookAnswers interface {
	AnswerReply(input json.RawMessage, questions []*protocol.Question, answers []*protocol.QuestionAnswer) []byte
}

// KeyedAnswers is an agent whose question tool asks in a dialog in its
// terminal, which no hook holds: Asking reports whether the screen shows
// the dialog, and AnswerKeys is what is typed there to answer questions
// with answers, a step at a time.
type KeyedAnswers interface {
	Asking(screen string) bool
	AnswerKeys(questions []*protocol.Question, answers []*protocol.QuestionAnswer) []Keystroke
}

// ApprovalOptions is an agent that offers, with an approval, ways to allow
// the call besides once, which change what it may do from then on: Options
// are those the approval ev, of a call of kind, offers, and AllowReply is
// what its PermissionRequest hook prints to allow the call with the option
// of that id, or once for "". A plan the agent puts to the user, of kind
// protocol.ToolExitPlan, is allowed by one of them. DenyMessage is what a
// denial with no word of the user's tells the agent, "" for what any
// denial does.
type ApprovalOptions interface {
	Options(kind string, ev Event) []*protocol.ApprovalOption
	AllowReply(kind string, ev Event, option string) []byte
	DenyMessage(kind string) string
}

// Modes is an agent whose permission mode a key at its prompt moves on to
// the next, as Claude Code's shift+tab: Modes are those it may be switched
// to, as Usage.permission_mode names them, ModeKey is the key, and
// ScreenMode the mode the screen shows, "" for none it can tell.
type Modes interface {
	Modes() []string
	ModeKey() []byte
	ScreenMode(screen string) string
}

// ScreenUsage is an optional capability for agents whose prompt screen shows
// live permission mode, model, or reasoning effort (such as agy's footer or
// Claude Code's prompt box), so changes made directly in the terminal reflect
// in Mako's chat UI immediately.
type ScreenUsage interface {
	ScreenUsage(screen string) *protocol.Usage
}

// DefaultSettingsReader is an optional capability for agents whose effective
// default model and reasoning effort can be read from the launch command/env
// or from the agent's native configuration file (e.g. Claude's settings.json,
// Codex's config.toml, agy's settings.json) without launching a subprocess.
type DefaultSettingsReader interface {
	DefaultModelEffort(l Launch) (model, effort string)
}

// OrchestratorFlag is an optional capability for agents whose Orchestrator
// mode pairs a configurable Planner model with an Executor model (e.g. agy).
type OrchestratorFlag interface {
	IsOrchestratorModel(model string) bool
	WithOrchestrator(l *Launch, planner, executor string)
}

// OrchestratorSettingsReader is an optional capability for agents whose
// default Orchestrator planner and executor models can be read from launch
// flags or native configuration files.
type OrchestratorSettingsReader interface {
	DefaultOrchestrator(l Launch) (planner, executor string)
}

// OrchestratorSetter is an optional capability for agents whose Orchestrator
// planner/executor pair can be updated for live sessions.
type OrchestratorSetter interface {
	SetOrchestrator(env map[string]string, planner, executor string) error
}

// Models is an agent whose model and effort commands typed at its prompt
// set: Models and Efforts are those offered, by the names the commands
// take, which ModelCommand and EffortCommand are. An agent may ask before
// it switches, as Claude Code does of a conversation cached for the model
// it leaves: ConfirmKeys is what is typed to say yes to the screen shown,
// nil for a screen that asks nothing of the sort.
type Models interface {
	Models() []string
	Efforts() []string
	ModelCommand(model string) string
	EffortCommand(effort string) string
	ConfirmKeys(screen string) []byte
}

// ModelFlag is an agent started on a model of the user's choosing by its
// flags: ModelArgs are those that start it on model, nil for an agent that
// takes none.
type ModelFlag interface {
	ModelArgs(model string) []string
}

// EffortFlag is an agent started with a reasoning effort of the user's
// choosing by its flags: EffortArgs are those that start it on effort, nil
// for an agent that takes none.
type EffortFlag interface {
	EffortArgs(effort string) []string
}

// ModelEffortNormalizer is an optional interface for agents where a model ID
// may already encode a reasoning effort suffix (such as agy's variant IDs) so
// passing both --model and --effort would conflict unless normalized first.
type ModelEffortNormalizer interface {
	NormalizeModelEffort(model, effort string) (string, string)
}

// YoloFlag is an agent that can start with permission and sandbox checks
// bypassed ("YOLO" mode). WithYolo adds the flags or environment variables
// that enable it on l, and YoloFlags lists standalone CLI flags that turn
// it on so legacy flag configurations can be lifted into the YOLO switch.
type YoloFlag interface {
	WithYolo(l *Launch)
	YoloFlags() []string
}

// YoloArgsDetector is an optional capability for StatusLine drivers whose
// status line does not report bypassPermissions on its own when started with
// a YOLO CLI flag. HasYoloFlag reports whether args enable YOLO mode.
type YoloArgsDetector interface {
	HasYoloFlag(args []string) bool
}

// SandboxArgCleaner is an optional capability for drivers whose agent enables
// an inner sandbox that cannot nest inside Mako's workspace sandbox.
// WithoutOwnSandboxTopLevel rewrites args to disable the agent's own sandbox
// while preserving approval flags.
type SandboxArgCleaner interface {
	WithoutOwnSandboxTopLevel(args []string) []string
}

// PermissionFlag is an agent whose startup permission mode can be selected
// without enabling YOLO. PermissionModes lists the canonical non-YOLO modes
// supported at startup (e.g. "manual", "acceptEdits", "auto", "plan",
// "dontAsk", "readOnly"), and WithPermission applies mode to l.
type PermissionFlag interface {
	PermissionModes() []string
	WithPermission(l *Launch, mode string)
}

// CommitSignatureFlag is an agent whose git commit and pull request attribution
// signatures (such as Claude Code's Co-Authored-By trailer and PR footer) can
// be toggled at launch.
type CommitSignatureFlag interface {
	WithCommitSignature(l *Launch, enabled bool)
}

// AgentsMDFallbackFlag is an agent whose AGENTS.md project-instruction fallback
// (when no CLAUDE.md is present) can be toggled at launch.
type AgentsMDFallbackFlag interface {
	WithAgentsMDFallback(l *Launch, enabled bool)
}

// AutoMemoryFlag is an agent whose automatic memory feature (such as Claude
// Code's autoMemoryEnabled setting) can be toggled at launch.
type AutoMemoryFlag interface {
	WithAutoMemory(l *Launch, enabled bool)
}

// SettingsArgsExtractor is an optional capability for drivers that merge
// structured launch settings flags (such as Claude Code's --settings) so
// per-launch request args can be composed in precedence order before applying
// managed settings while preserving remaining request args at the end.
type SettingsArgsExtractor interface {
	ExtractSettingsArgs(args []string) (settingsArgs, rest []string)
}

// FastFlag is an agent whose fast mode (higher-speed inference tier) can be
// configured at launch. WithFast enables fast mode when enabled is true, or
// explicitly disables it when false.
type FastFlag interface {
	WithFast(l *Launch, enabled bool)
}

// FastMode is an agent whose fast mode can be toggled in a running session
// via a slash command submitted at its prompt (such as Claude Code's /fast).
type FastMode interface {
	FastModeCommand(enabled bool) string
}

// FastModeReader is an optional interface for agents whose initial fast mode
// state can be read from a resolved launch (e.g. --settings or user settings).
type FastModeReader interface {
	InitialFastMode(l Launch) (enabled, ok bool)
}

// OneShotRequest configures a single non-interactive prompt invocation.
type OneShotRequest struct {
	Prompt     string
	Format     string // "text" (default) or "json"
	JSONSchema string // optional JSON Schema string when Format == "json"
	NoTools    bool   // disable tool execution / keep read-only (used for side questions)
}

// OneShotPrepared describes how to run a prepared non-interactive command.
type OneShotPrepared struct {
	Stdin   string // optional text fed on stdin
	Cleanup func()
	Parse   func(stdout, stderr []byte) (string, error)
}

// ErrNoToolsUnsupported is returned by OneShot.PrepareOneShot when
// OneShotRequest.NoTools is requested on a driver that cannot genuinely
// disable all built-in tools, slash commands, and MCP servers.
var ErrNoToolsUnsupported = errors.New("agent does not support zero-tool one-shot execution")

// OneShot is an agent that can answer a single non-interactive prompt and
// exit without keeping a session alive.
type OneShot interface {
	PrepareOneShot(l *Launch, req OneShotRequest, workDir, tempDir string) (OneShotPrepared, error)
}

// NoToolsOneShot is implemented by OneShot drivers that genuinely enforce zero
// built-in tools, zero slash commands, and zero MCP servers when
// OneShotRequest.NoTools is true.
type NoToolsOneShot interface {
	OneShot
	SupportsNoToolsOneShot() bool
}

// SideQuestionOneShot prepares a tool-free side question using the active
// session's model and effort without adding to its transcript.
type SideQuestionOneShot interface {
	OneShot
	PrepareSideQuestion(l *Launch, prompt, model, effort string) OneShotPrepared
}

// ModelInfo describes one model offered by an agent's catalog.
type ModelInfo struct {
	ID       string   `json:"id"`
	Name     string   `json:"name,omitempty"`
	Efforts  []string `json:"efforts,omitempty"`
	Overflow bool     `json:"overflow,omitempty"`
}

// CatalogRequest is what a ModelCatalog discovers models with.
type CatalogRequest struct {
	// Program is the agent executable the user configured, which a catalog
	// that asks the agent itself runs. Empty uses the driver's own program.
	Program string
	// Env points the agent at its settings (e.g. CLAUDE_CONFIG_DIR,
	// CODEX_HOME, HOME).
	Env map[string]string
	// Mode is how far the catalog goes for the models: as far as its cache
	// (the zero Mode), or running the agent.
	Mode CatalogMode
}

// ModelCatalog dynamically discovers the models and supported effort levels
// an agent offers.
type ModelCatalog interface {
	Catalog(ctx context.Context, req CatalogRequest) ([]ModelInfo, error)
}

// A CatalogMode is how far a model catalog goes for an agent's models. The
// zero Mode runs nothing: a request has the agent run only by asking.
type CatalogMode uint8

const (
	// CatalogCacheOnly lists the models the catalog knows, and runs
	// nothing: none, when it knows none. A caller in a sandbox has it, an
	// agent run for which would run outside the sandbox.
	CatalogCacheOnly CatalogMode = iota
	// CatalogCached lists the models the catalog knows, and asks the agent
	// (running it) when it knows none.
	CatalogCached
	// CatalogRefresh asks the agent afresh.
	CatalogRefresh
)

// CatalogModeOf is the mode of a request that does, or does not, refresh.
func CatalogModeOf(refresh bool) CatalogMode {
	if refresh {
		return CatalogRefresh
	}
	return CatalogCached
}

// Keystroke is a step of typing into an agent's terminal: Text pasted, if
// any, then Keys pressed, as its terminal encodes them.
type Keystroke struct {
	Text string
	Keys []input.Key
}

// Interrupt is what stops the turn the agent d drives is on, typed into
// its terminal: Escape, unless its driver says otherwise; Escape too for
// an agent no driver knows.
func Interrupt(d Driver) []byte {
	if i, ok := d.(Interrupter); ok {
		return i.Interrupt()
	}
	return []byte{0x1b}
}

// LiveReplies is an agent that streams its replies to mako as they are
// written, by a mod of mako's it loads, which posts them to the socket
// MAKO_LIVE_SOCKET names, for the session MAKO_SESSION names. Version
// compatibility is verified via DriverProber (ProbeLiveReplies).
type LiveReplies interface {
	// LiveMod writes the mod into dir, and returns the folder it is in.
	LiveMod(dir string) (string, error)
	// WithLive has l load the mod at folder.
	WithLive(l *Launch, folder string)
}

// LiveSocketEnv names, in a session's environment, the socket a live
// reply goes to.
const LiveSocketEnv = "MAKO_LIVE_SOCKET"

// BackgroundTasks is a driver whose log records the commands its agent
// runs in the background: the call that asks for one, the task it became,
// and how it ended.
type BackgroundTasks interface {
	TaskEvents(line []byte) []TaskEvent
}

// LogGoals is a driver whose conversation log records goal status updates
// (such as Claude Code's goal_status transcript attachments).
type LogGoals interface {
	GoalEvent(line []byte) (GoalEvent, bool)
}

// GoalEvent is a single goal status record parsed from an agent's log.
type GoalEvent struct {
	Source     string    // provider name (e.g. "claude")
	Revision   string    // deduplication key (e.g. attachment uuid)
	SessionID  string    // native conversation ID on the record
	Timestamp  time.Time // record timestamp, if present
	Ordinal    int64     // monotonic transcript position (e.g. agy step_index), when HasOrdinal is true
	HasOrdinal bool
	Met        bool
	Condition  string
	Sentinel   bool
	Reason     string // evaluator detail; omitted from synced SessionInfo.Goal
	Iterations int
	DurationMs int64
	Tokens     int64
}

// GoalSetter is an agent whose long-running goal can be started through a
// slash command submitted at its prompt (such as Claude Code's or agy's
// `/goal <objective>`). GoalCommandName returns the bare command name without
// a leading `/` (e.g. "goal"), while GoalSetCommand returns the full slash
// command line (e.g. "/goal <objective>").
type GoalSetter interface {
	GoalCommandName() string
	GoalSetCommand(objective string) string
}

// GoalEditor is an agent whose active long-running goal can be edited in place
// through a slash command submitted at its prompt.
type GoalEditor interface {
	GoalEditCommand(objective string) string
}

// GoalClearer is an agent whose active long-running goal can be cleared
// through a slash command submitted at its prompt (such as Claude Code's
// `/goal clear`).
type GoalClearer interface {
	GoalClearCommand() string
}

// GoalCommands composes GoalSetter, GoalEditor, and GoalClearer for agents
// that support full slash-command goal lifecycle management.
type GoalCommands interface {
	GoalSetter
	GoalEditor
	GoalClearer
}

// SideQuestionState describes the state of a native side-question overlay
// read from an agent's terminal screen.
type SideQuestionState int

const (
	// SideQuestionNone means no side-question overlay is currently visible.
	SideQuestionNone SideQuestionState = iota
	// SideQuestionPending means the overlay is open and waiting for or
	// streaming its answer.
	SideQuestionPending
	// SideQuestionDone means the overlay shows a completed answer ready to
	// read and dismiss.
	SideQuestionDone
)

// SideQuestion is an agent that can answer a quick side question (/btw or
// /side) without interrupting an active turn or adding the exchange to its
// conversation history.
type SideQuestion interface {
	// SideQuestionCanAsk reports whether the agent's current terminal screen
	// can safely accept a side-question command right now. It returns false
	// with a human-readable reason when an approval, permission dialog,
	// question prompt, form, picker, modal overlay, compaction, or an
	// already-open side-question overlay is on screen, or when the prompt
	// box is unavailable.
	SideQuestionCanAsk(screen, title string) (ok bool, reason string)
	// SideQuestionCommand formats question as the native slash command to
	// submit at the agent's prompt (e.g. "/btw ..." or "/side ...").
	SideQuestionCommand(question string) string
	// SideQuestionParse inspects screen for the native side-question overlay,
	// returning the extracted answer text (if any) and the overlay's state.
	SideQuestionParse(screen string) (answer string, state SideQuestionState)
	// SideQuestionDismiss returns the key sequence that closes the native
	// side-question overlay when it is visible on screen, or nil when no
	// overlay is shown (so a stray Escape never interrupts an active turn).
	SideQuestionDismiss(screen string) []byte
}

// SideQuestionExpander is a SideQuestion whose overlay cuts a long answer
// short until a key unfolds it.
type SideQuestionExpander interface {
	// SideQuestionExpand returns the keys that unfold the answer the overlay
	// on screen has cut short, or nil when it shows no such overlay.
	SideQuestionExpand(screen string) []byte
}

// SideQuestionPager is a SideQuestion whose overlay can hold more of a done
// answer than it shows, and scrolls it.
type SideQuestionPager interface {
	// SideQuestionMore returns the keys that show more of the done answer
	// on screen, or nil when the overlay shows all of it. The caller joins
	// the answers it reads with MergeSideAnswer, and stops pressing the keys
	// once the answer no longer changes.
	SideQuestionMore(screen string) []byte
}

// TaskEvent is what one line of a log says of a background task.
type TaskEvent struct {
	Kind   TaskEventKind
	CallID string // the call that asked for the task
	ID     string // the task's, from TaskStarted on
	At     time.Time
	// Command and Description, of a TaskCalled, are what the call asked.
	Command, Description string
	Output               string // of a TaskStarted: the file its output goes to
	// Status and ExitCode, of a TaskEnded, are how it ended.
	Status   string
	ExitCode *int32
}

// TaskEventKind is what a TaskEvent says.
type TaskEventKind int

const (
	// TaskCalled is a call that asks for a command in the background.
	TaskCalled TaskEventKind = iota + 1
	// TaskStarted is the call's answer, naming the task it started.
	TaskStarted
	// TaskEnded says the task ended.
	TaskEnded
)

// Folders is a Logs that keeps each conversation's log in a folder named
// by its ID, whose lines do not say whose it is.
type Folders interface {
	// LogPath is the path of conversation id's log under root; id "*"
	// globs every conversation's.
	LogPath(root, id string) string
	// Whose is whose the log at path is, as Identity reads it from a
	// line; no ID for a path that is not one of the agent's logs.
	Whose(path string) (id, cwd string, created time.Time)
}

// OpenFileLogs is an optional capability for Logs drivers whose process keeps a
// per-conversation sidecar file (such as a SQLite database) open for writing
// while closing its JSONL transcript between turns. LogFromOpenFile maps an
// open writable file path to the conversation's transcript path, or "" if path
// does not identify one of this agent's conversations.
type OpenFileLogs interface {
	LogFromOpenFile(path string) string
}

// Decoder reads a log's lines, in order, into the chat's messages. It keeps
// what one line says of the next.
type Decoder interface {
	Line(line []byte) []*protocol.ChatMessage
}

// Usage counts what a log's lines say of its tokens into u.
type Usage interface {
	Count(line []byte, u *protocol.Usage)
}

// SubAgents is an agent whose calls start agents of their own, with logs
// of their own.
type SubAgents interface {
	NewSubAgents() SubAgentScan
}

// SubAgentLogs is a SubAgents whose subagents' logs read otherwise than
// its sessions', as Claude's, whose every record is a sidechain.
type SubAgentLogs interface {
	// NewAgentDecoder reads one pass over a subagent's log.
	NewAgentDecoder() Decoder
}

// SubAgentScan follows one conversation's subagents, reading again only
// what changed.
type SubAgentScan interface {
	// Read is the subagents the calls in messages started, oldest first;
	// path is the conversation's log.
	Read(path string, messages []*protocol.ChatMessage) []*protocol.SubAgent
}

// Tools names what an agent's tools do.
type Tools interface {
	// Tool is what a call of the tool name does, one of protocol's Tool
	// kinds, and its arguments in the form protocol gives that kind; nil
	// arguments for a tool whose arguments stay as they are.
	Tool(name string, args json.RawMessage) (kind string, canon map[string]any)
	// Output is what a call of kind gave back without what the agent wraps
	// it in, and the exit code it reports, -1 for none.
	Output(kind, text string) (out string, exit int)
}

// SignInDiagnoser is an optional capability for drivers whose sign-in store
// varies with environment (e.g., SSH token file vs local OS keyring).
type SignInDiagnoser interface {
	SignInDiagnostic(env map[string]string) string
}

// SidecarDeliverer is an optional capability for drivers that receive Mako
// messages pushed through a sidecar bridge (such as agy-sidecar).
type SidecarDeliverer interface {
	DeliverMessage(ctx context.Context, conversationID, title, text string, env map[string]string) error
}

// OneShotErrorClassifier is an optional capability for drivers that classify
// provider authentication failures from a failed one-shot run's stdout/stderr.
type OneShotErrorClassifier interface {
	ClassifyOneShotError(stdout, stderr []byte) *protocol.AuthError
}

// TranscriptForker is an optional capability for drivers that rewind a
// conversation by non-destructively forking its transcript file before a
// target message ID or user turn index.
type TranscriptForker interface {
	ForkTranscriptBefore(srcPath, targetUUID string, userTurnIndex int) (newSessionID, newPath string, zeroTurns bool, err error)
}

// ThreadRewinder is an optional capability for drivers whose conversations
// are rewound via a native local thread/app-server protocol (such as Codex)
// rather than direct transcript file forking.
type ThreadRewinder interface {
	SupportsThreadRewind() bool
}

// Caps are the protocol's static driver Cap bits (bits 0..7) for what d has.
// Dynamic per-session capabilities (bits 8..11) belong exclusively on
// Session.SetDynamicCaps, and node-level launch capabilities (bits 12..16)
// belong on LaunchCaps / AgentInfo.Caps.
func Caps(d Driver) uint32 {
	var caps uint32
	if _, ok := d.(Logs); ok {
		caps |= protocol.CapChat
	}
	if _, ok := d.(Hooks); ok {
		caps |= protocol.CapHooks
	}
	if _, ok := d.(SubAgents); ok {
		caps |= protocol.CapSubAgents
	}
	if _, ok := d.(KeyedAnswers); ok {
		caps |= protocol.CapAnswerKeys
	}
	if _, ok := d.(SideQuestion); ok {
		caps |= protocol.CapSideQuestion
	}
	return caps
}

// LaunchCaps are the node-level AgentInfo capability bits (bits 12..16) for
// what driver d supports at launch or in zero-tool one-shot execution.
func LaunchCaps(d Driver) uint32 {
	if d == nil {
		return 0
	}
	var caps uint32
	if _, ok := d.(FastFlag); ok {
		caps |= protocol.CapLaunchFastFlag
	}
	if _, ok := d.(CommitSignatureFlag); ok {
		caps |= protocol.CapCommitSignature
	}
	if _, ok := d.(AgentsMDFallbackFlag); ok {
		caps |= protocol.CapAgentsMDFallback
	}
	if _, ok := d.(AutoMemoryFlag); ok {
		caps |= protocol.CapAutoMemory
	}
	if nt, ok := d.(NoToolsOneShot); ok && nt.SupportsNoToolsOneShot() {
		caps |= protocol.CapNoToolsOneShot
	}
	return caps
}
