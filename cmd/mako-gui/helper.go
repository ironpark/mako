package main

import (
	"fmt"
	"os"
	"slices"

	"github.com/ironpark/mako/internal/mesh/daemonctl"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// helperMain forwards legacy agent helper calls to makod without linking
// internal/daemon into the desktop binary, reporting false when args is no
// helper call. It never returns otherwise: a helper call must not open a
// window, or every hook an agent fires starts the app again.
func helperMain(args []string) bool {
	if len(args) == 0 || !slices.Contains(protocol.HelperArgs(), args[0]) {
		return false
	}
	prog, _, err := daemonctl.FindExecutable(daemonctl.StartOptions{})
	if err != nil {
		fmt.Fprintf(os.Stderr, "mako-gui %s: %v\n", args[0], err)
		os.Exit(1)
	}
	os.Exit(execHelper(prog, args))
	return true
}
