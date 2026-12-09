package daemon

import (
	"fmt"
	"reflect"
	"slices"
	"testing"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/dev/gitops"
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
// by field, apart from the code under test (independentFields,
// promotionFields): the oracle FuzzUndoStart holds each write to.
type entryView struct {
	// Others' than a start's: the user's, its program's, the titling's, a
	// promotion's (of the folder it runs in and its record), its turns'.
	name, autoTitle, title     string
	project, worktree, pending string
	checkpoint                 string
	// A start's, but for the transcript's path, which a migration also
	// writes, and the launch a promotion also moves.
	agent, state, conversationID, transcriptPath string
	reqAgent, reqProject, sandbox, handoff       string
	segments                                     int
	parentID, parentNode                         string
	pinnedRepo, pinnedRemote                     string
	forceFresh, headless                         bool
	agentProtocol                                string
	startIDSet                                   bool
	intent, runID, codexRunID                    string
	pid                                          int
	goal                                         string
	fastMode                                     bool
	cols                                         uint32
	wasRunning                                   bool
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
		parentID: e.ParentID, parentNode: e.ParentNodeID,
		pinnedRepo: deref(e.PinnedRepo), pinnedRemote: deref(e.PinnedRemote),
		forceFresh: e.ForceFresh, headless: e.Info.GetHeadless(), agentProtocol: e.Info.GetAgentProtocol(),
		startIDSet: e.StartID != "",
		intent:     e.Intent, runID: e.RunID, codexRunID: e.CodexRunID, pid: e.AgentPID,
		goal: e.Info.GetGoal().GetText(), fastMode: e.Info.GetFastMode(), cols: e.Info.GetCols(),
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

// withOthersOf is m with the fields writers other than a start write as
// they are in o.
func (m entryView) withOthersOf(o entryView) entryView {
	m.name, m.autoTitle, m.title = o.name, o.autoTitle, o.title
	m.project, m.worktree, m.pending, m.checkpoint = o.project, o.worktree, o.pending, o.checkpoint
	return m
}

// ofPromotion is m with the fields a promotion moves as they are in p.
func (m entryView) ofPromotion(p entryView) entryView {
	m.project, m.worktree, m.pending = p.project, p.worktree, p.pending
	m.conversationID, m.transcriptPath = p.conversationID, p.transcriptPath
	m.reqAgent, m.reqProject, m.segments, m.handoff = p.reqAgent, p.reqProject, p.segments, p.handoff
	m.forceFresh, m.headless, m.agentProtocol = p.forceFresh, p.headless, p.agentProtocol
	return m
}

// A start owns every field of its session's entry but those other writers
// write as it runs. It publishes what it starts, and either commits its
// run as its live session has it or, failing, gives back the entry it
// found; either way every field of another writer's is as that writer
// wrote it last (a user's rename, a title, a checkpoint, a promotion's
// record), and what a writer the start's own fields are also another's
// refuses (an agent home's migration, a shutdown's capture of a start
// under way) was not written. A promotion moves a session, and its undo
// gives back only what it moved. The oracle is a model of the last writer
// of each field, kept apart from the code under test.
func FuzzUndoStart(f *testing.F) {
	f.Add([]byte{0, 1}, []byte{0, 2, 0, 0}, false)
	f.Add([]byte{}, []byte{4, 3, 5, 6, 1, 2}, true)
	f.Add([]byte{2, 2}, []byte{6, 0, 4, 1}, false)
	f.Add([]byte{7, 9, 4}, []byte{7, 8, 9, 4, 5}, true)
	f.Add([]byte{8, 0}, []byte{9, 7, 9, 3}, false)
	f.Add([]byte{11, 8, 7, 0, 10}, []byte{11, 4, 8, 21, 10}, true)
	f.Add([]byte{11, 4, 7, 1}, []byte{4, 11, 8, 21, 0}, false)
	f.Add([]byte{7, 1}, []byte{12, 0, 3, 6, 9}, true)
	// A run of the session, as a shutdown would capture, registered as the
	// fuzzed ops have it.
	s, err := session.StartHeadless(session.Spec{ID: "s", NodeID: "node", Agent: "a"})
	if err != nil {
		f.Fatal(err)
	}
	f.Cleanup(func() { _ = s.Close() })
	f.Fuzz(func(t *testing.T, before, after []byte, commits bool) {
		const id = "s"
		read := savedSession{
			Info:    &protocol.SessionInfo{Id: id, Name: "name0", AutoTitle: "auto0", Title: "title0", Project: "/p", Agent: "a", State: protocol.StateStopped},
			Request: &protocol.OpenSession{Agent: "a", Project: "/p"},
			// Of the agent's home before any migration.
			TranscriptPath: "/home/a/conv.jsonl",
			ParentID:       "parent-a", ParentNodeID: "node-a",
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
			switch op % 13 {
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
				req := proto.CloneOf(e.Request)
				req.Project = wt
				move := promotionMove{
					project: wt, worktree: &protocol.Worktree{Path: wt}, request: req,
					segments: append(slices.Clone(e.Segments), transcriptSegment{Agent: "a", ConversationID: "promoted"}),
					mark:     gitops.PromotionMark{WorktreePath: wt}, handoff: "moved",
					headless: new(true), agentProtocol: "omp-rpc",
				}
				d.saved[id] = move.onto(e)
				model.project, model.worktree, model.pending = wt, wt, wt
				model.conversationID, model.transcriptPath, model.forceFresh = "", "", true
				model.reqProject, model.segments, model.handoff = wt, model.segments+1, "moved"
				model.headless, model.agentProtocol, model.state = true, "omp-rpc", protocol.StateStopped
				return
			case 8: // an agent's home is migrated, its sessions' transcripts moved
				agent := []string{"a", "b"}[op/13%2]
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
				// Its restart is the start under way, if any: none else
				// fails as another runs.
				if starting {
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
				state := model.state
				model = model.ofPromotion(p.was)
				model.state = state // its last run, stopped, it does not give back
				return
			case 11: // its run ends, or another registers
				if registered {
					d.sessions.removeIf(id, s)
				} else {
					d.sessions.add(s)
				}
				registered = !registered
				return
			case 12: // a promotion begins, its record journaled
				wt := fmt.Sprintf("/p/begun%d", op%2)
				e.PendingPromotion = &pendingPromotion{WorktreePath: wt, Phase: "preparing"}
				model.pending = wt
			}
			d.saved[id] = e
		}
		for i, op := range before {
			write(op)
			check(fmt.Sprintf("before the start, op %d (%d)", i, op))
		}
		// The start claims the session, then saves what it read, as it
		// starts it: of another agent, in a sandbox, of a switch's segment,
		// pinned, of another parent.
		d.starting = map[string]chan struct{}{id: make(chan struct{})}
		entry := read.clone()
		entry.Info.State, entry.Info.Agent, entry.Info.ConversationId = protocol.StateStarting, "b", "conv-b"
		entry.Request = &protocol.OpenSession{Agent: "b", Project: "/p"}
		entry.Sandbox, entry.TranscriptPath, entry.PendingHandoff = "workspace", "/home/b/conv-b.jsonl", "handoff"
		entry.Segments = []transcriptSegment{{Agent: "a", ConversationID: "conv-a"}}
		entry.PinnedRepo, entry.PinnedRemote = new("/repo"), new("origin")
		entry.ParentID, entry.ParentNodeID = "parent-b", "node-b"
		// What it read, but others' fields and the restore state, which it
		// has none of its own of yet.
		published := viewOf(entry).withOthersOf(model)
		published.startIDSet, published.intent = true, "starting"
		published.wasRunning = model.wasRunning
		beforeStart := model
		d.sessionMu.Lock()
		unpublish := d.publishStartLocked(id, &entry)
		start := d.saved[id].StartID
		d.sessionMu.Unlock()
		starting = true
		model = published
		check("as the start published")
		for i, op := range after {
			write(op)
			check(fmt.Sprintf("as the start ran, op %d (%d)", i, op))
		}
		if commits {
			// Its run, as its live session has it: named, titled and in
			// the folder as the start read them, running, with what its
			// provider told of it.
			live := d.saved[id].clone()
			live.Info.Name, live.Info.AutoTitle, live.Info.Title = "live name", "live auto", "live title"
			live.Info.Project, live.Info.Worktree = "/live", &protocol.Worktree{Path: "/live"}
			live.Info.State, live.Info.FastMode, live.Info.Cols = protocol.StateRunning, true, 113
			live.Info.Goal = &protocol.GoalStatus{Text: "the agent's goal"}
			live.PendingPromotion, live.TurnCheckpoint = nil, nil
			live.Intent, live.WasRunning = "live", true
			d.sessionMu.Lock()
			if _, ok := d.commitStartLocked(id, start, live, agentNames{}); !ok {
				t.Fatal("the start's commit found the entry not its own")
			}
			d.sessionMu.Unlock()
			model = viewOf(live).withOthersOf(model)
			model.startIDSet = false
			check("as the start committed")
		} else {
			unpublish()
			model = beforeStart.withOthersOf(model)
			check("as the start was undone")
		}
		delete(d.starting, id)
		starting = false
		for i, op := range waiting {
			write(op)
			check(fmt.Sprintf("after the start, waiting op %d (%d)", i, op))
		}
	})
}
