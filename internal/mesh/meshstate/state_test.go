package meshstate

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// busy is the state of a node with n sessions, much as one in use has.
func busy(n int) *protocol.NodeState {
	r := rand.New(rand.NewPCG(1, 2))
	at := func() *timestamppb.Timestamp {
		return timestamppb.New(time.Unix(1_790_000_000+r.Int64N(1e6), r.Int64N(1e9)))
	}
	id := func() string { return fmt.Sprintf("%016x", r.Uint64()) }
	st := &protocol.NodeState{Node: &protocol.Node{Id: id() + id(), Name: "node", Os: "darwin", Arch: "arm64", LastSeen: at()}}
	for i := range n {
		st.Sessions = append(st.Sessions, &protocol.SessionInfo{
			Id: id(), NodeId: st.Node.Id, Agent: "claude", ConversationId: id() + id(), Project: fmt.Sprintf("/home/u/src/project-%d", i%7),
			Title: "work on " + id(), State: protocol.StateRunning, Status: "idle", StartedAt: at(), StatusAt: at(), LastOutput: at(), LastMessage: at(),
			Branch: "main", GitStamp: id(), Turns: r.Uint64N(300), StateSeq: r.Uint64N(900),
			Controls: &protocol.AgentControls{Modes: []string{"default", "acceptEdits", "plan"}, Efforts: []string{"low", "medium", "high"}},
		})
	}
	return st
}

func encoded(t testing.TB, st *protocol.NodeState) *State {
	t.Helper()
	b, err := proto.MarshalOptions{Deterministic: true}.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	return New(b)
}

// A state of which only times changed costs a small part of itself, however
// many sessions it is of.
func TestAPatchCostsWhatChanged(t *testing.T) {
	for _, n := range []int{1, 19, 60, 400} {
		st := busy(n)
		before := encoded(t, st)
		st.Node.LastSeen = timestamppb.New(st.Node.LastSeen.AsTime().Add(5 * time.Second))
		st.Sessions[n/2].LastOutput = st.Node.LastSeen
		st.Sessions[n/2].Status = "working"
		after := encoded(t, st)
		patch := after.Patch(before)
		if got, err := Unpack(before.Data(), patch); err != nil || !bytes.Equal(got, after.Data()) {
			t.Fatalf("%d sessions: the patch does not make the state: %v", n, err)
		}
		t.Logf("%3d sessions: %6d bytes, %5d whole, %3d as a patch", n, len(after.Data()), len(after.Whole()), len(patch))
		if len(patch) > 256 {
			t.Errorf("%d sessions: a patch of %d bytes", n, len(patch))
		}
	}
}

// A patch read from another base than its own is refused, not taken for a
// state no one sent.
func TestAPatchFromAnotherBaseIsRefused(t *testing.T) {
	st := busy(5)
	base := encoded(t, st)
	st.Sessions[0].Title = "another"
	other := encoded(t, st)
	st.Sessions[1].Title = "a third"
	next := encoded(t, st)
	if got, err := Unpack(other.Data(), next.Patch(base)); err == nil && !bytes.Equal(got, next.Data()) {
		t.Fatalf("took %d bytes that are not the state", len(got))
	}
}

// A state too long to keep, or none, is no base.
func TestWhatIsNotKeptIsNoBase(t *testing.T) {
	next := New([]byte("next"))
	for name, base := range map[string]*State{"none": nil, "empty": New(nil), "long": New(make([]byte, MaxBase+1))} {
		if next.Patch(base) != nil {
			t.Errorf("a patch from a base that is %s", name)
		}
	}
}

// Whatever the two states hold, one is had back whole from its patch, and
// whatever a peer sends as one, reading it ends in a state or an error.
func FuzzPatch(f *testing.F) {
	f.Add([]byte("a state"), []byte("a state, later"), []byte{})
	f.Add([]byte{0}, []byte{}, []byte{0x28, 0xb5, 0x2f, 0xfd})
	f.Add(bytes.Repeat([]byte("session "), 4000), bytes.Repeat([]byte("session "), 4001), []byte("x"))
	f.Fuzz(func(t *testing.T, base, next, junk []byte) {
		from, to := New(base), New(next)
		if p := to.Patch(from); p != nil {
			if got, err := Unpack(base, p); err != nil || !bytes.Equal(got, next) {
				t.Fatalf("had back %d bytes of %d: %v", len(got), len(next), err)
			}
			for i, b := range junk { // damaged on the way
				if len(p) > 0 {
					p[(i*31)%len(p)] ^= b
				}
			}
			_, _ = Unpack(base, p)
		}
		if CanBase(base) {
			_, _ = Unpack(base, junk)
		}
		_, _ = Unpack(nil, junk)
	})
}

func BenchmarkPatch(b *testing.B) {
	st := busy(19)
	before := encoded(b, st)
	st.Node.LastSeen = timestamppb.New(st.Node.LastSeen.AsTime().Add(5 * time.Second))
	after := encoded(b, st).Data()
	packed := New(after).Patch(before)
	b.Run("pack", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			New(after).Patch(before)
		}
	})
	b.Run("unpack", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			if _, err := Unpack(before.Data(), packed); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("whole", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			New(after).Whole()
		}
	})
}
