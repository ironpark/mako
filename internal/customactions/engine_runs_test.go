package customactions

import (
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// A handler that never finishes is not kept for every event there is.
func TestEventRunsAreBounded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "actions.js")
	if err := os.WriteFile(path, []byte(`
let last;
mako.on("session.status", (ev) => new Promise((resolve) => { last = resolve; setTimeout(resolve, 3600000); }));
mako.action("sync", () => {});
mako.action("finish-last", () => { last(); });
`), 0o600); err != nil {
		t.Fatal(err)
	}
	e := New(Config{ScriptPath: path, StepTimeout: time.Minute, WatchInterval: time.Hour, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	t.Cleanup(e.Close)
	if err := e.Sync(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	run := func(action string) {
		t.Helper()
		if _, err := e.Run(t.Context(), &protocol.RunCustomAction{ActionId: action}); err != nil {
			t.Fatal(err)
		}
	}
	const over = 200
	for i := range maxEventRuns + over {
		e.Emit("session.status", LifecycleEvent{SessionID: "s"})
		if i%100 == 0 {
			run("sync") // before the queue fills, which drops events
		}
	}
	run("sync")
	count := func() (runs, timers int, oldest uint64) {
		g := e.gen
		g.runsMu.Lock()
		defer g.runsMu.Unlock()
		for _, r := range g.runs {
			if runs++; oldest == 0 || r.seq < oldest {
				oldest = r.seq
			}
		}
		g.uTimersMu.Lock()
		defer g.uTimersMu.Unlock()
		return runs, len(g.uTimers), oldest
	}
	runs, timers, oldest := count()
	if runs != maxEventRuns || timers != maxEventRuns {
		t.Fatalf("%d runs and %d timers are kept, want %d of each", runs, timers, maxEventRuns)
	}
	if oldest <= over {
		t.Fatalf("run %d is kept, one of the oldest", oldest)
	}
	// Those kept go on waiting, and finish.
	run("finish-last")
	run("sync")
	if runs, _, _ := count(); runs != maxEventRuns-1 {
		t.Fatalf("%d runs are kept after one finished, want %d", runs, maxEventRuns-1)
	}
}
