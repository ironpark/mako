package claude

import (
	"bytes"
	"cmp"
	"encoding/json"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// Claude logs a conversation in its project's folder, a record a message,
// <root>/projects/<project>/<id>.jsonl.
var place = agent.Place{RootEnv: "CLAUDE_CONFIG_DIR", HomeDir: ".claude", Dirs: []string{"projects", "*"}}

func (*Agent) Place() agent.Place { return place }

func (*Agent) LogName(id string) string { return id + ".jsonl" }

type record struct {
	Type      string    `json:"type"`
	Cwd       string    `json:"cwd"`
	SessionID string    `json:"sessionId"`
	Sidechain bool      `json:"isSidechain"`
	Timestamp time.Time `json:"timestamp"`
	// Meta is a turn Claude Code adds for the model, such as the prompt a
	// slash command expands to; Summary is the summary a compaction leaves.
	Meta         bool            `json:"isMeta"`
	Summary      bool            `json:"isCompactSummary"`
	UUID         string          `json:"uuid"`
	Message      json.RawMessage `json:"message"`
	PluginPrompt *pluginPrompt   `json:"pluginPrompt"`
	Attachment   *queued         `json:"attachment"`
}

// queued is an attachment record; of type "queued_command", a prompt that
// came in while Claude worked and that it read in the same turn: a message
// the user sent, or a background task's notice. Claude Code logs it so
// alone, never as a user turn. SourceUUID names the message as it was
// typed, and a rewind finds it by that.
type queued struct {
	Type       string          `json:"type"`
	Prompt     json.RawMessage `json:"prompt"`
	SourceUUID string          `json:"source_uuid"`
	Meta       bool            `json:"isMeta"`
}

// message is the queued prompt as a user's message, or nil when the record
// holds none or one for the model alone.
func (q *queued) message() json.RawMessage {
	if q == nil || q.Type != "queued_command" || q.Meta || len(q.Prompt) == 0 {
		return nil
	}
	msg, _ := json.Marshal(struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	}{"user", q.Prompt})
	return msg
}

// QueuedPrompt is the message a queue-operation record adds to the queue, as
// it reads once Claude comes to it. A background task's notice is none.
func (a *Agent) QueuedPrompt(line []byte) (string, time.Time) {
	if !bytes.Contains(line, []byte(`"queue-operation"`)) {
		return "", time.Time{}
	}
	var r struct {
		record
		Operation string          `json:"operation"`
		Content   json.RawMessage `json:"content"`
	}
	if json.Unmarshal(line, &r) != nil || r.Type != "queue-operation" || r.Operation != "enqueue" || r.Sidechain {
		return "", time.Time{}
	}
	taken, _ := json.Marshal(record{Type: "attachment", Attachment: &queued{Type: "queued_command", Prompt: r.Content}})
	for _, m := range a.NewDecoder().Line(taken) {
		if m.GetRole() == "user" {
			return m.GetText(), r.Timestamp
		}
	}
	return "", time.Time{}
}

// pluginPrompt is the unwrapped prompt Claude Code attaches alongside a
// plugin-submitted turn whose message text is wrapped in
// "The <name> plugin sent a message: ...".
type pluginPrompt struct {
	Name string `json:"name"`
	Text string `json:"text"`
}

// Identity is the first record of the session's own, not a subagent's.
func (*Agent) Identity(line []byte) (string, string, time.Time, bool) {
	var r record
	if json.Unmarshal(line, &r) != nil || r.Sidechain || r.Cwd == "" || r.SessionID == "" {
		return "", "", time.Time{}, false
	}
	return r.SessionID, r.Cwd, r.Timestamp, true
}

func (a *Agent) NewDecoder() agent.Decoder { return &decoder{tools: a} }

// NewAgentDecoder reads a subagent's log, its sidechain.
func (a *Agent) NewAgentDecoder() agent.Decoder {
	return &decoder{tools: a, sidechain: true}
}

// decoder reads Claude's records. A record may be written again, as a
// resumed conversation copies its history, so each is read once.
type decoder struct {
	tools   agent.Tools
	seen    agent.Seen
	command string // the last slash command typed, whose output follows it
	// sidechain reads a subagent's log, whose records are all sidechains,
	// in place of the session's, which leaves those out.
	sidechain bool
	// last is the latest message read, a summary aside: a command
	// written again after it is not shown twice.
	last *protocol.ChatMessage
	// steered pairs the two records a message sent mid-turn may leave.
	steered steered
	// at is the time of the record read last.
	at time.Time
}

// Line reads a line of the log, each message stamped with its record's
// time.
func (d *decoder) Line(line []byte) []*protocol.ChatMessage {
	d.at = time.Time{}
	return agent.Stamp(d.decode(line), d.at)
}

func (d *decoder) decode(line []byte) []*protocol.ChatMessage {
	if !bytes.Contains(line, []byte(`"user"`)) && !bytes.Contains(line, []byte(`"assistant"`)) && !bytes.Contains(line, []byte(`"attachment"`)) {
		return nil
	}
	var r record
	if agent.DecodeOutput(line, &r) != nil || r.Sidechain != d.sidechain || r.Meta {
		return nil
	}
	d.at = r.Timestamp
	message, id, sourceUUID := r.Message, r.UUID, ""
	switch r.Type {
	case "user", "assistant":
	case "attachment":
		if message = r.Attachment.message(); message == nil {
			return nil
		}
		sourceUUID = r.Attachment.SourceUUID
		id = cmp.Or(sourceUUID, r.UUID)
	default:
		return nil
	}
	if r.UUID != "" && !d.seen.Add(r.UUID) {
		return nil
	}
	if sourceUUID != "" && sourceUUID != r.UUID && !d.seen.Add(sourceUUID) {
		return nil
	}
	parsed := agent.ParseMessage(message, d.tools)
	if r.Summary {
		for i, m := range parsed {
			parsed[i] = agent.Summary(m.GetText())
		}
		return parsed
	}
	pluginText := ""
	if r.Type != "assistant" && r.PluginPrompt != nil {
		pluginText = r.PluginPrompt.Text
	}
	var hasToolOutput, hasReminder bool
	if r.Type == "user" {
		for _, m := range parsed {
			if m.GetRole() == "tool" && m.GetOutput() {
				hasToolOutput = true
			}
			if hasMidTurnReminder(m.GetText()) {
				hasReminder = true
			}
		}
	}
	out := parsed[:0]
	for _, m := range unwrap(parsed, &d.command, pluginText, &d.steered, r.Type == "attachment", sourceUUID) {
		if r.Type != "attachment" && d.retyped(m) {
			continue
		}
		if r.Type != "assistant" && id != "" && m.GetId() == "" {
			m.Id = id
		}
		d.last = m
		out = append(out, m)
	}
	if r.Type == "user" && !hasToolOutput && !hasReminder {
		for _, m := range out {
			if m.GetRole() == "user" {
				d.steered.reset()
				break
			}
		}
	}
	return out
}

// retyped reports whether m is a slash command just read as typed: Claude
// Code writes /compact down as the user typed it, then again as a command
// after the summary, or after the error that ended it.
func (d *decoder) retyped(m *protocol.ChatMessage) bool {
	return m.GetRole() == "user" && strings.HasPrefix(m.GetText(), "/") &&
		d.last.GetRole() == "user" && d.last.GetText() == m.GetText()
}

func (*Agent) NewUsage() agent.Usage { return &usage{} }

// usage counts the tokens of Claude's replies. A reply written in several
// records repeats its usage in each, so each counts once.
type usage struct{ seen agent.Seen }

func (u *usage) Count(line []byte, total *protocol.Usage) {
	if !bytes.Contains(line, []byte(`"usage"`)) && !bytes.Contains(line, []byte(`"permissionMode"`)) {
		return
	}
	var r struct {
		Type       string `json:"type"`
		Sidechain  bool   `json:"isSidechain"`
		Effort     string `json:"effort"`
		Permission string `json:"permissionMode"`
		Message    struct {
			ID    string `json:"id"`
			Model string `json:"model"`
			Usage *struct {
				Input         int64  `json:"input_tokens"`
				CacheCreation int64  `json:"cache_creation_input_tokens"`
				CacheRead     int64  `json:"cache_read_input_tokens"`
				Output        int64  `json:"output_tokens"`
				Speed         string `json:"speed"`
			} `json:"usage"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &r) != nil {
		return
	}
	// A prompt says what the agent may do unasked, as the user last set it.
	if r.Type == "user" && !r.Sidechain && r.Permission != "" {
		total.PermissionMode = r.Permission
	}
	if r.Type != "assistant" || r.Message.Usage == nil {
		return
	}
	if !r.Sidechain {
		// "<synthetic>" stands for a reply Claude Code wrote itself.
		if m := r.Message.Model; m != "" && !strings.HasPrefix(m, "<") {
			total.Model = m
		}
		if r.Effort != "" {
			total.Effort = r.Effort
		}
		if s := strings.TrimSpace(r.Message.Usage.Speed); s != "" {
			total.FastMode = new(strings.EqualFold(s, "fast"))
		}
	}
	if r.Message.ID != "" && !u.seen.Add(r.Message.ID) {
		return
	}
	t := r.Message.Usage
	total.Input += t.Input + t.CacheCreation
	total.CachedInput += t.CacheRead
	total.Output += t.Output
	if !r.Sidechain {
		total.Context = t.Input + t.CacheCreation + t.CacheRead
	}
}
