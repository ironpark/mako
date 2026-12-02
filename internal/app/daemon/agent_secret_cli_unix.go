//go:build !windows

package daemon

import (
	"os"
	"syscall"
)

// secretFileNoFollow keeps mako-secret exec --file from writing through a
// link planted at its file's name.
const secretFileNoFollow = syscall.O_NOFOLLOW

// secretExecSignals are the signals mako-secret exec passes to its
// command rather than end by: a hang-up and a quit too, which a session's
// end and a terminal send.
var secretExecSignals = []os.Signal{os.Interrupt, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT}
