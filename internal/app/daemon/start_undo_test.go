package daemon

import (
	"fmt"
	"reflect"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// sameEntry says whether a and b are the same entry, field for field.
func sameEntry(a, b savedSession) bool {
	if !proto.Equal(a.Info, b.Info) || !proto.Equal(a.Request, b.Request) {
		return false
	}
	a.Info, a.Request, b.Info, b.Request = nil, nil, nil, nil
	return reflect.DeepEqual(a.clone(), b.clone())
}

// A start saves only its own fields (startFields) of a session saved, and
// a failed start gives back only them, as they were before it, whatever
// was written of its session as it ran, and by whom: every other field is
// as its writer wrote it last (a user's rename, though back to the name
// the start read, a promotion's, a checkpoint), and what a writer the
// start's own fields are also another's refuses (an agent home's
// migration, a shutdown's capture of a start under way) was not written.
func FuzzUndoStart(f *testing.F) {
	f.Add([]byte{0, 1}, []byte{0, 2, 0, 0})
	f.Add([]byte{}, []byte{4, 3, 5, 6, 1, 2})
	f.Add([]byte{2, 2}, []byte{6, 0, 4, 1})
	f.Add([]byte{7, 9, 4}, []byte{7, 8, 9, 4, 5})
	f.Add([]byte{8, 0}, []byte{9, 7, 9, 3})
	// A run of the session, registered, as a shutdown would capture.
	s, err := session.StartHeadless(session.Spec{ID: "s", NodeID: "node", Agent: "a"})
	if err != nil {
		f.Fatal(err)
	}
	f.Cleanup(func() { _ = s.Close() })
	f.Fuzz(func(t *testing.T, before, after []byte) {
		const id = "s"
		read := savedSession{
			Info:    &protocol.SessionInfo{Id: id, Name: "name0", AutoTitle: "auto0", Title: "title0", Project: "/p", Agent: "a", State: protocol.StateStopped},
			Request: &protocol.OpenSession{Agent: "a", Project: "/p"},
			// Of the agent's home before any migration.
			TranscriptPath: "/home/a/conv.jsonl",
		}
		d := &Daemon{saved: map[string]savedSession{id: read}, sessions: newRegistry()}
		d.sessions.add(s)
		write := func(op byte) {
			e := d.saved[id]
			e.Info = proto.CloneOf(e.Info)
			switch op % 10 {
			case 0, 1, 2: // the user renames it, among a few names
				e.Info.Name = fmt.Sprintf("name%d", op%3)
			case 3: // the titling names it
				e.Info.AutoTitle = fmt.Sprintf("auto%d", op%2)
			case 4: // a shutdown captures it as running
				d.applyShutdownCapture(config.Restore{}, []shutdownCapture{{s: s}})
				return
			case 5: // a run of the start's is journaled
				if e.StartID == "" {
					return
				}
				e.RunID, e.CodexRunID, e.AgentPID = "run", "codex-run", 7
			case 6: // its program titles it
				e.Info.Title = fmt.Sprintf("title%d", op%4)
			case 7: // a promotion moves it to a worktree
				e.Info.Project = fmt.Sprintf("/p/wt%d", op%3)
				e.Info.Worktree = &protocol.Worktree{Path: e.Info.Project}
				e.PendingPromotion = &pendingPromotion{WorktreePath: e.Info.Project, Phase: "persisted"}
			case 8: // its agent's home is migrated, its sessions' transcripts moved
				d.sessionMu.Lock()
				store := &homeMigrateStore{d: d}
				if store.RunningCount("a") == 0 {
					store.SetTranscriptPath(id, fmt.Sprintf("/isolated/a/conv%d.jsonl", op%3))
				}
				d.sessionMu.Unlock()
				return
			case 9: // a turn of its earlier run completes
				e.TurnCheckpoint = &savedTurnCheckpoint{Commit: fmt.Sprintf("turn%d", op%5)}
			}
			d.saved[id] = e
		}
		for _, op := range before {
			write(op)
		}
		// The start claims the session, then saves what it read, as it
		// starts it: of another agent, in a sandbox, of a switch's segment.
		d.starting = map[string]chan struct{}{id: make(chan struct{})}
		base := d.saved[id].clone()
		entry := read.clone()
		entry.Info.State, entry.Info.Agent, entry.Info.ConversationId = protocol.StateStarting, "b", "conv-b"
		entry.Request = &protocol.OpenSession{Agent: "b", Project: "/p"}
		entry.Sandbox, entry.TranscriptPath, entry.PendingHandoff = "workspace", "/home/b/conv-b.jsonl", "handoff"
		entry.Segments = []transcriptSegment{{Agent: "a", ConversationID: "conv-a"}}
		// Its own fields, but the restore state, which it has none of yet.
		want := startFieldsOf(entry)
		want.restore = startFieldsOf(base).restore
		d.sessionMu.Lock()
		unpublish := d.publishStartLocked(id, &entry)
		d.sessionMu.Unlock()
		published := d.saved[id].clone()
		if !sameEntry(startFieldsOf(base).onto(published), base) {
			t.Fatalf("the start saved %+v over %+v, more than its own fields", published, base)
		}
		want.startID, want.intent = published.StartID, "starting"
		if got := startFieldsOf(published); !reflect.DeepEqual(got, want) || got.startID == "" {
			t.Fatalf("the start saved %+v, not its own fields, %+v", got, want)
		}
		for _, op := range after {
			write(op)
		}
		last := d.saved[id].clone()
		unpublish()
		delete(d.starting, id)

		got := d.saved[id]
		if !reflect.DeepEqual(startFieldsOf(got), startFieldsOf(base)) {
			t.Fatalf("undone to %+v, want the start's fields as they were before it, %+v", startFieldsOf(got), startFieldsOf(base))
		}
		if !sameEntry(startFieldsOf(last).onto(got), last) {
			t.Fatalf("the undo left %+v of %+v: it changed more than the start's fields", got, last)
		}
	})
}
