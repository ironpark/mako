// Package terminfo installs the canonical xterm-ghostty terminfo entry locally
// and on remote hosts over OpenSSH, and manages an idempotent OpenSSH fallback
// guard so unprovisioned hosts receive TERM=xterm-256color when connecting from
// a Ghostty terminal.
package terminfo

import _ "embed"

const (
	// TermName is the primary terminfo entry name exported by Ghostty.
	TermName = "xterm-ghostty"
	// FallbackTerm is the universally available fallback TERM sent by the SSH
	// guard to hosts not registered in the known-terminfo host list.
	FallbackTerm = "xterm-256color"
)

//go:embed xterm-ghostty.terminfo
var ghosttySource string

// Source returns the canonical terminfo(5) source entry for xterm-ghostty,
// compatible with `tic -x -` across ncurses 6.0+.
func Source() string {
	return ghosttySource
}
