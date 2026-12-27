package usage

import (
	"cmp"
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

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

// tokens are what a request, or several added up, took and gave.
type tokens struct{ input, cached, output int64 }

func (t *tokens) add(o tokens) {
	t.input += o.input
	t.cached += o.cached
	t.output += o.output
}

// usageEvent is what a log says was used at a time: by one request, when
// it has the provider's ID, or by a slot's requests rolled up.
type usageEvent struct {
	id       requestID
	ts       time.Time
	provider string
	model    string
	tokens   tokens
	costUSD  float64
}

// AnalyticsScanner scans agents' logs as they grow, keeping what each said
// so far, and adds their usage up.
type AnalyticsScanner struct {
	busy   chan struct{} // holds a value during a scan, which has the rest
	files  map[string]*logScan
	models map[string]string
}

// NewAnalyticsScanner returns an initialized AnalyticsScanner.
func NewAnalyticsScanner() *AnalyticsScanner {
	return &AnalyticsScanner{
		busy:   make(chan struct{}, 1),
		files:  map[string]*logScan{},
		models: map[string]string{},
	}
}

func (s *AnalyticsScanner) internModel(m string) string {
	if existing, ok := s.models[m]; ok {
		return existing
	}
	if len(s.models) < 1024 {
		s.models[m] = m
	}
	return m
}

// Scan aggregates usage across roots and fallback liveSessions for period
// ("daily", "weekly", or "monthly"). One scan runs at a time: another waits
// for it, and then has only what the logs gained since to read. A scan
// stopped by ctx leaves what it read to the next.
func (s *AnalyticsScanner) Scan(ctx context.Context, now time.Time, period string, roots []AnalyticsRoot, liveSessions []LiveSessionUsage) (*protocol.UsageAnalytics, error) {
	select {
	case s.busy <- struct{}{}:
		defer func() { <-s.busy }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	period = normalizePeriod(period)
	buckets, bucketIndex := buildTimeBuckets(now, period)
	startTime := bucketWindowStart(now, period)
	loc := now.Location()

	type modelKey struct{ provider, model string }
	modelAgg := map[modelKey]*protocol.UsageModelShare{}
	bucketProviders := make([]map[string]*protocol.UsageProviderTokens, len(buckets))
	for i := range bucketProviders {
		bucketProviders[i] = map[string]*protocol.UsageProviderTokens{}
	}

	var total tokens
	var totalCost float64

	addEvent := func(ev usageEvent) {
		if ev.ts.Before(startTime) {
			return
		}
		key := bucketKeyForTime(ev.ts.In(loc), period)
		bi, ok := bucketIndex[key]
		if !ok {
			return
		}
		prov := cmp.Or(strings.TrimSpace(ev.provider), "unknown")
		model := cmp.Or(strings.TrimSpace(ev.model), prov)
		cost := ev.costUSD
		if cost <= 0 {
			cost, _ = EstimateAPICostUSD(prov, model, ev.tokens.input, ev.tokens.cached, ev.tokens.output)
		}

		total.add(ev.tokens)
		totalCost += cost

		pt := bucketProviders[bi][prov]
		if pt == nil {
			pt = &protocol.UsageProviderTokens{Provider: prov}
			bucketProviders[bi][prov] = pt
		}
		pt.Input += ev.tokens.input
		pt.CachedInput += ev.tokens.cached
		pt.Output += ev.tokens.output
		pt.ApiCostUsd += cost

		mk := modelKey{prov, model}
		ms := modelAgg[mk]
		if ms == nil {
			ms = &protocol.UsageModelShare{Provider: prov, Model: model}
			modelAgg[mk] = ms
		}
		ms.Input += ev.tokens.input
		ms.CachedInput += ev.tokens.cached
		ms.Output += ev.tokens.output
		ms.ApiCostUsd += cost
	}

	scannedPaths := map[string]bool{}
	var sessionsScanned int64
	// The requests of every log, each once: a conversation forked, or
	// continued by a subagent, has its requests in several.
	var requests []usageEvent
	byID := map[requestID]int{}

	for _, root := range roots {
		if root.RootDir == "" {
			continue
		}
		for _, log := range discoverAgentLogs(root.Agent, root.RootDir) {
			if scannedPaths[log.path] {
				continue
			}
			scannedPaths[log.path] = true
			events, ok, err := s.scanFile(ctx, root.Agent, log.path, startTime)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
			if !log.subagent {
				sessionsScanned++
			}
			for _, ev := range events {
				if ev.ts.Before(startTime) {
					continue
				}
				if ev.id == (requestID{}) {
					addEvent(ev)
				} else if i, ok := byID[ev.id]; ok {
					requests[i].merge(ev)
				} else {
					byID[ev.id] = len(requests)
					requests = append(requests, ev)
				}
			}
		}
	}
	for _, ev := range requests {
		addEvent(ev)
	}

	// Prune what is kept of deleted log files so memory cannot grow unboundedly.
	for path := range s.files {
		if !scannedPaths[path] {
			delete(s.files, path)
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
		addEvent(usageEvent{
			ts:       ts,
			provider: ls.Agent,
			model:    cmp.Or(ls.Usage.GetModel(), ls.Agent),
			tokens:   tokens{input: ls.Usage.GetInput(), cached: ls.Usage.GetCachedInput(), output: ls.Usage.GetOutput()},
			costUSD:  ls.Usage.GetCostUsd(),
		})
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

	totalTokens := total.input + total.cached + total.output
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
		TotalInput:       total.input,
		TotalCachedInput: total.cached,
		TotalOutput:      total.output,
		TotalApiCostUsd:  totalCost,
		SessionsScanned:  sessionsScanned,
	}, nil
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
