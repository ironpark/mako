package meshstate

import (
	"slices"

	"github.com/ironpark/mako/internal/mesh/meshroute"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// Round is a daemon's state as it goes to its peers at one time, encoded once
// for all that are sent the same. One goroutine uses it.
type Round struct {
	enc    *Encoder
	states map[Kind]*protocol.NodeState
	own    []*protocol.SessionInfo
	made   map[roundKey]*State
}

type roundKey struct {
	kind Kind
	part string // meshroute.Part.Key
}

// Round starts a round of states, the state of each kind without what is
// relayed. They are the round's from here on.
func (e *Encoder) Round(shared, full, public *protocol.NodeState) *Round {
	return &Round{
		enc:    e,
		states: map[Kind]*protocol.NodeState{Shared: shared, Full: full, Public: public},
		own:    full.GetSessions(),
		made:   map[roundKey]*State{},
	}
}

// State is the state of kind with part of what the daemon relays, which a
// Public one has none of. The parts given are of one meshroute.Relay.
func (r *Round) State(kind Kind, part meshroute.Part) *State {
	key := roundKey{kind: kind, part: part.Key}
	if kind == Public {
		key.part = ""
	}
	if s, ok := r.made[key]; ok {
		return s
	}
	st := r.states[kind]
	if kind != Public {
		st.Sessions = append(slices.Clip(r.own), part.Sessions...)
		for _, n := range st.GetPeers() {
			n.SessionsLeftOut = part.LeftOut(n.GetId())
		}
	}
	s := r.enc.Encode(kind, st)
	r.made[key] = s
	return s
}
