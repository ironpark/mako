//go:build !darwin && !linux

package procstat

const supported = false

// Read reads no process on this system.
func Read(int) (Process, bool) { return Process{}, false }
