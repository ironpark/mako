package plugin

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// Inspect reports the same status as List and snapshots each activity store
// under its own lock. Inspection never starts the guest or a watcher or job worker.
func (m *Manager) Inspect(id string) (*protocol.PluginInspection, error) {
	p, ok := m.plugin(id)
	if !ok || !p.listed() {
		return nil, noPlugin(id)
	}
	out := &protocol.PluginInspection{Plugin: p.info()}
	out.Mailbox, out.Subscriptions = p.inspectMailbox()
	out.Subscriptions = append(out.Subscriptions, p.subs.inspect()...)
	slices.SortFunc(out.Subscriptions, func(a, b *protocol.PluginSubscriptionInspection) int {
		return strings.Compare(a.Id, b.Id)
	})
	out.Watchers = p.inspectWatchers()
	if jobs := p.jobReg.Load(); jobs != nil {
		out.Jobs = jobs.inspect()
	}
	return out, nil
}

func (s *subscriptions) inspect() []*protocol.PluginSubscriptionInspection {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*protocol.PluginSubscriptionInspection
	for _, sub := range s.current {
		out = append(out, &protocol.PluginSubscriptionInspection{
			Id: sub.Id, Source: "manifest", Topics: slices.Clone(sub.Topics),
			Enabled: sub.Enabled, Optional: sub.Optional, Wake: sub.Wake,
			Filter: inspectFilter(toBusFilter(sub.Filter)),
		})
	}
	return out
}

func inspectFilter(f BusFilter) *protocol.PluginSubscriptionFilter {
	return &protocol.PluginSubscriptionFilter{
		Scopes: slices.Clone(f.Scopes), Nodes: slices.Clone(f.Nodes), Projects: slices.Clone(f.Projects),
		Sessions: slices.Clone(f.Sessions), PathGlobs: slices.Clone(f.PathGlobs),
	}
}

func (p *plugin) inspectMailbox() (*protocol.PluginMailboxStats, []*protocol.PluginSubscriptionInspection) {
	b := p.mailbox
	b.mu.Lock()
	defer b.mu.Unlock()
	p.syncMailboxFenceLocked()
	var subs []*protocol.PluginSubscriptionInspection
	for _, route := range b.subs {
		if route.block != nil {
			in := route.block.instance
			subs = append(subs, &protocol.PluginSubscriptionInspection{
				Id: route.ID, Source: "block", Topics: slices.Clone(route.Topics),
				Enabled: true, Wake: route.Wake, Filter: inspectFilter(route.Filter),
				Block: in.id, InstanceKey: in.key,
			})
		}
	}
	stats := &protocol.PluginMailboxStats{
		MergedCount: b.stats.MergedCount, DroppedCount: b.stats.DroppedCount, ResyncCount: b.stats.ResyncCount,
		QueuedMerged: uint64(b.mergedKeys),
	}
	for _, n := range b.ordered {
		stats.QueuedOrdered += uint64(n)
	}
	stats.QueuedGuaranteed = b.stats.QueuedCount - stats.QueuedOrdered - stats.QueuedMerged
	for _, failures := range b.failures {
		if failures >= p.m.lim.Failures {
			stats.BrokenHandlers++
		}
	}
	return stats, subs
}

func (p *plugin) inspectWatchers() []*protocol.PluginWatcherInspection {
	p.gitWatchMu.Lock()
	defer p.gitWatchMu.Unlock()
	var out []*protocol.PluginWatcherInspection
	for _, sub := range p.gitWatches {
		key := sub.id.key
		out = append(out, &protocol.PluginWatcherInspection{
			Kind: key.Kind, Node: key.Node, Path: key.Path, InstanceKey: sub.instanceKey,
			StartedAtMs: inspectTime(sub.started),
		})
	}
	slices.SortFunc(out, func(a, b *protocol.PluginWatcherInspection) int {
		return cmp.Or(strings.Compare(a.Kind, b.Kind), strings.Compare(a.Node, b.Node),
			strings.Compare(a.Path, b.Path), strings.Compare(a.InstanceKey, b.InstanceKey))
	})
	return out
}

func (r *jobRegistry) inspect() []*protocol.PluginJobInspection {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.syncFenceLocked()
	r.trimLocked()
	var out []*protocol.PluginJobInspection
	add := func(j *JobRecord, store string) {
		job := &protocol.PluginJobInspection{
			JobId: j.ID, Kind: strings.ToLower(strings.TrimPrefix(j.Kind.String(), "JOB_KIND_")),
			Status: strings.ToLower(strings.TrimPrefix(j.Status.String(), "JOB_STATUS_")), Store: store, Tag: j.Tag,
			OriginBlock: j.Origin.BlockID, OriginScope: j.Origin.Scope,
			CreatedAtMs: inspectTime(j.CreatedAt), FinishedAtMs: inspectTime(j.FinishedAt),
		}
		if j.Err != nil {
			job.ErrorCode, job.ErrorMessage = string(j.Err.Code), j.Err.Error()
		}
		out = append(out, job)
	}
	for _, j := range r.active {
		add(j, "active")
	}
	for _, j := range r.undelivered {
		add(j, "undelivered")
	}
	for _, j := range r.history {
		add(j, "history")
	}
	slices.SortFunc(out, func(a, b *protocol.PluginJobInspection) int {
		return cmp.Or(cmp.Compare(a.CreatedAtMs, b.CreatedAtMs), strings.Compare(a.JobId, b.JobId))
	})
	return out
}

func inspectTime(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}
