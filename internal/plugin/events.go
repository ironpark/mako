package plugin

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/ironpark/mako/internal/plugin/hostapi"
	pluginmanifest "github.com/ironpark/mako/internal/plugin/manifest"
	"github.com/ironpark/mako/pkg/fsutil"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

const maxEventText = 4 << 10

// subscriptions serializes the persisted optional choices and the mailbox routes.
type subscriptions struct {
	mu       sync.Mutex
	path     string
	current  map[string]*hostapi.Subscription
	declared map[string]*hostapi.EventFilter
}

func (s *subscriptions) reset() { s.mu.Lock(); defer s.mu.Unlock(); s.current = nil; s.declared = nil }

func narrowFilter(base, filter *hostapi.EventFilter) (*hostapi.EventFilter, error) {
	if filter == nil {
		return proto.CloneOf(base), nil
	}
	out := proto.CloneOf(filter)
	for _, pair := range []struct {
		base     []string
		selected *[]string
	}{
		{base.GetScopes(), &out.Scopes}, {base.GetNodes(), &out.Nodes}, {base.GetProjects(), &out.Projects}, {base.GetSessions(), &out.Sessions}, {base.GetPathGlobs(), &out.PathGlobs},
	} {
		if len(*pair.selected) == 0 {
			*pair.selected = slices.Clone(pair.base)
			continue
		}
		for _, s := range *pair.selected {
			if len(pair.base) > 0 && !slices.Contains(pair.base, s) {
				return nil, hostErrorf(ErrInvalidArgument, "subscription filter exceeds the manifest")
			}
		}
	}
	for _, pattern := range out.PathGlobs {
		if _, err := path.Match(pattern, ""); err != nil {
			return nil, hostErrorf(ErrInvalidArgument, "invalid subscription glob %q", pattern)
		}
	}
	return out, nil
}

func (p *plugin) configureSubscriptions(m *Manifest) error {
	s := p.subs
	s.mu.Lock()
	defer s.mu.Unlock()
	var saved map[string]*hostapi.EventFilter
	b, err := os.ReadFile(s.path)
	if err == nil {
		if err = json.Unmarshal(b, &saved); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	current := make(map[string]*hostapi.Subscription)
	declared := make(map[string]*hostapi.EventFilter)
	for _, d := range m.Events {
		f := &hostapi.EventFilter{Scopes: d.Filter.Scopes, Nodes: d.Filter.Nodes, Projects: d.Filter.Projects, Sessions: d.Filter.Sessions, PathGlobs: d.Filter.PathGlobs}
		declared[d.ID] = f
		sub := &hostapi.Subscription{Id: d.ID, Topics: d.Topics, Filter: f, Enabled: !d.Optional, Wake: d.Wake, Optional: d.Optional}
		if old, ok := saved[d.ID]; ok && d.Optional {
			if narrowed, err := narrowFilter(f, old); err == nil {
				sub.Filter, sub.Enabled = narrowed, true
			}
		}
		current[d.ID] = sub
	}
	if len(saved) > 0 {
		if err := s.persist(current); err != nil {
			return err
		}
	}
	s.declared = declared
	p.installSubscriptions(current)
	return nil
}

func (s *subscriptions) persist(current map[string]*hostapi.Subscription) error {
	saved := map[string]*hostapi.EventFilter{}
	for id, sub := range current {
		if sub.Enabled && sub.Optional {
			saved[id] = sub.Filter
		}
	}
	b, err := json.Marshal(saved)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0700); err != nil {
		return err
	}
	return fsutil.Write(s.path, b)
}

func toBusFilter(f *hostapi.EventFilter) BusFilter {
	return BusFilter{f.GetScopes(), f.GetNodes(), f.GetProjects(), f.GetSessions(), f.GetPathGlobs()}
}

func (p *plugin) installSubscriptions(current map[string]*hostapi.Subscription) {
	b := p.mailbox
	b.mu.Lock()
	defer b.mu.Unlock()
	p.syncMailboxFenceLocked()
	for id := range p.subs.current {
		delete(b.subs, id)
	}
	for id, sub := range current {
		if !sub.Enabled {
			continue
		}
		var topics []string
		for _, pattern := range sub.Topics {
			topics = append(topics, pluginmanifest.ExpandTopics(pattern)...)
		}
		b.subs[id] = busSubscription{ID: id, Topics: topics, Wake: sub.Wake, Filter: toBusFilter(sub.Filter), Handle: func(ev BusEvent) error {
			p.subs.mu.Lock()
			live := p.subs.current[id] == sub
			p.subs.mu.Unlock()
			if !live {
				return nil
			}
			return p.deliverEvent(nil, ev, false)
		}}
	}
	p.subs.current = current
}

func (p *plugin) setSubscription(id string, enabled bool, filter *hostapi.EventFilter) (*hostapi.Subscription, error) {
	s := p.subs
	s.mu.Lock()
	defer s.mu.Unlock()
	old := s.current[id]
	if old == nil {
		return nil, hostErrorf(ErrNotFound, "unknown event subscription %q", id)
	}
	if !old.Optional {
		return nil, hostErrorf(ErrInvalidArgument, "event subscription %q is required", id)
	}
	next := proto.CloneOf(old)
	var err error
	next.Filter, err = narrowFilter(s.declared[id], filter)
	if err != nil {
		return nil, err
	}
	next.Enabled = enabled
	current := maps.Clone(s.current)
	current[id] = next
	if err := s.persist(current); err != nil {
		return nil, err
	}
	p.installSubscriptions(current)
	return next, nil
}
func (h *host) EventsEnableSubscription(_ context.Context, q *hostapi.EnableSubscriptionRequest) (*hostapi.EnableSubscriptionResponse, error) {
	s, err := h.p.setSubscription(q.Id, true, q.Filter)
	return &hostapi.EnableSubscriptionResponse{Subscription: s}, err
}
func (h *host) EventsDisableSubscription(_ context.Context, q *hostapi.DisableSubscriptionRequest) (*hostapi.DisableSubscriptionResponse, error) {
	s, err := h.p.setSubscription(q.Id, false, nil)
	return &hostapi.DisableSubscriptionResponse{Subscription: s}, err
}
func (h *host) EventsListSubscriptions(context.Context, *hostapi.ListSubscriptionsRequest) (*hostapi.ListSubscriptionsResponse, error) {
	s := h.p.subs
	s.mu.Lock()
	defer s.mu.Unlock()
	out := new(hostapi.ListSubscriptionsResponse)
	for _, id := range slices.Sorted(maps.Keys(s.current)) {
		out.Subscriptions = append(out.Subscriptions, s.current[id])
	}
	return out, nil
}

func (m *Manager) AgentMessage(id uint64, from, to, text string, note bool) {
	text, _ = cut(text, maxEventText)
	s := m.sessionOf(to)
	ev := BusEvent{Topic: TopicSessionMessage, Node: cmp.Or(s.GetNodeId(), m.cfg.NodeID), Scope: "session:" + to, Session: to, Project: s.GetProject(), Payload: &hostapi.AgentMessage{Id: strconv.FormatUint(id, 10), FromSessionId: from, ToSessionId: to, Text: text, Note: note}}
	m.resolveSessionProject(&ev)
	for _, p := range m.all() {
		if p.busWanted(ev.Topic) {
			p.publishBusEvent(ev)
		}
	}
}
func (m *Manager) sessionOf(id string) *hostapi.Session {
	for _, s := range m.cfg.Sessions() {
		if s.GetId() == id {
			return m.sessionProto(s)
		}
	}
	return nil
}

func (p *plugin) deliverEvent(in *instance, ev BusEvent, reload bool) error {
	e := &hostapi.PluginEvent{Id: ev.ID, SubscriptionId: ev.SubscriptionID, Scope: ev.Scope, Node: ev.Node, Project: ev.Project, Session: ev.Session, Path: ev.Path, Origin: ev.Origin, Resync: ev.Resync}
	m := e.ProtoReflect()
	fd := m.Descriptor().Fields().ByName(protoreflect.Name(hostapi.Topics[ev.Topic].Field))
	if fd == nil || ev.Payload == nil {
		return fmt.Errorf("missing payload for %s", ev.Topic)
	}
	m.Set(fd, protoreflect.ValueOfMessage(ev.Payload.ProtoReflect()))
	raw, err := protojson.Marshal(e)
	if err != nil {
		return err
	}
	bg := !p.watched()
	prevBg := p.setInBackground(bg)
	defer p.setInBackground(prevBg)
	p.resetBgDispatches()
	if in != nil {
		p.mu.Lock()
		if in.subs == 0 {
			in.dirty = true
		}
		if p.inst[in.key] != in || !in.loaded || in.subs == 0 {
			p.mu.Unlock()
			return nil
		}
		sc := ScopeContext{Locale: normalizeLocale(in.locale), View: View{Standalone: in.standaloneLocked()}, Tab: tabContextFor(in.instID, in.params)}
		p.mu.Unlock()
		scoped := p.resolveScopeForPlugin(in.scopeKey)
		scoped.Locale, scoped.View, scoped.Tab = sc.Locale, sc.View, sc.Tab
		prev := p.setActiveInstance(in.key)
		_, err = p.invokeMailboxHandler("blockEvent", in.id, runtimeStateKey(in.scopeKey, in.instID), marshalScopeContext(scoped), string(raw))
		p.setActiveInstance(prev)
		if reload {
			p.pendingReloads = append(p.pendingReloads, &hostapi.BlockInstance{BlockId: in.id, Scope: in.scopeKey, InstanceId: in.instID})
		}
	} else {
		_, err = p.invokeMailboxHandler("pluginEvents", marshalScopeContext(p.resolveScopeForPlugin(ev.Scope)), "["+string(raw)+"]")
	}
	dispatches := p.takeBgDispatches()
	done := p.drainEffects()
	if bg || len(dispatches) > 0 {
		p.notifyBackgroundDispatches(dispatches, done.GetToast())
	}
	if in != nil {
		p.afterBlockEvent(in.key)
	} else {
		p.afterCall(ev.Scope)
	}
	return err
}

func (p *plugin) reconcileBlockSubscriptions(ctx context.Context, in *instance, subs []*hostapi.BlockSubscription) error {
	prefix := "block:" + in.key + "\x00"
	routes := map[string]busSubscription{}
	desired := map[watcherHandleID]bool{}
	p.mu.Lock()
	gen := in.mountGen
	p.mu.Unlock()
	if t := tokenFromContext(ctx); t != nil {
		gen = t.record.MountGen
	}
	closedLocked := func() bool {
		return p.inst[in.key] != in || in.mountGen != gen || (gen != 0 && in.subs == 0)
	}
	committed := false
	var acquired []watcherHandleID
	defer func() {
		if !committed {
			for _, id := range acquired {
				p.m.watcherRegistry().Release(id)
			}
		}
	}()
	sc := p.resolveScopeForPlugin(in.scopeKey)
	scopes := []string{"", in.scopeKey}
	if sc.ProjectID != "" {
		scopes = append(scopes, "project:"+sc.ProjectID)
	}
	if sc.SpaceID != "" {
		scopes = append(scopes, "space:"+sc.SpaceID)
	}
	for i, sub := range subs {
		if sub == nil {
			return errors.New("empty block subscription")
		}
		topics := pluginmanifest.ExpandTopics(sub.Topic)
		if len(topics) == 0 {
			return fmt.Errorf("unknown topic %q", sub.Topic)
		}
		id := prefix + strconv.Itoa(i)
		for _, topic := range topics {
			if !p.hasGrant(hostapi.Topics[topic].Permission) {
				return hostErrorf(ErrPermissionDenied, "topic %s requires %s", topic, hostapi.Topics[topic].Permission)
			}
		}
		for _, glob := range sub.GetFilter().GetPathGlobs() {
			if _, err := path.Match(glob, ""); err != nil {
				return hostErrorf(ErrInvalidArgument, "invalid event path glob %q: %w", glob, err)
			}
		}
		filter := toBusFilter(sub.Filter)
		spec := &blockRoute{instance: in, generation: gen, declaration: sub, inheritedScopes: scopes}
		route := busSubscription{ID: id, Topics: topics, Filter: filter, block: spec, Handle: func(ev BusEvent) error {
			b := p.mailbox
			b.mu.Lock()
			current := b.subs[id].block == spec
			b.mu.Unlock()
			if !current {
				return nil
			}
			p.mu.Lock()
			mounted := p.inst[in.key] == in && in.mountGen == gen
			p.mu.Unlock()
			if !mounted {
				return nil
			}
			return p.deliverEvent(in, ev, sub.Reload)
		}}
		if slices.Contains(topics, "git.changed") {
			if p.m.cfg.Git == nil {
				return ErrGitUnavailable
			}
			target := cmp.Or(sub.Target, in.scopeKey)
			req := &hostapi.GitTarget{Scope: target}
			if filepath.IsAbs(target) {
				req = &hostapi.GitTarget{Path: target}
			}
			watch := &watcherSubscription{plugin: p, instanceKey: in.key}
			// Each physical watcher notifies each owner; address only that mount.
			notify := func(resync bool) {
				ev := BusEvent{Topic: "git.changed", Scope: in.scopeKey, Path: watch.target.Path, Node: watch.target.Node, Resync: resync, Payload: &hostapi.GitChanged{}, InstallID: watch.installID, AuthEpoch: watch.authEpoch}
				p.routeBlockGitEvent(prefix, ev)
			}
			watch.onChange = func() { notify(false) }
			watch.onResync = func() { notify(true) }
			owner, err := p.m.watcherRegistry().watchGit(ctx, watch, req)
			if err != nil {
				p.mu.Lock()
				closed := closedLocked()
				p.mu.Unlock()
				if closed {
					// A concurrent unmount abandons these effects; its next load will retry.
					return ctx.Err()
				}
				return err
			}
			if owner == watch {
				acquired = append(acquired, owner.id)
			}
			spec.target = owner.target
			desired[owner.id] = true
		}
		routes[id] = route
	}
	p.mu.Lock()
	if closedLocked() {
		p.mu.Unlock()
		return ctx.Err()
	}
	b := p.mailbox
	b.mu.Lock()
	p.syncMailboxFenceLocked()
	for id, old := range b.subs {
		if !strings.HasPrefix(id, prefix) {
			continue
		}
		next, ok := routes[id]
		if ok && old.block != nil && old.block.instance == in && old.block.generation == gen && old.block.target == next.block.target && slices.Equal(old.block.inheritedScopes, scopes) && proto.Equal(old.block.declaration, next.block.declaration) {
			routes[id] = old
		} else {
			b.removeBlockRouteLocked(old)
		}
	}
	maps.Copy(b.subs, routes)
	committed = true
	b.mu.Unlock()
	p.mu.Unlock()
	p.gitWatchMu.Lock()
	var obsolete []watcherHandleID
	for _, w := range p.gitWatches {
		if w.instanceKey == in.key && !desired[w.id] {
			obsolete = append(obsolete, w.id)
		}
	}
	p.gitWatchMu.Unlock()
	for _, id := range obsolete {
		p.m.watcherRegistry().Release(id)
	}
	return nil
}

func (p *plugin) routeBlockGitEvent(prefix string, ev BusEvent) {
	var routes []busSubscription
	b := p.mailbox
	b.mu.Lock()
	for id, s := range b.subs {
		if strings.HasPrefix(id, prefix) && s.matches(ev) {
			routes = append(routes, s)
		}
	}
	b.mu.Unlock()
	for _, s := range routes {
		p.routeMailboxEvent(ev, &s)
	}
}

func (p *plugin) settingChanged(scope, key string) {
	p.publishBusEvent(BusEvent{Topic: "settings.changed", Scope: scope, Payload: &hostapi.SettingsChanged{Key: key}})
}
