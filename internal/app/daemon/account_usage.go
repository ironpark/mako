package daemon

import (
	"context"
	"maps"
	"path/filepath"
	"slices"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/agent/usage"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

var accountUsageAgents = []string{"claude", "codex", "agy"}

func (d *Daemon) usageCollector() *usage.Collector {
	d.usageMu.Lock()
	defer d.usageMu.Unlock()
	if d.usage == nil {
		c := usage.NewCollector()
		if d.dir != "" {
			c.CachePath = filepath.Join(d.dir, "account-usage.json")
		}
		d.usage = c
	}
	return d.usage
}

// sessionUsageReporter returns an OnUsageReport callback that forwards live
// session rate-limit observations into the daemon's account-usage collector.
// Sandboxed and non-quota agents, and sessions billed to an API key, return
// nil so their sessions never pollute host account quotas.
func (d *Daemon) sessionUsageReporter(agentName string, launchEnv map[string]string, sandboxMode string) func(*protocol.Usage) {
	if sandboxMode != "" || !slices.Contains(accountUsageAgents, agentName) {
		return nil
	}
	env := agentspec.IsolatedHomeEnvForAgent(agentName, d.isolateHome(), d.agents())
	if env == nil {
		env = make(map[string]string, len(launchEnv))
	}
	maps.Copy(env, launchEnv)
	if usage.APIKeyOverride(agentName, env) != "" {
		return nil
	}
	acctEnv := make(map[string]string, len(usage.AccountEnvKeys))
	for _, k := range usage.AccountEnvKeys {
		if v, ok := env[k]; ok {
			acctEnv[k] = v
		}
	}
	return func(u *protocol.Usage) {
		if u == nil || len(u.GetLimits()) == 0 {
			return
		}
		d.usageCollector().RecordSessionLimits(agentName, acctEnv, u.GetLimits())
	}
}

func (d *Daemon) handleReadAccountUsage(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serve(d, ctx, stream, env, protocol.TypeAccountUsage, func(r *protocol.ReadAccountUsage) (*protocol.AccountUsage, error) {
		specs := buildAccountUsageSpecs(d.agents(), d.isolateHome())
		return d.usageCollector().Collect(ctx, specs, r.GetRefresh()), nil
	})
}

func buildAccountUsageSpecs(configured map[string]agentspec.Agent, isolate bool) []usage.AgentSpec {
	specs := make([]usage.AgentSpec, 0, len(accountUsageAgents))
	for _, name := range accountUsageAgents {
		callEnv := agentspec.IsolatedHomeEnvForAgent(name, isolate, configured)
		program := ""
		if a, ok := agentspec.Lookup(name, configured); ok && len(a.Command) > 0 {
			program = a.Command[0]
		}
		signInNote := ""
		if e, ok := agentreg.Lookup(name); ok {
			if program == "" && len(e.Info.Programs) > 0 {
				if found, err := agent.Find(e.Info.Programs[0], e.Info.Dirs...); err == nil {
					program = found
				}
			}
			if diag, ok := e.Driver.(agent.SignInDiagnoser); ok {
				signInNote = diag.SignInDiagnostic(callEnv)
			}
		}
		specs = append(specs, usage.AgentSpec{
			Name:       name,
			Program:    program,
			Env:        callEnv,
			SignInNote: signInNote,
		})
	}
	return specs
}
