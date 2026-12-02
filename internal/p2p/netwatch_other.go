//go:build !darwin && (!linux || android) && !windows

package p2p

import "log/slog"

const osNetWatchFiltersNoise = false

func watchOSNetworkChanges(_ *slog.Logger, _ func()) (func(), bool) {
	return func() {}, false
}
