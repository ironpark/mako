package termview

import (
	"slices"
	"testing"
)

func marks(rows int, changed ...int) []bool {
	m := make([]bool, rows)
	for _, y := range changed {
		m[y] = true
	}
	return m
}

func TestRowRunsJoinRowsCloseAndKeepThoseApart(t *testing.T) {
	for _, tc := range []struct {
		name    string
		changed []int
		want    []rowRun
	}{
		{"none", nil, nil},
		{"one", []int{3}, []rowRun{{3, 3}}},
		// Two unchanged rows between: the bands would meet, so one run.
		{"close", []int{3, 6}, []rowRun{{3, 6}}},
		{"apart", []int{0, 30}, []rowRun{{0, 0}, {30, 30}}},
		// Past mostRuns, the two closest join.
		{"many", []int{0, 10, 14, 30, 40}, []rowRun{{0, 0}, {10, 14}, {30, 30}, {40, 40}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := rowRuns(nil, marks(50, tc.changed...)); !slices.Equal(got, tc.want) {
				t.Fatalf("runs %v, want %v", got, tc.want)
			}
		})
	}
}

// Whatever rows changed, the runs cover each, in order, apart by more
// than runGap, at most mostRuns of them, and paint no row before the first
// changed or after the last.
func FuzzRowRuns(f *testing.F) {
	f.Add([]byte{1, 0, 0, 0, 1})
	f.Add([]byte{1, 0, 1, 0, 0, 0, 0, 1, 0, 0, 0, 0, 1, 1, 0, 0, 0, 0, 0, 1})
	f.Fuzz(func(t *testing.T, in []byte) {
		changed := make([]bool, len(in))
		first, last := -1, -1
		for y, b := range in {
			if changed[y] = b&1 == 1; changed[y] {
				if first < 0 {
					first = y
				}
				last = y
			}
		}
		runs := rowRuns(nil, changed)
		if first < 0 {
			if len(runs) != 0 {
				t.Fatalf("runs %v of nothing", runs)
			}
			return
		}
		if len(runs) > mostRuns || runs[0].first != first || runs[len(runs)-1].last != last {
			t.Fatalf("runs %v for rows %d..%d", runs, first, last)
		}
		for i, r := range runs {
			if r.first > r.last || i > 0 && r.first-runs[i-1].last-1 <= runGap {
				t.Fatalf("runs %v", runs)
			}
		}
		for y, c := range changed {
			if c && !slices.ContainsFunc(runs, func(r rowRun) bool { return r.first <= y && y <= r.last }) {
				t.Fatalf("row %d is in no run of %v", y, runs)
			}
		}
	})
}
