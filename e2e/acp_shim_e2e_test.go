//go:build unix

package e2e_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/acp"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/shimwire"
)

type acpFixture struct {
	*shimFixture
	transcript, log string
}

func startACPFixture(t *testing.T, bin, version, scenario string, flags ...string) *acpFixture {
	t.Helper()
	project := t.TempDir()
	mode := map[string]string{"v1": "v1-only", "v2": "v2", "auto": "auto-v1-fallback"}[version]
	log := filepath.Join(project, "wire.jsonl")
	cmd := []string{bin, "--mode", mode, "--scenario", scenario, "--log-file", log}
	for _, flag := range flags {
		if flag == "prompt-error" {
			cmd = append(cmd, "--prompt-error")
			continue
		}
		cmd = append(cmd, "--"+flag+"-file", filepath.Join(project, flag))
	}
	env := newTestEnv(t, func(o *testConfigOpts) {
		o.Agents = map[string]any{"scripted": map[string]any{"command": cmd, "enabled": true, "protocol": "acp", "acp": map[string]any{"version": version, "allow_fs": true}}}
	})
	h := startDaemon(t, env)
	s, err := h.dial(t).Open(t.Context(), &protocol.OpenSession{Agent: "scripted", Project: project})
	if err != nil {
		t.Fatalf("open ACP: %v\n%s", err, h.output.String())
	}
	f := &acpFixture{shimFixture: &shimFixture{env: env, daemon: h, project: project, id: s.GetId()}, log: log, transcript: acp.LogPath(env.makoHome, s.GetConversationId())}
	paths, err := filepath.Glob(filepath.Join(filepath.Dir(h.sock), "shims", "*.json"))
	if err != nil || len(paths) != 1 {
		t.Fatalf("expected one live shim: %v %v", paths, err)
	}
	f.metaPath = paths[0]
	if err = json.Unmarshal([]byte(readFile(t, f.metaPath)), &f.meta); err != nil {
		t.Fatal(err)
	}
	if f.meta.Mode != shimwire.ModeStdio || f.meta.Role != "acp" || f.meta.ACP == nil || f.meta.ACP.AgentSessionID == "" {
		t.Fatalf("invalid ACP metadata: mode=%q role=%q acp=%+v", f.meta.Mode, f.meta.Role, f.meta.ACP)
	}
	return f
}

func (f *acpFixture) send(t *testing.T, prompt string) {
	t.Helper()
	if _, err := f.daemon.dial(t).Send(t.Context(), &protocol.Send{SessionId: f.id, Text: prompt, Keys: []byte{'\r'}}); err != nil {
		t.Fatal(err)
	}
}
func (f *acpFixture) marker(t *testing.T, name string) {
	t.Helper()
	awaitShim(t, name, func() bool { _, err := os.Stat(filepath.Join(f.project, name)); return err == nil })
}
func (f *acpFixture) release(t *testing.T, name string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.project, name), nil, 0600); err != nil {
		t.Fatal(err)
	}
}
func (f *acpFixture) completed(t *testing.T, want string) {
	t.Helper()
	awaitShim(t, "completed ACP turn", func() bool { return f.info(t).GetStatus() == protocol.AgentDone })
	file, err := os.Open(f.transcript)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	users, assistants, headers := 0, 0, 0
	d := json.NewDecoder(file)
	for {
		var r acp.Record
		if err := d.Decode(&r); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		switch r.Type {
		case "header":
			headers++
		case "user":
			users++
		case "assistant":
			assistants++
			if r.Text != want {
				t.Fatalf("wrong assistant text (%d bytes, want %d); prefix %q", len(r.Text), len(want), r.Text[:min(70, len(r.Text))])
			}
		}
	}
	if headers != 1 || users != 1 || assistants != 1 {
		t.Fatalf("unexpected committed records: headers=%d users=%d assistants=%d", headers, users, assistants)
	}
}

func TestACPShimSurvival(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "mockacp")
	if err := buildBinary(repoRootDir, "./internal/app/daemon/testdata/mockacp", bin); err != nil {
		t.Fatal(err)
	}
	t.Run("stream", func(t *testing.T) {
		f := startACPFixture(t, bin, "v2", "stream-10k-deltas")
		f.send(t, "stream")
		var want strings.Builder
		for i := range 10000 {
			fmt.Fprintf(&want, "%05d\n", i)
		}
		f.completed(t, want.String())
	})
	t.Run("offline", func(t *testing.T) {
		f := startACPFixture(t, bin, "v1", "mid-turn-disconnect", "ready", "gate", "streamed", "resume")
		f.send(t, "burst")
		f.marker(t, "ready")
		// Observe the first delta in the daemon before killing it. The
		// pre-crash prefix must survive even when receipt was already ACKed.
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		stream, err := f.daemon.dial(t).AttachStream(ctx, &protocol.Attach{SessionId: f.id, Replay: true})
		if err != nil {
			t.Fatal(err)
		}
		stop := context.AfterFunc(ctx, func() { _ = stream.Close() })
		defer stop()
		var screen strings.Builder
		for !strings.Contains(screen.String(), "before-disconnect") {
			ev, err := stream.Recv()
			if err != nil {
				t.Fatal(err)
			}
			screen.WriteString(ev.Snapshot.GetText())
			screen.Write(ev.Data)
		}
		_ = stream.Close()
		f.crash(t)
		f.release(t, "gate")
		f.marker(t, "streamed")
		f.restart(t)
		// Replay produces an open message larger than one checkpoint frame.
		// Crash again while that text is still uncommitted.
		spill := strings.TrimSuffix(f.metaPath, ".json") + ".acp-state"
		awaitShim(t, "oversized open-turn checkpoint", func() bool { _, err := os.Stat(spill); return err == nil })
		f.crash(t)
		f.restart(t)
		f.release(t, "resume")
		var want strings.Builder
		want.WriteString("before-disconnect\n")
		pad := strings.Repeat("x", 4090)
		for i := range 1025 {
			fmt.Fprintf(&want, "%04d:%s\n", i, pad)
		}
		want.WriteString("after-resume\n")
		f.completed(t, want.String())
	})
	t.Run("permission", func(t *testing.T) {
		f := startACPFixture(t, bin, "v2", "ask-permission")
		f.send(t, "ask")
		awaitShim(t, "first approval", func() bool { return f.info(t).GetApproval() != nil })
		old := f.info(t).GetApproval().GetId()
		f.crash(t)
		f.restart(t)
		awaitShim(t, "restored approval", func() bool { a := f.info(t).GetApproval(); return a != nil && a.GetId() != old })
		if _, err := f.daemon.dial(t).AnswerApproval(t.Context(), &protocol.AnswerApproval{SessionId: f.id, ApprovalId: f.info(t).GetApproval().GetId(), Decision: protocol.DecisionAllow}); err != nil {
			t.Fatal(err)
		}
		f.completed(t, "selected:allow-once")
	})
	t.Run("write", func(t *testing.T) {
		f := startACPFixture(t, bin, "v1", "call-fs-write", "ready", "gate", "wrote-sent")
		f.send(t, "write")
		f.marker(t, "ready")
		// Hold the real filesystem callback inside its policy read. A successful
		// nonblocking writer open proves the daemon entered the handler.
		fifo := filepath.Join(f.env.makoHome, "policies.json")
		if err := syscall.Mkfifo(fifo, 0600); err != nil {
			t.Fatal(err)
		}
		f.release(t, "gate")
		f.marker(t, "wrote-sent")
		var writer *os.File
		awaitShim(t, "in-flight fs/write", func() bool {
			var err error
			writer, err = os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0)
			return err == nil
		})
		defer writer.Close()
		f.crash(t)
		if err := os.Remove(fifo); err != nil {
			t.Fatal(err)
		}
		f.restart(t)
		f.completed(t, "error -32000: daemon restarted during host tool execution")
		raw := readFile(t, f.log)
		if strings.Count(raw, `"code":-32000`) != 1 {
			t.Fatalf("reverse response log: %s", raw)
		}
		if _, err := os.Stat(filepath.Join(f.project, "mockacp.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("write was executed: %v", err)
		}
	})
	for _, v := range []string{"auto", "v2"} {
		t.Run("controls-"+v, func(t *testing.T) {
			f := startACPFixture(t, bin, v, "controls-and-commands")
			// Normal shutdown exercises final checkpoint and SDK close ordering.
			f.daemon.stop(t)
			f.restart(t)
			c := f.daemon.dial(t)
			commands, err := c.Commands(t.Context(), &protocol.ListCommands{SessionId: f.id})
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, cmd := range commands.GetCommands() {
				if cmd.GetName() == "review" {
					found = true
				}
			}
			if !found {
				t.Fatal("restored commands missing /review")
			}
			_, err = c.ConfigureAgent(t.Context(), &protocol.ConfigureAgent{SessionId: f.id, Mode: "code", Model: "model-beta", Effort: "high"})
			if err != nil {
				t.Fatal(err)
			}
			f.send(t, "/review")
			f.completed(t, "review mode=code model=model-beta effort=high")
			var pids []int
			for _, line := range strings.Split(strings.TrimSpace(readFile(t, f.log)), "\n") {
				var msg struct {
					Method string
					PID    int
				}
				if err := json.Unmarshal([]byte(line), &msg); err != nil {
					t.Fatal(err)
				}
				if msg.Method == "initialize" {
					pids = append(pids, msg.PID)
				}
			}
			if v == "auto" {
				if len(pids) != 2 || pids[0] == pids[1] || pids[1] != f.meta.AgentPID || syscall.Kill(pids[0], 0) != syscall.ESRCH {
					t.Fatalf("v2 probe and fallback PIDs: %v (live %d)", pids, f.meta.AgentPID)
				}
			} else if len(pids) != 1 || pids[0] != f.meta.AgentPID {
				t.Fatalf("reinitialized agent: %v", pids)
			}
		})
	}
	for _, version := range []string{"v1", "v2"} {
		for _, fail := range []bool{false, true} {
			t.Run(fmt.Sprintf("orphan-%s-error-%t", version, fail), func(t *testing.T) {
				flags := []string{"ready", "gate", "done"}
				if fail {
					flags = append(flags, "prompt-error")
				}
				f := startACPFixture(t, bin, version, "slow-prompt-orphan", flags...)
				cli := f.daemon.dial(t)
				sent := make(chan struct{})
				go func() {
					defer close(sent)
					_, _ = cli.Send(t.Context(), &protocol.Send{SessionId: f.id, Text: "defer", Keys: []byte{'\r'}})
				}()
				f.marker(t, "ready")
				f.crash(t)
				<-sent
				f.release(t, "gate")
				f.marker(t, "done")
				f.restart(t)
				if !fail {
					f.completed(t, "orphan complete")
					return
				}
				if version == "v1" {
					awaitShim(t, "v1 orphan error turn end", func() bool { return f.info(t).GetStatus() == protocol.AgentDone })
				} else {
					awaitShim(t, "v2 orphan error", func() bool {
						s := f.info(t)
						return s.GetStatus() == protocol.AgentIdle && strings.Contains(s.GetNotice().GetBody(), "mock orphan prompt failure")
					})
				}
			})
		}
	}
	t.Run("linger", func(t *testing.T) {
		f := startACPFixture(t, bin, "v1", "controls-and-commands")
		f.crash(t)
		if err := syscall.Kill(f.meta.AgentPID, syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}
		awaitShim(t, "exited shim", func() bool {
			raw, _ := os.ReadFile(f.metaPath)
			var m shimwire.Metadata
			return json.Unmarshal(raw, &m) == nil && m.Exited
		})
		f.restart(t)
		if s := f.info(t); s.GetState() != protocol.StateStopped || s.ExitCode == nil {
			t.Fatalf("lost exit status: %v", s)
		}
		if _, err := os.Stat(f.metaPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("linger not reaped: %v", err)
		}
	})
}
