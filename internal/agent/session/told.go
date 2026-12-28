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
//
// Up to three tell of one message: who sends it, the log as the agent queues it,
// and the agent as it takes it, in that order. Two of the same text from one of
// them are two messages.

// given is a message given to the agent.
type given struct {
	text   string // "" where nothing says what it is
	at     time.Time
	amid   bool      // given while the agent was on a turn, which another began
	queued bool      // the log told of it
	taken  time.Time // when the agent told of it, zero before
}

const (
	// toldSlack is how much earlier than word of a message its record in the
	// log may be stamped.
	toldSlack = 2 * time.Second
	// toldKept is how much of a message tells it from another.
	toldKept = 1000
	toldMax  = 32
)

// ToldSettle is how long an agent has to rest for a message its log lacks not
// to be coming any more. Only a test sets it.
var ToldSettle = 10 * time.Second

// clipTold is the part of text, folded, that is remembered of it.
func clipTold(text string) string {
	return strings.ToValidUTF8(text[:min(len(text), toldKept)], "")
}

// Tell records that the agent is about to be sent text. The function it returns
// takes that back, for one that was not sent.
func (s *Session) Tell(text string) (unsent func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == protocol.StateExited {
		return func() {}
	}
	before := slices.Clone(s.given)
	msg := &given{text: clipTold(transcript.Fold(text)), at: time.Now(), amid: protocol.AtWork(s.pub.status)}
	s.giveLocked(msg)
	replaced := len(s.given) == 1 && len(before) > 0
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		i := slices.Index(s.given, msg)
		if i < 0 {
			return
		}
		s.given = slices.Delete(s.given, i, i+1)
		if replaced { // those lack as before
			s.given = append(before, s.given...)
		}
	}
}

// ReportTold records that the agent said at at that it was given text, or that
// it began a turn then with a message unknown, "".
func (s *Session) ReportTold(text string, at time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == protocol.StateExited {
		return
	}
	text = clipTold(transcript.Fold(text))
	amid := protocol.AtWork(s.pub.status)
	if text != "" {
		if slices.ContainsFunc(s.given, func(t *given) bool { return t.text == text && t.taken.Equal(at) }) {
			return // the same word again
		}
		if i := slices.IndexFunc(s.given, func(t *given) bool { return t.text == text && t.taken.IsZero() }); i >= 0 {
			s.given[i].taken = at
			if !amid { // the turn begins with it, and not with another sent
				for j, t := range s.given {
					t.amid = j != i && (t.amid || t.taken.IsZero())
				}
				s.given[i].at = at
			}
			return
		}
	}
	if i := s.beganLocked(at); i >= 0 {
		if text == "" {
			return
		}
		if s.given[i].text == "" {
			s.given[i].text, s.given[i].taken = text, at
			return
		}
	}
	msg := &given{text: text, at: at, amid: amid}
	if text != "" {
		msg.taken = at
	}
	s.giveLocked(msg)
}

// beganLocked is the index in given of what a turn begun about at began with, -1
// for none.
func (s *Session) beganLocked(at time.Time) int {
	return slices.IndexFunc(s.given, func(t *given) bool { return !t.amid && at.Sub(t.at).Abs() < ToldSettle })
}

func (s *Session) giveLocked(msg *given) {
	switch {
	case msg.amid:
	case s.beganLocked(msg.at) >= 0:
		msg.amid = true // the turn began with one of the two, and the other waits
	case !s.pub.inTurn: // else it answers what the agent asks amid one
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
		if !s.pub.inTurn {
			continue
		}
		text := clipTold(q.Text)
		i := slices.IndexFunc(s.given, func(t *given) bool {
			// One the agent took before is another, but for one it queues
			// as it takes it.
			late := t.taken
			if t.amid {
				late = late.Add(toldSlack)
			}
			return t.text == text && !t.queued && (t.amid && t.taken.IsZero() || !t.taken.IsZero() && !q.At.After(late))
		})
		if i >= 0 {
			s.given[i].queued = true
			continue
		}
		s.giveLocked(&given{text: text, at: q.At, amid: true, queued: true})
	}
}

// tell is Tell of text typed now with keys, if they submit it. A command
// may be none that the agent writes down: one that is a prompt its hook tells.
func (s *Session) tell(text string, submitted bool) (unsent func()) {
	if submitted && strings.TrimSpace(text) != "" && !strings.HasPrefix(text, "/") && registry.Caps(s.spec.Agent)&protocol.CapHooks != 0 {
		return s.Tell(text)
	}
	return func() {}
}

// settleToldLocked drops what the log has of what the agent was told: heard are
// its latest messages, each of which is one it was told, in order. The agent's
// own word or work, last at acted, tells that it wrote down what began its turn,
// or never will: a command, for instance.
func (s *Session) settleToldLocked(heard []transcript.Prompt, acted time.Time) {
	s.settled = slices.DeleteFunc(s.settled, func(p transcript.Prompt) bool { return !slices.Contains(heard, p) })
	for _, h := range heard {
		if len(s.given) == 0 {
			break
		}
		if h.Text == "" || slices.Contains(s.settled, h) {
			continue
		}
		find := func(is func(t *given) bool) int {
			return slices.IndexFunc(s.given, func(t *given) bool {
				if t.text == "" { // any will do, but one of the turn before
					return !h.At.Before(t.at.Truncate(time.Millisecond))
				}
				return !h.At.Before(t.at.Add(-toldSlack)) && is(t)
			})
		}
		has := clipTold(h.Text)
		i := find(func(t *given) bool { return t.text == has })
		if i < 0 { // the log may have more of it, as what came with it
			i = find(func(t *given) bool { return strings.Contains(h.Text, t.text) })
		}
		if i >= 0 {
			s.given = slices.Delete(s.given, i, i+1)
			s.settled = append(s.settled, h)
		}
	}
	s.given = slices.DeleteFunc(s.given, func(t *given) bool { return !t.amid && acted.After(t.at) })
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
	return true, resting && time.Since(since) >= ToldSettle
}
