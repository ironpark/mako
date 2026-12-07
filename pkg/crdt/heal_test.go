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

func TestHealWithAheadInMemoryClockKeepsOrderAboveNearOwnStamps(t *testing.T) {
	const now = int64(1_763_000_000_000)
	clock := NewClock("self", true)
	removedAt := clock.Now(now + 10_000)  // within MaxClockDrift, not quarantined
	addedAt := clock.Now(now + 3_600_000) // +1h ahead, quarantined; leaves clock.last at +1h

	stamps := []HLC{removedAt, addedAt}
	healed := Heal(
		func(yield func(int) bool) {
			for i := range stamps {
				if !yield(i) {
					return
				}
			}
		},
		func(i int) HLC { return stamps[i] },
		func(i int, h HLC) { stamps[i] = h },
		clock,
		now,
	)
	if !healed {
		t.Fatal("expected quarantined stamp to be healed")
	}
	if !stamps[1].After(stamps[0], "reg") {
		t.Fatalf("healed AddedAt %v did not stay after non-quarantined RemovedAt %v", stamps[1], stamps[0])
	}
}
