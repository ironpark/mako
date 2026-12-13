//go:build !darwin && !linux

package procscope

import "time"

// SweepSync is a no-op on platforms where Unix process-tree sweeping is not used.
func SweepSync(string, int, time.Duration) error { return nil }

// SweepAsync is a no-op on platforms where Unix process-tree sweeping is not used.
func SweepAsync(string, int) {}

// Swept returns nil on platforms where Unix process-tree enumeration is not used.
func Swept(string, int) []int { return nil }

// Members returns no PIDs on platforms where Unix process-tree enumeration is not used.
func Members(scopes []Scope) [][]int { return make([][]int, len(scopes)) }
