package main

import (
	"bufio"
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/acp-go/acp1"
	"github.com/ironpark/acp-go/acp2"
	v1 "github.com/ironpark/acp-go/schema/v1"
	v2 "github.com/ironpark/acp-go/schema/v2"
)

// Re-exec the real CLI entry point so -race also instruments the child.
func TestMain(m *testing.M) {
	if os.Getenv("MAKO_MOCKACP_TEST_CHILD") == "1" {
		main()
		return
	}
	os.Exit(m.Run())
}

func command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, os.Args[0], args...)
	cmd.Env = append(os.Environ(), "MAKO_MOCKACP_TEST_CHILD=1", "GORACE=atexit_sleep_ms=0")
	cmd.Stderr = os.Stderr
	return cmd
}

type peer struct {
	t       *testing.T
	out     *json.Encoder
	in      *json.Decoder
	version int
	sid     string
}

func launch(t *testing.T, version int, args ...string) *peer {
	t.Helper()
	mode := "v1-only"
	if version == 2 {
		mode = "v2"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	cmd := command(ctx, append([]string{"--mode", mode}, args...)...)
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = in.Close()
		_ = out.Close()
		if err := cmd.Wait(); err != nil && !t.Failed() {
			t.Error(err)
		}
		cancel()
	})
	return &peer{t: t, out: json.NewEncoder(in), in: json.NewDecoder(out), version: version}
}

func (p *peer) send(msg object) {
	p.t.Helper()
	msg["jsonrpc"] = "2.0"
	if err := p.out.Encode(msg); err != nil {
		p.t.Fatal(err)
	}
}

func (p *peer) request(id int, method string, params object) {
	p.t.Helper()
	p.send(object{"id": id, "method": method, "params": params})
}

func (p *peer) recv() envelope {
	p.t.Helper()
	var m envelope
	if err := p.in.Decode(&m); err != nil {
		p.t.Fatal(err)
	}
	if m.Version != "2.0" {
		p.t.Fatalf("unexpected envelope %+v", m)
	}
	return m
}

func (p *peer) result(id int) json.RawMessage {
	p.t.Helper()
	m := p.recv()
	if string(m.ID) != fmt.Sprint(id) || m.Result == nil || m.Error != nil {
		p.t.Fatalf("expected result %d, got %+v", id, m)
	}
	return m.Result
}

func (p *peer) initialize(version int) {
	info := object{"name": "test-client", "version": "1"}
	args := object{"protocolVersion": version}
	if version == 2 {
		args["info"] = info
	} else {
		args["clientInfo"] = info
	}
	p.request(1, "initialize", args)
}

func (p *peer) open() {
	p.t.Helper()
	p.initialize(p.version)
	raw := p.result(1)
	if p.version == 1 {
		var init v1.InitializeResponse
		if err := jsonv2.Unmarshal(raw, &init, v1.Validated()); err != nil || init.ProtocolVersion != 1 || init.AgentInfo == nil {
			p.t.Fatalf("v1 initialize %s: %v", raw, err)
		}
	} else {
		var init v2.InitializeResponse
		if err := jsonv2.Unmarshal(raw, &init, v2.Validated()); err != nil || init.ProtocolVersion != 2 || init.Capabilities.GetSession() == nil {
			p.t.Fatalf("v2 initialize %s: %v", raw, err)
		}
	}
	p.request(2, "session/new", object{"cwd": p.t.TempDir(), "mcpServers": []any{}})
	var res struct{ SessionID string }
	if err := json.Unmarshal(p.result(2), &res); err != nil || res.SessionID == "" {
		p.t.Fatalf("session/new: %+v %v", res, err)
	}
	p.sid = res.SessionID
}

func (p *peer) prompt() {
	p.request(3, "session/prompt", object{"sessionId": p.sid, "prompt": []object{{"type": "text", "text": "hello"}}})
}

type update struct {
	SessionUpdate, MessageID, State, StopReason string
	Content                                     json.RawMessage
}

func (p *peer) update(kind string) update {
	p.t.Helper()
	m := p.recv()
	var n struct {
		SessionID string
		Update    update
	}
	if m.Method != "session/update" || m.ID != nil || json.Unmarshal(m.Params, &n) != nil || n.SessionID != p.sid || n.Update.SessionUpdate != kind {
		p.t.Fatalf("expected %s, got %s %s", kind, m.Method, m.Params)
	}
	return n.Update
}

func (p *peer) accepted() {
	p.t.Helper()
	if p.version == 1 {
		return
	}
	var res v2.PromptResponse
	if err := jsonv2.Unmarshal(p.result(3), &res, v2.Validated()); err != nil {
		p.t.Fatal(err)
	}
	u := p.update("user_message")
	if u.MessageID != string(res.MessageID) || p.update("state_update").State != "running" {
		p.t.Fatal("v2 turn did not enter running state")
	}
}

func (p *peer) delta(want string) {
	p.t.Helper()
	u := p.update("agent_message_chunk")
	var content struct{ Type, Text string }
	if json.Unmarshal(u.Content, &content) != nil || content.Type != "text" || content.Text != want || u.MessageID != "assistant-1" {
		p.t.Fatalf("unexpected chunk id=%q content=%.100s", u.MessageID, u.Content)
	}
}

func (p *peer) finished() {
	p.t.Helper()
	if p.version == 1 {
		var res v1.PromptResponse
		if err := jsonv2.Unmarshal(p.result(3), &res, v1.Validated()); err != nil || res.StopReason != "end_turn" {
			p.t.Fatalf("v1 prompt: %+v %v", res, err)
		}
	} else if u := p.update("state_update"); u.State != "idle" || u.StopReason != "end_turn" {
		p.t.Fatalf("final state %+v", u)
	}
}

// A round trip proves the agent processed preceding input while the turn
// remains blocked. This avoids asserting absence of output with a timeout.
func (p *peer) barrier() {
	p.t.Helper()
	p.request(9, "session/list", object{})
	p.result(9)
}

func waitFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, err := os.Stat(path)
		if err == nil {
			return
		}
		if !os.IsNotExist(err) || time.Now().After(deadline) {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func touch(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
}

func TestStream(t *testing.T) {
	for _, version := range []int{1, 2} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			p := launch(t, version, "--scenario", "stream-10k-deltas")
			p.open()
			p.prompt()
			p.accepted()
			for i := range 10000 {
				p.delta(fmt.Sprintf("%05d\n", i))
			}
			p.finished()
		})
	}
}

func TestDisconnect(t *testing.T) {
	for _, version := range []int{1, 2} {
		t.Run(fmt.Sprint(version), func(t *testing.T) {
			dir := t.TempDir()
			ready, gate := filepath.Join(dir, "ready"), filepath.Join(dir, "gate")
			streamed, resume := filepath.Join(dir, "streamed"), filepath.Join(dir, "resume")
			p := launch(t, version, "--scenario", "mid-turn-disconnect", "--gate-file", gate, "--ready-file", ready, "--streamed-file", streamed, "--resume-file", resume)
			p.open()
			p.prompt()
			p.accepted()
			p.delta("before-disconnect\n")
			waitFile(t, ready)
			p.barrier()
			touch(t, gate)
			for i := range 1025 {
				p.delta(fmt.Sprintf("%04d:%s\n", i, strings.Repeat("x", 4090)))
			}
			waitFile(t, streamed)
			p.barrier()
			touch(t, resume)
			p.delta("after-resume\n")
			p.finished()
		})
	}
}

func TestSlowPromptOrphan(t *testing.T) {
	for _, version := range []int{1, 2} {
		for _, fail := range []bool{false, true} {
			t.Run(fmt.Sprintf("v%d/error=%t", version, fail), func(t *testing.T) {
				dir := t.TempDir()
				ready, gate, done := filepath.Join(dir, "ready"), filepath.Join(dir, "gate"), filepath.Join(dir, "done")
				p := launch(t, version, "--scenario", "slow-prompt-orphan", "--gate-file", gate, "--ready-file", ready, "--done-file", done, fmt.Sprintf("--prompt-error=%t", fail))
				p.open()
				p.prompt()
				waitFile(t, ready)
				p.barrier()
				touch(t, gate)
				waitFile(t, done)
				if fail {
					m := p.recv()
					if string(m.ID) != "3" || m.Error == nil || m.Error.Code != -32603 {
						t.Fatalf("orphan error %+v", m)
					}
				} else {
					p.accepted()
					p.delta("orphan complete")
					p.finished()
				}
			})
		}
	}
}

type logged struct {
	envelope
	PID int
}

func readLog(t *testing.T, path string) []logged {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var records []logged
	scan := bufio.NewScanner(f)
	for scan.Scan() {
		var record logged
		if err := json.Unmarshal(scan.Bytes(), &record); err != nil || record.PID <= 0 {
			t.Fatalf("invalid log %s: %v", scan.Text(), err)
		}
		records = append(records, record)
	}
	if err := scan.Err(); err != nil {
		t.Fatal(err)
	}
	return records
}

func TestFreshFallback(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wire.jsonl")
	var first int
	t.Run("reject probe", func(t *testing.T) {
		p := launch(t, 1, "--protocol", "auto-v1-fallback", "--log-file", path)
		p.initialize(2)
		m := p.recv()
		if m.Error == nil || m.Error.Code != -32022 || string(m.ID) != "1" {
			t.Fatalf("probe %+v", m)
		}
		p.initialize(1)
		if m := p.recv(); m.Error == nil {
			t.Fatal("v1 fallback reused the probed process")
		}
		first = readLog(t, path)[0].PID
	})
	p := launch(t, 1, "--protocol", "auto-v1-fallback", "--scenario", "stream-10k-deltas", "--log-file", path)
	p.open()
	records := readLog(t, path)
	if len(records) != 4 || records[2].Method != "initialize" || records[2].PID == first || records[3].PID != records[2].PID {
		t.Fatalf("fallback log %+v", records)
	}
}

func TestReverseRPC(t *testing.T) {
	for _, tc := range []struct {
		name, scenario, method, id, option, want string
		version                                  int
		serverError                              bool
	}{
		{"v1 allow", "ask-permission", "session/request_permission", "0", "allow-once", "selected:allow-once", 1, false},
		{"v2 deny", "ask-permission", "session/request_permission", `"0000-0010"`, "reject-once", "selected:reject-once", 2, false},
		{"read", "call-fs-read", "fs/read_text_file", `""`, "", "line 1\nline 2", 1, false},
		{"write", "call-fs-write", "fs/write_text_file", `"0"`, "", "write ok", 1, false},
		{"interrupted write", "call-fs-write", "fs/write_text_file", "9007199254740993", "", "error -32000: daemon restarted during host tool execution", 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			marker, log := filepath.Join(dir, "sent"), filepath.Join(dir, "log")
			path := filepath.Join(dir, "target file")
			p := launch(t, tc.version, "--scenario", tc.scenario, "--reverse-id", tc.id, "--asked-file", marker, "--wrote-sent-file", marker, "--fs-path", path, "--fs-content", "fixture", "--log-file", log)
			p.open()
			p.prompt()
			p.accepted()
			m := p.recv()
			if m.Method != tc.method || string(m.ID) != tc.id {
				t.Fatalf("reverse request %+v", m)
			}
			reply := object{"id": m.ID, "result": object{}}
			switch tc.scenario {
			case "ask-permission":
				waitFile(t, marker)
				if tc.version == 1 {
					var r v1.RequestPermissionRequest
					if err := jsonv2.Unmarshal(m.Params, &r, v1.Validated()); err != nil || string(r.SessionID) != p.sid || r.ToolCall.ToolCallID == "" || len(r.Options) != 2 {
						t.Fatalf("permission %s: %v", m.Params, err)
					}
				} else {
					var r v2.RequestPermissionRequest
					if err := jsonv2.Unmarshal(m.Params, &r, v2.Validated()); err != nil || string(r.SessionID) != p.sid || r.Subject.Tag() != "tool_call" || len(r.Options) != 2 {
						t.Fatalf("permission %s: %v", m.Params, err)
					}
				}
				reply["result"] = object{"outcome": object{"outcome": "selected", "optionId": tc.option}}
			case "call-fs-read":
				var r v1.ReadTextFileRequest
				if err := jsonv2.Unmarshal(m.Params, &r, v1.Validated()); err != nil || r.Path != path || string(r.SessionID) != p.sid {
					t.Fatalf("read %s: %v", m.Params, err)
				}
				reply["result"] = object{"content": tc.want}
			case "call-fs-write":
				waitFile(t, marker)
				var r v1.WriteTextFileRequest
				if err := jsonv2.Unmarshal(m.Params, &r, v1.Validated()); err != nil || r.Path != path || r.Content != "fixture" || string(r.SessionID) != p.sid {
					t.Fatalf("write %s: %v", m.Params, err)
				}
				if tc.serverError {
					reply = object{"id": m.ID, "error": object{"code": -32000, "message": "daemon restarted during host tool execution"}}
				}
			}
			var unrelated any = "unrelated"
			if tc.id == "0" {
				unrelated = "0"
			} else if tc.id == `"0"` {
				unrelated = 0
			}
			p.send(object{"id": unrelated, "result": object{}})
			p.barrier()
			p.send(reply)
			p.delta(tc.want)
			p.finished()
			records := readLog(t, log)
			if last := records[len(records)-1]; string(last.ID) != tc.id || (tc.serverError && (last.Error == nil || last.Error.Code != -32000)) {
				t.Fatalf("logged reverse reply %+v", last)
			}
		})
	}
}

const reviewResult = "review mode=code model=model-beta effort=high"

type v1ControlsClient struct {
	acp1.UnimplementedClient
	commands chan []acp1.AvailableCommand
}

func (c v1ControlsClient) SessionUpdate(ctx context.Context, n *acp1.SessionNotification) error {
	if u, ok := n.Update.Variant().(acp1.SessionUpdateAvailableCommandsUpdate); ok {
		select {
		case c.commands <- u.AvailableCommands:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

func TestControlsWithACPClients(t *testing.T) {
	for _, mode := range []string{"v1-only", "v2"} {
		t.Run(mode, func(t *testing.T) {
			log := filepath.Join(t.TempDir(), "log")
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			cmd := command(ctx, "--mode", mode, "--scenario", "controls-and-commands", "--log-file", log)
			cwd := t.TempDir()
			if mode == "v1-only" {
				client := v1ControlsClient{commands: make(chan []acp1.AvailableCommand, 2)}
				agent, err := acp1.SpawnAgent(ctx, cmd, func(*acp1.ClientSideConnection) acp1.Client { return client })
				if err != nil {
					t.Fatal(err)
				}
				defer agent.Close()
				if _, err := agent.Initialize(ctx, nil); err != nil {
					t.Fatal(err)
				}
				s, err := agent.NewSession(ctx, &acp1.NewSessionRequest{Cwd: cwd})
				if err != nil || s.Modes == nil || s.Modes.CurrentModeID != "ask" || len(s.ConfigOptions) != 2 {
					t.Fatalf("session/new: %+v %v", s, err)
				}
				select {
				case commands := <-client.commands:
					if len(commands) != 1 || commands[0].Name != "review" {
						t.Fatalf("commands %+v", commands)
					}
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				if _, err := agent.SetSessionMode(ctx, &acp1.SetSessionModeRequest{SessionID: s.SessionID, ModeID: "code"}); err != nil {
					t.Fatal(err)
				}
				for _, choice := range [][2]string{{"model", "model-beta"}, {"effort", "high"}} {
					req := acp1.NewSetSessionConfigOptionRequest(acp1.SetSessionConfigOptionRequestUntagged{SessionID: s.SessionID, ConfigID: acp1.SessionConfigID(choice[0]), Value: acp1.SessionConfigValueID(choice[1])})
					if _, err := agent.SetSessionConfigOption(ctx, &req); err != nil {
						t.Fatal(err)
					}
				}
				load, err := agent.LoadSession(ctx, &acp1.LoadSessionRequest{Cwd: cwd, SessionID: s.SessionID})
				if err != nil || load.Modes == nil || load.Modes.CurrentModeID != "code" {
					t.Fatalf("session/load: %+v %v", load, err)
				}
				if _, err := agent.SetSessionMode(ctx, &acp1.SetSessionModeRequest{SessionID: s.SessionID, ModeID: "missing"}); err == nil {
					t.Fatal("accepted unknown mode")
				}
				turn, err := agent.Session(s.SessionID).Prompt(ctx, acp1.TextBlock("/review"))
				if err != nil {
					t.Fatal(err)
				}
				got, end, err := turn.Text()
				if err != nil || got != reviewResult || end.StopReason != "end_turn" {
					t.Fatalf("review %q %+v %v", got, end, err)
				}
			} else {
				agent, err := acp2.SpawnAgent(ctx, cmd, func(*acp2.ClientSideConnection) acp2.Client { return acp2.UnimplementedClient{} })
				if err != nil {
					t.Fatal(err)
				}
				defer agent.Close()
				if _, err := agent.Initialize(ctx, &acp2.InitializeRequest{Info: acp2.Implementation{Name: "client", Version: "1"}}); err != nil {
					t.Fatal(err)
				}
				s, err := agent.NewSession(ctx, &acp2.NewSessionRequest{Cwd: acp2.AbsolutePath(cwd)})
				if err != nil || len(s.ConfigOptions) != 3 || len(s.AvailableCommands) != 1 {
					t.Fatalf("session/new: %+v %v", s, err)
				}
				if cmd, ok := s.AvailableCommands[0].Variant().(acp2.AvailableCommandCommand); !ok || cmd.Name != "review" {
					t.Fatal("missing review command")
				}
				for _, choice := range [][2]string{{"mode", "code"}, {"model", "model-beta"}, {"effort", "high"}, {"effort", "missing"}} {
					req := acp2.NewSetSessionConfigOptionRequest(acp2.SetSessionConfigOptionRequestID{SessionID: s.SessionID, ConfigID: acp2.SessionConfigID(choice[0]), Value: acp2.SessionConfigValueID(choice[1])})
					_, err := agent.SetSessionConfigOption(ctx, &req)
					if (err != nil) != (choice[1] == "missing") {
						t.Fatalf("configure %v: %v", choice, err)
					}
				}
				res, err := agent.ResumeSession(ctx, &acp2.ResumeSessionRequest{Cwd: acp2.AbsolutePath(cwd), SessionID: s.SessionID})
				if err != nil || len(res.ConfigOptions) != 3 {
					t.Fatalf("session/resume: %+v %v", res, err)
				}
				session := agent.Session(s.SessionID)
				if _, err := session.Prompt(ctx, acp2.TextBlock("/review")); err != nil {
					t.Fatal(err)
				}
				got, end, err := session.UntilIdle(ctx).Text()
				if err != nil || got != reviewResult || end != "end_turn" {
					t.Fatalf("review %q %s %v", got, end, err)
				}
			}
			var methods []string
			for _, record := range readLog(t, log) {
				methods = append(methods, record.Method)
			}
			want := []string{"initialize", "session/new", "session/set_mode", "session/set_config_option", "session/set_config_option", "session/load", "session/set_mode", "session/prompt"}
			if mode == "v2" {
				want = []string{"initialize", "session/new", "session/set_config_option", "session/set_config_option", "session/set_config_option", "session/set_config_option", "session/resume", "session/prompt"}
			}
			if !slices.Equal(methods, want) {
				t.Fatalf("method log %v, want %v", methods, want)
			}
		})
	}
}
