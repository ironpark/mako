//go:build darwin || linux

package daemon

import (
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/sys/procstat"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// A session lists its agent and what the agent started, and ends one of
// those with what is under it; never its agent, nor what is not its.
func TestASessionListsAndEndsWhatItRuns(t *testing.T) {
	d := newVisibilityDaemon(t, "node-a")
	s, err := session.Start(session.Spec{ID: "sonar", Command: []string{"sh", "-c", `sh -c 'sleep 31; :' & sleep 32 & wait`}})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	d.sessions.add(s)

	var list []*protocol.SessionProcess
	waitForWithin(t, 5*time.Second, "the session's processes never listed", func() bool {
		got := d.sessionProcesses(false, []string{"sonar"}, time.Now())
		if len(got.GetSessions()) != 1 {
			return false
		}
		list = got.GetSessions()[0].GetProcesses()
		return len(list) >= 4 && got.GetSupported()
	})
	// The first argument is as the process was started on Linux, and the
	// kernel's path to the executable on macOS.
	by := func(cmd string) *protocol.SessionProcess {
		for _, p := range list {
			if p.GetCommand() == cmd || strings.HasSuffix(p.GetCommand(), "/"+cmd) {
				return p
			}
		}
		t.Fatalf("no %q among %v", cmd, list)
		return nil
	}
	leader, inner, sleep31, sleep32 := list[0], by("sh -c sleep 31; :"), by("sleep 31"), by("sleep 32")
	if !leader.GetLeader() || int(leader.GetPid()) != s.PID() || leader.GetRss() == 0 || leader.GetStartedAt() == 0 {
		t.Fatalf("the agent lists as %+v, pid %d", leader, s.PID())
	}
	if sleep31.GetPpid() != inner.GetPid() || inner.GetPpid() != leader.GetPid() || sleep32.GetLeader() {
		t.Fatalf("the tree does not hold: %v", list)
	}

	if _, err := d.killSessionProcess(false, "sonar", s.PID()); err == nil {
		t.Fatal("the session's agent was signalled")
	}
	other := exec.Command("sleep", "30")
	if err := other.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Process.Kill(); _ = other.Wait() }()
	if _, err := d.killSessionProcess(false, "sonar", other.Process.Pid); err == nil {
		t.Fatal("a process not the session's was signalled")
	}

	pids, err := d.killSessionProcess(false, "sonar", int(inner.GetPid()))
	if err != nil {
		t.Fatal(err)
	}
	if len(pids) != 2 || int32(pids[0]) != inner.GetPid() || int32(pids[1]) != sleep31.GetPid() {
		t.Fatalf("signalled %v, want %d and %d under it", pids, inner.GetPid(), sleep31.GetPid())
	}
	waitForWithin(t, 5*time.Second, "what was ended still runs, or what was not is gone", func() bool {
		var left []int32
		for _, p := range d.sessionProcesses(false, []string{"sonar"}, time.Now()).GetSessions()[0].GetProcesses() {
			left = append(left, p.GetPid())
		}
		return !slices.Contains(left, inner.GetPid()) && !slices.Contains(left, sleep31.GetPid()) && slices.Contains(left, sleep32.GetPid())
	})
}

// A process's CPU reads from the last time it was listed, and a pid
// another process took reads afresh.
func TestCPUReadsSinceTheLastListing(t *testing.T) {
	var m cpuMeter
	start := time.Unix(1000, 0)
	p := procstatProcess(7, start, 2*time.Second)
	if got := m.percent(p, start.Add(10*time.Second)); got != 20 {
		t.Fatalf("first reading %v, want the average since it started, 20", got)
	}
	p.CPU += 500 * time.Millisecond
	if got := m.percent(p, start.Add(11*time.Second)); got != 50 {
		t.Fatalf("second reading %v, want 50", got)
	}
	reused := procstatProcess(7, start.Add(20*time.Second), time.Second)
	if got := m.percent(reused, start.Add(30*time.Second)); got != 10 {
		t.Fatalf("a reused pid reads %v, want 10", got)
	}
	m.forget(start.Add(30*time.Second + cpuMemory + time.Second))
	if len(m.last) != 0 {
		t.Fatalf("old samples kept: %v", m.last)
	}
}

func procstatProcess(pid int, started time.Time, cpu time.Duration) procstat.Process {
	return procstat.Process{PID: pid, Started: started, CPU: cpu}
}
