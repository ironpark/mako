//go:build unix

package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestAskSideQuestionOMPACPUsesIsolatedCurrentModel(t *testing.T) {
	ompBin := filepath.Join(t.TempDir(), "omp")
	script := `#!/bin/sh
if [ "$1" = acp ]; then
    export MAKO_TEST_ACP_SERVER=v2
    exec "$MAKO_TEST_BINARY"
fi
printf 'cwd=%s\nprofile=%s\n' "$(pwd)" "$SIDE_TEST_PROFILE"
printf '%s\n' "$@"
`
	if err := os.WriteFile(ompBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	d, project := newACPTestDaemon(t, map[string]agentspec.Agent{
		"omp": {
			Protocol: agentspec.ProtocolACP,
			ACP:      &agentspec.ACPSettings{Version: agentspec.ACPVersion2},
			Command:  []string{ompBin, "acp"},
			Args:     []string{"--tools=bash", "-e", "plugin.ts", "--resume=previous", "--cwd", "/other"},
			Env:      map[string]string{"MAKO_TEST_BINARY": os.Args[0]},
			Profiles: []agentspec.Profile{{
				Name: "work",
				Args: []string{"--model=wrong-model", "--profile", "native-work", "--only-mcp=everything"},
				Env:  map[string]string{"SIDE_TEST_PROFILE": "work-env"},
			}},
		},
	})
	s, err := d.openSession(t.Context(), &protocol.OpenSession{
		Agent: "omp", Profile: "work", Project: project, Model: "model-alpha",
	})
	if err != nil {
		t.Fatal(err)
	}
	b := d.acpBridge(s.ID())
	if b == nil {
		t.Fatal("expected a live ACP bridge")
	}
	sendAndWaitTurn(t, d, s, "main thread context", "Hello from ACP v2: main thread context")
	if err := b.Configure(t.Context(), "", "model-beta", ""); err != nil {
		t.Fatal(err)
	}
	logPath := s.TranscriptPath()
	req := &protocol.AskSideQuestion{
		SessionId: s.ID(),
		Question:  "isolated follow-up?",
		History:   []*protocol.SideChatTurn{{Question: "earlier side question?", Answer: "earlier side answer"}},
	}
	ask := func(t *testing.T) {
		t.Helper()
		before, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatal(err)
		}
		answer, err := d.askSideQuestion(t.Context(), req)
		if err != nil {
			t.Fatal(err)
		}
		if answer.GetMode() != protocol.SideQuestionModeOMP {
			t.Fatalf("answer mode = %q", answer.GetMode())
		}
		out := answer.GetAnswer()
		for _, want := range []string{
			"profile=work-env", "--profile=native-work", "--model=model-beta", "--thinking=high",
			"--no-tools", "--no-session", "--offline", "--no-extensions", "--no-skills", "--no-context-files",
			"Hello from ACP v2: main thread context", "earlier side answer", "isolated follow-up?",
		} {
			if !strings.Contains(out, want) {
				t.Fatalf("side answer missing %q:\n%s", want, out)
			}
		}
		for _, unwanted := range []string{
			"cwd=" + project, "\nacp\n", "--tools=", "plugin.ts", "previous", "\n--cwd", "wrong-model", "--only-mcp",
		} {
			if strings.Contains(out, unwanted) {
				t.Fatalf("side answer contains %q:\n%s", unwanted, out)
			}
		}
		after, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(before, after) {
			t.Fatal("the side question changed the main ACP transcript")
		}
	}
	t.Run("live selection", ask)
	if d.acpBridge(s.ID()) != b {
		t.Fatal("the side question replaced the live ACP bridge")
	}
	if _, err := d.sleepSession(s.ID()); err != nil {
		t.Fatal(err)
	}
	t.Run("recorded selection after sleep", ask)
}

func TestRunAgentPromptTextAndJSON(t *testing.T) {
	binDir := t.TempDir()
	workDir := t.TempDir()
	claudeBin := filepath.Join(binDir, "claude")
	script := `#!/bin/sh
outfmt="text"
model=""
yolo="0"
while [ "$#" -gt 0 ]; do
  case "$1" in
    --output-format) outfmt="$2"; shift 2 ;;
    --model) model="$2"; shift 2 ;;
    --dangerously-skip-permissions) yolo="1"; shift ;;
    *) shift ;;
  esac
done
prompt="$(cat)"
if [ "$outfmt" = "json" ]; then
  printf '{"is_error":false,"structured_output":{"model":"%s","yolo":"%s","ok":true}}' "$model" "$yolo"
else
  printf 'text:%s:%s:%s' "$model" "$yolo" "$prompt"
fi
`
	if err := os.WriteFile(claudeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	d := meshDaemonWith(t, "oneshot", func(cfg *config.Config) {
		on := true
		cfg.Agents = map[string]agentspec.Agent{
			"claude": {
				Command: []string{claudeBin},
				Enabled: &on,
				Profiles: []agentspec.Profile{
					{Name: "fast", Model: "sonnet"},
				},
			},
		}
	})
	c := dialDaemon(t, d)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	yolo := true
	textRes, err := c.RunAgentPrompt(ctx, &protocol.RunAgentPrompt{
		Agent:   "claude",
		Profile: "fast",
		Yolo:    &yolo,
		Project: workDir,
		Prompt:  "hello world",
		Format:  "text",
	})
	if err != nil {
		t.Fatalf("text RunAgentPrompt: %v", err)
	}
	if textRes.GetFormat() != "text" || textRes.GetOutput() != "text:sonnet:1:hello world" {
		t.Fatalf("text result = %+v", textRes)
	}

	jsonRes, err := c.RunAgentPrompt(ctx, &protocol.RunAgentPrompt{
		Agent:   "claude",
		Model:   "opus",
		Project: workDir,
		Prompt:  "return json",
		Format:  "json",
	})
	if err != nil {
		t.Fatalf("json RunAgentPrompt: %v", err)
	}
	if jsonRes.GetFormat() != "json" {
		t.Fatalf("json format = %q", jsonRes.GetFormat())
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(jsonRes.GetOutput()), &parsed); err != nil {
		t.Fatalf("unmarshal json output %q: %v", jsonRes.GetOutput(), err)
	}
	if parsed["model"] != "opus" || parsed["yolo"] != "0" || parsed["ok"] != true {
		t.Fatalf("parsed json = %+v", parsed)
	}
}

func TestRunAgentPromptValidation(t *testing.T) {
	d := meshDaemon(t, "oneshot-err")
	c := dialDaemon(t, d)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	if _, err := c.RunAgentPrompt(ctx, &protocol.RunAgentPrompt{Agent: "claude", Prompt: "  "}); err == nil || !strings.Contains(err.Error(), "prompt") {
		t.Fatalf("empty prompt err = %v", err)
	}
	if _, err := c.RunAgentPrompt(ctx, &protocol.RunAgentPrompt{Agent: "claude", Prompt: "hi", Format: "xml"}); err == nil || !strings.Contains(err.Error(), "unsupported format") {
		t.Fatalf("bad format err = %v", err)
	}
	if _, err := c.RunAgentPrompt(ctx, &protocol.RunAgentPrompt{Agent: "shell", Prompt: "hi"}); err == nil || !strings.Contains(err.Error(), "one-shot") {
		t.Fatalf("unsupported agent err = %v", err)
	}
}

func TestRunAgentPromptAllowMetaPromptAndEnv(t *testing.T) {
	binDir := t.TempDir()
	workDir := t.TempDir()
	claudeBin := filepath.Join(binDir, "claude")
	script := `#!/bin/sh
cat >/dev/null
printf 'proj=%s;mode=%s;node=%s;prof=%s;parent=%s' "$AGENT_MAKO_PROJECT" "$AGENT_MAKO_MODE" "$AGENT_MAKO_NODE" "$AGENT_MAKO_PROFILE" "$AGENT_MAKO_PARENT"
`
	if err := os.WriteFile(claudeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	d := meshDaemonWith(t, "oneshot-switch", func(cfg *config.Config) {
		on := true
		off := false
		cfg.Agents = map[string]agentspec.Agent{
			"claude": {
				Command:         []string{claudeBin},
				Enabled:         &on,
				AllowMetaPrompt: &off,
				Profiles: []agentspec.Profile{
					{Name: "tmpl-ok", Model: "sonnet", AllowMetaPrompt: &on},
					{Name: "no-tmpl", Model: "sonnet", AllowMetaPrompt: &off},
					{Name: "inherits", Model: "sonnet"},
				},
			},
		}
	})
	c := dialDaemon(t, d)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	// Disallowed bare agent default is rejected.
	if _, err := c.RunAgentPrompt(ctx, &protocol.RunAgentPrompt{
		Agent: "claude", Project: workDir, Prompt: "hi",
	}); err == nil || !strings.Contains(err.Error(), "not enabled for meta prompts") {
		t.Fatalf("expected agent default meta prompt restriction error, got %v", err)
	}

	// So is a profile that is disallowed itself, or inherits it from the agent.
	for _, profile := range []string{"no-tmpl", "inherits"} {
		if _, err := c.RunAgentPrompt(ctx, &protocol.RunAgentPrompt{
			Agent: "claude", Profile: profile, Project: workDir, Prompt: "hi",
		}); err == nil || !strings.Contains(err.Error(), "not enabled for meta prompts") {
			t.Fatalf("%s: expected meta prompt restriction error, got %v", profile, err)
		}
	}

	// Register an unsandboxed parent session so fail-closed parent sandbox
	// lookup recognizes it.
	seedTestRecord(t, d, sessionstore.Record{ID: "sess-parent-1"})

	// Allowed profile runs with full AGENT_MAKO_* env vars including parent & profile.
	res, err := c.RunAgentPrompt(ctx, &protocol.RunAgentPrompt{
		Agent: "claude", Profile: "tmpl-ok", Project: workDir, Prompt: "hi", ParentSessionId: "sess-parent-1",
	})
	if err != nil {
		t.Fatalf("RunAgentPrompt: %v", err)
	}
	want := "proj=" + workDir + ";mode=subagent;node=" + d.config().NodeID + ";prof=tmpl-ok;parent=sess-parent-1"
	if res.GetOutput() != want {
		t.Fatalf("output = %q, want %q", res.GetOutput(), want)
	}
}

func TestRunAgentPromptSanitizesInheritedSessionEnv(t *testing.T) {
	t.Setenv("CODEX_THREAD_ID", "leaked-thread")
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "leaked-claude-sess")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "leaked-agy")
	t.Setenv("MAKO_SESSION", "leaked-mako-sess")
	t.Setenv("MAKO_SCOPE", "leaked-scope")
	t.Setenv("MAKO_LIVE_TOKEN", "leaked-live")
	t.Setenv("MAKO_AGENT_MCP_TOKEN", "leaked-mcp")
	t.Setenv("AGENT_MAKO_PARENT", "leaked-parent")
	t.Setenv("AGENT_MAKO_PROFILE", "leaked-profile")
	t.Setenv("MAKO_TEST_NON_SESSION", "keep-me")

	binDir := t.TempDir()
	workDir := t.TempDir()
	claudeBin := filepath.Join(binDir, "claude")
	script := `#!/bin/sh
cat >/dev/null
printf 'codex=%s;cc=%s;ccs=%s;agy=%s;ms=%s;scope=%s;live=%s;mcp=%s;parent=%s;prof=%s;keep=%s;explicit=%s' \
  "$CODEX_THREAD_ID" "$CLAUDECODE" "$CLAUDE_CODE_SESSION_ID" "$ANTIGRAVITY_CONVERSATION_ID" \
  "$MAKO_SESSION" "$MAKO_SCOPE" "$MAKO_LIVE_TOKEN" "$MAKO_AGENT_MCP_TOKEN" \
  "$AGENT_MAKO_PARENT" "$AGENT_MAKO_PROFILE" "$MAKO_TEST_NON_SESSION" "$EXPLICIT_PROFILE_VAR"
`
	if err := os.WriteFile(claudeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	d := meshDaemonWith(t, "oneshot-sanitize", func(cfg *config.Config) {
		on := true
		cfg.Agents = map[string]agentspec.Agent{
			"claude": {
				Command: []string{claudeBin},
				Enabled: &on,
				Env:     map[string]string{"EXPLICIT_PROFILE_VAR": "from-agent"},
			},
		}
	})
	c := dialDaemon(t, d)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	res, err := c.RunAgentPrompt(ctx, &protocol.RunAgentPrompt{
		Agent: "claude", Project: workDir, Prompt: "hi",
	})
	if err != nil {
		t.Fatalf("RunAgentPrompt: %v", err)
	}
	want := "codex=;cc=;ccs=;agy=;ms=;scope=;live=;mcp=;parent=;prof=;keep=keep-me;explicit=from-agent"
	if res.GetOutput() != want {
		t.Fatalf("output = %q, want %q", res.GetOutput(), want)
	}
}

func TestRunAgentPromptCancelsOnClientDisconnect(t *testing.T) {
	binDir := t.TempDir()
	workDir := t.TempDir()
	startedFile := filepath.Join(workDir, "started")
	claudeBin := filepath.Join(binDir, "claude")
	script := `#!/bin/sh
cat >/dev/null
printf '%d' "$$" > "` + startedFile + `"
exec sleep 30
`
	if err := os.WriteFile(claudeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	d := meshDaemonWith(t, "oneshot-cancel", func(cfg *config.Config) {
		on := true
		cfg.Agents = map[string]agentspec.Agent{
			"claude": {
				Command: []string{claudeBin},
				Enabled: &on,
			},
		}
	})
	c := dialDaemon(t, d)

	reqCtx, cancel := context.WithCancel(t.Context())
	errCh := make(chan error, 1)
	go func() {
		_, err := c.RunAgentPrompt(reqCtx, &protocol.RunAgentPrompt{
			Agent:   "claude",
			Project: workDir,
			Prompt:  "slow",
		})
		errCh <- err
	}()

	// Wait until the subprocess actually starts and records its PID.
	deadline := time.Now().Add(5 * time.Second)
	var pid int
	for {
		if data, err := os.ReadFile(startedFile); err == nil && len(data) > 0 {
			if p, perr := strconv.Atoi(strings.TrimSpace(string(data))); perr == nil && p > 0 {
				pid = p
				break
			}
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("timed out waiting for one-shot subprocess to start")
		}
		time.Sleep(20 * time.Millisecond)
	}

	startCancel := time.Now()
	cancel()

	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("expected cancellation error")
		}
		if elapsed := time.Since(startCancel); elapsed > 5*time.Second {
			t.Fatalf("RunAgentPrompt took %v to cancel", elapsed)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("RunAgentPrompt did not return after client cancel")
	}

	// Verify the daemon's requestContext actually killed the subprocess promptly.
	killDeadline := time.Now().Add(3 * time.Second)
	for {
		if err := syscall.Kill(pid, 0); err != nil {
			break
		}
		if time.Now().After(killDeadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatalf("one-shot subprocess pid %d still alive 3s after client disconnect", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// oneShotScript is a daemon whose claude is script, and the request that
// runs it in a folder of its own, which the script runs in.
func oneShotScript(t *testing.T, script string) (*Daemon, *protocol.RunAgentPrompt) {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "claude")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"+script), 0o755); err != nil {
		t.Fatal(err)
	}
	d := meshDaemonWith(t, "oneshot-tree", func(cfg *config.Config) {
		on := true
		cfg.Agents = map[string]agentspec.Agent{"claude": {Command: []string{bin}, Enabled: &on}}
	})
	return d, &protocol.RunAgentPrompt{Agent: "claude", Project: t.TempDir(), Prompt: "go"}
}

// awaitPID is the process ID the file at path comes to hold.
func awaitPID(t *testing.T, path string) int {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if b, err := os.ReadFile(path); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSuffix(string(b), "\n")); err == nil && strings.HasSuffix(string(b), "\n") {
				t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
				return pid
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no process ID in %s", path)
		}
	}
}

// awaitGone waits for the process pid to end.
func awaitGone(t *testing.T, pid int) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); syscall.Kill(pid, 0) == nil; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("process %d outlived the run", pid)
		}
	}
}

// A run is over when its agent is, whatever the agent left holding its
// output.
func TestRunAgentPromptDoesNotWaitForWhatTheAgentLeft(t *testing.T) {
	d, req := oneShotScript(t, "cat >/dev/null\nsleep 60 &\necho $! >left\nprintf done\n")
	start := time.Now()
	res, err := d.runAgentPrompt(t.Context(), req)
	took := time.Since(start)
	left := awaitPID(t, filepath.Join(req.GetProject(), "left"))
	if err != nil || res.GetOutput() != "done" {
		t.Fatalf("result = %q, %v; want what the agent wrote", res.GetOutput(), err)
	}
	if took > 30*time.Second {
		t.Fatalf("the run took %v: it waited for the process left", took)
	}
	awaitGone(t, left)
}

// A run stopped asks its agent to end, and ends what the agent started with
// it, even what does not end when asked.
func TestRunAgentPromptStoppedEndsTheWholeTree(t *testing.T) {
	d, req := oneShotScript(t, `cat >/dev/null
trap 'echo >asked; exit 0' TERM
sh -c 'trap "" TERM; echo $$ >child; while :; do sleep 60; done' &
while :; do wait; done
`)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	errc := make(chan error, 1)
	go func() {
		_, err := d.runAgentPrompt(ctx, req)
		errc <- err
	}()
	child := awaitPID(t, filepath.Join(req.GetProject(), "child"))
	cancel()
	select {
	case err := <-errc:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want the cancellation", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the run did not end")
	}
	if _, err := os.Stat(filepath.Join(req.GetProject(), "asked")); err != nil {
		t.Errorf("the agent was not asked to end: %v", err)
	}
	awaitGone(t, child)
}
