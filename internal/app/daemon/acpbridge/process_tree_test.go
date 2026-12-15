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
		child.Env = append(os.Environ(), acpTreeTestHelperEnv+"=grandchild")
		if err := child.Start(); err != nil {
			os.Exit(2)
		}
		if pidFile := os.Getenv("MAKO_ACP_TEST_PID_FILE"); pidFile != "" {
			_ = os.WriteFile(pidFile+".tmp", []byte(strconv.Itoa(child.Process.Pid)), 0o600)
			_ = os.Rename(pidFile+".tmp", pidFile)
		}
		fmt.Println(child.Process.Pid)
		if os.Getenv("MAKO_ACP_TEST_EXIT_EARLY") != "" {
			os.Exit(0)
		}
		time.Sleep(time.Minute)
		os.Exit(0)

	case "acp-v1-agent":
		child := exec.Command(os.Args[0], "-test.run=^TestACPProcessTreeHelper$")
		child.Env = append(os.Environ(), acpTreeTestHelperEnv+"=grandchild")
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

	mgr := NewManager(ManagerConfig{
		StaticRuntime: bridgehost.RuntimeConfig{
			ConfigDir: makoHome,
			RunDir:    filepath.Join(makoHome, "run"),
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

	mgr := NewManager(ManagerConfig{
		StaticRuntime: bridgehost.RuntimeConfig{
			ConfigDir: makoHome,
			RunDir:    filepath.Join(makoHome, "run"),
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

	spawnTerm := func(name string) (acp1.TerminalID, int) {
		t.Helper()
		pidFile := filepath.Join(proj, name+".pid")
		resp, err := b.CreateTerminal(t.Context(), &acp1.CreateTerminalRequest{
			SessionID: "acp-s1",
			Command:   os.Args[0],
			Args:      []string{"-test.run=^TestACPProcessTreeHelper$"},
			Cwd:       &proj,
			Env: []acp1.EnvVariable{
				{Name: "TEST_TERM_CASE", Value: name},
			},
		})
		if err != nil {
			t.Fatalf("CreateTerminal(%s): %v", name, err)
		}
		_ = pidFile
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

	// 3. Bridge.Close tears down any remaining client-hosted terminals + grandchildren.
	_, gpid3 := spawnTerm("close")
	if err := b.Close(); err != nil {
		t.Fatalf("Bridge.Close: %v", err)
	}
	waitTestPIDGone(t, gpid3)
}

func acpprotoCacheKeyForTest(cmd []string) string {
	return acpproto.BinaryCacheKey(cmd)
}
