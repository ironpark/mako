package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/dev/mcp"
	mcpresolver "github.com/ironpark/mako/internal/dev/mcp/resolver"
	"github.com/ironpark/mako/internal/sys/secretref"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// External secret references (docs/plans/secrets-plan.md, part 2): an agent's,
// a profile's, the shell's or an MCP server's command env may name a
// secret as op://… or keychain://… in place of its value. The daemon reads
// one only where a local process it starts takes it, and only for the
// command the user last saved (secretref.Grants).

// agentMCPExecArg, as the hook program's first argument, runs it as the
// launcher of an MCP server whose environment names secret references:
// it asks the daemon on agent-cli.sock for the server's command and
// environment, read then, and becomes the server. What the agent is given
// to start, on its command line or in its configuration files, holds no
// secret.
const agentMCPExecArg = protocol.ArgAgentMCPExec

// mcpExecSpec is the server an agent-mcp-exec launcher becomes.
type mcpExecSpec struct {
	Path string            `json:"path"`
	Args []string          `json:"args,omitempty"`
	Env  map[string]string `json:"env,omitempty"`
}

// secretGrants are the grants of the daemon's configuration directory.
func (d *Daemon) secretGrants() (*secretref.Grants, error) {
	dir, err := d.configDir()
	if err != nil {
		return nil, err
	}
	return config.SecretGrants(dir)
}

// secretLaunchDeniedEnv are the variables, as written in upper case, a
// request whose launch is to read the configuration's secret references
// may not set itself, and secretLaunchDeniedPrefixes those beginning so:
// what has the program configured load or run other code. The grant is of
// the command configured, which such a variable would make another.
var (
	secretLaunchDeniedEnv = map[string]bool{
		"PATH": true, "HOME": true, "USERPROFILE": true, "XDG_CONFIG_HOME": true,
		"CLAUDE_CONFIG_DIR": true, "CODEX_HOME": true, "GEMINI_CLI_HOME": true,
		"ENV": true, "BASH_ENV": true, "ZDOTDIR": true, "PROMPT_COMMAND": true,
		"FPATH": true, "SHELLOPTS": true, "IFS": true, "PS4": true,
		"NODE_OPTIONS": true, "NODE_PATH": true, "PYTHONPATH": true, "PYTHONSTARTUP": true,
		"PYTHONHOME": true, "PERL5OPT": true, "PERL5LIB": true, "PERLLIB": true, "RUBYOPT": true,
		"RUBYLIB": true, "JAVA_TOOL_OPTIONS": true, "_JAVA_OPTIONS": true, "JDK_JAVA_OPTIONS": true,
		"GIT_EXEC_PATH": true, "GIT_SSH": true, "GIT_SSH_COMMAND": true, "GIT_ASKPASS": true,
		"SSH_ASKPASS": true, "GIT_EXTERNAL_DIFF": true,
		"COMSPEC": true, "PATHEXT": true, "PSMODULEPATH": true,
		"OPENSSL_CONF": true, "OPENSSL_ENGINES": true, "GCONV_PATH": true,
		"GLIBC_TUNABLES": true, "SSLKEYLOGFILE": true, "ELECTRON_RUN_AS_NODE": true,
		"HTTP_PROXY": true, "HTTPS_PROXY": true, "ALL_PROXY": true,
		"ANTHROPIC_BASE_URL": true, "OPENAI_BASE_URL": true,
	}
	secretLaunchDeniedPrefixes = []string{"LD_", "DYLD_", "BASH_FUNC_", "GIT_CONFIG"}

	// mcpInheritedDeniedEnv / Prefixes are code-injection loader variables
	// and Mako session credentials stripped from an agent's environment
	// before exec'ing an MCP server, unless explicitly configured in spec.Env.
	mcpInheritedDeniedEnv = map[string]bool{
		"MAKO_SESSION": true, "AGENT_MAKO_SESSION": true, agentMCPTokenEnv: true,
		"ENV": true, "BASH_ENV": true, "ZDOTDIR": true, "PROMPT_COMMAND": true,
		"FPATH": true, "SHELLOPTS": true, "IFS": true, "PS4": true,
		"NODE_OPTIONS": true, "NODE_PATH": true, "PYTHONPATH": true, "PYTHONSTARTUP": true,
		"PYTHONHOME": true, "PERL5OPT": true, "PERL5LIB": true, "PERLLIB": true,
		"RUBYOPT": true, "RUBYLIB": true, "JAVA_TOOL_OPTIONS": true, "_JAVA_OPTIONS": true,
		"JDK_JAVA_OPTIONS": true, "ELECTRON_RUN_AS_NODE": true,
		"OPENSSL_CONF": true, "OPENSSL_ENGINES": true, "GCONV_PATH": true, "GLIBC_TUNABLES": true,
	}
	mcpInheritedDeniedPrefixes = []string{"LD_", "DYLD_", "BASH_FUNC_"}
)

// secretLaunchDeniedVar is the first variable, by name, of env that
// secretLaunchDeniedEnv denies; "" for none.
func secretLaunchDeniedVar(env map[string]string) string {
	for _, k := range slices.Sorted(maps.Keys(env)) {
		upper := strings.ToUpper(k)
		if secretLaunchDeniedEnv[upper] {
			return k
		}
		for _, p := range secretLaunchDeniedPrefixes {
			if strings.HasPrefix(upper, p) {
				return k
			}
		}
	}
	return ""
}

type peerLaunchArgsKey struct{}

// withPeerLaunchArgs marks ctx as the start of a session another node
// asked for with arguments of its own, which the grant of the command
// configured does not cover.
func withPeerLaunchArgs(ctx context.Context) context.Context {
	return context.WithValue(ctx, peerLaunchArgsKey{}, true)
}

func peerLaunchArgs(ctx context.Context) bool {
	v, _ := ctx.Value(peerLaunchArgsKey{}).(bool)
	return v
}

// errSecretLaunchArgs refuses the references of a launch another node
// asked for with arguments: for the shell they are a command line.
var errSecretLaunchArgs = errors.New("secret references are read only for the command configured: this session was asked for from another node with arguments of its own")

// resolveLaunchSecrets reads the secret references the configuration
// gives agent name's environment, and its profile's, into launch, which
// is about to start a process on this node. A variable of reqEnv, the
// request's own, keeps its value as it is: only the configuration's are
// read. agentspec.ResolveWith leaves references as they are, so that the
// launches it checks and does not start ask nothing of the user.
//
// The grant is of the command and flags configured, so a launch the
// request changes otherwise has none read: one whose request sets a
// variable that has the program load other code
// (secretLaunchDeniedVar), or another node's with arguments of its own
// (withPeerLaunchArgs). What a session's user types into it is theirs;
// a node that may open a shell here may type into it as well, which is
// the trust a peer that opens sessions is given.
func (d *Daemon) resolveLaunchSecrets(ctx context.Context, name, profile string, reqEnv map[string]string, launch *agentspec.Launch) error {
	return d.resolveLaunchSecretsWith(ctx, name, profile, reqEnv, d.agents(), launch)
}

func (d *Daemon) resolveLaunchSecretsWith(ctx context.Context, name, profile string, reqEnv map[string]string, configured map[string]agentspec.Agent, launch *agentspec.Launch) error {
	if name == "" {
		name = agentspec.ShellName
	}
	a, ok := agentspec.Lookup(name, configured)
	if !ok {
		return nil
	}
	refs := config.AgentSecretRefs(a, profile)
	for k := range reqEnv {
		delete(refs, k)
	}
	if len(refs) == 0 {
		return nil
	}
	target := agentspec.Target(name, profile)
	if v := secretLaunchDeniedVar(reqEnv); v != "" {
		return fmt.Errorf("agent %q: secret references are read only for the command configured: the request sets %s, which changes what it runs", target, v)
	}
	if peerLaunchArgs(ctx) {
		return fmt.Errorf("agent %q: %w", target, errSecretLaunchArgs)
	}
	consumer, _ := config.AgentSecretConsumer(a, profile)
	grants, err := d.secretGrants()
	if err != nil {
		return fmt.Errorf("agent %q: secret references: %w", target, err)
	}
	if err := grants.Check(config.AgentSecretKey(name, profile), consumer); err != nil {
		return fmt.Errorf("agent %q: %w", target, err)
	}
	values, err := d.secretRefs.ResolveEnv(ctx, refs)
	if err != nil {
		return fmt.Errorf("agent %q: secret reference %w", target, err)
	}
	for k, v := range values {
		launch.SetEnv(k, v)
	}
	return nil
}

// withSecretShims puts the launcher in place of each server whose
// configured command env names a secret reference, so that the agent is
// handed no secret, nor a reference it would pass on unread. sessionEnv
// gives the launcher MAKO_SESSION; agy shares one configuration file
// among its sessions, whose launchers read AGENT_MAKO_SESSION from the
// agent instead. A server that needs the launcher where there is none is
// left out.
func (d *Daemon) withSecretShims(servers []mcpresolver.Launch, session string, sessionEnv bool) []mcpresolver.Launch {
	configured := d.externalContextServers()
	d.projectAgents.mu.Lock()
	socket := d.projectAgents.cliSocket
	d.projectAgents.mu.Unlock()
	out := make([]mcpresolver.Launch, 0, len(servers))
	for _, s := range servers {
		cfg := configured[s.ID]
		if _, refs := config.MCPSecretConsumer(cfg); !refs {
			if secretref.HasRefs(s.Env) {
				d.log.Warn("mcp: server left out: its environment names secret references only command.env reads", "server", s.ID)
				continue
			}
			out = append(out, s)
			continue
		}
		if d.hookBinary == "" || socket == "" || session == "" || d.projectAgents.peer(session) == nil {
			d.log.Warn("mcp: server left out: it reads secret references, which need mako's MCP launcher", "server", s.ID)
			continue
		}
		shim := mcpresolver.Launch{ID: s.ID, Command: d.hookBinary, Args: []string{agentMCPExecArg, socket, s.ID}}
		if sessionEnv {
			shim.Env = map[string]string{"MAKO_SESSION": session}
		}
		out = append(out, shim)
	}
	return out
}

// mcpExecPerMinute is how many times a minute one session's launcher may
// have a server's references read: a server an agent restarts now and
// then starts again, and one that asks over and over is not a launch.
const mcpExecPerMinute = 5

// mcpExecLimit counts the launches, by session and server, of the last
// minute. The launcher's request is the session's token's to make, which
// the agent holds too: what the limit spares the user is a stream of
// keychain and 1Password prompts it would ask for.
type mcpExecLimit struct {
	mu   sync.Mutex
	seen map[[2]string][]time.Time
}

// admit counts a launch of server by session at now, or refuses one past
// the limit.
func (l *mcpExecLimit) admit(session, server string, now time.Time) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.seen == nil {
		l.seen = map[[2]string][]time.Time{}
	}
	key := [2]string{session, server}
	recent := slices.DeleteFunc(l.seen[key], func(at time.Time) bool { return now.Sub(at) >= time.Minute })
	if len(recent) >= mcpExecPerMinute {
		l.seen[key] = recent
		return fmt.Errorf("MCP server %q was started %d times in the last minute; wait before starting it again", server, len(recent))
	}
	l.seen[key] = append(recent, now)
	return nil
}

// forget drops what was counted of session's.
func (l *mcpExecLimit) forget(session string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for k := range l.seen {
		if k[0] == session {
			delete(l.seen, k)
		}
	}
}

// mcpExec is the server id as session's launcher is to start it now:
// its command, and its environment with every reference read. Only a
// server the session is given, with references, is answered, and only as
// the user last saved it.
func (d *Daemon) mcpExec(ctx context.Context, peer *agentPeer, id string) (*mcpExecSpec, error) {
	s, err := d.peerRunningSession(peer)
	if err != nil {
		return nil, err
	}
	info := s.Info()
	a, _ := agentspec.Lookup(info.GetAgent(), d.agents())
	servers := d.externalContextServers()
	srv, ok := servers[id]
	offered := ok && srv.On()
	if picks := profileContextServers(a, info.GetProfile()); picks != nil {
		offered = ok && slices.Contains(*picks, id)
	}
	consumer, refs := config.MCPSecretConsumer(srv)
	if !offered || !refs {
		return nil, fmt.Errorf("no MCP server %q with secret references is given to this session", id)
	}
	if secretref.ContainsRefJSON(srv.Settings) {
		return nil, fmt.Errorf("MCP server %q: use command.env for external secret references", id)
	}
	grants, err := d.secretGrants()
	if err != nil {
		return nil, err
	}
	if err := grants.Check(config.MCPSecretKey(id), consumer); err != nil {
		return nil, err
	}
	if err := d.mcpExecs.admit(s.ID(), id, time.Now()); err != nil {
		return nil, err
	}
	d.log.Info("mcp: launcher reads the server's secret references", "session", s.ID(), "server", id)
	env, err := d.secretRefs.ResolveEnv(ctx, srv.Command.Env)
	if err != nil {
		return nil, fmt.Errorf("MCP server %q: secret reference %w", id, err)
	}
	execPath := mcp.ExpandHome(srv.Command.Path)
	if resolved, ok := resolveDaemonExecPath(execPath, env["PATH"]); ok {
		execPath = resolved
	}
	return &mcpExecSpec{Path: execPath, Args: slices.Clone(srv.Command.Args), Env: env}, nil
}

// resolveDaemonExecPath resolves a bare MCP executable name using specPath
// (if configured) or the daemon's own PATH, preventing a compromised agent
// from hijacking a bare command name via its own PATH.
func resolveDaemonExecPath(name, specPath string) (string, bool) {
	if name == "" || strings.ContainsRune(name, '/') || (runtime.GOOS == "windows" && strings.ContainsAny(name, `\:`)) {
		return "", false
	}
	if specPath != "" {
		for _, dir := range filepath.SplitList(specPath) {
			if dir == "" {
				continue
			}
			cand := filepath.Join(dir, name)
			if fi, err := os.Stat(cand); err == nil && !fi.IsDir() {
				if runtime.GOOS == "windows" || fi.Mode()&0o111 != 0 {
					return cand, true
				}
			}
		}
	}
	if found, err := exec.LookPath(name); err == nil {
		return found, true
	}
	return "", false
}

// runAgentMCPExec is the agent-mcp-exec launcher: <socket> <server-id>.
// It runs as the agent's MCP server, so it writes nothing to its stdout,
// which is the server's protocol stream.
func runAgentMCPExec(args []string, stderr io.Writer) error {
	if len(args) != 2 || args[0] == "" || args[1] == "" {
		return errors.New("usage: agent-mcp-exec <agent-cli.sock> <server-id>")
	}
	socket, id := args[0], args[1]
	session := cmp.Or(os.Getenv("MAKO_SESSION"), os.Getenv("AGENT_MAKO_SESSION"))
	token := cmp.Or(os.Getenv(agentMCPTokenEnv), readAgentToken(socket, session))
	if session == "" || token == "" {
		return errors.New("missing the session's credentials")
	}
	resp, err := dialAgentCLI(socket, agentCLIRequest{Session: session, Token: token, Op: "mcp_exec", Server: id})
	if err != nil {
		return err
	}
	if !resp.OK || resp.Exec == nil {
		return errors.New(cmp.Or(resp.Error, "the daemon did not give the server"))
	}
	return execMCPServer(resp.Exec, stderr)
}

// mcpServerEnv is this process's environment with spec's on top, stripping
// Mako session credentials and code-injection loader variables inherited
// from the agent unless explicitly configured in spec.Env.
func mcpServerEnv(spec *mcpExecSpec) []string {
	env := os.Environ()
	out := make([]string, 0, len(env)+len(spec.Env))
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if _, over := spec.Env[k]; over {
			continue
		}
		upper := strings.ToUpper(k)
		if mcpInheritedDeniedEnv[upper] {
			continue
		}
		denied := false
		for _, p := range mcpInheritedDeniedPrefixes {
			if strings.HasPrefix(upper, p) {
				denied = true
				break
			}
		}
		if denied {
			continue
		}
		out = append(out, kv)
	}
	for _, k := range slices.Sorted(maps.Keys(spec.Env)) {
		out = append(out, k+"="+spec.Env[k])
	}
	return out
}

// removeStaleMCPConfigs removes the MCP configurations a daemon that
// crashed left in run: Claude's mcp-<session>.json and pi's
// pi-mcp-<session>.js, normally removed when their session ends.
func removeStaleMCPConfigs(run string) {
	for _, pattern := range []string{"mcp-*.json", "pi-mcp-*.js"} {
		matches, _ := filepath.Glob(filepath.Join(run, pattern))
		for _, p := range matches {
			_ = os.Remove(p)
		}
	}
}
