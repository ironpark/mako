package config

import (
	"maps"
	"slices"
	"strconv"
	"strings"

	agentspec "github.com/ironpark/mako/internal/agent/agentspec/spec"
	"github.com/ironpark/mako/internal/dev/mcp"
	"github.com/ironpark/mako/internal/sys/secretref"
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
// hands its references to: the command, flags, and synced execution/policy
// fields configured. ok is false when it has no references.
func AgentSecretConsumer(a agentspec.Agent, profile string) (c secretref.Consumer, ok bool) {
	refs := AgentSecretRefs(a, profile)
	if len(refs) == 0 {
		return secretref.Consumer{}, false
	}
	args := slices.Clone(a.Args)
	yolo := a.Yolo
	permission := a.Permission
	sandbox := a.Sandbox
	model := a.Model
	effort := a.Effort
	fast := a.Fast
	commitSig := a.Claude.CommitSignatureEnabled()
	agentsMD := a.Claude.AgentsMDFallbackEnabled()
	autoMemory := a.Claude.AutoMemoryEnabled()
	// Digests written by earlier versions read a profile's signature as either
	// its own alone (ownCommitSig) or on whenever its agent's was
	// (unionCommitSig).
	ownCommitSig, unionCommitSig := commitSig, commitSig
	var ctxServers *[]string
	if profile != "" {
		if p, found := a.Profile(profile); found {
			if p.ReplaceArgs {
				args = slices.Clone(p.Args)
			} else {
				args = append(args, p.Args...)
			}
			if p.Yolo != nil {
				yolo = *p.Yolo
			}
			if p.Permission != "" {
				permission = p.Permission
			}
			if p.Sandbox != "" {
				sandbox = p.Sandbox
			}
			if p.Model != "" {
				model = p.Model
			}
			if p.Effort != "" {
				effort = p.Effort
			}
			if p.Fast != nil {
				fast = p.Fast
			}
			commitSig = p.EffectiveCommitSignature(a)
			ownCommitSig = p.Claude.CommitSignatureEnabled()
			unionCommitSig = unionCommitSig || ownCommitSig
			agentsMD = p.EffectiveAgentsMDFallback(a)
			autoMemory = p.EffectiveAutoMemory(a)
			ctxServers = p.ContextServers
		}
	}
	buildPolicy := func(sig, includeOverrides, includeACP bool) []string {
		p := []string{
			"yolo=" + strconv.FormatBool(yolo),
			"permission=" + permission,
			"sandbox=" + sandbox,
			"model=" + model,
			"effort=" + effort,
			"commit_signature=" + strconv.FormatBool(sig),
			"protocol=" + a.Protocol,
		}
		if fast != nil {
			p = append(p, "fast="+strconv.FormatBool(*fast))
		}
		if ctxServers != nil {
			list := slices.Clone(*ctxServers)
			slices.Sort(list)
			p = append(p, "context_servers="+strings.Join(list, ","))
		}
		if includeOverrides {
			if !agentsMD {
				p = append(p, "agents_md_fallback=false")
			}
			if !autoMemory {
				p = append(p, "auto_memory=false")
			}
		}
		if includeACP && a.IsACP() {
			var version, transport, authMethod string
			var allowFS, allowTerminal bool
			if a.ACP != nil {
				if v, err := a.ACP.EffectiveVersion(); err == nil {
					if v != agentspec.ACPVersionAuto {
						version = v
					}
				} else {
					version = strings.ToLower(strings.TrimSpace(a.ACP.Version))
				}
				if t, err := a.ACP.EffectiveTransport(); err == nil {
					if t != agentspec.ACPTransportStdio {
						transport = t
					}
				} else {
					transport = strings.ToLower(strings.TrimSpace(a.ACP.Transport))
				}
				allowFS = a.ACP.AllowFS
				allowTerminal = a.ACP.AllowTerminal
				authMethod = strings.TrimSpace(a.ACP.AuthMethod)
			}
			p = append(p,
				"acp.transport="+transport,
				"acp.version="+version,
				"acp.allow_fs="+strconv.FormatBool(allowFS),
				"acp.allow_terminal="+strconv.FormatBool(allowTerminal),
				"acp.auth_method="+authMethod,
			)
		}
		return p
	}
	cmd := slices.Clone(a.Command)
	c = secretref.Consumer{Command: cmd, Args: args, Refs: refs, Policy: buildPolicy(commitSig, true, true)}
	appendLegacy := func(d string) {
		if d != "" && !slices.Contains(c.LegacyDigests, d) {
			c.LegacyDigests = append(c.LegacyDigests, d)
		}
	}
	legacyDigest := func(sig, includeOverrides, includeACP bool) string {
		return secretref.Consumer{Command: cmd, Args: args, Refs: refs, Policy: buildPolicy(sig, includeOverrides, includeACP)}.Digest()
	}
	if unionCommitSig != ownCommitSig && agentsMD && autoMemory {
		appendLegacy(legacyDigest(unionCommitSig, false, false))
	}
	if ownCommitSig != commitSig {
		appendLegacy(legacyDigest(ownCommitSig, true, true))
	}
	if a.IsACP() {
		appendLegacy(legacyDigest(ownCommitSig, true, false))
	}
	return c, true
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
	policy := []string{"enabled=" + strconv.FormatBool(s.On())}
	return secretref.Consumer{Command: []string{s.Command.Path}, Args: slices.Clone(s.Command.Args), Refs: refs, Policy: policy}, true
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

// HeldSecretConsumer is a consumer of references a peer's sync changed,
// which reads none until this node's user approves it as it is.
type HeldSecretConsumer struct {
	Key string
	secretref.Consumer
}

// CommandLine is what the consumer runs, its command and flags, on one
// line and each word told apart: quoted as a shell would read it, or, a
// word with a character that does not print (a line break, a tab, a
// control or reordering mark), Go-quoted with that character escaped.
func (h HeldSecretConsumer) CommandLine() string {
	argv := slices.Concat(h.Command, h.Args)
	if len(h.Command) == 0 {
		var isACP bool
		var transport string
		for _, entry := range h.Policy {
			if k, v, ok := strings.Cut(entry, "="); ok {
				switch k {
				case "protocol":
					isACP = strings.EqualFold(strings.TrimSpace(v), agentspec.ProtocolACP)
				case "acp.transport":
					transport = strings.TrimSpace(v)
				}
			}
		}
		if isACP {
			label := "acp (endpoint)"
			if transport != "" {
				label = "acp:" + transport + " (endpoint)"
			}
			if len(h.Args) == 0 {
				return label
			}
			words := make([]string, 0, 1+len(h.Args))
			words = append(words, label)
			for _, a := range h.Args {
				if strings.ContainsFunc(a, func(r rune) bool { return !strconv.IsPrint(r) }) {
					words = append(words, strconv.Quote(a))
				} else {
					words = append(words, agentspec.JoinArgs([]string{a}))
				}
			}
			return strings.Join(words, " ")
		}
	}
	words := make([]string, len(argv))
	for i, a := range argv {
		if strings.ContainsFunc(a, func(r rune) bool { return !strconv.IsPrint(r) }) {
			words[i] = strconv.Quote(a)
		} else {
			words[i] = agentspec.JoinArgs([]string{a})
		}
	}
	return strings.Join(words, " ")
}

// Vars are the variables the consumer reads references into, sorted.
// Their references are not shown.
func (h HeldSecretConsumer) Vars() []string { return slices.Sorted(maps.Keys(h.Refs)) }

// HeldSecretConsumers are the consumers of cfg that grants hold back, as
// a peer's sync left them, sorted by key: what `mako secrets approve` and
// the window's settings show, and approve each of with Approve.
func HeldSecretConsumers(grants *secretref.Grants, cfg *Config) ([]HeldSecretConsumer, error) {
	consumers := cfg.SecretConsumers()
	keys, err := grants.Held(consumers)
	if err != nil {
		return nil, err
	}
	out := make([]HeldSecretConsumer, 0, len(keys))
	for _, key := range keys {
		out = append(out, HeldSecretConsumer{Key: key, Consumer: consumers[key]})
	}
	return out, nil
}

// Approve lets h read its references as it was shown, refused with
// secretref.ErrChanged when a sync changed it since.
func (h HeldSecretConsumer) Approve(grants *secretref.Grants) error {
	return grants.ApproveHeld(h.Key, h.Consumer)
}

// updateSecretGrants updates secret-grants.json after merging or saving next
// over beforeDoc. When beforeDoc held a peer-synced consumer, the hold is
// carried forward onto next's consumer unless the user saw the held command
// (in baseCfg, when given) and edited its executable command, flags, or secret
// references directly.
func updateSecretGrants(dir string, beforeDoc *Document, next *Config, baseCfg *Config, renamedConsumers map[string]string) {
	if next == nil {
		return
	}
	after := next.SecretConsumers()
	if len(after) == 0 {
		return
	}
	// Track whether any secret-bearing section on disk failed to decode as a
	// whole; when one did, never auto-approve edits, only propagate holds.
	unreadableBefore := false
	if beforeDoc != nil {
		for _, sec := range []string{"agents", "shell", "context_servers"} {
			if beforeDoc.SectionError(sec) != nil {
				unreadableBefore = true
				break
			}
		}
	}

	var before map[string]secretref.Consumer
	if beforeDoc != nil && beforeDoc.Exists {
		before = beforeDoc.Config.SecretConsumers()
	}
	var base map[string]secretref.Consumer
	if baseCfg != nil {
		base = baseCfg.SecretConsumers()
	}

	grants := secretref.OpenGrants(dir)
	for key, c := range after {
		beforeKey := key
		if orig, ok := renamedConsumers[key]; ok && orig != "" {
			beforeKey = orig
		}
		b, hadBefore := before[beforeKey]
		if hadBefore && b.Digest() == c.Digest() && beforeKey == key {
			continue
		}
		if hadBefore {
			held, err := grants.IsHeld(beforeKey, b)
			if err != nil {
				continue
			}
			if held {
				canApprove := false
				if baseCfg == nil {
					canApprove = !c.SameExec(b)
				} else if baseC, hadBase := base[beforeKey]; hadBase {
					canApprove = baseC.SameExec(b) && !c.SameExec(b)
				}
				if !canApprove {
					_ = grants.MarkSynced(key, c)
					continue
				}
			}
		}
		if unreadableBefore {
			continue
		}
		_ = grants.ApproveLocalEdit(key, c)
	}
}
