package transcript

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// refTaskModel is a simple reference model of the bounded backgroundTasks
// accumulator used by FuzzBackgroundTasks to verify state-transition fidelity.
type refTaskModel struct {
	calls []agent.TaskEvent          // FIFO queue of pending TaskCalled events
	tasks []*protocol.BackgroundTask // start-ordered tracked tasks
}

func (m *refTaskModel) reset() {
	m.calls = nil
	m.tasks = nil
}

func (m *refTaskModel) take(ev agent.TaskEvent) {
	switch ev.Kind {
	case agent.TaskCalled:
		if ev.CallID == "" {
			return
		}
		for i := range m.calls {
			if m.calls[i].CallID == ev.CallID {
				m.calls[i] = ev
				return
			}
		}
		if len(m.calls) >= maxTrackedCalls {
			m.calls = m.calls[len(m.calls)-maxTrackedCalls+1:]
		}
		m.calls = append(m.calls, ev)
	case agent.TaskStarted:
		if ev.ID == "" {
			return
		}
		callIdx := -1
		for i := range m.calls {
			if m.calls[i].CallID == ev.CallID {
				callIdx = i
				break
			}
		}
		if callIdx < 0 {
			return
		}
		for _, t := range m.tasks {
			if t.GetId() == ev.ID {
				return
			}
		}
		call := m.calls[callIdx]
		m.calls = slices.Delete(m.calls, callIdx, callIdx+1)
		m.tasks = append(m.tasks, &protocol.BackgroundTask{
			Id:          ev.ID,
			CallId:      ev.CallID,
			Command:     call.Command,
			Description: call.Description,
			Running:     true,
			Started:     ev.At.Unix(),
			Output:      ev.Output,
		})
		m.prune()
	case agent.TaskEnded:
		for _, t := range m.tasks {
			if t.GetId() == ev.ID && t.GetRunning() {
				var code *int32
				if ev.ExitCode != nil {
					v := *ev.ExitCode
					code = &v
				}
				t.Running = false
				t.Status = ev.Status
				t.ExitCode = code
				t.Ended = ev.At.Unix()
				m.prune()
				return
			}
		}
	}
}

func (m *refTaskModel) prune() {
	var kept []*protocol.BackgroundTask
	ended := 0
	for i := len(m.tasks) - 1; i >= 0; i-- {
		t := m.tasks[i]
		if !t.GetRunning() {
			ended++
			if ended > keptTasks {
				continue
			}
		}
		kept = append(kept, t)
	}
	slices.Reverse(kept)
	if len(kept) > maxTrackedTasks {
		kept = kept[len(kept)-maxTrackedTasks:]
	}
	m.tasks = kept
}

func (m *refTaskModel) list() []*protocol.BackgroundTask {
	out := make([]*protocol.BackgroundTask, 0, len(m.tasks))
	for _, t := range m.tasks {
		out = append(out, proto.CloneOf(t))
	}
	return out
}

func assertBackgroundTasksInvariants(t testing.TB, b *backgroundTasks, want []*protocol.BackgroundTask) {
	t.Helper()
	if len(b.calls) > maxTrackedCalls {
		t.Fatalf("len(b.calls) = %d, exceeds maxTrackedCalls %d", len(b.calls), maxTrackedCalls)
	}
	if len(b.callOrder) != len(b.calls) {
		t.Fatalf("len(b.callOrder) = %d != len(b.calls) = %d", len(b.callOrder), len(b.calls))
	}
	seenCalls := make(map[string]bool, len(b.callOrder))
	for _, cid := range b.callOrder {
		if cid == "" {
			t.Fatalf("empty call ID stored in callOrder")
		}
		if seenCalls[cid] {
			t.Fatalf("duplicate call ID %q in callOrder", cid)
		}
		seenCalls[cid] = true
		if _, ok := b.calls[cid]; !ok {
			t.Fatalf("callOrder entry %q missing from calls map", cid)
		}
	}
	if len(b.tasks) > maxTrackedTasks {
		t.Fatalf("len(b.tasks) = %d, exceeds maxTrackedTasks %d", len(b.tasks), maxTrackedTasks)
	}
	if len(b.byID) != len(b.tasks) {
		t.Fatalf("len(b.byID) = %d != len(b.tasks) = %d", len(b.byID), len(b.tasks))
	}
	internalEnded := 0
	for _, task := range b.tasks {
		if b.byID[task.GetId()] != task {
			t.Fatalf("byID[%q] mismatch with tasks slice", task.GetId())
		}
		if !task.GetRunning() {
			internalEnded++
		}
	}
	if internalEnded > keptTasks {
		t.Fatalf("internal ended tasks = %d, exceeds keptTasks %d", internalEnded, keptTasks)
	}

	got := b.list()
	gotEnded := 0
	for _, task := range got {
		if !task.GetRunning() {
			gotEnded++
		}
	}
	if gotEnded > keptTasks {
		t.Fatalf("list() ended tasks = %d, exceeds keptTasks %d", gotEnded, keptTasks)
	}
	if len(got) != len(want) {
		t.Fatalf("list() len = %d, want %d\ngot:  %v\nwant: %v", len(got), len(want), got, want)
	}
	for i := range got {
		if !proto.Equal(got[i], want[i]) {
			t.Fatalf("list()[%d] mismatch:\ngot:  %v\nwant: %v", i, got[i], want[i])
		}
	}
	// Mutating returned clones must not corrupt internal state.
	if len(got) > 0 {
		got[0].Running = !got[0].Running
		got[0].Status = "mutated-by-caller"
	}
}

func FuzzBackgroundTasks(f *testing.F) {
	// Normal call -> start -> end sequence.
	f.Add([]byte{0, 1, 1, 1, 1, 1, 2, 1, 1})
	// Out-of-order end before start, duplicate start, duplicate end.
	f.Add([]byte{2, 0, 1, 1, 1, 1, 0, 1, 1, 1, 1, 1, 1, 1, 1, 2, 0, 1, 2, 0, 1})
	// Reset mid-stream followed by new lifecycle.
	f.Add([]byte{0, 1, 1, 1, 1, 1, 3, 0, 0, 0, 2, 2, 1, 2, 2, 2, 2, 2})
	// Burst of orphaned TaskCalled (> maxTrackedCalls) + burst of running tasks (> maxTrackedTasks).
	f.Add([]byte{4, 0, 0, 5, 0, 0, 6, 0, 0})
	// Empty IDs and unknown kinds.
	f.Add([]byte{0, 0, 0, 1, 0, 0, 2, 0, 0, 7, 1, 2})

	statuses := []string{"completed", "failed", "killed", ""}

	f.Fuzz(func(t *testing.T, ops []byte) {
		var b backgroundTasks
		var ref refTaskModel
		ts := time.Unix(1_700_000_000, 0)
		seq := 0

		idFor := func(prefix string, b byte) string {
			if b == 0 {
				return ""
			}
			// Keep a dense pool of 16 IDs to exercise duplicates/collisions,
			// plus high values for unique IDs.
			if b < 16 {
				return fmt.Sprintf("%s%d", prefix, b)
			}
			return fmt.Sprintf("%s-hi-%d", prefix, b)
		}

		for i := 0; i+2 < len(ops); i += 3 {
			op := ops[i] % 8
			a := ops[i+1]
			c := ops[i+2]
			ts = ts.Add(time.Second)

			switch op {
			case 0: // TaskCalled
				ev := agent.TaskEvent{
					Kind:        agent.TaskCalled,
					CallID:      idFor("c", a),
					Command:     fmt.Sprintf("cmd-%d", c),
					Description: fmt.Sprintf("desc-%d", a^c),
					At:          ts,
				}
				b.take(ev)
				ref.take(ev)
			case 1: // TaskStarted
				ev := agent.TaskEvent{
					Kind:   agent.TaskStarted,
					CallID: idFor("c", a),
					ID:     idFor("t", c),
					Output: fmt.Sprintf("/tmp/out-%d.log", c),
					At:     ts,
				}
				b.take(ev)
				ref.take(ev)
			case 2: // TaskEnded
				code := int32(int8(a))
				var codePtr *int32
				if a%2 == 0 {
					codePtr = &code
				}
				ev := agent.TaskEvent{
					Kind:     agent.TaskEnded,
					ID:       idFor("t", c),
					Status:   statuses[int(a)%len(statuses)],
					ExitCode: codePtr,
					At:       ts,
				}
				b.take(ev)
				ref.take(ev)
			case 3: // Reset
				b = backgroundTasks{}
				ref.reset()
			case 4: // Overflow burst of orphaned TaskCalled (> maxTrackedCalls)
				n := maxTrackedCalls + 4 + int(a%16)
				for range n {
					seq++
					ev := agent.TaskEvent{
						Kind:    agent.TaskCalled,
						CallID:  fmt.Sprintf("orphan-%d", seq),
						Command: "sleep 1",
						At:      ts,
					}
					b.take(ev)
					ref.take(ev)
				}
			case 5: // Overflow burst of running TaskStarted (> maxTrackedTasks)
				n := maxTrackedTasks + 4 + int(a%16)
				for range n {
					seq++
					cid := fmt.Sprintf("run-c-%d", seq)
					tid := fmt.Sprintf("run-t-%d", seq)
					cEv := agent.TaskEvent{Kind: agent.TaskCalled, CallID: cid, Command: "run", At: ts}
					sEv := agent.TaskEvent{Kind: agent.TaskStarted, CallID: cid, ID: tid, At: ts}
					b.take(cEv)
					ref.take(cEv)
					b.take(sEv)
					ref.take(sEv)
				}
			case 6: // Burst of completed tasks (> keptTasks)
				n := keptTasks + 4 + int(a%8)
				for range n {
					seq++
					cid := fmt.Sprintf("done-c-%d", seq)
					tid := fmt.Sprintf("done-t-%d", seq)
					cEv := agent.TaskEvent{Kind: agent.TaskCalled, CallID: cid, Command: "echo", At: ts}
					sEv := agent.TaskEvent{Kind: agent.TaskStarted, CallID: cid, ID: tid, At: ts}
					eEv := agent.TaskEvent{Kind: agent.TaskEnded, ID: tid, Status: "completed", At: ts}
					b.take(cEv)
					ref.take(cEv)
					b.take(sEv)
					ref.take(sEv)
					b.take(eEv)
					ref.take(eEv)
				}
			case 7: // Unknown TaskEventKind (must be a no-op)
				ev := agent.TaskEvent{
					Kind:   agent.TaskEventKind(a),
					CallID: idFor("c", c),
					ID:     idFor("t", c),
					At:     ts,
				}
				if ev.Kind == agent.TaskCalled || ev.Kind == agent.TaskStarted || ev.Kind == agent.TaskEnded {
					ev.Kind = agent.TaskEventKind(99)
				}
				b.take(ev)
				ref.take(ev)
			}

			assertBackgroundTasksInvariants(t, &b, ref.list())
		}
	})
}

func TestBackgroundTasksBoundedEviction(t *testing.T) {
	var b backgroundTasks
	at := time.Unix(2000, 0)

	// 1. Orphaned TaskCalled entries are bounded FIFO to maxTrackedCalls.
	for i := range maxTrackedCalls + 50 {
		b.take(agent.TaskEvent{
			Kind:    agent.TaskCalled,
			CallID:  fmt.Sprintf("orphan-%d", i),
			Command: "sleep 10",
			At:      at,
		})
	}
	if len(b.calls) != maxTrackedCalls || len(b.callOrder) != maxTrackedCalls {
		t.Fatalf("pending calls = (%d, %d), want %d", len(b.calls), len(b.callOrder), maxTrackedCalls)
	}
	// Earliest evicted call can no longer start.
	b.take(agent.TaskEvent{Kind: agent.TaskStarted, CallID: "orphan-0", ID: "t-evicted", At: at})
	if len(b.tasks) != 0 {
		t.Fatalf("evicted call started unexpectedly: %v", b.tasks)
	}
	// Newest retained call still starts cleanly.
	newest := fmt.Sprintf("orphan-%d", maxTrackedCalls+49)
	b.take(agent.TaskEvent{Kind: agent.TaskStarted, CallID: newest, ID: "t-newest", At: at})
	if len(b.tasks) != 1 || b.tasks[0].GetId() != "t-newest" {
		t.Fatalf("newest call failed to start: %v", b.tasks)
	}

	// 2. Ended tasks beyond keptTasks are pruned from internal tasks & byID too.
	for i := range keptTasks + 20 {
		cid := fmt.Sprintf("c-end-%d", i)
		tid := fmt.Sprintf("t-end-%d", i)
		b.take(agent.TaskEvent{Kind: agent.TaskCalled, CallID: cid, Command: "echo " + tid, At: at})
		b.take(agent.TaskEvent{Kind: agent.TaskStarted, CallID: cid, ID: tid, At: at})
		b.take(agent.TaskEvent{Kind: agent.TaskEnded, ID: tid, Status: "completed", At: at})
	}
	if len(b.tasks) != 1+keptTasks || len(b.byID) != 1+keptTasks {
		t.Fatalf("internal tasks/byID after ended pruning = (%d, %d), want %d", len(b.tasks), len(b.byID), 1+keptTasks)
	}

	// 3. Running tasks beyond maxTrackedTasks evict oldest so internal memory stays bounded.
	for i := range maxTrackedTasks + 20 {
		cid := fmt.Sprintf("c-run-%d", i)
		tid := fmt.Sprintf("t-run-%d", i)
		b.take(agent.TaskEvent{Kind: agent.TaskCalled, CallID: cid, Command: "tail -f", At: at})
		b.take(agent.TaskEvent{Kind: agent.TaskStarted, CallID: cid, ID: tid, At: at})
	}
	if len(b.tasks) != maxTrackedTasks || len(b.byID) != maxTrackedTasks {
		t.Fatalf("internal tasks/byID after running overflow = (%d, %d), want %d", len(b.tasks), len(b.byID), maxTrackedTasks)
	}
}
