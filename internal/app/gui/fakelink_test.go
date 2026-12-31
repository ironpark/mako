package gui

import (
	"bytes"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/app/gui/termview"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// fakeLink stands in for a daemon attachment: frames pushed into in are
// received, input and resizes are recorded.
type fakeLink struct {
	in chan *protocol.StreamEvent

	mu      sync.Mutex
	input   bytes.Buffer
	resizes [][4]uint16 // cols, rows, and a cell in pixels
	colors  []*protocol.TerminalColors
	pauses  []bool    // whether the output was to wait, each time it was said
	conn    *termConn // the terminal on it, whose sends typed waits for
}

// newTermConn starts a terminal on link, as dialTerm does on a daemon's.
func newTermConn(id string, link sessionLink, cols, rows uint16, wake func(), titleChanged ...func()) (*termConn, error) {
	conn, err := termview.New(id, link, cols, rows, wake, titleChanged...)
	if f, ok := link.(*fakeLink); ok && err == nil {
		f.mu.Lock()
		f.conn = conn
		f.mu.Unlock()
	}
	return conn, err
}

func newFakeLink() *fakeLink { return &fakeLink{in: make(chan *protocol.StreamEvent, 16)} }

func (f *fakeLink) Recv() (*protocol.StreamEvent, error) {
	ev, ok := <-f.in
	if !ok {
		return nil, io.EOF
	}
	return ev, nil
}

func (f *fakeLink) Input(p []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.input.Write(p)
	return nil
}

func (f *fakeLink) Resize(cols, rows, cellW, cellH uint16) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.resizes = append(f.resizes, [4]uint16{cols, rows, cellW, cellH})
	return nil
}

func (f *fakeLink) Colors(c *protocol.TerminalColors) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.colors = append(f.colors, c)
	return nil
}

func (f *fakeLink) PauseOutput(paused bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pauses = append(f.pauses, paused)
	return nil
}

func (f *fakeLink) Close() error { return nil }

func (f *fakeLink) typed() string {
	f.mu.Lock()
	conn := f.conn
	f.mu.Unlock()
	if conn != nil {
		conn.Flush() // its sends go on a goroutine of their own
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	s := f.input.String()
	f.input.Reset()
	return s
}

func (f *fakeLink) output(t *testing.T, s string) {
	t.Helper()
	f.in <- &protocol.StreamEvent{Kind: protocol.EventOutput, Data: []byte(s)}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
