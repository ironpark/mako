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
type echo struct{ uuid, text string }

// record is what is read of a line of Claude Code's log.
type record struct {
	Type      string `json:"type"`
	UUID      string `json:"uuid"`
	Meta      bool   `json:"isMeta"`
	Sidechain bool   `json:"isSidechain"`
	Message   struct {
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

// openChatLog opens conversation id's log in dir, reading what it has.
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
	for _, r := range records(b) {
		if r.UUID != "" {
			l.seen[r.UUID] = true
		}
		switch {
		case r.Type == settledType:
			l.settle(r.Echo)
		case r.Echo != "":
			l.waiting = append(l.waiting, echo{r.UUID, r.text()})
		}
	}
	return l, nil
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
	err := l.write(map[string]any{"type": "user", "uuid": uuid, "makoEcho": uuid,
		"message": map[string]any{"role": "user", "content": text}})
	if err == nil {
		l.waiting = append(l.waiting, echo{uuid, text})
	}
	return uuid, err
}

// answered ends the wait for a copy of the message uuid, as when it was not
// sent after all.
func (l *chatLog) answered(uuid string) error {
	l.settle(uuid)
	return l.write(map[string]any{"type": settledType, "makoEcho": uuid})
}

// say writes text down as said by the agent.
func (l *chatLog) say(text string) error {
	return l.write(map[string]any{"type": "assistant", "uuid": newUUID(),
		"message": map[string]any{"role": "assistant", "model": synthetic, "stop_reason": "end_turn",
			"content": []any{map[string]any{"type": "text", "text": text}}}})
}

func (l *chatLog) write(rec map[string]any) error {
	rec["timestamp"] = time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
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
// session's, and returns how many records that is.
func (l *chatLog) add(conversation []record) (int, error) {
	var out []byte
	var added []string
	for _, r := range conversation {
		if l.seen[r.UUID] {
			continue
		}
		rec := map[string]any{}
		if r.Type != "assistant" {
			if e, ok := l.echoOf(r.text()); ok {
				l.settle(e)
				rec["type"], rec["uuid"], rec["makoEcho"] = settledType, r.UUID, e
			}
		}
		if len(rec) == 0 {
			d := json.NewDecoder(bytes.NewReader(r.raw))
			d.UseNumber()
			if d.Decode(&rec) != nil {
				continue
			}
			if m, ok := rec["message"].(map[string]any); ok && r.Type == "user" && strings.HasPrefix(r.text(), contextStart) {
				m["content"] = withoutContext(r.text())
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
	for _, uuid := range added {
		l.seen[uuid] = true
	}
	return len(added), nil
}

// echoOf is the message waiting that text is the copy of.
func (l *chatLog) echoOf(text string) (string, bool) {
	text = strings.TrimSpace(withoutContext(text))
	for _, e := range l.waiting {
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
		case r.Type == "user" && !bytes.Contains(r.Message.Content, []byte(notInCopy)),
			r.Type == "assistant" && !(r.Message.Model == synthetic && bytes.Contains(r.Message.Content, []byte(noReply))),
			r.Type == "attachment" && r.Attachment.Type == "queued_command":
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
