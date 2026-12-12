package main

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/ironpark/ggfx"
)

// The OS keeps a pool of GPU memory for a process, some 270 MB on an
// M5 Ultra, from its first submission to the GPU until it has submitted
// nothing for about two seconds: a window that draws now and then, a
// spinner's turn or a caret's blink, keeps it the whole time. gpuQuiet
// tells how much of a minute the window gave the pool back.

// gpuQuietAfter is how long without a submission the pool takes to go.
const gpuQuietAfter = 2 * time.Second

// gpuQuietEvery is how often the driver's count of submissions is read.
const gpuQuietEvery = 200 * time.Millisecond

// gpuQuiet counts submissions and the time between them long enough for
// the pool to go.
type gpuQuiet struct {
	mu        sync.Mutex
	count     int64     // the driver's count when last read
	last      time.Time // when the count last moved, or the watch began
	since     time.Time // when the stretch now told began
	commits   int64     // submissions in the stretch
	quiet     time.Duration
	longest   time.Duration
	quietFrom time.Time // where quiet was counted up to
}

// note takes the driver's count at now.
func (q *gpuQuiet) note(now time.Time, count int64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.since.IsZero() {
		q.since, q.last, q.quietFrom, q.count = now, now, now, count
		return
	}
	if count != q.count {
		q.commits += count - q.count
		q.count = count
		q.last = now
		q.quietFrom = now
		return
	}
	// The time past gpuQuietAfter since the last submission is time the
	// pool was gone, counted once.
	gone := q.last.Add(gpuQuietAfter)
	if now.After(gone) {
		from := q.quietFrom
		if from.Before(gone) {
			from = gone
		}
		q.quiet += now.Sub(from)
		q.quietFrom = now
		q.longest = max(q.longest, now.Sub(q.last))
	}
}

// take returns the stretch since the last take: the submissions in it,
// how long the pool was gone, the longest time without a submission, and
// how long the stretch was; and starts the next.
func (q *gpuQuiet) take(now time.Time) (commits int64, quiet, longest, span time.Duration) {
	q.mu.Lock()
	defer q.mu.Unlock()
	commits, quiet, longest, span = q.commits, q.quiet, q.longest, now.Sub(q.since)
	q.commits, q.quiet, q.longest, q.since = 0, 0, 0, now
	return
}

// watch reads the driver's count until ctx is done.
func (q *gpuQuiet) watch(ctx context.Context) {
	t := time.NewTicker(gpuQuietEvery)
	defer t.Stop()
	var gpu ggfx.DebugInfo
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			ggfx.ReadDebugInfo(&gpu)
			if gpu.Driver.Reported {
				q.note(now, gpu.Driver.CommandBuffers)
			}
		}
	}
}

// gpuLine tells what the GPU driver keeps for the window, and how much of
// the stretch it submitted nothing long enough for the OS's pool to go:
// the submissions it made, and the frames whose uploads waited for one
// that draws rather than go alone.
func gpuLine(d ggfx.DriverMemory, commits, deferred int64, quiet, longest, span time.Duration) string {
	if !d.Reported {
		return ""
	}
	share := 0.0
	if span > 0 {
		share = 100 * quiet.Seconds() / span.Seconds()
	}
	return fmt.Sprintf("device %.1f MB; images %.1f MB in %d, released %.1f MB; buffers pooled %.1f MB in %d, in flight %.1f MB in %d (%d submissions); upload %.1f MB, readback %.1f MB; %d committed, %d uploads deferred, quiet %.0fs of %.0fs (%.0f%%), longest %.1fs",
		mb(uint64(d.DeviceAllocatedBytes)), mb(uint64(d.ImageBytes)), d.Images, mb(uint64(d.ReleasedImageBytes)),
		mb(uint64(d.PooledBufferBytes)), d.PooledBuffers, mb(uint64(d.InFlightBufferBytes)), d.InFlightBuffers, d.InFlightSubmissions,
		mb(uint64(d.UploadArenaBytes)), mb(uint64(d.ReadbackBufferBytes)),
		commits, deferred, quiet.Seconds(), span.Seconds(), share, longest.Seconds())
}
