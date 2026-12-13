//go:build darwin || linux

package procscope

import (
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestMain(m *testing.M) {
	switch os.Getenv("PROCSCOPE_TEST_HELPER") {
	case "sleep-ignore-hup":
		signal.Ignore(syscall.SIGHUP)
		markReady()
		for {
			time.Sleep(time.Hour)
		}
	case "sleep-ignore-hup-term":
		signal.Ignore(syscall.SIGHUP, syscall.SIGTERM)
		markReady()
		for {
			time.Sleep(time.Hour)
		}
	case "spawn-tree":
		runSpawnTreeHelper()
		return
	}
	os.Exit(m.Run())
}

func markReady() {
	if p := os.Getenv("PROCSCOPE_TEST_READY"); p != "" {
		_ = os.WriteFile(p, []byte("ok"), 0o600)
	}
}

func waitReady(path string) bool {
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return false
}

func runSpawnTreeHelper() {
	exe, err := os.Executable()
	if err != nil {
		os.Exit(2)
	}
	pidFile := os.Getenv("PROCSCOPE_TEST_PIDFILE")
	scope := os.Getenv("PROCSCOPE_TEST_SCOPE")
	hold := os.Getenv("PROCSCOPE_TEST_LEADER_HOLD") == "1"

	baseEnv := withoutEnv(os.Environ(),
		"PROCSCOPE_TEST_HELPER",
		"PROCSCOPE_TEST_PIDFILE",
		"PROCSCOPE_TEST_SCOPE",
		"PROCSCOPE_TEST_LEADER_HOLD",
		"PROCSCOPE_TEST_READY",
		ScopeEnv,
	)

	ready1 := pidFile + ".r1"
	ready2 := pidFile + ".r2"

	// Grandchild 1: stays in leader's session, has NO MAKO_SCOPE, ignores SIGHUP.
	sessChild := exec.Command(exe)
	sessChild.Env = append(append([]string(nil), baseEnv...),
		"PROCSCOPE_TEST_HELPER=sleep-ignore-hup",
		"PROCSCOPE_TEST_READY="+ready1,
	)
	if err := sessChild.Start(); err != nil {
		os.Exit(3)
	}

	// Grandchild 2: detaches via setsid into its own session/pgid, keeps MAKO_SCOPE, ignores SIGHUP+SIGTERM.
	detachedChild := exec.Command(exe)
	detachedChild.Env = append(append([]string(nil), baseEnv...),
		"PROCSCOPE_TEST_HELPER=sleep-ignore-hup-term",
		"PROCSCOPE_TEST_READY="+ready2,
		ScopeEnv+"="+scope,
	)
	detachedChild.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := detachedChild.Start(); err != nil {
		_ = sessChild.Process.Kill()
		os.Exit(4)
	}

	if !waitReady(ready1) || !waitReady(ready2) {
		_ = sessChild.Process.Kill()
		_ = detachedChild.Process.Kill()
		os.Exit(7)
	}

	tmp := pidFile + ".tmp"
	content := fmt.Sprintf("%d\n%d\n", sessChild.Process.Pid, detachedChild.Process.Pid)
	if err := os.WriteFile(tmp, []byte(content), 0o600); err != nil {
		_ = sessChild.Process.Kill()
		_ = detachedChild.Process.Kill()
		os.Exit(5)
	}
	if err := os.Rename(tmp, pidFile); err != nil {
		_ = sessChild.Process.Kill()
		_ = detachedChild.Process.Kill()
		os.Exit(6)
	}

	if hold {
		signal.Ignore(syscall.SIGHUP, syscall.SIGTERM)
		for {
			time.Sleep(time.Hour)
		}
	}
}

func withoutEnv(env []string, keys ...string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		drop := false
		for _, k := range keys {
			if strings.HasPrefix(kv, k+"=") {
				drop = true
				break
			}
		}
		if !drop {
			out = append(out, kv)
		}
	}
	return out
}

func waitForPIDFile(t *testing.T, path string) (int, int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		b, err := os.ReadFile(path)
		if err == nil {
			lines := strings.Split(strings.TrimSpace(string(b)), "\n")
			if len(lines) == 2 {
				p1, err1 := strconv.Atoi(lines[0])
				p2, err2 := strconv.Atoi(lines[1])
				if err1 == nil && err2 == nil {
					return p1, p2
				}
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for pid file %s", path)
	return 0, 0
}

func assertProcessGone(t *testing.T, pid int) {
	t.Helper()
	err := unix.Kill(pid, 0)
	if err != unix.ESRCH {
		t.Fatalf("process %d still exists after SweepSync (kill 0 err=%v)", pid, err)
	}
}

func TestSweepSyncKillsChildAndDetachedGrandchild(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	scope := fmt.Sprintf("test-sync-%d", time.Now().UnixNano())
	pidFile := filepath.Join(t.TempDir(), "pids")

	// Start an unrelated process in a different scope to verify isolation.
	otherScope := scope + "-other"
	unrelated := exec.Command(exe)
	unrelated.Env = append(withoutEnv(os.Environ(), "PROCSCOPE_TEST_HELPER", ScopeEnv),
		"PROCSCOPE_TEST_HELPER=sleep-ignore-hup",
		ScopeEnv+"="+otherScope,
	)
	unrelated.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := unrelated.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = unrelated.Process.Kill()
		_ = unrelated.Wait()
	})

	// Spawn a session leader that launches both a session-member grandchild
	// (no MAKO_SCOPE, traps SIGHUP) and a setsid-detached grandchild (with
	// MAKO_SCOPE, traps SIGHUP+SIGTERM), then exits so grandchildren are
	// reparented to init/launchd.
	leader := exec.Command(exe)
	leader.Env = append(withoutEnv(os.Environ(), "PROCSCOPE_TEST_HELPER", ScopeEnv),
		"PROCSCOPE_TEST_HELPER=spawn-tree",
		"PROCSCOPE_TEST_PIDFILE="+pidFile,
		"PROCSCOPE_TEST_SCOPE="+scope,
		"PROCSCOPE_TEST_LEADER_HOLD=0",
		ScopeEnv+"="+scope,
	)
	leader.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := leader.Start(); err != nil {
		t.Fatal(err)
	}
	leaderPID := leader.Process.Pid
	sessGrandchild, detachedGrandchild := waitForPIDFile(t, pidFile)
	t.Cleanup(func() {
		_ = unix.Kill(sessGrandchild, unix.SIGKILL)
		_ = unix.Kill(detachedGrandchild, unix.SIGKILL)
	})
	if err := leader.Wait(); err != nil {
		t.Fatalf("leader exited with error: %v", err)
	}

	found := Swept(scope, leaderPID)
	if len(found) < 2 {
		t.Fatalf("expected at least 2 swept processes before SweepSync, got %v", found)
	}

	if err := SweepSync(scope, leaderPID, 3*time.Second); err != nil {
		t.Fatalf("SweepSync failed: %v", err)
	}

	// Must already be gone synchronously when SweepSync returns.
	if rem := Swept(scope, leaderPID); len(rem) != 0 {
		t.Fatalf("Swept non-empty immediately after SweepSync: %v", rem)
	}
	assertProcessGone(t, sessGrandchild)
	assertProcessGone(t, detachedGrandchild)

	// Unrelated process must still be alive.
	if err := unix.Kill(unrelated.Process.Pid, 0); err != nil {
		t.Fatalf("unrelated process %d was affected by SweepSync: %v", unrelated.Process.Pid, err)
	}
}

func TestSweepSyncWithLivingLeaderAndZombieChild(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	scope := fmt.Sprintf("test-living-%d", time.Now().UnixNano())
	pidFile := filepath.Join(t.TempDir(), "pids")

	leader := exec.Command(exe)
	leader.Env = append(withoutEnv(os.Environ(), "PROCSCOPE_TEST_HELPER", ScopeEnv),
		"PROCSCOPE_TEST_HELPER=spawn-tree",
		"PROCSCOPE_TEST_PIDFILE="+pidFile,
		"PROCSCOPE_TEST_SCOPE="+scope,
		"PROCSCOPE_TEST_LEADER_HOLD=1",
		ScopeEnv+"="+scope,
	)
	leader.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := leader.Start(); err != nil {
		t.Fatal(err)
	}
	leaderPID := leader.Process.Pid
	sessGrandchild, detachedGrandchild := waitForPIDFile(t, pidFile)
	t.Cleanup(func() {
		_ = unix.Kill(sessGrandchild, unix.SIGKILL)
		_ = unix.Kill(detachedGrandchild, unix.SIGKILL)
		_ = leader.Process.Kill()
		_ = leader.Wait()
	})

	if err := SweepSync(scope, leaderPID, 3*time.Second); err != nil {
		t.Fatalf("SweepSync failed while leader alive: %v", err)
	}
	if rem := Swept(scope, leaderPID); len(rem) != 0 {
		t.Fatalf("Swept non-empty immediately after SweepSync: %v", rem)
	}
	// Detached grandchild was reparented/owned? No, leader is its parent, so both
	// grandchildren may be zombies until leader exits, OR detachedGrandchild is
	// zombie; Swept must ignore zombies and leader itself must still be alive.
	if err := unix.Kill(leaderPID, 0); err != nil {
		t.Fatalf("leader %d should not be killed by SweepSync: %v", leaderPID, err)
	}
}

func TestSweepSyncByPGID(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// Spawn a group leader shell in a new pgid (same session as test) that
	// backgrounds a child in the same pgid and exits, leaving the child with
	// pgid == leaderPGID, sid == testPID, and no MAKO_SCOPE.
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pgid-child")
	readyFile := filepath.Join(dir, "pgid-ready")
	groupLeader := exec.Command("sh", "-c", fmt.Sprintf(`PROCSCOPE_TEST_HELPER=sleep-ignore-hup PROCSCOPE_TEST_READY=%q %q & echo $! > %q`, readyFile, exe, pidFile))
	groupLeader.Env = withoutEnv(os.Environ(), "PROCSCOPE_TEST_HELPER", ScopeEnv)
	groupLeader.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := groupLeader.Start(); err != nil {
		t.Fatal(err)
	}
	leaderPGID := groupLeader.Process.Pid
	if err := groupLeader.Wait(); err != nil {
		t.Fatalf("group leader exited with %v", err)
	}

	var childPID int
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(pidFile); err == nil {
			if n, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
				childPID = n
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	if childPID == 0 {
		t.Fatal("timed out waiting for pgid child pid")
	}
	t.Cleanup(func() {
		_ = unix.Kill(childPID, unix.SIGKILL)
	})
	if !waitReady(readyFile) {
		t.Fatalf("timed out waiting for pgid child %d ready", childPID)
	}

	// Verify child is matched solely by PGID (no MAKO_SCOPE, sid != leaderPGID).
	found := Swept("", leaderPGID)
	matched := false
	for _, p := range found {
		if p == childPID {
			matched = true
		}
	}
	if !matched {
		t.Fatalf("expected child %d to match pgid %d in Swept(%q, %d) = %v", childPID, leaderPGID, "", leaderPGID, found)
	}

	if err := SweepSync("", leaderPGID, 2*time.Second); err != nil {
		t.Fatalf("SweepSync by pgid failed: %v", err)
	}
	assertProcessGone(t, childPID)
}

func TestSweepAsync(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	scope := fmt.Sprintf("test-async-%d", time.Now().UnixNano())
	pidFile := filepath.Join(t.TempDir(), "pids")

	leader := exec.Command(exe)
	leader.Env = append(withoutEnv(os.Environ(), "PROCSCOPE_TEST_HELPER", ScopeEnv),
		"PROCSCOPE_TEST_HELPER=spawn-tree",
		"PROCSCOPE_TEST_PIDFILE="+pidFile,
		"PROCSCOPE_TEST_SCOPE="+scope,
		"PROCSCOPE_TEST_LEADER_HOLD=0",
		ScopeEnv+"="+scope,
	)
	leader.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := leader.Start(); err != nil {
		t.Fatal(err)
	}
	leaderPID := leader.Process.Pid
	sessGrandchild, detachedGrandchild := waitForPIDFile(t, pidFile)
	t.Cleanup(func() {
		_ = unix.Kill(sessGrandchild, unix.SIGKILL)
		_ = unix.Kill(detachedGrandchild, unix.SIGKILL)
	})
	if err := leader.Wait(); err != nil {
		t.Fatalf("leader exited with error: %v", err)
	}

	SweepAsync(scope, leaderPID)

	deadline := time.Now().Add(4 * time.Second)
	for len(Swept(scope, leaderPID)) > 0 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if rem := Swept(scope, leaderPID); len(rem) != 0 {
		t.Fatalf("SweepAsync left processes running: %v", rem)
	}
}

// One pass over the processes gives each scope its own, and none of
// another's.
func TestMembersKeepsScopesApart(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	start := func(scope string) int {
		ready := filepath.Join(dir, scope)
		cmd := exec.Command(exe)
		cmd.Env = append(withoutEnv(os.Environ(), "PROCSCOPE_TEST_HELPER", ScopeEnv),
			"PROCSCOPE_TEST_HELPER=sleep-ignore-hup", "PROCSCOPE_TEST_READY="+ready, ScopeEnv+"="+scope)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		if !waitReady(ready) {
			t.Fatal("helper not ready")
		}
		return cmd.Process.Pid
	}
	a, b := start("members-a-"+strconv.Itoa(os.Getpid())), start("members-b-"+strconv.Itoa(os.Getpid()))
	got := Members([]Scope{{Env: "members-a-" + strconv.Itoa(os.Getpid())}, {Env: "members-b-" + strconv.Itoa(os.Getpid())}, {}})
	if fmt.Sprint(got[0]) != fmt.Sprint([]int{a}) || fmt.Sprint(got[1]) != fmt.Sprint([]int{b}) || len(got[2]) != 0 {
		t.Fatalf("members %v, want [[%d] [%d] []]", got, a, b)
	}
}
