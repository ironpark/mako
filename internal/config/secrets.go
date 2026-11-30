package config

import (
	"encoding/json"
	"maps"
	"os"
	"path/filepath"
	"slices"

	"github.com/ironpark/mako/internal/agentspec"
	"github.com/ironpark/mako/internal/mcp"
	"github.com/ironpark/mako/internal/secretref"
)

// AgentSecretKey is the secret grants' key of an agent's launch, or of
// one of its profiles'.
func AgentSecretKey(name, profile string) string {
	return "agent:" + agentspec.Target(name, profile)
}

// MCPSecretKey is the secret grants' key of an MCP server.
func MCPSecretKey(id string) string { return "mcp:" + id }

// AgentSecretRefs are the variables of agent name's environment, and its
// profile's on top, given as secret references in the configuration; nil
// for none. A profile's plain value for a variable takes the agent's
// reference away.
func AgentSecretRefs(a agentspec.Agent, profile string) map[string]string {
	env := maps.Clone(a.Env)
	if profile != "" {
		if p, ok := a.Profile(profile); ok {
			if env == nil {
				env = map[string]string{}
			}
			maps.Copy(env, p.Env)
		}
	}
	return secretref.Refs(env)
}

// AgentSecretConsumer is what an agent's launch, or one of its profiles',
// hands its references to: the command and flags configured. ok is false
// when it has no references.
func AgentSecretConsumer(a agentspec.Agent, profile string) (c secretref.Consumer, ok bool) {
	refs := AgentSecretRefs(a, profile)
	if len(refs) == 0 {
		return secretref.Consumer{}, false
	}
	args := slices.Clone(a.Args)
	if profile != "" {
		if p, found := a.Profile(profile); found {
			if p.ReplaceArgs {
				args = slices.Clone(p.Args)
			} else {
				args = append(args, p.Args...)
			}
		}
	}
	return secretref.Consumer{Command: slices.Clone(a.Command), Args: args, Refs: refs}, true
}

// MCPSecretConsumer is what an MCP server's command hands its references
// to. ok is false for a server with no command, or no references in its
// command's environment.
func MCPSecretConsumer(s mcp.Server) (c secretref.Consumer, ok bool) {
	if s.Command == nil || s.Command.Path == "" {
		return secretref.Consumer{}, false
	}
	refs := secretref.Refs(s.Command.Env)
	if len(refs) == 0 {
		return secretref.Consumer{}, false
	}
	return secretref.Consumer{Command: []string{s.Command.Path}, Args: slices.Clone(s.Command.Args), Refs: refs}, true
}

// SecretConsumers are every consumer of references the configuration
// has, by their grants' keys: each agent and profile, the shell, and each
// MCP server.
func SecretConsumers(agents map[string]agentspec.Agent, shell agentspec.Shell, servers map[string]mcp.Server) map[string]secretref.Consumer {
	out := map[string]secretref.Consumer{}
	all := agentspec.WithShell(agents, shell)
	for name := range all {
		a, _ := agentspec.Lookup(name, all)
		if c, ok := AgentSecretConsumer(a, ""); ok {
			out[AgentSecretKey(name, "")] = c
		}
		for _, p := range a.Profiles {
			if c, ok := AgentSecretConsumer(a, p.Name); ok {
				out[AgentSecretKey(name, p.Name)] = c
			}
		}
	}
	for id, s := range servers {
		if c, ok := MCPSecretConsumer(s); ok {
			out[MCPSecretKey(id)] = c
		}
	}
	return out
}

// SecretConsumers are the configuration's consumers of references.
func (cfg *Config) SecretConsumers() map[string]secretref.Consumer {
	return SecretConsumers(cfg.Agents, cfg.Shell, cfg.ContextServers)
}

// SecretGrants are the secret grants of the configuration directory dir;
// "" is Dir.
func SecretGrants(dir string) (*secretref.Grants, error) {
	if dir == "" {
		var err error
		if dir, err = Dir(); err != nil {
			return nil, err
		}
	}
	return secretref.OpenGrants(dir), nil
}

// approveLocalEdits grants each consumer of references that next, which
// the user saves, changes from the file at path: the user's own edit,
// which a peer's sync made before does not hold back. One left as the
// file has it is left as it was granted, or refused.
func approveLocalEdits(path string, next *Config) {
	after := next.SecretConsumers()
	if len(after) == 0 {
		return
	}
	prev := &Config{}
	if body, err := os.ReadFile(path); err == nil {
		if json.Unmarshal(body, prev) != nil {
			prev = &Config{}
		}
		prev.TakeShell()
	}
	before := prev.SecretConsumers()
	grants := secretref.OpenGrants(filepath.Dir(path))
	for key, c := range after {
		if b, ok := before[key]; ok && b.Digest() == c.Digest() {
			continue
		}
		_ = grants.Approve(key, c)
	}
}
