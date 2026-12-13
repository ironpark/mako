// Package procstat reads what a process is and what it spends: its parent,
// its command, when it started, the processor time it has used and the
// memory it holds. It reads the kernel's own accounts, without cgo.
package procstat

import (
	"path/filepath"
	"strings"
	"time"
)

// Process is a process as the kernel accounts for it.
type Process struct {
	PID, PPID int
	Args      []string      // its command line; the executable's path first where the kernel keeps it
	Name      string        // the executable's name, as the kernel has it
	CPU       time.Duration // processor time used, user and system, since it started
	RSS       uint64        // resident memory, in bytes
	Started   time.Time
}

// Command is the process's command line as one line, at most n bytes.
func (p Process) Command(n int) string {
	line := strings.Join(p.Args, " ")
	if line == "" {
		line = p.Name
	}
	if len(line) > n {
		line = strings.ToValidUTF8(line[:n], "") // not mid-rune
	}
	return line
}

// Base is the name of the process's executable: of its first argument's
// path, else the kernel's name.
func (p Process) Base() string {
	if len(p.Args) > 0 && p.Args[0] != "" {
		return filepath.Base(p.Args[0])
	}
	return p.Name
}

// Supported reports whether Read reads processes on this system.
const Supported = supported
