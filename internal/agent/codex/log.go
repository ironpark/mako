package codex

import (
	"bytes"
	"cmp"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/codex/appserver"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// Codex logs a conversation as a rollout by its day,
// <root>/sessions/<yyyy>/<mm>/<dd>/rollout-<time>-<id>.jsonl: a
// session_meta record, then a response_item record an item.
var place = agent.Place{RootEnv: "CODEX_HOME", HomeDir: ".codex", Dirs: []string{"sessions", "*", "*", "*"}, ProfileHome: true}

func (*Agent) Place() agent.Place { return place }

// LogName: a rollout's name holds its time as well as its ID, so it is a
// glob of the names conversation id's rollout may have. A hook's report of
// the rollout is all that tells a session on Windows its conversation:
// there no listing of open files finds it.
func (*Agent) LogName(id string) string { return "rollout-*-" + id + ".jsonl" }

type record struct {
	Type      string          `json:"type"`
	Timestamp time.Time       `json:"timestamp"`
	Payload   json.RawMessage `json:"payload"`
}

func (*Agent) StatusEvent(line []byte) (protocol.AgentStatus, time.Time) {
	var r struct {
		Type      string    `json:"type"`
		Timestamp time.Time `json:"timestamp"`
		Payload   struct {
			Type string `json:"type"`
		} `json:"payload"`
	}
	if json.Unmarshal(line, &r) != nil || r.Timestamp.IsZero() {
		return "", time.Time{}
	}
	if status := turnStatus(r.Type, r.Payload.Type); status != "" {
		return status, r.Timestamp
	}
	return "", time.Time{}
}

// turnStatus is what a record of type typ, its payload of payload, says of
// the turn: "" for a record that is no turn's boundary.
func turnStatus(typ, payload string) protocol.AgentStatus {
	if typ != "event_msg" {
		return ""
	}
	switch payload {
	case "task_started":
		return protocol.AgentWorking
	case "task_complete":
		return protocol.AgentDone
	case "turn_aborted":
		return protocol.AgentIdle
	}
	return ""
}

// Identity is the session_meta record's. A subagent's rollout is not the
// interactive session's conversation.
func (*Agent) Identity(line []byte) (string, string, time.Time, bool) {
	var r record
	if json.Unmarshal(line, &r) != nil || r.Type != "session_meta" {
		return "", "", time.Time{}, false
	}
	var meta struct {
		ID        string          `json:"id"`
		SessionID string          `json:"session_id"`
		Cwd       string          `json:"cwd"`
		Source    json.RawMessage `json:"source"`
		Timestamp time.Time       `json:"timestamp"`
	}
	if json.Unmarshal(r.Payload, &meta) != nil || strings.Contains(string(meta.Source), "subagent") {
		return "", "", time.Time{}, true
	}
	if meta.ID == "" {
		meta.ID = meta.SessionID
	}
	if meta.Timestamp.IsZero() {
		meta.Timestamp = r.Timestamp
	}
	return meta.ID, meta.Cwd, meta.Timestamp, true
}

func (a *Agent) NewDecoder() agent.Decoder {
	return &decoder{tools: a, calls: map[string]bool{}, plumbing: map[string]bool{}}
}

// decoder reads the response items, and the items Codex says it completed:
// a call of code mode is a script that runs the tools it calls, which only
// the completed items say. The other events repeat what the response items
// say.
type decoder struct {
	tools agent.Tools
	// calls are the calls read, by ID: an item that completes one is its
	// result.
	calls map[string]bool
	// plumbing are the calls of code mode, by ID, left out with their
	// results.
	plumbing map[string]bool
}

// codeMode are the tools that run the other tools in code mode.
var codeMode = []string{"exec", "js", "wait"}

// hidden are the tags Codex wraps what it tells the model in, within a
// user's turn.
var hidden = []string{"environment_context", "user_instructions"}

// Line reads a line of the rollout, each message stamped with its
// record's time.
func (d *decoder) Line(line []byte) []*protocol.ChatMessage {
	var r record
	if json.Unmarshal(line, &r) != nil {
		return nil
	}
	return agent.Stamp(d.record(r), r.Timestamp)
}

func (d *decoder) record(r record) []*protocol.ChatMessage {
	var out []*protocol.ChatMessage
	switch r.Type {
	case "response_item":
		for _, m := range agent.ParseMessage(r.Payload, d.tools) {
			switch {
			case m.GetRole() == "tool" && !m.GetOutput() && slices.Contains(codeMode, m.GetTool()):
				d.plumbing[m.GetId()] = true
				continue
			case m.GetOutput() && d.plumbing[m.GetId()]:
				delete(d.plumbing, m.GetId())
				continue
			case m.GetRole() == "user":
				if m.Text = strings.TrimSpace(agent.DropTags(m.GetText(), hidden...)); m.Text == "" {
					continue
				}
			}
			if m.GetRole() == "tool" && !m.GetOutput() && m.GetId() != "" {
				d.calls[m.GetId()] = true
			}
			out = append(out, m)
		}
	case "event_msg":
		if bytes.Contains(r.Payload, []byte(`"item_completed"`)) {
			out = d.item(r.Payload)
		}
	case "compacted":
		var c struct {
			Message string `json:"message"`
		}
		_ = json.Unmarshal(r.Payload, &c)
		out = []*protocol.ChatMessage{agent.Summary(c.Message)}
	}
	return out
}

func (*Agent) NewUsage() agent.Usage { return usage{} }

// usage reads Codex's token counts, which are running totals.
type usage struct{}

func (usage) Count(line []byte, total *protocol.Usage) {
	if bytes.Contains(line, []byte(`"type":"turn_context"`)) {
		turnContext(line, total)
		return
	}
	if !bytes.Contains(line, []byte(`"token_count"`)) {
		return
	}
	type tokens struct {
		Input  int64 `json:"input_tokens"` // the cached included
		Cached int64 `json:"cached_input_tokens"`
		Output int64 `json:"output_tokens"`
	}
	type limit struct {
		Used    float64 `json:"used_percent"`
		Minutes int64   `json:"window_minutes"`
		Resets  int64   `json:"resets_at"`
	}
	var r struct {
		Payload struct {
			Type string `json:"type"`
			Info *struct {
				Total  tokens `json:"total_token_usage"`
				Last   tokens `json:"last_token_usage"`
				Window int64  `json:"model_context_window"`
			} `json:"info"`
			Limits *struct {
				Primary   *limit `json:"primary"`
				Secondary *limit `json:"secondary"`
			} `json:"rate_limits"`
		} `json:"payload"`
	}
	if json.Unmarshal(line, &r) != nil || r.Payload.Type != "token_count" {
		return
	}
	if info := r.Payload.Info; info != nil {
		t := info.Total
		total.Input, total.CachedInput, total.Output = t.Input-t.Cached, t.Cached, t.Output
		total.Context, total.Window = info.Last.Input, info.Window
	}
	if l := r.Payload.Limits; l != nil {
		for _, w := range []*limit{l.Primary, l.Secondary} {
			if w != nil && w.Minutes != 0 {
				total.SetLimit(&protocol.RateLimit{Minutes: w.Minutes, Used: w.Used, Resets: w.Resets})
			}
		}
	}
}

// turnContext reads what a turn ran with: its model, at its effort, and
// what it may do unasked, said as Claude Code's permission modes, which
// the GUI names: plan mode; no sandbox and no asking, full access; edits
// in the workspace; reading alone, a mode of Codex's own; else asking
// first.
func turnContext(line []byte, total *protocol.Usage) {
	var r struct {
		Type    string `json:"type"`
		Payload struct {
			Model       string `json:"model"`
			Effort      string `json:"effort"`
			ServiceTier string `json:"service_tier"`
			Approval    string `json:"approval_policy"`
			Sandbox     struct {
				Type string `json:"type"`
			} `json:"sandbox_policy"`
			Mode struct {
				Mode     string `json:"mode"`
				Settings struct {
					Effort string `json:"reasoning_effort"`
				} `json:"settings"`
			} `json:"collaboration_mode"`
		} `json:"payload"`
	}
	if json.Unmarshal(line, &r) != nil || r.Type != "turn_context" {
		return
	}
	p := r.Payload
	if p.Model != "" {
		total.Model = p.Model
	}
	if effort := cmp.Or(p.Effort, p.Mode.Settings.Effort); effort != "" {
		total.Effort = effort
	}
	if p.ServiceTier != "" {
		total.FastMode = new(appserver.IsFastServiceTier(p.ServiceTier))
	}
	switch {
	case p.Mode.Mode == "plan":
		total.PermissionMode = "plan"
	case p.Sandbox.Type == "danger-full-access" && p.Approval == "never":
		total.PermissionMode = "bypassPermissions"
	case p.Sandbox.Type == "workspace-write":
		total.PermissionMode = "acceptEdits"
	case p.Sandbox.Type == "read-only":
		total.PermissionMode = "readOnly" // Codex's own, which nothing of Claude's is
	case p.Sandbox.Type != "":
		total.PermissionMode = "default"
	}
}
