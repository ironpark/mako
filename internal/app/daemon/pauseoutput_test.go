//go:build unix

package daemon

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A front-end that shows none of another node's session has its output wait
// there, and catches up when it shows it: with what it missed, or with the
// screen as it is by then. What it types is taken all the while, and it is
// told of the session's end.
func TestOutputWaitsWhileNothingShowsIt(t *testing.T) {
	a := meshDaemon(t, "pause-a")
	b := meshDaemon(t, "pause-b", p2pAddr(a))
	letIn(t, b, a)
	letIn(t, a, b)
	// It prints as many lines as it is told, then says so; told 1, it only
	// says so, for its output to be one piece.
	s, err := session.Start(session.Spec{
		ID: "lines", NodeID: b.config().NodeID, Agent: "shell", Project: t.TempDir(), Cols: 80, Rows: 6,
		Command: []string{"sh", "-c", `stty -echo; echo ready; while read n; do [ "$n" = end ] && exit 3; [ "$n" = 1 ] && echo "did 1" && continue; i=0; while [ $i -lt $n ]; do echo "line $i of $n ........................................"; i=$((i+1)); done; echo "did $n"; done`},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	b.sessions.add(s)
	waitFor(t, "the other node", func() bool { return lists(t.Context(), dialDaemon(t, a), "lines") })
	att, err := dialDaemon(t, a).AttachStream(t.Context(), &protocol.Attach{NodeId: b.config().NodeID, SessionId: "lines", Replay: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { att.Close() })
	events := make(chan *protocol.StreamEvent, 4096)
	go func() {
		defer close(events)
		for {
			ev, err := att.Recv()
			if err != nil {
				return
			}
			events <- ev
		}
	}()
	// until reads up to the event done takes, and says how many snapshots
	// and bytes of output came.
	until := func(what string, done func(ev *protocol.StreamEvent, text string) bool) (snapshots, size int) {
		t.Helper()
		var text strings.Builder
		for timeout := time.After(20 * time.Second); ; {
			select {
			case ev, ok := <-events:
				if !ok {
					t.Fatalf("the stream ended before %s", what)
				}
				if ev.Kind == protocol.EventSnapshot {
					snapshots++
				}
				text.Write(ev.Data)
				if done(ev, text.String()) {
					return snapshots, text.Len()
				}
			case <-timeout:
				t.Fatalf("no %s after %d bytes", what, text.Len())
			}
		}
	}
	says := func(want string) func(*protocol.StreamEvent, string) bool {
		return func(_ *protocol.StreamEvent, text string) bool { return strings.Contains(text, want) }
	}
	screenSays := func(want string) {
		t.Helper()
		waitFor(t, want, func() bool {
			snap, err := s.Snapshot(false)
			return err == nil && strings.Contains(snap.GetText(), want)
		})
	}
	quiet := func() {
		t.Helper()
		select {
		case ev := <-events:
			t.Fatalf("output came to a front-end that shows none: %v, %d bytes", ev.Kind, len(ev.Data))
		case <-time.After(300 * time.Millisecond):
		}
	}
	pause := func(on bool) {
		t.Helper()
		if err := att.PauseOutput(on); err != nil {
			t.Fatal(err)
		}
	}
	print := func(n int) {
		t.Helper()
		if err := att.Input([]byte(fmt.Sprintf("%d\n", n))); err != nil {
			t.Fatal(err)
		}
	}
	until("the prompt", says("ready"))

	for _, c := range []struct{ lines, snapshots int }{{20, 0}, {20000, 1}} {
		did := fmt.Sprintf("did %d", c.lines)
		pause(true)
		// The daemon hears of it while it waits for output, so the next
		// piece still comes.
		print(1)
		until("the last piece", says("did 1"))
		print(c.lines)
		screenSays(did)
		quiet()
		pause(false)
		snapshots, size := until(did, says(did))
		if snapshots != c.snapshots {
			t.Fatalf("%d lines came with %d snapshots, want %d", c.lines, snapshots, c.snapshots)
		}
		t.Logf("%d lines: caught up with %d bytes", c.lines, size)
	}

	pause(true)
	print(1)
	until("the last piece", says("did 1"))
	if err := att.Input([]byte("end\n")); err != nil {
		t.Fatal(err)
	}
	until("the exit", func(ev *protocol.StreamEvent, _ string) bool {
		return ev.Kind == protocol.EventExited && ev.ExitCode == 3
	})
}
