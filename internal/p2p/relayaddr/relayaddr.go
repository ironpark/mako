// Package relayaddr parses libp2p relay multiaddrs without importing the full
// go-libp2p host or transport stack.
package relayaddr

import (
	"fmt"

	"github.com/libp2p/go-libp2p/core/peer"
)

// Parse parses relay multiaddrs, each with its /p2p/ ID.
func Parse(addrs []string) ([]peer.AddrInfo, error) {
	var out []peer.AddrInfo
	for _, a := range addrs {
		info, err := peer.AddrInfoFromString(a)
		if err != nil {
			return nil, fmt.Errorf("relay %q: %w", a, err)
		}
		out = append(out, *info)
	}
	return out, nil
}
