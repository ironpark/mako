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

// entryView is what the fuzzed writers write of a saved entry, read field
// by field, apart from the code under test (startFields, promotionFields):
// the oracle FuzzUndoStart holds each write to.
type entryView struct {
	// The user's, its program's, the titling's.
	name, autoTitle, title string
	// A promotion's, of the folder it runs in and its record.
	project, worktree, pending string
	// A start's, but for the transcript's path, which a migration also
	// writes, and the launch a promotion also moves.
	agent, state, conversationID, transcriptPath string
	reqAgent, reqProject, sandbox, handoff       string
	segments                                     int
	pinnedRepo, pinnedRemote                     string
	forceFresh, headless                         bool
	agentProtocol                                string
	startIDSet                                   bool
	intent, runID, codexRunID                    string
	pid                                          int
	wasRunning                                   bool
	// Its turns'.
	checkpoint string
}

func viewOf(e savedSession) entryView {
	deref := func(p *string) string {
		if p == nil {
			return "<nil>"
		}
		return *p
	}
	v := entryView{
		name: e.Info.GetName(), autoTitle: e.Info.GetAutoTitle(), title: e.Info.GetTitle(),
		project: e.Info.GetProject(), worktree: e.Info.GetWorktree().GetPath(),
		agent: e.Info.GetAgent(), state: e.Info.GetState(), conversationID: e.Info.GetConversationId(),
		transcriptPath: e.TranscriptPath,
		reqAgent:       e.Request.GetAgent(), reqProject: e.Request.GetProject(),
		sandbox: e.Sandbox, handoff: e.PendingHandoff, segments: len(e.Segments),
		pinnedRepo: deref(e.PinnedRepo), pinnedRemote: deref(e.PinnedRemote),
		forceFresh: e.ForceFresh, headless: e.Info.GetHeadless(), agentProtocol: e.Info.GetAgentProtocol(),
		startIDSet: e.StartID != "",
		intent:     e.Intent, runID: e.RunID, codexRunID: e.CodexRunID, pid: e.AgentPID,
		wasRunning: e.WasRunning,
	}
	if e.TurnCheckpoint != nil {
		v.checkpoint = e.TurnCheckpoint.Commit
	}
	if e.PendingPromotion != nil {
		v.pending = e.PendingPromotion.WorktreePath
	}
	return v
}

// ofStart is m with the fields a start owns as they are in s, all others
// as they are in m.
func (m entryView) ofStart(s entryView) entryView {
	m.agent, m.state, m.conversationID, m.transcriptPath = s.agent, s.state, s.conversationID, s.transcriptPath
	m.reqAgent, m.reqProject, m.sandbox, m.handoff, m.segments = s.reqAgent, s.reqProject, s.sandbox, s.handoff, s.segments
	m.pinnedRepo, m.pinnedRemote = s.pinnedRepo, s.pinnedRemote
	m.forceFresh, m.headless, m.agentProtocol = s.forceFresh, s.headless, s.agentProtocol
	m.startIDSet, m.intent, m.runID, m.codexRunID, m.pid = s.startIDSet, s.intent, s.runID, s.codexRunID, s.pid
	m.wasRunning = s.wasRunning
	return m
}

// ofPromotion is m with the fields a promotion moves as they are in p.
func (m entryView) ofPromotion(p entryView) entryView {
	m.project, m.worktree, m.pending = p.project, p.worktree, p.pending
	m.conversationID, m.transcriptPath = p.conversationID, p.transcriptPath
	m.reqProject, m.segments, m.handoff = p.reqProject, p.segments, p.handoff
	m.forceFresh, m.headless, m.agentProtocol = p.forceFresh, p.headless, p.agentProtocol
	return m
}

// A start saves only its own fields of a session saved, and a failed
// start gives back only them, as they were before it, whatever was written
// of its session as it ran, and by whom: every other field is as its
// writer wrote it last (a user's rename, though back to the name the start
// read, a promotion's, a checkpoint), and what a writer the start's own
// fields are also another's refuses (an agent home's migration, a
// shutdown's capture of a start under way) was not written. A promotion's
// undo, likewise, gives back only what it moved. The oracle is a model of
// the last writer of each field, kept apart from the code under test.
func FuzzUndoStart(f *testing.F) {
	f.Add([]byte{0, 1}, []byte{0, 2, 0, 0})
	f.Add([]byte{}, []byte{4, 3, 5, 6, 1, 2})
	f.Add([]byte{2, 2}, []byte{6, 0, 4, 1})
	f.Add([]byte{7, 9, 4}, []byte{7, 8, 9, 4, 5})
	f.Add([]byte{8, 0}, []byte{9, 7, 9, 3})
	f.Add([]byte{11, 8, 7, 0, 10}, []byte{11, 4, 8, 20, 10})
	f.Add([]byte{11, 4, 7, 1}, []byte{4, 11, 8, 21, 0})
	// A run of the session, as a shutdown would capture, registered as the
	// fuzzed ops have it.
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
		registered := true
		model := viewOf(read)
		starting := false
		// The promotions made, not undone, each with what it moved as it
		// was (for the code, and for the model), and those that wait for
		// the start under way to end (lockAfterStart).
		type promoted struct {
			unmoved promotionFields
			was     entryView
		}
		var promotions []promoted
		var waiting []byte
		check := func(when string) {
			t.Helper()
			if got := viewOf(d.saved[id]); got != model {
				t.Fatalf("%s: saved %+v, want %+v", when, got, model)
			}
		}
		write := func(op byte) {
			e := d.saved[id]
			e.Info = proto.CloneOf(e.Info)
			switch op % 12 {
			case 0, 1, 2: // the user renames it, among a few names
				e.Info.Name = fmt.Sprintf("name%d", op%3)
				model.name = e.Info.Name
			case 3: // the titling names it
				e.Info.AutoTitle = fmt.Sprintf("auto%d", op%2)
				model.autoTitle = e.Info.AutoTitle
			case 4: // a shutdown captures it as running: a run registered, committed
				d.applyShutdownCapture(config.Restore{}, []shutdownCapture{{s: s}})
				if registered && !starting {
					model.wasRunning = true
				}
				return
			case 5: // a run of the start's is journaled
				if !starting {
					return
				}
				e.RunID, e.CodexRunID, e.AgentPID = "run", "codex-run", 7
				model.runID, model.codexRunID, model.pid = "run", "codex-run", 7
			case 6: // its program titles it
				e.Info.Title = fmt.Sprintf("title%d", op%4)
				model.title = e.Info.Title
			case 7: // a promotion moves it to a worktree, with its launch there
				if starting {
					waiting = append(waiting, op)
					return
				}
				promotions = append(promotions, promoted{unmoved: promotionFieldsOf(e), was: model})
				wt := fmt.Sprintf("/p/wt%d", op%3)
				e.Info.Project, e.Info.Worktree = wt, &protocol.Worktree{Path: wt}
				e.PendingPromotion = &pendingPromotion{WorktreePath: wt, Phase: "persisted"}
				e.Info.ConversationId, e.TranscriptPath, e.ForceFresh = "", "", true
				e.Info.Headless, e.Info.AgentProtocol = true, "omp-rpc"
				e.Request = proto.CloneOf(e.Request)
				if e.Request == nil {
					e.Request = &protocol.OpenSession{}
				}
				e.Request.Project = wt
				e.Segments = append(e.Segments, transcriptSegment{Agent: "a", ConversationID: "promoted"})
				e.PendingHandoff = "moved"
				d.saved[id] = e
				model = model.ofPromotion(viewOf(e))
				return
			case 8: // an agent's home is migrated, its sessions' transcripts moved
				agent := []string{"a", "b"}[op/12%2]
				d.sessionMu.Lock()
				store := &homeMigrateStore{d: d}
				if store.RunningCount(agent) == 0 {
					for _, r := range store.SavedSessions(agent) {
						store.SetTranscriptPath(r.ID, fmt.Sprintf("/isolated/%s/conv%d.jsonl", agent, op%3))
					}
				}
				d.sessionMu.Unlock()
				// Refused of an agent a run of it is registered of, or
				// a start of it is under way of.
				if !(registered && agent == "a") && !(starting && model.agent == agent) && model.agent == agent {
					model.transcriptPath = fmt.Sprintf("/isolated/%s/conv%d.jsonl", agent, op%3)
				}
				return
			case 9: // a turn of its earlier run completes
				e.TurnCheckpoint = &savedTurnCheckpoint{Commit: fmt.Sprintf("turn%d", op%5)}
				model.checkpoint = e.TurnCheckpoint.Commit
			case 10: // the last promotion's restart fails, and it is undone
				if starting {
					waiting = append(waiting, op)
					return
				}
				if len(promotions) == 0 {
					return
				}
				p := promotions[len(promotions)-1]
				promotions = promotions[:len(promotions)-1]
				d.sessionMu.Lock()
				d.unpromoteLocked(id, p.unmoved, true)
				d.sessionMu.Unlock()
				model = model.ofPromotion(p.was)
				return
			case 11: // its run ends, or another registers
				if registered {
					d.sessions.removeIf(id, s)
				} else {
					d.sessions.add(s)
				}
				registered = !registered
				return
			}
			d.saved[id] = e
		}
		for i, op := range before {
			write(op)
			check(fmt.Sprintf("before the start, op %d (%d)", i, op))
		}
		// The start claims the session, then saves what it read, as it
		// starts it: of another agent, in a sandbox, of a switch's segment,
		// pinned.
		d.starting = map[string]chan struct{}{id: make(chan struct{})}
		entry := read.clone()
		entry.Info.State, entry.Info.Agent, entry.Info.ConversationId = protocol.StateStarting, "b", "conv-b"
		entry.Request = &protocol.OpenSession{Agent: "b", Project: "/p"}
		entry.Sandbox, entry.TranscriptPath, entry.PendingHandoff = "workspace", "/home/b/conv-b.jsonl", "handoff"
		entry.Segments = []transcriptSegment{{Agent: "a", ConversationID: "conv-a"}}
		entry.PinnedRepo, entry.PinnedRemote = new("/repo"), new("origin")
		// Of the start's own fields, what it read; it has no commit state
		// of its own yet, and leaves the session's as it is.
		published := viewOf(entry)
		published.startIDSet, published.intent = true, "starting"
		published.wasRunning = model.wasRunning
		beforeStart := model
		d.sessionMu.Lock()
		unpublish := d.publishStartLocked(id, &entry)
		d.sessionMu.Unlock()
		starting = true
		model = model.ofStart(published)
		check("as the start published")
		for i, op := range after {
			write(op)
			check(fmt.Sprintf("as the start ran, op %d (%d)", i, op))
		}
		unpublish()
		delete(d.starting, id)
		starting = false
		model = model.ofStart(beforeStart)
		check("as the start was undone")
		for i, op := range waiting {
			write(op)
			check(fmt.Sprintf("after the start, waiting op %d (%d)", i, op))
		}
	})
}
