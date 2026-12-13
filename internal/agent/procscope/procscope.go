// Package procscope provides process-tree scoping and synchronous/asynchronous
// cleanup primitives for agent sessions.
//
// This package is part of the minimal trusted computing base (TCB) for the
// session core and only imports the Go standard library and golang.org/x/sys.
package procscope

import "bytes"

// ScopeEnv is the environment variable name used to tag descendant processes
// belonging to a Mako session scope so they can be identified even if they
// detach into a new session or process group.
const ScopeEnv = "MAKO_SCOPE"

// Scope names a session's processes: those carrying ScopeEnv=Env in their
// environment, and those in the terminal session or process group Leader
// leads, Leader itself aside. A zero field names none.
type Scope struct {
	Env    string
	Leader int
}

// HasEnvEntry reports whether the NUL-separated environment block contains entry
// as a complete variable entry (bounded by start/NUL on the left and NUL/end on
// the right).
func HasEnvEntry(block []byte, entry string) bool {
	if entry == "" || len(block) < len(entry) {
		return false
	}
	target := []byte(entry)
	for i := 0; i <= len(block)-len(target); {
		j := bytes.Index(block[i:], target)
		if j < 0 {
			return false
		}
		at := i + j
		end := at + len(target)
		if (at == 0 || block[at-1] == 0) && (end == len(block) || block[end] == 0) {
			return true
		}
		i = at + 1
	}
	return false
}
