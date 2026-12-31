package p2p

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"time"

	"github.com/ironpark/mako/internal/mesh/meshstate"
)

// A state goes to each peer every few seconds, and little of it changes. So a
// peer says, on the stream a state came on, which it now has, and the next is
// sent as a patch from that. One that has another says so, and is sent the
// next whole; so is one that says nothing, as a build before patches does.
// What both ends keep is the control session's: a new link starts whole.

// statePatch is set in a state's length when it is a patch: the sequence
// number of the state it is from follows the header.
const statePatch = 1 << 31

// stateHeader is the length of a state's header: its number and its length.
const stateHeader = 12

// sentState is the last state a peer said it has, and its number.
type sentState struct {
	seq   uint64
	state *meshstate.State
	at    time.Time
	holds time.Time // when it was last not sent again for want of news
}

// heldState is the last state taken of a peer, and its number. Its data is
// nil when it is not kept to patch from.
type heldState struct {
	seq   uint64
	data  []byte
	holds time.Time // when it came, or the peer last said that it holds
}

// answer is what the peer is told: the state it may send a patch from.
func (s heldState) answer() uint64 {
	if s.data == nil {
		return 0
	}
	return s.seq
}

// packedState is a state as it came: whole, or a patch from the state base.
type packedState struct {
	seq    uint64
	patch  bool
	base   uint64
	packed []byte
}

// takeState unpacks a state that came, has it dispatched when it is the
// latest, and returns the answer to it.
func (s *ctrlSession) takeState(in packedState) uint64 {
	s.heldMu.Lock()
	defer s.heldMu.Unlock()
	if in.seq != 0 && in.seq <= s.held.seq {
		return s.held.answer()
	}
	var base []byte
	if in.patch {
		if s.held.data == nil || in.base != s.held.seq {
			return s.held.answer()
		}
		base = s.held.data
	}
	data, err := meshstate.Unpack(base, in.packed)
	if err != nil {
		if in.patch {
			s.held.data = nil // not what the peer takes it for
		}
		return s.held.answer()
	}
	if in.seq != 0 {
		s.held = heldState{seq: in.seq, holds: time.Now()}
		if meshstate.CanBase(data) {
			s.held.data = data
		}
	}
	s.enqueueState(stateEnvelope{seq: in.seq, data: data, wire: len(in.packed)})
	return s.held.answer()
}

// sentLast is the state the next may be a patch from.
func (s *ctrlSession) sentLast() sentState {
	s.sentMu.Lock()
	defer s.sentMu.Unlock()
	return s.sent
}

// answered notes that the peer answered the state st, numbered seq, by answer.
func (s *ctrlSession) answered(seq uint64, st *meshstate.State, answer uint64) {
	s.sentMu.Lock()
	defer s.sentMu.Unlock()
	switch {
	case seq < s.sent.seq || answer > seq: // a later one is with the peer
	case answer == seq && st.CanBase():
		s.sent = sentState{seq: seq, state: st, at: time.Now()}
	default:
		s.sent = sentState{}
	}
}

// writeState writes a state to conn, as a patch from the state base unless
// that is 0.
func writeState(conn net.Conn, seq, base uint64, packed []byte) error {
	size := uint32(len(packed))
	if base != 0 {
		size |= statePatch
	}
	hdr := binary.BigEndian.AppendUint64(make([]byte, 0, 20), seq)
	hdr = binary.BigEndian.AppendUint32(hdr, size)
	if base != 0 {
		hdr = binary.BigEndian.AppendUint64(hdr, base)
	}
	_, err := conn.Write(append(hdr, packed...)) // at once, for one packet when it is small
	return err
}

// readStateAnswer is the peer's answer on conn; answered is false when it
// gives none. It fails only when the peer refused the state.
func readStateAnswer(ctx context.Context, conn net.Conn) (answer uint64, answered bool, err error) {
	by := time.Now().Add(trustTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(by) {
		by = d
	}
	_ = conn.SetReadDeadline(by)
	var b [8]byte
	if _, err := io.ReadFull(conn, b[:]); err != nil {
		if errors.Is(err, ErrReset) {
			return 0, false, err
		}
		return 0, false, nil
	}
	return binary.BigEndian.Uint64(b[:]), true, nil
}

// answerState tells the peer which state it may send a patch from. A build
// before patches has closed its end by now, and is not told.
func answerState(conn net.Conn, answer uint64) error {
	_ = conn.SetWriteDeadline(time.Now().Add(trustTimeout))
	_, err := conn.Write(binary.BigEndian.AppendUint64(nil, answer))
	return err
}
