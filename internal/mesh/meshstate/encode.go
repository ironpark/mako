// Package meshstate encodes the state a daemon sends its peers, whole or as
// what it adds to the one they have.
package meshstate

import (
	"hash/maphash"
	"log/slog"
	"strings"
	"sync"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// Kind is which of its states a daemon encodes, by what the peers it goes to
// may see.
type Kind int

const (
	Shared Kind = iota // to a peer trusted both ways
	Full               // to a peer let in
	Public             // to a peer that only lets the daemon in
)

// IsPublic reports whether st is as sent to a peer not let in: it says
// nothing of sessions and of other nodes, not that there are none. One let in
// is told the sender's route number, which a daemon of a build before those
// tells no one: of its states it is not known.
func IsPublic(st *protocol.NodeState) bool {
	n := st.GetNode()
	return n.GetRouteSeq() == 0 && n.GetRevision() >= protocol.RevisionRouteSeq
}

// Encoder encodes a daemon's state. Text that is not UTF-8, which protobuf
// refuses, is replaced in the one session, node or space it is in, so that
// nothing else goes unsent for it; it is logged when it is first met.
type Encoder struct {
	log     *slog.Logger
	marshal func(proto.Message) ([]byte, error)

	mu     sync.Mutex
	last   map[Kind]*State
	marred map[string]bool // what was last found to hold such text
}

// NewEncoder is an encoder that reports to log what it could not encode.
func NewEncoder(log *slog.Logger) *Encoder {
	// Deterministic, so that a state differs from the last by what changed.
	return &Encoder{log: log, marshal: proto.MarshalOptions{Deterministic: true}.Marshal, last: map[Kind]*State{}, marred: map[string]bool{}}
}

// Encode is st as its peers are to have it. One that cannot be encoded at
// all is given up for the last of its kind that could, nil if none was.
func (e *Encoder) Encode(kind Kind, st *protocol.NodeState) *State {
	b, err := e.marshal(st)
	if err != nil {
		b, err = e.marshal(e.mend(st))
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if err != nil {
		e.log.Error("this node's state cannot be encoded; its peers are sent the last that could", "err", err)
		return e.last[kind]
	}
	s := New(b)
	s.still = e.stillness(st)
	e.last[kind] = s
	return s
}

// stillness is a sum of st but for when each node was last seen, 0 for none:
// that moves on though nothing happens.
func (e *Encoder) stillness(st *protocol.NodeState) uint64 {
	nodes := append([]*protocol.Node{st.GetNode()}, st.GetPeers()...)
	seen := make([]*timestamppb.Timestamp, len(nodes))
	for i, n := range nodes {
		if n != nil {
			seen[i], n.LastSeen = n.LastSeen, nil
		}
	}
	b, err := e.marshal(st)
	for i, n := range nodes {
		if n != nil {
			n.LastSeen = seen[i]
		}
	}
	if err != nil {
		return 0
	}
	return maphash.Bytes(stillSeed, b)
}

var stillSeed = maphash.MakeSeed()

// mend is st with the text that is not UTF-8 replaced.
func (e *Encoder) mend(st *protocol.NodeState) *protocol.NodeState {
	st = proto.CloneOf(st)
	for _, s := range st.GetSessions() {
		e.mendPart("session", s.GetId(), s)
	}
	for _, n := range st.GetPeers() {
		e.mendPart("node", n.GetId(), n)
	}
	e.mendPart("node", st.GetNode().GetId(), st)
	return st
}

func (e *Encoder) mendPart(what, id string, m proto.Message) {
	fields := mendText(m.ProtoReflect())
	key := what + " " + id
	e.mu.Lock()
	known := e.marred[key]
	if len(fields) > 0 {
		e.marred[key] = true
	} else {
		delete(e.marred, key)
	}
	e.mu.Unlock()
	if len(fields) > 0 && !known {
		e.log.Error("text that is not UTF-8 is replaced in what peers are sent", what, strings.ToValidUTF8(id, "\uFFFD"), "fields", fields)
	}
}

// mendText replaces the text that is not UTF-8 in m and the messages in it,
// and returns the names of the fields that held it.
func mendText(m protoreflect.Message) (fields []protoreflect.FullName) {
	valid := func(fd protoreflect.FieldDescriptor, v protoreflect.Value) (protoreflect.Value, bool) {
		switch fd.Kind() {
		case protoreflect.StringKind:
			if s := strings.ToValidUTF8(v.String(), "\uFFFD"); s != v.String() {
				fields = append(fields, fd.FullName())
				return protoreflect.ValueOfString(s), false
			}
		case protoreflect.MessageKind, protoreflect.GroupKind:
			fields = append(fields, mendText(v.Message())...)
		}
		return v, true
	}
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		switch {
		case fd.IsList():
			list := v.List()
			for i := range list.Len() {
				if next, ok := valid(fd, list.Get(i)); !ok {
					list.Set(i, next)
				}
			}
		case fd.IsMap():
			entries := v.Map()
			entries.Range(func(k protoreflect.MapKey, old protoreflect.Value) bool {
				key, keyOK := valid(fd.MapKey(), k.Value())
				next, ok := valid(fd.MapValue(), old)
				if !keyOK {
					entries.Clear(k)
				}
				if !keyOK || !ok {
					entries.Set(key.MapKey(), next)
				}
				return true
			})
		default:
			if next, ok := valid(fd, v); !ok {
				m.Set(fd, next)
			}
		}
		return true
	})
	return fields
}
