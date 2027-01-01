package session

import "time"

// pubOf is what the session last published.
func pubOf(s *Session) published {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pub
}

// statusOf is what the session makes of its evidence now, as its timer
// or the next report would.
func statusOf(s *Session) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recomputeLocked(time.Now())
	status := s.pub.status
	return status
}
