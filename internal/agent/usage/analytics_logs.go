package usage

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	jsonv2 "encoding/json/v2"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/agent"
)

// agentLog is a log an agent keeps of a session, or of a subagent of one.
type agentLog struct {
	path     string
	subagent bool
}

func discoverAgentLogs(agentName, root string) []agentLog {
	var out []agentLog
	add := func(paths []string, subagent bool) {
		for _, p := range paths {
			out = append(out, agentLog{filepath.Clean(p), subagent})
		}
	}
	switch agentName {
	case "claude":
		sessions, _ := filepath.Glob(filepath.Join(root, "projects", "*", "*.jsonl"))
		add(sessions, false)
		// Beside a session's log, a folder of its name keeps its subagents',
		// those a workflow started in a folder of the workflow's.
		folders, _ := filepath.Glob(filepath.Join(root, "projects", "*", "*", "subagents"))
		for _, dir := range folders {
			add(logsUnder(dir, "agent-"), true)
		}
	case "codex":
		add(logsUnder(filepath.Join(root, "sessions"), "rollout-"), false)
	case "agy":
		sessions, _ := filepath.Glob(filepath.Join(root, "brain", "*", ".system_generated", "logs", "transcript_full.jsonl"))
		add(sessions, false)
	}
	return out
}

// logsUnder is the logs anywhere under dir whose names start with prefix.
func logsUnder(dir, prefix string) []string {
	var out []string
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && strings.HasPrefix(d.Name(), prefix) && strings.HasSuffix(d.Name(), ".jsonl") {
			out = append(out, path)
		}
		return nil
	})
	return out
}

// requestID is a hash of the ID a provider gave a request, zero for none.
type requestID [16]byte

func requestIDOf(id string) requestID {
	if id == "" {
		return requestID{}
	}
	sum := sha256.Sum256([]byte(id))
	return requestID(sum[:16])
}

// merge takes in another record of the request ev is: each holds what was
// known of it as it was written, the counts of a reply still streaming or
// none at all, so the most any says is what the request used.
func (ev *usageEvent) merge(o usageEvent) {
	ev.tokens.input = max(ev.tokens.input, o.tokens.input)
	ev.tokens.write5m = max(ev.tokens.write5m, o.tokens.write5m)
	ev.tokens.write1h = max(ev.tokens.write1h, o.tokens.write1h)
	ev.tokens.cached = max(ev.tokens.cached, o.tokens.cached)
	ev.tokens.output = max(ev.tokens.output, o.tokens.output)
}

// logScan is a log as far as it was read, and what it said. A read goes on
// from where the last stopped.
type logScan struct {
	file   os.FileInfo // the log as it was when last read, nil before
	whole  bool        // it was read to its end then
	offset int64       // where the next record starts
	count  logCounter
}

// logCounter takes in a log's records, in order.
type logCounter interface {
	// line reads a record of a log last written at mod.
	line(record []byte, mod time.Time)
	// events is what the records said, which later ones may change.
	events() []usageEvent
}

func (s *AnalyticsScanner) newCounter(agentName string) logCounter {
	switch agentName {
	case "claude":
		return &claudeCounter{intern: s.internModel}
	case "codex":
		return &codexCounter{intern: s.internModel, model: "codex"}
	case "agy":
		return &agyCounter{intern: s.internModel, model: "gemini"}
	}
	return nil
}

// scanFile is what the log at path says was used, ok false for one last
// written before since, which is not read, or that cannot be.
func (s *AnalyticsScanner) scanFile(ctx context.Context, agentName, path string, since time.Time) (events []usageEvent, ok bool, err error) {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() || info.ModTime().Before(since) {
		return nil, false, nil
	}
	l := s.files[path]
	if l == nil || l.replaced(info) {
		l = &logScan{count: s.newCounter(agentName)}
		s.files[path] = l
	}
	if !l.whole || l.file.Size() != info.Size() {
		if err := l.read(ctx, path, info); err != nil {
			return nil, false, err
		}
	}
	return l.count.events(), true, nil
}

// replaced reports whether the log, now info, is no longer the one read
// with more at its end: another file, a shorter one, or one written over.
func (l *logScan) replaced(info os.FileInfo) bool {
	return l.file != nil && (!os.SameFile(l.file, info) || info.Size() < l.offset ||
		l.whole && info.Size() == l.file.Size() && !info.ModTime().Equal(l.file.ModTime()))
}

// read takes in the complete records of the log at path from where the last
// read stopped. Its error is ctx's: a log that cannot be read further is
// read on the next time.
func (l *logScan) read(ctx context.Context, path string, info os.FileInfo) error {
	l.file, l.whole = info, false
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	if _, err := f.Seek(l.offset, io.SeekStart); err != nil {
		return nil
	}
	reader := agent.BorrowReader(f)
	var long []byte
	defer func() { agent.GiveBack(reader, long) }()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		line, err := agent.ReadRecord(reader, &long)
		if n, ok := agent.SkippedRecord(err); ok {
			l.offset += n
			continue
		}
		if err != nil {
			l.whole = err == io.EOF // the writer may be in the middle of a record
			return nil
		}
		l.offset += int64(len(line))
		l.count.line(line, info.ModTime())
	}
}

// eventRollup collapses token events within a single file into 15-minute
// UTC buckets per (provider, model). 15-minute granularity is exact for
// every IANA timezone offset while shrinking what is kept by ~100x.
type eventRollup struct {
	index map[rollupKey]int
	list  []usageEvent
}

type rollupKey struct {
	slot     int64 // unix seconds truncated to 15m
	provider string
	model    string
}

func (r *eventRollup) add(ts time.Time, provider, model string, t tokens) {
	if t == (tokens{}) {
		return
	}
	cost, _ := requestCostUSD(provider, model, t)
	slotTime := ts.UTC().Truncate(15 * time.Minute)
	key := rollupKey{slot: slotTime.Unix(), provider: provider, model: model}
	if r.index == nil {
		r.index = map[rollupKey]int{}
	}
	if idx, ok := r.index[key]; ok {
		r.list[idx].tokens.add(t)
		r.list[idx].costUSD += cost
		return
	}
	r.index[key] = len(r.list)
	r.list = append(r.list, usageEvent{ts: slotTime, provider: provider, model: model, tokens: t, costUSD: cost})
}

// claudeCounter counts the requests of a Claude log. One is written in
// several records, one for each block of its reply, and again in the log of
// a conversation forked from this one, each repeating its usage.
type claudeCounter struct {
	intern func(string) string
	list   []usageEvent
}

func (c *claudeCounter) events() []usageEvent { return c.list }

func (c *claudeCounter) line(line []byte, mod time.Time) {
	if !bytes.Contains(line, []byte(`"usage"`)) || !bytes.Contains(line, []byte(`"assistant"`)) {
		return
	}
	var r struct {
		Type      string    `json:"type"`
		Timestamp time.Time `json:"timestamp"`
		RequestID string    `json:"requestId"`
		Message   struct {
			ID    string `json:"id"`
			Model string `json:"model"`
			Usage *struct {
				Input         int64 `json:"input_tokens"`
				CacheCreation int64 `json:"cache_creation_input_tokens"`
				Creation      struct {
					Hour int64 `json:"ephemeral_1h_input_tokens"`
				} `json:"cache_creation"`
				CacheRead int64 `json:"cache_read_input_tokens"`
				Output    int64 `json:"output_tokens"`
			} `json:"usage"`
		} `json:"message"`
	}
	if jsonv2.Unmarshal(line, &r) != nil || r.Type != "assistant" || r.Message.Usage == nil {
		return
	}
	u := r.Message.Usage
	hour := min(u.Creation.Hour, u.CacheCreation)
	t := tokens{input: u.Input, write5m: u.CacheCreation - hour, write1h: hour, cached: u.CacheRead, output: u.Output}
	if t == (tokens{}) {
		return
	}
	model := r.Message.Model
	if model == "" || strings.HasPrefix(model, "<") {
		model = "claude"
	}
	ev := usageEvent{
		id: requestIDOf(cmp.Or(r.Message.ID, r.RequestID)), ts: cmp.Or(r.Timestamp, mod),
		provider: "claude", model: c.intern(model), tokens: t,
	}
	// A request's records follow each other, but for a few.
	if n := len(c.list); n > 0 && ev.id != (requestID{}) && c.list[n-1].id == ev.id {
		c.list[n-1].merge(ev)
		return
	}
	c.list = append(c.list, ev)
}

// codexCounter counts a Codex rollout, whose records give the tokens of the
// whole session so far.
type codexCounter struct {
	intern func(string) string
	model  string
	total  tokens
	rollup eventRollup
}

func (c *codexCounter) events() []usageEvent { return c.rollup.list }

func (c *codexCounter) line(line []byte, mod time.Time) {
	if bytes.Contains(line, []byte(`"turn_context"`)) {
		var tc struct {
			Type    string `json:"type"`
			Payload struct {
				Model string `json:"model"`
			} `json:"payload"`
		}
		if jsonv2.Unmarshal(line, &tc) == nil && tc.Type == "turn_context" && tc.Payload.Model != "" {
			c.model = c.intern(tc.Payload.Model)
		}
		return
	}
	if !bytes.Contains(line, []byte(`"token_count"`)) {
		return
	}
	type counts struct {
		Input  int64 `json:"input_tokens"`
		Cached int64 `json:"cached_input_tokens"`
		Output int64 `json:"output_tokens"`
	}
	var r struct {
		Timestamp time.Time `json:"timestamp"`
		Payload   struct {
			Type string `json:"type"`
			Info *struct {
				Total counts `json:"total_token_usage"`
				Last  counts `json:"last_token_usage"`
			} `json:"info"`
		} `json:"payload"`
	}
	if jsonv2.Unmarshal(line, &r) != nil || r.Payload.Type != "token_count" || r.Payload.Info == nil {
		return
	}
	of := func(n counts) tokens {
		return tokens{input: max(0, n.Input-n.Cached), cached: n.Cached, output: n.Output}
	}
	used := of(r.Payload.Info.Last)
	if total := of(r.Payload.Info.Total); total.input > 0 || total.cached > 0 || total.output > 0 {
		used = total
		if was := c.total; total.input >= was.input && total.cached >= was.cached && total.output >= was.output {
			used = tokens{input: total.input - was.input, cached: total.cached - was.cached, output: total.output - was.output}
		}
		c.total = total
	}
	c.rollup.add(cmp.Or(r.Timestamp, mod), "codex", c.model, used)
}

// agyCounter counts an Antigravity transcript.
type agyCounter struct {
	intern func(string) string
	model  string
	at     time.Time // the latest time a record gave
	rollup eventRollup
}

func (c *agyCounter) events() []usageEvent { return c.rollup.list }

func (c *agyCounter) line(line []byte, mod time.Time) {
	// Fast pre-filter skips huge TOOL_RESULT / USER_INPUT lines without JSON decoding.
	if !bytes.Contains(line, []byte(`"PLANNER_RESPONSE"`)) &&
		!bytes.Contains(line, []byte(`"created_at"`)) &&
		!bytes.Contains(line, []byte(`"model"`)) &&
		!bytes.Contains(line, []byte(`"model_name"`)) {
		return
	}
	var hdr struct {
		Type      string    `json:"type"`
		CreatedAt time.Time `json:"created_at"`
		Timestamp time.Time `json:"timestamp"`
		Model     string    `json:"model"`
		ModelName string    `json:"model_name"`
		Input     int64     `json:"input_tokens"`
		Cached    int64     `json:"cache_read_tokens"`
		Output    int64     `json:"output_tokens"`
	}
	if jsonv2.Unmarshal(line, &hdr) != nil {
		return
	}
	c.at = cmp.Or(hdr.CreatedAt, c.at)
	if m := cmp.Or(hdr.Model, hdr.ModelName); m != "" {
		c.model = c.intern(m)
	}
	if hdr.Type == "PLANNER_RESPONSE" {
		c.rollup.add(cmp.Or(hdr.Timestamp, c.at, mod), "agy", c.model, tokens{input: hdr.Input, cached: hdr.Cached, output: hdr.Output})
	}
}
