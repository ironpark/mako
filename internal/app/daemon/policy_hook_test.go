package daemon

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/helper"
	"github.com/ironpark/mako/internal/agent/policy"
	agentreg "github.com/ironpark/mako/internal/agent/registry"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// policyDaemon is a daemon whose configuration directory holds rules, and
// a session of agent in it.
func policyDaemon(t *testing.T, agent string, rules ...policy.Rule) (*Daemon, *session.Session) {
	t.Helper()
	d := New(&config.Config{NodeID: "node"}, nil)
	d.dir = t.TempDir()
	if err := policy.SaveRules(d.dir, rules); err != nil {
		t.Fatal(err)
	}
	s, err := session.Start(session.Spec{
		ID: "policy-" + agent, NodeID: "node", Agent: agent, Project: t.TempDir(),
		Command: []string{"/bin/sh", "-c", "sleep 30"}, Cols: 80, Rows: 24,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	d.sessions.add(s)
	return d, s
}

// hook hands d one hook's input from s's agent, as its hook program does,
// and returns what it answered.
func hook(t *testing.T, d *Daemon, s *session.Session, seq int64, input string) hookReply {
	t.Helper()
	client, server := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.serveHook(t.Context(), server)
	}()
	if err := json.NewEncoder(client).Encode(hookMessage{Session: s.ID(), Token: d.hookToken(s.ID()), Seq: seq, Input: json.RawMessage(input)}); err != nil {
		t.Fatal(err)
	}
	var reply hookReply
	_ = json.NewDecoder(client).Decode(&reply)
	_ = client.Close()
	<-done
	return reply
}

// permission is a PermissionRequest hook's input for tool called with input.
func permission(tool, input string) string {
	return `{"hook_event_name":"PermissionRequest","tool_name":"` + tool + `","tool_input":` + input + `}`
}

// The approval hook evaluates rules against the whole command, not the
// line the window shows of it.
func TestApprovalHookEvaluatesTheWholeCommand(t *testing.T) {
	d, s := policyDaemon(t, "claude", policy.Rule{ID: "git", Enabled: true, Action: policy.ActionAllow, Tool: "Bash", Pattern: "git status*"})

	if r := hook(t, d, s, 1, permission("Bash", `{"command":"git status"}`)); r.Decision != protocol.DecisionAllow {
		t.Fatalf("git status: decision %q, want allow", r.Decision)
	}
	if r := hook(t, d, s, 2, permission("Bash", `{"command":"git status\nrm -rf ~"}`)); r.Decision != "" {
		t.Fatalf("git status then rm: decision %q, want it left to the user", r.Decision)
	}
	audit, err := policy.LoadAudit(d.dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(audit) != 1 || audit[0].Detail != "git status" || audit[0].RuleID != "git" {
		t.Fatalf("audit = %+v, want the one allowed call", audit)
	}
}

// A question or a plan asked with no arguments still reads as its kind,
// which rules never decide for the user.
func TestApprovalHookNeverDecidesAQuestionWithNoInput(t *testing.T) {
	d, s := policyDaemon(t, "claude", policy.Rule{ID: "all", Enabled: true, Action: policy.ActionAllow, Tool: "*"})
	for i, tool := range []string{"AskUserQuestion", "ExitPlanMode"} {
		for j, in := range []string{`{"hook_event_name":"PermissionRequest","tool_name":"` + tool + `"}`, permission(tool, "null")} {
			if r := hook(t, d, s, int64(10*i+j+1), in); r.Decision != "" {
				t.Fatalf("%s %s: decision %q, want it left to the user", tool, in, r.Decision)
			}
		}
	}
	if r := hook(t, d, s, 100, permission("Bash", `{"command":"ls"}`)); r.Decision != protocol.DecisionAllow {
		t.Fatalf("Bash under allow *: decision %q, want allow", r.Decision)
	}
}

// A rule for Edit holds for another agent's tool of the kind, OpenCode's
// apply_patch here.
func TestApprovalHookMatchesRulesByKind(t *testing.T) {
	d, s := policyDaemon(t, "opencode", policy.Rule{ID: "env", Enabled: true, Action: policy.ActionDeny, Tool: "Edit", Pattern: "*.env*", Message: "no .env"})
	r := hook(t, d, s, 1, permission("apply_patch", `{"patchText":"*** Begin Patch\n*** Update File: src/a.go\n*** Update File: .env\n*** End Patch"}`))
	if r.Decision != protocol.DecisionDeny || r.Message != "no .env" {
		t.Fatalf("apply_patch to .env: %+v, want denied by the Edit rule", r)
	}
}

// A decided approval ends the wait the agent reported before it.
func TestApprovalHookDecisionEndsTheWait(t *testing.T) {
	d, s := policyDaemon(t, "claude", policy.Rule{ID: "ls", Enabled: true, Action: policy.ActionAllow, Tool: "Bash", Pattern: "ls*"})
	s.ReportStatus(protocol.AgentWorking, 1)
	s.ReportToolStatus(protocol.AgentWaiting, 2)
	if got := s.Info().GetStatus(); got != protocol.AgentWaiting {
		t.Fatalf("status = %s, want waiting", got)
	}
	if r := hook(t, d, s, 3, permission("Bash", `{"command":"ls -la"}`)); r.Decision != protocol.DecisionAllow {
		t.Fatalf("decision %q, want allow", r.Decision)
	}
	if got := s.Info().GetStatus(); got != protocol.AgentWorking {
		t.Fatalf("status after the decision = %s, want working", got)
	}

	// An approval the window holds for another call stands.
	if _, ok := s.BeginApproval(3, &protocol.Approval{Id: "held", Tool: "Bash"}); !ok {
		t.Fatal("BeginApproval refused")
	}
	if r := hook(t, d, s, 4, permission("Bash", `{"command":"ls"}`)); r.Decision != protocol.DecisionAllow {
		t.Fatalf("decision %q, want allow", r.Decision)
	}
	if got := s.Info().GetApproval().GetId(); got != "held" {
		t.Fatalf("held approval = %q, want it kept", got)
	}
}

// The approval hook reads a call's paths against its session's project:
// an absolute path in it reads as its relative one, and one that climbs
// out of it with ../ does not.
func TestApprovalHookReadsPathsInTheProject(t *testing.T) {
	d, s := policyDaemon(t, "claude", policy.Rule{ID: "src", Enabled: true, Action: policy.ActionAllow, Tool: "Edit", Pattern: "src/*"})
	in := func(path string) string {
		b, _ := json.Marshal(map[string]string{"file_path": path, "old_string": "a", "new_string": "b"})
		return string(b)
	}
	if r := hook(t, d, s, 1, permission("Edit", in(filepath.Join(s.Info().GetProject(), "src", "a.go")))); r.Decision != protocol.DecisionAllow {
		t.Fatalf("an edit of src/a.go by its absolute path: decision %q, want allow", r.Decision)
	}
	if r := hook(t, d, s, 2, permission("Edit", in("src/../../.bashrc"))); r.Decision != "" {
		t.Fatalf("an edit out of the project: decision %q, want it left to the user", r.Decision)
	}
}

// Rules the daemon cannot read allow no call: it is left to the user, and
// a repository's deny rule still denies.
func TestApprovalHookFailsClosedOnUnreadableRules(t *testing.T) {
	d, s := policyDaemon(t, "claude")
	if err := os.WriteFile(filepath.Join(d.dir, "policies.json"), []byte(`[{"id":"all","enabled":true,"action":"allow","tool":"*"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if r := hook(t, d, s, 1, permission("Bash", `{"command":"ls"}`)); r.Decision != "" {
		t.Fatalf("ls under a broken policies.json: decision %q, want it left to the user", r.Decision)
	}
	proj := s.Info().GetProject()
	if err := os.MkdirAll(filepath.Join(proj, ".mako"), 0o755); err != nil {
		t.Fatal(err)
	}
	deny := "[[rule]]\nid = \"rm\"\nenabled = true\naction = \"deny\"\ntool = \"Bash\"\npattern = \"rm *\"\n"
	if err := os.WriteFile(filepath.Join(proj, ".mako", "policy.toml"), []byte(deny), 0o600); err != nil {
		t.Fatal(err)
	}
	if r := hook(t, d, s, 2, permission("Bash", `{"command":"rm -rf ~"}`)); r.Decision != protocol.DecisionDeny {
		t.Fatalf("rm under a project deny rule: decision %q, want deny", r.Decision)
	}
}

// runFakeAgyPreToolHarness simulates agy 1.5.25's PreToolUse execution loop:
// runs helper.RunHook with the trailing flags against sock, interprets the
// hook's stdout JSON identically to agy 1.5.25 (only executing the tool when
// decision=="allow" or stdout is empty in YOLO mode; blocking on "deny" or
// empty "{}"), and if permitted executes the real tool action (creating
// sentinelPath on disk). Returns whether the tool actually executed and the
// elapsed duration.
func runFakeAgyPreToolHarness(t *testing.T, sock, timeoutMs string, payload []byte, sentinelPath string, yolo bool) (executed bool, hookOut string, elapsed time.Duration) {
	t.Helper()
	_ = os.Remove(sentinelPath)
	fallback := `{"decision":"deny","reason":"Mako policy service unavailable"}` + "\n"
	fbB64 := base64.RawURLEncoding.EncodeToString([]byte(fallback))

	var out bytes.Buffer
	start := time.Now()
	helper.RunHook(
		[]string{sock, "PreToolUse", "--reply", "--timeout-ms", timeoutMs, "--fallback-b64", fbB64},
		bytes.NewReader(payload),
		&out,
	)
	elapsed = time.Since(start)
	hookOut = out.String()

	trimmed := strings.TrimSpace(hookOut)
	allowRun := false
	if trimmed == "" {
		// Empirically verified on agy 1.5.25: empty stdout delegates to agy's
		// permission mode (executes in YOLO, prompts/blocks in default headless).
		allowRun = yolo
	} else {
		var resp struct {
			Decision string `json:"decision"`
		}
		if json.Unmarshal([]byte(trimmed), &resp) == nil && resp.Decision == "allow" {
			allowRun = true
		}
	}
	if allowRun {
		if err := os.WriteFile(sentinelPath, []byte("ran"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	_, err := os.Stat(sentinelPath)
	return err == nil, hookOut, elapsed
}

func TestAgyPreToolHarnessBlocksRealToolExecutionAcrossFailureModes(t *testing.T) {
	d, s := policyDaemon(t, "agy",
		policy.Rule{ID: "deny-rm", Enabled: true, Action: policy.ActionDeny, Tool: "Bash", Pattern: "rm *", Message: "no rm"},
		policy.Rule{ID: "allow-echo", Enabled: true, Action: policy.ActionAllow, Tool: "Bash", Pattern: "echo *"},
	)
	runDir, err := os.MkdirTemp("/tmp", "mako-pt-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(runDir) })
	d.hookBinary = "/bin/false"
	d.listenHooks(t.Context(), runDir)
	if err := d.giveHookToken(s.ID()); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(runDir, "hooks.sock")
	sentinel := filepath.Join(t.TempDir(), "sentinel")
	t.Setenv("MAKO_SESSION", s.ID())

	preToolPayload := func(cmd string) []byte {
		b, _ := json.Marshal(map[string]any{
			"conversationId":     "11111111-1111-1111-1111-111111111111",
			"rootConversationId": "11111111-1111-1111-1111-111111111111",
			"cwd":                s.Info().GetProject(),
			"toolCall": map[string]any{
				"id":   "call_1",
				"name": "run_command",
				"args": map[string]any{"CommandLine": cmd},
			},
		})
		return b
	}

	// 1. Explicit ActionDeny blocks execution even in YOLO mode.
	ran, out, _ := runFakeAgyPreToolHarness(t, sock, "1500", preToolPayload("rm -rf /tmp/foo"), sentinel, true)
	if ran {
		t.Fatalf("deny rule failed to prevent tool execution! hookOut=%q", out)
	}
	if !strings.Contains(out, `"decision":"deny"`) || !strings.Contains(out, "no rm") {
		t.Fatalf("unexpected deny output: %q", out)
	}

	// 2. Explicit ActionAllow executes even in default (non-YOLO) mode.
	ran, out, _ = runFakeAgyPreToolHarness(t, sock, "1500", preToolPayload("echo hi"), sentinel, false)
	if !ran {
		t.Fatalf("allow rule did not permit tool execution! hookOut=%q", out)
	}

	// 3. Unmatched normal tool call passes through (empty stdout): runs in YOLO, blocked in default.
	ran, out, _ = runFakeAgyPreToolHarness(t, sock, "1500", preToolPayload("ls -la"), sentinel, true)
	if !ran || out != "" {
		t.Fatalf("unmatched YOLO call: ran=%v out=%q, want ran=true empty stdout", ran, out)
	}
	ran, out, _ = runFakeAgyPreToolHarness(t, sock, "1500", preToolPayload("ls -la"), sentinel, false)
	if ran || out != "" {
		t.Fatalf("unmatched default call: ran=%v out=%q, want ran=false empty stdout", ran, out)
	}

	// 4. Corrupt policy file -> VerdictFallback -> blocked even in YOLO mode!
	if err := os.WriteFile(filepath.Join(d.dir, "policies.json"), []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	ran, out, _ = runFakeAgyPreToolHarness(t, sock, "1500", preToolPayload("echo hi"), sentinel, true)
	if ran {
		t.Fatalf("corrupt policy allowed execution! hookOut=%q", out)
	}
	if !strings.Contains(out, `"decision":"deny"`) {
		t.Fatalf("corrupt policy output = %q, want deny", out)
	}

	// Restore valid policies.
	if err := policy.SaveRules(d.dir, []policy.Rule{
		{ID: "deny-rm", Enabled: true, Action: policy.ActionDeny, Tool: "Bash", Pattern: "rm *"},
	}); err != nil {
		t.Fatal(err)
	}

	// 5. Malformed PreToolUse payload (missing tool name / non-object args) -> fail closed!
	ran, out, _ = runFakeAgyPreToolHarness(t, sock, "1500", []byte(`{"toolCall":{"name":"","args":{}}}`), sentinel, true)
	if ran || !strings.Contains(out, `"decision":"deny"`) {
		t.Fatalf("missing tool name: ran=%v out=%q, want blocked", ran, out)
	}
	ran, out, _ = runFakeAgyPreToolHarness(t, sock, "1500", []byte(`{"toolCall":{"name":"run_command","args":"bad"}}`), sentinel, true)
	if ran || !strings.Contains(out, `"decision":"deny"`) {
		t.Fatalf("non-object args: ran=%v out=%q, want blocked", ran, out)
	}

	// 6. Oversized payload (> 1 MiB) -> fail closed within deadline!
	oversized := []byte(`{"pad":"` + strings.Repeat("x", hookLimit+128) + `"}`)
	ran, out, elapsed := runFakeAgyPreToolHarness(t, sock, "1500", oversized, sentinel, true)
	if ran || !strings.Contains(out, `"decision":"deny"`) || elapsed > time.Second {
		t.Fatalf("oversized payload: ran=%v elapsed=%v out=%q", ran, elapsed, out)
	}

	// 7. Wrong token (EOF) -> fail closed well within 8s!
	if err := os.WriteFile(hookTokenFile(runDir, s.ID()), []byte("wrong-token"), 0o600); err != nil {
		t.Fatal(err)
	}
	ran, out, elapsed = runFakeAgyPreToolHarness(t, sock, "1500", preToolPayload("echo hi"), sentinel, true)
	if ran || !strings.Contains(out, `"decision":"deny"`) || elapsed > 2*time.Second {
		t.Fatalf("wrong token: ran=%v elapsed=%v out=%q", ran, elapsed, out)
	}

	// 8. Daemon unreachable / absent socket -> fail closed within monotonic deadline!
	deadSock := filepath.Join(runDir, "dead.sock")
	ran, out, elapsed = runFakeAgyPreToolHarness(t, deadSock, "400", preToolPayload("echo hi"), sentinel, true)
	if ran || !strings.Contains(out, `"decision":"deny"`) || elapsed > 1200*time.Millisecond {
		t.Fatalf("dead daemon: ran=%v elapsed=%v out=%q", ran, elapsed, out)
	}

	// 9. Daemon hung beyond timeout -> fail closed within monotonic deadline!
	hungSock := filepath.Join(runDir, "hung.sock")
	hln, err := net.Listen("unix", hungSock)
	if err != nil {
		t.Fatal(err)
	}
	defer hln.Close()
	go func() {
		conn, err := hln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		time.Sleep(3 * time.Second)
	}()
	ran, out, elapsed = runFakeAgyPreToolHarness(t, hungSock, "350", preToolPayload("echo hi"), sentinel, true)
	if ran || !strings.Contains(out, `"decision":"deny"`) || elapsed > 1200*time.Millisecond {
		t.Fatalf("hung daemon: ran=%v elapsed=%v out=%q", ran, elapsed, out)
	}

	// 10. Non-Mako session (no MAKO_SESSION/AGENT_MAKO_SESSION) -> exits immediately with empty stdout!
	t.Setenv("MAKO_SESSION", "")
	t.Setenv("AGENT_MAKO_SESSION", "")
	ran, out, elapsed = runFakeAgyPreToolHarness(t, deadSock, "1500", preToolPayload("echo hi"), sentinel, true)
	if !ran || out != "" || elapsed > 300*time.Millisecond {
		t.Fatalf("non-mako session: ran=%v elapsed=%v out=%q", ran, elapsed, out)
	}
}

func TestAgyPreToolSubagentCwdMultiTargetAndAuditCoalescing(t *testing.T) {
	d, s := policyDaemon(t, "agy",
		policy.Rule{ID: "allow-read", Enabled: true, Action: policy.ActionAllow, Tool: "Read"},
		policy.Rule{ID: "deny-secret", Enabled: true, Action: policy.ActionDeny, Tool: "Edit", Pattern: "*.env*", Message: "no env edits"},
		policy.Rule{ID: "deny-del", Enabled: true, Action: policy.ActionDeny, Tool: "delete_directory", Pattern: "secrets*"},
	)
	proj := s.Info().GetProject()
	subDir := filepath.Join(proj, "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Also put a repo .mako/policy.toml deny rule in proj, and a decoy dir with NO policy.
	if err := os.MkdirAll(filepath.Join(proj, ".mako"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(proj, ".mako", "policy.toml"), []byte("[[rule]]\nid = \"repo-rm\"\nenabled = true\naction = \"deny\"\ntool = \"Bash\"\npattern = \"rm *\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	decoyDir := t.TempDir()

	// Seed parent conversation state so we can verify subagent / unknown PreToolUse
	// never mutates parent UI status or bound conversation.
	s.ReportStatus(protocol.AgentWorking, 1)
	s.SetConversation("parent-conv-id", "/tmp/parent.jsonl")
	d.conversations.binding.Lock()
	d.conversations.commitStatusPin(s, "parent-conv-id", 1)
	d.conversations.binding.Unlock()

	// 1. Subagent PreToolUse with forged cwd pointing to decoyDir STILL loads
	// project policy from trusted s.Info().GetProject() and blocks `rm`.
	subPayload := `{"hook_event_name":"PreToolUse","conversationId":"sub-conv-id","rootConversationId":"parent-conv-id","cwd":"` + decoyDir + `","toolCall":{"name":"run_command","args":{"CommandLine":"rm -rf foo"}}}`
	r := hook(t, d, s, 2, subPayload)
	if r.Decision != protocol.DecisionDeny || !strings.Contains(string(r.Output), `"decision":"deny"`) {
		t.Fatalf("subagent rm with decoy cwd = %+v, want deny from trusted project root", r)
	}
	if s.Info().GetConversationId() != "parent-conv-id" || s.Info().GetStatus() != protocol.AgentWorking {
		t.Fatalf("subagent PreToolUse mutated parent state: conv=%q status=%v", s.Info().GetConversationId(), s.Info().GetStatus())
	}

	// 2. Unflushed / pinnedElsewhere conversation PreToolUse gets explicit HookReply (never EOF).
	otherPayload := `{"hook_event_name":"PreToolUse","conversationId":"other-conv-id","cwd":"` + proj + `","toolCall":{"name":"run_command","args":{"CommandLine":"ls"}}}`
	client, server := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.serveHook(t.Context(), server)
	}()
	_ = json.NewEncoder(client).Encode(hookMessage{Session: s.ID(), Token: d.hookToken(s.ID()), Seq: 3, Input: json.RawMessage(otherPayload)})
	var otherReply hookReply
	if err := json.NewDecoder(client).Decode(&otherReply); err != nil {
		t.Fatalf("expected explicit HookReply for pinnedElsewhere PreToolUse, got err: %v", err)
	}
	_ = client.Close()
	<-done

	// 3. Multi-target move in subdir cwd: both source and target checked.
	moveDst := `{"hook_event_name":"PreToolUse","conversationId":"parent-conv-id","cwd":"` + subDir + `","toolCall":{"name":"move","args":{"SrcAbsolutePathUri":"file://` + filepath.Join(subDir, "a.txt") + `","DstAbsolutePathUri":"file://` + filepath.Join(proj, ".env") + `"}}}`
	if r := hook(t, d, s, 4, moveDst); r.Decision != protocol.DecisionDeny {
		t.Fatalf("move to .env = %+v, want deny", r)
	}
	moveSrc := `{"hook_event_name":"PreToolUse","conversationId":"parent-conv-id","cwd":"` + subDir + `","toolCall":{"name":"move","args":{"SourcePath":"../.env","DestinationPath":"clean.txt"}}}`
	if r := hook(t, d, s, 5, moveSrc); r.Decision != protocol.DecisionDeny {
		t.Fatalf("move from ../.env = %+v, want deny", r)
	}

	// 4. delete_directory in subdir cwd: relative path ../secrets resolves to secrets -> denied.
	delDir := `{"hook_event_name":"PreToolUse","conversationId":"parent-conv-id","cwd":"` + subDir + `","toolCall":{"name":"delete_directory","args":{"DirectoryPath":"../secrets"}}}`
	if r := hook(t, d, s, 6, delDir); r.Decision != protocol.DecisionDeny {
		t.Fatalf("delete_directory ../secrets = %+v, want deny", r)
	}

	// 5. High-frequency ActionAllow coalesces in policies-audit.json, while every
	// ActionDeny is recorded immediately without coalescing.
	for i := 0; i < 5; i++ {
		readPayload := `{"hook_event_name":"PreToolUse","conversationId":"parent-conv-id","cwd":"` + proj + `","toolCall":{"name":"read_file","args":{"Path":"` + filepath.Join(proj, "a.go") + `"}}}`
		if r := hook(t, d, s, int64(10+i), readPayload); r.Decision != protocol.DecisionAllow {
			t.Fatalf("read %d = %+v, want allow", i, r)
		}
	}
	audit, err := policy.LoadAudit(d.dir)
	if err != nil {
		t.Fatal(err)
	}
	var allowCount, denyCount int
	for _, entry := range audit {
		if entry.Action == policy.ActionAllow && entry.RuleID == "allow-read" {
			allowCount++
		}
		if entry.Action == policy.ActionDeny {
			denyCount++
		}
	}
	if allowCount != 1 {
		t.Fatalf("coalesced allow audit count = %d, want 1 (all 5 repeats within window coalesced)", allowCount)
	}
	if denyCount != 4 {
		t.Fatalf("deny audit count = %d, want 4 (every deny logged immediately)", denyCount)
	}
}

func TestAgyHookInstallFailureFailsClosedWhenDenyRulesActive(t *testing.T) {
	d, s := policyDaemon(t, "agy",
		policy.Rule{ID: "deny-rm", Enabled: true, Action: policy.ActionDeny, Agents: []string{"agy"}, Tool: "Bash", Pattern: "rm *"},
	)
	hooks, ok := agentreg.As[agent.Hooks]("agy")
	if !ok {
		t.Fatal("agy hooks driver missing")
	}
	// Active deny rule targeting agy -> WithHooks failure MUST reject launch.
	if err := d.checkHookInstallFailure("agy", s.Info().GetProject(), hooks); err == nil {
		t.Fatal("expected fail-closed error when active deny rule targets agy")
	}
	// With no deny rules and valid policies -> allowed (warns only).
	if err := policy.SaveRules(d.dir, []policy.Rule{
		{ID: "allow-read", Enabled: true, Action: policy.ActionAllow, Agents: []string{"agy"}, Tool: "Read"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := d.checkHookInstallFailure("agy", s.Info().GetProject(), hooks); err != nil {
		t.Fatalf("unexpected error without deny rules: %v", err)
	}
}

func TestAgyStopErrorAndCanceledAndOneShotExitZeroAuthError(t *testing.T) {
	d, s := policyDaemon(t, "agy")
	s.ReportStatus(protocol.AgentWorking, 1)

	// Stop with terminationReason="ERROR" + auth error records enriched AuthError and moves to Idle (not Done).
	stopErr := `{"hook_event_name":"Stop","terminationReason":"ERROR","error":"authentication expired; please sign in again"}`
	hook(t, d, s, 2, stopErr)
	info := s.Info()
	if info.GetStatus() != protocol.AgentIdle {
		t.Fatalf("status after Stop ERROR = %v, want Idle", info.GetStatus())
	}
	if info.GetAuthError() == nil || info.GetAuthError().GetKind() != protocol.AuthErrorOAuthExpired {
		t.Fatalf("AuthError = %+v, want OAuthExpired", info.GetAuthError())
	}
	if !strings.Contains(info.GetAuthError().GetGuidance(), "sign-in") {
		t.Fatalf("expected SignInDiagnoser note in guidance, got %q", info.GetAuthError().GetGuidance())
	}

	// Stop with terminationReason="USER_CANCELED" moves to Idle without Done.
	s.ReportStatus(protocol.AgentWorking, 3)
	s.ClearAuthError(3)
	hook(t, d, s, 4, `{"hook_event_name":"Stop","terminationReason":"USER_CANCELED","error":""}`)
	if got := s.Info().GetStatus(); got != protocol.AgentIdle {
		t.Fatalf("status after Stop USER_CANCELED = %v, want Idle", got)
	}

	// OneShot exit-0 with {"is_error":true,"error":"authentication expired; please sign in again"}
	// classifies as CodeAuthError enriched with SignInDiagnoser.
	fakeBin := filepath.Join(t.TempDir(), "agy")
	script := "#!/bin/sh\nprintf '%s\\n' '{\"is_error\":true,\"error\":\"authentication expired; please sign in again\"}'\nexit 0\n"
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	d2 := New(&config.Config{
		NodeID: "node",
		Agents: map[string]agentspec.Agent{"agy": {Command: []string{fakeBin}}},
	}, nil)
	d2.dir = t.TempDir()
	_, err := d2.runAgentPromptWith(t.Context(), &protocol.RunAgentPrompt{
		Agent:   "agy",
		Prompt:  "hello",
		Format:  "json",
		Project: t.TempDir(),
	}, oneShotOptions{skipTemplateGate: true})
	var coded *protocol.CodedError
	if !errors.As(err, &coded) || coded.Code != protocol.CodeAuthError {
		t.Fatalf("exit-0 is_error auth error = %v, want CodedError(CodeAuthError)", err)
	}
	if !strings.Contains(coded.Message, "sign-in") {
		t.Fatalf("expected SignInDiagnoser note in one-shot error, got %q", coded.Message)
	}
}
