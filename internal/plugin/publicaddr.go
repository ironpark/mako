package plugin

import (
	"net/netip"

	pluginmanifest "github.com/ironpark/mako/internal/plugin/manifest"
)

// publicAddr says an address is one of the internet's.
func publicAddr(a netip.Addr) bool { return pluginmanifest.PublicAddr(a) }
