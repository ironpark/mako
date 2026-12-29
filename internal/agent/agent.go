// Package agent is what mako asks of an agent it works with: what it is,
// how its command line picks a conversation, how it takes MCP servers and
// hooks, what its hooks report, and how its logs read. Each agent answers
// in a driver of its own, in a package under this one, and the registry
// package lists them. Only Info is asked of every driver; the rest are
// capabilities a driver has or lacks, and mako follows of an agent what
// its driver has.
package agent

import (
	"image/color"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// Driver is one agent mako knows.
type Driver interface {
	Info() Info
}

// Info is what an agent is.
type Info struct {
	Name string // as a launch target names it: claude
	// DisplayName is the human-readable agent label shown in settings UIs
	// (e.g. "Claude Code", "Codex"); empty falls back to Name.
	DisplayName string
	// Programs are the executables that are the agent, without a
	// Windows .exe: a launch runs the agent when it runs one of them.
	Programs []string
	Command  []string // the command line a fresh configuration launches it with
	// Dirs are the folders, under the home folder, its own installer puts
	// it in, as well as the ones installers share (Find).
	Dirs  []string
	Icon  string // the GUI's glyph for it
	Color color.NRGBA
}

// Caps are the protocol's static driver Cap bits (bits 0..7) for what d has.
// Dynamic per-session capabilities (bits 8..11) belong exclusively on
// Session.SetDynamicCaps, and node-level launch capabilities (bits 12..16)
// belong on LaunchCaps / AgentInfo.Caps.
func Caps(d Driver) uint32 {
	var caps uint32
	if _, ok := d.(Logs); ok {
		caps |= protocol.CapChat
	}
	if _, ok := d.(Hooks); ok {
		caps |= protocol.CapHooks
	}
	if _, ok := d.(SubAgents); ok {
		caps |= protocol.CapSubAgents
	}
	if _, ok := d.(KeyedAnswers); ok {
		caps |= protocol.CapAnswerKeys
	}
	if _, ok := d.(SideQuestion); ok {
		caps |= protocol.CapSideQuestion
	}
	return caps
}

// LaunchCaps are the node-level AgentInfo capability bits (bits 12..16) for
// what driver d supports at launch or in zero-tool one-shot execution.
func LaunchCaps(d Driver) uint32 {
	if d == nil {
		return 0
	}
	var caps uint32
	if lc, ok := d.(LaunchConfigurer); ok {
		c := lc.LaunchCapabilities()
		if c.Fast {
			caps |= protocol.CapLaunchFastFlag
		}
		if c.CommitSignature {
			caps |= protocol.CapCommitSignature
		}
		if c.AgentsMDFallback {
			caps |= protocol.CapAgentsMDFallback
		}
		if c.AutoMemory {
			caps |= protocol.CapAutoMemory
		}
	}
	if nt, ok := d.(NoToolsOneShot); ok && nt.SupportsNoToolsOneShot() {
		caps |= protocol.CapNoToolsOneShot
	}
	return caps
}
