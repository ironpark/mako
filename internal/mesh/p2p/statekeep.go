package p2p

import (
	"context"
	"encoding/binary"
	"net"
	"time"

	"github.com/ironpark/mako/internal/mesh/meshstate"
)

// A daemon has its state sent every few seconds, though mostly nothing
// happened: what was new of it was some hundred bytes, and a stream opened for
// each took ten times that. So, between hosts that say so when they introduce
// themselves (intro.KeepsStates), a stream is kept for the states after the
// first, and one that says nothing new is not sent. The ping that goes over
// each link anyway has the number of the state that still holds, and while it
// comes the receiver says that state again to its daemon, which so hears of its
// peer as often as ever.

const (
	// stateQuiet is how long a peer goes without a state for want of news. One
	// then goes all the same: it tells when nodes were last seen, which a peer
	// not linked to them drops them by after minutes.
	stateQuiet = time.Minute
	// stateAgain is how often the last state is said again, stateAwaited how
	// long after it came the first time: later than the next would come from a
	// peer with news.
	stateAgain   = 5 * time.Second
	stateAwaited = 7 * time.Second
)

// maxKeptStates is how many streams of states are kept for one peer.
const maxKeptStates = 2

// quiet reports whether st need not go to the peer: it has the last, which
// said the same. A link nothing came over for longer than the peer's pings are
// apart is probed instead, as one a state is sent over in vain is.
func (s *ctrlSession) quiet(st *meshstate.State) bool {
	s.sentMu.Lock()
	still := st.Still(s.sent.state) && time.Since(s.sent.at) < stateQuiet
	if still {
		s.sent.holds = time.Now()
	}
	s.sentMu.Unlock()
	if still && time.Since(s.lastTraffic()) > controlKeepaliveInterval+stateAgain/2 {
		s.requestProbe()
	}
	return still
}

// ping pings the peer, with the number of the state it has when that still
// holds.
func (s *ctrlSession) ping() error { return s.sendRaw(framePing, s.stillHolds()) }

// stillHolds is the number of the state the peer has, as a ping carries it, nil
// when it does not hold. The daemon says so each time it would have its state
// sent: one that has stopped is alive to the link alone.
func (s *ctrlSession) stillHolds() []byte {
	s.sentMu.Lock()
	defer s.sentMu.Unlock()
	if s.sent.state == nil || time.Since(s.sent.holds) > 2*stateAgain {
		return nil
	}
	return binary.BigEndian.AppendUint64(nil, s.sent.seq)
}

// pinged takes in what the peer's ping says of the state held of it.
func (s *ctrlSession) pinged(payload []byte) {
	if len(payload) != 8 {
		return
	}
	s.heldMu.Lock()
	defer s.heldMu.Unlock()
	if s.held.seq == binary.BigEndian.Uint64(payload) {
		s.held.holds = time.Now()
	}
}

// holds reports whether the state of the number seq is what the peer says
// still: it came, or a ping said so, since the ping before.
func (s *ctrlSession) holds(seq uint64) bool {
	s.heldMu.Lock()
	defer s.heldMu.Unlock()
	return s.held.seq == seq && time.Since(s.held.holds) <= controlKeepaliveInterval+stateAgain
}

// takeOut takes the stream kept for states to the peer, nil for none. Who has
// it alone writes to it, and gives it back with keepOut or closes it.
func (s *ctrlSession) takeOut() net.Conn {
	s.sentMu.Lock()
	defer s.sentMu.Unlock()
	c := s.out
	s.out = nil
	return c
}

// keepOut keeps c for the next state, and reports false when one is kept.
func (s *ctrlSession) keepOut(c net.Conn) bool {
	s.sentMu.Lock()
	defer s.sentMu.Unlock()
	if s.out != nil || s.isClosed() {
		return false
	}
	s.out = c
	return true
}

// exchangeState writes a state to conn and reads the answer. answered is
// false when the peer gave none.
func exchangeState(ctx context.Context, conn net.Conn, seq, base uint64, packed []byte, last bool) (answer uint64, answered bool, err error) {
	by, ok := ctx.Deadline()
	if !ok {
		by = time.Now().Add(trustTimeout)
	}
	_ = conn.SetWriteDeadline(by)
	if err := writeState(conn, seq, base, packed); err != nil {
		return 0, false, err
	}
	if last {
		if cw, ok := conn.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
	}
	return readStateAnswer(ctx, conn)
}

// sendKept sends a state over the stream kept for the peer, and reports false
// when there is none or it is no good, for the state to go over a new one.
func (h *Host) sendKept(ctx context.Context, id PeerID, sess *ctrlSession, requireTrust bool, seq, base uint64, packed []byte) (answer uint64, sent bool) {
	conn := sess.takeOut()
	if conn == nil {
		return 0, false
	}
	// A stream that carried what only a peer let in may have goes when the
	// peer no longer is.
	if !requireTrust || h.markStateConnTrusted(id, sess, conn) {
		stop := context.AfterFunc(ctx, func() { resetConn(conn) })
		answer, answered, err := exchangeState(ctx, conn, seq, base, packed, false)
		if stop() && err == nil && answered && sess.keepOut(conn) {
			return answer, true
		}
	}
	h.unregisterStateConn(id, conn)
	resetConn(conn)
	return 0, false
}

// consumeStates hands the states that come on sess to the handler, one at a
// time and in order, the latest only when several wait, and the last again
// while it holds.
func (h *Host) consumeStates(sess *ctrlSession) {
	again := time.NewTimer(stateAwaited)
	defer again.Stop()
	var last stateEnvelope
	for {
		select {
		case <-sess.closed:
			return
		case <-h.done:
			return
		case <-sess.stateNotify:
			env, ok := sess.takePendingState()
			if !ok || env.seq != 0 && env.seq <= last.seq {
				continue
			}
			h.dispatchState(sess, env)
			if env.seq != 0 {
				last = env
			}
			again.Reset(stateAwaited)
		case <-again.C:
			again.Reset(stateAgain)
			if last.seq == 0 || !sess.holds(last.seq) {
				continue
			}
			if p, ok := h.trust.getForSession(sess.remote, sess); ok && p.KeepsStates {
				h.dispatchState(sess, last)
			}
		}
	}
}
