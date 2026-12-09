package daemon

import (
	"context"
	"fmt"
	"slices"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/daemon/launchgate"
	"github.com/ironpark/mako/internal/sys/sandbox"
)

// launchIssuer is the process's only launchgate.Issuer (Invariant I9):
// checkLaunchAndSandbox is the only code that mints a CheckedLaunch with it.
var launchIssuer = launchgate.NewIssuer()

// *Daemon is the launchgate.Sandboxer that materializes validated launches.
var _ launchgate.Sandboxer = (*Daemon)(nil)

// SandboxHome implements launchgate.Sandboxer.
func (d *Daemon) SandboxHome(agentName string, launch *agentspec.Launch) (string, error) {
	return d.withSandboxHome(agentName, launch)
}

// NewSandbox implements launchgate.Sandboxer.
func (d *Daemon) NewSandbox(runID, agentName, mode string, roots []string, home string, l *agent.Launch) (*sandbox.Spec, func(), error) {
	return d.newSandbox(runID, agentName, mode, roots, home, l)
}

// CheckSandbox implements launchgate.Sandboxer.
func (d *Daemon) CheckSandbox(runID, agentName string, launch *agentspec.Launch, roots []string) error {
	return d.checkSandbox(runID, agentName, launch, roots)
}

// checkLaunchOpts configures Daemon.checkLaunchAndSandbox.
type checkLaunchOpts struct {
	RunID     string
	AgentName string
	Profile   string
	Dir       string
	ExtraDirs []string
	Origin    launchgate.SandboxOrigin
	Remote    bool // direct SSH: refuses any non-empty sandbox
	OneShot   bool // one-shot: uses checkRunnable (no coreBinary / spawn-folder requirement)
}

// checkLaunchAndSandbox is the daemon's single validation gate for all session
// starts, one-shots, direct-SSH launches, and auxiliary agent subprocesses
// (Invariant I9). Only this function constructs a valid CheckedLaunch.
func (d *Daemon) checkLaunchAndSandbox(ctx context.Context, raw agentspec.Launch, opts checkLaunchOpts) (launchgate.CheckedLaunch, error) {
	launch := launchgate.CloneLaunch(raw)
	launch.Sandbox = launchgate.For(opts.Origin, launch.Sandbox)
	if opts.Dir != "" {
		launch.Dir = opts.Dir
	}
	target := agentspec.Target(opts.AgentName, opts.Profile)

	if opts.Remote {
		if launch.Sandbox != "" {
			// Distinguish inherited/parent sandbox floor from agent-configured sandbox.
			if launchgate.For(opts.Origin, "") != "" {
				return launchgate.CheckedLaunch{}, errSandboxRemote
			}
			return launchgate.CheckedLaunch{}, fmt.Errorf("agent %q runs in the workspace sandbox, which cannot run sessions on SSH hosts", target)
		}
		return launchIssuer.Issue(launchgate.Fields{
			Agent:       opts.AgentName,
			Profile:     opts.Profile,
			Target:      target,
			Launch:      launch,
			Dir:         opts.Dir,
			ExtraDirs:   slices.Clone(opts.ExtraDirs),
			Origin:      opts.Origin,
			Remote:      true,
			Confinement: d.workspaceSandbox(),
		}), nil
	}

	if opts.OneShot {
		if err := d.checkRunnable(target, launch); err != nil {
			return launchgate.CheckedLaunch{}, err
		}
	} else {
		if err := d.checkLaunch(ctx, target, launch); err != nil {
			return launchgate.CheckedLaunch{}, err
		}
	}

	roots := launchgate.Roots(opts.Dir, opts.ExtraDirs)
	if launch.Sandbox != "" {
		if err := d.checkSandbox(launchgate.CheckID(opts.RunID), opts.AgentName, &launch, roots); err != nil {
			return launchgate.CheckedLaunch{}, err
		}
	}

	return launchIssuer.Issue(launchgate.Fields{
		Agent:       opts.AgentName,
		Profile:     opts.Profile,
		Target:      target,
		Launch:      launch,
		Dir:         opts.Dir,
		ExtraDirs:   slices.Clone(opts.ExtraDirs),
		Roots:       roots,
		Origin:      opts.Origin,
		Remote:      false,
		Confinement: d.workspaceSandbox(),
	}), nil
}
