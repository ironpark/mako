package agentspec

import "github.com/ironpark/mako/internal/agent/agentspec/spec"

// EnvParseError reports a malformed line in a NAME=value environment block.
type EnvParseError = spec.EnvParseError

// SplitArgs splits a command line as a POSIX shell would split words.
func SplitArgs(s string) ([]string, error) { return spec.SplitArgs(s) }

// JoinArgs writes args as a command line SplitArgs reads back, quoting
// only the words that need it.
func JoinArgs(args []string) string { return spec.JoinArgs(args) }

// ParseEnv reads NAME=value lines into an environment map.
func ParseEnv(s string) (map[string]string, error) { return spec.ParseEnv(s) }

// FormatEnv writes env as sorted NAME=value lines that ParseEnv reads back.
func FormatEnv(env map[string]string) string { return spec.FormatEnv(env) }
