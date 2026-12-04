//go:build darwin || linux

package session

import (
	"time"

	"github.com/ironpark/mako/internal/agent/procscope"
)

// sweepStep is how long a process the sweep signalled has to exit before
// it is signalled again, harder.
const sweepStep = time.Second

// sweep ends every process the session's program started, wherever it
// went, delegating to procscope.SweepAsync.
func sweep(scope string, leader int) {
	procscope.SweepAsync(scope, leader)
}
