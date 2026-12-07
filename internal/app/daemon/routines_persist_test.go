package daemon

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/routines"
	"github.com/ironpark/mako/internal/wire/config"
)

func routineStateDaemon(t *testing.T) *Daemon {
	t.Helper()
	d := New(&config.Config{NodeID: "node"}, slog.New(slog.DiscardHandler))
	d.dir = t.TempDir()
	return d
}

// However the scheduler's state changes, claims, routine edits and run
// records interleave, routines-state.json ends as the state in memory, the
// history has every run, and routines.json every routine: no write of an
// older state replaces a newer one, and none reads a state being changed.
func TestRoutinePersistenceUnderConcurrency(t *testing.T) {
	d := routineStateDaemon(t)
	const n = 32
	var wg sync.WaitGroup
	for i := range n {
		// Forge cursors, whose seen runs are a slice changed in place.
		wg.Go(func() {
			d.changeRoutineState(func(st map[string]routines.TriggerState) bool {
				s := st["forge"]
				s.Source = "forge-ci-fail /p"
				s.FailedRuns.Add(int64(i + 1))
				st["forge"] = s
				return true
			})
		})
		wg.Go(func() {
			r := routines.Routine{ID: fmt.Sprintf("claim%d", i), MaxConcurrent: 1}
			onDone, why := d.claimRoutineRun(r, true, false, time.Unix(int64(1000+i), 0))
			if why != "" {
				t.Errorf("claim refused: %s", why)
				return
			}
			onDone("", time.Time{})
		})
		wg.Go(func() {
			d.recordRoutineRun(routines.RunRecord{RoutineID: "r", RoutineName: "r", Status: routineError, StartedAt: int64(i)})
		})
		wg.Go(func() {
			id := fmt.Sprintf("rtn%d", i)
			if _, err := d.updateRoutines(func(list []routines.Routine) ([]routines.Routine, error) {
				return append(list, routines.Routine{ID: id, Name: id, Project: "/p", Agent: "claude", Prompt: "p", Schedule: "@every 1h"}), nil
			}, func() { d.resetRoutineStateLocked(id) }); err != nil {
				t.Error(err)
			}
		})
		wg.Go(func() {
			if _, err := d.routineRuns(); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()

	onDisk, err := routines.LoadState(d.dir)
	if err != nil {
		t.Fatal(err)
	}
	d.routines.mu.Lock()
	inMemory, _ := json.Marshal(d.routines.state)
	d.routines.mu.Unlock()
	if got, _ := json.Marshal(onDisk); string(got) != string(inMemory) {
		t.Fatalf("routines-state.json is not the latest state:\n%s\n%s", got, inMemory)
	}
	if got := len(onDisk["forge"].FailedRuns.IDs); got != n {
		t.Fatalf("%d seen runs on disk, want %d", got, n)
	}
	for i := range n {
		if onDisk[fmt.Sprintf("claim%d", i)].LastForgeRun != int64(1000+i) {
			t.Fatalf("claim %d's run is not on disk", i)
		}
	}
	if hist, err := routines.LoadHistory(d.dir); err != nil || len(hist) != n {
		t.Fatalf("%d runs in the history, %v", len(hist), err)
	}
	if list, err := routines.Load(d.dir); err != nil || len(list) != n {
		t.Fatalf("%d routines, %v", len(list), err)
	}
}

// The runner's lock, which the claims of runs and the starts take, is
// free while the trigger states are being written.
func TestRoutineStateIsWrittenOffTheRunnerLock(t *testing.T) {
	d := routineStateDaemon(t)
	rr := &d.routines
	rr.stateWriteMu.Lock() // a write under way
	changed := make(chan struct{})
	go func() {
		defer close(changed)
		d.changeRoutineState(func(st map[string]routines.TriggerState) bool {
			st["r"] = routines.TriggerState{LastCronMinute: 1}
			return true
		})
	}()
	for deadline := time.Now().Add(5 * time.Second); ; {
		rr.mu.Lock()
		staged := rr.statePending != nil
		rr.mu.Unlock()
		if staged {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the change was not staged")
		}
		time.Sleep(time.Millisecond)
	}
	if !rr.mu.TryLock() {
		t.Fatal("the runner's lock is held while the state waits to be written")
	}
	rr.mu.Unlock()
	onDone := d.reserveManualRoutineStart("r")
	onDone("s", time.Now())
	rr.stateWriteMu.Unlock()
	<-changed
	if st, err := routines.LoadState(d.dir); err != nil || st["r"].LastCronMinute != 1 {
		t.Fatalf("state on disk %+v, %v", st, err)
	}
}
