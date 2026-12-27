// Package runner is the program behind the claude-cloud agent (package
// cloud), which mako does not offer on Windows yet.
package runner

import (
	"fmt"
	"os"
)

// Run reports that the program is not available.
func Run([]string, *os.File, *os.File) int {
	fmt.Fprintln(os.Stderr, "Claude Code cloud sessions are not available in mako on Windows yet")
	return 1
}
