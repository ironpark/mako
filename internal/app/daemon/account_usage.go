package daemon

import (
	"cmp"
	"context"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/codex/appserver"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/agent/usage"
	"github.com/ironpark/mako/internal/app/daemon/codexbridge"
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
			c.HMACKeyPath = filepath.Join(d.dir, "usage-hmac.key")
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
	acct := d.usageCollector().AccountOf(agentName, env)
	var kept string
	if usage.KeepsLaunchAccount(agentName) {
		kept = acct.Encode()
	}
	return kept, d.sessionUsageReporter(acct)
}

// sessionUsageForLaunch wires per-session usage attribution for a freshly
// launched session. Self-auth agents (Codex) receive a per-session
// codexUsageReporter bound to the managed bridge's boot auth when bridge != nil,
// or an uncached session-scoped auth probe using the pre-rewrite resolved
// origCmd when falling back to direct PTY.
func (d *Daemon) sessionUsageForLaunch(
	agentName string,
	launchEnv map[string]string,
	sandboxMode string,
	origCmd []string,
	bridge *codexbridge.Bridge,
) (usageAccount string, onReport func(*protocol.Usage), bind func(*session.Session), teardown func()) {
	env, ok := d.sessionUsageEnv(agentName, launchEnv, sandboxMode)
	if !ok {
		return "", nil, nil, nil
	}
	if !usage.UsesSelfReportedAuth(agentName) {
		acct := d.usageCollector().AccountOf(agentName, env)
		var kept string
		if usage.KeepsLaunchAccount(agentName) {
			kept = acct.Encode()
		}
		return kept, d.sessionUsageReporter(acct), nil, nil
	}

	col := d.usageCollector()
	baseAcct := col.AccountOfCommand(agentName, env, origCmd, nil)
	reporter := codexbridge.NewUsageReporter(col, baseAcct)
	if bridge != nil {
		bridge.SetUsageReporter(reporter)
		reporter.ResolveImmediate(1, bridge.InitialAuth())
		return reporter.EncodedAccount(), reporter.Report, func(s *session.Session) {
			reporter.SetAccountSink(s.SetUsageAccount)
		}, reporter.Close
	}

	// Direct-PTY fallback: run one session-scoped uncached probe using the
	// pre-rewrite resolved command and launch environment.
	cmdCopy := slices.Clone(origCmd)
	envCopy := maps.Clone(env)
	return reporter.EncodedAccount(), reporter.Report, func(s *session.Session) {
		reporter.SetAccountSink(s.SetUsageAccount)
		reporter.StartAsyncResolve(cmp.Or(d.ctx, context.Background()), 1, false, func(ctx context.Context) appserver.EffectiveAuth {
			return col.ProbeCodexAuthUncached(ctx, cmdCopy, nil, envCopy)
		})
	}, reporter.Close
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
	if !acct.Attributable() {
		return saved, nil
	}
	return saved, d.sessionUsageReporter(acct)
}

// reattachedSessionUsageForRestore wires usage attribution for a reattached PTY
// core, sharing a single codexUsageReporter between restorePTY and
// reattachCodexBridge for self-auth agents and failing closed on legacy cores
// whose saved UsageAccount is empty.
func (d *Daemon) reattachedSessionUsageForRestore(
	agentName, saved string,
	launchEnv map[string]string,
	sandboxMode string,
	launchCmd []string,
	hasBridge bool,
) (usageAccount string, onReport func(*protocol.Usage), reporter *codexbridge.UsageReporter, bind func(*session.Session), teardown func()) {
	if !usage.UsesSelfReportedAuth(agentName) {
		acct, fn := d.reattachedSessionUsage(agentName, saved, launchEnv, sandboxMode)
		return acct, fn, nil, nil, nil
	}
	acct, ok := usage.ParseAccount(saved)
	if !ok || acct.Agent != agentName {
		// Fail closed on legacy cores with empty or mismatched UsageAccount.
		return "", nil, nil, nil, nil
	}
	env, ok := d.sessionUsageEnv(agentName, launchEnv, sandboxMode)
	if !ok {
		return "", nil, nil, nil, nil
	}

	col := d.usageCollector()
	rep := codexbridge.NewUsageReporter(col, acct)
	if hasBridge {
		// Wait for reattachCodexBridge to query live auth from the running
		// codex app-server before resolving (preserving launch acct.Hash).
		return saved, rep.Report, rep, func(s *session.Session) {
			rep.SetAccountSink(s.SetUsageAccount)
		}, rep.Close
	}

	// Direct-PTY core reattach (no managed codex-server bridge).
	switch {
	case acct.Custom || acct.NoAccount:
		rep.ResolveImmediate(1, appserver.EffectiveAuth{Kind: appserver.CodexAuthUnsupported})
		return rep.EncodedAccount(), rep.Report, rep, func(s *session.Session) {
			rep.SetAccountSink(s.SetUsageAccount)
		}, rep.Close
	case acct.Pending:
		if len(launchCmd) == 0 {
			rep.ResolveImmediate(1, appserver.EffectiveAuth{Kind: appserver.CodexAuthUnknown})
			return rep.EncodedAccount(), rep.Report, rep, func(s *session.Session) {
				rep.SetAccountSink(s.SetUsageAccount)
			}, rep.Close
		}
		cmdCopy := slices.Clone(launchCmd)
		envCopy := maps.Clone(env)
		return rep.EncodedAccount(), rep.Report, rep, func(s *session.Session) {
			rep.SetAccountSink(s.SetUsageAccount)
			rep.StartAsyncResolve(cmp.Or(d.ctx, context.Background()), 1, false, func(ctx context.Context) appserver.EffectiveAuth {
				return col.ProbeCodexAuthUncached(ctx, cmdCopy, nil, envCopy)
			})
		}, rep.Close
	default:
		rep.ResolveImmediate(1, appserver.EffectiveAuth{
			Kind:             appserver.CodexAuthChatGPT,
			ChatGPTAccountID: acct.ProviderAccountID,
		})
		return rep.EncodedAccount(), rep.Report, rep, func(s *session.Session) {
			rep.SetAccountSink(s.SetUsageAccount)
		}, rep.Close
	}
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

func (d *Daemon) analyticsScanner() *usage.AnalyticsScanner {
	d.usageMu.Lock()
	defer d.usageMu.Unlock()
	if d.analytics == nil {
		d.analytics = usage.NewAnalyticsScanner()
	}
	return d.analytics
}

func (d *Daemon) handleReadUsageAnalytics(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serve(d, ctx, stream, env, protocol.TypeUsageAnalytics, func(r *protocol.ReadUsageAnalytics) (*protocol.UsageAnalytics, error) {
		configured := d.agents()
		isolate := d.isolateHome()
		roots := make([]usage.AnalyticsRoot, 0, len(accountUsageAgents))
		for _, name := range accountUsageAgents {
			logs, ok := agentreg.As[agent.Logs](name)
			if !ok {
				continue
			}
			callEnv := agentspec.IsolatedHomeEnvForAgent(name, isolate, configured)
			if root := logs.Place().Root(callEnv); root != "" {
				roots = append(roots, usage.AnalyticsRoot{Agent: name, RootDir: root})
			}
		}
		var live []usage.LiveSessionUsage
		for _, info := range d.sessions.list() {
			s, ok := d.sessions.get(info.GetId())
			if !ok {
				continue
			}
			u := s.Reported()
			if u == nil {
				continue
			}
			var ts time.Time
			if st := info.GetStartedAt(); st != nil {
				ts = st.AsTime()
			}
			live = append(live, usage.LiveSessionUsage{
				Agent:     info.GetAgent(),
				LogPath:   s.TranscriptPath(),
				Timestamp: ts,
				Usage:     u,
			})
		}
		return d.analyticsScanner().Scan(time.Now(), r.GetPeriod(), roots, live), nil
	})
}

func (d *Daemon) handleReadAccountUsage(ctx context.Context, stream *transport.Stream, env *protocol.Envelope) error {
	return serve(d, ctx, stream, env, protocol.TypeAccountUsage, func(r *protocol.ReadAccountUsage) (*protocol.AccountUsage, error) {
		specs := buildAccountUsageSpecs(d.agents(), d.isolateHome())
		if r.GetCachedOnly() && !r.GetRefresh() {
			return d.usageCollector().CollectCached(specs), nil
		}
		return d.usageCollector().Collect(ctx, specs, r.GetRefresh()), nil
	})
}

// buildAccountUsageSpecs is what to read the account usage of: the agents
// that report one, less those turned off in the settings, whose program must
// not be run.
func buildAccountUsageSpecs(configured map[string]agentspec.Agent, isolate bool) []usage.AgentSpec {
	specs := make([]usage.AgentSpec, 0, len(accountUsageAgents))
	for _, name := range accountUsageAgents {
		if on := configured[name].Enabled; on != nil && !*on {
			continue
		}
		callEnv := agentspec.IsolatedHomeEnvForAgent(name, isolate, configured)
		program := ""
		var command []string
		var args []string
		regEntry, hasReg := agentreg.Lookup(name)
		if a, ok := agentspec.Lookup(name, configured); ok && len(a.Command) > 0 {
			program = a.Command[0]
			var dirs []string
			if progEntry, ok := agentreg.ByProgram(program); ok {
				dirs = progEntry.Info.Dirs
			} else if hasReg {
				dirs = regEntry.Info.Dirs
			}
			if found, err := agent.Find(program, dirs...); err == nil {
				program = found
			}
			command = append([]string{program}, a.Command[1:]...)
			if len(a.Args) > 0 {
				args = make([]string, len(a.Args))
				for i, arg := range a.Args {
					args[i] = expandUsageArg(arg, callEnv)
				}
			}
		}
		signInNote := ""
		if hasReg {
			if program == "" && len(regEntry.Info.Programs) > 0 {
				if found, err := agent.Find(regEntry.Info.Programs[0], regEntry.Info.Dirs...); err == nil {
					program = found
					command = []string{found}
				}
			}
			if diag, ok := regEntry.Driver.(agent.SignInDiagnoser); ok {
				signInNote = diag.SignInDiagnostic(callEnv)
			}
		}
		specs = append(specs, usage.AgentSpec{
			Name:       name,
			Program:    program,
			Command:    command,
			Args:       args,
			Env:        callEnv,
			SignInNote: signInNote,
		})
	}
	return specs
}

func expandUsageArg(s string, env map[string]string) string {
	if s == "~" || strings.HasPrefix(s, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			s = home + s[1:]
		}
	}
	if !strings.Contains(s, "$") {
		return s
	}
	const dollar = "\x00"
	s = strings.ReplaceAll(s, "$$", dollar)
	s = os.Expand(s, func(name string) string {
		if v, ok := env[name]; ok {
			return v
		}
		if agent.IsSessionScopedEnv(name) {
			return ""
		}
		return os.Getenv(name)
	})
	return strings.ReplaceAll(s, dollar, "$")
}
