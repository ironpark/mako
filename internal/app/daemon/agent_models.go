package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/app/daemon/bridgehost"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

func (d *Daemon) handleListAgentModels(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	req, err := protocol.Body[*protocol.ListAgentModels](env)
	if err != nil {
		return err
	}
	if !d.local(req.GetNodeId()) && d.isDirectSSH(req.GetNodeId()) {
		if err := d.denyPeerRequest(ctx, req); err != nil {
			return err
		}
		reply, err := d.nativeDriverModels(ctx, req.GetAgent(), agent.CatalogModeOf(req.GetRefresh()))
		if err != nil {
			return err
		}
		return stream.Send(protocol.TypeAgentModels, env.GetId(), reply)
	}
	return serve(d, ctx, stream, env, protocol.TypeAgentModels, func(r *protocol.ListAgentModels) (*protocol.AgentModels, error) {
		return d.listAgentModels(ctx, r)
	})
}

// errACPCatalogProfile is why an ACP agent's models are not listed for a
// profile: the catalog is the agent's base configuration's, which its
// sessions record and its probe dials. A profile's launch (its sandbox, env
// or auth) is not the one probed, and so is not passed off as its own.
var errACPCatalogProfile = errors.New("an ACP agent's model catalog is its base configuration's; ask for it without a profile")

func (d *Daemon) listAgentModels(ctx context.Context, r *protocol.ListAgentModels) (*protocol.AgentModels, error) {
	return d.agentModels(ctx, r, agent.CatalogModeOf(r.GetRefresh()))
}

// agentModels lists the models of r's agent as far as mode goes for them:
// cache-only, it runs no agent (nor dials one), and lists none it has not
// listed before.
func (d *Daemon) agentModels(ctx context.Context, r *protocol.ListAgentModels, mode agent.CatalogMode) (*protocol.AgentModels, error) {
	name := r.GetAgent()
	if name == "" {
		return &protocol.AgentModels{}, nil
	}
	configured := d.agents()
	if a, ok := agentspec.Lookup(name, configured); name == "omp" && ok &&
		strings.EqualFold(strings.TrimSpace(a.Protocol), agentspec.ProtocolOMPRPC) {
		if mode == agent.CatalogCacheOnly {
			return &protocol.AgentModels{}, nil // OMP lists its models only when run
		}
		return withOMPMetadataProbe(ctx, d, r.GetProfile(), r.GetProject(), configured, ompMetadataModels, probeOMPRPCModels)
	}
	if agentspec.IsACP(name, configured) {
		if profile := r.GetProfile(); profile != "" {
			return nil, fmt.Errorf("%w: agent %q", errACPCatalogProfile, agentspec.Target(name, profile))
		}
		return d.listACPModelsLocal(ctx, name, configured, mode == agent.CatalogRefresh)
	}
	return d.nativeDriverModelsWith(ctx, name, configured, mode)
}

func (d *Daemon) nativeDriverModels(ctx context.Context, name string, mode agent.CatalogMode) (*protocol.AgentModels, error) {
	return d.nativeDriverModelsWith(ctx, name, d.agents(), mode)
}

func (d *Daemon) nativeDriverModelsWith(ctx context.Context, name string, configured map[string]agentspec.Agent, mode agent.CatalogMode) (*protocol.AgentModels, error) {
	if name == "" {
		return &protocol.AgentModels{}, nil
	}
	entry, driverOK := agentreg.Lookup(name)
	if !driverOK {
		return &protocol.AgentModels{}, nil
	}
	if catalog, ok := entry.Driver.(agent.ModelCatalog); ok {
		models, err := catalog.Catalog(ctx, agentspec.CatalogRequestForAgent(name, d.isolateHome(), configured, mode))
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

func probeOMPRPCModels(ctx context.Context, cwd string, argv, env []string) (*protocol.AgentModels, error) {
	data, err := readOMPMetadata(ctx, cwd, argv, env, 16<<20)
	if err != nil {
		return nil, err
	}
	var result struct {
		Models []struct {
			Selector string   `json:"selector"`
			Name     string   `json:"name"`
			Thinking []string `json:"thinking"`
		} `json:"models"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return nil, err
	}
	models := make([]*protocol.AgentModel, 0, len(result.Models))
	for _, row := range result.Models {
		if row.Selector != "" {
			models = append(models, &protocol.AgentModel{Id: row.Selector, Name: row.Name, Efforts: row.Thinking})
		}
	}
	return &protocol.AgentModels{Models: models}, nil
}

func toProtoModels(in []agent.ModelInfo) []*protocol.AgentModel {
	return bridgehost.ToProtoModels(in)
}
