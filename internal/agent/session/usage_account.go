package session

// SetUsageAccount updates the encoded usage account kept on the session spec
// so subsequent in-place restarts propagate the latest attribution (for
// example after Codex emits account/updated) into newly spawned cores.
func (s *Session) SetUsageAccount(encoded string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.spec.UsageAccount = encoded
	s.mu.Unlock()
}

// UsageAccount returns the encoded usage account currently held on the session.
func (s *Session) UsageAccount() string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.spec.UsageAccount
}
