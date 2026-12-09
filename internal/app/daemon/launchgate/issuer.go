package launchgate

import (
	"slices"
	"sync/atomic"

	"github.com/ironpark/mako/internal/agent/agentspec"
)

// Issuer is the sole capability that mints a valid CheckedLaunch.
//
// Exactly one Issuer exists per process: NewIssuer panics on a second call,
// so whichever package claims it first owns minting. Package daemon claims it
// in a package-level variable initializer (checked_launch.go), and
// internal/sys/makoenv's TestLaunchgateIssuerSealed statically forbids every
// other package from calling NewIssuer. Together with CheckedLaunch's
// unexported fields this keeps Invariant I9: no caller outside the daemon's
// validation gate can forge a CheckedLaunch.
type Issuer struct {
	sealed bool
}

var issuerClaimed atomic.Bool

// NewIssuer claims the process's only Issuer. It panics if called twice.
func NewIssuer() *Issuer {
	if !issuerClaimed.CompareAndSwap(false, true) {
		panic("launchgate: NewIssuer called more than once; only package daemon may mint CheckedLaunch")
	}
	return &Issuer{sealed: true}
}

// Fields is everything the daemon's validation gate establishes about a launch.
type Fields struct {
	Agent       string
	Profile     string
	Target      string
	Launch      agentspec.Launch
	Dir         string
	ExtraDirs   []string
	Roots       []string
	Origin      SandboxOrigin
	Remote      bool
	Confinement Confinement
}

// Issue mints a validated CheckedLaunch from f. It panics when i is not the
// process's claimed Issuer (nil or zero-value).
func (i *Issuer) Issue(f Fields) CheckedLaunch {
	if i == nil || !i.sealed {
		panic("launchgate: Issue called without the daemon's Issuer")
	}
	return CheckedLaunch{
		validated:   true,
		agentName:   f.Agent,
		profile:     f.Profile,
		target:      f.Target,
		launch:      CloneLaunch(f.Launch),
		dir:         f.Dir,
		extraDirs:   slices.Clone(f.ExtraDirs),
		roots:       slices.Clone(f.Roots),
		origin:      f.Origin,
		remote:      f.Remote,
		confinement: f.Confinement,
	}
}
