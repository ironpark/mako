package acp

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/sys/homefs"
	"github.com/ironpark/mako/internal/wire/protocol"
	"google.golang.org/protobuf/proto"
)

const recordVersion = 1

// PlanEntry is one item of an ACP execution plan persisted in the transcript.
type PlanEntry struct {
	Content  string `json:"content"`
	Priority string `json:"priority,omitempty"`
	Status   string `json:"status,omitempty"`
}

// Record is one line of a Mako-owned ACP JSONL transcript.
type Record struct {
	MakoACP      int    `json:"mako_acp,omitempty"`
	Type         string `json:"type"`
	At           string `json:"at,omitempty"`
	ID           string `json:"id,omitempty"`
	ACPSessionID string `json:"acp_session_id,omitempty"`
	Cwd          string `json:"cwd,omitempty"`
	Agent        string `json:"agent,omitempty"`
	Protocol     string `json:"protocol,omitempty"`

	// Message / tool fields.
	Text     string   `json:"text,omitempty"`
	Images   []string `json:"images,omitempty"`
	Tool     string   `json:"tool,omitempty"`
	Kind     string   `json:"kind,omitempty"`
	Detail   string   `json:"detail,omitempty"`
	Error    bool     `json:"error,omitempty"`
	ExitCode *int32   `json:"exit_code,omitempty"`

	// Plan entries.
	Entries []PlanEntry `json:"entries,omitempty"`

	// Usage fields.
	Input          int64   `json:"input,omitempty"`
	CachedInput    int64   `json:"cached_input,omitempty"`
	Output         int64   `json:"output,omitempty"`
	Context        int64   `json:"context,omitempty"`
	Window         int64   `json:"window,omitempty"`
	CostUSD        float64 `json:"cost_usd,omitempty"`
	Model          string  `json:"model,omitempty"`
	Effort         string  `json:"effort,omitempty"`
	PermissionMode string  `json:"permission_mode,omitempty"`

	// Subagent fields.
	CallID      string `json:"call_id,omitempty"`
	Description string `json:"description,omitempty"`
	Running     *bool  `json:"running,omitempty"`
	ToolCalls   int32  `json:"tool_calls,omitempty"`
	ToolKind    string `json:"tool_kind,omitempty"`
}

// Writer appends Mako ACP JSONL records to a daemon-owned transcript file.
type Writer struct {
	mu   sync.Mutex
	path string
	f    *os.File
	// torn is a file that ends inside a record: the daemon or the machine
	// stopped, or the disk filled up, as it was written.
	torn bool
}

// OpenWriter opens or creates the ACP transcript file at path and writes a
// header line when the file is empty.
func OpenWriter(path, convID, acpSessionID, cwd, agentName, protoVersion string) (*Writer, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	w := &Writer{path: path, f: f}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if size := fi.Size(); size > 0 {
		last := make([]byte, 1)
		if _, err := f.ReadAt(last, size-1); err != nil {
			_ = f.Close()
			return nil, err
		}
		w.torn = last[0] != '\n'
	} else {
		if err := w.Append(Record{
			MakoACP:      recordVersion,
			Type:         "header",
			At:           time.Now().UTC().Format(time.RFC3339Nano),
			ID:           convID,
			ACPSessionID: acpSessionID,
			Cwd:          cwd,
			Agent:        agentName,
			Protocol:     protoVersion,
		}); err != nil {
			_ = f.Close()
			return nil, err
		}
	}
	return w, nil
}

// Path returns the underlying transcript file path.
func (w *Writer) Path() string {
	if w == nil {
		return ""
	}
	return w.path
}

// Append writes rec as a single newline-terminated JSON record, on a line of
// its own whatever the file ends in.
func (w *Writer) Append(rec Record) error {
	if w == nil {
		return nil
	}
	if rec.At == "" {
		rec.At = time.Now().UTC().Format(time.RFC3339Nano)
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f == nil {
		return os.ErrClosed
	}
	if w.torn {
		data = append([]byte{'\n'}, data...)
	}
	n, err := w.f.Write(data)
	if n > 0 {
		w.torn = n < len(data)
	}
	return err
}

// Close closes the underlying file handle.
func (w *Writer) Close() error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f == nil {
		return nil
	}
	err := w.f.Close()
	w.f = nil
	return err
}

// Place implements agent.Logs.
func (*Agent) Place() agent.Place {
	return agent.Place{
		RootEnv: LogsEnvKey,
		HomeDir: filepath.Join(".mako", "acp-logs"),
	}
}

// LogName implements agent.Logs.
func (*Agent) LogName(id string) string {
	return id + LogExt
}

// Identity implements agent.Logs.
func (*Agent) Identity(line []byte) (id, cwd string, created time.Time, done bool) {
	var rec Record
	if json.Unmarshal(line, &rec) != nil {
		return "", "", time.Time{}, true
	}
	if rec.MakoACP != recordVersion || rec.Type != "header" {
		return "", "", time.Time{}, true
	}
	created, _ = time.Parse(time.RFC3339Nano, rec.At)
	return rec.ID, rec.Cwd, created, true
}

// NewDecoder implements agent.Logs.
func (*Agent) NewDecoder() agent.Decoder {
	return &decoder{}
}

// NewUsage implements agent.Logs.
func (*Agent) NewUsage() agent.Usage {
	return &usageCounter{}
}

// NewSubAgents implements agent.SubAgents.
func (*Agent) NewSubAgents() agent.SubAgentScan {
	return &subAgentScan{}
}

type decoder struct{}

// Line reads a line of the transcript, each message stamped with the
// record's time.
func (d *decoder) Line(line []byte) []*protocol.ChatMessage {
	var rec Record
	if json.Unmarshal(line, &rec) != nil {
		return nil
	}
	at, _ := time.Parse(time.RFC3339Nano, rec.At)
	return agent.Stamp(d.record(rec), at)
}

func (*decoder) record(rec Record) []*protocol.ChatMessage {
	switch rec.Type {
	case "user":
		if strings.TrimSpace(rec.Text) == "" && len(rec.Images) == 0 {
			return nil
		}
		return []*protocol.ChatMessage{{
			Role:   "user",
			Id:     rec.ID,
			Text:   rec.Text,
			Images: rec.Images,
		}}
	case "assistant":
		if strings.TrimSpace(rec.Text) == "" && len(rec.Images) == 0 {
			return nil
		}
		return []*protocol.ChatMessage{{
			Role:   "assistant",
			Id:     rec.ID,
			Text:   rec.Text,
			Images: rec.Images,
		}}
	case "tool_call":
		return []*protocol.ChatMessage{{
			Role:   "tool",
			Id:     rec.ID,
			Tool:   rec.Tool,
			Kind:   rec.Kind,
			Detail: rec.Detail,
			Text:   rec.Text,
			Output: false,
		}}
	case "tool_result":
		return []*protocol.ChatMessage{{
			Role:     "tool",
			Id:       rec.ID,
			Tool:     rec.Tool,
			Kind:     rec.Kind,
			Detail:   rec.Detail,
			Text:     rec.Text,
			Output:   true,
			Error:    rec.Error,
			ExitCode: rec.ExitCode,
		}}
	case "plan":
		if len(rec.Entries) == 0 {
			return nil
		}
		rendered := formatPlan(rec.Entries)
		done := 0
		items := make([]map[string]string, 0, len(rec.Entries))
		for _, e := range rec.Entries {
			st := strings.ToLower(strings.TrimSpace(e.Status))
			switch st {
			case "completed":
				done++
			case "in_progress":
			default:
				st = "pending"
			}
			items = append(items, map[string]string{
				"text":   strings.TrimSpace(e.Content),
				"status": st,
			})
		}
		planJSON, _ := json.Marshal(map[string]any{"items": items})
		detail := fmt.Sprintf("%d/%d completed", done, len(rec.Entries))
		return []*protocol.ChatMessage{{
			Role:   "tool",
			Id:     rec.ID,
			Tool:   "Plan",
			Kind:   protocol.ToolPlan,
			Detail: detail,
			Text:   string(planJSON),
			Result: rendered,
		}}
	default:
		return nil
	}
}

func formatPlan(entries []PlanEntry) string {
	var b strings.Builder
	for i, e := range entries {
		if i > 0 {
			b.WriteByte('\n')
		}
		box := "[ ]"
		switch strings.ToLower(strings.TrimSpace(e.Status)) {
		case "completed":
			box = "[x]"
		case "in_progress":
			box = "[~]"
		}
		b.WriteString("- ")
		b.WriteString(box)
		b.WriteByte(' ')
		b.WriteString(strings.TrimSpace(e.Content))
		if p := strings.TrimSpace(e.Priority); p != "" && p != "medium" {
			b.WriteString(" (")
			b.WriteString(p)
			b.WriteByte(')')
		}
	}
	return b.String()
}

type usageCounter struct{}

func (*usageCounter) Count(line []byte, u *protocol.Usage) {
	var rec Record
	if json.Unmarshal(line, &rec) != nil || rec.Type != "usage" {
		return
	}
	if rec.Input > 0 {
		u.Input += rec.Input
	}
	if rec.CachedInput > 0 {
		u.CachedInput += rec.CachedInput
	}
	if rec.Output > 0 {
		u.Output += rec.Output
	}
	if rec.Context > 0 {
		u.Context = rec.Context
	}
	if rec.Window > 0 {
		u.Window = rec.Window
	}
	if rec.CostUSD > 0 {
		u.CostUsd = rec.CostUSD
	}
	if rec.Model != "" {
		u.Model = rec.Model
	}
	if rec.Effort != "" {
		u.Effort = rec.Effort
	}
	if rec.PermissionMode != "" {
		u.PermissionMode = rec.PermissionMode
	}
}

type subAgentScan struct {
	pos   int64
	order []string
	byID  map[string]*protocol.SubAgent
}

func (s *subAgentScan) Read(path string, _ []*protocol.ChatMessage) []*protocol.SubAgent {
	if path == "" || homefs.CheckConfined(path) != nil {
		return s.snapshot()
	}
	f, err := homefs.Open(path)
	if err != nil {
		return s.snapshot()
	}
	defer f.Close()
	stat, err := f.Stat()
	if err != nil {
		return s.snapshot()
	}
	if stat.Size() < s.pos {
		s.pos = 0
		s.order = nil
		s.byID = nil
	}
	if stat.Size() == s.pos {
		return s.snapshot()
	}
	if _, err := f.Seek(s.pos, io.SeekStart); err != nil {
		return s.snapshot()
	}
	r := bufio.NewReaderSize(f, 32*1024)
	for {
		line, err := r.ReadBytes('\n')
		if len(line) > 0 && line[len(line)-1] == '\n' {
			s.pos += int64(len(line))
			s.consume(line)
		}
		if err != nil {
			break
		}
	}
	return s.snapshot()
}

func (s *subAgentScan) consume(line []byte) {
	var rec Record
	if json.Unmarshal(line, &rec) != nil || rec.Type != "subagent" || rec.ID == "" {
		return
	}
	if s.byID == nil {
		s.byID = map[string]*protocol.SubAgent{}
	}
	ts, _ := time.Parse(time.RFC3339Nano, rec.At)
	unix := ts.Unix()
	cur, ok := s.byID[rec.ID]
	if !ok {
		cur = &protocol.SubAgent{
			Id:      rec.ID,
			CallId:  rec.CallID,
			Started: unix,
		}
		s.byID[rec.ID] = cur
		s.order = append(s.order, rec.ID)
	}
	if rec.CallID != "" {
		cur.CallId = rec.CallID
	}
	if rec.Kind != "" {
		cur.Kind = rec.Kind
	}
	if rec.Description != "" {
		cur.Description = rec.Description
	}
	if rec.Running != nil {
		cur.Running = *rec.Running
	}
	if rec.ToolCalls > 0 {
		cur.ToolCalls = rec.ToolCalls
	}
	if rec.Tool != "" {
		cur.Tool = rec.Tool
	}
	if rec.ToolKind != "" {
		cur.ToolKind = rec.ToolKind
	}
	if rec.Detail != "" {
		cur.Detail = rec.Detail
	}
	if unix > 0 {
		cur.Updated = unix
	}
}

func (s *subAgentScan) snapshot() []*protocol.SubAgent {
	if len(s.order) == 0 {
		return nil
	}
	out := make([]*protocol.SubAgent, 0, len(s.order))
	for _, id := range s.order {
		if a := s.byID[id]; a != nil {
			out = append(out, proto.CloneOf(a))
		}
	}
	return out
}
