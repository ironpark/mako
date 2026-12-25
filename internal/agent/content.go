package agent

import (
	"bytes"
	"cmp"
	"encoding/json"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/sys/textutil"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// The shapes of messages agents log: what a driver's decoder makes into the
// chat's messages.

// ParseMessage reads a message as the Messages API and the Responses API
// write them: prose, tool calls and their results, each call as tools
// reads it.
func ParseMessage(raw json.RawMessage, tools Tools) []*protocol.ChatMessage {
	var m struct {
		Type      string          `json:"type"`
		Role      string          `json:"role"`
		Name      string          `json:"name"`
		Arguments string          `json:"arguments"`
		Input     json.RawMessage `json:"input"`
		CallID    string          `json:"call_id"`
		ID        string          `json:"id"`
		Output    json.RawMessage `json:"output"`
		Content   json.RawMessage `json:"content"`
		Success   *bool           `json:"success"`
	}
	if json.Unmarshal(raw, &m) != nil {
		return nil
	}
	switch m.Type {
	case "function_call", "custom_tool_call":
		input := m.Input
		if len(input) == 0 {
			input = ArgumentsJSON(m.Arguments)
		}
		return []*protocol.ChatMessage{Call(tools, cmp.Or(m.CallID, m.ID), m.Name, input)}
	case "function_call_output", "custom_tool_call_output":
		return []*protocol.ChatMessage{{
			Role: "tool", Id: m.CallID, Text: ContentText(m.Output), Images: ContentImages(m.Output), Output: true,
			Error: m.Success != nil && !*m.Success,
		}}
	}
	if m.Role != "user" && m.Role != "assistant" {
		return nil
	}
	var blocks []struct {
		Type      string          `json:"type"`
		Text      string          `json:"text"`
		Name      string          `json:"name"`
		ID        string          `json:"id"`
		ToolUseID string          `json:"tool_use_id"`
		IsError   bool            `json:"is_error"`
		Input     json.RawMessage `json:"input"`
		Content   json.RawMessage `json:"content"`
		imageBlock
	}
	if json.Unmarshal(m.Content, &blocks) != nil {
		if text := ContentText(m.Content); strings.TrimSpace(text) != "" {
			return []*protocol.ChatMessage{{Role: m.Role, Text: text}}
		}
		return nil
	}
	var out []*protocol.ChatMessage
	for _, b := range blocks {
		msg := &protocol.ChatMessage{Role: m.Role, Text: b.Text}
		switch b.Type {
		case "text", "input_text", "output_text":
		case "tool_use":
			msg = Call(tools, b.ID, b.Name, b.Input)
		case "tool_result":
			msg = &protocol.ChatMessage{Role: "tool", Id: b.ToolUseID, Text: ContentText(b.Content), Images: ContentImages(b.Content), Output: true, Error: b.IsError}
		case "image", "input_image":
			if path, err := b.keep(); err != nil {
				msg.Text = "[image]"
			} else {
				msg.Images = []string{path}
			}
		default:
			continue
		}
		if strings.TrimSpace(msg.GetText()) == "" && msg.GetTool() == "" && !msg.GetOutput() && len(msg.GetImages()) == 0 {
			continue
		}
		// Tool rows stay apart; prose of one speaker folds together, and
		// the images with it.
		if last := len(out) - 1; last >= 0 && out[last].GetRole() == msg.GetRole() && msg.GetRole() != "tool" {
			switch {
			case out[last].GetText() == "":
				out[last].Text = msg.GetText()
			case msg.GetText() != "":
				out[last].Text += "\n\n" + msg.GetText()
			}
			out[last].Images = append(out[last].Images, msg.GetImages()...)
		} else {
			out = append(out, msg)
		}
	}
	return out
}

// Call is a call of the tool name as tools reads it: its kind, and its
// arguments in the kind's form.
func Call(tools Tools, id, name string, input json.RawMessage) *protocol.ChatMessage {
	if kind, canon, ok := makoCall(name, input); ok {
		return Row(id, name, kind, canon)
	}
	kind, canon := tools.Tool(name, input)
	if canon == nil {
		return ToolCall(id, name, input)
	}
	return Row(id, name, kind, canon)
}

// Row is a call of kind with its arguments already in the kind's form.
func Row(id, name, kind string, canon map[string]any) *protocol.ChatMessage {
	args, _ := json.MarshalIndent(canon, "", "  ")
	msg := &protocol.ChatMessage{Role: "tool", Id: id, Tool: name, Kind: kind, Detail: Detail(kind, canon), Text: string(args)}
	if kind == protocol.ToolQuestion {
		msg.Questions = Questions(canon)
	}
	return msg
}

// Stamp marks msgs as written at t, the time their log's line says,
// leaving any that say a time of their own; a zero t marks none.
func Stamp(msgs []*protocol.ChatMessage, t time.Time) []*protocol.ChatMessage {
	if t.IsZero() {
		return msgs
	}
	for _, m := range msgs {
		if m.GetAt() == 0 {
			m.At = t.UnixMilli()
		}
	}
	return msgs
}

// Summary is the row a compaction leaves, text its summary.
func Summary(text string) *protocol.ChatMessage {
	return &protocol.ChatMessage{Role: "tool", Tool: SummaryTool, Kind: protocol.ToolSummary, Detail: OneLine(text, detailWidth), Text: text, Output: true}
}

// SummaryTool names the row a compaction leaves.
const SummaryTool = "Summary"

// Canon is a call's arguments in the form protocol gives its kind: the
// fields given, without the empty ones.
func Canon(fields map[string]any) map[string]any {
	for k, v := range fields {
		switch v := v.(type) {
		case nil:
			delete(fields, k)
		case string:
			if v == "" {
				delete(fields, k)
			}
		case float64:
			if v == 0 {
				delete(fields, k)
			}
		case []any:
			if len(v) == 0 {
				delete(fields, k)
			}
		}
	}
	return fields
}

// Task is a call that starts an agent, in the form protocol gives the task
// kind.
type Task struct {
	Description string `json:"description"`
	Prompt      string `json:"prompt"`
	Agent       string `json:"agent"`
}

// Question is a question tool's arguments in the question kind's form:
// the first of its questions, read from the first of keys it has, and its
// options' labels; and all of them, as Questions reads them, which
// Questions reads back.
func Question(in map[string]any, keys ...string) map[string]any {
	qs := Questions(in, keys...)
	var all []any
	for _, q := range qs {
		opts := make([]any, len(q.GetOptions()))
		for j, o := range q.GetOptions() {
			opts[j] = map[string]any{"label": o.GetLabel(), "description": o.GetDescription()}
		}
		all = append(all, map[string]any{"question": q.GetQuestion(), "header": q.GetHeader(), "options": opts, "multiSelect": q.GetMultiSelect()})
	}
	var question string
	var options []any
	if len(qs) > 0 {
		question = qs[0].GetQuestion()
		for _, o := range qs[0].GetOptions() {
			options = append(options, o.GetLabel())
		}
	}
	return Canon(map[string]any{"question": question, "options": options, "questions": all})
}

// Questions are those a question tool's arguments ask, under "questions",
// each read from the first of keys it has, "question" when none are given.
// An option is an object with a label, or a string that is its label.
func Questions(in map[string]any, keys ...string) []*protocol.Question {
	if len(keys) == 0 {
		keys = []string{"question"}
	}
	rawQuestions := List(in, "questions")
	if rawQuestions == nil {
		if s, ok := in["questions"].(string); ok {
			_ = json.Unmarshal([]byte(s), &rawQuestions)
		}
	}
	var out []*protocol.Question
	for _, q := range rawQuestions {
		q, _ := q.(map[string]any)
		text := Str(q, keys...)
		if text == "" {
			continue
		}
		question := &protocol.Question{Question: text, Header: Str(q, "header")}
		question.MultiSelect, _ = q["multiSelect"].(bool)
		if multi, ok := q["multi_select"].(bool); ok {
			question.MultiSelect = multi
		}
		if multi, ok := q["is_multi_select"].(bool); ok {
			question.MultiSelect = multi
		}
		for _, o := range List(q, "options") {
			switch o := o.(type) {
			case map[string]any:
				question.Options = append(question.Options, &protocol.QuestionOption{Label: Str(o, "label"), Description: Str(o, "description")})
			case string:
				question.Options = append(question.Options, &protocol.QuestionOption{Label: o})
			}
		}
		out = append(out, question)
	}
	return out
}

// AnswerText is an answer as an agent takes it in words: the labels of the
// options picked, then the user's own words, joined by ", ".
func AnswerText(q *protocol.Question, a *protocol.QuestionAnswer) string {
	var parts []string
	for _, i := range a.GetPicked() {
		if i >= 0 && int(i) < len(q.GetOptions()) {
			parts = append(parts, q.GetOptions()[i].GetLabel())
		}
	}
	if t := strings.TrimSpace(a.GetText()); t != "" {
		parts = append(parts, t)
	}
	return strings.Join(parts, ", ")
}

// Answered reports whether answers answer each of questions.
func Answered(questions []*protocol.Question, answers []*protocol.QuestionAnswer) bool {
	if len(questions) == 0 || len(answers) != len(questions) {
		return false
	}
	for i, q := range questions {
		if AnswerText(q, answers[i]) == "" {
			return false
		}
	}
	return true
}

// Fields are a call's arguments as a JSON object, nil for others.
func Fields(args json.RawMessage) map[string]any { return textutil.Fields(args) }

// Str is the first of keys in holding a string, "" for none.
func Str(in map[string]any, keys ...string) string { return textutil.Str(in, keys...) }

// List is in[key] as a list, nil for none.
func List(in map[string]any, key string) []any { return textutil.List(in, key) }

// Items are a list's entries as a checklist's, {text, status}, read from
// the entries' textKey and statusKey.
func Items(entries []any, textKey, statusKey string) []any {
	var out []any
	for _, e := range entries {
		if e, ok := e.(map[string]any); ok {
			out = append(out, map[string]any{"text": Str(e, textKey), "status": Str(e, statusKey)})
		}
	}
	return out
}

// ToolCall is a tool message from its call: the name, a one-line detail for
// the chat's header, and the arguments as pretty JSON.
func ToolCall(id, name string, input json.RawMessage) *protocol.ChatMessage {
	if kind, canon, ok := makoCall(name, input); ok {
		return Row(id, name, kind, canon)
	}
	args := ""
	if len(input) > 0 {
		var b bytes.Buffer
		if json.Indent(&b, input, "", "  ") == nil {
			args = b.String()
		} else {
			args = string(input)
		}
	}
	return &protocol.ChatMessage{Role: "tool", Id: id, Tool: name, Detail: ToolDetail(input), Text: args}
}

// ArgumentsJSON reads the JSON an agent wrote as a string, as Codex does in
// its function calls.
func ArgumentsJSON(s string) json.RawMessage {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	var raw json.RawMessage
	if json.Unmarshal([]byte(s), &raw) == nil {
		return raw
	}
	return json.RawMessage(s)
}

// detailWidth is how many runes a row's detail shows.
const detailWidth = 120

// Detail is what a row shows beside a call's name: for a call of a kind,
// the field that says most of what it does; for one of no kind, the first
// string its arguments carry.
func Detail(kind string, canon map[string]any) string {
	var s string
	switch kind {
	case protocol.ToolShell:
		s = Str(canon, "command")
	case protocol.ToolPatch:
		s = strings.Join(PatchFiles(Str(canon, "patch")), ", ")
	case protocol.ToolEdit, protocol.ToolMultiEdit, protocol.ToolWrite, protocol.ToolRead:
		s = Str(canon, "path")
	case protocol.ToolSearch:
		s = Str(canon, "pattern", "path")
	case protocol.ToolFetch:
		s = Str(canon, "url")
	case protocol.ToolWebSearch:
		s = Str(canon, "query")
	case protocol.ToolTask:
		s = Str(canon, "description", "prompt")
	case protocol.ToolSpawn:
		s = Str(canon, "name", "agent", "prompt")
	case protocol.ToolMessage:
		s = Str(canon, "text")
	case protocol.ToolQuestion:
		s = Str(canon, "question")
	case protocol.ToolTodo, protocol.ToolPlan:
		s = Str(canon, "explanation")
	case protocol.ToolExitPlan:
		s = strings.TrimLeft(Str(canon, "plan"), "# ")
	default:
		s = Str(canon, "command", "file_path", "path", "pattern", "url", "description", "query", "notebook_path", "glob")
		for _, v := range canon {
			if v, ok := v.(string); s == "" && ok && strings.TrimSpace(v) != "" {
				s = v
			}
		}
	}
	return OneLine(s, detailWidth)
}

// ToolDetail is Detail of arguments of no kind, as an agent wrote them.
func ToolDetail(input json.RawMessage) string { return Detail("", Fields(input)) }

// OneLine is s's first line, its whitespace collapsed, capped at n runes.
func OneLine(s string, n int) string {
	return textutil.OneLine(s, n)
}

// Clip is s trimmed, cut short past n runes, its lines kept.
func Clip(s string, n int) string {
	return textutil.Clip(s, n)
}

// StripANSI is a command's output without its escape sequences.
func StripANSI(s string) string { return textutil.StripANSI(s) }

// ContentText is a content field's text: a string, or its blocks' text.
func ContentText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &blocks) == nil {
		var parts []string
		for _, b := range blocks {
			if b.Text != "" {
				parts = append(parts, b.Text)
			}
		}
		return strings.Join(parts, "\n")
	}
	return ""
}

// imageBlock is an image inline in a block of content, in the form of the
// Messages API (source), the Responses API (image_url) or MCP (data).
type imageBlock struct {
	Source struct {
		Type      string `json:"type"`
		MediaType string `json:"media_type"`
		Data      string `json:"data"`
	} `json:"source"`
	ImageURL string `json:"image_url"`
	Data     string `json:"data"`
	MIMEType string `json:"mimeType"`
}

// keep keeps the block's image as a file, and returns its path.
func (b *imageBlock) keep() (string, error) {
	switch {
	case b.Source.Type == "base64":
		return KeepImage(b.Source.MediaType, b.Source.Data)
	case b.Data != "":
		return KeepImage(b.MIMEType, b.Data)
	}
	return KeepDataURL(b.ImageURL)
}

// ContentImages keeps the images inline in a result's content as files, as
// a screenshot tool gives them back, and returns their paths. One mako
// does not show is left out.
func ContentImages(raw json.RawMessage) []string {
	var blocks []struct {
		Type string `json:"type"`
		imageBlock
	}
	if json.Unmarshal(raw, &blocks) != nil {
		return nil
	}
	var paths []string
	for _, b := range blocks {
		if b.Type != "image" && b.Type != "input_image" {
			continue
		}
		if path, err := b.keep(); err == nil {
			paths = append(paths, path)
		}
	}
	return paths
}

// DropTags is s without its tags of names and their content.
func DropTags(s string, names ...string) string { return textutil.DropTags(s, names...) }

// PatchFiles are the files a patch in Codex's format changes, in order.
func PatchFiles(patch string) []string {
	var files []string
	for line := range strings.Lines(patch) {
		for _, op := range []string{"*** Add File: ", "*** Update File: ", "*** Delete File: "} {
			if f, ok := strings.CutPrefix(line, op); ok {
				files = append(files, strings.TrimSpace(f))
			}
		}
	}
	return files
}
