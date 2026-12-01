package plugin

import (
	"slices"
	"strings"

	"github.com/ironpark/mako/internal/plugin/hostapi"
	pluginmanifest "github.com/ironpark/mako/internal/plugin/manifest"
)

func validHost(h string) bool { return pluginmanifest.ValidHost(h) }

// grants are the permissions a plugin holds: those both asked for by its
// manifest and allowed by the user.
type grants map[string]bool

// grantsOf are the permissions of m the user allowed.
func grantsOf(m *Manifest, allowed []string) grants {
	g := grants{}
	for _, p := range m.Permissions {
		if slices.Contains(allowed, p) {
			g[p] = true
		}
	}
	return g
}

// Has makes grants a hostapi.Grants: PermNet is held with any net:<host>.
func (g grants) Has(perm string) bool {
	if perm == hostapi.PermNone {
		return true
	}
	if perm == hostapi.PermNet {
		for p := range g {
			if strings.HasPrefix(p, hostapi.PermNet+":") {
				return true
			}
		}
		return false
	}
	return g[perm]
}

// asked are the permissions m asks for that the user has not allowed.
func asked(m *Manifest, allowed []string) []string {
	var out []string
	for _, p := range m.Permissions {
		if !slices.Contains(allowed, p) {
			out = append(out, p)
		}
	}
	return out
}
