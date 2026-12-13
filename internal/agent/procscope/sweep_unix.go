//go:build darwin || linux

package procscope

import (
	"fmt"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

const (
	defaultSweepMaxWait = 2 * time.Second
	sweepPollInterval   = 30 * time.Millisecond
	sweepAsyncStep      = time.Second
)

// SweepSync terminates every process matching the given scope or leader
// synchronously, waiting up to maxWait (defaulting to 2s if <= 0).
//
// It sends SIGHUP immediately if any matching processes exist, polls every
// ~30ms, escalates to SIGTERM after min(maxWait/3, 500ms) and SIGKILL after
// min(2*maxWait/3, 1s), and returns nil as soon as zero matching processes
// remain. If matching processes remain when maxWait expires, it returns a
// non-nil error describing the survivors.
func SweepSync(scope string, leader int, maxWait time.Duration) error {
	if maxWait <= 0 {
		maxWait = defaultSweepMaxWait
	}
	pids := Swept(scope, leader)
	if len(pids) == 0 {
		return nil
	}
	signalPIDs(pids, unix.SIGHUP)

	start := time.Now()
	deadline := start.Add(maxWait)
	termAt := min(maxWait/3, 500*time.Millisecond)
	killAt := min((2*maxWait)/3, time.Second)
	sentTerm := false
	sentKill := false

	for {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		time.Sleep(min(sweepPollInterval, remaining))

		pids = Swept(scope, leader)
		if len(pids) == 0 {
			return nil
		}

		elapsed := time.Since(start)
		if !sentKill && elapsed >= killAt {
			signalPIDs(pids, unix.SIGKILL)
			sentKill = true
			sentTerm = true
		} else if !sentTerm && elapsed >= termAt {
			signalPIDs(pids, unix.SIGTERM)
			sentTerm = true
		} else if sentKill {
			signalPIDs(pids, unix.SIGKILL)
		}
	}

	pids = Swept(scope, leader)
	if len(pids) == 0 {
		return nil
	}
	return fmt.Errorf("procscope: %d process(es) survived sweep after %s: %v", len(pids), maxWait, pids)
}

// SweepAsync ends every matching process asynchronously: SIGHUP immediately,
// then SIGTERM after 1s and SIGKILL after another 1s if any remain.
// Each round rescans live processes so a PID reused meanwhile is not signalled.
func SweepAsync(scope string, leader int) {
	if signalSwept(scope, leader, unix.SIGHUP) {
		go func() {
			for _, sig := range []unix.Signal{unix.SIGTERM, unix.SIGKILL} {
				time.Sleep(sweepAsyncStep)
				if !signalSwept(scope, leader, sig) {
					return
				}
			}
		}()
	}
}

// Swept returns the PIDs of live processes (excluding PID <= 1, the current
// process, and leader) belonging to leader's session or process group, or
// carrying ScopeEnv=scope in their environment.
func Swept(scope string, leader int) []int {
	return Members([]Scope{{Env: scope, Leader: leader}})[0]
}

// Members returns, for each of scopes, the PIDs Swept returns for it, from
// one pass over the processes, reading each one's environment at most once.
func Members(scopes []Scope) [][]int {
	out := make([][]int, len(scopes))
	if len(scopes) == 0 {
		return out
	}
	self := os.Getpid()
	for _, pid := range processes() {
		if pid <= 1 || pid == self {
			continue
		}
		sid, sidErr := unix.Getsid(pid)
		pgid, pgidErr := unix.Getpgid(pid)
		var env []byte
		read := false
		zombie, checked := false, false
		for i, sc := range scopes {
			if pid == sc.Leader {
				continue
			}
			in := sc.Leader > 0 && (sidErr == nil && sid == sc.Leader || pgidErr == nil && pgid == sc.Leader)
			if !in && sc.Env != "" {
				if !read {
					env, read = environ(pid), true
				}
				in = HasEnvEntry(env, ScopeEnv+"="+sc.Env)
			}
			if !in {
				continue
			}
			if !checked {
				zombie, checked = isZombie(pid), true
			}
			if !zombie {
				out[i] = append(out[i], pid)
			}
		}
	}
	return out
}

func signalSwept(scope string, leader int, sig unix.Signal) bool {
	pids := Swept(scope, leader)
	signalPIDs(pids, sig)
	return len(pids) > 0
}

func signalPIDs(pids []int, sig unix.Signal) {
	for _, pid := range pids {
		_ = unix.Kill(pid, sig)
	}
}
