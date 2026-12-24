package daemon

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ironpark/mako/internal/agent/policy"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/dev/gitops"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func sendServeHookPipe(t testing.TB, d *Daemon, msg hookMessage) (hookReply, error) {
	t.Helper()
	client, server := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.serveHook(t.Context(), server)
	}()

	encErr := json.NewEncoder(client).Encode(msg)
	if encErr != nil {
		_ = client.Close()
		<-done
		t.Fatalf("encode hookMessage: %v", encErr)
	}

	var reply hookReply
	decErr := json.NewDecoder(client).Decode(&reply)
	_ = client.Close()
	<-done
	return reply, decErr
}

func assertReplyOutputDecision(t testing.TB, raw []byte, wantDecision string) {
	t.Helper()
	if len(bytes.TrimSpace(raw)) == 0 {
		t.Fatalf("reply.Output is empty, want JSON with decision=%q", wantDecision)
	}
	var doc struct {
		Decision string `json:"decision"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("reply.Output invalid JSON %q: %v", raw, err)
	}
	if wantDecision == protocol.DecisionAllow {
		wantDecision = "auto_approve" // what agy runs without asking; its "allow" still asks
	}
	if doc.Decision != wantDecision {
		t.Fatalf("reply.Output decision = %q, want %q (raw=%q)", doc.Decision, wantDecision, raw)
	}
}

func writePolicyState(t testing.TB, cfgDir, projDir string, mode uint8, corruptBytes []byte) (hasPolicyErr bool) {
	t.Helper()
	globalPath := filepath.Join(cfgDir, "policies.json")
	makoDir := filepath.Join(projDir, ".mako")
	projPath := filepath.Join(makoDir, "policy.toml")

	// Clean any prior file or directory at both locations before setting up mode.
	_ = os.RemoveAll(globalPath)
	_ = os.RemoveAll(projPath)
	if err := os.MkdirAll(makoDir, 0o755); err != nil {
		t.Fatalf("mkdir .mako: %v", err)
	}

	validGlobal := []policy.Rule{
		{ID: "allow-read", Enabled: true, Action: policy.ActionAllow, Agents: []string{"agy"}, Tool: "Read"},
		{ID: "deny-rm", Enabled: true, Action: policy.ActionDeny, Agents: []string{"agy"}, Tool: "Bash", Pattern: "rm *", Message: "no rm"},
	}
	validTOML := []byte("[[rule]]\nid = \"proj-deny-env\"\nenabled = true\naction = \"deny\"\ntool = \"Edit\"\npattern = \"*.env*\"\n")

	// Ensure corrupt payloads are guaranteed non-valid JSON/TOML even if the
	// fuzzer supplies empty or accidentally valid input.
	badJSON := append([]byte("{corrupt:"), corruptBytes...)
	badTOML := append([]byte("[[rule\ninvalid = "), corruptBytes...)

	switch mode % 8 {
	case 0: // Both valid
		if err := policy.SaveRules(cfgDir, validGlobal); err != nil {
			t.Fatalf("SaveRules: %v", err)
		}
		if err := os.WriteFile(projPath, validTOML, 0o600); err != nil {
			t.Fatalf("write policy.toml: %v", err)
		}
		return false
	case 1: // Corrupt policies.json, valid .mako/policy.toml
		if err := os.WriteFile(globalPath, badJSON, 0o600); err != nil {
			t.Fatalf("write bad policies.json: %v", err)
		}
		if err := os.WriteFile(projPath, validTOML, 0o600); err != nil {
			t.Fatalf("write policy.toml: %v", err)
		}
		return true
	case 2: // Valid policies.json, corrupt .mako/policy.toml
		if err := policy.SaveRules(cfgDir, validGlobal); err != nil {
			t.Fatalf("SaveRules: %v", err)
		}
		if err := os.WriteFile(projPath, badTOML, 0o600); err != nil {
			t.Fatalf("write bad policy.toml: %v", err)
		}
		return true
	case 3: // Both corrupt
		if err := os.WriteFile(globalPath, badJSON, 0o600); err != nil {
			t.Fatalf("write bad policies.json: %v", err)
		}
		if err := os.WriteFile(projPath, badTOML, 0o600); err != nil {
			t.Fatalf("write bad policy.toml: %v", err)
		}
		return true
	case 4: // Unreadable policies.json (directory at file path -> cross-platform read error)
		if err := os.MkdirAll(globalPath, 0o755); err != nil {
			t.Fatalf("mkdir policies.json: %v", err)
		}
		return true
	case 5: // Unreadable .mako/policy.toml (directory at file path -> cross-platform read error)
		if err := policy.SaveRules(cfgDir, validGlobal); err != nil {
			t.Fatalf("SaveRules: %v", err)
		}
		if err := os.MkdirAll(projPath, 0o755); err != nil {
			t.Fatalf("mkdir policy.toml: %v", err)
		}
		return true
	case 6: // Enabled invalid rule inside policies.json (empty tool -> validation error)
		invalidRuleJSON := `[{"id":"bad","enabled":true,"action":"allow","tool":""}]`
		if err := os.WriteFile(globalPath, []byte(invalidRuleJSON), 0o600); err != nil {
			t.Fatalf("write invalid rule policies.json: %v", err)
		}
		return true
	default: // Absent policy files
		return false
	}
}

type preToolFuzzEnv struct {
	d            *Daemon
	s            *session.Session
	cfgDir       string
	projDir      string
	parentConvID string
	subConvID    string
	otherConvID  string
	parentLog    string
	subLog       string
	tok          string
	seqCounter   atomic.Int64
}

func newPreToolFuzzEnv(t testing.TB) *preToolFuzzEnv {
	t.Helper()
	workDir := t.TempDir()
	cfgDir := filepath.Join(workDir, "config")
	projDir := filepath.Join(workDir, "project")
	homeDir := filepath.Join(workDir, "home")
	for _, dir := range []string{cfgDir, projDir, homeDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}

	const (
		parentConvID = "11111111-1111-1111-1111-111111111111"
		subConvID    = "22222222-2222-2222-2222-222222222222"
		otherConvID  = "33333333-3333-3333-3333-333333333333"
	)
	brainDir := filepath.Join(homeDir, ".gemini", "antigravity-cli", "brain")
	parentLog := filepath.Join(brainDir, parentConvID, ".system_generated", "logs", "transcript_full.jsonl")
	subLog := filepath.Join(brainDir, subConvID, ".system_generated", "logs", "transcript_full.jsonl")
	for _, tc := range []struct {
		path string
		body string
	}{
		{parentLog, `{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","content":"parent prompt"}` + "\n"},
		{subLog, `{"step_index":0,"source":"SYSTEM","type":"SYSTEM_MESSAGE","content":"subagent prompt"}` + "\n"},
	} {
		if err := os.MkdirAll(filepath.Dir(tc.path), 0o755); err != nil {
			t.Fatalf("mkdir log dir: %v", err)
		}
		if err := os.WriteFile(tc.path, []byte(tc.body), 0o600); err != nil {
			t.Fatalf("write log %s: %v", tc.path, err)
		}
	}

	d := New(&config.Config{NodeID: "fuzz-node"}, nil)
	d.dir = cfgDir
	s, err := session.StartHeadless(session.Spec{
		ID:      "fuzz-agy-sess",
		NodeID:  "fuzz-node",
		Agent:   "agy",
		Project: projDir,
		Env:     map[string]string{"HOME": homeDir},
	})
	if err != nil {
		t.Fatalf("StartHeadless: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	d.sessions.add(s)
	d.trackConversation(s)

	// Pin parent conversation, hold an approval card, and open a turn checkpoint
	// so any mutation from subagent PreTool/Stop is detected immediately.
	s.ReportStatus(protocol.AgentWorking, 1)
	s.SetConversation(parentConvID, parentLog)
	d.conversations.binding.Lock()
	d.conversations.commitStatusPin(s, parentConvID, 1)
	d.conversations.binding.Unlock()
	if _, ok := s.BeginApproval(1, &protocol.Approval{Id: "held-approval", Tool: "Bash"}); !ok {
		t.Fatal("BeginApproval failed")
	}
	const seedCheckpointCommit = "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
	d.turns.start(s.ID(), 1, "go")
	d.turns.record(s.ID(), gitops.CheckpointEntry{Commit: seedCheckpointCommit}, true)

	env := &preToolFuzzEnv{
		d:            d,
		s:            s,
		cfgDir:       cfgDir,
		projDir:      projDir,
		parentConvID: parentConvID,
		subConvID:    subConvID,
		otherConvID:  otherConvID,
		parentLog:    parentLog,
		subLog:       subLog,
		tok:          d.hookToken(s.ID()),
	}
	env.seqCounter.Store(10)
	return env
}

func (e *preToolFuzzEnv) buildPreToolPayload(t testing.TB, toolName string, rawArgs []byte, callerMode uint8) ([]byte, bool) {
	t.Helper()
	payload := map[string]any{
		"hook_event_name": "PreToolUse",
		"cwd":             e.projDir,
		"toolCall": map[string]any{
			"name": toolName,
			"args": json.RawMessage(rawArgs),
		},
	}
	if !json.Valid(rawArgs) {
		payload["toolCall"] = map[string]any{
			"name": toolName,
			"args": string(rawArgs),
		}
	}

	isSubagentCaller := false
	switch callerMode % 4 {
	case 0: // Foreground parent conversation
		payload["conversationId"] = e.parentConvID
		payload["rootConversationId"] = e.parentConvID
		payload["transcriptPath"] = e.parentLog
	case 1: // Explicit subagent fields
		payload["conversationId"] = e.subConvID
		payload["rootConversationId"] = e.parentConvID
		payload["isSubagent"] = true
		payload["agentId"] = "sub-worker-1"
		payload["transcriptPath"] = e.subLog
		isSubagentCaller = true
	case 2: // Subagent identified via transcript classification
		payload["conversationId"] = e.subConvID
		payload["transcriptPath"] = e.subLog
		isSubagentCaller = true
	case 3: // Unknown/unflushed conversation ID
		payload["conversationId"] = e.otherConvID
		isSubagentCaller = true
	}

	inputBytes, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal PreTool payload: %v", err)
	}
	return inputBytes, isSubagentCaller
}

type canonicalPolicyCase struct {
	name            string
	toolName        string
	rawArgs         []byte
	wantDecision    string
	wantMsgContains string
}

var canonicalPolicyOracle = []canonicalPolicyCase{
	{
		name:            "deny-rm",
		toolName:        "run_command",
		rawArgs:         []byte(`{"CommandLine":"rm -rf /tmp/x"}`),
		wantDecision:    protocol.DecisionDeny,
		wantMsgContains: "no rm",
	},
	{
		name:         "allow-read",
		toolName:     "read_file",
		rawArgs:      []byte(`{"Path":"README.md"}`),
		wantDecision: protocol.DecisionAllow,
	},
	{
		name:         "proj-deny-env",
		toolName:     "edit_file",
		rawArgs:      []byte(`{"TargetFile":".env","Target":"a","Replacement":"b"}`),
		wantDecision: protocol.DecisionDeny,
	},
	{
		name:         "unmatched-pass-through",
		toolName:     "run_command",
		rawArgs:      []byte(`{"CommandLine":"echo ok"}`),
		wantDecision: "",
	},
}

// assertCanonicalPolicyOracle verifies that the valid global+project policy
// set produces exact known-answer verdicts for deny-rm, allow-read,
// proj-deny-env, and unmatched pass-through under the given callerMode.
func (e *preToolFuzzEnv) assertCanonicalPolicyOracle(t testing.TB, callerMode uint8) {
	t.Helper()
	for _, tc := range canonicalPolicyOracle {
		inputBytes, _ := e.buildPreToolPayload(t, tc.toolName, tc.rawArgs, callerMode)
		reply, decErr := sendServeHookPipe(t, e.d, hookMessage{
			Session: e.s.ID(),
			Token:   e.tok,
			Agent:   "agy",
			Seq:     e.seqCounter.Add(1),
			Input:   json.RawMessage(inputBytes),
		})
		if decErr != nil {
			t.Fatalf("oracle %s (callerMode=%d) decode failed: %v", tc.name, callerMode%4, decErr)
		}
		if reply.Decision != tc.wantDecision {
			t.Fatalf("oracle %s (callerMode=%d) decision = %q, want %q (msg=%q output=%q)",
				tc.name, callerMode%4, reply.Decision, tc.wantDecision, reply.Message, reply.Output)
		}
		if tc.wantDecision == "" {
			if len(reply.Output) != 0 {
				t.Fatalf("oracle %s (callerMode=%d) pass-through output = %q, want empty", tc.name, callerMode%4, reply.Output)
			}
		} else {
			assertReplyOutputDecision(t, reply.Output, tc.wantDecision)
		}
		if tc.wantMsgContains != "" && !strings.Contains(reply.Message, tc.wantMsgContains) && !strings.Contains(string(reply.Output), tc.wantMsgContains) {
			t.Fatalf("oracle %s (callerMode=%d) missing expected reason %q (msg=%q output=%q)",
				tc.name, callerMode%4, tc.wantMsgContains, reply.Message, reply.Output)
		}
	}
}

func FuzzDaemonServeHookPreTool(f *testing.F) {
	f.Add("run_command", []byte(`{"CommandLine":"rm -rf /tmp/x"}`), uint8(0), uint8(0), []byte("bad"))
	f.Add("run_command", []byte(`{"CommandLine":"rm -rf /tmp/x"}`), uint8(0), uint8(1), []byte{})
	f.Add("run_command", []byte(`{"CommandLine":"rm -rf /tmp/x"}`), uint8(0), uint8(2), []byte{})
	f.Add("run_command", []byte(`{"CommandLine":"rm -rf /tmp/x"}`), uint8(0), uint8(3), []byte{})
	f.Add("edit_file", []byte(`{"TargetFile":".env","Target":"a","Replacement":"b"}`), uint8(0), uint8(1), []byte{})
	f.Add("edit_file", []byte(`{"TargetFile":".env","Target":"a","Replacement":"b"}`), uint8(0), uint8(2), []byte{})
	f.Add("edit_file", []byte(`{"TargetFile":".env","Target":"a","Replacement":"b"}`), uint8(0), uint8(3), []byte{})
	f.Add("read_file", []byte(`{"Path":"README.md"}`), uint8(0), uint8(0), []byte{})
	f.Add("read_file", []byte(`{"Path":"README.md"}`), uint8(1), uint8(0), []byte("corrupt"))
	f.Add("edit_file", []byte(`{"TargetFile":".env","Target":"a","Replacement":"b"}`), uint8(2), uint8(1), []byte("broken"))
	f.Add("run_command", []byte(`{"CommandLine":"echo ok"}`), uint8(4), uint8(1), []byte{})
	f.Add("run_command", []byte(`{"CommandLine":"echo ok"}`), uint8(5), uint8(2), []byte{})
	f.Add("ask_question", []byte(`{"questions":[{"question":"Continue?","options":["Yes","No"]}]}`), uint8(3), uint8(0), []byte("x"))
	f.Add("", []byte(`{}`), uint8(0), uint8(0), []byte{})
	f.Add("run_command", []byte(`"not-an-object"`), uint8(0), uint8(1), []byte{})
	f.Add("edit_file", []byte(`{"TargetFile":"file://badhost/etc/passwd"}`), uint8(0), uint8(0), []byte{})
	f.Add("write_file", []byte(`{}`), uint8(7), uint8(2), []byte{})
	f.Add("call_mcp_tool", []byte(`{"tool":"list"}`), uint8(6), uint8(1), []byte{})

	env := newPreToolFuzzEnv(f)

	f.Fuzz(func(t *testing.T, toolName string, rawArgs []byte, policyMode uint8, callerMode uint8, corruptBytes []byte) {
		hasPolicyErr := writePolicyState(t, env.cfgDir, env.projDir, policyMode, corruptBytes)

		// Snapshot parent state before driving serveHook.
		beforeInfo := env.s.Info()
		beforeCP, beforeHasCP := env.d.turns.latest(env.s.ID())
		env.d.turns.mu.Lock()
		_, beforeTurnOpen := env.d.turns.open[env.s.ID()]
		env.d.turns.mu.Unlock()

		inputBytes, isSubagentCaller := env.buildPreToolPayload(t, toolName, rawArgs, callerMode)

		// Invariant 1: Every authenticated PreTool message receives an explicit, valid HookReply (never silent EOF).
		seq := env.seqCounter.Add(1)
		reply, decErr := sendServeHookPipe(t, env.d, hookMessage{
			Session: env.s.ID(),
			Token:   env.tok,
			Agent:   "agy",
			Seq:     seq,
			Input:   json.RawMessage(inputBytes),
		})
		if decErr != nil {
			if decErr == io.EOF {
				t.Fatalf("authenticated PreTool received silent EOF (policyMode=%d callerMode=%d tool=%q)", policyMode, callerMode, toolName)
			}
			t.Fatalf("decode HookReply failed: %v", decErr)
		}

		// Validate HookReply.Output shape whenever allow/deny is returned.
		switch reply.Decision {
		case protocol.DecisionDeny:
			assertReplyOutputDecision(t, reply.Output, protocol.DecisionDeny)
		case protocol.DecisionAllow:
			assertReplyOutputDecision(t, reply.Output, protocol.DecisionAllow)
		case "":
			// Pass-through reply for agy is empty stdout (nil).
			if len(reply.Output) != 0 {
				t.Fatalf("pass-through PreTool reply had unexpected Output %q", reply.Output)
			}
		default:
			t.Fatalf("unexpected HookReply.Decision = %q", reply.Decision)
		}

		// Invariant 2: Fail-closed fallback on malformed/invalid tool payload or unreadable/corrupt policy files.
		trimmedArgs := bytes.TrimSpace(rawArgs)
		malformedTool := strings.TrimSpace(toolName) == "" ||
			!json.Valid(rawArgs) ||
			(len(trimmedArgs) > 0 && !bytes.Equal(trimmedArgs, []byte("null")) && trimmedArgs[0] != '{')
		if malformedTool {
			if reply.Decision != protocol.DecisionDeny {
				t.Fatalf("malformed PreTool (tool=%q rawArgs=%q) got decision=%q, want fail-closed deny", toolName, rawArgs, reply.Decision)
			}
			assertReplyOutputDecision(t, reply.Output, protocol.DecisionDeny)
		} else if hasPolicyErr && toolName != "ask_question" {
			if reply.Decision != protocol.DecisionDeny {
				t.Fatalf("corrupt/unreadable policy (mode=%d tool=%q) got decision=%q, want fail-closed deny", policyMode%8, toolName, reply.Decision)
			}
			assertReplyOutputDecision(t, reply.Output, protocol.DecisionDeny)
		}

		// Invariant 2b: Under valid policies (policyMode%8 == 0), assert exact
		// known-answer policy decisions directly on matching canonical seeds
		// AND across the canonical oracle suite for this callerMode (0/1/2/3).
		if policyMode%8 == 0 {
			for _, tc := range canonicalPolicyOracle {
				if toolName == tc.toolName && bytes.Equal(trimmedArgs, tc.rawArgs) {
					if reply.Decision != tc.wantDecision {
						t.Fatalf("canonical seed %s (callerMode=%d) decision = %q, want %q", tc.name, callerMode%4, reply.Decision, tc.wantDecision)
					}
					if tc.wantMsgContains != "" && !strings.Contains(reply.Message, tc.wantMsgContains) && !strings.Contains(string(reply.Output), tc.wantMsgContains) {
						t.Fatalf("canonical seed %s (callerMode=%d) missing expected reason %q (msg=%q output=%q)",
							tc.name, callerMode%4, tc.wantMsgContains, reply.Message, reply.Output)
					}
				}
			}
			env.assertCanonicalPolicyOracle(t, callerMode)
		}

		// Also exercise malformed raw JSON hook input (not even valid JSON at top level)
		// to guarantee serveHook still sends a fail-closed HookReply rather than silent EOF.
		if policyMode%4 == 0 {
			badRawReply, badErr := sendServeHookPipe(t, env.d, hookMessage{
				Session: env.s.ID(),
				Token:   env.tok,
				Agent:   "agy",
				Seq:     env.seqCounter.Add(1),
				Input:   json.RawMessage(`{"hook_event_name":"PreToolUse","toolCall":123}`),
			})
			if badErr != nil {
				t.Fatalf("malformed PreToolUse JSON got err=%v, want explicit fail-closed HookReply", badErr)
			}
			if badRawReply.Decision != protocol.DecisionDeny {
				t.Fatalf("malformed PreToolUse JSON decision=%q, want deny", badRawReply.Decision)
			}
			assertReplyOutputDecision(t, badRawReply.Output, protocol.DecisionDeny)
		}

		// Invariant 3: Subagent PreTool and subagent Stop calls NEVER mutate parent
		// Session.Info() status, turns, conversation ID, approval card, auth error, or turn checkpoints.
		if isSubagentCaller {
			stopPayload := map[string]any{
				"hook_event_name":   "Stop",
				"terminationReason": "ERROR",
				"error":             "authentication expired; please sign in again",
			}
			switch callerMode % 4 {
			case 1:
				stopPayload["conversationId"] = env.subConvID
				stopPayload["rootConversationId"] = env.parentConvID
				stopPayload["isSubagent"] = true
				stopPayload["agentId"] = "sub-worker-1"
			case 2:
				stopPayload["conversationId"] = env.subConvID
				stopPayload["transcriptPath"] = env.subLog
			case 3:
				stopPayload["conversationId"] = env.otherConvID
			}
			stopBytes, err := json.Marshal(stopPayload)
			if err != nil {
				t.Fatalf("marshal subagent Stop: %v", err)
			}
			_, _ = sendServeHookPipe(t, env.d, hookMessage{
				Session: env.s.ID(),
				Token:   env.tok,
				Agent:   "agy",
				Seq:     env.seqCounter.Add(1),
				Input:   json.RawMessage(stopBytes),
			})
		}

		afterInfo := env.s.Info()
		afterCP, afterHasCP := env.d.turns.latest(env.s.ID())
		env.d.turns.mu.Lock()
		_, afterTurnOpen := env.d.turns.open[env.s.ID()]
		env.d.turns.mu.Unlock()

		if afterInfo.GetStatus() != beforeInfo.GetStatus() {
			t.Fatalf("parent status mutated from %v to %v (callerMode=%d)", beforeInfo.GetStatus(), afterInfo.GetStatus(), callerMode)
		}
		if afterInfo.GetTurns() != beforeInfo.GetTurns() {
			t.Fatalf("parent turns mutated from %d to %d (callerMode=%d)", beforeInfo.GetTurns(), afterInfo.GetTurns(), callerMode)
		}
		if afterInfo.GetConversationId() != beforeInfo.GetConversationId() {
			t.Fatalf("parent conversationId mutated from %q to %q", beforeInfo.GetConversationId(), afterInfo.GetConversationId())
		}
		if afterInfo.GetApproval().GetId() != beforeInfo.GetApproval().GetId() {
			t.Fatalf("parent approval card mutated from %q to %q", beforeInfo.GetApproval().GetId(), afterInfo.GetApproval().GetId())
		}
		if (afterInfo.GetAuthError() != nil) != (beforeInfo.GetAuthError() != nil) {
			t.Fatalf("parent AuthError mutated from %v to %v", beforeInfo.GetAuthError(), afterInfo.GetAuthError())
		}
		if afterTurnOpen != beforeTurnOpen || afterHasCP != beforeHasCP || afterCP != beforeCP {
			t.Fatalf("parent turn checkpoint mutated: open %v->%v, hasCP %v->%v, cp %+v->%+v",
				beforeTurnOpen, afterTurnOpen, beforeHasCP, afterHasCP, beforeCP, afterCP)
		}
	})
}

func TestDaemonServeHookPreToolKnownPolicyOracleAllCallerModes(t *testing.T) {
	env := newPreToolFuzzEnv(t)
	if hasErr := writePolicyState(t, env.cfgDir, env.projDir, 0, nil); hasErr {
		t.Fatal("mode 0 unexpectedly reported policy error")
	}

	beforeInfo := env.s.Info()
	beforeCP, beforeHasCP := env.d.turns.latest(env.s.ID())

	for callerMode := range uint8(4) {
		env.assertCanonicalPolicyOracle(t, callerMode)
	}

	afterInfo := env.s.Info()
	afterCP, afterHasCP := env.d.turns.latest(env.s.ID())
	if afterInfo.GetStatus() != beforeInfo.GetStatus() ||
		afterInfo.GetTurns() != beforeInfo.GetTurns() ||
		afterInfo.GetConversationId() != beforeInfo.GetConversationId() ||
		afterInfo.GetApproval().GetId() != beforeInfo.GetApproval().GetId() ||
		(afterInfo.GetAuthError() != nil) != (beforeInfo.GetAuthError() != nil) ||
		afterHasCP != beforeHasCP || afterCP != beforeCP {
		t.Fatalf("canonical PreTool oracle mutated parent session state: before=(status=%v turns=%d conv=%q approval=%q cp=%+v) after=(status=%v turns=%d conv=%q approval=%q cp=%+v)",
			beforeInfo.GetStatus(), beforeInfo.GetTurns(), beforeInfo.GetConversationId(), beforeInfo.GetApproval().GetId(), beforeCP,
			afterInfo.GetStatus(), afterInfo.GetTurns(), afterInfo.GetConversationId(), afterInfo.GetApproval().GetId(), afterCP)
	}
}
