// Package launchgate holds the daemon's launch validation token
// (CheckedLaunch, Invariant I9) and the sandbox floor lattice every launch is
// resolved on. Only package daemon can mint a CheckedLaunch (see Issuer);
// bridge runtime packages (codexbridge, acpbridge, ...) accept one as proof
// that a launch passed the daemon's single validation gate.
package launchgate

import (
	"context"
	"strings"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
)

// SandboxOrigin captures every mandatory sandbox floor source for a launch.
// For joins every source monotonically on the lattice
// "" < "workspace-ssh" < "workspace", strictly preserving
// agentspec.InheritedSandbox's workspace-ssh truth table (never widening).
type SandboxOrigin struct {
	// Parent is an immutable ExecRef captured from the spawning/asking parent
	// session so floor resolution never re-reads mutable parent state (#187-3).
	Parent sessionstore.ExecRef
	// ParentFloor is an explicit parent/context sandbox floor when no ExecRef
	// is present (e.g. direct storeSessions().Sandbox(parentID) or withSandboxFloor).
	ParentFloor string
	// Prior is the sandbox mode of an existing session being resumed, switched,
	// rewound, or forked.
	Prior string
	// PriorPreserved keeps Prior as the base mode (instead of configured) for
	// in-place resume/rewind/reattach whose conversation resides in Prior's home,
	// while still honoring stricter Parent/FolderTaint/PluginFloor floors.
	PriorPreserved bool
	// PriorSwitch ratchets Prior monotonically against configured during a
	// mid-session agent switch ("" -> workspace-ssh -> workspace) while keeping
	// workspace-ssh when switching to an unsandboxed target.
	PriorSwitch bool
	// FolderTaint is the strictest sandbox mode associated with the target
	// checkout/folder (from Daemon.folderSandbox).
	FolderTaint string
	// PluginFloor is an explicit minimum sandbox floor supplied by a plugin or
	// one-shot option (e.g. plugin.AgentStart.MinSandbox or oneShotOptions.minSandbox).
	PluginFloor string
	// NoTools tightens workspace-ssh to workspace when tools are disabled.
	NoTools bool
}

// NormalizeFloor maps any unrecognized non-empty sandbox mode to the
// strictest mode ("workspace") so unknown values fail closed.
func NormalizeFloor(mode string) string {
	mode = strings.TrimSpace(mode)
	switch mode {
	case "", agentspec.SandboxWorkspaceSSH, agentspec.SandboxWorkspace:
		return mode
	default:
		return agentspec.SandboxWorkspace
	}
}

// latticeJoin computes the monotonic join on "" < "workspace-ssh" < "workspace"
// used for mid-session switch ratcheting (never relaxing an existing sandbox,
// and allowing workspace-ssh to remain workspace-ssh when switching to an
// unsandboxed agent).
func latticeJoin(a, b string) string {
	a = NormalizeFloor(a)
	b = NormalizeFloor(b)
	switch {
	case a == "":
		return b
	case b == "":
		return a
	case a == agentspec.SandboxWorkspace || b == agentspec.SandboxWorkspace:
		return agentspec.SandboxWorkspace
	default:
		return agentspec.SandboxWorkspaceSSH
	}
}

// For is the daemon's single sandbox lattice join function.
//
// Truth table guarantees:
//   - Never widens any floor in o (Parent, ParentFloor, Prior, FolderTaint, PluginFloor).
//   - Strictly preserves agentspec.InheritedSandbox's workspace-ssh truth table:
//     SSH agent access is granted only when both inherited floor and target allow it.
//   - When o.NoTools is true, workspace-ssh is tightened to workspace.
func For(o SandboxOrigin, configured string) string {
	base := NormalizeFloor(configured)
	switch {
	case o.PriorPreserved:
		base = NormalizeFloor(o.Prior)
	case !o.PriorSwitch && o.Prior != "":
		base = agentspec.InheritedSandbox(NormalizeFloor(o.Prior), base)
	}

	// Fold all non-empty external floors monotonically using InheritedSandbox.
	floor := ""
	foldFloor := func(m string) {
		m = NormalizeFloor(m)
		if m == "" {
			return
		}
		if floor == "" {
			floor = m
			return
		}
		floor = agentspec.InheritedSandbox(floor, m)
	}
	if !o.Parent.IsZero() {
		foldFloor(o.Parent.Origin().SandboxFloor)
	}
	foldFloor(o.ParentFloor)
	foldFloor(o.FolderTaint)
	foldFloor(o.PluginFloor)

	// Evaluate the target against external floors before ratcheting a switch.
	// Prior SSH access cannot supply a missing opt-in from the new target.
	mode := agentspec.InheritedSandbox(floor, base)
	if o.PriorSwitch && !o.PriorPreserved {
		mode = latticeJoin(o.Prior, mode)
	}
	if o.NoTools && mode == agentspec.SandboxWorkspaceSSH {
		mode = agentspec.SandboxWorkspace
	}
	return mode
}

// Merge combines two SandboxOrigin values monotonically without dropping any
// floor or ExecRef witness.
func Merge(a, b SandboxOrigin) SandboxOrigin {
	out := a
	if out.Parent.IsZero() && !b.Parent.IsZero() {
		out.Parent = b.Parent
	} else if !b.Parent.IsZero() && b.Parent.Origin().SandboxFloor != "" {
		out.ParentFloor = JoinFloors(out.ParentFloor, b.Parent.Origin().SandboxFloor)
	}
	out.ParentFloor = JoinFloors(out.ParentFloor, b.ParentFloor)
	out.FolderTaint = JoinFloors(out.FolderTaint, b.FolderTaint)
	out.PluginFloor = JoinFloors(out.PluginFloor, b.PluginFloor)
	switch {
	case a.Prior != "" && b.Prior != "":
		out.Prior = JoinFloors(a.Prior, b.Prior)
		out.PriorPreserved = a.PriorPreserved && b.PriorPreserved
		out.PriorSwitch = a.PriorSwitch && b.PriorSwitch
	case b.Prior != "":
		out.Prior = b.Prior
		out.PriorPreserved = b.PriorPreserved
		out.PriorSwitch = b.PriorSwitch
	case a.Prior != "":
		// Keep a's Prior and its mode flags; do not let an empty-Prior side's
		// relaxation flags weaken a's Prior.
		out.Prior = a.Prior
		out.PriorPreserved = a.PriorPreserved
		out.PriorSwitch = a.PriorSwitch
	default:
		out.Prior = ""
		out.PriorPreserved = a.PriorPreserved || b.PriorPreserved
		out.PriorSwitch = false
	}
	if b.NoTools {
		out.NoTools = true
	}
	return out
}

// JoinFloors joins two sandbox floors via agentspec.InheritedSandbox, treating
// an empty floor as absent.
func JoinFloors(a, b string) string {
	a = NormalizeFloor(a)
	b = NormalizeFloor(b)
	switch {
	case a == "":
		return b
	case b == "":
		return a
	default:
		return agentspec.InheritedSandbox(a, b)
	}
}

type originKey struct{}

// WithOrigin attaches a SandboxOrigin to ctx (merged monotonically with any
// origin already there) so downstream starts inherit immutable
// parent/folder/plugin floors without mutable map side-tables.
func WithOrigin(ctx context.Context, origin SandboxOrigin) context.Context {
	return context.WithValue(ctx, originKey{}, Merge(OriginOf(ctx), origin))
}

// OriginOf returns the SandboxOrigin attached to ctx, or the zero origin.
func OriginOf(ctx context.Context) SandboxOrigin {
	if ctx == nil {
		return SandboxOrigin{}
	}
	v, _ := ctx.Value(originKey{}).(SandboxOrigin)
	return v
}
