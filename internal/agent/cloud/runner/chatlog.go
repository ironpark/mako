package runner

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// chatLog is the conversation as mako's chat reads it: Claude Code's own log
// format, a JSON record a line, under the ID mako gave the session. What the
// user sends is written as it is sent, and the rest as copies of the cloud
// session bring it. It only grows, so what a compaction drops from later
// copies stays.
type chatLog struct {
	path, id, project string
	seen              map[string]bool // the records written, or left out, by UUID
	waiting           []echo          // sent, and in no copy yet
}

// echo is a message written down as it was sent.
type echo struct {
	uuid, text string
	at         time.Time
}

// record is what is read of a line of Claude Code's log.
type record struct {
	Type      string `json:"type"`
	UUID      string `json:"uuid"`
	Timestamp string `json:"timestamp"`
	Meta      bool   `json:"isMeta"`
	Sidechain bool   `json:"isSidechain"`
	// PermissionMode is, on a message of the user's, the mode it was sent in.
	PermissionMode string `json:"permissionMode"`
	Message        struct {
		Model      string          `json:"model"`
		StopReason string          `json:"stop_reason"`
		Content    json.RawMessage `json:"content"`
	} `json:"message"`
	Attachment struct {
		Type   string          `json:"type"`
		Prompt json.RawMessage `json:"prompt"`
	} `json:"attachment"`
	// Echo is this log's own: on a message of the user's, that it was
	// written as it was sent; on a settledType line, which such message the
	// record UUID, left out, is.
	Echo string `json:"makoEcho"`

	raw []byte
}

// settledType is the lines that say an echo waits for no copy any more. The
// chat's reader knows no such type and skips them.
const settledType = "mako-settled"

// synthetic is the model Claude Code names on a reply it wrote itself.
const synthetic = "<synthetic>"

// openChatLog opens conversation id's log in dir, reading what it has and
// repairing any torn trailing line so future appends stay valid JSONL.
func openChatLog(dir, id, project string) (*chatLog, error) {
	l := &chatLog{id: id, project: project, seen: map[string]bool{}}
	if dir == "" || !validSession.MatchString(id) {
		return l, nil
	}
	l.path = filepath.Join(dir, id+".jsonl")
	b, err := os.ReadFile(l.path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if len(b) > 0 && b[len(b)-1] != '\n' {
		lastNL := bytes.LastIndexByte(b, '\n')
		tail := b[lastNL+1:]
		if json.Valid(tail) {
			if err := l.append([]byte{'\n'}); err != nil {
				return nil, err
			}
			b = append(b, '\n')
		} else {
			keep := int64(lastNL + 1)
			if err := os.Truncate(l.path, keep); err != nil {
				return nil, err
			}
			b = b[:keep]
		}
	}
	now := time.Now()
	for _, r := range records(b) {
		if r.UUID != "" {
			l.seen[r.UUID] = true
		}
		switch {
		case r.Type == settledType:
			l.settle(r.Echo)
		case r.Echo != "":
			at := parseTimestamp(r.Timestamp, now)
			l.waiting = append(l.waiting, echo{uuid: r.UUID, text: r.text(), at: at})
		}
	}
	return l, nil
}

func parseTimestamp(s string, fallback time.Time) time.Time {
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t
	}
	return fallback
}

// latestWaitingAt returns the newest send timestamp among pending echoes.
func (l *chatLog) latestWaitingAt() time.Time {
	var latest time.Time
	for _, e := range l.waiting {
		if e.at.After(latest) {
			latest = e.at
		}
	}
	return latest
}

// on reports whether there is a log to keep.
func (l *chatLog) on() bool { return l.path != "" }

func (l *chatLog) settle(uuid string) {
	for i, e := range l.waiting {
		if e.uuid == uuid {
			l.waiting = append(l.waiting[:i:i], l.waiting[i+1:]...)
			return
		}
	}
}

// sent writes text down as the user's, just sent, and returns its UUID.
func (l *chatLog) sent(text string) (string, error) {
	uuid := newUUID()
	now := time.Now()
	err := l.writeAt(now, map[string]any{"type": "user", "uuid": uuid, "makoEcho": uuid,
		"message": map[string]any{"role": "user", "content": text}})
	if err == nil {
		l.waiting = append(l.waiting, echo{uuid: uuid, text: text, at: now})
	}
	return uuid, err
}

// touch refreshes the send timestamp of waiting echo uuid once the cloud
// accepts the message.
func (l *chatLog) touch(uuid string, at time.Time) {
	for i := range l.waiting {
		if l.waiting[i].uuid == uuid {
			l.waiting[i].at = at
			return
		}
	}
}

// answered ends the wait for a copy of the message uuid, as when it was not
// sent after all. The in-memory waiting list is updated only after the disk
// append succeeds.
func (l *chatLog) answered(uuid string) error {
	if err := l.write(map[string]any{"type": settledType, "makoEcho": uuid}); err != nil {
		return err
	}
	l.settle(uuid)
	return nil
}

// say writes text down as said by the agent.
func (l *chatLog) say(text string) error {
	return l.write(map[string]any{"type": "assistant", "uuid": newUUID(),
		"message": map[string]any{"role": "assistant", "model": synthetic, "stop_reason": "end_turn",
			"content": []any{map[string]any{"type": "text", "text": text}}}})
}

func (l *chatLog) write(rec map[string]any) error {
	return l.writeAt(time.Now(), rec)
}

func (l *chatLog) writeAt(at time.Time, rec map[string]any) error {
	rec["timestamp"] = at.UTC().Format("2006-01-02T15:04:05.000Z")
	line, err := l.line(rec)
	if err != nil {
		return err
	}
	return l.append(line)
}

// line is rec as a line of this conversation.
func (l *chatLog) line(rec map[string]any) ([]byte, error) {
	rec["sessionId"], rec["cwd"] = l.id, l.project
	b, err := json.Marshal(rec)
	return append(b, '\n'), err
}

func (l *chatLog) append(b []byte) error {
	if !l.on() || len(b) == 0 {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(l.path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(l.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	return errors.Join(err, f.Close())
}

// add writes down what is new in conversation, a copy of the cloud
// session's, and returns how many records that is. In-memory seen/waiting
// state is updated only after the disk append succeeds.
func (l *chatLog) add(conversation []record) (int, error) {
	var out []byte
	var added []string
	var settled []string
	batchSeen := map[string]bool{}
	matchedEcho := map[string]bool{}
	alone := progressCalls(conversation)
	for _, r := range conversation {
		if l.seen[r.UUID] || batchSeen[r.UUID] {
			continue
		}
		batchSeen[r.UUID] = true
		rec := map[string]any{}
		if r.Type != "assistant" {
			if e, ok := l.echoOfUnmatched(r.text(), matchedEcho); ok {
				matchedEcho[e] = true
				settled = append(settled, e)
				rec["type"], rec["uuid"], rec["makoEcho"] = settledType, r.UUID, e
			}
		}
		if len(rec) == 0 {
			d := json.NewDecoder(bytes.NewReader(r.raw))
			d.UseNumber()
			if d.Decode(&rec) != nil {
				continue
			}
			message, _ := rec["message"].(map[string]any)
			switch {
			case r.queuedCommand():
				attachment, _ := rec["attachment"].(map[string]any)
				stripContext(attachment, "prompt")
			case r.Type == "user":
				stripContext(message, "content")
				fallthrough
			case r.Type == "assistant":
				if content, ok := message["content"]; ok {
					message["content"] = hideProgress(content, alone)
				}
			}
		}
		line, err := l.line(rec)
		if err != nil {
			return 0, err
		}
		out, added = append(out, line...), append(added, r.UUID)
	}
	if err := l.append(out); err != nil {
		return 0, err
	}
	for _, e := range settled {
		l.settle(e)
	}
	for _, uuid := range added {
		l.seen[uuid] = true
	}
	return len(added), nil
}

func (r *record) queuedCommand() bool {
	return r.Type == "attachment" && r.Attachment.Type == "queued_command"
}

// Only the first text block carries the prefix. Keep images and other blocks intact.
func stripContext(message map[string]any, key string) {
	switch content := message[key].(type) {
	case string:
		message[key] = withoutContext(content)
	case []any:
		for _, item := range content {
			block, _ := item.(map[string]any)
			if text, ok := block["text"].(string); ok && block["type"] == "text" {
				block["text"] = withoutContext(text)
				return
			}
		}
	}
}

// echoOfUnmatched is the first message waiting (not already matched in this
// batch) that text is the copy of.
func (l *chatLog) echoOfUnmatched(text string, matched map[string]bool) (string, bool) {
	if len(l.waiting) == 0 {
		return "", false
	}
	// Prefer a literal echo even if the user pasted the exact instruction.
	for _, e := range l.waiting {
		if !matched[e.uuid] && e.text == text {
			return e.uuid, true
		}
	}
	text = strings.TrimSpace(withoutContext(text))
	for _, e := range l.waiting {
		if matched[e.uuid] {
			continue
		}
		if strings.TrimSpace(e.text) == text {
			return e.uuid, true
		}
	}
	return "", false
}

// text is what a message of the user's says.
func (r *record) text() string {
	content := r.Message.Content
	if r.Type == "attachment" {
		content = r.Attachment.Prompt
	}
	var s string
	if json.Unmarshal(content, &s) == nil {
		return s
	}
	var blocks []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	_ = json.Unmarshal(content, &blocks)
	var parts []string
	for _, b := range blocks {
		if b.Type == "text" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// tool is the tool a message of Claude's calls last, "" for none.
func (r *record) tool() string {
	var blocks []struct{ Type, Name string }
	_ = json.Unmarshal(r.Message.Content, &blocks)
	for i := len(blocks) - 1; i >= 0; i-- {
		if blocks[i].Type == "tool_use" {
			return blocks[i].Name
		}
	}
	return ""
}

// records reads a log's lines, leaving out those that are none.
func records(log []byte) []record {
	var out []record
	s := bufio.NewScanner(bytes.NewReader(log))
	s.Buffer(nil, len(log)+1)
	for s.Scan() {
		r := record{raw: bytes.Clone(s.Bytes())}
		if json.Unmarshal(r.raw, &r) == nil {
			out = append(out, r)
		}
	}
	return out
}

// What Claude Code adds as it copies a session to another machine: a note
// that opens what is local to the copy, and before it, when the cloud was
// at work, stand-ins for the results it waited on and for its reply.
const (
	copiedHere  = "This session is being continued from another machine."
	notInCopy   = "[Tool call result not in this copy:"
	noReply     = "No response requested."
	interrupted = "[Request interrupted by user"
)

// isPlaceholderToolResult reports whether a user record carries Claude Code's
// synthetic tool_result stand-in for an in-flight tool call.
func isPlaceholderToolResult(content json.RawMessage) bool {
	var blocks []struct {
		Type    string          `json:"type"`
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(content, &blocks) != nil {
		return false
	}
	for _, b := range blocks {
		if b.Type != "tool_result" {
			continue
		}
		var s string
		if json.Unmarshal(b.Content, &s) == nil && strings.HasPrefix(s, notInCopy) {
			return true
		}
		var inner []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(b.Content, &inner) == nil {
			for _, part := range inner {
				if part.Type == "text" && strings.HasPrefix(part.Text, notInCopy) {
					return true
				}
			}
		}
	}
	return false
}

// conversationOf is the cloud session's own messages in a copy of it.
func conversationOf(copied []record) []record {
	for i := len(copied) - 1; i >= 0; i-- {
		if r := &copied[i]; r.Type == "user" && r.Meta && strings.HasPrefix(r.text(), copiedHere) {
			copied = copied[:i]
			break
		}
	}
	var out []record
	for _, r := range copied {
		switch {
		case r.UUID == "" || r.Meta || r.Sidechain:
		case r.Type == "user" && !isPlaceholderToolResult(r.Message.Content),
			r.Type == "assistant" && !(r.Message.Model == synthetic && bytes.Contains(r.Message.Content, []byte(noReply))),
			r.queuedCommand():
			out = append(out, r)
		}
	}
	return out
}

// turn is where the cloud session is.
type turn int

const (
	turnWorking turn = iota
	turnDone
	turnAsking // it waits for an answer on its page
)

// turnOf tells it by the last message.
func turnOf(conversation []record) turn {
	if len(conversation) == 0 {
		return turnWorking
	}
	r := &conversation[len(conversation)-1]
	switch {
	case r.Type != "assistant":
		if strings.HasPrefix(r.text(), interrupted) {
			return turnDone
		}
		return turnWorking
	case r.tool() == "AskUserQuestion" || r.tool() == "ExitPlanMode":
		return turnAsking
	case r.Message.StopReason == "" || r.Message.StopReason == "tool_use" || r.Message.StopReason == "pause_turn":
		return turnWorking
	}
	return turnDone
}

func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}
