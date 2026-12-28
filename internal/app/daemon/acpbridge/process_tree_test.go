package acpbridge

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/acp-go/acp1"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/acp"
	acpproto "github.com/ironpark/mako/internal/agent/acp/proto"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/daemon/bridgehost"
)

const acpTreeTestHelperEnv = "MAKO_ACPBRIDGE_TREE_HELPER"

func TestACPProcessTreeHelper(t *testing.T) {
	switch os.Getenv(acpTreeTestHelperEnv) {
	case "grandchild":
		time.Sleep(time.Minute)
		os.Exit(0)

	case "terminal-parent":
		child := exec.Command(os.Args[0], "-test.run=^TestACPProcessTreeHelper$")
		child.Env = agent.BuildChildEnv(os.Environ(), map[string]string{acpTreeTestHelperEnv: "grandchild"})
		if os.Getenv("TEST_INHERIT_STDIO") != "" {
			child.Stdout = os.Stdout
			child.Stderr = os.Stderr
		}
		if err := child.Start(); err != nil {
			os.Exit(2)
		}
		fmt.Println(child.Process.Pid)
		if os.Getenv("MAKO_ACP_TEST_EXIT_EARLY") != "" || os.Getenv("TEST_EXIT_EARLY") != "" {
			os.Exit(0)
		}
		time.Sleep(time.Minute)
		os.Exit(0)

	case "acp-v1-agent":
		child := exec.Command(os.Args[0], "-test.run=^TestACPProcessTreeHelper$")
		child.Env = agent.BuildChildEnv(os.Environ(), map[string]string{acpTreeTestHelperEnv: "grandchild"})
		if os.Getenv("MAKO_ACP_TEST_INHERIT_STDERR") != "" {
			child.Stderr = os.Stderr
		}
		if os.Getenv("MAKO_ACP_TEST_INHERIT_STDOUT") != "" {
			child.Stdout = os.Stdout
		}
		if err := child.Start(); err != nil {
			os.Exit(2)
		}
		if pidDir := os.Getenv("MAKO_ACP_TEST_PID_DIR"); pidDir != "" {
			name := fmt.Sprintf("grandchild-%d-%d.pid", time.Now().UnixNano(), child.Process.Pid)
			_ = os.WriteFile(filepath.Join(pidDir, name), []byte(strconv.Itoa(child.Process.Pid)), 0o600)
		}
		sc := bufio.NewScanner(os.Stdin)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		for sc.Scan() {
			raw := bytes.TrimSpace(sc.Bytes())
			if len(raw) == 0 {
				continue
			}
			var req struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
				Params struct {
					ProtocolVersion int `json:"protocolVersion"`
				} `json:"params"`
			}
			if json.Unmarshal(raw, &req) != nil || len(req.ID) == 0 {
				continue
			}
			switch req.Method {
			case "initialize":
				if req.Params.ProtocolVersion != 1 {
					// Strict v1 rejection; deliberately ignore stdin EOF afterwards to
					// verify tree teardown kills both this process and its grandchild.
					fmt.Printf(`{"jsonrpc":"2.0","id":%s,"error":{"code":-32602,"message":"only protocolVersion 1 supported"}}`+"\n", string(req.ID))
					time.Sleep(time.Minute)
					os.Exit(0)
				}
				fmt.Printf(`{"jsonrpc":"2.0","id":%s,"result":{"protocolVersion":1,"agentCapabilities":{"loadSession":false}}}`+"\n", string(req.ID))
			case "session/new":
				fmt.Printf(`{"jsonrpc":"2.0","id":%s,"result":{"sessionId":"sess-tree-1"}}`+"\n", string(req.ID))
				if os.Getenv("MAKO_ACP_TEST_EXIT_EARLY") != "" {
					// Write a final stdout notification right before exiting while the
					// grandchild still holds inherited stderr (and/or stdout) open.
					fmt.Printf(`{"jsonrpc":"2.0","method":"session/update","params":{"sessionId":"sess-tree-1","update":{"sessionUpdate":"agent_message_chunk","content":{"type":"text","text":"final-before-early-exit"}}}}` + "\n")
					os.Exit(0)
				}
			default:
				fmt.Printf(`{"jsonrpc":"2.0","id":%s,"result":{}}`+"\n", string(req.ID))
			}
		}
		// Deliberately hang after stdin closes so Bridge.Close must kill the tree.
		time.Sleep(time.Minute)
		os.Exit(0)
	}
}

func waitTestPIDGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for testProcessAlive(pid) {
		if time.Now().After(deadline) {
			t.Fatalf("descendant pid %d leaked after tree teardown", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func readRecordedPIDs(t *testing.T, dir string) []int {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var pids []int
	for _, e := range entries {
		raw, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
		if err != nil {
			t.Fatalf("parse pid in %s: %v", e.Name(), err)
		}
		pids = append(pids, pid)
	}
	return pids
}

func TestDirectACPSubprocessAndFallbackProbeCleanGrandchildren(t *testing.T) {
	makoHome := t.TempDir()
	t.Setenv("MAKO_HOME", makoHome)
	proj := t.TempDir()
	pidDir := t.TempDir()

	cmd := []string{os.Args[0], "-test.run=^TestACPProcessTreeHelper$", "--", "unique-tree-probe"}
	acpVersionCache.Delete(acpprotoCacheKeyForTest(cmd))

	mgr := newTestManager(t, ManagerConfig{
		StaticRuntime: bridgehost.RuntimeConfig{
			ConfigDir: makoHome,
			RunDir:    func() (string, error) { return filepath.Join(makoHome, "run"), nil },
		},
	})
	b := mgr.NewBridge(BridgeOptions{
		SessionID: "sess-tree",
		AgentName: "tree-agent",
		Project:   proj,
		Launch: agentspec.Launch{
			Launch: agent.Launch{
				Command: cmd,
				Env: map[string]string{
					acpTreeTestHelperEnv:    "acp-v1-agent",
					"MAKO_ACP_TEST_PID_DIR": pidDir,
				},
			},
			Protocol: agentspec.ProtocolACP,
			ACP:      &agentspec.ACPSettings{Version: agentspec.ACPVersionAuto},
		},
	})
	t.Cleanup(func() { _ = b.Close() })

	ra, ver, err := b.SpawnAndInitialize(b.ctx, agentspec.ACPVersionAuto, false, false)
	if err != nil {
		t.Fatalf("SpawnAndInitialize: %v", err)
	}
	b.agent = ra
	b.protoVersion = ver
	if ver != "v1" {
		t.Fatalf("negotiated version = %q, want v1", ver)
	}

	pids := readRecordedPIDs(t, pidDir)
	for _, pid := range pids {
		pid := pid
		t.Cleanup(func() {
			if p, err := os.FindProcess(pid); err == nil {
				_ = p.Kill()
			}
		})
	}
	if len(pids) != 2 {
		t.Fatalf("expected 2 spawned probe grandchildren (v2 probe + v1 fallback), got %v", pids)
	}

	// The rejected v2 probe's grandchild must already be reaped; the active v1
	// agent's grandchild must still be alive until Close.
	aliveCount := 0
	var activeGrandchild int
	for _, pid := range pids {
		if testProcessAlive(pid) {
			aliveCount++
			activeGrandchild = pid
		}
	}
	if aliveCount != 1 {
		t.Fatalf("expected exactly 1 live grandchild after fallback, alive=%d pids=%v", aliveCount, pids)
	}

	if err := b.Close(); err != nil {
		t.Fatalf("Bridge.Close: %v", err)
	}
	for _, pid := range pids {
		waitTestPIDGone(t, pid)
	}
	waitTestPIDGone(t, activeGrandchild)
}

func TestV1ClientTerminalKillAndReleaseCleanGrandchildren(t *testing.T) {
	makoHome := t.TempDir()
	t.Setenv("MAKO_HOME", makoHome)
	proj := t.TempDir()

	mgr := newTestManager(t, ManagerConfig{
		StaticRuntime: bridgehost.RuntimeConfig{
			ConfigDir: makoHome,
			RunDir:    func() (string, error) { return filepath.Join(makoHome, "run"), nil },
		},
	})
	b := mgr.NewBridge(BridgeOptions{
		SessionID: "sess-term-tree",
		AgentName: "term-agent",
		Project:   proj,
		Launch: agentspec.Launch{
			Launch: agent.Launch{
				Command: []string{os.Args[0]},
				Env: map[string]string{
					acpTreeTestHelperEnv: "terminal-parent",
				},
			},
			Protocol:   agentspec.ProtocolACP,
			Permission: agentspec.PermissionYOLO,
			ACP:        &agentspec.ACPSettings{Version: agentspec.ACPVersion1, AllowTerminal: true},
		},
	})
	t.Cleanup(func() { _ = b.Close() })

	spawnTerm := func(name string, extraEnv ...acp1.EnvVariable) (acp1.TerminalID, int) {
		t.Helper()
		envVars := append([]acp1.EnvVariable{{Name: "TEST_TERM_CASE", Value: name}}, extraEnv...)
		resp, err := b.CreateTerminal(t.Context(), &acp1.CreateTerminalRequest{
			SessionID: "acp-s1",
			Command:   os.Args[0],
			Args:      []string{"-test.run=^TestACPProcessTreeHelper$"},
			Cwd:       &proj,
			Env:       envVars,
		})
		if err != nil {
			t.Fatalf("CreateTerminal(%s): %v", name, err)
		}
		var grandchildPID int
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			outResp, err := b.terminalOutput(t.Context(), &acp1.TerminalOutputRequest{
				SessionID:  "acp-s1",
				TerminalID: resp.TerminalID,
			})
			if err == nil {
				if line := strings.TrimSpace(outResp.Output); line != "" {
					if pid, perr := strconv.Atoi(strings.Fields(line)[0]); perr == nil && pid > 0 {
						grandchildPID = pid
						break
					}
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
		if grandchildPID <= 0 {
			t.Fatalf("CreateTerminal(%s) did not print grandchild PID", name)
		}
		t.Cleanup(func() {
			if p, err := os.FindProcess(grandchildPID); err == nil {
				_ = p.Kill()
			}
		})
		if !testProcessAlive(grandchildPID) {
			t.Fatalf("grandchild %d not alive before teardown", grandchildPID)
		}
		return resp.TerminalID, grandchildPID
	}

	// 1. terminal/kill tears down the entire terminal process tree including grandchildren.
	tid1, gpid1 := spawnTerm("kill")
	if _, err := b.killTerminal(t.Context(), &acp1.KillTerminalRequest{
		SessionID:  "acp-s1",
		TerminalID: tid1,
	}); err != nil {
		t.Fatalf("killTerminal: %v", err)
	}
	waitTestPIDGone(t, gpid1)
	if _, err := b.ReleaseTerminal(t.Context(), &acp1.ReleaseTerminalRequest{
		SessionID:  "acp-s1",
		TerminalID: tid1,
	}); err != nil {
		t.Fatalf("ReleaseTerminal(tid1): %v", err)
	}

	// 2. terminal/release directly tears down a running terminal process tree + grandchildren.
	tid2, gpid2 := spawnTerm("release")
	if _, err := b.ReleaseTerminal(t.Context(), &acp1.ReleaseTerminalRequest{
		SessionID:  "acp-s1",
		TerminalID: tid2,
	}); err != nil {
		t.Fatalf("ReleaseTerminal(tid2): %v", err)
	}
	waitTestPIDGone(t, gpid2)

	// 3. Early-exiting parent (MAKO_ACP_TEST_EXIT_EARLY / TEST_EXIT_EARLY) whose
	// grandchild holds inherited stdout+stderr open: orphan pipe-holding
	// subprocesses are terminated promptly before reaping (NOT deferred until
	// ReleaseTerminal), exit code 0 is preserved, and subsequent killTerminal /
	// ReleaseTerminal calls send ZERO post-reap -pid signals.
	b.terminalWaitDelay = 100 * time.Millisecond
	tidEarly, gpidEarly := spawnTerm("early-exit",
		acp1.EnvVariable{Name: "TEST_INHERIT_STDIO", Value: "1"},
		acp1.EnvVariable{Name: "TEST_EXIT_EARLY", Value: "1"},
	)
	b.mu.RLock()
	mtEarly := b.terms[tidEarly]
	b.mu.RUnlock()
	if mtEarly == nil {
		t.Fatal("missing managed terminal entry for tidEarly")
	}
	waitResp, err := b.WaitForTerminalExit(t.Context(), &acp1.WaitForTerminalExitRequest{
		SessionID:  "acp-s1",
		TerminalID: tidEarly,
	})
	if err != nil {
		t.Fatalf("WaitForTerminalExit(early-exit): %v", err)
	}
	if waitResp.ExitCode == nil || *waitResp.ExitCode != 0 {
		t.Fatalf("WaitForTerminalExit(early-exit) code = %v, want 0", waitResp.ExitCode)
	}
	// Orphan grandchild holding stdio MUST already be gone before kill/release!
	waitTestPIDGone(t, gpidEarly)
	signalsAfterReap := mtEarly.tree.PIDSignalsSent()

	if _, err := b.killTerminal(t.Context(), &acp1.KillTerminalRequest{
		SessionID:  "acp-s1",
		TerminalID: tidEarly,
	}); err != nil {
		t.Fatalf("killTerminal(tidEarly): %v", err)
	}
	if _, err := b.ReleaseTerminal(t.Context(), &acp1.ReleaseTerminalRequest{
		SessionID:  "acp-s1",
		TerminalID: tidEarly,
	}); err != nil {
		t.Fatalf("ReleaseTerminal(tidEarly): %v", err)
	}
	mtEarly.tree.Kill(nil, 0)
	if got := mtEarly.tree.PIDSignalsSent(); got != signalsAfterReap {
		t.Fatalf("post-reap terminal PIDSignalsSent = %d, want %d (must never signal -pid after Wait)", got, signalsAfterReap)
	}

	// 4. Bridge.Close tears down any remaining client-hosted terminals + grandchildren.
	_, gpid3 := spawnTerm("close")
	if err := b.Close(); err != nil {
		t.Fatalf("Bridge.Close: %v", err)
	}
	waitTestPIDGone(t, gpid3)
}

func TestDirectACPSubprocessEarlyExitWithInheritedStderrDoesNotDeadlock(t *testing.T) {
	makoHome := t.TempDir()
	t.Setenv("MAKO_HOME", makoHome)
	proj := t.TempDir()

	for _, tc := range []struct {
		name          string
		inheritStdout bool
	}{
		{name: "grandchild_holds_stderr", inheritStdout: false},
		{name: "grandchild_holds_stderr_and_stdout", inheritStdout: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pidDir := t.TempDir()
			cmd := []string{os.Args[0], "-test.run=^TestACPProcessTreeHelper$", "--", "early-exit-" + tc.name}
			acpVersionCache.Delete(acpprotoCacheKeyForTest(cmd))

			env := map[string]string{
				acpTreeTestHelperEnv:           "acp-v1-agent",
				"MAKO_ACP_TEST_PID_DIR":        pidDir,
				"MAKO_ACP_TEST_EXIT_EARLY":     "1",
				"MAKO_ACP_TEST_INHERIT_STDERR": "1",
			}
			if tc.inheritStdout {
				env["MAKO_ACP_TEST_INHERIT_STDOUT"] = "1"
			}

			convID := bridgehost.NewUUID()
			logPath := acp.LogPath(makoHome, convID)
			mgr := newTestManager(t, ManagerConfig{
				StaticRuntime: bridgehost.RuntimeConfig{
					ConfigDir: makoHome,
					RunDir:    func() (string, error) { return filepath.Join(makoHome, "run"), nil },
				},
			})
			b := mgr.NewBridge(BridgeOptions{
				SessionID:      "sess-early-" + tc.name,
				AgentName:      "early-tree-agent",
				Project:        proj,
				ConversationID: convID,
				TranscriptPath: logPath,
				Launch: agentspec.Launch{
					Launch: agent.Launch{
						Command: cmd,
						Env:     env,
					},
					Protocol: agentspec.ProtocolACP,
					ACP:      &agentspec.ACPSettings{Version: agentspec.ACPVersion1},
				},
			})
			b.pendingTranscript.Store(true)
			t.Cleanup(func() { _ = b.Close() })

			ra, ver, err := b.SpawnAndInitialize(b.ctx, agentspec.ACPVersion1, false, false)
			if err != nil {
				t.Fatalf("SpawnAndInitialize: %v", err)
			}
			b.applyMu.Lock()
			b.agent = ra
			b.protoVersion = ver
			b.applyMu.Unlock()

			pids := readRecordedPIDs(t, pidDir)
			for _, pid := range pids {
				pid := pid
				t.Cleanup(func() {
					if p, err := os.FindProcess(pid); err == nil {
						_ = p.Kill()
					}
				})
			}
			if len(pids) != 1 {
				t.Fatalf("expected 1 grandchild PID, got %v", pids)
			}
			writer, err := acp.OpenWriter(logPath, convID, "sess-tree-1", proj, "early-tree-agent", ver)
			if err != nil {
				t.Fatalf("OpenWriter: %v", err)
			}
			b.publishTranscriptWriter(writer)
			b.StartLoops()

			// openOrResumeSession triggers session/new, after which the child writes
			// a final session/update chunk and exits immediately while its grandchild
			// still holds inherited stderr (and stdout) open.
			if err := b.openOrResumeSession(t.Context(), nil, "", false); err != nil {
				t.Fatalf("openOrResumeSession: %v", err)
			}

			select {
			case <-b.procExited:
			case <-time.After(5 * time.Second):
				t.Fatal("watchProcess deadlocked after ACP child exited with grandchild holding inherited pipe open")
			}

			for _, pid := range pids {
				waitTestPIDGone(t, pid)
			}

			b.mu.RLock()
			exitCode := b.exitedCode
			dp := b.directProc
			b.mu.RUnlock()
			if exitCode != 0 {
				t.Fatalf("exitedCode = %d, want 0", exitCode)
			}
			var directSignalsAfterReap int64
			if dp != nil {
				<-dp.Exited()
				directSignalsAfterReap = dp.tree.PIDSignalsSent()
			}

			closeDone := make(chan error, 1)
			go func() { closeDone <- b.Close() }()
			select {
			case cerr := <-closeDone:
				if cerr != nil {
					t.Fatalf("Bridge.Close: %v", cerr)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("Bridge.Close deadlocked")
			}
			if dp != nil {
				dp.Kill(0)
				dp.tree.Kill(nil, 0)
				if got := dp.tree.PIDSignalsSent(); got != directSignalsAfterReap {
					t.Fatalf("post-reap directProc PIDSignalsSent = %d, want %d", got, directSignalsAfterReap)
				}
			}

			rawLog, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatalf("ReadFile(%s): %v", logPath, err)
			}
			if !strings.Contains(string(rawLog), "final-before-early-exit") {
				t.Fatalf("final stdout frame truncated before EOF drain: got %q", string(rawLog))
			}
		})
	}
}

func acpprotoCacheKeyForTest(cmd []string) string {
	return acpproto.BinaryCacheKey(cmd)
}
