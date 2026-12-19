package agent

import (
	"github.com/ironpark/gostty/input"

	"github.com/ironpark/mako/internal/agent/detect"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// Screen is an agent whose state shows on its screen: its rules read the
// dialogs it asks in, which no hook may tell of, and the prompt it waits
// at once a turn ended unreported.
type Screen interface{ ScreenRules() *detect.Rules }

// ScreenLive is an agent whose in-flight assistant reply, idle baseline, turn
// count, and live spinner/activity labels can be extracted from its terminal
// screen while it works, before its transcript log writes the completed step.
type ScreenLive interface {
	// ExtractLive returns the currently streaming assistant text from screen,
	// excluding chrome, tool boxes, and text already recorded as lastLogged.
	// It returns "" when no new assistant text is streaming.
	ExtractLive(screen, lastLogged string) string
	// ExtractBaseline extracts the last completed assistant text visible on an
	// idle screen so the poller can suppress stale pre-turn screen contents
	// during the brief window before the TUI redraws a new turn.
	ExtractBaseline(screen string) string
	// ExtractTurn reports the count of rendered user prompt turns and the
	// latest prompt's text on screen, or (-1, "") when turn counting is
	// unsupported.
	ExtractTurn(screen string) (turns int, prompt string)
	// ExtractStatus extracts the agent's current live activity label (e.g.
	// "Reading file…", "Thinking…") shown next to its working spinner.
	ExtractStatus(screen string) string
	// ExtractActivity extracts active background Swarm/Agent status rows shown
	// in the agent's terminal chrome even while the main prompt is idle.
	ExtractActivity(screen string) string
	// ForPrompt returns a prompt-anchored ScreenLive extractor while prompt (as
	// logged in the transcript) is the user's latest, or nil when prompt
	// anchoring is not used by this driver. answered says the prompt was
	// answered before the turn on screen began.
	ForPrompt(prompt string, answered bool) ScreenLive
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

// ScreenUsage is an optional capability for agents whose prompt screen shows
// live permission mode, model, or reasoning effort (such as agy's footer or
// Claude Code's prompt box), so changes made directly in the terminal reflect
// in Mako's chat UI immediately.
type ScreenUsage interface {
	ScreenUsage(screen string) *protocol.Usage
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

// KeyedAnswers is an agent whose question tool asks in a dialog in its
// terminal, which no hook holds: Asking reports whether the screen shows
// the dialog, and AnswerKeys is what is typed there to answer questions
// with answers, a step at a time.
type KeyedAnswers interface {
	Asking(screen string) bool
	AnswerKeys(questions []*protocol.Question, answers []*protocol.QuestionAnswer) []Keystroke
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
