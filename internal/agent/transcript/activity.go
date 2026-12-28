package transcript

import (
	"slices"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/wire/protocol"
	"google.golang.org/protobuf/proto"
)

// Activity follows turn boundaries and all task calls, independently of
// the chat's paged window. Children can work while their parent is quiet.
// Its caller serializes Read.
type Activity struct {
	path   string
	tail   agent.Tail
	dec    agent.Decoder
	subs   agent.SubAgentScan
	calls  map[string]*protocol.ChatMessage
	list   []*protocol.ChatMessage // calls, as the latest read handed them to subs
	status protocol.AgentStatus
	at     time.Time
	said   time.Time // when the latest prompt or reply was written
	heard  []Prompt  // the latest prompts
	queued []Prompt  // the latest messages its queue took, come to or not
	acted  time.Time // when the agent last said or did something
	tasks  backgroundTasks
	goal   goalTracker
	// commands are those the log says the agent takes
	// (agent.LoggedCommands), in the order first said.
	commands []agent.Command
	// authErr is the latest unresolved provider auth failure observed in the log.
	authErr       *protocol.AuthError
	authAt        time.Time
	authClearedAt time.Time
}

// Prompt is a message of the user's, or of another agent's, as Fold has it.
type Prompt struct {
	Text string
	At   time.Time
}

// Fold is text to compare by, on one line: a log may break its lines otherwise.
func Fold(text string) string { return strings.Join(strings.Fields(text), " ") }

type ActivityState struct {
	Status protocol.AgentStatus
	At     time.Time
	Said   time.Time
	Heard  []Prompt  // the latest prompts
	Queued []Prompt  // the latest messages its queue took, come to or not
	Acted  time.Time // when the agent last said or did something
	Agents []*protocol.SubAgent
	Tasks  []*protocol.BackgroundTask // see backgroundTasks
	Goal   *protocol.GoalStatus       // see goalTracker
	// Commands are those the log says the agent takes, beside the files
	// that say others: see agent.LoggedCommands.
	Commands []agent.Command
	// AuthError is the latest unresolved provider auth failure from the log,
	// if any, together with the timestamps of the latest failure and recovery.
	AuthError     *protocol.AuthError
	AuthErrorAt   time.Time
	AuthClearedAt time.Time
}

func (a *Activity) Read(info *protocol.SessionInfo, path string) (ActivityState, error) {
	logs, ok := logsFor(info.GetAgent(), path)
	if err := verify(logs, ok, info, path); err != nil {
		return ActivityState{}, err
	}
	reset := func() {
		a.dec, a.subs = logs.NewDecoder(), newSubAgents(logs)
		a.calls = map[string]*protocol.ChatMessage{}
		a.status, a.at, a.said = "", time.Time{}, time.Time{}
		a.heard, a.queued, a.acted = nil, nil, time.Time{}
		a.tasks = backgroundTasks{}
		a.goal = goalTracker{}
		a.commands = nil
		a.authErr, a.authAt, a.authClearedAt = nil, time.Time{}, time.Time{}
	}
	if a.path != path || a.dec == nil {
		a.path, a.tail = path, agent.Tail{}
		reset()
	}
	events, hasStatus := logs.(agent.LogStatus)
	tasks, hasTasks := logs.(agent.BackgroundTasks)
	goals, hasGoals := logs.(agent.LogGoals)
	commands, hasCommands := logs.(agent.LoggedCommands)
	authLogs, hasAuth := logs.(agent.LogAuthErrors)
	queue, hasQueue := logs.(agent.LogQueue)
	convID := info.GetConversationId()
	a.tail.Read(path, reset, func(line []byte) {
		if hasCommands {
			for _, c := range commands.LogCommands(line) {
				if i := slices.IndexFunc(a.commands, func(k agent.Command) bool { return k.Name == c.Name }); i >= 0 {
					a.commands[i] = c
				} else {
					a.commands = append(a.commands, c)
				}
			}
		}
		if hasTasks {
			for _, ev := range tasks.TaskEvents(line) {
				a.tasks.take(ev)
			}
		}
		if hasGoals {
			if ev, ok := goals.GoalEvent(line); ok {
				a.goal.take(ev, convID)
			}
		}
		if hasStatus {
			if status, at := events.StatusEvent(line); status != "" && !at.Before(a.at) {
				a.status, a.at = status, at
			}
		}
		if hasQueue {
			if text, at := queue.QueuedPrompt(line); text != "" {
				a.queued = append(a.queued, Prompt{Text: Fold(text), At: at})
				a.queued = a.queued[max(0, len(a.queued)-heardMax):]
			}
		}
		if hasAuth {
			ev := authLogs.AuthErrorEvent(line)
			if ev.AuthError != nil || ev.Cleared {
				at := ev.At
				if at.IsZero() {
					at = a.tail.Updated
				}
				if ev.AuthError != nil {
					if !at.Before(a.authAt) && !at.Before(a.authClearedAt) {
						a.authErr, a.authAt = ev.AuthError, at
					}
				} else if ev.Cleared {
					if !at.Before(a.authClearedAt) {
						a.authClearedAt = at
						if !at.Before(a.authAt) {
							a.authErr = nil
						}
					}
				}
			}
		}
		for _, m := range a.dec.Line(line) {
			a.follow(m)
			if m.GetRole() != "tool" {
				if a.tail.Updated.After(a.said) {
					a.said = a.tail.Updated
				}
				continue
			}
			if m.GetId() == "" {
				continue
			}
			if m.GetOutput() {
				if call := a.calls[m.GetId()]; call != nil {
					call.Result, call.Pending = keptResult(m.GetText()), false
				}
			} else if m.GetKind() == protocol.ToolTask {
				a.calls[m.GetId()] = &protocol.ChatMessage{
					Role: m.GetRole(), Id: m.GetId(), Kind: m.GetKind(), Text: m.GetText(),
					Result: keptResult(m.GetResult()), Pending: m.GetResult() == "",
				}
			}
		}
	})
	a.list = a.list[:0]
	for _, call := range a.calls {
		a.list = append(a.list, call)
	}
	return ActivityState{
		Status:        a.status,
		At:            a.at,
		Said:          a.said,
		Heard:         slices.Clone(a.heard),
		Queued:        slices.Clone(a.queued),
		Acted:         a.acted,
		Agents:        a.subs.Read(path, a.list),
		Tasks:         a.tasks.list(),
		Goal:          a.goal.snapshot(),
		Commands:      slices.Clone(a.commands),
		AuthError:     proto.CloneOf(a.authErr),
		AuthErrorAt:   a.authAt,
		AuthClearedAt: a.authClearedAt,
	}, nil
}

// heardMax is how many of the latest prompts are kept.
const heardMax = 32

// interruptions start what an agent has the user say of a turn stopped.
var interruptions = []string{"<turn_aborted>", "[Request interrupted by user"}

// follow notes m as something the agent heard, said or did.
func (a *Activity) follow(m *protocol.ChatMessage) {
	at := a.tail.Updated
	if ms := m.GetAt(); ms != 0 {
		at = time.UnixMilli(ms)
	}
	switch {
	case m.GetRole() == "user":
		if text := Fold(m.GetText()); !slices.ContainsFunc(interruptions, func(p string) bool { return strings.HasPrefix(text, p) }) {
			a.heard = append(a.heard, Prompt{Text: text, At: at})
			a.heard = a.heard[max(0, len(a.heard)-heardMax):]
		}
	case (m.GetRole() == "assistant" || m.GetRole() == "tool" && !m.GetOutput()) && at.After(a.acted):
		a.acted = at
	}
}

// resultKept is as much of a task's result as is kept for the whole
// conversation. A scan reads one only for the child it names, which the
// start of a result says; a child's closing report can run to many
// kilobytes, and every task the conversation ran has one.
const resultKept = 4 << 10

// keptResult is the start of result, copied, so that the rest is released.
func keptResult(result string) string {
	if len(result) <= resultKept {
		return result
	}
	return strings.Clone(result[:resultKept])
}
