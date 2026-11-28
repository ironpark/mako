package transcript

import (
	"strings"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/acp"
	"github.com/ironpark/mako/internal/agents"
)

// logsOf is the logs of the agent called name, when it writes them down.
func logsOf(name string) (agent.Logs, bool) { return agents.As[agent.Logs](name) }

// logsFor returns the generic ACP transcript driver whenever path is a
// Mako-owned ACP transcript (.acp.jsonl), otherwise the native driver for name.
func logsFor(name, path string) (agent.Logs, bool) {
	if acp.IsLogPath(path) {
		return acp.Default(), true
	}
	if a, ok := logsOf(name); ok {
		return a, true
	}
	return nil, false
}

// Supported reports whether agent writes a native log this package reads.
func Supported(agent string) bool {
	_, ok := logsOf(agent)
	return ok
}

// SupportedFor reports whether agent or bound transcript path is readable.
func SupportedFor(agent, path string) bool {
	_, ok := logsFor(agent, path)
	return ok
}

// Env is the part of a process's environment that says where agents' logs
// are: environ with overrides applied. Credentials stay out.
func Env(environ []string, overrides map[string]string) map[string]string {
	out := map[string]string{}
	for _, entry := range environ {
		if key, value, ok := strings.Cut(entry, "="); ok && envKey(key) {
			out[key] = value
		}
	}
	for key, value := range overrides {
		if envKey(key) {
			out[key] = value
		}
	}
	return out
}

func envKey(key string) bool {
	if key == "HOME" || key == acp.LogsEnvKey {
		return true
	}
	for _, d := range agents.All() {
		if l, ok := d.(agent.Logs); ok && l.Place().RootEnv == key {
			return true
		}
	}
	return false
}
