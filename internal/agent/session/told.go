package session

import (
	"slices"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/agent/transcript"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// An agent writes what it is told to its log a moment after it takes it: once
// its prompt hooks have run, or, told something while on a turn, once it comes
// to that. Stopped before, it keeps nothing of it. So the session remembers
// what the agent was told until its log has it.

// given is a message given to the agent.
type given struct {
	text string // "" where nothing says what it is
	at   time.Time
	amid bool // given while the agent was on a turn, which another began
}

const (
	// toldSlack is how much earlier than word of a message its record in the
	// log may be stamped.
	toldSlack = 2 * time.Second
	// toldSettle is how long an agent has to rest for a message its log lacks
	// not to be coming any more.
	toldSettle = 10 * time.Second
	// toldKept is how much of a message tells it from another.
	toldKept = 1000
	toldMax  = 32
)

// foldTold is text to compare by: a log may break its lines otherwise.
func foldTold(text string) string {
	text = strings.Join(strings.Fields(text), " ")
	return strings.ToValidUTF8(text[:min(len(text), toldKept)], "")
}

// ReportTold records that the agent was given text at at, or that it began a
// turn then with a message unknown, "". A message may be reported more than
// once, by who gives it and by the agent as it takes it.
func (s *Session) ReportTold(text string, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == protocol.StateExited {
		return
	}
	msg := given{text: foldTold(text), at: at, amid: protocol.AtWork(s.pub.status)}
	began := func(t given) bool { return !t.amid && at.Sub(t.at).Abs() < toldSettle }
	switch i := slices.IndexFunc(s.given, began); {
	case msg.text != "" && slices.ContainsFunc(s.given, func(t given) bool { return t.text == msg.text }):
		return
	case i >= 0 && msg.text == "":
		return
	case i >= 0 && s.given[i].text == "":
		s.given[i].text = msg.text
		return
	case i >= 0:
		msg.amid = true // the turn began with one of the two, and the other waits
	case !msg.amid && !s.pub.inTurn: // else it answers what the agent asks amid one
		s.given = nil // what it rested without writing down is gone
	}
	s.given = append(s.given, msg)
	s.given = s.given[max(0, len(s.given)-toldMax):]
}

// queueLocked records what the log says went to the agent's queue: messages
// typed in the terminal while it was on a turn, of which nothing else tells.
func (s *Session) queueLocked(queued []transcript.Prompt) {
	for _, q := range queued {
		if !q.At.After(s.queuedAt) || q.At.Before(s.started) {
			continue
		}
		s.queuedAt = q.At
		text := foldTold(q.Text)
		if s.pub.inTurn && !slices.ContainsFunc(s.given, func(t given) bool { return t.text == text }) {
			s.given = append(s.given, given{text: text, at: q.At, amid: true})
			s.given = s.given[max(0, len(s.given)-toldMax):]
		}
	}
}

// tell is ReportTold of text typed now with keys, if they submit it. A command
// may be none that the agent writes down: one that is a prompt its hook tells.
func (s *Session) tell(text string, submitted bool) {
	if submitted && strings.TrimSpace(text) != "" && !strings.HasPrefix(text, "/") && registry.Caps(s.spec.Agent)&protocol.CapHooks != 0 {
		s.ReportTold(text, time.Now())
	}
}

// settleToldLocked drops what the log has of what the agent was told: heard are its
// latest messages. The agent's own word or work, last at acted, tells that it
// wrote down what began its turn, or never will: a command, for instance.
func (s *Session) settleToldLocked(heard []transcript.Prompt, acted time.Time) {
	s.given = slices.DeleteFunc(s.given, func(t given) bool {
		if !t.amid && acted.After(t.at) {
			return true
		}
		return slices.ContainsFunc(heard, func(h transcript.Prompt) bool {
			if t.text == "" { // any will do, but one of the turn before
				return !h.At.Before(t.at.Truncate(time.Millisecond))
			}
			has := foldTold(h.Text)
			return !h.At.Before(t.at.Add(-toldSlack)) && has != "" && (strings.Contains(has, t.text) || strings.Contains(t.text, has))
		})
	})
}

// Unlogged reports whether the agent's log lacks something it was told, and
// whether that is not coming any more, the agent having rested without.
func (s *Session) Unlogged() (lacks, lost bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.unloggedLocked()
}

func (s *Session) unloggedLocked() (lacks, lost bool) {
	if len(s.given) == 0 {
		return false, false
	}
	since := s.given[len(s.given)-1].at
	if s.pub.at.After(since) {
		since = s.pub.at
	}
	resting := !protocol.AtWork(s.pub.status) && s.pub.status != protocol.AgentWaiting
	return true, resting && time.Since(since) >= toldSettle
}
