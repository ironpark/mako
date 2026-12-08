package daemon

import (
	"cmp"
	"context"
	"encoding/json"
	"maps"
	"path/filepath"
	"slices"
	"sync"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/codex/appserver"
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

// sessionUsage is the account a session launched now, as argv with
// launchEnv, reports its live usage to, encoded to keep with its core
// (session.Spec.UsageAccount), and its reporter; none for a session that
// reports to no account.
func (d *Daemon) sessionUsage(id, agentName string, argv []string, launchEnv map[string]string, sandboxMode string) (string, func(*protocol.Usage)) {
	env, ok := d.sessionUsageEnv(agentName, launchEnv, sandboxMode)
	if !ok {
		return "", nil
	}
	acct := usage.AccountOf(agentName, env)
	return acct.Encode(), d.sessionUsageReporter(id, acct, programOf(argv), env)
}

// reattachedSessionUsage is sessionUsage for a session this daemon
// reattaches after a restart: it reports to saved, the account it was
// launched with, kept with its core, whatever this daemon's environment
// would say. A core that kept none (an older mako's) reports to none.
func (d *Daemon) reattachedSessionUsage(id, agentName, saved string, argv []string, launchEnv map[string]string, sandboxMode string) (string, func(*protocol.Usage)) {
	acct, ok := usage.ParseAccount(saved)
	if !ok || acct.Agent != agentName {
		return "", nil
	}
	env, ok := d.sessionUsageEnv(agentName, launchEnv, sandboxMode)
	if !ok {
		return "", nil
	}
	return saved, d.sessionUsageReporter(id, acct, programOf(argv), env)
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
// live rate-limit observations of session id, which spends acct, into the
// daemon's account-usage collector. The account is the one the session was
// launched with, kept with its core across daemon restarts, so a session
// that may bill an API key reports to that account alone.
//
// A Codex session's limits also go by what its Codex says it signs in
// with: the managed app-server's own account (account/read, and
// account/updated as it changes), else what `program login status`, run
// with env, said as the session started. One signed in without a ChatGPT
// account records none; one Codex does not vouch for records as before.
// A report never waits for `login status`: limits that come before its
// answer are kept, in order, and recorded once it is in.
func (d *Daemon) sessionUsageReporter(id string, acct usage.Account, program string, env map[string]string) func(*protocol.Usage) {
	record := func(a usage.Account, limits []*protocol.RateLimit) {
		d.usageCollector().RecordSessionLimits(a, limits)
	}
	if acct.Agent != "codex" {
		return func(u *protocol.Usage) {
			if u != nil && len(u.GetLimits()) > 0 {
				record(acct, u.GetLimits())
			}
		}
	}
	var (
		mu       sync.Mutex
		answered bool
		asked    usage.CodexSignIn
		pending  [][]*protocol.RateLimit
	)
	go func() {
		s := d.usageCollector().CodexSignInOf(cmp.Or(d.ctx, context.Background()), program, env)
		mu.Lock()
		defer mu.Unlock()
		answered, asked = true, s
		for _, limits := range pending {
			record(acct.WithCodexSignIn(s), limits)
		}
		pending = nil
	}()
	return func(u *protocol.Usage) {
		if u == nil || len(u.GetLimits()) == 0 {
			return
		}
		if b := d.codexBridge(id); b != nil {
			if s := b.codexSignIn(); s.Known {
				record(acct.WithCodexSignIn(s), u.GetLimits())
				return
			}
		}
		mu.Lock()
		defer mu.Unlock()
		if !answered {
			limits := make([]*protocol.RateLimit, len(u.GetLimits()))
			for i, l := range u.GetLimits() {
				limits[i] = proto.CloneOf(l)
			}
			pending = append(pending, limits)
			return
		}
		record(acct.WithCodexSignIn(asked), u.GetLimits())
	}
}

// programOf is the program argv runs, or "" for none.
func programOf(argv []string) string {
	if len(argv) == 0 {
		return ""
	}
	return argv[0]
}

// readCodexSignIn asks a Codex app-server how it signs in (account/read).
func readCodexSignIn(ctx context.Context, client *appserver.AppServerClient) usage.CodexSignIn {
	var raw json.RawMessage
	if err := client.Call(ctx, "account/read", struct{}{}, &raw); err != nil {
		return usage.CodexSignIn{}
	}
	return usage.CodexSignInFromAccountRead(raw)
}

func (b *codexBridge) codexSignIn() usage.CodexSignIn {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.signIn
}

func (b *codexBridge) setSignIn(s usage.CodexSignIn) {
	b.mu.Lock()
	b.signIn = s
	b.mu.Unlock()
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
