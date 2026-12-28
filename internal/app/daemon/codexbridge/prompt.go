package codexbridge

import (
	"context"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/agent/codex/appserver"
	"github.com/ironpark/mako/internal/app/daemon/bridgehost"
)

// beginWait is how long a thread may idle with a prompt it was given before
// that counts as stuck. A turn begins within a second.
const beginWait = 5 * time.Second

// begunWait waits for a turn to begin with a message.
type begunWait struct {
	text string
	done chan struct{}
}

// beganWithLocked notes that a turn took item, the user's message.
func (b *Bridge) beganWithLocked(item appserver.ThreadItem) {
	var text strings.Builder
	for _, part := range item.Content {
		text.WriteString(part.Text)
	}
	for id, w := range b.begun {
		if item.ClientID == id || item.ClientID == "" && text.String() == w.text {
			close(w.done)
			delete(b.begun, id)
		}
	}
}

// DeliverPrompt gives text to the thread and reports whether a turn began with
// it, once one has. Left in the queue of an idle thread it is taken out of that
// again and starts a turn, once: Codex says whether it was still in it, so no
// two turns get it. If a turn was interrupted meanwhile it stays there, as Codex
// is to be at rest then.
func (b *Bridge) DeliverPrompt(ctx context.Context, text string) (began bool, st bridgehost.DeliveryStatus, err error) {
	if ctx == nil {
		ctx = b.ctx
	}
	id, w := bridgehost.NewUUID(), &begunWait{text: text, done: make(chan struct{})}
	b.mu.Lock()
	b.begun[id] = w
	interrupts := b.interrupts
	b.mu.Unlock()
	defer func() {
		b.mu.Lock()
		delete(b.begun, id)
		b.mu.Unlock()
	}()

	queued, st, err := b.deliver(ctx, text, id)
	if st != bridgehost.DeliveryAccepted && st != bridgehost.DeliveryUncertain {
		return false, st, err
	}
	if b.awaitBegun(ctx, w, interrupts) {
		return true, bridgehost.DeliveryAccepted, nil
	}
	b.mu.Lock()
	client, tid, stopped := b.client, b.tid, b.interrupts != interrupts
	b.mu.Unlock()
	if queued == "" || stopped || client == nil || ctx.Err() != nil {
		return false, st, err
	}
	tctx, cancel := context.WithTimeout(ctx, codexRPCTimeout)
	defer cancel()
	switch waited, err := client.ThreadQueueDelete(tctx, tid, queued); {
	case err != nil:
		return false, st, err
	case !waited: // a turn took it, though the bridge did not hear so
		return true, st, nil
	}
	b.mu.Lock()
	b.holdQueueLocked()
	b.mu.Unlock()
	if _, st, err = b.deliver(ctx, text, id); st != bridgehost.DeliveryAccepted && st != bridgehost.DeliveryUncertain {
		return false, st, err
	}
	return b.awaitBegun(ctx, w, interrupts), st, err
}

// awaitBegun waits until a turn began with the message of w, and reports false
// once the thread has idled for beginWait without, or a turn was interrupted
// since there had been interrupts of them.
func (b *Bridge) awaitBegun(ctx context.Context, w *begunWait, interrupts int) bool {
	tick := time.NewTicker(beginWait / 50)
	defer tick.Stop()
	for idle := time.Now(); time.Since(idle) < beginWait; {
		select {
		case <-w.done:
			return true
		case <-ctx.Done():
			return false
		case <-b.ctx.Done():
			return false
		case <-tick.C:
		}
		b.mu.Lock()
		stopped, busy := b.interrupts != interrupts, b.turnActive || b.aborting != nil
		b.mu.Unlock()
		if stopped {
			return false
		}
		if busy {
			idle = time.Now()
		}
	}
	return false
}
