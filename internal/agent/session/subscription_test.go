package session

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"sync"
	"testing"
	"time"
)

func newTestSubscription() (*Session, *Subscription) {
	s := &Session{subs: map[int]*Subscription{}}
	return s, s.Subscribe()
}

func TestSubscriptionCoalescesReadyChunks(t *testing.T) {
	t.Parallel()
	_, sub := newTestSubscription()
	defer sub.Close()
	if !sub.push([]byte("one")) || !sub.push([]byte("two")) {
		t.Fatal("push refused")
	}
	got, ok := sub.Next(context.Background())
	if !ok || string(got) != "onetwo" {
		t.Fatalf("Next = %q, %v", got, ok)
	}
}

func TestSubscriptionSingleChunkIsNotCopied(t *testing.T) {
	t.Parallel()
	_, sub := newTestSubscription()
	defer sub.Close()
	chunk := []byte("one")
	if !sub.push(chunk) {
		t.Fatal("push refused")
	}
	got, ok := sub.Next(context.Background())
	if !ok || len(got) != len(chunk) || &got[0] != &chunk[0] {
		t.Fatalf("single chunk was copied: %q %v", got, ok)
	}
}

func TestSubscriptionDeliversQueuedOutputBeforeClosing(t *testing.T) {
	t.Parallel()
	_, sub := newTestSubscription()
	if !sub.push([]byte("last")) {
		t.Fatal("push refused")
	}
	sub.closeLocked() // what the pump does when the session exits
	got, ok := sub.Next(context.Background())
	if !ok || string(got) != "last" {
		t.Fatalf("queued output lost: %q %v", got, ok)
	}
	if _, ok := sub.Next(context.Background()); ok {
		t.Fatal("Next reported output after the queue drained")
	}
}

func TestSubscriptionDropsWhenFarBehind(t *testing.T) {
	t.Parallel()
	_, sub := newTestSubscription()
	sub.mu.Lock()
	sub.bytes = maxPending
	sub.mu.Unlock()
	if sub.push([]byte("x")) {
		t.Fatal("a subscription past the cap was kept")
	}
	if _, ok := sub.Next(context.Background()); ok {
		t.Fatal("a dropped subscription still reported output")
	}
}

func TestSubscriptionCloseWakesNext(t *testing.T) {
	t.Parallel()
	_, sub := newTestSubscription()
	done := make(chan bool, 1)
	go func() {
		_, ok := sub.Next(context.Background())
		done <- ok
	}()
	time.Sleep(10 * time.Millisecond)
	sub.Close()
	select {
	case ok := <-done:
		if ok {
			t.Fatal("Next reported output after Close")
		}
	case <-time.After(time.Second):
		t.Fatal("Close did not wake Next")
	}
}

func TestSubscriptionNextHonorsContext(t *testing.T) {
	t.Parallel()
	_, sub := newTestSubscription()
	defer sub.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, ok := sub.Next(ctx); ok {
		t.Fatal("Next ignored a cancelled context")
	}
}

// A front-end attached while the program prints gets each piece of output
// once: on the screen it starts from, or after it.
func TestSubscribeSnapshotSplitsTheOutputOnce(t *testing.T) {
	t.Parallel()
	s, err := StartHeadless(Spec{ID: "s", Agent: "copilot", Project: t.TempDir(), Cols: 40, Rows: 4})
	if err != nil {
		t.Fatal(err)
	}
	// The screen shows the last number printed alone.
	print := func(n int) { s.FeedVirtual(fmt.Appendf(nil, "\r\x1b[KN%d.", n)) }
	print(1)
	var printer sync.WaitGroup
	stop := make(chan struct{})
	printer.Go(func() {
		for n := 2; ; n++ {
			select {
			case <-stop:
				return
			default:
				print(n)
			}
		}
	})
	defer printer.Wait()
	defer close(stop)
	number := regexp.MustCompile(`N(\d+)\.`)
	read := func(what, text string) int {
		m := number.FindStringSubmatch(text)
		if m == nil {
			t.Fatalf("no number in the %s: %q", what, text)
		}
		n, _ := strconv.Atoi(m[1])
		return n
	}
	for range 5000 {
		sub, snap, err := s.SubscribeSnapshot(true)
		if err != nil {
			t.Fatal(err)
		}
		chunk, ok := sub.Next(t.Context())
		if !ok {
			t.Fatal("the subscription ended")
		}
		shown, next := read("snapshot", snap.GetText()), read("output", string(chunk))
		sub.Close()
		if next != shown+1 {
			t.Fatalf("the screen shows %d and the output goes on from %d", shown, next)
		}
	}
}

// A front-end that rests is kept what it can go on from, and past that is
// told to start over; its session is watched all the while, and its exit
// ends the rest.
func TestSubscriptionRests(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name   string
		chunks int // of a quarter of what is kept
		exits  bool
		behind bool
		next   int // bytes Next then has
	}{
		{name: "a little", chunks: 4, next: restPending},
		{name: "too much", chunks: 9, behind: true},
		{name: "a little, then the exit", chunks: 1, exits: true, next: restPending / 4},
		{name: "too much, then the exit", chunks: 9, exits: true, behind: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s, sub := newTestSubscription()
			paused, rested := make(chan bool, 1), make(chan bool, 1)
			paused <- true // said again, it goes on resting
			sub.mu.Lock()
			sub.resting = true // as Rest sets first, before any output here
			sub.mu.Unlock()
			go func() { rested <- sub.Rest(t.Context(), paused) }()
			for range c.chunks {
				if !sub.push(make([]byte, restPending/4)) {
					t.Fatal("a front-end at rest was dropped")
				}
			}
			if !s.Watched() {
				t.Fatal("a session with a front-end at rest is not watched")
			}
			select {
			case <-rested:
				t.Fatal("output ended the rest")
			case <-time.After(20 * time.Millisecond):
			}
			if c.exits {
				sub.closeLocked()
			} else {
				paused <- false
			}
			select {
			case behind := <-rested:
				if behind != c.behind {
					t.Fatalf("behind %v, want %v", behind, c.behind)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the rest did not end")
			}
			if c.behind {
				return
			}
			if got, ok := sub.Next(t.Context()); !ok || len(got) != c.next {
				t.Fatalf("Next has %d bytes, %v; want %d", len(got), ok, c.next)
			}
		})
	}
}
