package gui

import (
	"slices"
	"strconv"
	"sync"
	"testing"
)

// A tail publishes only when the lines change; a first empty read is
// remembered without a publish, and a later empty read clears what showed.
func TestDaemonLogStateTailPublishesChanges(t *testing.T) {
	var d daemonLogState
	var published [][]string
	publish := func(l []string) { published = append(published, l) }
	read := func(l []string) func() []string { return func() []string { return l } }

	d.tail(read([]string{"x"}), publish)
	if len(published) != 0 {
		t.Fatalf("tailed with no view mounted: %v", published)
	}
	if !d.watch() || d.watch() {
		t.Fatal("watch must report only the first view")
	}
	d.unwatch()

	d.tail(read(nil), publish)
	if len(published) != 0 {
		t.Fatalf("a first empty read published: %v", published)
	}
	d.tail(read([]string{"a"}), publish)
	d.tail(read([]string{"a"}), publish)
	d.tail(read([]string{"a", "b"}), publish)
	d.tail(read(nil), publish)
	d.tail(read(nil), publish)
	want := [][]string{{"a"}, {"a", "b"}, nil}
	if !slices.EqualFunc(published, want, slices.Equal) {
		t.Fatalf("published %v, want %v", published, want)
	}

	d.unwatch()
	if d.watched() {
		t.Fatal("still watched after the last view unmounted")
	}
	d.tail(read([]string{"c"}), publish)
	if len(published) != len(want) {
		t.Fatalf("tailed after the last view unmounted: %v", published)
	}
}

// Concurrent tails publish in the order they read: the last publish is
// always the last read, so the view never ends on a stale tail.
func TestDaemonLogStateConcurrentTailsPublishInReadOrder(t *testing.T) {
	var d daemonLogState
	d.watch()
	var (
		mu        sync.Mutex
		reads     int
		published []string
	)
	read := func() []string {
		mu.Lock()
		defer mu.Unlock()
		reads++
		return []string{strconv.Itoa(reads)}
	}
	publish := func(l []string) {
		mu.Lock()
		defer mu.Unlock()
		published = append(published, l[0])
	}
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() { d.tail(read, publish) })
	}
	wg.Wait()
	if len(published) != reads {
		t.Fatalf("published %d of %d distinct reads", len(published), reads)
	}
	for i, got := range published {
		if got != strconv.Itoa(i+1) {
			t.Fatalf("publish %d = %s, out of read order: %v", i, got, published)
		}
	}
}
