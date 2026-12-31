package termview

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/gostty/input"

	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// stalledLink is a session stream that takes no writes until let go: each
// send blocks on gate, as one to a node whose socket buffers are full.
type stalledLink struct {
	in   chan *protocol.StreamEvent
	gate chan struct{}

	mu      sync.Mutex
	input   bytes.Buffer
	sends   int // calls to Input
	resizes [][4]uint16
	colors  []*protocol.TerminalColors
	entered chan struct{} // a send began; buffered
	closed  chan struct{}
	once    sync.Once
}

func newStalledLink() *stalledLink {
	return &stalledLink{
		in: make(chan *protocol.StreamEvent, 16), gate: make(chan struct{}),
		entered: make(chan struct{}, 64), closed: make(chan struct{}),
	}
}

func (s *stalledLink) Recv() (*protocol.StreamEvent, error) {
	select {
	case ev := <-s.in:
		return ev, nil
	case <-s.closed:
		return nil, io.EOF
	}
}

// wait blocks a send until the gate opens or the link closes.
func (s *stalledLink) wait() error {
	select {
	case s.entered <- struct{}{}:
	default:
	}
	select {
	case <-s.gate:
		return nil
	case <-s.closed:
		return errors.New("closed")
	}
}

func (s *stalledLink) Input(p []byte) error {
	if err := s.wait(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.input.Write(p)
	s.sends++
	return nil
}

func (s *stalledLink) Resize(cols, rows, cellW, cellH uint16) error {
	if err := s.wait(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.resizes = append(s.resizes, [4]uint16{cols, rows, cellW, cellH})
	return nil
}

func (s *stalledLink) Colors(c *protocol.TerminalColors) error {
	if err := s.wait(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.colors = append(s.colors, c)
	return nil
}

func (s *stalledLink) PauseOutput(bool) error { return s.wait() }

func (s *stalledLink) Close() error {
	s.once.Do(func() { close(s.closed) })
	return nil
}

// within fails the test unless fn returns before d.
func within(t *testing.T, d time.Duration, what string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); fn() }()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s blocked on a stalled stream", what)
	}
}

// A stream that takes no writes never holds up the UI goroutine's typing,
// resizing or painting: what it would send is queued, the input in the
// order typed, and of the sizes and colours only the last goes once the
// stream takes writes again.
func TestTermSendsNeverWaitOnAStalledStream(t *testing.T) {
	link := newStalledLink()
	conn, err := New("s1", link, 80, 24, func() {})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()

	// The first send takes the writer and stalls in the stream.
	if err := conn.Send([]byte("a")); err != nil {
		t.Fatal(err)
	}
	<-link.entered

	within(t, time.Second, "typing, resizing and recolouring", func() {
		for i := range 200 {
			if err := conn.Send(fmt.Appendf(nil, "<%d>", i)); err != nil {
				t.Errorf("send %d: %v", i, err)
			}
			if err := conn.key(input.KeyEvent{Action: input.KeyActionPress, Key: input.KeyEnter}, ""); err != nil {
				t.Errorf("key %d: %v", i, err)
			}
			conn.out.sendSize(uint16(40+i), 20, 8, 16)
			conn.configure(termOptionsFor(defaultStyle(), []skin.Palette{skin.Light, skin.Dark}[i%2]))
		}
		conn.out.sendSize(100, 30, 9, 18)
	})

	close(link.gate) // the stream takes writes again
	conn.Flush()

	var want bytes.Buffer
	want.WriteString("a")
	for i := range 200 {
		fmt.Fprintf(&want, "<%d>\r", i)
	}
	link.mu.Lock()
	defer link.mu.Unlock()
	if got := link.input.String(); got != want.String() {
		t.Fatalf("input arrived as %q\nwant %q", got, want.String())
	}
	// The colours and size queued behind the first input went once each,
	// the last given of them.
	if len(link.resizes) != 1 || link.resizes[0] != [4]uint16{100, 30, 9, 18} {
		t.Fatalf("sizes sent %v, want the last alone", link.resizes)
	}
	if len(link.colors) != 1 {
		t.Fatalf("colours sent %d times, want once", len(link.colors))
	}
}

// Closing a terminal whose stream is stalled returns at once, lets go of
// what waits, and sends nothing more.
func TestTermCloseDoesNotWaitOnAStalledStream(t *testing.T) {
	link := newStalledLink()
	conn, err := New("s1", link, 80, 24, func() {})
	if err != nil {
		t.Fatal(err)
	}
	if err := conn.Send([]byte("a")); err != nil {
		t.Fatal(err)
	}
	<-link.entered
	_ = conn.Send([]byte("b"))
	within(t, time.Second, "close", conn.Close)
	within(t, time.Second, "flush after close", conn.Flush)
	if err := conn.Send([]byte("c")); !errors.Is(err, errDetached) {
		t.Fatalf("send after close: %v, want %v", err, errDetached)
	}
	link.mu.Lock()
	defer link.mu.Unlock()
	if link.sends != 0 {
		t.Fatalf("%d sends went after close", link.sends)
	}
}

// Input piling up past maxQueued on a stream that takes none fails the
// terminal, as a failed send does, rather than dropping keys or growing
// without end.
func TestTermInputBacklogFailsTheTerminal(t *testing.T) {
	link := newStalledLink()
	conn, err := New("s1", link, 80, 24, func() {})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.Send([]byte("a")); err != nil {
		t.Fatal(err)
	}
	<-link.entered
	chunk := bytes.Repeat([]byte("x"), 64<<10)
	var sendErr error
	within(t, time.Second, "a backlog", func() {
		for range maxQueued/len(chunk) + 2 {
			if sendErr = conn.Send(chunk); sendErr != nil {
				return
			}
		}
	})
	if !errors.Is(sendErr, errBacklog) {
		t.Fatalf("send past the bound: %v, want %v", sendErr, errBacklog)
	}
	if !conn.Failed() {
		t.Fatal("the terminal did not fail")
	}
}

// A send the stream refuses fails the terminal, which shows it broke off.
func TestTermFailedSendFailsTheTerminal(t *testing.T) {
	link := newFakeLink()
	conn, err := New("s1", refusingLink{link}, 80, 24, func() {})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	defer close(link.in)
	if err := conn.Send([]byte("a")); err != nil {
		t.Fatalf("send: %v, want it queued", err)
	}
	conn.Flush()
	if !conn.Failed() {
		t.Fatal("the terminal did not fail")
	}
	if err := conn.Send([]byte("b")); err == nil {
		t.Fatal("a send after the failure was taken")
	}
}

type refusingLink struct{ *fakeLink }

func (refusingLink) Input([]byte) error { return errors.New("broken pipe") }

// A stream whose reader found it broken refuses input at once, so what was
// meant for it can go another way, as the chat's sending does.
func TestTermBrokenStreamRefusesInputAtOnce(t *testing.T) {
	link := newFakeLink()
	conn, err := New("s1", link, 80, 24, func() {})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	close(link.in) // the stream ends
	waitFor(t, conn.Failed)
	if err := conn.SendText("hello"); err == nil {
		t.Fatal("a broken stream took the text")
	}
}
