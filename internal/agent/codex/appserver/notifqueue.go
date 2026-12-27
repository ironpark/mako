package appserver

import (
	"strings"
	"sync"
)

const (
	// notifPreviewLimit is how many bytes may wait before live previews stop
	// joining the queue: a consumer that far behind shows the finished item
	// soon enough.
	notifPreviewLimit = 4 << 20
	// notifQueueLimit is how many bytes may wait before the read loop does. The
	// consumer may itself be waiting for a reply behind them, but no call of
	// its waits without a deadline.
	notifQueueLimit = 32 << 20
	// notifOverhead is what one costs besides its params.
	notifOverhead = 64
)

// notifQueue holds the notifications a consumer has yet to take, in order.
// Turns and items end and approvals settle through them, so none is dropped
// but those that only preview what a later one says in full.
type notifQueue struct {
	previewLimit, limit int

	mu      sync.Mutex
	changed sync.Cond
	items   []Notification
	size    int
	ended   bool // no more come; what is here is still handed out
	closed  bool // nobody takes the rest
}

func newNotifQueue(previewLimit, limit int) *notifQueue {
	q := &notifQueue{previewLimit: previewLimit, limit: limit}
	q.changed.L = &q.mu
	return q
}

// isPreview reports whether a notification carries a piece of something that
// a later one, or the thread's log, gives whole.
func isPreview(method string) bool {
	return strings.HasSuffix(method, "/delta") || strings.HasSuffix(method, "Delta") ||
		method == "turn/diff/updated"
}

// push queues n, waiting while the queue is full. A preview is dropped sooner
// than that.
func (q *notifQueue) push(n Notification) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.size >= q.previewLimit && isPreview(n.Method) {
		return
	}
	for q.size >= q.limit && !q.closed {
		q.changed.Wait()
	}
	if q.closed {
		return
	}
	q.items = append(q.items, n)
	q.size += len(n.Params) + notifOverhead
	q.changed.Broadcast()
}

// pop takes the oldest notification, waiting for one; ok is false when there
// are to be no more.
func (q *notifQueue) pop() (n Notification, ok bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for len(q.items) == 0 && !q.ended && !q.closed {
		q.changed.Wait()
	}
	if len(q.items) == 0 || q.closed {
		return Notification{}, false
	}
	n = q.items[0]
	q.items[0] = Notification{}
	q.items = q.items[1:]
	q.size -= len(n.Params) + notifOverhead
	q.changed.Broadcast()
	return n, true
}

// end says that no more come.
func (q *notifQueue) end() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.ended = true
	q.changed.Broadcast()
}

// close gives up what is left and releases both sides.
func (q *notifQueue) close() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.closed = true
	q.items = nil
	q.changed.Broadcast()
}
