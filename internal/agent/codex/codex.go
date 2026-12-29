// Package codex is mako's driver for Codex: its options, its -c overrides
// for MCP servers and trusted hooks, and its rollout logs.
package codex

import (
	"encoding/json"
	"image/color"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/codex/appserver"
)

// Agent is Codex.
type Agent struct {
	agent.Flags
	agent.CommonHooks
}

var (
	_ agent.Driver                 = (*Agent)(nil)
	_ agent.Launcher               = (*Agent)(nil)
	_ agent.Prompter               = (*Agent)(nil)
	_ agent.DirTaker               = (*Agent)(nil)
	_ agent.DirTruster             = (*Agent)(nil)
	_ agent.ModelFlag              = (*Agent)(nil)
	_ agent.EffortFlag             = (*Agent)(nil)
	_ agent.LaunchConfigurer       = (*Agent)(nil)
	_ agent.SandboxArgCleaner      = (*Agent)(nil)
	_ agent.Servers                = (*Agent)(nil)
	_ agent.Hooks                  = (*Agent)(nil)
	_ agent.Logs                   = (*Agent)(nil)
	_ agent.LogStatus              = (*Agent)(nil)
	_ agent.LogAuthErrors          = (*Agent)(nil)
	_ agent.SubAgents              = (*Agent)(nil)
	_ agent.ThreadRewinder         = (*Agent)(nil)
	_ agent.Screen                 = (*Agent)(nil)
	_ agent.Recaller               = (*Agent)(nil)
	_ agent.KeyedAnswers           = (*Agent)(nil)
	_ agent.Modes                  = (*Agent)(nil)
	_ agent.ModelCatalog           = (*Agent)(nil)
	_ agent.DefaultSettingsReader  = (*Agent)(nil)
	_ agent.SideQuestion           = (*Agent)(nil)
	_ agent.Tools                  = (*Agent)(nil)
	_ agent.OneShot                = (*Agent)(nil)
	_ agent.OneShotErrorClassifier = (*Agent)(nil)
	_ agent.Commands               = (*Agent)(nil)
	_ agent.BuiltinCommands        = (*Agent)(nil)
	_ agent.KeymapModes            = (*Agent)(nil)
	_ agent.KeymapRecaller         = (*Agent)(nil)
	_ agent.OverlayDetector        = (*Agent)(nil)
	_ agent.KeymapInterrupter      = (*Agent)(nil)
	_ agent.KeymapSideQuestion     = (*Agent)(nil)
	_ agent.QueueSteer             = (*Agent)(nil)
	_ agent.TUIActions             = (*Agent)(nil)
	_ agent.DriverProber           = (*Agent)(nil)
	_ agent.InstructionDeliverer   = (*Agent)(nil)
	_ agent.InstructionRecorder    = (*Agent)(nil)
)

// New is the Codex driver.
func New() *Agent {
	return &Agent{
		ResumeFlags: []string{"resume"}, ForkFlag: "--fork",
		PickerFlags: []string{"--last", "--all"},
		Inputs:      []string{"--image", "-i"},
		Values:      strings.Fields("--model -m --config -c --profile -p --sandbox -s --ask-for-approval -a --cd -C --add-dir --enable --disable --local-provider --remote --remote-auth-token-env"),
		IsolateFlag: "--no-daemon"}
}

func (*Agent) Info() agent.Info {
	return agent.Info{
		Name: "codex", DisplayName: "Codex", Programs: []string{"codex"}, Command: []string{"codex"},
		// Its standalone installer's.
		Dirs: []string{filepath.Join(".codex", "packages", "standalone", "current", "bin")},
		Icon: "agent-codex", Color: color.NRGBA{0x7b, 0x6c, 0xf0, 0xff},
	}
}

// EffortArgs starts Codex with model_reasoning_effort overridden to effort.
func (*Agent) EffortArgs(effort string) []string {
	return []string{"-c", "model_reasoning_effort=" + jsonString(effort)}
}

// DefaultModelEffort resolves Codex's effective default model and reasoning
// effort from launch flags and `<CODEX_HOME>/config.toml`.
func (*Agent) DefaultModelEffort(l agent.Launch) (model, effort string) {
	return appserver.ReadConfigModelEffort(l.Command, l.Env)
}

// WithFast starts Codex with service_tier overridden to "fast" or "default".
func (*Agent) WithFast(l *agent.Launch, enabled bool) {
	l.Command = append(slices.Clone(l.Command), "-c", "service_tier="+jsonString(appserver.ServiceTierForFastMode(enabled)))
}

// SupportsThreadRewind implements agent.ThreadRewinder for Codex.
func (*Agent) SupportsThreadRewind() bool { return true }

// WithoutOwnSandboxTopLevel implements agent.SandboxArgCleaner for Codex.
func (*Agent) WithoutOwnSandboxTopLevel(args []string) []string {
	return appserver.WithoutOwnSandboxTopLevel(args)
}

// WithServers gives the servers as -c overrides of Codex's mcp_servers
// table, each value TOML, which a JSON string or array of strings also is.
// A server at a URL is given its token in Codex's environment, which only
// the user's processes read, rather than on its command line, which any
// may list.
func (*Agent) WithServers(l *agent.Launch, servers []agent.Server, _, _ string) (func(), error) {
	flags := []string{l.Command[0]}
	hasLoopbackHTTP := false
	for _, s := range servers {
		key := "mcp_servers." + tomlKey(s.ID)
		if s.URL != "" {
			flags = append(flags, "-c", key+".url="+jsonString(s.URL))
			if s.BearerToken != "" {
				env := tokenEnv(s.ID)
				l.SetEnv(env, s.BearerToken)
				flags = append(flags, "-c", key+".bearer_token_env_var="+jsonString(env))
			}
			if agent.IsLoopbackURL(s.URL) {
				hasLoopbackHTTP = true
			}
			continue
		}
		if s.Command == "" {
			continue
		}
		flags = append(flags, "-c", key+".command="+jsonString(s.Command))
		flags = append(flags, "-c", key+".args="+jsonString(s.ArgList()))
		if len(s.Env) > 0 {
			var kv []string
			for _, k := range slices.Sorted(maps.Keys(s.Env)) {
				kv = append(kv, jsonString(k)+"="+jsonString(s.Env[k]))
			}
			flags = append(flags, "-c", key+".env={"+strings.Join(kv, ",")+"}")
		}
	}
	if hasLoopbackHTTP {
		agent.EnsureLocalProxyBypass(l)
	}
	l.Command = append(flags, l.Command[1:]...)
	return func() {}, nil
}

// tokenEnv is the variable that holds the bearer token of server id.
func tokenEnv(id string) string {
	name := []byte("MAKO_MCP_TOKEN_")
	for _, c := range strings.ToUpper(id) {
		if c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' {
			name = append(name, byte(c))
		} else {
			name = append(name, '_')
		}
	}
	return string(name)
}

// tomlKey is id as a TOML key, bare when it can be.
func tomlKey(id string) string {
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return jsonString(id)
		}
	}
	return id
}

func jsonString(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
