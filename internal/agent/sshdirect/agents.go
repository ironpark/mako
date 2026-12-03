// Package sshdirect implements direct-SSH remote operations (sessions, files,
// search, git, and agent info mapping) used by the daemon when a remote SSH
// host does not run makod.
package sshdirect

import (
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// AgentInfos turns a list of remote installed agent names into protocol.AgentInfo
// records (always including shell so users can open a remote terminal).
func AgentInfos(installed []string) []*protocol.AgentInfo {
	seen := map[string]bool{}
	var out []*protocol.AgentInfo

	add := func(name string) {
		if seen[name] {
			return
		}
		seen[name] = true
		info := &protocol.AgentInfo{Name: name}
		if e, ok := registry.Lookup(name); ok {
			info.Icon = e.Info.Icon
			c := e.Info.Color
			if c.A > 0 {
				info.Color = protocol.RGBA(c.R, c.G, c.B, c.A)
			}
			// In direct SSH mode we do not run remote hooks/log readers, so
			// capabilities are terminal-driven (screen rules still run locally).
		}
		out = append(out, info)
	}

	for _, name := range installed {
		add(name)
	}
	add(agentspec.ShellName)
	return out
}
