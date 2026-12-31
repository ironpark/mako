package p2p

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/mesh/meshstate"
)

// stateOf is a state of many parts, the one named by n changed.
func stateOf(n int) *meshstate.State {
	var b bytes.Buffer
	for i := range 200 {
		v := i * 7919
		if i == n%200 {
			v = -n
		}
		fmt.Fprintf(&b, "session %d is at %x;", i, v)
	}
	return meshstate.New(b.Bytes())
}

// linked is two hosts that trust each other, with the states a takes in.
func linked(t *testing.T, ctx context.Context) (a, b *Host, got chan []byte) {
	t.Helper()
	a, b = newHost(t), newHost(t)
	got = make(chan []byte, 64)
	a.HandleState(func(_ Peer, data []byte) { got <- data })
	letIn(t, a, b)
	letIn(t, b, a)
	if err := b.Ensure(ctx, a.ID().String(), a.Addrs()); err != nil {
		t.Fatal(err)
	}
	return a, b, got
}

func sendAndTake(t *testing.T, ctx context.Context, from *Host, to PeerID, got chan []byte, st *meshstate.State) {
	t.Helper()
	if err := from.SendState(ctx, to, st); err != nil {
		t.Fatal(err)
	}
	select {
	case data := <-got:
		if !bytes.Equal(data, st.Data()) {
			t.Fatalf("took %d bytes that are not the %d sent", len(data), len(st.Data()))
		}
	case <-ctx.Done():
		t.Fatal("the state did not come")
	}
}

// Once a peer has a state, the next goes as a patch from it. A peer that has
// lost it is sent the next whole at once, not a state later.
func TestAPeerIsSentWhatChangedOfTheStateItHas(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	a, b, got := linked(t, ctx)
	sess := b.getControl(a.ID())
	for i := range 5 {
		st := stateOf(i)
		sendAndTake(t, ctx, b, a.ID(), got, st)
		if last := sess.sentLast(); last.state != st {
			t.Fatalf("state %d: b does not take a to have it", i)
		}
	}

	held := a.getControl(b.ID())
	held.heldMu.Lock()
	held.held.data = nil
	held.heldMu.Unlock()
	st := stateOf(6)
	sendAndTake(t, ctx, b, a.ID(), got, st)
	if last := sess.sentLast(); last.state != st {
		t.Fatal("b does not take a to have the state sent whole")
	}

	// A new link starts anew.
	sess.close()
	waitFor(t, "the link to go", func() bool { return !b.Connected(a.ID().String()) && !a.Connected(b.ID().String()) })
	if err := b.Ensure(ctx, a.ID().String(), a.Addrs()); err != nil {
		t.Fatal(err)
	}
	sendAndTake(t, ctx, b, a.ID(), got, stateOf(7))
	sendAndTake(t, ctx, b, a.ID(), got, stateOf(8))
}

// A peer of a build before patches takes a state and says nothing, and would
// refuse one with a patch's length: it is sent each whole.
func TestAPeerThatAnswersNothingIsSentStatesWhole(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	a, b, _ := linked(t, ctx)
	_ = a.stateLn.Close()
	var ln net.Listener
	waitFor(t, "the port of a's states", func() bool {
		var err error
		ln, err = a.dest.ListenStream(ctx, ":"+strconv.Itoa(portState))
		return err == nil
	})
	defer ln.Close()
	type sent struct {
		size uint32
		data []byte
	}
	old := make(chan sent, 8)
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			var hdr [12]byte
			_, _ = io.ReadFull(conn, hdr[:])
			s := sent{size: binary.BigEndian.Uint32(hdr[8:])}
			if s.size <= maxStateBytes {
				s.data = make([]byte, s.size)
				_, _ = io.ReadFull(conn, s.data)
			}
			_ = conn.Close()
			old <- s
		}
	}()
	for i := range 3 {
		st := stateOf(i)
		began := time.Now()
		if err := b.SendState(ctx, a.ID(), st); err != nil {
			t.Fatal(err)
		}
		if took := time.Since(began); took > 3*time.Second {
			t.Fatalf("b waited %v for an answer that does not come", took)
		}
		s := <-old
		if s.size&statePatch != 0 {
			t.Fatalf("state %d went as a patch", i)
		}
		if data, err := meshstate.Unpack(nil, s.data); err != nil || !bytes.Equal(data, st.Data()) {
			t.Fatalf("state %d: %v", i, err)
		}
	}
}

// A peer of a build before patches closes a stream once its state is
// written, and reads no answer. However fast its states come, none is lost
// for the answers it does not take.
func TestStatesOfAPeerThatReadsNoAnswerAreTaken(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	a, b, got := linked(t, ctx)
	for i := range 20 {
		conn, err := b.dest.DialStream(ctx, net.JoinHostPort(a.ID().String(), strconv.Itoa(portState)))
		if err != nil {
			t.Fatal(err)
		}
		st := stateOf(i)
		if err := writeState(conn, b.nextStateSeq(), 0, st.Whole()); err != nil {
			t.Fatal(err)
		}
		if cw, ok := conn.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
		_ = conn.Close()
		select {
		case data := <-got:
			if !bytes.Equal(data, st.Data()) {
				t.Fatalf("state %d came as another", i)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("state %d did not come", i)
		}
	}
}

// Whatever becomes of the states on the way, lost, late, damaged or answered
// into nothing, and whichever end forgets what it had, a state taken is the
// one sent under its number, and once the way is clear the next one arrives.
func FuzzStatesOverABadLink(f *testing.F) {
	f.Add([]byte{0, 0, 0, 1, 0, 2, 0, 3, 0, 4, 0, 5, 0, 0})
	f.Add([]byte{0, 0, 3, 3, 3, 0, 0, 5, 5, 0, 1, 1, 0})
	f.Fuzz(func(t *testing.T, does []byte) {
		if len(does) > 200 {
			does = does[:200]
		}
		from := &ctrlSession{}
		to := &ctrlSession{stateNotify: make(chan struct{}, 1)}
		states := map[uint64]*meshstate.State{}
		var seq uint64
		var late []packedState
		take := func(in packedState) uint64 {
			answer := to.takeState(in)
			if env, ok := to.takePendingState(); ok && !bytes.Equal(env.data, states[env.seq].Data()) {
				t.Fatalf("state %d was taken for another", env.seq)
			}
			return answer
		}
		pack := func(st *meshstate.State, n uint64) packedState {
			last := from.sentLast()
			if p := st.Patch(last.state); p != nil {
				return packedState{seq: n, patch: true, base: last.seq, packed: p}
			}
			return packedState{seq: n, packed: st.Whole()}
		}
		for i, do := range does {
			seq++
			st := stateOf(i * int(do+1))
			states[seq] = st
			in := pack(st, seq)
			switch do % 6 {
			case 0: // arrives, and the answer does
				answer := take(in)
				if in.patch && answer < seq {
					answer = take(packedState{seq: seq, packed: st.Whole()})
				}
				from.answered(seq, st, answer)
				if answer != seq {
					t.Fatalf("state %d arrived and was answered by %d", seq, answer)
				}
			case 1: // lost
				from.answered(seq, st, 0)
			case 2: // the answer is lost
				take(in)
				from.answered(seq, st, 0)
			case 3: // late
				late = append(late, in)
				from.answered(seq, st, 0)
			case 4: // damaged
				in.packed = bytes.Clone(in.packed)
				in.packed[len(in.packed)/2] ^= 0x55
				if in.patch { // a whole one has no checksum: its stream's is all
					from.answered(seq, st, take(in))
				} else {
					from.answered(seq, st, 0)
				}
			case 5: // the peer forgets, and what was late comes
				to.held.data = nil
				for i := range late { // the last first
					take(late[len(late)-1-i])
				}
				late = nil
			}
		}
	})
}
