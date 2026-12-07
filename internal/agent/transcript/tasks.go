package transcript

import (
	"slices"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/wire/protocol"
)

const (
	// keptTasks is how many tasks that ended a conversation's list keeps, past
	// those running.
	keptTasks = 5

	// maxTrackedCalls caps pending TaskCalled entries awaiting a matching
	// TaskStarted so malformed or adversarial logs with thousands of orphaned
	// calls cannot grow memory unboundedly. Oldest entries are evicted FIFO.
	maxTrackedCalls = 256

	// maxTrackedTasks caps tracked tasks (running plus up to keptTasks ended)
	// so adversarial logs with thousands of unclosed TaskStarted records cannot
	// grow memory unboundedly.
	maxTrackedTasks = 256

	// maxEndedReplayIDs caps the FIFO tombstone set of pruned ended task IDs
	// so replaying an older completed task's TaskCalled+TaskStarted records
	// after display pruning cannot resurrect it as Running: true while keeping
	// memory bounded.
	maxEndedReplayIDs = 256
)

// backgroundTasks follows the commands a conversation's agent runs in the
// background, as its log's lines tell of them (agent.BackgroundTasks).
type backgroundTasks struct {
	calls      map[string]agent.TaskEvent          // the calls asking for one, by call ID, until answered
	callOrder  []string                            // insertion order of pending calls, oldest first
	tasks      []*protocol.BackgroundTask          // in the order they started
	byID       map[string]*protocol.BackgroundTask // the same, by the task's ID
	endedIDs   map[string]bool                     // bounded FIFO tombstones for pruned ended tasks
	endedOrder []string                            // insertion order of endedIDs, oldest first
}

// Reset clears all tracked pending calls, tasks, and ended-task replay tombstones.
func (b *backgroundTasks) Reset() {
	*b = backgroundTasks{}
}

func (b *backgroundTasks) deleteCall(callID string) {
	delete(b.calls, callID)
	if idx := slices.Index(b.callOrder, callID); idx >= 0 {
		b.callOrder = slices.Delete(b.callOrder, idx, idx+1)
	}
}

func (b *backgroundTasks) recordEndedID(id string) {
	if id == "" || b.endedIDs[id] {
		return
	}
	if b.endedIDs == nil {
		b.endedIDs = map[string]bool{}
	}
	for len(b.endedOrder) >= maxEndedReplayIDs {
		oldest := b.endedOrder[0]
		b.endedOrder = slices.Delete(b.endedOrder, 0, 1)
		delete(b.endedIDs, oldest)
	}
	b.endedIDs[id] = true
	b.endedOrder = append(b.endedOrder, id)
}

// take follows what ev says.
func (b *backgroundTasks) take(ev agent.TaskEvent) {
	if b.calls == nil {
		b.calls, b.byID = map[string]agent.TaskEvent{}, map[string]*protocol.BackgroundTask{}
	}
	switch ev.Kind {
	case agent.TaskCalled:
		if ev.CallID == "" {
			return
		}
		if _, exists := b.calls[ev.CallID]; !exists {
			for len(b.callOrder) >= maxTrackedCalls {
				oldest := b.callOrder[0]
				b.callOrder = slices.Delete(b.callOrder, 0, 1)
				delete(b.calls, oldest)
			}
			b.callOrder = append(b.callOrder, ev.CallID)
		}
		b.calls[ev.CallID] = ev
	case agent.TaskStarted:
		call, ok := b.calls[ev.CallID]
		if !ok || ev.ID == "" {
			return // a call out of the log, or missing task ID
		}
		if b.byID[ev.ID] != nil || b.endedIDs[ev.ID] {
			b.deleteCall(ev.CallID)
			return // a record written again, or a pruned ended task replayed
		}
		b.deleteCall(ev.CallID)
		t := &protocol.BackgroundTask{Id: ev.ID, CallId: ev.CallID, Command: call.Command, Description: call.Description,
			Running: true, Started: ev.At.Unix(), Output: ev.Output}
		b.tasks = append(b.tasks, t)
		b.byID[ev.ID] = t
		b.pruneTasks()
	case agent.TaskEnded:
		t := b.byID[ev.ID]
		if t == nil || !t.GetRunning() {
			return // another sort of task's, as a subagent's, or ended already
		}
		var exitCode *int32
		if ev.ExitCode != nil {
			v := *ev.ExitCode
			exitCode = &v
		}
		t.Running, t.Status, t.ExitCode, t.Ended = false, ev.Status, exitCode, ev.At.Unix()
		b.pruneTasks()
	}
}

// pruneTasks keeps at most keptTasks ended tasks (most recently started) and
// enforces maxTrackedTasks total tracked tasks by evicting the oldest entries.
// Pruned ended task IDs are recorded in a bounded FIFO tombstone set so log
// replays within the window cannot resurrect completed tasks as running.
func (b *backgroundTasks) pruneTasks() {
	if len(b.tasks) == 0 {
		return
	}
	ended := 0
	keep := make([]bool, len(b.tasks))
	pruned := false
	for i := len(b.tasks) - 1; i >= 0; i-- {
		t := b.tasks[i]
		if !t.GetRunning() {
			if ended++; ended > keptTasks {
				pruned = true
				continue
			}
		}
		keep[i] = true
	}
	if pruned {
		n := 0
		for i, t := range b.tasks {
			if keep[i] {
				b.tasks[n] = t
				n++
			} else {
				delete(b.byID, t.GetId())
				b.recordEndedID(t.GetId())
			}
		}
		clear(b.tasks[n:])
		b.tasks = b.tasks[:n]
	}
	if len(b.tasks) > maxTrackedTasks {
		drop := len(b.tasks) - maxTrackedTasks
		for _, t := range b.tasks[:drop] {
			delete(b.byID, t.GetId())
			if !t.GetRunning() {
				b.recordEndedID(t.GetId())
			}
		}
		b.tasks = slices.Delete(b.tasks, 0, drop)
	}
}

// list is the tasks running and the last that ended, oldest first, each a
// copy of its own.
func (b *backgroundTasks) list() []*protocol.BackgroundTask {
	ended := 0
	var out []*protocol.BackgroundTask
	for _, t := range slices.Backward(b.tasks) {

		if !t.GetRunning() {
			if ended++; ended > keptTasks {
				continue
			}
		}
		out = append(out, proto.CloneOf(t))
	}
	slices.Reverse(out)
	return out
}
