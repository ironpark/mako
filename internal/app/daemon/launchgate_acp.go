package daemon

import "github.com/ironpark/mako/internal/app/daemon/launchgate"

// These daemon-local names exist only for acp_bridge*.go, which is being
// moved into its own acpbridge package in a parallel change (#149 PR-D2/D4)
// and must not be edited here. Every other daemon file uses launchgate
// directly; delete this file when acpbridge lands on launchgate.

// CheckedLaunch is launchgate.CheckedLaunch.
type CheckedLaunch = launchgate.CheckedLaunch

// sandboxRoots is launchgate.Roots.
func sandboxRoots(project string, dirs []string) []string { return launchgate.Roots(project, dirs) }
