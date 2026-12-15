package session

import (
	"context"
	"time"
)

// proc is the underlying terminal process backend for a Session (either a
// direct OS PTY/ConPTY process or a mako-session core connection).
type proc interface {
	Read([]byte) (int, error)
	Write([]byte) (int, error)
	Close() error
	detach() error
	resize(cols, rows, cellW, cellH uint16) error
	pid() int
	kill()
	wait() int64
	idle() bool
	endOutput(grace time.Duration)
	sweepsInternally() bool
	sendCheckpoint(seq uint64, cols, rows, cellW, cellH uint16, title string, vt []byte) error
}

// seqProc is an optional extension of proc for backends that track a
// monotonic stream byte sequence on output frames (such as coreProc).
type seqProc interface {
	outputSeq() uint64
	readSeq() uint64
	transportLost() bool
}

// SpawnRequest describes a PTY process launch requested by Session.Start or
// Session.Restart.
type SpawnRequest struct {
	SessionID  string
	RunID      string
	Command    []string
	Dir        string
	Env        []string
	Scope      string
	Cols       uint16
	Rows       uint16
	CellWidth  uint16
	CellHeight uint16
	// UsageAccount is Spec.UsageAccount, kept with the core.
	UsageAccount     string
	SSHAgentSock     string
	SSHAgentFallback string
	// MaxDetachedLogBytes caps the detached output ring size in bytes when > 0.
	MaxDetachedLogBytes int64
}

// Spawner launches a PTY process backend for a Session.
type Spawner interface {
	Spawn(ctx context.Context, req SpawnRequest) (proc, error)
}
