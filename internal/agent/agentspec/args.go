package agentspec

import "github.com/ironpark/mako/internal/agent/agentspec/spec"

// SplitArgs splits a command line as a POSIX shell would split words.
func SplitArgs(s string) ([]string, error) { return spec.SplitArgs(s) }

// JoinArgs writes args as a command line SplitArgs reads back, quoting
// only the words that need it.
func JoinArgs(args []string) string { return spec.JoinArgs(args) }
