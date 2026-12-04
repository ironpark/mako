//go:build !windows

package session

import (
	"runtime"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/procscope"
)

// Close of a session whose program is exiting, or has just exited, ends the
// session without an error. The pump closes the terminal as the program
// exits, so Close must not report that terminal as closed twice.
func TestCloseAsTheProgramExitsIsNoError(t *testing.T) {
	backends := []struct {
		name  string
		sp    func(t *testing.T, base Spec) Spec
		count int
	}{
		{
			name:  "directProc",
			sp:    func(_ *testing.T, base Spec) Spec { return base },
			count: 200,
		},
		{
			name: "shimProc",
			sp: func(t *testing.T, base Spec) Spec {
				sp, _ := newTestShimSpawner(t, nil)
				base.Spawner = sp
				return base
			},
			count: 50,
		},
	}

	for _, b := range backends {
		t.Run(b.name, func(t *testing.T) {
			for i := range b.count {
				s, err := Start(b.sp(t, Spec{ID: "exits", Command: []string{"/bin/sh", "-c", "exit 0"}, Cols: 40, Rows: 5}))
				if err != nil {
					t.Fatal(err)
				}
				time.Sleep(time.Duration(i%20) * 100 * time.Microsecond)
				if err := s.Close(); err != nil {
					t.Fatalf("run %d: Close = %v", i, err)
				}
			}
		})
	}
}

// Close terminates the session and any background descendants it spawned,
// verifying synchronous SweepSync cleanup for shimProc.
func TestCloseSweepsDescendantsAcrossBackends(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("procscope sweeping requires darwin or linux")
	}
	for _, b := range procBackends() {
		t.Run(b.name, func(t *testing.T) {
			s, err := Start(b.spec(t, Spec{
				ID:      "close-sweep",
				Command: []string{"/bin/sh", "-c", "nohup sleep 60 >/dev/null 2>&1 & sleep 60"},
				Cols:    80,
				Rows:    24,
			}))
			if err != nil {
				t.Fatal(err)
			}
			leader := s.PID()
			scope := s.currentScope()
			deadline := time.Now().Add(3 * time.Second)
			for len(procscope.Swept(scope, leader)) < 2 && time.Now().Before(deadline) {
				time.Sleep(50 * time.Millisecond)
			}
			if found := procscope.Swept(scope, leader); len(found) < 2 {
				_ = s.Close()
				t.Fatalf("%d of the session's processes found", len(found))
			}

			if err := s.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}

			if b.name == "shimProc" {
				if pids := procscope.Swept(scope, leader); len(pids) > 0 {
					t.Fatalf("shimProc.Close() returned before SweepSync finished; left running: %v", pids)
				}
				return
			}

			deadline = time.Now().Add(3 * time.Second)
			for len(procscope.Swept(scope, leader)) > 0 && time.Now().Before(deadline) {
				time.Sleep(100 * time.Millisecond)
			}
			if pids := procscope.Swept(scope, leader); len(pids) > 0 {
				t.Fatalf("left running: %v", pids)
			}
		})
	}
}
