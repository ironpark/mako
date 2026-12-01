package plugin

import (
	"net/netip"

	pluginmanifest "github.com/ironpark/mako/internal/plugin/manifest"
)

// ValidID says s is a plugin's ID a manifest may give.
func ValidID(s string) bool { return pluginmanifest.ValidID(s) }

// ValidPublisher says s is a publisher's name a manifest may give.
func ValidPublisher(s string) bool { return pluginmanifest.ValidPublisher(s) }

// ValidVersion says s is a version a manifest may give.
func ValidVersion(s string) bool { return pluginmanifest.ValidVersion(s) }

// ValidHost says h is a host name a net permission may name: not an IP
// address, not localhost.
func ValidHost(h string) bool { return pluginmanifest.ValidHost(h) }

// CheckPermissions checks permissions as a manifest's are checked.
func CheckPermissions(perms []string) error { return pluginmanifest.CheckPermissions(perms) }

// PublicAddr says an address is the internet's, which the daemon's own
// requests for plugins may reach.
func PublicAddr(a netip.Addr) bool { return pluginmanifest.PublicAddr(a) }

// CompareVersions orders two valid versions: by major, minor and patch,
// and a version with a -pre part before the same without; two pre parts
// by their text.
func CompareVersions(a, b string) int { return pluginmanifest.CompareVersions(a, b) }
