//go:build !darwin && !linux

package daemon

// signalTree signals nothing where procstat reads no processes, and
// killSessionProcess refuses before it.
func signalTree([]process, bool) {}
