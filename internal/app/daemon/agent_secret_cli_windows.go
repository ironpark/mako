package daemon

import (
	"os"
	"syscall"
)

// secretFileNoFollow: Windows opens no link in place of a file created
// new (O_EXCL), so there is nothing more to ask.
const secretFileNoFollow = 0

// secretExecSignals are the signals mako-secret exec passes to its
// command rather than end by.
var secretExecSignals = []os.Signal{os.Interrupt, syscall.SIGTERM}
