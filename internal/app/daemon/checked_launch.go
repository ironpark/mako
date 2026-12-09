package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/sys/sandbox"
)

// SandboxOrigin captures every mandatory sandbox floor source for a launch.
// sandboxFor joins every source monotonically on the lattice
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

// normalizeSandboxFloor maps any unrecognized non-empty sandbox mode to the
// strictest mode ("workspace") so unknown values fail closed.
func normalizeSandboxFloor(mode string) string {
	mode = strings.TrimSpace(mode)
	switch mode {
	case "", agentspec.SandboxWorkspaceSSH, agentspec.SandboxWorkspace:
		return mode
	default:
		return agentspec.SandboxWorkspace
	}
}

// sandboxLatticeJoin computes the monotonic join on "" < "workspace-ssh" < "workspace"
// used for mid-session switch ratcheting (never relaxing an existing sandbox,
// and allowing workspace-ssh to remain workspace-ssh when switching to an
// unsandboxed agent).
func sandboxLatticeJoin(a, b string) string {
	a = normalizeSandboxFloor(a)
	b = normalizeSandboxFloor(b)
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

// sandboxFor is the daemon's single sandbox lattice join function.
//
// Truth table guarantees:
//   - Never widens any floor in o (Parent, ParentFloor, Prior, FolderTaint, PluginFloor).
//   - Strictly preserves agentspec.InheritedSandbox's workspace-ssh truth table:
//     SSH agent access is granted only when both inherited floor and target allow it.
//   - When o.NoTools is true, workspace-ssh is tightened to workspace.
func sandboxFor(o SandboxOrigin, configured string) string {
	configured = normalizeSandboxFloor(configured)

	// 1. Base mode from Prior vs configured.
	var base string
	switch {
	case o.PriorPreserved:
		base = normalizeSandboxFloor(o.Prior)
	case o.PriorSwitch:
		base = sandboxLatticeJoin(o.Prior, configured)
	case o.Prior != "":
		base = agentspec.InheritedSandbox(normalizeSandboxFloor(o.Prior), configured)
	default:
		base = configured
	}

	// 2. Fold all non-empty external floors monotonically using InheritedSandbox.
	floor := ""
	foldFloor := func(m string) {
		m = normalizeSandboxFloor(m)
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

	// 3. Apply combined floor against base via agentspec.InheritedSandbox.
	mode := agentspec.InheritedSandbox(floor, base)
	if o.NoTools && mode == agentspec.SandboxWorkspaceSSH {
		mode = agentspec.SandboxWorkspace
	}
	return mode
}

// mergeSandboxOrigin combines two SandboxOrigin values monotonically without
// dropping any floor or ExecRef witness.
func mergeSandboxOrigin(a, b SandboxOrigin) SandboxOrigin {
	out := a
	if out.Parent.IsZero() && !b.Parent.IsZero() {
		out.Parent = b.Parent
	} else if !b.Parent.IsZero() && b.Parent.Origin().SandboxFloor != "" {
		out.ParentFloor = joinFloorStrings(out.ParentFloor, b.Parent.Origin().SandboxFloor)
	}
	out.ParentFloor = joinFloorStrings(out.ParentFloor, b.ParentFloor)
	out.FolderTaint = joinFloorStrings(out.FolderTaint, b.FolderTaint)
	out.PluginFloor = joinFloorStrings(out.PluginFloor, b.PluginFloor)
	if b.Prior != "" {
		if out.Prior == "" {
			out.Prior = b.Prior
		} else {
			out.Prior = joinFloorStrings(out.Prior, b.Prior)
		}
	}
	if b.PriorPreserved {
		out.PriorPreserved = true
	}
	if b.PriorSwitch {
		out.PriorSwitch = true
	}
	if b.NoTools {
		out.NoTools = true
	}
	return out
}

func joinFloorStrings(a, b string) string {
	a = normalizeSandboxFloor(a)
	b = normalizeSandboxFloor(b)
	switch {
	case a == "":
		return b
	case b == "":
		return a
	default:
		return agentspec.InheritedSandbox(a, b)
	}
}

type sandboxOriginKey struct{}

// withSandboxOrigin attaches a SandboxOrigin to ctx so downstream starts
// inherit immutable parent/folder/plugin floors without mutable map side-tables.
func withSandboxOrigin(ctx context.Context, origin SandboxOrigin) context.Context {
	existing := sandboxOriginOf(ctx)
	return context.WithValue(ctx, sandboxOriginKey{}, mergeSandboxOrigin(existing, origin))
}

func sandboxOriginOf(ctx context.Context) SandboxOrigin {
	if ctx == nil {
		return SandboxOrigin{}
	}
	v, _ := ctx.Value(sandboxOriginKey{}).(SandboxOrigin)
	return v
}

// CheckedLaunch is the compile-time validation token (Invariant I9).
// Its fields are unexported and constructible ONLY by checkLaunchAndSandbox
// (and derived via Aux / MaterializeHome / MaterializeSandbox / RelocateDir /
// MutateLaunch). Every process and transport execution entry accepts
// CheckedLaunch rather than raw agentspec.Launch.
type CheckedLaunch struct {
	validated   bool
	agentName   string
	profile     string
	target      string
	launch      agentspec.Launch
	box         *sandbox.Spec
	sandboxHome string
	dir         string
	extraDirs   []string
	roots       []string
	origin      SandboxOrigin
	remote      bool
	confinement confinement
}

func cloneAgentspecLaunch(src agentspec.Launch) agentspec.Launch {
	cp := src
	cp.Command = slices.Clone(src.Command)
	cp.Shown = slices.Clone(src.Shown)
	cp.Env = maps.Clone(src.Env)
	if src.ContextServers != nil {
		cs := slices.Clone(*src.ContextServers)
		cp.ContextServers = &cs
	}
	if src.ACP != nil {
		acpCopy := *src.ACP
		cp.ACP = &acpCopy
	}
	return cp
}

func cloneSandboxSpec(src *sandbox.Spec) *sandbox.Spec {
	if src == nil {
		return nil
	}
	cp := *src
	cp.Roots = slices.Clone(src.Roots)
	cp.Hidden = slices.Clone(src.Hidden)
	cp.Readable = slices.Clone(src.Readable)
	cp.ReadOnly = slices.Clone(src.ReadOnly)
	cp.Writable = slices.Clone(src.Writable)
	cp.Sockets = slices.Clone(src.Sockets)
	cp.DenyLoopbackPorts = slices.Clone(src.DenyLoopbackPorts)
	cp.DenyPorts = slices.Clone(src.DenyPorts)
	return &cp
}

// Valid reports whether c was constructed by the daemon's validation gate.
func (c CheckedLaunch) Valid() bool { return c.validated }

func (c CheckedLaunch) Agent() string            { return c.agentName }
func (c CheckedLaunch) Profile() string          { return c.profile }
func (c CheckedLaunch) Target() string           { return c.target }
func (c CheckedLaunch) Sandbox() string          { return c.launch.Sandbox }
func (c CheckedLaunch) SandboxHome() string      { return c.sandboxHome }
func (c CheckedLaunch) Dir() string              { return c.dir }
func (c CheckedLaunch) ExtraDirs() []string      { return slices.Clone(c.extraDirs) }
func (c CheckedLaunch) Roots() []string          { return slices.Clone(c.roots) }
func (c CheckedLaunch) Origin() SandboxOrigin    { return c.origin }
func (c CheckedLaunch) Remote() bool             { return c.remote }
func (c CheckedLaunch) IsACP() bool              { return c.launch.IsACP() }
func (c CheckedLaunch) IsRemoteACP() bool        { return c.launch.IsRemoteACP() }
func (c CheckedLaunch) Protocol() string         { return c.launch.Protocol }
func (c CheckedLaunch) Launch() agentspec.Launch { return cloneAgentspecLaunch(c.launch) }
func (c CheckedLaunch) Command() []string        { return slices.Clone(c.launch.Command) }
func (c CheckedLaunch) Shown() []string          { return slices.Clone(c.launch.Shown) }
func (c CheckedLaunch) Env() map[string]string   { return maps.Clone(c.launch.Env) }
func (c CheckedLaunch) Box() *sandbox.Spec       { return cloneSandboxSpec(c.box) }

// Aux derives a CheckedLaunch for an auxiliary helper process (e.g. Codex
// capability probe, RewindThreadStdio, OMP fork sidecar) that inherits c's
// exact validated sandbox.Spec, sandbox/isolated home, env, dir, and confinement
// without re-reading daemon config.
func (c CheckedLaunch) Aux(argv []string) CheckedLaunch {
	next := c
	next.launch = cloneAgentspecLaunch(c.launch)
	next.launch.Command = slices.Clone(argv)
	next.launch.Shown = slices.Clone(argv)
	next.box = cloneSandboxSpec(c.box)
	next.extraDirs = slices.Clone(c.extraDirs)
	next.roots = slices.Clone(c.roots)
	return next
}

// WrapCommand wraps argv in c's validated sandbox confinement when c is
// sandboxed, or returns a clone of argv when unsandboxed. Fails closed if c
// was not validated or if a sandboxed launch has no materialized sandbox.Spec.
func (c CheckedLaunch) WrapCommand(argv []string) ([]string, error) {
	if !c.validated {
		return nil, errors.New("unchecked launch")
	}
	if len(argv) == 0 {
		return nil, errors.New("empty command")
	}
	if c.launch.Sandbox == "" {
		return slices.Clone(argv), nil
	}
	if c.box == nil {
		return nil, errors.New("workspace sandbox: missing materialized sandbox spec")
	}
	conf := c.confinement
	if conf == nil {
		conf = systemSandbox{}
	}
	return conf.Command(*c.box, argv)
}

// CommandArgv returns the final executable argv for c (wrapped in c's sandbox
// confinement when sandboxed).
func (c CheckedLaunch) CommandArgv() ([]string, error) {
	return c.WrapCommand(c.launch.Command)
}

// MutateLaunch clones c and applies fn to its agentspec.Launch while keeping
// the validated Sandbox mode strictly immutable (cannot be cleared or weakened).
func (c CheckedLaunch) MutateLaunch(fn func(*agentspec.Launch)) CheckedLaunch {
	next := c
	next.launch = cloneAgentspecLaunch(c.launch)
	next.box = cloneSandboxSpec(c.box)
	next.extraDirs = slices.Clone(c.extraDirs)
	next.roots = slices.Clone(c.roots)
	if fn != nil {
		fn(&next.launch)
	}
	// Preserve validated sandbox mode immutably.
	next.launch.Sandbox = c.launch.Sandbox
	return next
}

// WithBoxMutated clones c and applies fn to a clone of its materialized
// sandbox.Spec (no-op if c.box is nil).
func (c CheckedLaunch) WithBoxMutated(fn func(*sandbox.Spec)) CheckedLaunch {
	next := c
	next.launch = cloneAgentspecLaunch(c.launch)
	next.box = cloneSandboxSpec(c.box)
	next.extraDirs = slices.Clone(c.extraDirs)
	next.roots = slices.Clone(c.roots)
	if next.box != nil && fn != nil {
		fn(next.box)
	}
	return next
}

// WithSandboxSpec attaches a pre-constructed sandbox.Spec (used during crash
// reattach recovery when reusing the existing temp dir) while preserving
// CheckedLaunch invariants.
func (c CheckedLaunch) WithSandboxSpec(box *sandbox.Spec) CheckedLaunch {
	next := c
	next.launch = cloneAgentspecLaunch(c.launch)
	next.box = cloneSandboxSpec(box)
	next.extraDirs = slices.Clone(c.extraDirs)
	next.roots = slices.Clone(c.roots)
	return next
}

// MaterializeHome applies isolated or sandbox home env onto a clone of c.
func (c CheckedLaunch) MaterializeHome(d *Daemon) (CheckedLaunch, error) {
	if !c.validated {
		return CheckedLaunch{}, errors.New("unchecked launch")
	}
	next := c
	next.launch = cloneAgentspecLaunch(c.launch)
	next.box = cloneSandboxSpec(c.box)
	next.extraDirs = slices.Clone(c.extraDirs)
	next.roots = slices.Clone(c.roots)
	home, err := d.withSandboxHome(next.agentName, &next.launch)
	if err != nil {
		return CheckedLaunch{}, err
	}
	next.sandboxHome = home
	return next, nil
}

// MaterializeSandbox creates the per-run sandbox temp directory and attaches
// the resulting *sandbox.Spec and sandbox env vars onto a clone of c.
func (c CheckedLaunch) MaterializeSandbox(d *Daemon, runID string) (CheckedLaunch, func(), error) {
	if !c.validated {
		return CheckedLaunch{}, nil, errors.New("unchecked launch")
	}
	if c.launch.Sandbox == "" {
		return c, func() {}, nil
	}
	next := c
	next.launch = cloneAgentspecLaunch(c.launch)
	next.extraDirs = slices.Clone(c.extraDirs)
	next.roots = slices.Clone(c.roots)
	spec, removeTemp, err := d.newSandbox(runID, next.agentName, next.launch.Sandbox, next.roots, next.sandboxHome, &next.launch.Launch)
	if err != nil {
		return CheckedLaunch{}, nil, err
	}
	next.box = spec
	return next, removeTemp, nil
}

// RelocateDir updates c's working directory and extraDirs (e.g. after creating
// a worktree or moving a one-shot to a checkout) and re-checks the sandbox spec
// against the updated roots.
func (c CheckedLaunch) RelocateDir(d *Daemon, runID, newDir string, extraDirs []string) (CheckedLaunch, error) {
	if !c.validated {
		return CheckedLaunch{}, errors.New("unchecked launch")
	}
	next := c
	next.launch = cloneAgentspecLaunch(c.launch)
	next.box = cloneSandboxSpec(c.box)
	next.dir = newDir
	next.launch.Dir = newDir
	next.extraDirs = slices.Clone(extraDirs)
	next.roots = sandboxRoots(newDir, extraDirs)
	if next.launch.Sandbox != "" {
		checkID := cmp.Or(runID, "check-"+newSessionID())
		if err := d.checkSandbox(checkID, next.agentName, &next.launch, next.roots); err != nil {
			return CheckedLaunch{}, err
		}
	}
	return next, nil
}

// checkLaunchOpts configures Daemon.checkLaunchAndSandbox.
type checkLaunchOpts struct {
	RunID     string
	AgentName string
	Profile   string
	Dir       string
	ExtraDirs []string
	Origin    SandboxOrigin
	Remote    bool // direct SSH: refuses any non-empty sandbox
	OneShot   bool // one-shot: uses checkRunnable (no coreBinary / spawn-folder requirement)
}

// checkLaunchAndSandbox is the daemon's single validation gate for all session
// starts, one-shots, direct-SSH launches, and auxiliary agent subprocesses
// (Invariant I9). Only this function constructs a valid CheckedLaunch.
func (d *Daemon) checkLaunchAndSandbox(ctx context.Context, raw agentspec.Launch, opts checkLaunchOpts) (CheckedLaunch, error) {
	launch := cloneAgentspecLaunch(raw)
	finalSandbox := sandboxFor(opts.Origin, launch.Sandbox)
	launch.Sandbox = finalSandbox
	if opts.Dir != "" {
		launch.Dir = opts.Dir
	}
	target := agentspec.Target(opts.AgentName, opts.Profile)

	if opts.Remote {
		if launch.Sandbox != "" {
			// Distinguish inherited/parent sandbox floor from agent-configured sandbox.
			if sandboxFor(opts.Origin, "") != "" {
				return CheckedLaunch{}, errSandboxRemote
			}
			return CheckedLaunch{}, fmt.Errorf("agent %q runs in the workspace sandbox, which cannot run sessions on SSH hosts", target)
		}
		return CheckedLaunch{
			validated:   true,
			agentName:   opts.AgentName,
			profile:     opts.Profile,
			target:      target,
			launch:      launch,
			dir:         opts.Dir,
			extraDirs:   slices.Clone(opts.ExtraDirs),
			origin:      opts.Origin,
			remote:      true,
			confinement: d.workspaceSandbox(),
		}, nil
	}

	if opts.OneShot {
		if err := d.checkRunnable(target, launch); err != nil {
			return CheckedLaunch{}, err
		}
	} else {
		if err := d.checkLaunch(ctx, target, launch); err != nil {
			return CheckedLaunch{}, err
		}
	}

	roots := sandboxRoots(opts.Dir, opts.ExtraDirs)
	if launch.Sandbox != "" {
		checkID := cmp.Or(opts.RunID, "check-"+newSessionID())
		if err := d.checkSandbox(checkID, opts.AgentName, &launch, roots); err != nil {
			return CheckedLaunch{}, err
		}
	}

	return CheckedLaunch{
		validated:   true,
		agentName:   opts.AgentName,
		profile:     opts.Profile,
		target:      target,
		launch:      launch,
		dir:         opts.Dir,
		extraDirs:   slices.Clone(opts.ExtraDirs),
		roots:       roots,
		origin:      opts.Origin,
		remote:      false,
		confinement: d.workspaceSandbox(),
	}, nil
}
