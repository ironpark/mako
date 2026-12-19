package claude

import (
	"cmp"
	"slices"
	"strings"

	"github.com/ironpark/ggrep/regexp"
	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// Claude Code writes more than the user typed into a user's turn, each
// part in its own tag: a slash command as its name and arguments, what a
// local command printed, a background task's notice, notes for the model.
// The chat shows them as the user saw them: the command as typed, the
// output and the notice as rows of their own, and the notes not at all.

// hidden are the tags whose content is for the model alone.
var hidden = []string{"system-reminder", "local-command-caveat"}

// midTurn opens the reminder that carries a message the user sent while
// the agent worked, and midTurnEnd the explanation after the message.
const (
	midTurn    = "The user sent a new message while you were working:\n"
	midTurnEnd = "\n\nThis is how Claude Code surfaces"
)

// pluginTurn and midTurnPlugin open the envelope Claude Code wraps around a
// prompt submitted by a plugin (such as mako-live) between turns or mid-turn.
var (
	pluginTurn    = regexp.MustCompile(`^The [^\n]+ plugin sent a message:\n`)
	midTurnPlugin = regexp.MustCompile(`^The [^\n]+ plugin sent a message while you were working:\n`)
)

// pasted matches the tags Claude Code wraps pasted text in.
var pasted = regexp.MustCompile(`</?pasted_content[^>]*>`)

// unwrapPluginPrompt strips Claude Code's "The <name> plugin sent a message:"
// (or mid-turn "...sent a message while you were working:") envelope and its
// trailing "This is how Claude Code surfaces..." note.
func unwrapPluginPrompt(s string) (string, bool) {
	loc := pluginTurn.FindStringIndex(s)
	if loc == nil {
		loc = midTurnPlugin.FindStringIndex(s)
	}
	if loc == nil {
		return "", false
	}
	body := s[loc[1]:]
	end := strings.LastIndex(body, midTurnEnd)
	if end < 0 {
		return "", false
	}
	return strings.TrimSpace(body[:end]), true
}

func normalizeSteered(s string) string {
	return strings.TrimSpace(pasted.ReplaceAllString(s, ""))
}

// extractMidTurnReminder returns the normalized user/plugin message inside a
// single <system-reminder> body, if it carries a mid-turn prompt.
func extractMidTurnReminder(body string) (string, bool) {
	trimmed := strings.TrimSpace(body)
	var text string
	var matched bool
	if rest, ok := strings.CutPrefix(trimmed, midTurn); ok {
		text, matched = rest, true
	} else if loc := midTurnPlugin.FindStringIndex(trimmed); loc != nil {
		text, matched = trimmed[loc[1]:], true
	}
	if !matched {
		return "", false
	}
	if end := strings.LastIndex(text, midTurnEnd); end >= 0 {
		text = text[:end]
	}
	text = normalizeSteered(text)
	if text == "" {
		return "", false
	}
	return text, true
}

func hasMidTurnReminder(s string) bool {
	for {
		_, rest, ok := strings.Cut(s, "<system-reminder>")
		if !ok {
			return false
		}
		body, after, _ := strings.Cut(rest, "</system-reminder>")
		if _, ok := extractMidTurnReminder(body); ok {
			return true
		}
		s = after
	}
}

// inner is the content of s's first <name> tag, trimmed.
func inner(s, name string) (string, bool) {
	_, rest, ok := strings.Cut(s, "<"+name+">")
	if !ok {
		return "", false
	}
	body, _, _ := strings.Cut(rest, "</"+name+">")
	return strings.TrimSpace(body), true
}

// steered pairs the two records a message sent mid-turn may leave: the
// reminder Claude Code hands the agent it in, kept with a tool's result or
// a turn, and the queued command it logs of it. The message shows once,
// from whichever is read first. Unpaired are those read of one record and
// not yet of the other, within the same turn.
type steered struct{ unpaired []steer }

type steer struct {
	text   string
	queued bool
	msg    *protocol.ChatMessage
}

// steeredKept is how many unpaired messages steered keeps.
const steeredKept = 16

func (s *steered) reset() {
	s.unpaired = s.unpaired[:0]
}

// first reports whether text, sent mid-turn and read of a queued command
// or else of a reminder, has not been read of the other record already.
// When a later queued command pairs with an earlier reminder row, it upgrades
// that row's Id to sourceUUID so rewind targets the steered turn accurately.
func (s *steered) first(text string, queued bool, sourceUUID string, msg *protocol.ChatMessage) bool {
	key := normalizeSteered(text)
	if key == "" {
		return true
	}
	if i := slices.IndexFunc(s.unpaired, func(e steer) bool { return e.text == key && e.queued == !queued }); i >= 0 {
		if queued && sourceUUID != "" && s.unpaired[i].msg != nil {
			s.unpaired[i].msg.Id = sourceUUID
		}
		s.unpaired = slices.Delete(s.unpaired, i, i+1)
		return false
	}
	var ref *protocol.ChatMessage
	if !queued {
		ref = msg
	}
	s.unpaired = append(s.unpaired, steer{text: key, queued: queued, msg: ref})
	if len(s.unpaired) > steeredKept {
		s.unpaired = slices.Delete(s.unpaired, 0, 1)
	}
	return true
}

// midTurnMessages are the messages the user or a plugin sent while the agent
// worked, which Claude Code hands it in reminders, those of them steered
// has not read of a queued command.
func midTurnMessages(s string, steered *steered, queued bool, sourceUUID string) []*protocol.ChatMessage {
	var out []*protocol.ChatMessage
	for {
		_, rest, ok := strings.Cut(s, "<system-reminder>")
		if !ok {
			return out
		}
		body, after, _ := strings.Cut(rest, "</system-reminder>")
		if text, ok := extractMidTurnReminder(body); ok {
			msg := &protocol.ChatMessage{Role: "user", Text: text}
			if steered.first(text, queued, sourceUUID, msg) {
				out = append(out, msg)
			}
		}
		s = after
	}
}

// unwrap turns the tagged parts of the messages read from a record into
// what the user saw. command is the last slash command typed, whose output
// a later record holds; steered, the messages sent mid-turn read so far.
func unwrap(messages []*protocol.ChatMessage, command *string, pluginText string, steered *steered, queued bool, sourceUUID string) []*protocol.ChatMessage {
	var out []*protocol.ChatMessage
	for _, m := range messages {
		switch m.GetRole() {
		case "user":
			out = append(out, userTurn(m, command, pluginText, steered, queued, sourceUUID)...)
		case "tool":
			out = append(out, m)
			if m.GetOutput() {
				out = append(out, midTurnMessages(m.GetText(), steered, false, "")...)
			}
		default:
			out = append(out, m)
		}
	}
	return out
}

// userTurn is a user's turn as the user saw it.
func userTurn(m *protocol.ChatMessage, command *string, pluginText string, steered *steered, queued bool, sourceUUID string) []*protocol.ChatMessage {
	text, images := m.GetText(), m.GetImages()
	var out []*protocol.ChatMessage
	if !queued {
		out = midTurnMessages(text, steered, false, "")
	}
	text = agent.DropTags(text, hidden...)
	text = normalizeSteered(text)
	if pluginTurn.MatchString(text) || midTurnPlugin.MatchString(text) {
		if pluginText != "" {
			text = strings.TrimSpace(pluginText)
		} else if unwrapped, ok := unwrapPluginPrompt(text); ok {
			text = unwrapped
		}
	}
	// A turn is a command, its output or a notice only when it opens with
	// the tag: the same tags pasted into a message are the message.
	leads := func(names ...string) bool {
		for _, n := range names {
			if strings.HasPrefix(text, "<"+n+">") {
				return true
			}
		}
		return false
	}
	user := func(s string) *protocol.ChatMessage {
		return &protocol.ChatMessage{Role: "user", Text: s, Images: images}
	}
	appendUser := func(s string) []*protocol.ChatMessage {
		if queued && s != "" && !steered.first(s, true, sourceUUID, nil) {
			return out
		}
		return append(out, user(s))
	}
	output := func(tool, kind, s string, failed bool) *protocol.ChatMessage {
		s = strings.TrimSpace(agent.StripANSI(s))
		return &protocol.ChatMessage{Role: "tool", Tool: tool, Kind: kind, Detail: agent.OneLine(s, 120), Text: s, Output: true, Error: failed}
	}
	if name, ok := inner(text, "command-name"); ok && leads("command-name", "command-message") {
		if !strings.HasPrefix(name, "/") {
			name = "/" + name
		}
		*command = name
		if args, _ := inner(text, "command-args"); args != "" {
			name += " " + args
		}
		return appendUser(name)
	}
	if leads("local-command-stdout", "local-command-stderr") {
		stdout, _ := inner(text, "local-command-stdout")
		stderr, _ := inner(text, "local-command-stderr")
		return append(out, output(cmp.Or(*command, "Command"), protocol.ToolCommand, strings.TrimSpace(stdout+"\n"+stderr), stderr != ""))
	}
	if cmd, ok := inner(text, "bash-input"); ok && leads("bash-input") {
		*command = "Bash"
		return appendUser("! " + cmd)
	}
	if leads("bash-stdout", "bash-stderr") {
		stdout, _ := inner(text, "bash-stdout")
		stderr, _ := inner(text, "bash-stderr")
		return append(out, output("Bash", protocol.ToolShell, strings.TrimSpace(stdout+"\n"+stderr), stderr != ""))
	}
	if body, ok := inner(text, "task-notification"); ok && leads("task-notification") {
		summary, _ := inner(body, "summary")
		result, _ := inner(body, "result")
		status, _ := inner(body, "status")
		m := output("Task", protocol.ToolTask, cmp.Or(result, summary), status == "failed" || status == "killed")
		m.Detail = cmp.Or(summary, m.GetDetail())
		return append(out, m)
	}
	if text != "" || len(images) > 0 {
		return appendUser(text)
	}
	return out
}
