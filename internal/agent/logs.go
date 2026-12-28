package agent

import (
	"time"

	"github.com/ironpark/mako/internal/wire/protocol"
)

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

// LogQueue is a driver whose log records the messages its agent queues while
// it is on a turn, before it comes to them.
type LogQueue interface {
	// QueuedPrompt is the message a line of the log says was queued, "" for
	// a line that says none.
	QueuedPrompt(line []byte) (text string, at time.Time)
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

// BackgroundTasks is a driver whose log records the commands its agent
// runs in the background: the call that asks for one, the task it became,
// and how it ended.
type BackgroundTasks interface {
	TaskEvents(line []byte) []TaskEvent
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
