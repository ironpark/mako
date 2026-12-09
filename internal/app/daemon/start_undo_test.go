package daemon

import (
	"fmt"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/wire/protocol"
)

// A failed start, whatever was written of its session as it ran, and by
// whom, leaves the user's fields as the user last wrote them, though a
// history of writes came back to the value the start saved (A, B, A), and
// all else as it was before the start saved over it: what the start, or
// a shutdown capturing it as running, wrote is undone.
func FuzzUndoStart(f *testing.F) {
	// A rename before the start saved, then renames after it back to the
	// name it read: the last is kept.
	f.Add([]byte{0, 1}, []byte{0, 2, 0, 0})
	f.Add([]byte{}, []byte{4, 3, 5, 6, 1, 2})
	f.Add([]byte{2, 2}, []byte{6, 0, 4, 1})
	f.Fuzz(func(t *testing.T, before, after []byte) {
		const id = "s"
		read := savedSession{
			Info:    &protocol.SessionInfo{Id: id, Name: "name0", AutoTitle: "auto0", Title: "title0", State: protocol.StateStopped},
			Request: &protocol.OpenSession{Agent: "a"},
		}
		d := &Daemon{saved: map[string]savedSession{id: read}}
		lastName, lastAuto := read.Info.GetName(), read.Info.GetAutoTitle()
		write := func(op byte, published bool) {
			e := d.saved[id]
			e.Info = proto.CloneOf(e.Info)
			switch op % 7 {
			case 0, 1, 2: // the user renames it, among a few names
				e.Info.Name = fmt.Sprintf("name%d", op%3)
				lastName = e.Info.Name
			case 3: // the titling names it
				e.Info.AutoTitle = fmt.Sprintf("auto%d", op%2)
				lastAuto = e.Info.AutoTitle
			case 4: // a shutdown captures it as running
				e.WasRunning = true
			case 5: // the start's run is journaled
				if !published {
					return
				}
				e.RunID, e.CodexRunID, e.AgentPID = "run", "codex-run", 7
			case 6: // its program titles it
				if !published {
					return
				}
				e.Info.Title = "program title"
			}
			d.saved[id] = e
		}
		for _, op := range before {
			if op%7 != 4 { // nothing runs, to capture, before the start saves
				write(op, false)
			}
		}
		base := d.saved[id]
		base.Info = proto.CloneOf(base.Info)
		// The start saves what it read, as it starts it.
		entry := read
		entry.Info = proto.CloneOf(read.Info)
		entry.Info.State, entry.Info.Title = protocol.StateStarting, "title0"
		entry.TranscriptPath = "/started"
		d.sessionMu.Lock()
		unpublish := d.publishStartLocked(id, &entry)
		d.sessionMu.Unlock()
		for _, op := range after {
			write(op, true)
		}
		unpublish()

		got := d.saved[id]
		if got.Info.GetName() != lastName || got.Info.GetAutoTitle() != lastAuto {
			t.Fatalf("names %q, %q; want the user's last, %q, %q", got.Info.GetName(), got.Info.GetAutoTitle(), lastName, lastAuto)
		}
		want := base
		want.Info = proto.CloneOf(base.Info)
		want.Info.Name, want.Info.AutoTitle = lastName, lastAuto
		if !proto.Equal(got.Info, want.Info) {
			t.Fatalf("info %v, want %v", got.Info, want.Info)
		}
		if got.WasRunning != base.WasRunning || got.RunID != base.RunID || got.CodexRunID != base.CodexRunID || got.AgentPID != base.AgentPID ||
			got.TranscriptPath != base.TranscriptPath || got.Intent != base.Intent || got.StartID != "" {
			t.Fatalf("left %+v, want what was saved before the start, %+v", got, base)
		}
	})
}
