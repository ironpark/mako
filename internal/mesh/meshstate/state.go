package meshstate

import (
	"sync"
	"sync/atomic"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// MaxBase is the longest state kept to patch from: both ends keep the last
// they agree on, for each peer. A longer one always goes whole.
const MaxBase = 1 << 20

// State is a node's state as its peers are to have it: an encoded NodeState,
// never changed. One goes to several peers, some of whom hold the one before
// it, so what it packs to is kept.
type State struct {
	id    uint64
	data  []byte
	still uint64 // see Encoder.stillness

	mu      sync.Mutex
	whole   []byte
	patches map[uint64][]byte // by the id of the state each is from
}

var lastID atomic.Uint64

// New is the state encoded as data, which is the State's from here on.
func New(data []byte) *State { return &State{id: lastID.Add(1), data: data} }

// Data is the state's encoding, not to be changed.
func (s *State) Data() []byte { return s.data }

// Still reports whether s says nothing that last does not, but for when nodes
// were last seen.
func (s *State) Still(last *State) bool {
	return last != nil && s.still != 0 && s.still == last.still
}

// CanBase reports whether a peer that has s can be sent the next as a patch.
func (s *State) CanBase() bool { return s != nil && CanBase(s.data) }

// CanBase reports whether the encoded state data is kept to patch from.
func CanBase(data []byte) bool { return len(data) > 0 && len(data) <= MaxBase }

// Whole is the state compressed by itself: Unpack takes it with no base.
func (s *State) Whole() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.whole == nil {
		s.whole = protocol.Compress(s.data)
	}
	return s.whole
}

// Patch is the state compressed as what it adds to base, or nil when it is
// better sent whole.
func (s *State) Patch(base *State) []byte {
	if !base.CanBase() {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.patches[base.id]
	if !ok {
		p, _ = protocol.CompressFrom(base.data, s.data)
		if s.patches == nil {
			s.patches = map[uint64][]byte{}
		}
		s.patches[base.id] = p
	}
	return p
}

// Unpack is the encoded state packed holds: a patch from base, or a whole one
// when base is nil.
func Unpack(base, packed []byte) ([]byte, error) {
	if base == nil {
		return protocol.Decompress(packed)
	}
	return protocol.DecompressFrom(base, packed)
}
