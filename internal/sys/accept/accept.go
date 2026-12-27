// Package accept takes the connections made to a listener of the system's.
package accept

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"time"
)

const (
	// firstWait and maxWait are how long Loop waits after an
	// accept that failed: doubled with each in a row.
	firstWait = 5 * time.Millisecond
	maxWait   = time.Second
	// logEvery is how often it says that accepts fail.
	logEvery = 10 * time.Second
)

// Loop hands each connection made to ln to handle, one after another,
// until ln is closed. Another error of an accept passes, as being out of
// file descriptors does: the loop waits a moment and accepts again, unless
// ctx has ended. Closing ln as ctx ends is up to the caller.
func Loop(ctx context.Context, ln net.Listener, log *slog.Logger, handle func(net.Conn)) {
	var (
		wait   time.Duration
		failed int // since it was last logged
		logged time.Time
	)
	for {
		conn, err := ln.Accept()
		if err == nil {
			wait = 0
			handle(conn)
			continue
		}
		if errors.Is(err, net.ErrClosed) || ctx.Err() != nil {
			return
		}
		failed++
		if logged.IsZero() || time.Since(logged) >= logEvery {
			log.Warn("accept failed; trying again", "addr", ln.Addr(), "failed", failed, "err", err)
			logged, failed = time.Now(), 0
		}
		wait = min(max(2*wait, firstWait), maxWait)
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}
