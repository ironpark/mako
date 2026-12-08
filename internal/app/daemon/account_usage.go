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

// sessionUsage is the account a session launched now with launchEnv
// reports its live usage to, encoded to keep with its core
// (session.Spec.UsageAccount) where the agent keeps one
// (usage.KeepsLaunchAccount), and its reporter; none for a session that
// reports to no account.
func (d *Daemon) sessionUsage(agentName string, launchEnv map[string]string, sandboxMode string) (string, func(*protocol.Usage)) {
	env, ok := d.sessionUsageEnv(agentName, launchEnv, sandboxMode)
	if !ok {
		return "", nil
	}
	acct := usage.AccountOf(agentName, env)
	var kept string
	if usage.KeepsLaunchAccount(agentName) {
		kept = acct.Encode()
	}
	return kept, d.sessionUsageReporter(acct)
}

// reattachedSessionUsage is sessionUsage for a session this daemon
// reattaches after a restart. One of an agent that keeps its launch account
// reports to saved, the account kept with its core, whatever this daemon's
// environment would say; a core that kept none (an older mako's) reports
// to none. Others report to the account their launch environment picks now.
func (d *Daemon) reattachedSessionUsage(agentName, saved string, launchEnv map[string]string, sandboxMode string) (string, func(*protocol.Usage)) {
	if !usage.KeepsLaunchAccount(agentName) {
		return d.sessionUsage(agentName, launchEnv, sandboxMode)
	}
	acct, ok := usage.ParseAccount(saved)
	if !ok || acct.Agent != agentName {
		return "", nil
	}
	if _, ok := d.sessionUsageEnv(agentName, launchEnv, sandboxMode); !ok {
		return "", nil
	}
	return saved, d.sessionUsageReporter(acct)
}

// sessionUsageEnv is the environment a session of agentName, launched with
// launchEnv, picks its account with: launchEnv over its agent's configured
// environment. ok is false for a session that reports to no account:
// sandboxed, or of an agent without account quota.
func (d *Daemon) sessionUsageEnv(agentName string, launchEnv map[string]string, sandboxMode string) (env map[string]string, ok bool) {
	if sandboxMode != "" || !slices.Contains(accountUsageAgents, agentName) {
		return nil, false
	}
	env = agentspec.IsolatedHomeEnvForAgent(agentName, d.isolateHome(), d.agents())
	if env == nil {
		env = make(map[string]string, len(launchEnv))
	}
	maps.Copy(env, launchEnv)
	return env, true
}

// sessionUsageReporter returns an OnUsageReport callback that forwards the
// live rate-limit observations of a session that spends acct into the
// daemon's account-usage collector.
func (d *Daemon) sessionUsageReporter(acct usage.Account) func(*protocol.Usage) {
	return func(u *protocol.Usage) {
		if u == nil || len(u.GetLimits()) == 0 {
			return
		}
		d.usageCollector().RecordSessionLimits(acct, u.GetLimits())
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
