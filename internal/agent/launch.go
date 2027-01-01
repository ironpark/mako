package agent

import (
	"encoding/json"

	"github.com/ironpark/mako/internal/dev/mcp"
)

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
	// Fresh strips old conversation pickers and initial prompts while keeping
	// runtime settings for a fresh handoff launch.
	Fresh(command []string) []string
	// Isolate is a flag that keeps the log's writer in the session's process
	// tree, so a session binds without guessing; "" for none. Not every
	// version of an agent need have it.
	Isolate() string
}

// Prompter gives a newly launched interactive agent its initial task.
type Prompter interface{ PromptArgs(text string) []string }

// Unwatched is an agent whose work happens where mako can't follow it, as
// in the cloud: it has none of Mako's tools, so it is not asked to report
// to the agent that spawned it, which gets SpawnHint instead.
type Unwatched interface{ SpawnHint() string }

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

// LaunchCapabilities declares which structured startup options a driver
// supports. Used by LaunchCaps, agentspec, and GUI settings without per-flag
// interface assertions.
type LaunchCapabilities struct {
	Yolo             bool     // supports YOLO startup mode (LaunchOptions.Yolo)
	YoloFlags        []string // standalone legacy CLI flags that enable YOLO mode
	PermissionModes  []string // canonical non-YOLO startup modes (e.g. "manual", "acceptEdits", "plan")
	Fast             bool     // supports Fast startup tier (LaunchOptions.Fast)
	CommitSignature  bool     // supports CommitSignature toggle
	AgentsMDFallback bool     // supports AgentsMDFallback toggle
	AutoMemory       bool     // supports AutoMemory toggle
}

// LaunchOptions carries resolved per-launch startup preferences into
// LaunchConfigurer.ConfigureLaunch.
type LaunchOptions struct {
	Yolo                 bool
	Permission           string // non-YOLO canonical mode (empty when Yolo is true or default)
	Fast                 *bool
	CommitSignature      bool
	AgentsMDFallback     bool
	AutoMemory           bool
	OrchestratorPlanner  string
	OrchestratorExecutor string
	// RequestArgs are per-launch trailing arguments supplied by the caller.
	// Drivers that merge structured settings flags (such as Claude Code's
	// --settings) may extract them before managed settings and return the
	// remaining trailing arguments.
	RequestArgs []string
}

// LaunchConfigurer is implemented by drivers that declare and apply structured
// startup preferences (YOLO, permission modes, fast tier, attribution/memory
// settings, orchestrator pairs) onto a resolved Launch and normalize
// model/effort selections.
type LaunchConfigurer interface {
	LaunchCapabilities() LaunchCapabilities
	NormalizeModelEffort(model, effort string) (string, string)
	ConfigureLaunch(l *Launch, opts LaunchOptions) (remainingArgs []string)
}

// YoloArgsDetector is an optional capability for StatusLine drivers whose
// status line does not report bypassPermissions on its own when started with
// a YOLO CLI flag. HasYoloFlag reports whether args enable YOLO mode.
type YoloArgsDetector interface {
	HasYoloFlag(args []string) bool
}

// UnaskedDetector is an optional capability for drivers that run without
// asking the user by more than their YOLO flags. RunsUnasked reports whether l
// does, by its flags and what settings mako can read.
type UnaskedDetector interface {
	RunsUnasked(l Launch) bool
}

// SandboxArgCleaner is an optional capability for drivers whose agent enables
// an inner sandbox that cannot nest inside Mako's workspace sandbox.
// WithoutOwnSandboxTopLevel rewrites args to disable the agent's own sandbox
// while preserving approval flags.
type SandboxArgCleaner interface {
	WithoutOwnSandboxTopLevel(args []string) []string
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

// LegacyCleaner is an agent in whose home earlier releases of Mako
// installed something Mako no longer uses.
type LegacyCleaner interface {
	// CleanLegacy removes it from home, and nothing that is not
	// recognizably Mako's own.
	CleanLegacy(home string) error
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

// FollowUpKeys is an agent whose terminal, while it works, has a key that
// steers the running turn and one that queues for the next, Enter one of them.
type FollowUpKeys interface {
	// WithFollowUp has Enter do as mode says, SubmitSteer or SubmitQueue,
	// in l, and the other key the opposite, unless the user chose their own.
	WithFollowUp(l *Launch, mode SubmitMode) error
}

// OnEnterEnv is set in the environment of a session whose Enter was given
// another meaning than the agent's default as it launched: QueueOnEnter or
// SteerOnEnter.
const (
	OnEnterEnv   = "MAKO_QUEUE_ON_ENTER"
	QueueOnEnter = "1"
	SteerOnEnter = "0"
)

// LiveSocketEnv names, in a session's environment, the socket a live
// reply goes to.
const LiveSocketEnv = "MAKO_LIVE_SOCKET"
