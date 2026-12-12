package main

import (
	"testing"
	"time"
)

// Only the time past two seconds without a submission is quiet, counted
// once however often the count is read, and a submission starts the wait
// again.
func TestGPUQuietCountsOnlyThePoolsAbsence(t *testing.T) {
	var q gpuQuiet
	t0 := time.Unix(1000, 0)
	at := func(s float64) time.Time { return t0.Add(time.Duration(s * float64(time.Second))) }
	q.note(at(0), 10)
	for s := 0.2; s <= 5; s += 0.2 {
		q.note(at(s), 10) // nothing for five seconds: quiet from 2s on
	}
	q.note(at(5.2), 12) // two submissions
	n := int64(12)
	for s := 5.4; s <= 6.41; s += 0.2 {
		n++
		q.note(at(s), n) // one every read: never quiet
	}
	for s := 6.6; s <= 9; s += 0.2 {
		q.note(at(s), n)
	}
	commits, quiet, longest, span := q.take(at(9))
	if commits != 2+6 {
		t.Errorf("%d submissions, want 8", commits)
	}
	// Quiet from 2.0 to 5.0, and from 6.4+2 to 9.
	if want := 3*time.Second + 600*time.Millisecond; quiet < want-250*time.Millisecond || quiet > want+250*time.Millisecond {
		t.Errorf("quiet %v, want about %v", quiet, want)
	}
	if longest < 4800*time.Millisecond || longest > 5200*time.Millisecond {
		t.Errorf("longest %v, want about 5s", longest)
	}
	if span != 9*time.Second {
		t.Errorf("span %v", span)
	}
	if c, q2, _, _ := q.take(at(10)); c != 0 || q2 != 0 {
		t.Errorf("the next stretch began with %d submissions, %v quiet", c, q2)
	}
}
