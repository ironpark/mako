package daemon

import (
	"context"
	"slices"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

func (d *Daemon) handleListAgentModels(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serve(d, ctx, stream, env, protocol.TypeAgentModels, func(r *protocol.ListAgentModels) (*protocol.AgentModels, error) {
		return d.listAgentModelsLocal(ctx, r.GetAgent(), r.GetRefresh())
	})
}

func (d *Daemon) listAgentModelsLocal(ctx context.Context, name string, refresh bool) (*protocol.AgentModels, error) {
	if name == "" {
		return &protocol.AgentModels{}, nil
	}
	configured := d.agents()
	if agentspec.IsACP(name, configured) {
		return d.listACPModelsLocal(ctx, name, configured, refresh)
	}
	entry, driverOK := agentreg.Lookup(name)
	if !driverOK {
		return &protocol.AgentModels{}, nil
	}
	callEnv := agentspec.IsolatedHomeEnvForAgent(name, d.isolateHome(), configured)
	if catalog, ok := entry.Driver.(agent.ModelCatalog); ok {
		models, err := catalog.Catalog(ctx, callEnv, refresh)
		if err != nil {
			return nil, err
		}
		return &protocol.AgentModels{Models: toProtoModels(models)}, nil
	}
	if m, ok := entry.Driver.(agent.Models); ok {
		efforts := m.Efforts()
		var out []*protocol.AgentModel
		for _, id := range m.Models() {
			out = append(out, &protocol.AgentModel{Id: id, Name: id, Efforts: slices.Clone(efforts)})
		}
		return &protocol.AgentModels{Models: out}, nil
	}
	return &protocol.AgentModels{}, nil
}

func toProtoModels(in []agent.ModelInfo) []*protocol.AgentModel {
	out := make([]*protocol.AgentModel, len(in))
	for i, m := range in {
		out[i] = &protocol.AgentModel{
			Id:       m.ID,
			Name:     m.Name,
			Efforts:  slices.Clone(m.Efforts),
			Overflow: m.Overflow,
		}
	}
	return out
}
