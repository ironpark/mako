package gui

import (
	"slices"
	"strings"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/wire/agentcli"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// targetLabel shows a launch target as the pickers and tabs name it.
func targetLabel(target string) string {
	agent, profile := agentspec.SplitTarget(target)
	if isCloudTarget(agent) {
		agent = T("Claude cloud")
	}
	if profile == "" {
		return agent
	}
	return agent + " · " + profile
}

// sessionTitle is the title a session displays: Name > AutoTitle > Title > label.
func sessionTitle(s *protocol.SessionInfo, title string) string {
	if s.GetName() != "" {
		return s.GetName()
	}
	if s.GetAutoTitle() != "" {
		return s.GetAutoTitle()
	}
	if title != "" {
		return title
	}
	return sessionLabel(s)
}

func sessionLabel(s *protocol.SessionInfo) string {
	return targetLabel(agentspec.Target(s.GetAgent(), s.GetProfile()))
}

// nodeTargets are what can be launched on a node: what it advertises, or,
// for a daemon too old to, this node's own agents.
func nodeTargets(nodes []*protocol.Node, nodeID string, local []string) []string {
	for _, n := range nodes {
		if n.GetId() != nodeID || len(n.GetAgents()) == 0 {
			continue
		}
		var out []string
		for _, a := range n.GetAgents() {
			out = append(out, a.GetName())
			for _, p := range a.GetProfiles() {
				out = append(out, agentspec.Target(a.GetName(), p))
			}
		}
		return out
	}
	return local
}

// nodeOffersCloud reports whether nodeID explicitly supports claude-cloud.
// Unlike nodeTargets, remote nodes with an empty agent list (e.g. Windows or
// older daemons) never inherit the local node's claude-cloud availability.
func nodeOffersCloud(nodes []*protocol.Node, nodeID, selfID string, local []string) bool {
	if nodeID == "" || nodeID == selfID {
		for _, n := range nodes {
			if n.GetId() == selfID {
				if strings.EqualFold(n.GetOs(), "windows") {
					return false
				}
				if len(n.GetAgents()) > 0 {
					return slices.ContainsFunc(n.GetAgents(), func(a *protocol.AgentInfo) bool { return a.GetName() == agentcli.CloudAgent })
				}
				break
			}
		}
		return slices.Contains(local, agentcli.CloudAgent)
	}
	for _, n := range nodes {
		if n.GetId() != nodeID {
			continue
		}
		if strings.EqualFold(n.GetOs(), "windows") || len(n.GetAgents()) == 0 {
			return false
		}
		return slices.ContainsFunc(n.GetAgents(), func(a *protocol.AgentInfo) bool { return a.GetName() == agentcli.CloudAgent })
	}
	return false
}

// nodeInfoIn finds nodeID in conn.Self or nodes.
func nodeInfoIn(conn connState, nodes []*protocol.Node, nodeID string) *protocol.Node {
	if nodeID == "" || conn.Self.GetId() == nodeID {
		return conn.Self
	}
	for _, n := range nodes {
		if n.GetId() == nodeID {
			return n
		}
	}
	return nil
}

// nodeAgentLaunchCaps resolves node-level AgentInfo launch capability bits
// (bits 12..16: CapLaunchFastFlag..CapNoToolsOneShot) for agentName on nodeID.
// When nodeID supports RevisionProviderParity (>= 77), it uses that node's
// advertised AgentInfo.Caps as authoritative (falling back to local registry
// only for uninstalled/unoffered local built-in drafts on self). Legacy (< 77)
// or disconnected nodes fall back to local registry.Lookup.
func nodeAgentLaunchCaps(conn connState, nodes []*protocol.Node, nodeID, agentName string) uint32 {
	if nodeID == "" {
		nodeID = conn.Self.GetId()
	}
	if nodeID != "" && nodeSupportsRevision(conn, nodes, nodeID, protocol.RevisionProviderParity) {
		if n := nodeInfoIn(conn, nodes, nodeID); n != nil {
			for _, ag := range n.GetAgents() {
				if ag.GetName() == agentName {
					return ag.GetCaps()
				}
			}
			// Remote >= 77 node does not advertise agentName: never guess from local registry.
			if conn.Self.GetId() != nodeID {
				return 0
			}
		}
	}
	if e, ok := registry.Lookup(agentName); ok {
		return agent.LaunchCaps(e.Driver)
	}
	return 0
}

func nodeTargetsFor(conn connState, nodes []*protocol.Node, nodeID string, local []string) []string {
	if n := nodeInfoIn(conn, nodes, nodeID); n != nil && len(n.GetAgents()) > 0 {
		out := make([]string, 0, len(n.GetAgents()))
		for _, a := range n.GetAgents() {
			out = append(out, a.GetName())
			for _, p := range a.GetProfiles() {
				out = append(out, agentspec.Target(a.GetName(), p))
			}
		}
		return out
	}
	return nodeTargets(nodes, nodeID, local)
}

// nodeOneShotTargets returns the agent/profile targets offered on nodeID for
// one-shot prompts. When noTools is true on a RevisionProviderParity (>= 77)
// node, only agents advertising CapNoToolsOneShot are included; normal
// one-shot and session pickers (noTools == false) remain unrestricted.
func nodeOneShotTargets(conn connState, nodes []*protocol.Node, nodeID string, local []string, noTools bool) []string {
	if nodeID == "" {
		nodeID = conn.Self.GetId()
	}
	targets := sessionAgentTargets(nodeTargetsFor(conn, nodes, nodeID, local))
	if !noTools {
		return targets
	}
	parity := nodeID != "" && nodeSupportsRevision(conn, nodes, nodeID, protocol.RevisionProviderParity)
	out := make([]string, 0, len(targets))
	for _, t := range targets {
		ag, _ := agentspec.SplitTarget(t)
		if parity {
			if nodeAgentLaunchCaps(conn, nodes, nodeID, ag)&protocol.CapNoToolsOneShot != 0 {
				out = append(out, t)
			}
			continue
		}
		if nt, ok := registry.As[agent.NoToolsOneShot](ag); ok && nt.SupportsNoToolsOneShot() {
			out = append(out, t)
		}
	}
	return out
}
