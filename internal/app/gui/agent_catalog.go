package gui

import (
	"context"
	"errors"
	"maps"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/ggui/ui"
	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/acp"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func equalCatalogMaps(a, b map[string][]*protocol.AgentModel) bool {
	return maps.EqualFunc(a, b, func(xs, ys []*protocol.AgentModel) bool {
		return slices.EqualFunc(xs, ys, func(x, y *protocol.AgentModel) bool { return proto.Equal(x, y) })
	})
}

func (m *model) isConfiguredACP(agentName string) bool {
	for _, r := range signal.Peek(m.settings.AgentDraft) {
		if !r.IsProfile && r.Agent == agentName {
			return r.Protocol == agentspec.ProtocolACP
		}
	}
	return agentspec.IsACP(agentName, m.cfg.Agents)
}

func (m *model) ensureAgentCatalog(agentName string) {
	if agentName == "" {
		return
	}
	if len(signal.Peek(m.settings.AgentCatalogs)[agentName]) > 0 {
		return
	}
	if m.settings.catalogAskedFor(agentName) {
		return
	}
	isACP := m.isConfiguredACP(agentName)
	if isACP {
		// Wait until a newly drafted ACP agent is saved in config before marking
		// catalogAsked, otherwise the daemon returns empty before save and the
		// saved agent would never be queried afterwards.
		if !agentspec.IsACP(agentName, m.cfg.Agents) {
			return
		}
	} else {
		entry, ok := registry.Lookup(agentName)
		if !ok {
			return
		}
		if _, hasCat := entry.Driver.(agent.ModelCatalog); !hasCat {
			if _, hasModels := entry.Driver.(agent.Models); !hasModels {
				return
			}
		}
	}
	m.settings.markCatalogAsked(agentName)
	m.loadAgentCatalog(agentName, false)
}

func (m *model) loadAgentCatalog(agentName string, refresh bool) {
	if agentName == "" {
		return
	}
	reqGen := m.settings.catalogGenFor(agentName)
	m.settings.markCatalogAsked(agentName)
	if refresh {
		m.setCatalogLoading(agentName, true)
	}
	linked := m.link != nil && m.link.isLinked()
	cfgAgents := maps.Clone(m.cfg.Agents)
	isACP := m.isConfiguredACP(agentName)
	isolate := signal.Peek(m.settings.IsolateHome)
	signal.Async(func() ([]*protocol.AgentModel, error) {
		// Longer than the daemon's 15s ACP catalog probe timeout so slow CLIs
		// (npx/uvx first run) finish cleanly without racing the GUI deadline.
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		if linked {
			c, err := m.link.client(ctx)
			if err == nil {
				res, err := c.ListAgentModels(ctx, &protocol.ListAgentModels{Agent: agentName, Refresh: refresh})
				if err == nil {
					return res.GetModels(), nil
				}
				if isACP {
					return nil, err
				}
			} else if isACP {
				return nil, err
			}
		}
		return localAgentCatalog(ctx, agentName, isolate, cfgAgents, refresh)
	}, func(models []*protocol.AgentModel, err error) {
		if m.settings.catalogGenFor(agentName) != reqGen {
			return
		}
		if refresh {
			m.setCatalogLoading(agentName, false)
		}
		if err != nil {
			if refresh {
				m.toaster.Push(ui.Toast(Tf("Could not load %s models", agentName), err.Error()).Destructive())
			}
			return
		}
		signal.Update(m.settings.AgentCatalogs, func(prev map[string][]*protocol.AgentModel) map[string][]*protocol.AgentModel {
			next := maps.Clone(prev)
			if next == nil {
				next = map[string][]*protocol.AgentModel{}
			}
			next[agentName] = models
			return next
		})
	})
}

func (m *model) setCatalogLoading(agentName string, loading bool) {
	signal.Update(m.settings.AgentCatalogLoading, func(prev map[string]bool) map[string]bool {
		next := maps.Clone(prev)
		if next == nil {
			next = map[string]bool{}
		}
		if loading {
			next[agentName] = true
		} else {
			delete(next, agentName)
		}
		return next
	})
}

var (
	localAgentCatalogMu   sync.RWMutex
	localAgentCatalogHook func(ctx context.Context, agentName string, isolate bool, configured map[string]agentspec.Agent, refresh bool) ([]*protocol.AgentModel, error)
)

func setLocalAgentCatalogHook(fn func(ctx context.Context, agentName string, isolate bool, configured map[string]agentspec.Agent, refresh bool) ([]*protocol.AgentModel, error)) func(ctx context.Context, agentName string, isolate bool, configured map[string]agentspec.Agent, refresh bool) ([]*protocol.AgentModel, error) {
	localAgentCatalogMu.Lock()
	prev := localAgentCatalogHook
	localAgentCatalogHook = fn
	localAgentCatalogMu.Unlock()
	return prev
}

// loadLocalACPCatalog reads the on-disk ACP model catalog for agentName from
// dir using the same shared acp.CatalogCacheKey and TTLs as the daemon.
// Fails closed whenever launch resolution fails or keys do not match.
func loadLocalACPCatalog(dir, agentName string, isolate bool, configured map[string]agentspec.Agent) ([]*protocol.AgentModel, bool) {
	if dir == "" || agentName == "" {
		return nil, false
	}
	launch, err := agentspec.ResolveWith(agentName, "", nil, nil, agentspec.ResolveOptions{}, configured)
	if err != nil || !launch.IsACP() {
		return nil, false
	}
	cacheKey := acp.CatalogCacheKey(acp.CatalogKeyInput{
		Command:     launch.Command,
		ACP:         launch.ACP,
		Sandbox:     launch.Sandbox,
		Env:         launch.Env,
		IsolateHome: isolate,
	})
	cached, ok := acp.LoadCatalogWithEmptyTTL(dir, agentName, cacheKey, acp.CatalogCacheTTL, acp.CatalogEmptyCacheTTL)
	if !ok {
		return nil, false
	}
	out := make([]*protocol.AgentModel, len(cached))
	for i, info := range cached {
		out[i] = &protocol.AgentModel{
			Id:       info.ID,
			Name:     info.Name,
			Efforts:  slices.Clone(info.Efforts),
			Overflow: info.Overflow,
		}
	}
	return out, true
}

func localAgentCatalog(ctx context.Context, agentName string, isolate bool, configured map[string]agentspec.Agent, refresh bool) ([]*protocol.AgentModel, error) {
	localAgentCatalogMu.RLock()
	hook := localAgentCatalogHook
	localAgentCatalogMu.RUnlock()
	if hook != nil {
		return hook(ctx, agentName, isolate, configured, refresh)
	}
	if agentspec.IsACP(agentName, configured) {
		if refresh {
			return nil, errors.New(T("connect to the local daemon to refresh ACP models"))
		}
		if !testing.Testing() || os.Getenv("MAKO_HOME") != "" {
			if dir, err := config.Dir(); err == nil && dir != "" {
				if out, ok := loadLocalACPCatalog(dir, agentName, isolate, configured); ok {
					return out, nil
				}
			}
		}
		return nil, nil
	}
	entry, ok := registry.Lookup(agentName)
	if !ok {
		return nil, nil
	}
	if !testing.Testing() {
		if cat, ok := entry.Driver.(agent.ModelCatalog); ok {
			got, err := cat.Catalog(ctx, agentspec.CatalogRequestForAgent(agentName, isolate, configured, agent.CatalogModeOf(refresh)))
			if err != nil {
				return nil, err
			}
			out := make([]*protocol.AgentModel, len(got))
			for i, info := range got {
				out[i] = &protocol.AgentModel{
					Id:       info.ID,
					Name:     info.Name,
					Efforts:  slices.Clone(info.Efforts),
					Overflow: info.Overflow,
				}
			}
			return out, nil
		}
	}
	if known, ok := entry.Driver.(agent.Models); ok {
		efforts := known.Efforts()
		var out []*protocol.AgentModel
		for _, id := range known.Models() {
			out = append(out, &protocol.AgentModel{Id: id, Name: id, Efforts: slices.Clone(efforts)})
		}
		return out, nil
	}
	return nil, nil
}

// isDraftACP reports whether the base agent row for agentName is configured
// with Protocol == "acp". Reactive.
func (m *model) isDraftACP(agentName string) bool {
	for _, r := range signal.Get(m.settings.AgentDraft) {
		if !r.IsProfile && r.Agent == agentName {
			return r.Protocol == agentspec.ProtocolACP
		}
	}
	return false
}

// draftACPCatalogIdentityChanged reports whether the unsaved draft row for
// agentName differs from saved config in any attribute that determines the ACP
// model catalog cache key (protocol, command, sandbox, env, or ACP transport /
// endpoint / version / auth_method).
func draftACPCatalogIdentityChanged(agentName string, rows []agentDraft, saved map[string]agentspec.Agent) bool {
	var baseRow agentDraft
	for _, r := range rows {
		if !r.IsProfile && r.Agent == agentName {
			baseRow = r
			break
		}
	}
	if baseRow.ID == 0 {
		return false
	}
	draftSpec, err := draftToAgentSpec(baseRow)
	if err != nil || !draftSpec.IsACP() {
		return true
	}
	savedSpec, ok := agentspec.Lookup(agentName, saved)
	if !ok || !savedSpec.IsACP() {
		return true
	}
	draftKey := acp.CatalogCacheKey(acp.CatalogKeyInput{
		Command: draftSpec.Command,
		ACP:     draftSpec.ACP,
		Sandbox: draftSpec.Sandbox,
		Env:     draftSpec.Env,
	})
	savedKey := acp.CatalogCacheKey(acp.CatalogKeyInput{
		Command: savedSpec.Command,
		ACP:     savedSpec.ACP,
		Sandbox: savedSpec.Sandbox,
		Env:     savedSpec.Env,
	})
	return draftKey != savedKey
}
