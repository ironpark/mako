//go:build !linux && !darwin && !windows

package daemon

import "context"

func discoverPIDListeningPorts(context.Context, []int) []rawListeningPort {
	return nil
}
