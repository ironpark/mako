package session

import (
	"time"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// An agent's extension, while it is connected, tells its permission mode
// exactly and as it changes. Until it is gone, that stands over what the
// screen names, which a dialog hides and a new mode has no words for, and
// over what the log says, which is the mode of the last prompt.

// ReportMode records mode as the agent itself tells it, in it since seq, on
// the clock the hooks are ordered by. One older than the last told is late.
func (s *Session) ReportMode(mode string, seq int64) {
	s.mu.Lock()
	if mode == "" || s.state == protocol.StateExited || seq < s.toldModeSeq {
		s.mu.Unlock()
		return
	}
	s.toldMode, s.toldModeSeq = mode, seq
	s.mu.Unlock()
	s.Report(&protocol.Usage{PermissionMode: mode})
}

// ForgetMode has the mode read off the screen and the log again: what told
// of it is gone.
func (s *Session) ForgetMode() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.toldMode = ""
}

// told is the mode the agent itself says it is in, "" when it does not say.
func (s *Session) told() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.toldMode
}

// awaitTold waits, a while, until the agent tells of another mode than was,
// as after a key that moves it on. False once the agent has exited.
func (s *Session) awaitTold(was string) bool {
	for deadline := time.Now().Add(recallWait); time.Now().Before(deadline) && s.told() == was; {
		select {
		case <-s.done:
			return false
		case <-time.After(recallPoll):
		}
	}
	return true
}
