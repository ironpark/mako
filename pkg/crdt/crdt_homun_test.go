package crdt

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

func genHLC(baseWall int64) homun.Gen[HLC] {
	nodes := []string{"", "a", "b", "c", "node-1"}
	return homun.Custom(func(s *homun.Source) HLC {
		switch s.Draw(gen.IntRange(0, 5)) {
		case 0:
			return HLC{}
		case 1:
			return HLC{
				WallTime: 0,
				Logical:  s.Draw(gen.UintRange[uint32](1, 16)),
				NodeID:   s.Draw(gen.OneOf(nodes...)),
			}
		case 2:
			// Exact tie-breaker zone: small wall/logical space across nodes.
			return HLC{
				WallTime: baseWall + s.Draw(gen.IntRange[int64](0, 2)),
				Logical:  s.Draw(gen.UintRange[uint32](0, 2)),
				NodeID:   s.Draw(gen.OneOf(nodes...)),
			}
		case 3:
			// Near horizon / quarantined boundary.
			return HLC{
				WallTime: baseWall + maxDrift + s.Draw(gen.IntRange[int64](-5, 5000)),
				Logical:  s.Draw(gen.UintRange[uint32](0, 8)),
				NodeID:   s.Draw(gen.OneOf(nodes...)),
			}
		case 4:
			// Extreme high wall times to test overflow safety.
			return HLC{
				WallTime: math.MaxInt64 - s.Draw(gen.IntRange[int64](0, maxDrift+10)),
				Logical:  s.Draw(gen.UintRange[uint32](0, 4)),
				NodeID:   s.Draw(gen.OneOf(nodes...)),
			}
		default:
			return HLC{
				WallTime: max(int64(1), baseWall+s.Draw(gen.IntRange[int64](-10_000, 10_000))),
				Logical:  s.Draw(gen.UintRange[uint32](0, 32)),
				NodeID:   s.Draw(gen.OneOf(nodes...)),
			}
		}
	})
}

func TestHLCOrderAndQuarantineHomun(t *testing.T) {
	const baseWall = int64(1_763_000_000_000)
	hg := genHLC(baseWall)
	keyGen := gen.OneOf("", "k", "space\x00s1", "project\x00p1\x00name")
	physGen := gen.OneOf(
		int64(0),
		int64(1),
		baseWall,
		baseWall+retention+1000,
		math.MaxInt64-maxDrift,
		math.MaxInt64-1,
		math.MaxInt64,
	)

	homun.Check(t, func(t *homun.T) {
		a := t.Draw("a", hg)
		b := t.Draw("b", hg)
		if !a.IsZero() && t.Draw("force_tie", gen.IntRange(0, 4)) == 0 {
			b = HLC{
				WallTime: a.WallTime,
				Logical:  a.Logical,
				NodeID:   t.Draw("tie_node", gen.OneOf("", "a", "b", "c", "node-1")),
			}
		}
		c := t.Draw("c", hg)
		key := t.Draw("key", keyGen)

		t.Cover("has_zero", 10, a.IsZero() || b.IsZero())
		t.Cover("has_counted", 10, (a.WallTime == 0 && !a.IsZero()) || (b.WallTime == 0 && !b.IsZero()))
		t.Cover("same_wall_logical_diff_node", 5, !a.IsZero() && !b.IsZero() && a.WallTime == b.WallTime && a.Logical == b.Logical && a.NodeID != b.NodeID)

		// Reflexivity.
		if Compare(a, a, key) != 0 || a.After(a, key) {
			t.Fatalf("reflexivity failed for %+v", a)
		}
		// Antisymmetry & totality.
		ab := Compare(a, b, key)
		ba := Compare(b, a, key)
		if ab != -ba {
			t.Fatalf("antisymmetry failed: cmp(%+v, %+v)=%d, reverse=%d", a, b, ab, ba)
		}
		if a == b {
			if ab != 0 {
				t.Fatalf("equal stamps compared %d", ab)
			}
		} else {
			if ab == 0 || a.After(b, key) == b.After(a, key) {
				t.Fatalf("totality failed for %+v vs %+v (cmp=%d)", a, b, ab)
			}
		}
		// Transitivity.
		bc := Compare(b, c, key)
		ac := Compare(a, c, key)
		if ab <= 0 && bc <= 0 && ac > 0 {
			t.Fatalf("transitivity failed: a=%+v b=%+v c=%+v", a, b, c)
		}
		if ab >= 0 && bc >= 0 && ac < 0 {
			t.Fatalf("transitivity (rev) failed: a=%+v b=%+v c=%+v", a, b, c)
		}
		// Zero is strictly least.
		if !a.IsZero() && Compare(HLC{}, a, key) != -1 {
			t.Fatalf("zero not least vs %+v", a)
		}
		// Timed is strictly greater than counted.
		if a.WallTime == 0 && !a.IsZero() && b.WallTime > 0 && Compare(a, b, key) != -1 {
			t.Fatalf("counted %+v not less than timed %+v", a, b)
		}

		// Quarantine and Expired overflow safety.
		physNow := t.Draw("physNow", physGen)
		if Quarantined(a, math.MaxInt64) {
			t.Fatalf("Quarantined(%+v, MaxInt64) must be false", a)
		}
		if a.WallTime == 0 && physNow >= 0 && Quarantined(a, physNow) {
			t.Fatalf("counted/zero stamp %+v quarantined at %d", a, physNow)
		}
		if a.WallTime <= 0 && Expired(a, physNow) {
			t.Fatalf("counted/zero stamp %+v expired at %d", a, physNow)
		}
		if a.WallTime >= physNow && Expired(a, physNow) {
			t.Fatalf("stamp %+v >= physNow %d expired", a, physNow)
		}

		// Clock monotonicity, anchoring, quarantine isolation, and rewind.
		anchored := t.Draw("anchored", gen.Bool())
		clk := NewClock("self", anchored)
		ops := t.Draw("ops", gen.IntRange(1, 20))
		var lastNow HLC
		phys := baseWall
		for i := range ops {
			switch t.Draw(fmt.Sprintf("op_%d", i), gen.IntRange(0, 4)) {
			case 0: // Now at normal/advancing time
				phys += t.Draw(fmt.Sprintf("dt_%d", i), gen.IntRange[int64](0, 500))
				wasAhead := clk.Ahead(phys)
				h := clk.Now(phys)
				if !clk.Anchored() {
					if h.WallTime != 0 || h.Logical == 0 {
						t.Fatalf("unanchored Now produced %+v", h)
					}
				} else {
					if h.WallTime <= 0 {
						t.Fatalf("anchored Now produced non-timed %+v", h)
					}
					if Quarantined(h, phys) {
						t.Fatalf("Now(%d) produced quarantined stamp %+v", phys, h)
					}
				}
				if !wasAhead && !lastNow.IsZero() && !h.After(lastNow, "k") {
					t.Fatalf("Now not monotonic: prev=%+v cur=%+v", lastNow, h)
				}
				lastNow = h
			case 1: // Observe remote stamp
				rem := t.Draw(fmt.Sprintf("rem_%d", i), hg)
				beforeLast := clk.Last()
				ok := clk.Observe(rem, phys)
				if Quarantined(rem, phys) {
					if ok {
						t.Fatalf("Observe accepted quarantined %+v at %d", rem, phys)
					}
					if clk.Last() != beforeLast {
						t.Fatalf("quarantined Observe mutated clock: %+v -> %+v", beforeLast, clk.Last())
					}
				} else {
					if !ok {
						t.Fatalf("Observe rejected non-quarantined %+v at %d", rem, phys)
					}
					if clk.Anchored() && rem.WallTime > 0 && !clk.Ahead(phys) {
						next := clk.Now(phys)
						if !next.After(rem, "k") {
							t.Fatalf("Now after Observe(%+v) = %+v did not beat remote", rem, next)
						}
						lastNow = next
					}
				}
			case 2: // Anchor
				clk.Anchor()
				if !clk.Anchored() {
					t.Fatal("Anchor did not set Anchored")
				}
			case 3: // Clock jump ahead then setback (rewind)
				clk.Anchor()
				future := phys + maxDrift + 10_000
				_ = clk.Now(future)
				if !clk.Ahead(phys) {
					t.Fatalf("clock should be Ahead(%d) after Now(%d)", phys, future)
				}
				rewound := clk.Now(phys)
				if Quarantined(rewound, phys) {
					t.Fatalf("rewound Now(%d) still quarantined: %+v", phys, rewound)
				}
				lastNow = rewound
			default: // Observe own counted stamp
				cStamp := HLC{Logical: t.Draw(fmt.Sprintf("cnt_%d", i), gen.UintRange[uint32](1, 100)), NodeID: "b"}
				if !clk.Observe(cStamp, phys) {
					t.Fatalf("counted Observe rejected %+v", cStamp)
				}
			}
		}
	}, homun.WithChecks(300))
}

func TestRegisterAndSetSemilatticeHomun(t *testing.T) {
	const baseWall = int64(1_763_000_000_000)
	hg := genHLC(baseWall)
	valGen := gen.OneOf("", "alpha", "beta", "gamma")
	rankGen := gen.OneOf("", "A", "V", "k", "z")
	regGen := homun.Custom(func(s *homun.Source) Register[string] {
		return Register[string]{
			Value: s.Draw(valGen),
			Clock: s.Draw(hg),
		}
	})
	metaGen := homun.Custom(func(s *homun.Source) ElementMeta {
		return ElementMeta{
			AddedAt:   s.Draw(hg),
			RemovedAt: s.Draw(hg),
			Rank:      s.Draw(rankGen),
			RankClock: s.Draw(hg),
		}
	})
	elems := []string{"e1", "e2", "e3", "e4"}
	setGen := homun.Custom(func(s *homun.Source) Set {
		out := Set{}
		for _, e := range elems {
			if s.Draw(gen.Bool()) {
				out[e] = s.Draw(metaGen)
			}
		}
		return out
	})
	cloneSet := func(s Set) Set {
		out := Set{}
		for k, v := range s {
			out[k] = v
		}
		return out
	}
	canonSet := func(s Set) Set {
		out := Set{}
		out.Merge(s)
		return out
	}
	equalSets := func(a, b Set) bool {
		ca, cb := canonSet(a), canonSet(b)
		if len(ca) != len(cb) {
			return false
		}
		for k, v := range ca {
			if cb[k] != v {
				return false
			}
		}
		return true
	}

	homun.Check(t, func(t *homun.T) {
		// Register MergeBy semilattice.
		ra := t.Draw("ra", regGen)
		rb := t.Draw("rb", regGen)
		rc := t.Draw("rc", regGen)
		key := t.Draw("key", gen.OneOf("k1", "k2"))

		ab, ba := ra, rb
		chAB := MergeBy(&ab, rb, key, strings.Compare)
		MergeBy(&ba, ra, key, strings.Compare)
		if ab != ba {
			t.Fatalf("Register MergeBy not commutative: %+v vs %+v", ab, ba)
		}
		if chAB != (ab != ra) {
			t.Fatalf("Register MergeBy changed=%v but ra=%+v ab=%+v", chAB, ra, ab)
		}
		if MergeBy(&ab, rb, key, strings.Compare) {
			t.Fatalf("Register MergeBy not idempotent on %+v", ab)
		}
		left, right := ra, rb
		MergeBy(&left, rb, key, strings.Compare)
		MergeBy(&left, rc, key, strings.Compare)
		MergeBy(&right, rc, key, strings.Compare)
		right2 := ra
		MergeBy(&right2, right, key, strings.Compare)
		if left != right2 {
			t.Fatalf("Register MergeBy not associative: %+v vs %+v", left, right2)
		}

		// Set Merge semilattice.
		sa := t.Draw("sa", setGen)
		sb := t.Draw("sb", setGen)
		sc := t.Draw("sc", setGen)

		sab, sba := cloneSet(sa), cloneSet(sb)
		chSet := sab.Merge(sb)
		sba.Merge(sa)
		if !equalSets(sab, sba) {
			t.Fatalf("Set.Merge not commutative:\n  ab=%+v\n  ba=%+v", sab, sba)
		}
		if chSet != !equalSets(sa, sab) {
			t.Fatalf("Set.Merge changed=%v mismatch: before=%+v after=%+v", chSet, sa, sab)
		}
		if again := cloneSet(sab); again.Merge(sab) {
			t.Fatalf("Set.Merge not idempotent on %+v", sab)
		}

		sLeft := cloneSet(sa)
		sLeft.Merge(sb)
		sLeft.Merge(sc)
		sRight := cloneSet(sb)
		sRight.Merge(sc)
		sRight2 := cloneSet(sa)
		sRight2.Merge(sRight)
		if !equalSets(sLeft, sRight2) {
			t.Fatalf("Set.Merge not associative:\n  left=%+v\n  right=%+v", sLeft, sRight2)
		}

		// Members deterministic ordering and active predicate consistency.
		members := sLeft.Members()
		var want []string
		for k, e := range sLeft {
			if e.Active(k) {
				want = append(want, k)
			}
		}
		slices.SortFunc(want, func(x, y string) int {
			return cmp.Or(cmp.Compare(sLeft[x].Rank, sLeft[y].Rank), cmp.Compare(x, y))
		})
		if !slices.Equal(members, want) {
			t.Fatalf("Members()=%v want=%v", members, want)
		}
	}, homun.WithChecks(300))
}

func TestFractionalRankAndRerankHomun(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		// 1. Adversarial Between insertions with targeting on rank length.
		steps := t.Draw("steps", gen.IntRange(1, 24))
		ranks := []string{Between("", "")}
		maxLen := len(ranks[0])
		for i := range steps {
			pos := t.Draw(fmt.Sprintf("pos_%d", i), gen.IntRange(0, len(ranks)))
			var prev, next string
			if pos > 0 {
				prev = ranks[pos-1]
			}
			if pos < len(ranks) {
				next = ranks[pos]
			}
			r := Between(prev, next)
			if !isCanonicalRank(r) {
				t.Fatalf("Between(%q, %q) = %q is not canonical", prev, next, r)
			}
			if prev != "" && !(prev < r) {
				t.Fatalf("Between(%q, %q) = %q not > prev", prev, next, r)
			}
			if next != "" && !(r < next) {
				t.Fatalf("Between(%q, %q) = %q not < next", prev, next, r)
			}
			ranks = slices.Insert(ranks, pos, r)
			if len(r) > maxLen {
				maxLen = len(r)
			}
		}
		t.Target(float64(maxLen))

		// Out-of-order canonical ranks to Between still produce a canonical rank > prev.
		if len(ranks) >= 2 {
			hi, lo := ranks[len(ranks)-1], ranks[0]
			r := Between(hi, lo)
			if !isCanonicalRank(r) || !(r > hi) {
				t.Fatalf("Between(reversed %q, %q) = %q invalid", hi, lo, r)
			}
		}

		// 2. Initial strictly rising and canonical.
		n := t.Draw("init_n", gen.IntRange(1, 80))
		prevInit := ""
		for i := range n {
			r := Initial(i, n)
			if !isCanonicalRank(r) {
				t.Fatalf("Initial(%d, %d) = %q not canonical", i, n, r)
			}
			if prevInit != "" && !(prevInit < r) {
				t.Fatalf("Initial not strictly rising at %d/%d: %q >= %q", i, n, prevInit, r)
			}
			prevInit = r
		}

		// 3. Rerank with permutations, duplicates, empty, and non-canonical strings.
		itemCount := t.Draw("items", gen.IntRange(0, 14))
		ids := make([]string, itemCount)
		for i := range itemCount {
			ids[i] = fmt.Sprintf("item-%d", i)
		}
		order := t.Draw("order", gen.Permutation(ids))
		dirtyRankGen := gen.OneOf(
			"", "0", "00", "V", "V0", "V00", "a", "a0", "A", "z", "z0",
			"!", "#", "~", "a!b", "01", "10", "k",
		)
		cur := make(map[string]string, itemCount)
		hasNonCanonical := false
		for _, id := range ids {
			r := t.Draw("rank_"+id, dirtyRankGen)
			if r != "" && !isCanonicalRank(r) {
				hasNonCanonical = true
			}
			cur[id] = r
		}
		t.Cover("has_non_canonical", 25, hasNonCanonical)

		delta := Rerank(order, cur)
		final := make(map[string]string, itemCount)
		for k, v := range cur {
			final[k] = v
		}
		orderSet := make(map[string]bool, len(order))
		for _, id := range order {
			orderSet[id] = true
		}
		for k, v := range delta {
			if !orderSet[k] {
				t.Fatalf("Rerank emitted delta for unknown id %q", k)
			}
			if v == cur[k] {
				t.Fatalf("Rerank emitted no-op delta for %q = %q", k, v)
			}
			final[k] = v
		}
		for i, id := range order {
			r := final[id]
			if !isCanonicalRank(r) {
				t.Fatalf("Rerank left non-canonical rank %q for %q (cur=%q)", r, id, cur[id])
			}
			if i > 0 && !(final[order[i-1]] < r) {
				t.Fatalf("Rerank postcondition failed: order[%d]=%q (%q) >= order[%d]=%q (%q)",
					i-1, order[i-1], final[order[i-1]], i, id, r)
			}
		}
		// Idempotence: reranking an already strictly rising canonical order changes nothing.
		if again := Rerank(order, final); len(again) != 0 {
			t.Fatalf("Rerank not idempotent: second call returned %v", again)
		}
	}, homun.WithChecks(300))
}

func TestHealOrderPreservationHomun(t *testing.T) {
	const physNow = int64(1_763_000_000_000)
	const self = "self"
	const peer = "peer"

	stampGen := homun.Custom(func(s *homun.Source) HLC {
		switch s.Draw(gen.IntRange(0, 5)) {
		case 0:
			return HLC{}
		case 1:
			// Own quarantined (small space so duplicates happen often).
			return HLC{
				WallTime: physNow + maxDrift + s.Draw(gen.IntRange[int64](1, 4))*1000,
				Logical:  s.Draw(gen.UintRange[uint32](0, 3)),
				NodeID:   self,
			}
		case 2:
			// Own non-quarantined timed.
			return HLC{
				WallTime: physNow + s.Draw(gen.IntRange[int64](-5000, maxDrift)),
				Logical:  s.Draw(gen.UintRange[uint32](0, 4)),
				NodeID:   self,
			}
		case 3:
			// Peer non-quarantined timed.
			return HLC{
				WallTime: physNow + s.Draw(gen.IntRange[int64](-5000, maxDrift)),
				Logical:  s.Draw(gen.UintRange[uint32](0, 4)),
				NodeID:   peer,
			}
		case 4:
			// Peer quarantined (must never be touched).
			return HLC{
				WallTime: physNow + maxDrift + s.Draw(gen.IntRange[int64](100, 10_000)),
				Logical:  s.Draw(gen.UintRange[uint32](0, 4)),
				NodeID:   peer,
			}
		default:
			// Counted stamp.
			return HLC{
				WallTime: 0,
				Logical:  s.Draw(gen.UintRange[uint32](1, 10)),
				NodeID:   s.Draw(gen.OneOf(self, peer)),
			}
		}
	})

	homun.Check(t, func(t *homun.T) {
		orig := t.Draw("stamps", gen.SliceOf(stampGen, 0, 20))
		work := slices.Clone(orig)
		clk := NewClock(self, t.Draw("anchored", gen.Bool()))

		var ownQIdx []int
		var nonQIdx []int
		for i, h := range orig {
			if h.NodeID == self && Quarantined(h, physNow) {
				ownQIdx = append(ownQIdx, i)
			} else if !Quarantined(h, physNow) && !h.IsZero() {
				nonQIdx = append(nonQIdx, i)
			}
		}
		t.Cover("has_own_quarantined", 25, len(ownQIdx) > 0)
		t.Cover("has_multiple_own_quarantined", 20, len(ownQIdx) >= 2)

		yield := func(fn func(int) bool) {
			for i := range work {
				if !fn(i) {
					return
				}
			}
		}
		healed := Heal(yield, func(i int) HLC { return work[i] }, func(i int, h HLC) { work[i] = h }, clk, physNow)
		if healed != (len(ownQIdx) > 0) {
			t.Fatalf("Heal returned %v, want %v", healed, len(ownQIdx) > 0)
		}

		// Non-own-quarantined stamps must be completely unchanged.
		for i, h := range orig {
			if !(h.NodeID == self && Quarantined(h, physNow)) {
				if work[i] != h {
					t.Fatalf("non-target stamp[%d] changed: %+v -> %+v", i, h, work[i])
				}
			}
		}

		// Pairwise order among own quarantined stamps is strictly preserved.
		for _, i := range ownQIdx {
			if Quarantined(work[i], physNow) {
				t.Fatalf("healed stamp[%d]=%+v is still quarantined at %d", i, work[i], physNow)
			}
			if work[i].NodeID != self {
				t.Fatalf("healed stamp[%d] changed NodeID: %+v", i, work[i])
			}
			for _, j := range ownQIdx {
				before := Compare(orig[i], orig[j], "k")
				after := Compare(work[i], work[j], "k")
				if before != after {
					t.Fatalf("order changed between [%d] and [%d]: before=%d (%+v vs %+v) after=%d (%+v vs %+v)",
						i, j, before, orig[i], orig[j], after, work[i], work[j])
				}
			}
			for _, k := range nonQIdx {
				if !work[i].After(work[k], "k") {
					t.Fatalf("healed stamp[%d]=%+v not after non-quarantined[%d]=%+v", i, work[i], k, work[k])
				}
			}
		}

		// Idempotent on second call.
		snap := slices.Clone(work)
		if Heal(yield, func(i int) HLC { return work[i] }, func(i int, h HLC) { work[i] = h }, clk, physNow) {
			t.Fatalf("second Heal returned true")
		}
		if !slices.Equal(work, snap) {
			t.Fatalf("second Heal mutated stamps")
		}
	}, homun.WithChecks(300))
}
