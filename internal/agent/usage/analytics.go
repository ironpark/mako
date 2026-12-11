package usage

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// AnalyticsRoot identifies an agent's log root directory to scan.
type AnalyticsRoot struct {
	Agent   string
	RootDir string
}

// LiveSessionUsage represents an active or stored Mako session whose usage
// may not have an on-disk JSONL transcript (e.g., ACP or OMP RPC).
type LiveSessionUsage struct {
	Agent     string
	LogPath   string
	Timestamp time.Time
	Usage     *protocol.Usage
}

type usageEvent struct {
	ts       time.Time
	provider string
	model    string
	input    int64
	cached   int64
	output   int64
	costUSD  float64
}

type cachedFileEvents struct {
	size    int64
	modNano int64
	events  []usageEvent
}

// AnalyticsScanner incrementally scans agent transcript logs and caches
// per-file token events by (size, modTime).
type AnalyticsScanner struct {
	mu    sync.Mutex
	files map[string]cachedFileEvents
}

// NewAnalyticsScanner returns an initialized AnalyticsScanner.
func NewAnalyticsScanner() *AnalyticsScanner {
	return &AnalyticsScanner{
		files: map[string]cachedFileEvents{},
	}
}

// Scan aggregates usage across roots and fallback liveSessions for period
// ("daily", "weekly", or "monthly").
func (s *AnalyticsScanner) Scan(now time.Time, period string, roots []AnalyticsRoot, liveSessions []LiveSessionUsage) *protocol.UsageAnalytics {
	period = normalizePeriod(period)
	buckets, bucketIndex := buildTimeBuckets(now, period)
	startTime := bucketWindowStart(now, period)

	scannedPaths := map[string]bool{}
	var allEvents []usageEvent
	var filesScanned int64

	for _, root := range roots {
		if root.RootDir == "" {
			continue
		}
		for _, path := range discoverAgentLogs(root.Agent, root.RootDir) {
			clean := filepath.Clean(path)
			if scannedPaths[clean] {
				continue
			}
			scannedPaths[clean] = true
			evs, ok := s.scanFile(root.Agent, clean)
			if ok {
				filesScanned++
				allEvents = append(allEvents, evs...)
			}
		}
	}

	for _, ls := range liveSessions {
		if ls.Usage == nil {
			continue
		}
		if ls.LogPath != "" && scannedPaths[filepath.Clean(ls.LogPath)] {
			continue
		}
		if ls.Usage.GetInput() == 0 && ls.Usage.GetCachedInput() == 0 && ls.Usage.GetOutput() == 0 && ls.Usage.GetCostUsd() == 0 {
			continue
		}
		ts := ls.Timestamp
		if ts.IsZero() {
			ts = now
		}
		allEvents = append(allEvents, usageEvent{
			ts:       ts,
			provider: ls.Agent,
			model:    cmp.Or(ls.Usage.GetModel(), ls.Agent),
			input:    ls.Usage.GetInput(),
			cached:   ls.Usage.GetCachedInput(),
			output:   ls.Usage.GetOutput(),
			costUSD:  ls.Usage.GetCostUsd(),
		})
	}

	type modelKey struct{ provider, model string }
	modelAgg := map[modelKey]*protocol.UsageModelShare{}
	bucketProviders := make([]map[string]*protocol.UsageProviderTokens, len(buckets))
	for i := range bucketProviders {
		bucketProviders[i] = map[string]*protocol.UsageProviderTokens{}
	}

	var totalIn, totalCached, totalOut int64
	var totalCost float64

	for _, ev := range allEvents {
		if ev.ts.Before(startTime) {
			continue
		}
		key := bucketKeyForTime(ev.ts.In(now.Location()), period)
		bi, ok := bucketIndex[key]
		if !ok {
			continue
		}
		prov := cmp.Or(strings.TrimSpace(ev.provider), "unknown")
		model := cmp.Or(strings.TrimSpace(ev.model), prov)
		cost := ev.costUSD
		if cost <= 0 {
			cost, _ = EstimateAPICostUSD(prov, model, ev.input, ev.cached, ev.output)
		}

		totalIn += ev.input
		totalCached += ev.cached
		totalOut += ev.output
		totalCost += cost

		pt := bucketProviders[bi][prov]
		if pt == nil {
			pt = &protocol.UsageProviderTokens{Provider: prov}
			bucketProviders[bi][prov] = pt
		}
		pt.Input += ev.input
		pt.CachedInput += ev.cached
		pt.Output += ev.output
		pt.ApiCostUsd += cost

		mk := modelKey{prov, model}
		ms := modelAgg[mk]
		if ms == nil {
			ms = &protocol.UsageModelShare{Provider: prov, Model: model}
			modelAgg[mk] = ms
		}
		ms.Input += ev.input
		ms.CachedInput += ev.cached
		ms.Output += ev.output
		ms.ApiCostUsd += cost
	}

	for i, pm := range bucketProviders {
		provs := make([]*protocol.UsageProviderTokens, 0, len(pm))
		for _, pt := range pm {
			provs = append(provs, pt)
		}
		slices.SortFunc(provs, func(a, b *protocol.UsageProviderTokens) int {
			return cmp.Compare(a.GetProvider(), b.GetProvider())
		})
		buckets[i].Providers = provs
	}

	totalTokens := totalIn + totalCached + totalOut
	models := make([]*protocol.UsageModelShare, 0, len(modelAgg))
	for _, ms := range modelAgg {
		mTokens := ms.Input + ms.CachedInput + ms.Output
		if totalTokens > 0 {
			ms.SharePct = float64(mTokens) * 100.0 / float64(totalTokens)
		}
		models = append(models, ms)
	}
	slices.SortFunc(models, func(a, b *protocol.UsageModelShare) int {
		at := a.Input + a.CachedInput + a.Output
		bt := b.Input + b.CachedInput + b.Output
		if at != bt {
			return cmp.Compare(bt, at)
		}
		if a.ApiCostUsd != b.ApiCostUsd {
			return cmp.Compare(b.ApiCostUsd, a.ApiCostUsd)
		}
		return cmp.Compare(a.Model, b.Model)
	})

	return &protocol.UsageAnalytics{
		Period:           period,
		Buckets:          buckets,
		Models:           models,
		TotalInput:       totalIn,
		TotalCachedInput: totalCached,
		TotalOutput:      totalOut,
		TotalApiCostUsd:  totalCost,
		SessionsScanned:  filesScanned,
	}
}

func normalizePeriod(period string) string {
	switch strings.ToLower(strings.TrimSpace(period)) {
	case "weekly":
		return "weekly"
	case "monthly":
		return "monthly"
	default:
		return "daily"
	}
}

func buildTimeBuckets(now time.Time, period string) ([]*protocol.UsageTimeBucket, map[string]int) {
	loc := now.Location()
	localNow := now.In(loc)
	var buckets []*protocol.UsageTimeBucket
	idx := map[string]int{}

	switch period {
	case "weekly":
		const n = 12
		// Start of current ISO week (Monday).
		wd := (int(localNow.Weekday()) + 6) % 7
		thisWeek := time.Date(localNow.Year(), localNow.Month(), localNow.Day()-wd, 0, 0, 0, 0, loc)
		for i := n - 1; i >= 0; i-- {
			d := thisWeek.AddDate(0, 0, -7*i)
			k := bucketKeyForTime(d, period)
			idx[k] = len(buckets)
			buckets = append(buckets, &protocol.UsageTimeBucket{
				Key:   k,
				Label: d.Format("01/02"),
			})
		}
	case "monthly":
		const n = 12
		thisMonth := time.Date(localNow.Year(), localNow.Month(), 1, 0, 0, 0, 0, loc)
		for i := n - 1; i >= 0; i-- {
			d := thisMonth.AddDate(0, -i, 0)
			k := bucketKeyForTime(d, period)
			idx[k] = len(buckets)
			buckets = append(buckets, &protocol.UsageTimeBucket{
				Key:   k,
				Label: d.Format("Jan"),
			})
		}
	default: // daily
		const n = 14
		today := time.Date(localNow.Year(), localNow.Month(), localNow.Day(), 0, 0, 0, 0, loc)
		for i := n - 1; i >= 0; i-- {
			d := today.AddDate(0, 0, -i)
			k := bucketKeyForTime(d, period)
			idx[k] = len(buckets)
			buckets = append(buckets, &protocol.UsageTimeBucket{
				Key:   k,
				Label: d.Format("01/02"),
			})
		}
	}
	return buckets, idx
}

func bucketWindowStart(now time.Time, period string) time.Time {
	loc := now.Location()
	localNow := now.In(loc)
	switch period {
	case "weekly":
		wd := (int(localNow.Weekday()) + 6) % 7
		return time.Date(localNow.Year(), localNow.Month(), localNow.Day()-wd, 0, 0, 0, 0, loc).AddDate(0, 0, -7*11)
	case "monthly":
		return time.Date(localNow.Year(), localNow.Month(), 1, 0, 0, 0, 0, loc).AddDate(0, -11, 0)
	default:
		return time.Date(localNow.Year(), localNow.Month(), localNow.Day(), 0, 0, 0, 0, loc).AddDate(0, 0, -13)
	}
}

func bucketKeyForTime(t time.Time, period string) string {
	switch period {
	case "weekly":
		yr, wk := t.ISOWeek()
		return fmt.Sprintf("%04d-W%02d", yr, wk)
	case "monthly":
		return t.Format("2006-01")
	default:
		return t.Format("2006-01-02")
	}
}

func discoverAgentLogs(agentName, root string) []string {
	switch agentName {
	case "claude":
		matches, _ := filepath.Glob(filepath.Join(root, "projects", "*", "*.jsonl"))
		return matches
	case "codex":
		var out []string
		sessionsDir := filepath.Join(root, "sessions")
		_ = filepath.WalkDir(sessionsDir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if !d.IsDir() && strings.HasPrefix(d.Name(), "rollout-") && strings.HasSuffix(d.Name(), ".jsonl") {
				out = append(out, path)
			}
			return nil
		})
		return out
	case "agy":
		matches, _ := filepath.Glob(filepath.Join(root, "brain", "*", ".system_generated", "logs", "transcript_full.jsonl"))
		return matches
	default:
		return nil
	}
}

func (s *AnalyticsScanner) scanFile(agentName, path string) ([]usageEvent, bool) {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return nil, false
	}
	size := info.Size()
	modNano := info.ModTime().UnixNano()

	s.mu.Lock()
	if cached, ok := s.files[path]; ok && cached.size == size && cached.modNano == modNano {
		evs := cached.events
		s.mu.Unlock()
		return evs, true
	}
	s.mu.Unlock()

	var evs []usageEvent
	switch agentName {
	case "claude":
		evs = parseClaudeLogEvents(path, info.ModTime())
	case "codex":
		evs = parseCodexLogEvents(path, info.ModTime())
	case "agy":
		evs = parseAgyLogEvents(path, info.ModTime())
	}

	s.mu.Lock()
	s.files[path] = cachedFileEvents{size: size, modNano: modNano, events: evs}
	s.mu.Unlock()
	return evs, true
}

func parseClaudeLogEvents(path string, fallbackTS time.Time) []usageEvent {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()

	reader := agent.BorrowReader(f)
	var long []byte
	defer func() { agent.GiveBack(reader, long) }()

	var seen agent.Seen
	var events []usageEvent
	for {
		line, err := agent.ReadRecord(reader, &long)
		if _, ok := agent.SkippedRecord(err); ok {
			continue
		}
		if err != nil {
			break
		}
		if !bytes.Contains(line, []byte(`"usage"`)) {
			continue
		}
		var r struct {
			Type      string    `json:"type"`
			Timestamp time.Time `json:"timestamp"`
			Message   struct {
				ID    string `json:"id"`
				Model string `json:"model"`
				Usage *struct {
					Input         int64 `json:"input_tokens"`
					CacheCreation int64 `json:"cache_creation_input_tokens"`
					CacheRead     int64 `json:"cache_read_input_tokens"`
					Output        int64 `json:"output_tokens"`
				} `json:"usage"`
			} `json:"message"`
		}
		if json.Unmarshal(line, &r) != nil || r.Type != "assistant" || r.Message.Usage == nil {
			continue
		}
		if r.Message.ID != "" && !seen.Add(r.Message.ID) {
			continue
		}
		ts := r.Timestamp
		if ts.IsZero() {
			ts = fallbackTS
		}
		model := r.Message.Model
		if model == "" || strings.HasPrefix(model, "<") {
			model = "claude"
		}
		u := r.Message.Usage
		if u.Input == 0 && u.CacheCreation == 0 && u.CacheRead == 0 && u.Output == 0 {
			continue
		}
		events = append(events, usageEvent{
			ts:       ts,
			provider: "claude",
			model:    model,
			input:    u.Input + u.CacheCreation,
			cached:   u.CacheRead,
			output:   u.Output,
		})
	}
	return events
}

func parseCodexLogEvents(path string, fallbackTS time.Time) []usageEvent {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()

	reader := agent.BorrowReader(f)
	var long []byte
	defer func() { agent.GiveBack(reader, long) }()

	curModel := "codex"
	var prevIn, prevCached, prevOut int64
	var events []usageEvent

	for {
		line, err := agent.ReadRecord(reader, &long)
		if _, ok := agent.SkippedRecord(err); ok {
			continue
		}
		if err != nil {
			break
		}
		if bytes.Contains(line, []byte(`"turn_context"`)) {
			var tc struct {
				Type    string `json:"type"`
				Payload struct {
					Model string `json:"model"`
				} `json:"payload"`
			}
			if json.Unmarshal(line, &tc) == nil && tc.Type == "turn_context" && tc.Payload.Model != "" {
				curModel = tc.Payload.Model
			}
			continue
		}
		if !bytes.Contains(line, []byte(`"token_count"`)) {
			continue
		}
		type tokens struct {
			Input  int64 `json:"input_tokens"`
			Cached int64 `json:"cached_input_tokens"`
			Output int64 `json:"output_tokens"`
		}
		var r struct {
			Timestamp time.Time `json:"timestamp"`
			Payload   struct {
				Type string `json:"type"`
				Info *struct {
					Total tokens `json:"total_token_usage"`
					Last  tokens `json:"last_token_usage"`
				} `json:"info"`
			} `json:"payload"`
		}
		if json.Unmarshal(line, &r) != nil || r.Payload.Type != "token_count" || r.Payload.Info == nil {
			continue
		}
		tot := r.Payload.Info.Total
		totIn := max(0, tot.Input-tot.Cached)
		var dIn, dCached, dOut int64
		if totIn > 0 || tot.Cached > 0 || tot.Output > 0 {
			if totIn >= prevIn && tot.Cached >= prevCached && tot.Output >= prevOut {
				dIn = totIn - prevIn
				dCached = tot.Cached - prevCached
				dOut = tot.Output - prevOut
			} else {
				dIn, dCached, dOut = totIn, tot.Cached, tot.Output
			}
			prevIn, prevCached, prevOut = totIn, tot.Cached, tot.Output
		} else {
			last := r.Payload.Info.Last
			dIn = max(0, last.Input-last.Cached)
			dCached = last.Cached
			dOut = last.Output
		}
		if dIn == 0 && dCached == 0 && dOut == 0 {
			continue
		}
		ts := r.Timestamp
		if ts.IsZero() {
			ts = fallbackTS
		}
		events = append(events, usageEvent{
			ts:       ts,
			provider: "codex",
			model:    curModel,
			input:    dIn,
			cached:   dCached,
			output:   dOut,
		})
	}
	return events
}

func parseAgyLogEvents(path string, fallbackTS time.Time) []usageEvent {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()

	reader := agent.BorrowReader(f)
	var long []byte
	defer func() { agent.GiveBack(reader, long) }()

	sessionTS := fallbackTS
	curModel := "gemini"
	var events []usageEvent

	for {
		line, err := agent.ReadRecord(reader, &long)
		if _, ok := agent.SkippedRecord(err); ok {
			continue
		}
		if err != nil {
			break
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
		if json.Unmarshal(line, &hdr) != nil {
			continue
		}
		if !hdr.CreatedAt.IsZero() {
			sessionTS = hdr.CreatedAt
		}
		if m := cmp.Or(hdr.Model, hdr.ModelName); m != "" {
			curModel = m
		}
		if hdr.Type != "PLANNER_RESPONSE" || (hdr.Input == 0 && hdr.Cached == 0 && hdr.Output == 0) {
			continue
		}
		ts := hdr.Timestamp
		if ts.IsZero() {
			ts = sessionTS
		}
		events = append(events, usageEvent{
			ts:       ts,
			provider: "agy",
			model:    curModel,
			input:    hdr.Input,
			cached:   hdr.Cached,
			output:   hdr.Output,
		})
	}
	return events
}
