package crdt

import (
	"math"
	"testing"
	"time"
)

func TestExpired(t *testing.T) {
	const now = int64(1_763_000_000_000)
	r := int64(TombstoneRetention / time.Millisecond)
	cases := []struct {
		name string
		h    HLC
		now  int64
		want bool
	}{
		{"zero", HLC{}, math.MaxInt64, false},
		{"counted", HLC{Logical: 5, NodeID: "a"}, math.MaxInt64, false},
		{"just within retention", HLC{WallTime: now - r, NodeID: "a"}, now, false},
		{"past retention", HLC{WallTime: now - r - 1, NodeID: "a"}, now, true},
		{"ahead of now", HLC{WallTime: now + 1, NodeID: "a"}, now, false},
		{"whenever", HLC{WallTime: 1, NodeID: "a"}, math.MaxInt64, true},
		{"before time began", HLC{WallTime: 1, NodeID: "a"}, math.MinInt64, false},
	}
	for _, c := range cases {
		if got := Expired(c.h, c.now); got != c.want {
			t.Errorf("%s: Expired = %v, want %v", c.name, got, c.want)
		}
	}
}
