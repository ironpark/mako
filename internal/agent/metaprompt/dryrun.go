package metaprompt

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
)

// TraceEntry records one mako.* host call made during a DryRunHost run.
type TraceEntry struct {
	Method     string `json:"method"`
	Summary    string `json:"summary"`
	Stubbed    bool   `json:"stubbed"`
	DurationMs int64  `json:"durationMs"`
}

// UseHostAware may be implemented by a base Host so DryRunHost can delegate
// nested mako.use calls while keeping side effects intercepted by the dry-run
// host.
type UseHostAware interface {
	UseWithHost(ctx context.Context, name string, args map[string]any, host Host) (string, error)
}

// DryRunHost wraps an optional base Host to allow safe preview execution of
// meta prompts: read-only calls delegate to base when present, side-effectful
// calls (Spawn, Ask, Decide, Tool) are deterministically stubbed without ever
// touching base, and every call is recorded in Trace.
type DryRunHost struct {
	base  Host
	mu    sync.Mutex
	trace []TraceEntry
}

// NewDryRunHost creates a DryRunHost backed by an optional read-only base Host.
func NewDryRunHost(base Host) *DryRunHost {
	return &DryRunHost{base: base}
}

// Trace returns a snapshot of all recorded host calls in invocation order.
func (d *DryRunHost) Trace() []TraceEntry {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.trace)
}

func (d *DryRunHost) record(method, summary string, stubbed bool, start time.Time) {
	d.mu.Lock()
	d.trace = append(d.trace, TraceEntry{
		Method:     method,
		Summary:    summary,
		Stubbed:    stubbed,
		DurationMs: time.Since(start).Milliseconds(),
	})
	d.mu.Unlock()
}

func (d *DryRunHost) reserve(method, summary string, stubbed bool) int {
	d.mu.Lock()
	idx := len(d.trace)
	d.trace = append(d.trace, TraceEntry{
		Method:  method,
		Summary: summary,
		Stubbed: stubbed,
	})
	d.mu.Unlock()
	return idx
}

func (d *DryRunHost) finish(idx int, start time.Time) {
	d.mu.Lock()
	if idx >= 0 && idx < len(d.trace) {
		d.trace[idx].DurationMs = time.Since(start).Milliseconds()
	}
	d.mu.Unlock()
}

func (d *DryRunHost) Agents(ctx context.Context, agentName string, refresh bool) (AgentCatalog, error) {
	start := time.Now()
	summary := agentName
	if summary == "" {
		summary = "all"
	}
	if d.base == nil {
		d.record("mako.agents", summary, true, start)
		return AgentCatalog{Agents: []AgentEntry{}}, nil
	}
	res, err := d.base.Agents(ctx, agentName, refresh)
	d.record("mako.agents", summary, false, start)
	return res, err
}

func (d *DryRunHost) Spawn(_ context.Context, req SpawnRequest) (SpawnResult, error) {
	start := time.Now()
	agent, profile := SplitTarget(req.Target, req.Agent, req.Profile)
	target := agent
	if profile != "" {
		target += ":" + profile
	}
	if target == "" {
		target = "default"
	}
	d.record("mako.spawn", target, true, start)
	return SpawnResult{
		SessionID: "dry-run-session",
		Agent:     agent,
		Profile:   profile,
		Name:      req.Name,
		Project:   req.Project,
	}, nil
}

func (d *DryRunHost) Ask(_ context.Context, req AskRequest) (AskResult, error) {
	start := time.Now()
	summary := truncateSummary(req.Prompt, 80)
	d.record("mako.ask", summary, true, start)
	if req.Format == "json" || req.Schema != nil {
		return AskResult{Format: "json", Output: "{}"}, nil
	}
	return AskResult{Format: "text", Output: "[dry-run ask]"}, nil
}

func (d *DryRunHost) Decide(_ context.Context, rawJSON []byte) ([]byte, error) {
	start := time.Now()
	var req struct {
		Type    string   `json:"type"`
		Options []string `json:"options"`
		Levels  []string `json:"levels"`
	}
	_ = json.Unmarshal(rawJSON, &req)
	kind := req.Type
	if kind == "" {
		kind = "choice"
	}
	d.record("mako.decide", kind, true, start)
	switch kind {
	case "noul":
		return json.Marshal(map[string]any{
			"provider": "dry-run",
			"model":    "dry-run",
			"yes":      true,
		})
	case "score":
		label := "dry-run"
		if len(req.Levels) > 0 {
			label = req.Levels[0]
		}
		return json.Marshal(map[string]any{
			"provider": "dry-run",
			"model":    "dry-run",
			"score":    0.5,
			"level":    1,
			"label":    label,
		})
	default:
		choice := "dry-run"
		if len(req.Options) > 0 {
			choice = req.Options[0]
		}
		return json.Marshal(map[string]any{
			"provider": "dry-run",
			"model":    "dry-run",
			"choice":   choice,
		})
	}
}

func (d *DryRunHost) GitStatus(ctx context.Context) (GitStatus, error) {
	start := time.Now()
	if d.base == nil {
		d.record("mako.git.status", "", true, start)
		return GitStatus{Clean: true, Files: []GitFileStatus{}}, nil
	}
	res, err := d.base.GitStatus(ctx)
	d.record("mako.git.status", res.Branch, false, start)
	return res, err
}

func (d *DryRunHost) GitDiff(ctx context.Context, req GitDiffRequest) (string, error) {
	start := time.Now()
	var parts []string
	if req.Staged {
		parts = append(parts, "staged")
	}
	if req.Base != "" {
		parts = append(parts, "base="+req.Base)
	}
	if len(req.Paths) > 0 {
		parts = append(parts, strings.Join(req.Paths, ","))
	}
	summary := strings.Join(parts, " ")
	if d.base == nil {
		d.record("mako.git.diff", summary, true, start)
		return "", nil
	}
	res, err := d.base.GitDiff(ctx, req)
	d.record("mako.git.diff", summary, false, start)
	return res, err
}

func (d *DryRunHost) GitLog(ctx context.Context, req GitLogRequest) ([]GitCommit, error) {
	start := time.Now()
	summary := fmt.Sprintf("limit=%d", req.Limit)
	if req.Base != "" {
		summary += " base=" + req.Base
	}
	if req.Path != "" {
		summary += " path=" + req.Path
	}
	if d.base == nil {
		d.record("mako.git.log", summary, true, start)
		return []GitCommit{}, nil
	}
	res, err := d.base.GitLog(ctx, req)
	d.record("mako.git.log", summary, false, start)
	return res, err
}

func (d *DryRunHost) FSRead(ctx context.Context, path string, maxBytes int) (string, error) {
	start := time.Now()
	if d.base == nil {
		d.record("mako.fs.read", path, true, start)
		return "", nil
	}
	res, err := d.base.FSRead(ctx, path, maxBytes)
	d.record("mako.fs.read", path, false, start)
	return res, err
}

func (d *DryRunHost) FSGlob(ctx context.Context, pattern string) ([]string, error) {
	start := time.Now()
	if d.base == nil {
		d.record("mako.fs.glob", pattern, true, start)
		return []string{}, nil
	}
	res, err := d.base.FSGlob(ctx, pattern)
	d.record("mako.fs.glob", pattern, false, start)
	return res, err
}

func (d *DryRunHost) SessionInfo(ctx context.Context) (SessionContext, error) {
	start := time.Now()
	if d.base == nil {
		d.record("mako.session.info", "", true, start)
		return SessionContext{}, nil
	}
	res, err := d.base.SessionInfo(ctx)
	d.record("mako.session.info", res.SessionID, false, start)
	return res, err
}

func (d *DryRunHost) SessionRecent(ctx context.Context, limit int) ([]SessionTurn, error) {
	start := time.Now()
	summary := fmt.Sprintf("limit=%d", limit)
	if d.base == nil {
		d.record("mako.session.recent", summary, true, start)
		return []SessionTurn{}, nil
	}
	res, err := d.base.SessionRecent(ctx, limit)
	d.record("mako.session.recent", summary, false, start)
	return res, err
}

func (d *DryRunHost) Use(ctx context.Context, name string, args map[string]any) (string, error) {
	start := time.Now()
	if aware, ok := d.base.(UseHostAware); ok && d.base != nil {
		idx := d.reserve("mako.use", name, false)
		res, err := aware.UseWithHost(ctx, name, args, d)
		d.finish(idx, start)
		return res, err
	}
	d.record("mako.use", name, true, start)
	return "[dry-run use: " + name + "]", nil
}

func (d *DryRunHost) Status(ctx context.Context, message string) {
	start := time.Now()
	summary := truncateSummary(message, 80)
	if d.base == nil {
		d.record("mako.status", summary, true, start)
		return
	}
	d.base.Status(ctx, message)
	d.record("mako.status", summary, false, start)
}

func (d *DryRunHost) Tool(_ context.Context, name string, _ map[string]any) (any, error) {
	start := time.Now()
	d.record("mako.tool", name, true, start)
	return map[string]any{
		"dryRun": true,
		"tool":   name,
	}, nil
}

func truncateSummary(s string, maxLen int) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\n", " "))
	runes := []rune(s)
	if len(runes) <= maxLen {
		return s
	}
	return string(runes[:maxLen]) + "..."
}
