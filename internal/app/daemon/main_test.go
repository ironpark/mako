package daemon

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/dev/zedhost"
	"github.com/ironpark/mako/pkg/fsutil"
)

// noRaceExitSleep starts a shell script line that execs this test binary as
// a helper process, an agent or a hook. A -race binary sleeps
// atexit_sleep_ms, 1s by default, before it exits, and the daemon gives the
// probes it runs such helpers with 2s in all: the sleep alone took half of
// that, and a loaded machine the rest.
const noRaceExitSleep = `GORACE="${GORACE:+$GORACE }atexit_sleep_ms=0" `

var (
	testMainCleanupMu sync.Mutex
	testMainCleanups  []func()
)

// registerTestMainCleanup registers a process-level cleanup function invoked
// by TestMain after m.Run() completes and before os.Exit(code).
func registerTestMainCleanup(fn func()) {
	if fn == nil {
		return
	}
	testMainCleanupMu.Lock()
	testMainCleanups = append(testMainCleanups, fn)
	testMainCleanupMu.Unlock()
}

func runTestMainCleanups() {
	testMainCleanupMu.Lock()
	fns := testMainCleanups
	testMainCleanups = nil
	testMainCleanupMu.Unlock()
	for _, fn := range slices.Backward(fns) {
		fn()
	}
}

// preserveGoCacheEnv resolves and exports GOCACHE and GOMODCACHE before
// TestMain overrides HOME to a temporary directory, ensuring offline
// (GOPROXY=off) `go build` invocations in tests reuse the real module/build
// caches instead of failing on an empty temp HOME.
func preserveGoCacheEnv() {
	needGoCache := os.Getenv("GOCACHE") == ""
	needModCache := os.Getenv("GOMODCACHE") == ""
	if !needGoCache && !needModCache {
		return
	}
	out, err := exec.Command("go", "env", "GOCACHE", "GOMODCACHE").Output()
	if err != nil {
		return
	}
	lines := strings.Split(strings.TrimSpace(strings.ReplaceAll(string(out), "\r\n", "\n")), "\n")
	if needGoCache && len(lines) >= 1 {
		if v := strings.TrimSpace(lines[0]); v != "" {
			_ = os.Setenv("GOCACHE", v)
		}
	}
	if needModCache && len(lines) >= 2 {
		if v := strings.TrimSpace(lines[1]); v != "" {
			_ = os.Setenv("GOMODCACHE", v)
		}
	}
}

// gateACPInitializeFromEnv optionally intercepts the first NDJSON message
// (ACP initialize) on stdin, writes MAKO_TEST_ACP_INIT_READY to signal the
// test, and holds delivery until MAKO_TEST_ACP_INIT_RELEASE appears so tests
// can subscribe to Session.Changed() before the mock ACP initialize response
// is emitted.
func gateACPInitializeFromEnv() {
	readyPath := os.Getenv("MAKO_TEST_ACP_INIT_READY")
	releasePath := os.Getenv("MAKO_TEST_ACP_INIT_RELEASE")
	if readyPath == "" || releasePath == "" {
		return
	}
	realStdin := os.Stdin
	pr, pw, err := os.Pipe()
	if err != nil {
		return
	}
	os.Stdin = pr
	go func() {
		defer pw.Close()
		br := bufio.NewReader(realStdin)
		firstLine, readErr := br.ReadBytes('\n')
		if len(firstLine) > 0 {
			_ = os.WriteFile(readyPath, []byte("ready\n"), 0o600)
			deadline := time.Now().Add(30 * time.Second)
			for time.Now().Before(deadline) {
				if _, err := os.Stat(releasePath); err == nil {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			_, _ = pw.Write(firstLine)
		}
		if readErr == nil {
			_, _ = io.Copy(pw, br)
		}
	}()
}

// quicken shortens what the daemon waits for an agent, which tests of messages
// and prompts would mostly spend waiting, and writes files without a sync.
func quicken() {
	fsutil.DisableSync()
	deliverySettle, deliveryQuiet, deliveryPoll = 200*time.Millisecond, 400*time.Millisecond, 50*time.Millisecond
	offerPoll, offerSettle, offerUnread = 50*time.Millisecond, 600*time.Millisecond, 1500*time.Millisecond
	initialPromptPoll, initialPromptTaken = 20*time.Millisecond, 400*time.Millisecond
	initialPromptIdleSettle, initialPromptShellQuiet = 100*time.Millisecond, 100*time.Millisecond
	initialPromptPasteQuiet, initialPromptQuiet = 200*time.Millisecond, 400*time.Millisecond
	session.ToldSettle = 2 * time.Second
}

// TestMain gives the tests a mako folder of their own: a daemon reads its
// extensions, and compiles them into, the folder MAKO_HOME names, which
// would otherwise be the user's. And a home folder of their own: a daemon
// lets in the keys of the user's ~/.ssh/authorized_keys, and is vouched
// for by the user's SSH key, which would let the tests' daemons in to each
// other and list keys the tests did not.
func TestMain(m *testing.M) {
	if os.Getenv("MAKO_TEST_HOOKMAIN_WORKER") == "1" {
		if HookMain() {
			os.Exit(0)
		}
		if lockDir := os.Getenv("MAKO_TEST_HOOKMAIN_LOCKDIR"); lockDir != "" {
			if _, err := LockDir(lockDir); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(42)
			}
		}
		os.Exit(43)
	}
	if zedhost.MaybeRunWorker() {
		return
	}
	if path := os.Getenv("MAKO_TEST_QUEUE_CODEX"); path != "" {
		runQueueCodex(path)
		os.Exit(0)
	}
	if mode := os.Getenv("MAKO_TEST_ACP_SERVER"); mode != "" {
		gateACPInitializeFromEnv()
		runFakeACPTestServer(mode)
		os.Exit(0)
	}
	if len(os.Args) > 1 && os.Args[1] == agentSecretAskpassArg {
		// The test binary as the askpass mako-secret exec --askpass gives
		// its command, which is this program.
		os.Exit(runAgentSecretAskpass(os.Args[2:], os.Stdout, os.Stderr))
	}
	if value := os.Getenv("MAKO_TEST_SECRET_EXEC"); value != "" {
		// The test binary as mako-secret exec, with value for every secret.
		get := func(string) ([]byte, error) { return []byte(value), nil }
		os.Exit(runSecretExec(os.Args[1:], os.Stdin, os.Stdout, os.Stderr, get))
	}
	if socket := os.Getenv("MAKO_TEST_MCP_EXEC_SOCKET"); socket != "" {
		// The test binary as the agent-mcp-exec launcher an agent starts.
		if err := runAgentMCPExec([]string{socket, os.Getenv("MAKO_TEST_MCP_EXEC_SERVER")}, os.Stderr); err != nil {
			os.Stderr.WriteString("agent-mcp-exec: " + err.Error() + "\n")
			os.Exit(1)
		}
		os.Exit(0)
	}
	preserveGoCacheEnv()
	home, err := os.MkdirTemp("", "mako-daemon-test-")
	if err != nil {
		panic(err)
	}
	user, err := os.MkdirTemp("", "mako-daemon-test-home-")
	if err != nil {
		panic(err)
	}
	os.Setenv("MAKO_HOME", home)
	os.Setenv("HOME", user)
	os.Unsetenv("SSH_AUTH_SOCK")
	quicken()
	code := m.Run()
	runTestMainCleanups()
	os.RemoveAll(home)
	os.RemoveAll(user)
	os.Exit(code)
}
