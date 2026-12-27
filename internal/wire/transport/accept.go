package transport

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"time"
)

const (
	// acceptWait and acceptWaitMax are how long AcceptLoop waits after an
	// accept that failed: doubled with each in a row.
	acceptWait    = 5 * time.Millisecond
	acceptWaitMax = time.Second
	// acceptLogEvery is how often it says that accepts fail.
	acceptLogEvery = 10 * time.Second
)

// AcceptLoop hands each connection made to ln to handle, one after another,
// until ln is closed. Another error of an accept passes, as being out of
// file descriptors does: the loop waits a moment and accepts again, unless
// ctx has ended. Closing ln as ctx ends is up to the caller.
func AcceptLoop(ctx context.Context, ln net.Listener, log *slog.Logger, handle func(net.Conn)) {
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
		if logged.IsZero() || time.Since(logged) >= acceptLogEvery {
			log.Warn("accept failed; trying again", "addr", ln.Addr(), "failed", failed, "err", err)
			logged, failed = time.Now(), 0
		}
		wait = min(max(2*wait, acceptWait), acceptWaitMax)
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}
