package agent

import (
	"encoding/json"

	"github.com/ironpark/mako/internal/wire/protocol"
)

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

// InterruptHooks is a Hooks driver whose agent says, from the version
// ProbeInterruptHook looks for on, when a turn is cut short, which runs no
// hook of a turn's end. It is asked for apart from WithHooks because an older
// version does not pass over an event it does not know: Claude Code holds
// every start on a warning about it.
type InterruptHooks interface {
	// WithInterruptHook has l run hook as a turn is cut short, false as
	// WithHooks is.
	WithInterruptHook(l *Launch, hook string) bool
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
	// ValidatePreTool validates tool arguments before policy evaluation (e.g.
	// rejecting malformed file:// URIs or missing required path/command
	// subjects). Returning a non-empty reason causes servePreToolHook to fail
	// closed with VerdictFallback; return "" when valid or unused.
	ValidatePreTool(name string, args json.RawMessage) string
	// LeavesSandbox reports whether the call asks to run outside the
	// agent's own sandbox. A rule that allows the call says nothing of
	// that, so the agent still asks the user.
	LeavesSandbox(name string, args json.RawMessage) bool
}

// TurnInbox is a Hooks driver whose agent takes a message as the reply to a
// hook, into the turn it is working on, so that it need not wait to be typed
// at the prompt.
//
// The agent says nothing of whether it took what a hook printed, and drops
// it when the hook was too slow or its reply was not to its liking. Its log
// tells: what it took is recorded there.
type TurnInbox interface {
	// TakesMessage reads the hook input and says whether, and how, a
	// message can be its reply. false for a hook that takes none, a turn
	// that failed or the user ended, and one a message continued before,
	// which another could keep going forever.
	TakesMessage(input []byte) (HookSlot, bool)
	// MessageReply is what the hook prints to give the agent text in slot.
	MessageReply(slot HookSlot, text string) []byte
	// MessageTaken reads a line the agent logged since the hook ran for
	// what it says of text, given in slot.
	MessageTaken(line []byte, slot HookSlot, text string) TakenState
}

// HookSlot is a place in a turn a message can take as a hook's reply.
type HookSlot struct {
	// Ending says the turn was ending, and the message has it go on.
	Ending bool `json:"ending,omitempty"`
	// Step is the first step of the agent's log that comes after the hook,
	// 0 when the hook does not tell.
	Step int `json:"step,omitempty"`
}

// TakenState is what a log says of a message a hook replied with.
type TakenState int

const (
	TakenUnknown TakenState = iota // nothing
	Taken                          // the agent has it
	NotTaken                       // the agent went on without it
)

// StatusLine is an agent that runs mako as its status line, which tells
// what its own logs do not.
type StatusLine interface {
	// Status is what the status line's input says of the session's tokens.
	Status(input []byte) *protocol.Usage
	// UserStatusLine is the status line command the user's own settings
	// name, given the status line's input; "" for none.
	UserStatusLine(input []byte) string
	// StatusHookEvent extracts live agent state (such as tool confirmation
	// pending, working/idle state, or conversation/transcript IDs) reported in
	// a status line payload; returns (Event{}, false) when unsupported.
	StatusHookEvent(input []byte) (Event, bool)
	// IsSubAgentStatus reports whether the status line payload explicitly
	// belongs to a subagent/worker session and should be discarded before
	// applying metrics to the parent session.
	IsSubAgentStatus(input []byte) bool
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

// HookAnswers is an agent whose question tool its PermissionRequest hook
// answers: AnswerReply is what the hook prints to answer the call of
// input with answers, one for each of its questions.
type HookAnswers interface {
	AnswerReply(input json.RawMessage, questions []*protocol.Question, answers []*protocol.QuestionAnswer) []byte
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

// EventKind is what a hook's event says the agent is doing, whatever the
// agent calls the event.
type EventKind int

const (
	// Started: a conversation began or was switched to, Event.SessionID
	// logged at Event.Transcript.
	Started      EventKind = iota + 1
	Prompted               // the user gave it a turn
	PreTool                // it is about to run Event.Tool with Event.Input (synchronous policy gate)
	ToolDone               // a tool it ran finished
	Approval               // it asks leave to run Event.Tool with Event.Input
	Compacting             // it compacts the conversation
	Waiting                // it waits on the user
	Stopped                // it finished its turn; see Event.Background
	Ended                  // its session ended
	Idle                   // back at its prompt without a completed turn
	ChildStarted           // the parent reports Event.AgentID started
	ChildStopped           // the parent reports Event.AgentID stopped
	Interrupted            // its turn was cut short: stopped by the user, or by a refusal
)

// Event is what a hook reports.
type Event struct {
	Kind       EventKind
	SessionID  string
	AgentID    string
	Subagent   bool
	Transcript string
	Cwd        string
	Tool       string
	Input      json.RawMessage
	// CallID is the tool call's, which its PreTool and ToolDone share, for
	// an agent that hands it its hook.
	CallID string
	// Background, of a Stopped turn, says that work the agent started goes
	// on, and that it takes another turn of its own once that ends; of an
	// Idle status line, that such work goes on.
	Background bool
	// Suggestions are what else than once the agent offers to allow an
	// Approval with, as it writes them.
	Suggestions json.RawMessage
	// AuthError is non-nil when a failure hook (such as Claude's StopFailure)
	// reports a top-level provider authentication failure on the host.
	AuthError *protocol.AuthError
	// Prompt is the user's words a Prompted turn starts with, when the
	// agent hands them its hook.
	Prompt string
}

// ApprovalTimeout is how long an agent waits on the hook for an approval:
// as long as the user may take to answer it.
const ApprovalTimeout = 24 * 60 * 60

// HookTimeout is how long an agent waits on any other event's hook, which
// only reports.
const HookTimeout = 10

// HookEvent is an event a driver hooks, by the agent's name for it, and how
// long the agent waits on the hook, in seconds.
type HookEvent struct {
	Name    string
	Timeout int
}

// HookInput is what the agents that hook as Claude Code does hand a hook.
type HookInput struct {
	Event          string `json:"hook_event_name"`
	SessionID      string `json:"session_id"`
	TranscriptPath string `json:"transcript_path"`
	// AgentID is set in a subagent's session, which is not the terminal's.
	AgentID string `json:"agent_id"`
	// NotificationType is Claude's kind of Notification: permission_prompt,
	// idle_prompt, elicitation_dialog…
	NotificationType string          `json:"notification_type"`
	Tool             string          `json:"tool_name"`
	ToolInput        json.RawMessage `json:"tool_input"`
	// Suggestions are Claude's permission_suggestions: rules to add, a
	// mode to switch to, which allow a call from then on.
	Suggestions json.RawMessage `json:"permission_suggestions"`
	// Prompt is what the user said, on UserPromptSubmit.
	Prompt string `json:"prompt"`
}

// ParseHookInput reads a hook's input as HookInput, false for input it
// cannot read or a subagent's.
func ParseHookInput(input []byte) (HookInput, bool) {
	var in HookInput
	if json.Unmarshal(input, &in) != nil || in.Event == "" || in.AgentID != "" {
		return HookInput{}, false
	}
	return in, true
}

// Base is the event in the names every agent hooking this way shares; false for
// one mako does not follow.
func (in HookInput) Base() (Event, bool) {
	ev := Event{SessionID: in.SessionID, Transcript: in.TranscriptPath, Tool: in.Tool, Input: in.ToolInput, Suggestions: in.Suggestions}
	switch in.Event {
	case "SessionStart":
		ev.Kind = Started
	case "UserPromptSubmit":
		ev.Kind, ev.Prompt = Prompted, in.Prompt
	case "PostToolUse":
		ev.Kind = ToolDone
	case "PermissionRequest":
		ev.Kind = Approval
	case "PreCompact":
		ev.Kind = Compacting
	case "Stop":
		ev.Kind = Stopped
	case "SessionEnd":
		ev.Kind = Ended
	default:
		return Event{}, false
	}
	return ev, true
}

// CommonHooks reads and answers hooks as Claude Code and Codex hand them
// over: a driver whose agent hooks that way embeds it, for Hooks' Event and
// Reply.
type CommonHooks struct{}

func (CommonHooks) Event(input []byte) (Event, bool) {
	in, ok := ParseHookInput(input)
	if !ok {
		return Event{}, false
	}
	return in.Base()
}

func (CommonHooks) Reply(decision, message string) []byte { return PermissionReply(decision, message) }

// PermissionReply is the answer to a PermissionRequest hook, as Claude Code
// and Codex read it.
func PermissionReply(decision, message string) []byte {
	d := map[string]any{"behavior": decision}
	if decision == protocol.DecisionDeny {
		d["message"] = message
	}
	return PermissionDecision(d)
}

// PermissionDecision is the PermissionRequest hook's output that gives
// decision, as Claude Code and Codex read it.
func PermissionDecision(decision map[string]any) []byte {
	out, _ := json.Marshal(map[string]any{"hookSpecificOutput": map[string]any{
		"hookEventName": "PermissionRequest",
		"decision":      decision,
	}})
	return append(out, '\n')
}
