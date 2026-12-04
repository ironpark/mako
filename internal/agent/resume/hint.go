// Package resume implements the Program Resume Protocol (OSC 7577),
// declarative trust policy evaluation, and flag filtering for automatic
// session and program restoration across daemon restarts.
package resume

import (
	"slices"
	"time"
)

const (
	// SourceOSC7577 identifies a resume hint explicitly reported by a program
	// via the OSC 7577 terminal escape sequence.
	SourceOSC7577 = "osc7577"
	// SourceForeground identifies a resume hint captured by inspecting the
	// PTY's active foreground process (opt-in only).
	SourceForeground = "foreground"
)

// Hint describes how a session's program can be resumed after a daemon restart.
type Hint struct {
	// Argv is the explicit command vector to execute (argv[0] is the program).
	// Never executed through a shell.
	Argv []string `json:"argv"`
	// CWD is an optional working directory for the resumed program. When empty,
	// the session's project/worktree directory is used.
	CWD string `json:"cwd,omitempty"`
	// Source records where this hint came from ("osc7577" or "foreground").
	Source string `json:"source,omitempty"`
	// UpdatedAt records when the hint was last reported or captured.
	UpdatedAt time.Time `json:"updated_at,omitempty"`
}

// Clone returns a deep copy of h, or nil when h is nil.
func (h *Hint) Clone() *Hint {
	if h == nil {
		return nil
	}
	return &Hint{
		Argv:      slices.Clone(h.Argv),
		CWD:       h.CWD,
		Source:    h.Source,
		UpdatedAt: h.UpdatedAt,
	}
}

// Equal reports whether h and other carry the same command, cwd, and source.
func (h *Hint) Equal(other *Hint) bool {
	if h == nil || other == nil {
		return h == other
	}
	return h.CWD == other.CWD && h.Source == other.Source && slices.Equal(h.Argv, other.Argv)
}
