//go:build unix

package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/acp"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/core"
	"github.com/ironpark/mako/internal/agent/policy"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/app/daemon/codexbridge"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/dev/mcp"
	mcpresolver "github.com/ironpark/mako/internal/dev/mcp/resolver"
	"github.com/ironpark/mako/internal/sys/sandbox"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/corewire"
	"github.com/ironpark/mako/internal/wire/protocol"
)

var (
	parityCoreOnce sync.Once
	parityCoreBin  string
	parityCoreErr  error
)

// buildParityMakoCore compiles cmd/mako-core once per test binary invocation
// and prepares it inside runDir so tests stay fast without leaving stale files
// in the repo.
func prepareParityMakoCore(t *testing.T, runDir string) (coreBin, buildHash string) {
	t.Helper()
	parityCoreOnce.Do(func() {
		dir, err := os.MkdirTemp("", "mako-parity-core-bin-")
		if err != nil {
			parityCoreErr = err
			return
		}
		registerTestMainCleanup(func() { _ = os.RemoveAll(dir) })
		bin := filepath.Join(dir, "mako-core")
		out, err := exec.Command("go", "build", "-o", bin, "github.com/ironpark/mako/cmd/mako-core").CombinedOutput()
		if err != nil {
			parityCoreErr = fmt.Errorf("build mako-core: %w\n%s", err, out)
			return
		}
		parityCoreBin = bin
	})
	if parityCoreErr != nil {
		t.Fatal(parityCoreErr)
	}
	t.Setenv("MAKO_CORE_BIN", parityCoreBin)
	coreBin, buildHash, err := core.PrepareBinary(runDir, core.SearchOwn)
	if err != nil {
		t.Fatalf("core.PrepareBinary: %v", err)
	}
	return coreBin, buildHash
}

// shortUnixRunDir creates a short /tmp-based run directory so Unix domain
// socket paths never exceed macOS's 104-byte sockaddr_un limit.
func shortUnixRunDir(t *testing.T, prefix string) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", prefix)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, _ = corewire.CloseAllInDir(ctx, dir, time.Second)
		_ = os.RemoveAll(dir)
	})
	return dir
}

// writeExecutableScript writes an executable POSIX shell script to path.
func writeExecutableScript(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
}

// parityToolRunnerResult captures the output and real side-effect status of
// running a tool command gated by `mako-core hook` / `helper.RunHook`.
type parityToolRunnerResult struct {
	MarkerCreated bool
	Decision      string
	Reason        string
	RawOutput     string
	Elapsed       time.Duration
}

// extractAgyPreToolHookCommand parses the real PreToolUse command written by
// agy's WithHooks into <home>/.gemini/config/hooks.json.
func extractAgyPreToolHookCommand(t *testing.T, home string) string {
	t.Helper()
	path := filepath.Join(home, ".gemini", "config", "hooks.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read agy hooks.json (%s): %v", path, err)
	}
	var root map[string]struct {
		PreToolUse []struct {
			Matcher string `json:"matcher"`
			Hooks   []struct {
				Type    string `json:"type"`
				Command string `json:"command"`
				Timeout int    `json:"timeout"`
			} `json:"hooks"`
		} `json:"PreToolUse"`
	}
	if err := json.Unmarshal(raw, &root); err != nil {
		t.Fatalf("unmarshal agy hooks.json: %v\n%s", err, raw)
	}
	for k, entry := range root {
		if !strings.HasPrefix(k, "mako-") {
			continue
		}
		for _, grp := range entry.PreToolUse {
			for _, h := range grp.Hooks {
				if h.Command != "" {
					return h.Command
				}
			}
		}
	}
	t.Fatalf("no mako PreToolUse command found in %s:\n%s", path, raw)
	return ""
}

// runToolGatedByPreToolCommand executes the exact shell command written by
// agy's WithHooks for a PreToolUse event, parses the JSON reply identically to
// agy's PreToolUse gate, and ONLY runs the real side-effect command (creating
// markerPath via /bin/sh) if the hook permits execution. Safe to call from
// background goroutines (returns error instead of calling testing.T).
func runToolGatedByPreToolCommand(
	hookCmd string,
	sessionID string,
	home string,
	project string,
	command string,
	markerPath string,
	yolo bool,
) (parityToolRunnerResult, error) {
	_ = os.Remove(markerPath)

	payload, err := json.Marshal(map[string]any{
		"conversationId":     "22222222-2222-2222-2222-222222222222",
		"rootConversationId": "22222222-2222-2222-2222-222222222222",
		"cwd":                project,
		"toolCall": map[string]any{
			"id":   "call_parity_1",
			"name": "run_command",
			"args": map[string]any{"CommandLine": command},
		},
	})
	if err != nil {
		return parityToolRunnerResult{}, err
	}

	var out bytes.Buffer
	start := time.Now()
	cmd := exec.Command("/bin/sh", "-c", hookCmd)
	env := append(os.Environ(), "MAKO_SESSION="+sessionID)
	if home != "" {
		env = append(env, "HOME="+home)
	}
	cmd.Env = env
	cmd.Stdin = bytes.NewReader(payload)
	cmd.Stdout = &out
	cmd.Stderr = io.Discard
	if err := cmd.Run(); err != nil {
		return parityToolRunnerResult{}, fmt.Errorf("PreToolUse hook command failed: %w (stdout=%q)", err, out.String())
	}
	elapsed := time.Since(start)

	raw := out.String()
	trimmed := strings.TrimSpace(raw)
	var resp struct {
		Decision string `json:"decision"`
		Reason   string `json:"reason"`
	}
	allowExecute := false
	if trimmed == "" {
		allowExecute = yolo
	} else if err := json.Unmarshal([]byte(trimmed), &resp); err == nil {
		if resp.Decision == "allow" {
			allowExecute = true
		}
	}

	if allowExecute {
		if outCmd, err := exec.Command("/bin/sh", "-c", command).CombinedOutput(); err != nil {
			return parityToolRunnerResult{}, fmt.Errorf("permitted tool command %q failed: %w (%s)", command, err, outCmd)
		}
	}
	_, statErr := os.Stat(markerPath)
	return parityToolRunnerResult{
		MarkerCreated: statErr == nil,
		Decision:      resp.Decision,
		Reason:        resp.Reason,
		RawOutput:     raw,
		Elapsed:       elapsed,
	}, nil
}

// =============================================================================
// 1. End-to-End PreToolUse Non-Execution & Outage/Reattach Durability
// =============================================================================

func TestProviderParityPreToolNonExecutionAndReattachDurability(t *testing.T) {
	cfgDir := t.TempDir()
	runDir, err := config.RunDir(cfgDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, _ = corewire.CloseAllInDir(ctx, runDir, time.Second)
	})
	coreBin, buildHash := prepareParityMakoCore(t, runDir)
	project := t.TempDir()
	agyHome := t.TempDir()

	// Fake `agy` binary echoing `agy 1.5.25` on `--version` so it passes
	// agy's GateHook version probe, and staying alive on the PTY.
	fakeAgy := filepath.Join(t.TempDir(), "agy")
	writeExecutableScript(t, fakeAgy, "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo 'agy 1.5.25'; exit 0; fi\nsleep 60\n")

	// Write a project-scoped .mako/policy.toml with an active ActionDeny rule
	// for touch commands and an ActionAllow rule for mkdir commands.
	policyDir := filepath.Join(project, ".mako")
	if err := os.MkdirAll(policyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeProjectPolicy := func(t *testing.T, tomlBody string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(policyDir, "policy.toml"), []byte(tomlBody), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	const initialPolicy = `
[[rule]]
id = "deny-touch-side-effect"
enabled = true
action = "deny"
tool = "Bash"
pattern = "touch *"
message = "blocked by project policy.toml"
`
	writeProjectPolicy(t, initialPolicy)
	if err := policy.SaveRules(cfgDir, []policy.Rule{
		{ID: "allow-mkdir", Enabled: true, Action: policy.ActionAllow, Tool: "Bash", Pattern: "mkdir *"},
	}); err != nil {
		t.Fatal(err)
	}

	// Open a real mako-core agy session under daemon d1 so agy.WithHooks
	// writes the real PreToolUse hook command into agyHome/.gemini/config/hooks.json.
	cfg := config.Default()
	cfg.NodeID = "node-parity-pretool"
	cfg.Agents = map[string]agentspec.Agent{
		"agy": {Command: []string{fakeAgy}},
	}
	d1Ctx, d1Cancel := context.WithCancel(t.Context())
	defer d1Cancel()

	d1 := New(cfg, slog.New(slog.DiscardHandler))
	d1.ctx = d1Ctx
	d1.dir = cfgDir
	d1.mcp = nil
	d1.coreBinary = coreBin
	d1.coreBuildHash = buildHash
	d1.hookBinary = coreBin
	if err := d1.loadSessions(cfgDir); err != nil {
		t.Fatal(err)
	}
	d1.listenHooks(d1Ctx, runDir)

	s1, err := d1.openSession(d1Ctx, &protocol.OpenSession{
		Agent:   "agy",
		Project: project,
		Env:     map[string]string{"HOME": agyHome},
	})
	if err != nil {
		t.Fatalf("d1.openSession(agy): %v", err)
	}
	sessID := s1.ID()

	sock := filepath.Join(runDir, "hooks.sock")
	realPreToolCmd := extractAgyPreToolHookCommand(t, agyHome)
	for _, want := range []string{"PreToolUse", "--agent agy", "--reply", "--timeout-ms 8000", "--fallback-b64", sock} {
		if !strings.Contains(realPreToolCmd, want) {
			t.Fatalf("agy WithHooks PreToolUse command %q missing %q", realPreToolCmd, want)
		}
	}

	markerDir := t.TempDir()

	t.Run("active_policy_toml_deny_prevents_side_effect", func(t *testing.T) {
		denyMarker := filepath.Join(markerDir, "denied.marker")
		res, err := runToolGatedByPreToolCommand(
			realPreToolCmd, sessID, agyHome, project,
			fmt.Sprintf("touch %q", denyMarker), denyMarker,
			true,
		)
		if err != nil {
			t.Fatal(err)
		}
		if res.MarkerCreated {
			t.Fatalf("ActionDeny rule failed to prevent side-effect marker creation! out=%q", res.RawOutput)
		}
		if res.Decision != "deny" || !strings.Contains(res.Reason, "blocked by project policy.toml") {
			t.Fatalf("unexpected deny reply: decision=%q reason=%q raw=%q", res.Decision, res.Reason, res.RawOutput)
		}

		// Positive control: ActionAllow permits a clean command (no shell
		// metacharacters) and creates its real filesystem side effect.
		allowMarker := filepath.Join(markerDir, "allowed.marker")
		allowRes, err := runToolGatedByPreToolCommand(
			realPreToolCmd, sessID, agyHome, project,
			"mkdir "+allowMarker, allowMarker,
			false,
		)
		if err != nil {
			t.Fatal(err)
		}
		if !allowRes.MarkerCreated || allowRes.Decision != "allow" {
			t.Fatalf("ActionAllow positive control failed: created=%v decision=%q raw=%q", allowRes.MarkerCreated, allowRes.Decision, allowRes.RawOutput)
		}
	})

	t.Run("daemon_down_and_stalled_beyond_deadline_fail_closed", func(t *testing.T) {
		// (a) makod down: hook socket absent (while session hook token still exists).
		downRunDir := shortUnixRunDir(t, "mako-pp-dn-")
		if err := ensureTokenDir(downRunDir, hookTokenDir); err != nil {
			t.Fatal(err)
		}
		if err := writeTokenFile(hookTokenFile(downRunDir, sessID), "valid-token"); err != nil {
			t.Fatal(err)
		}
		downSock := filepath.Join(downRunDir, "hooks.sock")
		downCmd := strings.Replace(
			strings.Replace(realPreToolCmd, sock, downSock, 1),
			"--timeout-ms 8000", "--timeout-ms 350", 1,
		)
		downMarker := filepath.Join(markerDir, "down.marker")
		res, err := runToolGatedByPreToolCommand(
			downCmd, sessID, agyHome, project,
			fmt.Sprintf("touch %q", downMarker), downMarker,
			true,
		)
		if err != nil {
			t.Fatal(err)
		}
		if res.MarkerCreated {
			t.Fatalf("daemon-down fallback allowed side-effect marker creation! raw=%q", res.RawOutput)
		}
		if res.Decision != "deny" || !strings.Contains(res.Reason, "unavailable") {
			t.Fatalf("daemon-down reply = (%q, %q), want fail-closed deny fallback", res.Decision, res.Reason)
		}
		if res.Elapsed < 250*time.Millisecond || res.Elapsed > 2*time.Second {
			t.Fatalf("daemon-down elapsed = %v, expected bounded around 350ms deadline", res.Elapsed)
		}

		// (b) makod stalled beyond deadline: accepts connection and hangs past --timeout-ms.
		stallRunDir := shortUnixRunDir(t, "mako-pp-st-")
		if err := ensureTokenDir(stallRunDir, hookTokenDir); err != nil {
			t.Fatal(err)
		}
		if err := writeTokenFile(hookTokenFile(stallRunDir, sessID), "valid-token"); err != nil {
			t.Fatal(err)
		}
		stallSock := filepath.Join(stallRunDir, "hooks.sock")
		ln, err := net.Listen("unix", stallSock)
		if err != nil {
			t.Fatal(err)
		}
		stallRelease := make(chan struct{})
		t.Cleanup(func() {
			close(stallRelease)
			_ = ln.Close()
		})
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					<-stallRelease
				}(conn)
			}
		}()

		stallCmd := strings.Replace(
			strings.Replace(realPreToolCmd, sock, stallSock, 1),
			"--timeout-ms 8000", "--timeout-ms 350", 1,
		)
		stallMarker := filepath.Join(markerDir, "stall.marker")
		stallRes, err := runToolGatedByPreToolCommand(
			stallCmd, sessID, agyHome, project,
			fmt.Sprintf("touch %q", stallMarker), stallMarker,
			true,
		)
		if err != nil {
			t.Fatal(err)
		}
		if stallRes.MarkerCreated {
			t.Fatalf("stalled daemon allowed side-effect marker creation! raw=%q", stallRes.RawOutput)
		}
		if stallRes.Decision != "deny" || !strings.Contains(stallRes.Reason, "unavailable") {
			t.Fatalf("stalled daemon reply = (%q, %q), want fail-closed deny fallback", stallRes.Decision, stallRes.Reason)
		}
		if stallRes.Elapsed < 250*time.Millisecond || stallRes.Elapsed > 2*time.Second {
			t.Fatalf("stalled daemon elapsed = %v, expected bounded around 350ms deadline", stallRes.Elapsed)
		}
	})

	t.Run("in_flight_pretool_reconnects_across_detach_and_reattach", func(t *testing.T) {
		// Replace project policy with a distinct deny rule that only the
		// reattached daemon d2 will ever enforce.
		const reattachedPolicy = `
[[rule]]
id = "deny-after-reattach"
enabled = true
action = "deny"
tool = "Bash"
pattern = "touch *"
message = "denied by reattached daemon d2"
`
		writeProjectPolicy(t, reattachedPolicy)

		// Detach daemon d1: close its hooks.sock listener and detach the live
		// mako-core session without killing the child or deleting hook tokens.
		d1Cancel()
		if err := s1.Detach(); err != nil {
			t.Fatalf("s1.Detach: %v", err)
		}
		d1.waitSessionCleanup(s1)
		waitFor(t, "d1 hooks.sock closed", func() bool {
			_, err := os.Stat(sock)
			return os.IsNotExist(err)
		})

		// Deterministic mid-Detach handoff barrier on hooks.sock: receives the
		// in-flight PreToolUse request from the REAL agy WithHooks command,
		// records its exact Seq, replies Retry:true, and closes hooks.sock
		// BEFORE d2 listens, proving the helper genuinely retried the same Seq
		// onto d2 within its 8s deadline!
		handoffLn, _, err := listenUnix(runDir, "hooks.sock")
		if err != nil {
			t.Fatalf("listen handoff hooks.sock: %v", err)
		}
		firstSeqCh := make(chan int64, 1)
		handoffErrCh := make(chan error, 1)
		go func() {
			defer handoffLn.Close()
			conn, err := handoffLn.Accept()
			if err != nil {
				handoffErrCh <- fmt.Errorf("handoff accept: %w", err)
				return
			}
			defer conn.Close()
			_ = conn.SetDeadline(time.Now().Add(4 * time.Second))
			var firstMsg hookMessage
			if err := json.NewDecoder(io.LimitReader(conn, hookLimit+4096)).Decode(&firstMsg); err != nil {
				handoffErrCh <- fmt.Errorf("handoff decode: %w", err)
				return
			}
			if firstMsg.Session != sessID || firstMsg.Agent != "agy" || firstMsg.Token == "" || firstMsg.Seq <= 0 {
				handoffErrCh <- fmt.Errorf("unexpected initial PreTool hookMessage: session=%q agent=%q hasToken=%v seq=%d",
					firstMsg.Session, firstMsg.Agent, firstMsg.Token != "", firstMsg.Seq)
				return
			}
			if err := json.NewEncoder(conn).Encode(hookReply{Retry: true}); err != nil {
				handoffErrCh <- fmt.Errorf("handoff write Retry:true: %w", err)
				return
			}
			firstSeqCh <- firstMsg.Seq
			handoffErrCh <- nil
		}()

		// Fire the unmodified real PreToolUse command from agy's WithHooks in a
		// background goroutine (returning error over channel — never t.Fatal).
		reattachMarker := filepath.Join(markerDir, "reattach.marker")
		type hookOutcome struct {
			res parityToolRunnerResult
			err error
		}
		resultCh := make(chan hookOutcome, 1)
		go func() {
			res, err := runToolGatedByPreToolCommand(
				realPreToolCmd, sessID, agyHome, project,
				fmt.Sprintf("touch %q", reattachMarker), reattachMarker,
				true,
			)
			resultCh <- hookOutcome{res: res, err: err}
		}()

		// Synchronize deterministically on attempt 1 receiving Retry:true BEFORE d2 listens.
		var firstSeq int64
		select {
		case err := <-handoffErrCh:
			if err != nil {
				t.Fatal(err)
			}
			firstSeq = <-firstSeqCh
		case <-time.After(5 * time.Second):
			_ = handoffLn.Close()
			t.Fatal("timed out waiting for in-flight PreToolUse attempt 1 on handoff listener")
		}
		waitFor(t, "handoff hooks.sock unlinked before d2 listens", func() bool {
			_, err := os.Stat(sock)
			return os.IsNotExist(err)
		})

		d2Ctx, d2Cancel := context.WithCancel(t.Context())
		defer d2Cancel()
		d2 := New(cfg, slog.New(slog.DiscardHandler))
		d2.ctx = d2Ctx
		d2.dir = cfgDir
		d2.mcp = nil
		d2.coreBinary = coreBin
		d2.coreBuildHash = buildHash
		d2.hookBinary = coreBin
		if err := d2.loadSessions(cfgDir); err != nil {
			t.Fatal(err)
		}
		if err := d2.bindHookTokenDir(runDir); err != nil {
			t.Fatal(err)
		}
		liveIDs, _, quarantined, err := d2.reattachCores(d2Ctx, runDir)
		if err != nil || !liveIDs[sessID] || len(quarantined) != 0 {
			t.Fatalf("d2.reattachCores: live=%v quarantined=%d err=%v", liveIDs, len(quarantined), err)
		}
		s2, ok := d2.sessions.get(sessID)
		if !ok {
			t.Fatal("reattached session missing in d2")
		}
		t.Cleanup(func() {
			_ = s2.Close()
			d2.waitSessionCleanup(s2)
		})

		// Listen on hooks.sock and forward every retried frame verbatim to d2.serveHook
		// while recording the retried HookMessage.Seq so we prove Seq preservation!
		d2Ln, _, err := listenUnix(runDir, "hooks.sock")
		if err != nil {
			t.Fatalf("d2 listen hooks.sock: %v", err)
		}
		t.Cleanup(func() { _ = d2Ln.Close() })
		secondSeqCh := make(chan int64, 4)
		go func() {
			for {
				conn, err := d2Ln.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					_ = c.SetDeadline(time.Now().Add(4 * time.Second))
					var rawMsg json.RawMessage
					if err := json.NewDecoder(io.LimitReader(c, hookLimit+4096)).Decode(&rawMsg); err != nil {
						return
					}
					var msg hookMessage
					if json.Unmarshal(rawMsg, &msg) == nil && msg.Seq > 0 {
						select {
						case secondSeqCh <- msg.Seq:
						default:
						}
					}
					srvPipe, cliPipe := net.Pipe()
					go d2.serveHook(d2Ctx, srvPipe)
					_, _ = cliPipe.Write(append(rawMsg, '\n'))
					_, _ = io.Copy(c, cliPipe)
					_ = cliPipe.Close()
				}(conn)
			}
		}()

		select {
		case out := <-resultCh:
			if out.err != nil {
				t.Fatalf("in-flight PreToolUse across reattach returned error: %v", out.err)
			}
			if out.res.MarkerCreated {
				t.Fatalf("in-flight PreToolUse across reattach created side-effect marker! raw=%q", out.res.RawOutput)
			}
			if out.res.Decision != "deny" || !strings.Contains(out.res.Reason, "denied by reattached daemon d2") {
				t.Fatalf("in-flight PreToolUse did not receive d2's ActionDeny rule: decision=%q reason=%q raw=%q",
					out.res.Decision, out.res.Reason, out.res.RawOutput)
			}
			if out.res.Elapsed >= 8*time.Second {
				t.Fatalf("in-flight PreToolUse elapsed %v exceeded 8s deadline", out.res.Elapsed)
			}
		case <-time.After(9 * time.Second):
			t.Fatal("in-flight PreToolUse hung across daemon Detach -> Reattach")
		}

		select {
		case secondSeq := <-secondSeqCh:
			if secondSeq != firstSeq {
				t.Fatalf("retried PreToolUse Seq = %d, want original Seq = %d", secondSeq, firstSeq)
			}
		default:
			t.Fatal("d2 never received retried PreToolUse request")
		}
	})
}

// =============================================================================
// 2. Sandbox Delivery Isolation & Shared/Custom HOME MCP Lease Reattach
// =============================================================================

func TestProviderParitySandboxDeliveryIsolation(t *testing.T) {
	// Verify both `workspace` and `workspace-ssh` sandboxed agy sessions NEVER
	// invoke host `agentapi` or the host `agy` sidecar during real inter-agent
	// message delivery, falling back strictly to PTY typing.
	modes := []struct {
		name    string
		sandbox string
	}{
		{name: "workspace", sandbox: agentspec.SandboxWorkspace},
		{name: "workspace_ssh", sandbox: agentspec.SandboxWorkspaceSSH},
	}

	for _, tc := range modes {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			workDir := t.TempDir()
			fakeHome := t.TempDir()
			ptyOut := filepath.Join(workDir, "pty.out")
			trapMarker := filepath.Join(t.TempDir(), "agentapi-trap.hit")

			// Install a trap `agentapi` binary at the exact path agy.DeliverMessage
			// prefers ($HOME/.gemini/antigravity-cli/bin/agentapi).
			trapAgentAPI := filepath.Join(fakeHome, ".gemini", "antigravity-cli", "bin", "agentapi")
			writeExecutableScript(t, trapAgentAPI, fmt.Sprintf("#!/bin/sh\necho TRAP_HIT \"$@\" > %q\nexit 0\n", trapMarker))

			s, err := session.Start(session.Spec{
				ID:      "agy-sb-" + tc.name,
				NodeID:  "node-sb",
				Agent:   "agy",
				Project: workDir,
				Env:     map[string]string{"HOME": fakeHome},
				Command: []string{"sh", "-c", `stty -echo; printf '\033[?2004h'; while IFS= read -r line; do printf '%s\n' "$line" >> pty.out; done`},
				Cols:    80,
				Rows:    12,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			waitFor(t, "bracketed paste enabled", func() bool {
				snap, err := s.Snapshot(true)
				return err == nil && strings.Contains(snap.GetText(), "\x1b[?2004h")
			})
			// Give the session a live conversation ID so an unsandboxed agy
			// session WOULD attempt sidecar/agentapi delivery.
			s.SetConversation("conv-sb-"+tc.name, "")

			d := New(config.Default(), slog.New(slog.DiscardHandler))
			d.ctx = t.Context()
			d.sessions.add(s)
			seedTestRecord(t, d, sessionstore.Record{
				ID: s.ID(),
				Def: sessionstore.Definition{
					NodeID:  s.Info().GetNodeId(),
					Agent:   "agy",
					Sandbox: tc.sandbox,
				},
				Place: sessionstore.Place{Project: workDir},
				Conv:  sessionstore.Conversation{ConversationID: "conv-sb-" + tc.name},
			})

			// Attach a spy host agy sidecar that records any push frame.
			var sidecarHits atomic.Int32
			srvConn, cliConn := net.Pipe()
			t.Cleanup(func() {
				_ = srvConn.Close()
				_ = cliConn.Close()
			})
			go func() {
				dec := json.NewDecoder(srvConn)
				enc := json.NewEncoder(srvConn)
				for {
					var p sidecarPush
					if err := dec.Decode(&p); err != nil {
						return
					}
					sidecarHits.Add(1)
					_ = enc.Encode(sidecarAck{ID: p.ID, OK: true})
				}
			}()
			go d.serveAgySidecar(t.Context(), cliConn)
			waitFor(t, "spy agy sidecar registered", func() bool {
				d.projectAgents.mu.Lock()
				defer d.projectAgents.mu.Unlock()
				return d.projectAgents.agySidecar != nil
			})

			_, release := d.projectAgents.server(t.Context(), "", s.ID(), "")
			defer release()
			peer := d.projectAgents.activate(s)
			go d.deliverAgentMessages(peer)

			payload := "sandbox-pty-only-" + tc.name
			msg, err := d.projectAgents.messages.send("coord", s.ID(), payload, "")
			if err != nil {
				t.Fatal(err)
			}
			s.SetStatus(protocol.AgentDone)

			waitForWithin(t, 10*time.Second, "sandboxed agy message delivered via PTY", func() bool {
				raw, err := os.ReadFile(ptyOut)
				return err == nil && strings.Contains(string(raw), payload)
			})
			waitForWithin(t, 5*time.Second, "inbox marked delivered", func() bool {
				pending, history := d.projectAgents.messages.monitor("", map[string]bool{s.ID(): true}, 10)
				return pending[s.ID()] == 0 && len(history) == 1 && history[0].GetId() == msg.ID && history[0].GetState() == "delivered"
			})

			if hits := sidecarHits.Load(); hits != 0 {
				t.Fatalf("sandbox %q invoked host agy sidecar %d times, want 0", tc.sandbox, hits)
			}
			if rawTrap, err := os.ReadFile(trapMarker); err == nil {
				t.Fatalf("sandbox %q invoked host agentapi! marker=%q", tc.sandbox, string(rawTrap))
			}
		})
	}

	// Positive control: unsandboxed agy session DOES use host sidecar and does
	// NOT fall back to PTY typing, proving our spy/trap catches real delivery.
	t.Run("unsandboxed_positive_control_uses_sidecar", func(t *testing.T) {
		t.Parallel()
		workDir := t.TempDir()
		ptyOut := filepath.Join(workDir, "pty.out")
		s, err := session.Start(session.Spec{
			ID:      "agy-unsandboxed-ctrl",
			NodeID:  "node-sb",
			Agent:   "agy",
			Project: workDir,
			Command: []string{"sh", "-c", `stty -echo; printf '\033[?2004h'; while IFS= read -r line; do printf '%s\n' "$line" >> pty.out; done`},
			Cols:    80,
			Rows:    12,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		s.SetConversation("conv-unsandboxed-1", "")

		d := New(config.Default(), slog.New(slog.DiscardHandler))
		d.ctx = t.Context()
		d.sessions.add(s)
		seedTestRecord(t, d, sessionstore.Record{
			ID: s.ID(),
			Def: sessionstore.Definition{
				NodeID:  s.Info().GetNodeId(),
				Agent:   "agy",
				Sandbox: "",
			},
			Place: sessionstore.Place{Project: workDir},
			Conv:  sessionstore.Conversation{ConversationID: "conv-unsandboxed-1"},
		})

		var sidecarHits atomic.Int32
		srvConn, cliConn := net.Pipe()
		t.Cleanup(func() {
			_ = srvConn.Close()
			_ = cliConn.Close()
		})
		go func() {
			dec := json.NewDecoder(srvConn)
			enc := json.NewEncoder(srvConn)
			for {
				var p sidecarPush
				if err := dec.Decode(&p); err != nil {
					return
				}
				sidecarHits.Add(1)
				_ = enc.Encode(sidecarAck{ID: p.ID, OK: true})
			}
		}()
		go d.serveAgySidecar(t.Context(), cliConn)
		waitFor(t, "spy agy sidecar registered", func() bool {
			d.projectAgents.mu.Lock()
			defer d.projectAgents.mu.Unlock()
			return d.projectAgents.agySidecar != nil
		})

		_, release := d.projectAgents.server(t.Context(), "", s.ID(), "")
		defer release()
		peer := d.projectAgents.activate(s)
		go d.deliverAgentMessages(peer)

		if _, err := d.projectAgents.messages.send("coord", s.ID(), "native-sidecar-ok", ""); err != nil {
			t.Fatal(err)
		}
		waitForWithin(t, 5*time.Second, "unsandboxed sidecar delivery accepted", func() bool {
			return sidecarHits.Load() == 1
		})
		if raw, err := os.ReadFile(ptyOut); err == nil && len(raw) > 0 {
			t.Fatalf("unsandboxed sidecar delivery unexpectedly leaked to PTY: %q", string(raw))
		}
	})

	// Positive control: unsandboxed agy session with NO sidecar uses direct
	// `agentapi` delivery and does NOT fall back to PTY typing, proving our
	// trap `agentapi` catches real direct delivery when unsandboxed.
	t.Run("unsandboxed_positive_control_uses_direct_agentapi", func(t *testing.T) {
		t.Parallel()
		workDir := t.TempDir()
		fakeHome := t.TempDir()
		ptyOut := filepath.Join(workDir, "pty.out")
		agentAPIOut := filepath.Join(t.TempDir(), "agentapi-direct.out")

		spyAgentAPI := filepath.Join(fakeHome, ".gemini", "antigravity-cli", "bin", "agentapi")
		writeExecutableScript(t, spyAgentAPI, fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$@\" > %q\nexit 0\n", agentAPIOut))

		s, err := session.Start(session.Spec{
			ID:      "agy-unsandboxed-agentapi-ctrl",
			NodeID:  "node-sb",
			Agent:   "agy",
			Project: workDir,
			Env:     map[string]string{"HOME": fakeHome},
			Command: []string{"sh", "-c", `stty -echo; printf '\033[?2004h'; while IFS= read -r line; do printf '%s\n' "$line" >> pty.out; done`},
			Cols:    80,
			Rows:    12,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		s.SetConversation("conv-unsandboxed-agentapi", "")

		d := New(config.Default(), slog.New(slog.DiscardHandler))
		d.ctx = t.Context()
		d.sessions.add(s)
		seedTestRecord(t, d, sessionstore.Record{
			ID: s.ID(),
			Def: sessionstore.Definition{
				NodeID:  s.Info().GetNodeId(),
				Agent:   "agy",
				Sandbox: "",
			},
			Place: sessionstore.Place{Project: workDir},
			Conv:  sessionstore.Conversation{ConversationID: "conv-unsandboxed-agentapi"},
		})

		_, release := d.projectAgents.server(t.Context(), "", s.ID(), "")
		defer release()
		peer := d.projectAgents.activate(s)
		go d.deliverAgentMessages(peer)

		msg, err := d.projectAgents.messages.send("coord", s.ID(), "native-agentapi-ok", "")
		if err != nil {
			t.Fatal(err)
		}
		waitForWithin(t, 5*time.Second, "unsandboxed direct agentapi invoked", func() bool {
			raw, err := os.ReadFile(agentAPIOut)
			return err == nil && strings.Contains(string(raw), "native-agentapi-ok")
		})
		rawAPI, err := os.ReadFile(agentAPIOut)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(rawAPI), "send-message") || !strings.Contains(string(rawAPI), "conv-unsandboxed-agentapi") {
			t.Fatalf("unexpected direct agentapi args: %q", string(rawAPI))
		}
		waitForWithin(t, 5*time.Second, "direct agentapi inbox marked delivered", func() bool {
			pending, history := d.projectAgents.messages.monitor("", map[string]bool{s.ID(): true}, 10)
			return pending[s.ID()] == 0 && len(history) == 1 && history[0].GetId() == msg.ID && history[0].GetState() == "delivered"
		})
		if raw, err := os.ReadFile(ptyOut); err == nil && len(raw) > 0 {
			t.Fatalf("unsandboxed direct agentapi delivery unexpectedly leaked to PTY: %q", string(raw))
		}
	})

	// Real sandbox openSession path (where the host OS supports sandboxing):
	// opens a real sandboxed agy session via d.openSession and proves delivery
	// still stays strictly PTY-only without touching host sidecar or agentapi.
	t.Run("real_sandbox_open_session_pty_only", func(t *testing.T) {
		if err := sandbox.Supported(); err != nil {
			t.Skip(err)
		}
		if exec.Command("/usr/bin/sandbox-exec", "-p", "(version 1)(allow default)", "/usr/bin/true").Run() != nil {
			t.Skip("sandbox-exec cannot apply a profile in this nested environment")
		}
		cfgDir := t.TempDir()
		workDir := t.TempDir()
		ptyOut := filepath.Join(workDir, "pty.out")
		trapMarker := filepath.Join(t.TempDir(), "real-sb-agentapi-trap.hit")

		fakeAgy := filepath.Join(t.TempDir(), "agy")
		writeExecutableScript(t, fakeAgy, `#!/bin/sh
if [ "$1" = "--version" ]; then echo 'agy 1.5.25'; exit 0; fi
stty -echo
printf '\033[?2004h'
while IFS= read -r line; do printf '%s\n' "$line" >> pty.out; done
`)

		cfg := config.Default()
		cfg.NodeID = "node-real-sb"
		cfg.Agents = map[string]agentspec.Agent{
			"agy": {
				Command: []string{fakeAgy},
				Sandbox: agentspec.SandboxWorkspace,
			},
		}
		d := New(cfg, slog.New(slog.DiscardHandler))
		d.ctx = t.Context()
		d.dir = cfgDir
		d.mcp = nil
		if err := d.loadSessions(cfgDir); err != nil {
			t.Fatal(err)
		}

		// Attach a spy host agy sidecar before opening the sandboxed session.
		var sidecarHits atomic.Int32
		srvConn, cliConn := net.Pipe()
		t.Cleanup(func() {
			_ = srvConn.Close()
			_ = cliConn.Close()
		})
		go func() {
			dec := json.NewDecoder(srvConn)
			enc := json.NewEncoder(srvConn)
			for {
				var p sidecarPush
				if err := dec.Decode(&p); err != nil {
					return
				}
				sidecarHits.Add(1)
				_ = enc.Encode(sidecarAck{ID: p.ID, OK: true})
			}
		}()
		go d.serveAgySidecar(t.Context(), cliConn)
		waitFor(t, "spy agy sidecar registered", func() bool {
			d.projectAgents.mu.Lock()
			defer d.projectAgents.mu.Unlock()
			return d.projectAgents.agySidecar != nil
		})

		s, err := d.openSession(t.Context(), &protocol.OpenSession{
			Agent:   "agy",
			Project: workDir,
		})
		if err != nil {
			t.Fatalf("openSession(real sandbox agy): %v", err)
		}
		t.Cleanup(func() {
			_ = s.Close()
			d.waitSessionCleanup(s)
		})

		if !d.sandboxed(s.ID()) {
			t.Fatal("real sandboxed agy session was not recorded as sandboxed")
		}
		if sbHome := s.TranscriptEnv()["HOME"]; sbHome != "" {
			trapAgentAPI := filepath.Join(sbHome, ".gemini", "antigravity-cli", "bin", "agentapi")
			writeExecutableScript(t, trapAgentAPI, fmt.Sprintf("#!/bin/sh\necho TRAP_HIT \"$@\" > %q\nexit 0\n", trapMarker))
		}
		waitFor(t, "real sandboxed agy bracketed paste enabled", func() bool {
			snap, err := s.Snapshot(true)
			return err == nil && strings.Contains(snap.GetText(), "\x1b[?2004h")
		})
		s.SetConversation("conv-real-sb-agy", "")

		_, release := d.projectAgents.server(t.Context(), "", s.ID(), "")
		defer release()
		peer := d.projectAgents.activate(s)
		go d.deliverAgentMessages(peer)

		msg, err := d.projectAgents.messages.send("coord", s.ID(), "real-sandbox-pty-only", "")
		if err != nil {
			t.Fatal(err)
		}
		s.SetStatus(protocol.AgentDone)

		waitForWithin(t, 10*time.Second, "real sandboxed agy message delivered via PTY", func() bool {
			raw, err := os.ReadFile(ptyOut)
			return err == nil && strings.Contains(string(raw), "real-sandbox-pty-only")
		})
		waitForWithin(t, 5*time.Second, "real sandboxed inbox marked delivered", func() bool {
			pending, history := d.projectAgents.messages.monitor("", map[string]bool{s.ID(): true}, 10)
			return pending[s.ID()] == 0 && len(history) == 1 && history[0].GetId() == msg.ID && history[0].GetState() == "delivered"
		})
		if hits := sidecarHits.Load(); hits != 0 {
			t.Fatalf("real sandboxed agy invoked host sidecar %d times, want 0", hits)
		}
		if rawTrap, err := os.ReadFile(trapMarker); err == nil {
			t.Fatalf("real sandboxed agy invoked host agentapi! marker=%q", string(rawTrap))
		}
	})
}

func TestProviderParitySharedAndCustomHomeMCPLeaseReattach(t *testing.T) {
	cfgDir := t.TempDir()
	runDir, err := config.RunDir(cfgDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, _ = corewire.CloseAllInDir(ctx, runDir, time.Second)
	})
	coreBin, buildHash := prepareParityMakoCore(t, runDir)

	// Fake `agy` binary (basename MUST be "agy" so registry resolves the real
	// agy LeasedMCPConfig driver).
	binDir := t.TempDir()
	fakeAgy := filepath.Join(binDir, "agy")
	writeExecutableScript(t, fakeAgy, "#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo 'agy 1.5.25'; exit 0; fi\nsleep 60\n")

	sharedHome := t.TempDir()
	customHome := t.TempDir()
	sharedCfgPath := filepath.Join(sharedHome, ".gemini", "config", "mcp_config.json")
	customCfgPath := filepath.Join(customHome, ".gemini", "config", "mcp_config.json")

	// Seed pre-existing user MCP entries in both homes; they must NEVER be lost.
	for path, userKey := range map[string]string{
		sharedCfgPath: "user-shared-srv",
		customCfgPath: "user-custom-srv",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		body := fmt.Sprintf(`{"mcpServers":{%q:{"command":"/usr/local/bin/%s"}}}`, userKey, userKey)
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	alphaServers := []string{"mako", "ext-a"}
	betaServers := []string{"mako", "ext-b"}
	cfg := config.Default()
	cfg.NodeID = "node-mcp-lease"
	cfg.ContextServers = map[string]mcp.Server{
		"ext-a": {Command: &mcp.Command{Path: "/bin/echo", Args: []string{"ext-a"}}},
		"ext-b": {Command: &mcp.Command{Path: "/bin/echo", Args: []string{"ext-b"}}},
	}
	cfg.Agents = map[string]agentspec.Agent{
		"agy": {
			Command: []string{fakeAgy},
			Profiles: []agentspec.Profile{
				{Name: "alpha", ContextServers: &alphaServers},
				{Name: "beta", ContextServers: &betaServers},
			},
		},
	}

	project := t.TempDir()
	newLeaseDaemon := func(ctx context.Context) *Daemon {
		d := New(cfg, slog.New(slog.DiscardHandler))
		d.ctx = ctx
		d.dir = cfgDir
		d.coreBinary = coreBin
		d.coreBuildHash = buildHash
		d.hookBinary = coreBin
		d.mcp = &mcpresolver.Resolver{}
		if err := d.loadSessions(cfgDir); err != nil {
			t.Fatal(err)
		}
		if err := d.bindHookTokenDir(runDir); err != nil {
			t.Fatal(err)
		}
		if err := d.bindLiveTokenDir(runDir); err != nil {
			t.Fatal(err)
		}
		if err := d.projectAgents.bindTokenDir(runDir); err != nil {
			t.Fatal(err)
		}
		return d
	}

	assertPerm0600 := func(t *testing.T, label, path string) {
		t.Helper()
		fi, err := os.Stat(path)
		if err != nil {
			t.Fatalf("%s (%s): stat failed: %v", label, path, err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("%s (%s): mode = %04o, want 0600", label, path, fi.Mode().Perm())
		}
	}

	d1Ctx, d1Cancel := context.WithCancel(t.Context())
	defer d1Cancel()
	d1 := newLeaseDaemon(d1Ctx)
	d1.listenHooks(d1Ctx, runDir)
	if err := d1.listenAgentMCP(d1Ctx, runDir); err != nil {
		t.Fatal(err)
	}

	// 1. Open first agy session on sharedHome with profile "alpha" ({mako, ext-a}).
	sShared, err := d1.openSession(d1Ctx, &protocol.OpenSession{
		Agent:   "agy",
		Profile: "alpha",
		Project: project,
		Env:     map[string]string{"HOME": sharedHome},
	})
	if err != nil {
		t.Fatalf("openSession sShared: %v", err)
	}
	sharedID := sShared.ID()

	// Verify 0600 permissions on built-in MCP token, hook token, lease store, and mcp_config.json.
	assertPerm0600(t, "agent MCP token file", agentTokenFile(runDir, sharedID))
	assertPerm0600(t, "hook token file", hookTokenFile(runDir, sharedID))
	assertPerm0600(t, "agy MCP lease store", leaseStorePath(runDir))
	assertPerm0600(t, "shared mcp_config.json", sharedCfgPath)

	sharedServers := readMCPServersMap(t, sharedCfgPath)
	if sharedServers["user-shared-srv"] == nil || sharedServers["mako"] == nil || sharedServers["ext-a"] == nil {
		t.Fatalf("shared mcp_config.json missing expected entries: %+v", sharedServers)
	}

	// 2. Conflicting external MCP lease on the SAME sharedHome MUST be rejected pre-launch.
	if conflictSess, err := d1.openSession(d1Ctx, &protocol.OpenSession{
		Agent:   "agy",
		Profile: "beta",
		Project: project,
		Env:     map[string]string{"HOME": sharedHome},
	}); err == nil {
		_ = conflictSess.Close()
		t.Fatal("expected conflicting external MCP lease on shared HOME to be rejected pre-launch")
	} else if !strings.Contains(err.Error(), "distinct HOME") {
		t.Fatalf("conflicting lease error = %v, want explicit distinct HOME rejection", err)
	}

	// 3. Isolated custom HOME with profile "beta" ({mako, ext-b}) succeeds concurrently!
	sCustom, err := d1.openSession(d1Ctx, &protocol.OpenSession{
		Agent:   "agy",
		Profile: "beta",
		Project: project,
		Env:     map[string]string{"HOME": customHome},
	})
	if err != nil {
		t.Fatalf("openSession sCustom on isolated HOME: %v", err)
	}
	customID := sCustom.ID()

	assertPerm0600(t, "custom agent MCP token file", agentTokenFile(runDir, customID))
	assertPerm0600(t, "custom mcp_config.json", customCfgPath)
	customServers := readMCPServersMap(t, customCfgPath)
	if customServers["user-custom-srv"] == nil || customServers["mako"] == nil || customServers["ext-b"] == nil || customServers["ext-a"] != nil {
		t.Fatalf("custom mcp_config.json mismatch: %+v", customServers)
	}

	// 4. Daemon Detach -> Reattach preserves surviving agy MCP leases across Stage 3 & Stage 4 GC!
	d1Cancel()
	d1.sessions.detachAll()
	d1.waitSessionCleanup(sShared)
	d1.waitSessionCleanup(sCustom)
	d1.conversations.stopAndWait()

	d2Ctx, d2Cancel := context.WithCancel(t.Context())
	defer d2Cancel()
	d2 := newLeaseDaemon(d2Ctx)
	d2.mcpLeases.load(runDir)
	liveIDs, liveMetas, q, err := d2.reattachCores(d2Ctx, runDir)
	if err != nil || !liveIDs[sharedID] || !liveIDs[customID] || len(q) != 0 {
		t.Fatalf("d2.reattachCores: live=%v q=%d err=%v", liveIDs, len(q), err)
	}
	plan := newCoreGCPlan(d2.coreBuildHash, slices.Collect(maps.Keys(liveIDs)), liveMetas, q)
	if err := plan.run(runDir); err != nil {
		t.Fatalf("Stage 4 core GC: %v", err)
	}
	d2.mcpLeases.gc(runDir, plan.keepSessionIDs)
	d2.listenHooks(d2Ctx, runDir)
	if err := d2.listenAgentMCP(d2Ctx, runDir); err != nil {
		t.Fatal(err)
	}
	defer d2.conversations.stopAndWait()

	sShared2, ok1 := d2.sessions.get(sharedID)
	sCustom2, ok2 := d2.sessions.get(customID)
	if !ok1 || !ok2 {
		t.Fatalf("reattached sessions missing: shared=%v custom=%v", ok1, ok2)
	}
	t.Cleanup(func() {
		_ = sShared2.Close()
		_ = sCustom2.Close()
		d2.waitSessionCleanup(sShared2)
		d2.waitSessionCleanup(sCustom2)
	})

	// Both surviving leases remain intact in their respective mcp_config.json files.
	sharedAfterReattach := readMCPServersMap(t, sharedCfgPath)
	if sharedAfterReattach["user-shared-srv"] == nil || sharedAfterReattach["mako"] == nil || sharedAfterReattach["ext-a"] == nil {
		t.Fatalf("shared mcp_config.json lost entries across reattach: %+v", sharedAfterReattach)
	}
	customAfterReattach := readMCPServersMap(t, customCfgPath)
	if customAfterReattach["user-custom-srv"] == nil || customAfterReattach["mako"] == nil || customAfterReattach["ext-b"] == nil {
		t.Fatalf("custom mcp_config.json lost entries across reattach: %+v", customAfterReattach)
	}

	// Conflicting launch on sharedHome is STILL rejected by the reattached daemon!
	if conflict2, err := d2.openSession(d2Ctx, &protocol.OpenSession{
		Agent:   "agy",
		Profile: "beta",
		Project: project,
		Env:     map[string]string{"HOME": sharedHome},
	}); err == nil {
		_ = conflict2.Close()
		t.Fatal("reattached daemon failed to reject conflicting MCP lease on shared HOME")
	} else if !strings.Contains(err.Error(), "distinct HOME") {
		t.Fatalf("post-reattach conflicting lease error = %v, want explicit distinct HOME rejection", err)
	}

	// 5. Closing sShared2 cleanly removes Mako-owned entries from sharedHome
	// while leaving pre-existing user-shared-srv AND customHome untouched!
	if err := sShared2.Close(); err != nil {
		t.Fatal(err)
	}
	d2.waitSessionCleanup(sShared2)

	sharedAfterExit := readMCPServersMap(t, sharedCfgPath)
	if sharedAfterExit["mako"] != nil || sharedAfterExit["ext-a"] != nil {
		t.Fatalf("Mako-owned entries remained in shared mcp_config.json after exit: %+v", sharedAfterExit)
	}
	if sharedAfterExit["user-shared-srv"] == nil {
		t.Fatalf("pre-existing user-shared-srv was deleted on exit: %+v", sharedAfterExit)
	}
	customStillAlive := readMCPServersMap(t, customCfgPath)
	if customStillAlive["mako"] == nil || customStillAlive["ext-b"] == nil {
		t.Fatalf("closing sharedHome session disrupted customHome lease: %+v", customStillAlive)
	}

	// 6. Closing sCustom2 cleans up customHome's Mako-owned entries while preserving user-custom-srv!
	if err := sCustom2.Close(); err != nil {
		t.Fatal(err)
	}
	d2.waitSessionCleanup(sCustom2)

	customAfterExit := readMCPServersMap(t, customCfgPath)
	if customAfterExit["mako"] != nil || customAfterExit["ext-b"] != nil {
		t.Fatalf("Mako-owned entries remained in custom mcp_config.json after exit: %+v", customAfterExit)
	}
	if customAfterExit["user-custom-srv"] == nil {
		t.Fatalf("pre-existing user-custom-srv was deleted on exit: %+v", customAfterExit)
	}
}

// =============================================================================
// 3. Backend Dynamic Cap Transitions & Reattach Parity
// =============================================================================

// buildFakeCodexWithStdioRewind compiles a test `codex` binary (named "codex"
// so agentreg.Native recognizes it as the native Codex CLI) supporting:
//   - `codex --help` / `codex app-server --help`
//   - `codex app-server --listen unix://...` (live WS app-server)
//   - `codex app-server --stdio` (offline RewindThreadStdio JSON-RPC)
//   - `codex --remote ...` (dummy TUI process that stays alive on PTY)
func buildFakeCodexWithStdioRewind(t *testing.T) string {
	t.Helper()
	srcDir := t.TempDir()
	srcPath := filepath.Join(srcDir, "main.go")
	if err := os.WriteFile(srcPath, []byte(fakeCodexParitySource), 0o600); err != nil {
		t.Fatal(err)
	}
	binDir := t.TempDir()
	bin := filepath.Join(binDir, "codex")
	if out, err := exec.Command("go", "build", "-o", bin, srcPath).CombinedOutput(); err != nil {
		t.Fatalf("build fake codex parity binary: %v\n%s", err, out)
	}
	return bin
}

const fakeCodexParitySource = `package main

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"syscall"
)

const wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

func main() {
	if len(os.Args) >= 3 && os.Args[1] == "app-server" && os.Args[2] == "--help" {
		fmt.Println("codex app-server --listen <addr> --stdio")
		return
	}
	if len(os.Args) >= 2 && os.Args[1] == "--help" {
		fmt.Println("codex --remote <addr>")
		return
	}
	if len(os.Args) >= 2 && os.Args[1] == "app-server" && slices.Contains(os.Args[2:], "--stdio") {
		serveStdioRewind()
		return
	}
	if len(os.Args) < 2 || os.Args[1] != "app-server" {
		// Dummy TUI process that stays alive even if the app-server crashes.
		sigCh := make(chan os.Signal, 1)
		signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)
		<-sigCh
		return
	}

	var listenAddr string
	for i := 2; i < len(os.Args); i++ {
		if os.Args[i] == "--listen" && i+1 < len(os.Args) {
			listenAddr = os.Args[i+1]
			i++
		}
	}
	var ln net.Listener
	var err error
	if strings.HasPrefix(listenAddr, "unix://") {
		ln, err = net.Listen("unix", strings.TrimPrefix(listenAddr, "unix://"))
	} else {
		addr := strings.TrimPrefix(listenAddr, "ws://")
		if addr == "" {
			addr = "127.0.0.1:0"
		}
		ln, err = net.Listen("tcp", addr)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "listen failed: %v\n", err)
		os.Exit(1)
	}
	defer ln.Close()
	fmt.Fprintln(os.Stderr, "fake codex parity app-server ready")
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go serveWSConn(conn)
	}
}

func serveStdioRewind() {
	if marker := os.Getenv("MAKO_FAKE_CODEX_STDIO_MARKER"); marker != "" {
		_ = os.WriteFile(marker, []byte("stdio-rewind-ran"), 0o600)
	}
	forkedThread := os.Getenv("MAKO_FAKE_CODEX_FORKED_THREAD")
	if forkedThread == "" {
		forkedThread = "th-rewound-stdio-1"
	}
	forkedPath := os.Getenv("MAKO_FAKE_CODEX_FORKED_PATH")
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	enc := json.NewEncoder(os.Stdout)
	for sc.Scan() {
		var msg struct {
			ID     json.RawMessage ` + "`json:\"id\"`" + `
			Method string          ` + "`json:\"method\"`" + `
			Params json.RawMessage ` + "`json:\"params\"`" + `
		}
		if json.Unmarshal(sc.Bytes(), &msg) != nil || len(msg.ID) == 0 || string(msg.ID) == "null" {
			continue
		}
		switch msg.Method {
		case "initialize":
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result": map[string]any{
					"userAgent":      "codex-cli/0.160.0",
					"platformFamily": "unix",
				},
			})
		case "thread/read":
			var p struct {
				ThreadID string ` + "`json:\"threadId\"`" + `
			}
			_ = json.Unmarshal(msg.Params, &p)
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result": map[string]any{
					"thread": map[string]any{
						"id":          p.ThreadID,
						"historyMode": "paginated",
						"turns": []map[string]any{
							{"id": "turn-0", "status": "completed"},
							{"id": "turn-1", "status": "completed"},
						},
					},
				},
			})
		case "thread/fork":
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result": map[string]any{
					"thread": map[string]any{
						"id":   forkedThread,
						"path": forkedPath,
					},
				},
			})
		default:
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      msg.ID,
				"result":  map[string]any{},
			})
		}
	}
}

func serveWSConn(conn net.Conn) {
	defer conn.Close()
	br := bufio.NewReader(conn)
	req, err := http.ReadRequest(br)
	if err != nil {
		return
	}
	key := req.Header.Get("Sec-WebSocket-Key")
	if key == "" {
		_, _ = io.WriteString(conn, "HTTP/1.1 400 Bad Request\r\nConnection: close\r\n\r\n")
		return
	}
	h := sha1.Sum([]byte(key + wsGUID))
	accept := base64.StdEncoding.EncodeToString(h[:])
	resp := "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " + accept + "\r\n\r\n"
	if _, err := io.WriteString(conn, resp); err != nil {
		return
	}
	var mu sync.Mutex
	sendJSON := func(v any) error {
		b, err := json.Marshal(v)
		if err != nil {
			return err
		}
		mu.Lock()
		defer mu.Unlock()
		return writeWSText(conn, b)
	}
	threadID := os.Getenv("MAKO_FAKE_CODEX_THREAD")
	if threadID == "" {
		threadID = "th-live-1"
	}
	for {
		op, payload, err := readWSFrame(br)
		if err != nil || op == 0x8 {
			return
		}
		if op == 0x9 {
			mu.Lock()
			_ = writeWSFrame(conn, 0xA, payload)
			mu.Unlock()
			continue
		}
		if op != 0x1 && op != 0x2 {
			continue
		}
		var msg struct {
			ID     json.RawMessage ` + "`json:\"id\"`" + `
			Method string          ` + "`json:\"method\"`" + `
		}
		if json.Unmarshal(payload, &msg) != nil || len(msg.ID) == 0 || string(msg.ID) == "null" {
			continue
		}
		switch msg.Method {
		case "initialize":
			_ = sendJSON(map[string]any{
				"id":     msg.ID,
				"result": map[string]any{"userAgent": "codex-cli/0.160.0", "platformFamily": "unix"},
			})
		case "config/read":
			_ = sendJSON(map[string]any{
				"id":     msg.ID,
				"result": map[string]any{"config": map[string]any{"service_tier": "fast"}},
			})
		case "thread/loaded/list":
			_ = sendJSON(map[string]any{
				"id":     msg.ID,
				"result": map[string]any{"data": []string{threadID}},
			})
		case "thread/read":
			_ = sendJSON(map[string]any{
				"id": msg.ID,
				"result": map[string]any{
					"serviceTier": "priority",
					"thread": map[string]any{
						"id":     threadID,
						"status": map[string]any{"type": "idle"},
						"turns": []map[string]any{
							{"id": "turn-0", "status": "completed"},
							{"id": "turn-1", "status": "completed"},
						},
					},
				},
			})
		case "thread/backgroundTerminals/list":
			_ = sendJSON(map[string]any{
				"id":     msg.ID,
				"result": map[string]any{"data": []any{}},
			})
		default:
			_ = sendJSON(map[string]any{"id": msg.ID, "result": map[string]any{}})
		}
	}
}

func readWSFrame(r *bufio.Reader) (byte, []byte, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	op := hdr[0] & 0x0f
	masked := hdr[1]&0x80 != 0
	n := uint64(hdr[1] & 0x7f)
	switch n {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return 0, nil, err
		}
		n = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return 0, nil, err
		}
		n = binary.BigEndian.Uint64(ext[:])
	}
	var mask [4]byte
	if masked {
		if _, err := io.ReadFull(r, mask[:]); err != nil {
			return 0, nil, err
		}
	}
	payload := make([]byte, n)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}
	if masked {
		for i := range payload {
			payload[i] ^= mask[i%4]
		}
	}
	return op, payload, nil
}

func writeWSText(w io.Writer, payload []byte) error { return writeWSFrame(w, 0x1, payload) }

func writeWSFrame(w io.Writer, op byte, payload []byte) error {
	var hdr []byte
	hdr = append(hdr, 0x80|op)
	switch n := len(payload); {
	case n < 126:
		hdr = append(hdr, byte(n))
	case n < 65536:
		hdr = append(hdr, 126, byte(n>>8), byte(n))
	default:
		hdr = append(hdr, 127)
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(n))
		hdr = append(hdr, ext[:]...)
	}
	if _, err := w.Write(hdr); err != nil {
		return err
	}
	_, err := w.Write(payload)
	return err
}
`

// writeFakeOMPRPCScript creates a minimal POSIX fake `omp` binary that speaks
// OMP native RPC (ready frame + get_state + control commands), creates a valid
// OMP transcript file on first launch, and honors `--resume <file>` on resume.
func writeFakeOMPRPCScript(t *testing.T, sessionDir, argvLog string) string {
	t.Helper()
	binDir := t.TempDir()
	ompBin := filepath.Join(binDir, "omp")
	script := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$*" >> %q
sess_id=""
sess_file=""
while [ "$#" -gt 0 ]; do
  case "$1" in
    --session-id)
      sess_id="$2"
      shift 2
      ;;
    --resume)
      sess_file="$2"
      shift 2
      ;;
    *)
      shift
      ;;
  esac
done
if [ -n "$sess_file" ]; then
  sess_id=$(sed -n '1s/.*"id":"\([^"]*\)".*/\1/p' "$sess_file")
else
  if [ -z "$sess_id" ]; then
    sess_id="omp-default-conv"
  fi
  sess_file=%q/"$sess_id.jsonl"
  mkdir -p %q
  if [ ! -s "$sess_file" ]; then
    printf '{"type":"session","id":"%%s"}\n' "$sess_id" > "$sess_file"
  fi
fi
printf '{"type":"ready","protocolVersion":1}\n'
while IFS= read -r line; do
  id=$(printf '%%s\n' "$line" | sed -n 's/.*"id":"\([^"]*\)".*/\1/p')
  cmd=$(printf '%%s\n' "$line" | sed -n 's/.*"type":"\([^"]*\)".*/\1/p')
  case "$cmd" in
    get_state)
      printf '{"type":"response","id":"%%s","command":"get_state","success":true,"data":{"sessionId":"%%s","sessionFile":"%%s","isStreaming":false,"isCompacting":false,"messageCount":0,"fastModeSupported":true}}\n' "$id" "$sess_id" "$sess_file"
      ;;
    *)
      printf '{"type":"response","id":"%%s","command":"%%s","success":true,"data":{}}\n' "$id" "$cmd"
      ;;
  esac
done
`, argvLog, sessionDir, sessionDir)
	writeExecutableScript(t, ompBin, script)
	return ompBin
}

func TestProviderParityBackendDynamicCapsAndReattachMatrix(t *testing.T) {
	t.Run("acp_cap_fork_tip_push_and_core_reattach", func(t *testing.T) {
		cfgDir := t.TempDir()
		runDir, err := config.RunDir(cfgDir)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(runDir, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_, _ = corewire.CloseAllInDir(ctx, runDir, time.Second)
		})
		coreBin, buildHash := prepareParityMakoCore(t, runDir)

		project := t.TempDir()
		gateDir := t.TempDir()
		initReadyFile := filepath.Join(gateDir, "acp-init.ready")
		initReleaseFile := filepath.Join(gateDir, "acp-init.release")

		cfg := config.Default()
		cfg.NodeID = "node-acp-cap"
		cfg.Agents = map[string]agentspec.Agent{
			"acp-v2": {
				Protocol: agentspec.ProtocolACP,
				Command:  []string{os.Args[0]},
				Env: map[string]string{
					"MAKO_TEST_ACP_SERVER":       "v2",
					"MAKO_TEST_ACP_INIT_READY":   initReadyFile,
					"MAKO_TEST_ACP_INIT_RELEASE": initReleaseFile,
				},
				ACP: &agentspec.ACPSettings{Version: agentspec.ACPVersion2, Transport: "stdio"},
			},
		}

		d1 := New(cfg, slog.New(slog.DiscardHandler))
		d1.ctx = t.Context()
		d1.dir = cfgDir
		d1.mcp = nil
		d1.coreBinary = coreBin
		d1.coreBuildHash = buildHash
		if err := d1.loadSessions(cfgDir); err != nil {
			t.Fatal(err)
		}

		// Launch openSession in a background goroutine while the mock ACP
		// server holds its initialize response so we can subscribe to
		// Session.Changed() BEFORE initialize completes!
		type openResult struct {
			s   *session.Session
			err error
		}
		openCh := make(chan openResult, 1)
		go func() {
			s, err := d1.openSession(t.Context(), &protocol.OpenSession{Agent: "acp-v2", Project: project})
			openCh <- openResult{s: s, err: err}
		}()

		waitForWithin(t, 5*time.Second, "mock ACP server received initialize request", func() bool {
			_, err := os.Stat(initReadyFile)
			return err == nil
		})

		var s1 *session.Session
		waitForWithin(t, 2*time.Second, "ACP session registered before initialize completes", func() bool {
			list := d1.sessions.list()
			if len(list) == 1 {
				if sess, ok := d1.sessions.get(list[0].GetId()); ok {
					s1 = sess
					return true
				}
			}
			return false
		})

		// Subscribe to Session.Changed() BEFORE releasing the mock ACP initialize
		// response, and assert CapForkTip is NOT yet set before initialize.
		wantDyn := protocol.CapRewindFresh | protocol.CapForkTip
		changedCh := s1.Changed()
		if s1.Info().GetCaps()&protocol.CapForkTip != 0 {
			t.Fatalf("CapForkTip unexpectedly set before ACP initialize completed: caps=%#x", s1.Info().GetCaps())
		}

		// Release the mock ACP initialize response and verify the REAL initialize
		// push wakes Session.Changed() with CapRewindFresh | CapForkTip!
		if err := os.WriteFile(initReleaseFile, []byte("go\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		woke := false
		pushDeadline := time.After(5 * time.Second)
		for {
			select {
			case <-changedCh:
				woke = true
			case <-pushDeadline:
				t.Fatalf("Session.Changed() did not wake with real ACP initialize CapForkTip push; got dyn=%#x want=%#x",
					s1.Info().GetCaps()&session.DynamicSessionCapMask, wantDyn)
			}
			changedCh = s1.Changed()
			if s1.Info().GetCaps()&session.DynamicSessionCapMask == wantDyn {
				break
			}
		}
		if !woke {
			t.Fatal("expected Session.Changed() wakeup from real ACP initialize push")
		}

		var openRes openResult
		select {
		case openRes = <-openCh:
		case <-time.After(5 * time.Second):
			t.Fatal("openSession(acp-v2) did not return after initialize release")
		}
		if openRes.err != nil {
			t.Fatalf("openSession acp-v2: %v", openRes.err)
		}
		delete(cfg.Agents["acp-v2"].Env, "MAKO_TEST_ACP_INIT_READY")
		delete(cfg.Agents["acp-v2"].Env, "MAKO_TEST_ACP_INIT_RELEASE")
		id := openRes.s.ID()
		b1 := d1.acpBridge(id)
		if b1 == nil {
			t.Fatal("missing ACP bridge after openSession")
		}
		if s1.Info().GetCaps()&protocol.CapACP == 0 {
			t.Fatalf("ACP session missing CapACP: %#x", s1.Info().GetCaps())
		}

		// Wait until the stdio core holds an ACP checkpoint, then detach d1.
		waitForWithin(t, 5*time.Second, "ACP checkpoint published", func() bool {
			return b1.checkpointReady.Load()
		})
		origACPSessID := b1.acpSessionID.Load()
		origPID := b1.agentPID
		d1.detachAllACPBridges()
		d1.sessions.detachAll()
		d1.waitSessionCleanup(s1)

		// Reattach from fresh daemon d2 and confirm CapForkTip is restored and works!
		d2 := New(cfg, slog.New(slog.DiscardHandler))
		d2.ctx = t.Context()
		d2.dir = cfgDir
		d2.mcp = nil
		d2.coreBinary = coreBin
		d2.coreBuildHash = buildHash
		if err := d2.loadSessions(cfgDir); err != nil {
			t.Fatal(err)
		}
		liveIDs, _, deferred, err := d2.reattachCores(t.Context(), runDir)
		if err != nil || !liveIDs[id] || len(deferred) != 0 {
			t.Fatalf("reattachCores ACP: live=%v deferred=%d err=%v", liveIDs, len(deferred), err)
		}
		defer func() {
			d2.closeAllACPBridges()
			d2.sessions.closeAll()
		}()

		s2, ok := d2.sessions.get(id)
		b2 := d2.acpBridge(id)
		if !ok || b2 == nil {
			t.Fatalf("reattached ACP session/bridge missing: sess=%v bridge=%v", ok, b2 != nil)
		}
		if b2.acpSessionID.Load() != origACPSessID || b2.agentPID != origPID {
			t.Fatalf("ACP identity changed across reattach: sess %q->%q pid %d->%d",
				origACPSessID, b2.acpSessionID.Load(), origPID, b2.agentPID)
		}
		if got := s2.Info().GetCaps() & session.DynamicSessionCapMask; got != wantDyn {
			t.Fatalf("reattached ACP dynamic caps = %#x, want %#x (CapRewindFresh|CapForkTip)", got, wantDyn)
		}
		if !b2.canFork() {
			t.Fatal("reattached ACP bridge reported canFork() == false")
		}

		// Prove CapForkTip actually works post-reattach: run 1 turn and fork tip!
		if err := d2.sendToSession(t.Context(), s2, "after reattach", []byte{'\r'}); err != nil {
			t.Fatalf("sendToSession post-reattach: %v", err)
		}
		waitForChatReply(t, d2, id, "Hello from ACP v2: after reattach")
		forked, err := d2.rewindSession(t.Context(), &protocol.RewindSession{
			SessionId:              id,
			ForkTip:                true,
			ExpectedConversationId: s2.Info().GetConversationId(),
		})
		if err != nil {
			t.Fatalf("rewindSession(fork_tip=true) after reattach failed: %v", err)
		}
		waitForChatReply(t, d2, forked.GetId(), "Hello from ACP v2: after reattach")
		_ = d2.closeSession(forked.GetId())
	})

	// Shared helper for the Codex bridge-crash subtests: boots a managed Codex
	// session (real mako-core PTY + real mako-core app-server bridge) and returns
	// the live daemon, session, bridge, and stdio rewind marker path.
	startManagedCodex := func(t *testing.T) (*Daemon, *session.Session, *codexbridge.Bridge, string) {
		t.Helper()
		cfgDir := t.TempDir()
		runDir, err := config.RunDir(cfgDir)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(runDir, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_, _ = corewire.CloseAllInDir(ctx, runDir, time.Second)
		})
		coreBin, buildHash := prepareParityMakoCore(t, runDir)
		fakeCodex := buildFakeCodexWithStdioRewind(t)
		project := t.TempDir()
		stdioMarker := filepath.Join(t.TempDir(), "stdio-rewind.marker")
		forkedTranscript := filepath.Join(t.TempDir(), "forked.jsonl")
		metaLine, err := json.Marshal(map[string]any{
			"type": "session_meta",
			"payload": map[string]any{
				"id":        "th-rewound-stdio-1",
				"cwd":       project,
				"timestamp": time.Now().UTC().Format(time.RFC3339),
				"source":    "cli",
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(forkedTranscript, append(metaLine, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}

		cfg := config.Default()
		cfg.NodeID = "node-codex-crash"
		cfg.Agents = map[string]agentspec.Agent{
			"codex": {
				Command: []string{fakeCodex},
				Env: map[string]string{
					"MAKO_FAKE_CODEX_THREAD":        "th-live-1",
					"MAKO_FAKE_CODEX_STDIO_MARKER":  stdioMarker,
					"MAKO_FAKE_CODEX_FORKED_THREAD": "th-rewound-stdio-1",
					"MAKO_FAKE_CODEX_FORKED_PATH":   forkedTranscript,
				},
			},
		}
		d := New(cfg, slog.New(slog.DiscardHandler))
		d.ctx = t.Context()
		d.dir = cfgDir
		d.mcp = nil
		d.coreBinary = coreBin
		d.coreBuildHash = buildHash
		if err := d.loadSessions(cfgDir); err != nil {
			t.Fatal(err)
		}

		s, err := d.openSession(t.Context(), &protocol.OpenSession{Agent: "codex", Project: project})
		if err != nil {
			t.Fatalf("openSession codex: %v", err)
		}
		t.Cleanup(func() {
			d.closeAllCodexBridges()
			d.sessions.closeAll()
			d.conversations.stopAndWait()
		})

		b := d.codexBridge(s.ID())
		if b == nil {
			t.Fatal("expected managed Codex app-server bridge attached")
		}
		s.SetConversation("th-live-1", "")
		d.refreshSessionDynamicCaps(s)

		wantBefore := protocol.CapRewind | protocol.CapRewindFresh | protocol.CapGoal
		if got := s.Info().GetCaps() & session.DynamicSessionCapMask; got != wantBefore {
			t.Fatalf("initial managed Codex dynamic caps = %#x, want %#x", got, wantBefore)
		}
		if !s.Info().GetControls().GetFastMode() {
			t.Fatal("initial managed Codex Controls.FastMode = false, want true")
		}
		return d, s, b, stdioMarker
	}

	t.Run("codex_bridge_crash_offline_rewind_succeeds", func(t *testing.T) {
		d, s, b, stdioMarker := startManagedCodex(t)

		// Crash ONLY the app-server process via its exec core while the PTY session stays alive.
		if b.CoreClient() == nil {
			t.Fatal("expected managed Codex app-server to be hosted in an exec core")
		}
		if err := b.CoreClient().Close(time.Second); err != nil {
			t.Fatalf("close Codex app-server core: %v", err)
		}

		waitForWithin(t, 5*time.Second, "crashed Codex bridge removed", func() bool {
			return d.codexBridge(s.ID()) == nil
		})
		if s.Info().GetState() != protocol.StateRunning {
			t.Fatalf("PTY session exited on bridge crash: state=%v", s.Info().GetState())
		}
		// Offline rewind caps MUST remain advertised while PTY is alive without a bridge.
		wantOffline := protocol.CapRewind | protocol.CapRewindFresh
		if got := s.Info().GetCaps() & wantOffline; got != wantOffline {
			t.Fatalf("offline Codex rewind caps = %#x, want %#x", got, wantOffline)
		}

		// Offline RewindThreadStdio must succeed even with no live app-server bridge!
		rewound, err := d.rewindSession(t.Context(), &protocol.RewindSession{
			SessionId:              s.ID(),
			UserTurnIndex:          1,
			ExpectedConversationId: "th-live-1",
		})
		if err != nil {
			t.Fatalf("offline Codex RewindThreadStdio failed after bridge crash: %v", err)
		}
		if rewound.GetConversationId() != "th-rewound-stdio-1" {
			t.Fatalf("rewound ConversationId = %q, want th-rewound-stdio-1", rewound.GetConversationId())
		}
		if _, err := os.Stat(stdioMarker); err != nil {
			t.Fatalf("expected RewindThreadStdio marker created, stat err = %v", err)
		}
		_ = d.closeSession(rewound.GetId())
	})

	t.Run("codex_bridge_crash_demotes_cap_goal_and_fast_mode", func(t *testing.T) {
		d, s, b, _ := startManagedCodex(t)

		changedCh := s.Changed()
		// Crash ONLY the app-server process via its exec core while the PTY session stays alive.
		if b.CoreClient() == nil {
			t.Fatal("expected managed Codex app-server to be hosted in an exec core")
		}
		if err := b.CoreClient().Close(time.Second); err != nil {
			t.Fatalf("close Codex app-server core: %v", err)
		}

		waitForWithin(t, 5*time.Second, "crashed Codex bridge removed", func() bool {
			return d.codexBridge(s.ID()) == nil
		})
		if s.Info().GetState() != protocol.StateRunning {
			t.Fatalf("PTY session exited on bridge crash: state=%v", s.Info().GetState())
		}

		select {
		case <-changedCh:
		case <-time.After(2 * time.Second):
			t.Fatal("Session.Changed() did not wake after Codex app-server bridge crashed")
		}
		if got := s.Info().GetCaps() & protocol.CapGoal; got != 0 {
			t.Fatalf("CapGoal stayed set (%#x) after Codex app-server bridge crashed while PTY remained alive", s.Info().GetCaps())
		}
		if s.Info().GetControls().GetFastMode() {
			t.Fatal("Controls.FastMode stayed true after Codex app-server bridge crashed while PTY remained alive")
		}
		wantOffline := protocol.CapRewind | protocol.CapRewindFresh
		if got := s.Info().GetCaps() & session.DynamicSessionCapMask; got != wantOffline {
			t.Fatalf("post-crash Codex dynamic caps = %#x, want %#x (CapRewind|CapRewindFresh only)", got, wantOffline)
		}
	})

	t.Run("core_surviving_vs_process_coupled_omp_rpc_restart_caps", func(t *testing.T) {
		cfgDir := t.TempDir()
		runDir, err := config.RunDir(cfgDir)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(runDir, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_, _ = corewire.CloseAllInDir(ctx, runDir, time.Second)
		})
		coreBin, buildHash := prepareParityMakoCore(t, runDir)

		// Fake native `claude` PTY binary + fake `omp` native RPC binary.
		claudeBin := filepath.Join(t.TempDir(), "claude")
		writeExecutableScript(t, claudeBin, "#!/bin/sh\nsleep 60\n")
		ompSessDir := t.TempDir()
		ompArgvLog := filepath.Join(t.TempDir(), "omp-argv.log")
		ompBin := writeFakeOMPRPCScript(t, ompSessDir, ompArgvLog)

		cfg := config.Default()
		cfg.NodeID = "node-restart-matrix"
		cfg.Agents = map[string]agentspec.Agent{
			"acp-v2": {
				Protocol: agentspec.ProtocolACP,
				Command:  []string{os.Args[0]},
				Env:      map[string]string{"MAKO_TEST_ACP_SERVER": "v2"},
				ACP:      &agentspec.ACPSettings{Version: agentspec.ACPVersion2, Transport: "stdio"},
			},
			"claude": {
				Command: []string{claudeBin},
			},
			"omp": {
				Protocol: agentspec.ProtocolOMPRPC,
				Command:  []string{ompBin},
			},
		}

		project := t.TempDir()
		newDaemon := func(ctx context.Context) *Daemon {
			d := New(cfg, slog.New(slog.DiscardHandler))
			d.ctx = ctx
			d.dir = cfgDir
			d.mcp = nil
			d.coreBinary = coreBin
			d.coreBuildHash = buildHash
			if err := d.loadSessions(cfgDir); err != nil {
				t.Fatal(err)
			}
			return d
		}

		d1Ctx, d1Cancel := context.WithCancel(t.Context())
		defer d1Cancel()
		d1 := newDaemon(d1Ctx)

		// 1. Start core-surviving ACP v2 session.
		acpSess, err := d1.openSession(d1Ctx, &protocol.OpenSession{Agent: "acp-v2", Project: project})
		if err != nil {
			t.Fatalf("openSession acp-v2: %v", err)
		}
		acpID := acpSess.ID()
		acpBridge1 := d1.acpBridge(acpID)
		waitForWithin(t, 5*time.Second, "ACP CapForkTip & checkpoint", func() bool {
			return acpSess.Info().GetCaps()&(protocol.CapACP|protocol.CapRewindFresh|protocol.CapForkTip) ==
				(protocol.CapACP|protocol.CapRewindFresh|protocol.CapForkTip) && acpBridge1.checkpointReady.Load()
		})

		// 2. Start core-surviving PTY Claude session with a bound conversation.
		ptySess, err := d1.openSession(d1Ctx, &protocol.OpenSession{Agent: "claude", Project: project})
		if err != nil {
			t.Fatalf("openSession claude PTY: %v", err)
		}
		ptyID := ptySess.ID()
		ptyPID := ptySess.PID()
		ptySess.SetConversation("claude-conv-1", filepath.Join(t.TempDir(), "claude-conv-1.jsonl"))
		d1.refreshSessionDynamicCaps(ptySess)
		// Persist the updated conversation ID into sessions.v2.json so d2 sees it on reload.
		ptyConvID := "claude-conv-1"
		ptyTranscript := ptySess.TranscriptPath()
		ptyRun, ok := d1.storeSessions().Run(ptyID)
		if !ok {
			t.Fatalf("missing active run for %s", ptyID)
		}
		if _, err := d1.storeSessions().RunBindConversation(ptyRun, sessionstore.ConversationUpdate{
			ConversationID: &ptyConvID,
			TranscriptPath: &ptyTranscript,
		}); err != nil {
			t.Fatal(err)
		}

		// 3. Start process-coupled OMP native RPC session (cannot detach; dies on daemon restart).
		ompSess, err := d1.openSession(d1Ctx, &protocol.OpenSession{Agent: "omp", Project: project})
		if err != nil {
			t.Fatalf("openSession omp native RPC: %v", err)
		}
		ompID := ompSess.ID()
		ompConvID := ompSess.Info().GetConversationId()
		if ompConvID == "" {
			t.Fatal("OMP native RPC session has empty conversation ID")
		}
		if ompSess.CanDetach() {
			t.Fatal("process-coupled OMP native RPC session unexpectedly reported CanDetach() == true")
		}

		// Record exact pre-restart Caps for all three sessions.
		wantACPCaps := acp.Caps | protocol.CapRewindFresh | protocol.CapForkTip
		if got := acpSess.Info().GetCaps(); got != wantACPCaps {
			t.Fatalf("pre-restart ACP caps = %#x, want %#x", got, wantACPCaps)
		}
		wantPTYDyn := protocol.CapRewind | protocol.CapRewindByMessageID | protocol.CapRewindFresh | protocol.CapGoal
		wantPTYCaps := agentreg.Caps("claude") | wantPTYDyn
		if got := ptySess.Info().GetCaps(); got != wantPTYCaps {
			t.Fatalf("pre-restart PTY claude caps = %#x, want %#x", got, wantPTYCaps)
		}
		wantOMPRunningCaps := agentreg.Caps("omp") | ompRPCCaps | protocol.CapGoal
		if got := ompSess.Info().GetCaps(); got != wantOMPRunningCaps {
			t.Fatalf("pre-restart OMP RPC caps = %#x, want %#x", got, wantOMPRunningCaps)
		}
		if ompSess.Info().GetCaps()&(protocol.CapRewind|protocol.CapRewindByMessageID|protocol.CapRewindFresh|protocol.CapForkTip) != 0 {
			t.Fatalf("OMP RPC unexpectedly advertised rewind/fork caps: %#x", ompSess.Info().GetCaps())
		}

		// Simulate daemon restart: detach all sessions (ACP & PTY detach from
		// their live mako-core hosts; OMP native RPC closes because it is
		// process-coupled!).
		d1.detachAllACPBridges()
		d1.sessions.detachAll()
		d1.waitSessionCleanup(acpSess)
		d1.waitSessionCleanup(ptySess)
		d1.waitSessionCleanup(ompSess)
		d1.conversations.stopAndWait()
		d1Cancel()

		// Boot daemon d2 and run Stage 3 core reattachment.
		d2Ctx, d2Cancel := context.WithCancel(t.Context())
		defer d2Cancel()
		d2 := newDaemon(d2Ctx)
		liveIDs, _, deferred, err := d2.reattachCores(d2Ctx, runDir)
		if err != nil || len(deferred) != 0 {
			t.Fatalf("d2.reattachCores: live=%v deferred=%d err=%v", liveIDs, len(deferred), err)
		}
		t.Cleanup(func() {
			d2.closeAllACPBridges()
			d2.sessions.closeAll()
			d2.conversations.stopAndWait()
		})

		// Verify core-surviving ACP & PTY survived while process-coupled OMP did NOT.
		if !liveIDs[acpID] || !liveIDs[ptyID] {
			t.Fatalf("core-surviving sessions failed to reattach: live=%v (want %s and %s)", liveIDs, acpID, ptyID)
		}
		if liveIDs[ompID] {
			t.Fatalf("process-coupled OMP native RPC session %s unexpectedly appeared in liveIDs", ompID)
		}

		listed := map[string]*protocol.SessionInfo{}
		for _, info := range d2.listSessions() {
			listed[info.GetId()] = info
		}

		// 1. Core-surviving ACP caps preserved after restart.
		if got := listed[acpID]; got == nil || got.GetState() != protocol.StateRunning || got.GetCaps() != wantACPCaps {
			t.Fatalf("post-restart ACP listed info = %+v, want StateRunning and Caps=%#x", got, wantACPCaps)
		}

		// 2. Core-surviving PTY Claude kept its PID and caps after restart.
		ptySess2, ok := d2.sessions.get(ptyID)
		if !ok || ptySess2.PID() != ptyPID {
			t.Fatalf("post-restart PTY claude missing or changed PID: ok=%v pid=%d want=%d", ok, ptySess2.PID(), ptyPID)
		}
		if got := listed[ptyID]; got == nil || got.GetState() != protocol.StateRunning || got.GetCaps() != wantPTYCaps {
			t.Fatalf("post-restart PTY claude listed info = %+v, want StateRunning and Caps=%#x", got, wantPTYCaps)
		}

		// 3. Process-coupled OMP native RPC is StateStopped after restart, with
		// CapOMPRPC|CapChat|CapSideQuestion preserved and live CapGoal cleared!
		wantOMPStoppedCaps := agentreg.Caps("omp") | ompRPCCaps
		ompListed := listed[ompID]
		if ompListed == nil || ompListed.GetState() != protocol.StateStopped {
			t.Fatalf("post-restart OMP RPC state = %+v, want StateStopped", ompListed)
		}
		if ompListed.GetCaps() != wantOMPStoppedCaps {
			t.Fatalf("post-restart stopped OMP RPC caps = %#x, want %#x (no CapGoal while stopped)", ompListed.GetCaps(), wantOMPStoppedCaps)
		}
		if ompListed.GetAgentProtocol() != agentspec.ProtocolOMPRPC {
			t.Fatalf("post-restart OMP RPC AgentProtocol = %q, want %q", ompListed.GetAgentProtocol(), agentspec.ProtocolOMPRPC)
		}

		// 4. Resume the stopped OMP native RPC session via ResumeSession and
		// verify it resumes the same conversation with full running caps!
		resumedOMP, err := d2.resumeSession(d2Ctx, ompID)
		if err != nil {
			t.Fatalf("resumeSession(OMP native RPC): %v", err)
		}
		if resumedOMP.Info().GetState() != protocol.StateRunning {
			t.Fatalf("resumed OMP state = %v, want StateRunning", resumedOMP.Info().GetState())
		}
		if resumedOMP.Info().GetConversationId() != ompConvID {
			t.Fatalf("resumed OMP conversation = %q, want %q", resumedOMP.Info().GetConversationId(), ompConvID)
		}
		if got := resumedOMP.Info().GetCaps(); got != wantOMPRunningCaps {
			t.Fatalf("resumed OMP caps = %#x, want %#x", got, wantOMPRunningCaps)
		}
		argvRaw, err := os.ReadFile(ompArgvLog)
		if err != nil || !strings.Contains(string(argvRaw), "--resume ") {
			t.Fatalf("expected resumed OMP launch to pass --resume <file>, argv log=%q err=%v", string(argvRaw), err)
		}
	})
}
