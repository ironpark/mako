package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

func TestActionListAndRunWithInputs(t *testing.T) {
	t.Parallel()
	var (
		mu              sync.Mutex
		promptSubs      []chan *protocol.ActionPromptEvent
		openPrompt      *protocol.ActionPromptEvent
		answers         []*protocol.AnswerActionPrompt
		answerCh        = make(chan *protocol.AnswerActionPrompt, 4)
		failPromptWatch bool
	)

	c := dialFakeDaemon(t, metaTestNode(), func(s *transport.Stream, env *protocol.Envelope) {
		switch env.Type() {
		case protocol.TypeListCustomActions:
			_ = s.Send(protocol.TypeCustomActions, env.GetId(), &protocol.CustomActions{
				Present: true,
				Actions: []*protocol.CustomActionInfo{
					{
						Id:          "deploy",
						Title:       "Deploy Branch",
						Description: "Deploy selected branch",
						Shortcut:    "shift+cmd+y",
					},
				},
				Events:     []string{"session.done"},
				TimerCount: 1,
			})

		case protocol.TypeWatchActionPrompts:
			mu.Lock()
			shouldFail := failPromptWatch
			mu.Unlock()
			if shouldFail {
				_ = s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: "prompt watch refused"})
				return
			}

			subCh := make(chan *protocol.ActionPromptEvent, 8)
			mu.Lock()
			if openPrompt != nil {
				subCh <- openPrompt
			}
			promptSubs = append(promptSubs, subCh)
			mu.Unlock()

			done := make(chan struct{})
			go func() {
				defer close(done)
				_, _ = s.Recv()
			}()
			for {
				select {
				case ev := <-subCh:
					if err := s.Send(protocol.TypeActionPromptEvent, "", ev); err != nil {
						return
					}
				case <-done:
					return
				case <-t.Context().Done():
					return
				}
			}

		case protocol.TypeAnswerActionPrompt:
			req, _ := protocol.Body[*protocol.AnswerActionPrompt](env)
			mu.Lock()
			answers = append(answers, req)
			mu.Unlock()
			answerCh <- req
			_ = s.Send(protocol.TypeAnswerActionPromptResult, env.GetId(), &protocol.AnswerActionPromptResult{
				PromptId: req.GetPromptId(),
				Accepted: true,
			})

		case protocol.TypeRunCustomAction:
			req, _ := protocol.Body[*protocol.RunCustomAction](env)
			sendPrompt := func(p *protocol.ActionPrompt) (string, bool) {
				ev := &protocol.ActionPromptEvent{
					PromptId: p.GetPromptId(),
					NodeId:   "local-node",
					Opened:   true,
					Prompt:   p,
				}
				mu.Lock()
				openPrompt = ev
				for _, subCh := range promptSubs {
					subCh <- ev
				}
				mu.Unlock()

				select {
				case ans := <-answerCh:
					mu.Lock()
					if openPrompt == ev {
						openPrompt = nil
					}
					mu.Unlock()
					return ans.GetValue(), ans.GetCancelled()
				case <-t.Context().Done():
					return "", true
				}
			}

			picked, c1 := sendPrompt(&protocol.ActionPrompt{
				PromptId: "p-1",
				NodeId:   "local-node",
				ActionId: req.GetActionId(),
				RunId:    req.GetRunId(),
				Kind:     protocol.ActionPromptKindPick,
				Prompt:   "Environment?",
				Items: []*protocol.ActionPromptItem{
					{Id: "staging", Label: "Staging"},
					{Id: "prod", Label: "Production"},
				},
			})
			if c1 {
				_ = s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: "prompt cancelled"})
				return
			}
			typed, c2 := sendPrompt(&protocol.ActionPrompt{
				PromptId: "p-2",
				NodeId:   "local-node",
				ActionId: req.GetActionId(),
				RunId:    req.GetRunId(),
				Kind:     protocol.ActionPromptKindInput,
				Prompt:   "Branch?",
			})
			if c2 {
				_ = s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: "prompt cancelled"})
				return
			}
			valBytes, _ := json.Marshal(map[string]any{
				"env":    picked,
				"branch": typed,
				"extra":  req.GetArgs()["region"],
			})
			_ = s.Send(protocol.TypeCustomActionResult, env.GetId(), &protocol.CustomActionResult{
				ActionId:  req.GetActionId(),
				RunId:     req.GetRunId(),
				ValueJson: string(valBytes),
				Logs:      []string{"deploy completed"},
			})

		default:
			_ = s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: "unexpected " + string(env.Type())})
		}
	})

	// 1. mako action list (table + --json)
	var out, errBuf bytes.Buffer
	if err := actionCmd(t.Context(), c, "", "", []string{"list"}, &out, &errBuf); err != nil {
		t.Fatalf("action list: %v", err)
	}
	if !strings.Contains(out.String(), "deploy") || !strings.Contains(out.String(), "Deploy Branch") {
		t.Fatalf("unexpected action list output:\n%s", out.String())
	}

	out.Reset()
	if err := actionCmd(t.Context(), c, "", "", []string{"list", "--json"}, &out, &errBuf); err != nil {
		t.Fatalf("action list --json: %v", err)
	}
	var listPayload customActionListJSON
	if err := json.Unmarshal(out.Bytes(), &listPayload); err != nil {
		t.Fatalf("unmarshal list --json: %v\n%s", err, out.String())
	}
	if !listPayload.Present || len(listPayload.Actions) != 1 || listPayload.Actions[0].ID != "deploy" {
		t.Fatalf("unexpected list --json payload: %+v", listPayload)
	}

	// 2. mako action run deploy --input Production --input feat/101 --json region=us-east
	out.Reset()
	errBuf.Reset()
	if err := actionCmd(t.Context(), c, "", "", []string{
		"run", "deploy",
		"--input", "Production",
		"--input", "feat/101",
		"--json",
		"region=us-east",
	}, &out, &errBuf); err != nil {
		t.Fatalf("action run --json: %v", err)
	}
	var runPayload struct {
		ActionID string `json:"action_id"`
		Value    struct {
			Env    string `json:"env"`
			Branch string `json:"branch"`
			Extra  string `json:"extra"`
		} `json:"value"`
		Logs []string `json:"logs"`
	}
	if err := json.Unmarshal(out.Bytes(), &runPayload); err != nil {
		t.Fatalf("unmarshal run --json: %v\n%s", err, out.String())
	}
	if runPayload.ActionID != "deploy" || runPayload.Value.Env != "prod" || runPayload.Value.Branch != "feat/101" || runPayload.Value.Extra != "us-east" {
		t.Fatalf("unexpected run --json payload: %+v", runPayload)
	}
	mu.Lock()
	gotAnswers := len(answers)
	mu.Unlock()
	if gotAnswers != 2 {
		t.Fatalf("answers count = %d, want 2", gotAnswers)
	}

	// 3. Supplying fewer --input values than prompts fails fast and cancels the extra prompt instead of hanging!
	out.Reset()
	errBuf.Reset()
	shortErr := actionCmd(t.Context(), c, "", "", []string{
		"run", "deploy",
		"--input", "Production",
	}, &out, &errBuf)
	if shortErr == nil || !strings.Contains(shortErr.Error(), "only 1 --input value(s) were supplied") {
		t.Fatalf("expected insufficient --input error, got %v", shortErr)
	}

	// 4. WatchActionPrompts error is surfaced immediately instead of ignored!
	mu.Lock()
	failPromptWatch = true
	mu.Unlock()
	watchErr := actionCmd(t.Context(), c, "", "", []string{
		"run", "deploy",
		"--input", "Production",
	}, &out, &errBuf)
	if watchErr == nil || !strings.Contains(watchErr.Error(), "prompt watch refused") {
		t.Fatalf("expected WatchActionPrompts error, got %v", watchErr)
	}
}

func TestConfigCheckValidAndBrokenFiles(t *testing.T) {
	home := t.TempDir()
	t.Setenv("MAKO_HOME", home)

	// Valid config.json (with wildcard ahp.origins), gui.json (with key_sequences), and actions.js -> exit 0.
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{
  "node_id": "n-1",
  "name": "laptop",
  "p2p": { "disabled": true },
  "ahp": {
    "listen": "127.0.0.1:8787",
    "origins": ["http://localhost:*", "http://127.0.0.1:*"]
  }
}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "gui.json"), []byte(`{
  "theme": "dark",
  "shortcuts": {
    "action:ship": "cmd+shift+y"
  },
  "key_sequences": {
    "g p": "command_palette"
  },
  "sequence_timeout_ms": 400
}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "actions.js"), []byte(`
mako.action("ship", { title: "Ship" }, async () => {
  const b = await mako.input("Branch?");
  return b;
});
mako.on("session.done", () => {});
mako.every("10s", () => {});
`), 0o600); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := configCmd(t.Context(), filepath.Join(home, "nonexistent.sock"), []string{"check", "--json"}, &out); err != nil {
		t.Fatalf("expected valid config check to succeed, got %v\n%s", err, out.String())
	}
	var rep configCheckReportJSON
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("unmarshal config check --json: %v", err)
	}
	if !rep.OK || len(rep.Files) != 3 {
		t.Fatalf("unexpected valid report: %+v", rep)
	}

	// Introduce errors in all three files and verify non-zero exit code + diagnostics!
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"unknown_config_key": 1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "gui.json"), []byte(`{"shortcuts": {"bad_key": "cmd+y"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "actions.js"), []byte(`mako.every("100ms", () => {});`), 0o600); err != nil {
		t.Fatal(err)
	}

	out.Reset()
	err := configCmd(t.Context(), filepath.Join(home, "nonexistent.sock"), []string{"check", "--json"}, &out)
	var exitErr *exitCodeError
	if !errors.As(err, &exitErr) || exitErr.code == 0 {
		t.Fatalf("expected non-zero exitCodeError on broken configs, got %v", err)
	}
	if uerr := json.Unmarshal(out.Bytes(), &rep); uerr != nil {
		t.Fatalf("unmarshal failing config check --json: %v", uerr)
	}
	if rep.OK {
		t.Fatalf("expected rep.OK=false, got %+v", rep)
	}
	for _, f := range rep.Files {
		if f.OK || len(f.Errors) == 0 {
			t.Fatalf("expected file %s to fail validation, got %+v", f.File, f)
		}
	}

	// Human-readable output also exits non-zero and prints diagnostics.
	out.Reset()
	err = configCmd(t.Context(), filepath.Join(home, "nonexistent.sock"), []string{"check"}, &out)
	if !errors.As(err, &exitErr) || exitErr.code == 0 {
		t.Fatalf("expected non-zero exitCodeError in text mode, got %v", err)
	}
	for _, needle := range []string{"FAIL", "unknown_config_key", "bad_key", "must be at least 1s"} {
		if !strings.Contains(out.String(), needle) {
			t.Fatalf("text output missing %q:\n%s", needle, out.String())
		}
	}

	// Connected daemon check_only errors (e.g. hanging script step-budget interrupt
	// or RPC error) must NOT be swallowed as OK when pure-Go ValidateSource passed!
	if err := os.WriteFile(filepath.Join(home, "config.json"), []byte(`{"node_id":"n-1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "gui.json"), []byte(`{"theme":"dark"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "actions.js"), []byte(`while (true) {}`), 0o600); err != nil {
		t.Fatal(err)
	}

	sockDir, err := os.MkdirTemp("/tmp", "mkchk")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "d.sock")
	ln, err := transport.Listen(sockPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			go func() {
				defer conn.Close()
				s := transport.NewStream(conn)
				if _, rerr := s.Recv(); rerr != nil {
					return
				}
				node := &protocol.Node{Id: "local", Name: "local", Revision: protocol.RevisionCustomActions}
				if serr := s.Send(protocol.TypeWelcome, "", &protocol.Welcome{Node: node}); serr != nil {
					return
				}
				env, rerr := s.Recv()
				if rerr != nil {
					return
				}
				_ = s.Send(protocol.TypeError, env.GetId(), &protocol.Error{Message: "execution interrupted: exceeded step budget"})
			}()
		}
	}()

	out.Reset()
	err = configCmd(t.Context(), sockPath, []string{"check", "--json"}, &out)
	if !errors.As(err, &exitErr) || exitErr.code == 0 {
		t.Fatalf("expected connected daemon check error to fail config check, got %v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "exceeded step budget") {
		t.Fatalf("expected daemon step-budget error in report, got:\n%s", out.String())
	}
}
