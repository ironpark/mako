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

func (d *DryRunHost) finishWithSummary(idx int, summary string, start time.Time) {
	d.mu.Lock()
	if idx >= 0 && idx < len(d.trace) {
		d.trace[idx].Summary = summary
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
	idx := d.reserve("mako.agents", summary, d.base == nil)
	if d.base == nil {
		d.finish(idx, start)
		return AgentCatalog{Agents: []AgentEntry{}}, nil
	}
	res, err := d.base.Agents(ctx, agentName, refresh)
	d.finish(idx, start)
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
	idx := d.reserve("mako.spawn", target, true)
	d.finish(idx, start)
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
	idx := d.reserve("mako.ask", summary, true)
	d.finish(idx, start)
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
	idx := d.reserve("mako.decide", kind, true)
	defer d.finish(idx, start)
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
	idx := d.reserve("mako.git.status", "", d.base == nil)
	if d.base == nil {
		d.finish(idx, start)
		return GitStatus{Clean: true, Files: []GitFileStatus{}}, nil
	}
	res, err := d.base.GitStatus(ctx)
	d.finishWithSummary(idx, res.Branch, start)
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
	idx := d.reserve("mako.git.diff", summary, d.base == nil)
	if d.base == nil {
		d.finish(idx, start)
		return "", nil
	}
	res, err := d.base.GitDiff(ctx, req)
	d.finish(idx, start)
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
	idx := d.reserve("mako.git.log", summary, d.base == nil)
	if d.base == nil {
		d.finish(idx, start)
		return []GitCommit{}, nil
	}
	res, err := d.base.GitLog(ctx, req)
	d.finish(idx, start)
	return res, err
}

func (d *DryRunHost) FSRead(ctx context.Context, path string, maxBytes int) (string, error) {
	start := time.Now()
	idx := d.reserve("mako.fs.read", path, d.base == nil)
	if d.base == nil {
		d.finish(idx, start)
		return "", nil
	}
	res, err := d.base.FSRead(ctx, path, maxBytes)
	d.finish(idx, start)
	return res, err
}

func (d *DryRunHost) FSGlob(ctx context.Context, pattern string) ([]string, error) {
	start := time.Now()
	idx := d.reserve("mako.fs.glob", pattern, d.base == nil)
	if d.base == nil {
		d.finish(idx, start)
		return []string{}, nil
	}
	res, err := d.base.FSGlob(ctx, pattern)
	d.finish(idx, start)
	return res, err
}

func (d *DryRunHost) FSGrep(ctx context.Context, req FSGrepRequest) (FSGrepResult, error) {
	start := time.Now()
	summary := req.Pattern
	if len(req.Paths) > 0 {
		summary += " in " + strings.Join(req.Paths, ",")
	}
	if len(req.Types) > 0 {
		summary += " types=" + strings.Join(req.Types, ",")
	}
	idx := d.reserve("mako.fs.grep", summary, d.base == nil)
	if d.base == nil {
		d.finish(idx, start)
		return FSGrepResult{Matches: []FSGrepMatch{}, Files: []string{}}, nil
	}
	res, err := d.base.FSGrep(ctx, req)
	if err == nil {
		d.finishWithSummary(idx, fmt.Sprintf("%s (%d hits)", summary, res.Count), start)
	} else {
		d.finish(idx, start)
	}
	return res, err
}

func (d *DryRunHost) SessionInfo(ctx context.Context) (SessionContext, error) {
	start := time.Now()
	idx := d.reserve("mako.session.info", "", d.base == nil)
	if d.base == nil {
		d.finish(idx, start)
		return SessionContext{}, nil
	}
	res, err := d.base.SessionInfo(ctx)
	d.finishWithSummary(idx, res.SessionID, start)
	return res, err
}

func (d *DryRunHost) SessionRecent(ctx context.Context, limit int) ([]SessionTurn, error) {
	start := time.Now()
	summary := fmt.Sprintf("limit=%d", limit)
	idx := d.reserve("mako.session.recent", summary, d.base == nil)
	if d.base == nil {
		d.finish(idx, start)
		return []SessionTurn{}, nil
	}
	res, err := d.base.SessionRecent(ctx, limit)
	d.finish(idx, start)
	return res, err
}

func resolveUseHostAware(h Host) (UseHostAware, bool) {
	if h == nil {
		return nil, false
	}
	switch s := h.(type) {
	case Services:
		aware, ok := s.Runtime.(UseHostAware)
		return aware, ok
	case *Services:
		if s == nil {
			return nil, false
		}
		aware, ok := s.Runtime.(UseHostAware)
		return aware, ok
	default:
		aware, ok := h.(UseHostAware)
		return aware, ok
	}
}

func (d *DryRunHost) Use(ctx context.Context, name string, args map[string]any) (string, error) {
	start := time.Now()
	useCtx, err := ensurePendingUseFrame(ctx, name)
	if err != nil {
		return "", err
	}
	aware, delegated := resolveUseHostAware(d.base)
	idx := d.reserve("mako.use", name, !delegated)
	if delegated {
		res, err := aware.UseWithHost(useCtx, name, args, d)
		d.finish(idx, start)
		return res, err
	}
	d.finish(idx, start)
	return "[dry-run use: " + name + "]", nil
}

func (d *DryRunHost) Status(ctx context.Context, message string) {
	start := time.Now()
	summary := truncateSummary(message, 80)
	idx := d.reserve("mako.status", summary, d.base == nil)
	if d.base != nil {
		d.base.Status(ctx, message)
	}
	d.finish(idx, start)
}

func (d *DryRunHost) Tool(_ context.Context, name string, _ map[string]any) (any, error) {
	start := time.Now()
	idx := d.reserve("mako.tool", name, true)
	d.finish(idx, start)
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
