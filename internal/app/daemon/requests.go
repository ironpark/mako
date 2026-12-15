package daemon

import (
	"context"
	"sync"

	"github.com/ironpark/mako/internal/wire/transport"
)

// requestStreams holds the request streams being served: from front-ends on
// the socket, from AHP clients and from peers. Run closes them and waits for
// their handlers before it detaches sessions, so that a session a request
// opens while the daemon stops is one the daemon still holds, and none runs
// on once Run has returned.
type requestStreams struct {
	mu         sync.Mutex
	closed     bool
	stopping   bool
	streams    map[*transport.Stream]struct{}
	dispatched map[*transport.Stream]int
	wg         sync.WaitGroup
}

// serve serves stream until it ends, and closes it. Once the set is closed,
// it closes stream without serving it.
func (r *requestStreams) serve(stream *transport.Stream, serve func(*transport.Stream)) {
	defer stream.Close()
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	if r.streams == nil {
		r.streams = map[*transport.Stream]struct{}{}
	}
	r.streams[stream] = struct{}{}
	r.wg.Add(1)
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.streams, stream)
		delete(r.dispatched, stream)
		r.mu.Unlock()
		r.wg.Done()
	}()
	serve(stream)
}

// beginDispatch records an in-flight client request on stream unless the daemon
// has already committed to shutting down. Internal AHP bridge polling streams
// (trackClient == false) are still gated by stopping/closed without inflating
// the external client stream count.
func (r *requestStreams) beginDispatch(stream *transport.Stream, trackClient bool) (func(), bool) {
	r.mu.Lock()
	if r.closed || r.stopping {
		r.mu.Unlock()
		return nil, false
	}
	if trackClient && stream != nil {
		if r.dispatched == nil {
			r.dispatched = map[*transport.Stream]int{}
		}
		r.dispatched[stream]++
	}
	r.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			if !trackClient || stream == nil {
				return
			}
			r.mu.Lock()
			if n := r.dispatched[stream]; n <= 1 {
				delete(r.dispatched, stream)
			} else {
				r.dispatched[stream] = n - 1
			}
			r.mu.Unlock()
		})
	}, true
}

// dispatchedClientsLocked returns the number of streams actively serving a
// client request other than exclude. Caller must hold r.mu.
func (r *requestStreams) dispatchedClientsLocked(exclude *transport.Stream) int {
	n := 0
	for s, count := range r.dispatched {
		if count > 0 && s != exclude {
			n++
		}
	}
	return n
}

// closeAndWait refuses streams from now on, closes those being served, and
// waits for their handlers to return.
func (r *requestStreams) closeAndWait() {
	r.mu.Lock()
	r.closed = true
	for stream := range r.streams {
		_ = stream.Close()
	}
	r.mu.Unlock()
	r.wg.Wait()
}

// serveRequests serves stream's requests as one of d's request streams.
func (d *Daemon) serveRequests(ctx context.Context, stream *transport.Stream, fromPeer bool, what string) {
	d.requests.serve(stream, func(stream *transport.Stream) {
		if err := d.serveStream(ctx, stream, fromPeer); err != nil && !isClosed(err) {
			d.log.Debug(what+" ended", "err", err)
		}
	})
}
