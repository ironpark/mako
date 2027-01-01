package p2p

import (
	"net"
	"slices"
	"sync"
)

// stateSlots bounds how many streams of states of one peer are taken in at a
// time. One that has said nothing yet gives its slot up to the next: a peer
// that gave up opening a stream need not have let this host know, and what it
// opened after is what it has to say. A stream whose state is on its way in
// keeps its slot. The zero value has every slot free.
type stateSlots struct {
	mu   sync.Mutex
	held []stateSlot // oldest first
}

type stateSlot struct {
	conn   net.Conn
	silent bool // nothing of a state came on it yet
}

// take takes a slot for conn, silent when it has said nothing yet, and reports
// false when all are held by streams that have. The stream that gave its slot
// up for conn is reset.
func (s *stateSlots) take(conn net.Conn, silent bool) bool {
	s.mu.Lock()
	var gone net.Conn
	if len(s.held) >= maxStateHandlersPerSession {
		i := slices.IndexFunc(s.held, func(h stateSlot) bool { return h.silent })
		if i < 0 {
			s.mu.Unlock()
			return false
		}
		gone = s.held[i].conn
		s.held = slices.Delete(s.held, i, i+1)
	}
	s.held = append(s.held, stateSlot{conn: conn, silent: silent})
	s.mu.Unlock()
	resetConn(gone)
	return true
}

// heard notes that a state comes on conn, and reports false when conn gave its
// slot up before.
func (s *stateSlots) heard(conn net.Conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.index(conn)
	if i < 0 {
		return false
	}
	s.held[i].silent = false
	return true
}

// free gives back the slot of conn, if it still has it.
func (s *stateSlots) free(conn net.Conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if i := s.index(conn); i >= 0 {
		s.held = slices.Delete(s.held, i, i+1)
	}
}

func (s *stateSlots) index(conn net.Conn) int {
	return slices.IndexFunc(s.held, func(h stateSlot) bool { return h.conn == conn })
}
