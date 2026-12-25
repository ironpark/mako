package acpbridge

import "testing"

// newTestManager makes a Manager whose catalog writes are over before the test
// ends, as the daemon has them at its shutdown: a write still under way would
// put a file in the test's folder while that is removed.
func newTestManager(t *testing.T, cfg ManagerConfig) *Manager {
	t.Helper()
	m := NewManager(cfg)
	t.Cleanup(m.CloseCatalog)
	return m
}
