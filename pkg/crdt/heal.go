package crdt

import (
	"cmp"
	"iter"
	"slices"
	"time"
)

// Heal stamps again the stamps that clock's own node made further ahead of
// physNow than MaxClockDrift, and reports whether there were any. They
// were made while the node's clock was wrong, and every node with a right
// one has left what they stamp out, quarantined; stamped again, at the
// time it is now, it reaches the others. Stamps of other nodes are not
// touched, and every stamp not quarantined is taken into clock.
//
// The new stamps keep the order the old ones had among themselves, equal
// ones staying equal, and come after every other stamp taken in, so that
// each comparison among the stamps comes out as it did: an element added
// and then removed stays removed. The node had timed its stamps, so clock
// is anchored if it was not.
//
// stamps yields where each stamp is kept, each place once or more; get
// reads a stamp from its place and set writes a new one to it. Heal is
// generic over the place so that a state of any message type can be healed
// in place without this package knowing it.
func Heal[P comparable](stamps iter.Seq[P], get func(P) HLC, set func(P, HLC), clock *Clock, physNow int64) bool {
	if clock.Ahead(physNow) {
		clock.rewind(physNow)
	}
	type ahead struct {
		at  P
		old HLC
	}
	var own []ahead
	seen := map[P]bool{}
	for at := range stamps {
		h := get(at)
		if h.NodeID == clock.NodeID() && Quarantined(h, physNow) {
			if !seen[at] {
				seen[at] = true
				own = append(own, ahead{at, h})
			}
			continue
		}
		clock.Observe(h, physNow)
	}
	if len(own) == 0 {
		return false
	}
	clock.Anchor()
	slices.SortStableFunc(own, func(a, b ahead) int {
		return cmp.Or(cmp.Compare(a.old.WallTime, b.old.WallTime), cmp.Compare(a.old.Logical, b.old.Logical))
	})
	var tick HLC
	for i, a := range own {
		if i == 0 || a.old != own[i-1].old {
			tick = clock.Now(physNow)
		}
		set(a.at, tick)
	}
	return true
}

// Anchors reports whether a stamp, held in the state node keeps, says that
// node's clock is to time its stamps: it is timed, or of another node. A
// node's clock times them from the first state of a peer it merges, which
// leaves in its state a timed stamp or another node's; a node that has
// only counted, never having joined another, holds neither. So the state
// itself keeps whether its clock is anchored. Another node's counted stamp
// counts too, as two nodes that join while both still count hold no timed
// stamp until one of them edits again. A stamp of no node is none of
// another node's.
func Anchors(h HLC, node string) bool {
	return h.WallTime > 0 || h.NodeID != "" && h.NodeID != node
}

// TombstoneRetention is how long a deletion is kept after it was made: a
// tombstone, what says an entry was deleted, removed or uninstalled, whose
// stamp is older than this may be dropped (Expired). A node that kept the
// entry, never having seen it deleted, and comes back after longer than
// this brings it back; the retention is what bounds the tombstones a state
// accumulates, and is long enough that a node is rarely away for longer.
const TombstoneRetention = 90 * 24 * time.Hour

// retention is TombstoneRetention in the milliseconds stamps are counted in.
const retention = int64(TombstoneRetention / time.Millisecond)

// Expired reports whether h is a timed stamp older than TombstoneRetention
// at physNow, the node's time in Unix milliseconds. The zero stamp and a
// counted one never are: they say nothing of when they were made.
func Expired(h HLC, physNow int64) bool {
	return h.WallTime > 0 && h.WallTime < physNow && physNow-h.WallTime > retention
}
