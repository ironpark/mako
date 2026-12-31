package termview

import (
	"errors"
	"slices"
	"sync"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// outbox carries what a terminal tells its session, the user's input, the
// view's size and the window's colours, to the daemon on a goroutine of its
// own. A send is a write to a socket: a stream that stops taking writes, a
// node gone quiet with the buffers full, blocks it, and the UI goroutine
// that paints, types and resizes must never wait on one. Input goes in the
// order it was given; of sizes and of colours only the latest not yet sent
// goes, as an earlier one is moot by the time the stream takes it.
type outbox struct {
	link SessionLink
	// fail hears, on the writer, of the send that failed or the input
	// that overflowed: nothing more is sent after it.
	fail func(error)

	mu     sync.Mutex
	wake   sync.Cond // input, a size, colours or the end came; or a batch went
	input  [][]byte
	queued int // bytes in input
	size   *[4]uint16
	colors *protocol.TerminalColors
	paused *bool // whether the output is to wait
	// given counts what was handed in, done what of it went or was
	// superseded, for flush.
	given, done uint64
	err         error // why nothing more is taken: closed, failed or overflowed
}

// maxQueued is how many bytes of input may wait on a stream that does not
// take them. Past it the stream is taken for broken: the input is not
// dropped, which would lose keys from the middle of what was typed, but the
// terminal fails, as it would had the send failed.
const maxQueued = 4 << 20

var (
	errDetached = errors.New("terminal connection closed")
	errBacklog  = errors.New("the session does not take input")
)

// newOutbox starts sending to link.
func newOutbox(link SessionLink, fail func(error)) *outbox {
	o := &outbox{link: link, fail: fail}
	o.wake.L = &o.mu
	go o.run()
	return o
}

// sendInput queues p, which it copies, to go after the input before it.
func (o *outbox) sendInput(p []byte) error {
	if len(p) == 0 {
		return nil
	}
	o.mu.Lock()
	if err := o.err; err != nil {
		o.mu.Unlock()
		return err
	}
	// One piece larger than the bound, a long paste, still goes alone.
	if o.queued > 0 && o.queued+len(p) > maxQueued {
		o.stopLocked(errBacklog)
		o.mu.Unlock()
		o.fail(errBacklog)
		return errBacklog
	}
	o.input = append(o.input, slices.Clone(p))
	o.queued += len(p)
	o.givenLocked()
	o.mu.Unlock()
	return nil
}

// sendSize queues the session's size, in place of one not yet sent.
func (o *outbox) sendSize(cols, rows, cellW, cellH uint16) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.err != nil {
		return
	}
	o.size = &[4]uint16{cols, rows, cellW, cellH}
	o.givenLocked()
}

// sendColors queues the window's colours, in place of those not yet sent.
func (o *outbox) sendColors(c *protocol.TerminalColors) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.err != nil {
		return
	}
	o.colors = c
	o.givenLocked()
}

// sendPaused queues whether the session's output is to wait, in place of
// what was not yet sent.
func (o *outbox) sendPaused(paused bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.err != nil {
		return
	}
	o.paused = &paused
	o.givenLocked()
}

func (o *outbox) givenLocked() {
	o.given++
	o.wake.Broadcast()
}

// flush waits until all that was handed in before it has gone to the link,
// or will not: the outbox closed or failed.
func (o *outbox) flush() {
	o.mu.Lock()
	defer o.mu.Unlock()
	for target := o.given; o.done < target && o.err == nil; {
		o.wake.Wait()
	}
}

// close sends nothing more and lets go of what waits. A send under way is
// left to return, as closing the link makes it; close never waits on it.
func (o *outbox) close() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.stopLocked(errDetached)
}

func (o *outbox) stopLocked(err error) {
	if o.err != nil {
		return
	}
	o.err = err
	o.input, o.queued, o.size, o.colors, o.paused = nil, 0, nil, nil, nil
	o.wake.Broadcast()
}

// run sends what is queued, a batch at a time, until the outbox stops: the
// colours, the size, then the input in order, so the program reads what was
// typed at the size it was typed at.
func (o *outbox) run() {
	o.mu.Lock()
	defer o.mu.Unlock()
	for {
		for o.err == nil && o.done == o.given {
			o.wake.Wait()
		}
		if o.err != nil {
			return
		}
		colors, size, paused, input, upto := o.colors, o.size, o.paused, o.input, o.given
		o.colors, o.size, o.paused, o.input, o.queued = nil, nil, nil, nil, 0
		o.mu.Unlock()
		err := o.send(colors, size, paused, input)
		o.mu.Lock()
		o.done = upto
		if err != nil && o.err == nil {
			o.stopLocked(err)
			o.mu.Unlock()
			o.fail(err)
			o.mu.Lock()
		}
		o.wake.Broadcast()
	}
}

func (o *outbox) send(colors *protocol.TerminalColors, size *[4]uint16, paused *bool, input [][]byte) error {
	if colors != nil {
		// Colours the session's terminal cannot take are not the stream's
		// fault: it answers with the ones it had.
		_ = o.link.Colors(colors)
	}
	if size != nil {
		_ = o.link.Resize(size[0], size[1], size[2], size[3])
	}
	if paused != nil {
		_ = o.link.PauseOutput(*paused)
	}
	for _, p := range input {
		if err := o.link.Input(p); err != nil {
			return err
		}
	}
	return nil
}
