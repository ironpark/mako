package core

import (
	"sort"

	"github.com/ironpark/mako/internal/wire/corewire"
)

// DefaultRingSize is the 4 MiB byte ring capacity used by PTY cores.
const DefaultRingSize = 4 << 20

// MaxRingSize bounds configurable ring allocations to 1 GiB.
const MaxRingSize = 1 << 30

// ClampRingSize converts an optional byte limit into a bounded int ring capacity,
// returning defaultCap when limit <= 0.
func ClampRingSize(limit int64, defaultCap int) int {
	if limit <= 0 {
		return defaultCap
	}
	if limit > MaxRingSize {
		return MaxRingSize
	}
	return int(limit)
}

const (
	initialRingAlloc = 64 << 10
	safeSeqInterval  = 64
)

// Ring is a bounded circular byte buffer with monotonic sequence numbers,
// stateless VT escape/UTF-8 safe boundary tracking, and DEC/Kitty mode tracking.
type Ring struct {
	maxCap              int
	buf                 []byte
	startSeq            uint64
	headSeq             uint64
	tracker             escTracker
	safeSeqs            []uint64
	wasSafe             bool
	lastChunkSafeOffset int
}

// NewRing constructs a Ring with capacity bytes (defaulting to DefaultRingSize).
func NewRing(capacity int) *Ring {
	if capacity <= 0 {
		capacity = DefaultRingSize
	}
	return &Ring{
		maxCap:              capacity,
		wasSafe:             true,
		lastChunkSafeOffset: -1,
	}
}

// Append appends p to the circular ring, advancing head_seq (and ring_start_seq
// when capacity is exceeded) while updating VT mode and safe-boundary metadata.
func (r *Ring) Append(p []byte) uint64 {
	if len(p) == 0 {
		r.lastChunkSafeOffset = -1
		return r.headSeq
	}

	baseSeq := r.headSeq
	r.writeBytes(p)

	chunkSafe := -1
	for i, b := range p {
		seq := baseSeq + uint64(i) + 1
		safe := r.tracker.feedByte(b)
		if safe {
			chunkSafe = i + 1
			if !r.wasSafe || len(r.safeSeqs) == 0 || seq-r.safeSeqs[len(r.safeSeqs)-1] >= safeSeqInterval || i == len(p)-1 {
				r.safeSeqs = append(r.safeSeqs, seq)
			}
		}
		r.wasSafe = safe
	}

	r.headSeq = baseSeq + uint64(len(p))
	if r.headSeq > uint64(r.maxCap) {
		r.startSeq = r.headSeq - uint64(r.maxCap)
	}
	r.pruneSafeSeqs()
	r.lastChunkSafeOffset = chunkSafe
	return r.headSeq
}

func (r *Ring) writeBytes(p []byte) {
	n := len(p)
	if n >= r.maxCap {
		if len(r.buf) != r.maxCap {
			r.buf = make([]byte, r.maxCap)
		}
		tail := p[n-r.maxCap:]
		newStart := r.headSeq + uint64(n-r.maxCap)
		off := int(newStart % uint64(r.maxCap))
		first := min(r.maxCap-off, len(tail))
		copy(r.buf[off:], tail[:first])
		if first < len(tail) {
			copy(r.buf[:len(tail)-first], tail[first:])
		}
		return
	}

	needed := int(r.headSeq) + n
	if r.startSeq == 0 && len(r.buf) < r.maxCap {
		if needed > len(r.buf) {
			newCap := min(max(len(r.buf), initialRingAlloc), r.maxCap)
			for newCap < needed && newCap < r.maxCap {
				newCap = min(newCap*2, r.maxCap)
			}
			if newCap > len(r.buf) {
				nb := make([]byte, newCap)
				copy(nb, r.buf[:r.headSeq])
				r.buf = nb
			}
		}
		if needed <= len(r.buf) {
			copy(r.buf[r.headSeq:], p)
			return
		}
	}

	if len(r.buf) < r.maxCap {
		nb := make([]byte, r.maxCap)
		copy(nb, r.buf[:r.headSeq])
		r.buf = nb
	}

	off := int(r.headSeq % uint64(r.maxCap))
	first := min(n, r.maxCap-off)
	copy(r.buf[off:off+first], p[:first])
	if first < n {
		copy(r.buf[:n-first], p[first:])
	}
}

func (r *Ring) pruneSafeSeqs() {
	if r.startSeq == 0 || len(r.safeSeqs) == 0 {
		return
	}
	idx := sort.Search(len(r.safeSeqs), func(i int) bool {
		return r.safeSeqs[i] >= r.startSeq
	})
	if idx == 0 {
		return
	}
	rem := r.safeSeqs[idx:]
	if idx > cap(r.safeSeqs)/2 {
		compacted := make([]uint64, len(rem))
		copy(compacted, rem)
		r.safeSeqs = compacted
		return
	}
	r.safeSeqs = rem
}

// StartSeq returns the earliest retained byte sequence number (ring_start_seq).
func (r *Ring) StartSeq() uint64 { return r.startSeq }

// HeadSeq returns the monotonic end sequence number of all appended bytes.
func (r *Ring) HeadSeq() uint64 { return r.headSeq }

// TrackedModes returns the current DEC/Kitty terminal mode state tracked by
// the ring writer.
func (r *Ring) TrackedModes() corewire.TrackedModes { return r.tracker.modes }

// LastChunkSafeOffset returns the byte offset within the last Append chunk
// that ended in Ground state on a valid UTF-8 boundary, or -1 if none.
func (r *Ring) LastChunkSafeOffset() int { return r.lastChunkSafeOffset }

// SafeBoundaryFrom returns the earliest retained sequence >= seq that begins in
// VT Ground state on a valid UTF-8 rune boundary.
func (r *Ring) SafeBoundaryFrom(seq uint64) uint64 {
	if seq < r.startSeq {
		seq = r.startSeq
	}
	if seq == 0 && r.startSeq == 0 {
		return 0
	}
	if seq >= r.headSeq {
		return r.headSeq
	}
	idx := sort.Search(len(r.safeSeqs), func(i int) bool {
		return r.safeSeqs[i] >= seq
	})
	if idx < len(r.safeSeqs) {
		return r.safeSeqs[idx]
	}
	return r.headSeq
}

// SliceFrom returns a copy of retained bytes starting at max(seq, startSeq),
// along with the actual starting sequence number used.
func (r *Ring) SliceFrom(seq uint64) ([]byte, uint64) {
	if seq < r.startSeq {
		seq = r.startSeq
	}
	if seq >= r.headSeq {
		return nil, r.headSeq
	}
	n := int(r.headSeq - seq)
	out := make([]byte, n)
	if len(r.buf) < r.maxCap {
		copy(out, r.buf[seq:r.headSeq])
		return out, seq
	}
	off := int(seq % uint64(r.maxCap))
	first := min(n, r.maxCap-off)
	copy(out, r.buf[off:off+first])
	if first < n {
		copy(out[first:], r.buf[:n-first])
	}
	return out, seq
}
