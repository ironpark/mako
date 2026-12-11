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
	mu      sync.Mutex
	closed  bool
	streams map[*transport.Stream]struct{}
	wg      sync.WaitGroup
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
		r.mu.Unlock()
		r.wg.Done()
	}()
	serve(stream)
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
