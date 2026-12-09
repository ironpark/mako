//go:build unix

package daemon

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	omprpc "github.com/can1357/oh-my-pi/sdk/go/omp-rpc"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/agent/transcript"
	"github.com/ironpark/mako/internal/app/daemon/sessionstore"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/mesh/sshremote"
	"github.com/ironpark/mako/internal/sys/sandbox"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"google.golang.org/protobuf/proto"
)

func startTestDaemonForBranch(t *testing.T, agentCmd []string) (*Daemon, *client.Client) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("MAKO_HOME", dir)
	cfg := config.Default()
	cfg.P2P.Disabled = true
	cfg.Agents = map[string]agentspec.Agent{
		"agy":    {Command: agentCmd},
		"claude": {Command: agentCmd},
	}
	d := New(cfg, slog.New(slog.NewTextHandler(io.Discard, nil)))
	d.dir = dir
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	select {
	case <-d.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not become ready")
	}
	c, err := client.Dial(t.Context(), d.Socket())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return d, c
}

func writeAgyTurnLine(step int, role, text, meta string) string {
	switch role {
	case "user":
		content := "<USER_REQUEST>\n" + text + "\n</USER_REQUEST>"
		if meta != "" {
			content += "\n<ADDITIONAL_METADATA>\n" + meta + "\n</ADDITIONAL_METADATA>"
		}
		b, _ := json.Marshal(map[string]any{
			"step_index": step,
			"source":     "USER_EXPLICIT",
			"type":       "USER_INPUT",
			"status":     "DONE",
			"created_at": time.Date(2026, 12, 7, 1, step, 0, 0, time.UTC).Format(time.RFC3339),
			"content":    content,
		})
		return string(b) + "\n"
	default:
		b, _ := json.Marshal(map[string]any{
			"step_index": step,
			"source":     "MODEL",
			"type":       "PLANNER_RESPONSE",
			"status":     "DONE",
			"created_at": time.Date(2026, 12, 7, 1, step, 0, 0, time.UTC).Format(time.RFC3339),
			"content":    text,
		})
		return string(b) + "\n"
	}
}

func TestBranchSessionFromTurnCutoffAnchorsGoalAndDraft(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	project := t.TempDir()

	// Fake agent binary prints a ready line so initialPromptReady detects it,
	// then captures any initial handoff prompt typed into stdin.
	promptCapture := filepath.Join(t.TempDir(), "branch-stdin.log")
	agentScript := filepath.Join(t.TempDir(), "fake-agent.sh")
	scriptBody := "#!/bin/sh\nstty -echo 2>/dev/null\nprintf '\\033[?2004hready\\n'\ncat >> " + promptCapture + "\n"
	if err := os.WriteFile(agentScript, []byte(scriptBody), 0o755); err != nil {
		t.Fatal(err)
	}

	d, cli := startTestDaemonForBranch(t, []string{agentScript})

	convID := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	logPath := filepath.Join(home, ".gemini", "antigravity-cli", "brain", convID, ".system_generated", "logs", "transcript_full.jsonl")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		t.Fatal(err)
	}

	// Build a multi-turn agy transcript with:
	// - Turn 0: "initial request ALPHA"
	// - Turn 1: "/goal early active goal EARLY_GOAL" (sets goal at turn 1)
	// - Turn 2: "continue" (first duplicate)
	// - Turn 3: "continue" (second duplicate) -> selected branch target!
	// - Turn 4: "/goal future leaked goal FUTURE_GOAL_SECRET" (MUST NOT LEAK!)
	// - Turn 5: "post-branch secret TURN5_SECRET" (MUST NOT LEAK!)
	const goalMeta = "/goal is a [Slash Command]:\nLong running goal."
	var sb strings.Builder
	sb.WriteString(writeAgyTurnLine(1, "user", "initial request ALPHA", ""))
	sb.WriteString(writeAgyTurnLine(2, "assistant", "ack ALPHA", ""))
	sb.WriteString(writeAgyTurnLine(3, "user", "/goal early active goal EARLY_GOAL", goalMeta))
	sb.WriteString(writeAgyTurnLine(4, "assistant", "working on EARLY_GOAL", ""))
	sb.WriteString(writeAgyTurnLine(5, "user", "continue", ""))
	sb.WriteString(writeAgyTurnLine(6, "assistant", "progress after first continue PROGRESS_1", ""))
	sb.WriteString(writeAgyTurnLine(7, "user", "continue", ""))
	sb.WriteString(writeAgyTurnLine(8, "assistant", "reply after second continue POST_T_LEAK", ""))
	sb.WriteString(writeAgyTurnLine(9, "user", "/goal future leaked goal FUTURE_GOAL_SECRET", goalMeta))
	sb.WriteString(writeAgyTurnLine(10, "assistant", "working on FUTURE_GOAL_SECRET", ""))
	sb.WriteString(writeAgyTurnLine(11, "user", "post-branch secret TURN5_SECRET", ""))
	sb.WriteString(writeAgyTurnLine(12, "assistant", "reply TURN5_SECRET", ""))
	if err := os.WriteFile(logPath, []byte(sb.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	// Start source session with a live PID and active post-T live goal (FUTURE_GOAL_SECRET).
	src, err := session.Start(session.Spec{
		ID:       "src-branch-sess",
		NodeID:   d.config().NodeID,
		Agent:    "agy",
		Project:  project,
		Command:  testSleepCommand(),
		OnChange: d.pokeStatus,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = src.Close() })
	srcPID := src.PID()
	src.SetConversation(convID, logPath)
	src.ReportGoal(convID, &protocol.GoalStatus{
		Source:          "agy",
		Status:          protocol.GoalActive,
		Text:            "future leaked goal FUTURE_GOAL_SECRET",
		SourceSessionId: convID,
		SourceRevision:  "live-future-rev",
	})
	d.sessions.add(src)
	srcInfo := src.Info()
	seedTestRecord(t, d, sessionstore.Record{
		ID:    src.ID(),
		Def:   sessionstore.Definition{Request: &protocol.OpenSession{Agent: "agy", Project: project}, NodeID: srcInfo.GetNodeId(), Agent: srcInfo.GetAgent()},
		Place: sessionstore.Place{Project: project},
		Conv:  sessionstore.Conversation{ConversationID: convID, TranscriptPath: logPath},
	})

	// 1. Stale expected_conversation_id must be rejected with CodeChanged.
	_, err = cli.BranchSessionFromTurn(t.Context(), &protocol.BranchSessionFromTurn{
		SourceSessionId:        src.ID(),
		ExpectedConversationId: "stale-conv-id",
		PromptSha256:           protocol.PromptSHA256("continue"),
		SegmentUserTurn:        proto.Uint32(3),
	})
	if !protocol.HasCode(err, protocol.CodeChanged) {
		t.Fatalf("stale convID err = %v, want CodeChanged", err)
	}

	// 2. Partial-history (SegmentUserTurn == nil) with duplicate prompt "continue" must reject as ambiguous.
	_, err = cli.BranchSessionFromTurn(t.Context(), &protocol.BranchSessionFromTurn{
		SourceSessionId:        src.ID(),
		ExpectedConversationId: convID,
		PromptSha256:           protocol.PromptSHA256("continue"),
	})
	if !protocol.HasCode(err, protocol.CodeChanged) {
		t.Fatalf("ambiguous duplicate prompt err = %v, want CodeChanged", err)
	}

	// 3. Mismatched prompt hash at Turn 3 must reject with CodeChanged.
	_, err = cli.BranchSessionFromTurn(t.Context(), &protocol.BranchSessionFromTurn{
		SourceSessionId:        src.ID(),
		ExpectedConversationId: convID,
		PromptSha256:           protocol.PromptSHA256("wrong prompt"),
		SegmentUserTurn:        proto.Uint32(3),
	})
	if !protocol.HasCode(err, protocol.CodeChanged) {
		t.Fatalf("mismatched prompt hash err = %v, want CodeChanged", err)
	}

	// 4. Valid verified-anchor branch at Turn 3 (second "continue"):
	//    - Includes Turns 0..2 (ALPHA, EARLY_GOAL, first continue + PROGRESS_1)
	//    - Includes EARLY_GOAL in handoff, NEVER FUTURE_GOAL_SECRET or POST_T_LEAK or TURN5_SECRET
	//    - Seeds "continue" into the new session's shared composer draft
	//    - Leaves source session PID, state, and transcript untouched!
	res, err := cli.BranchSessionFromTurn(t.Context(), &protocol.BranchSessionFromTurn{
		SourceSessionId:        src.ID(),
		ExpectedConversationId: convID,
		PromptSha256:           protocol.PromptSHA256("continue"),
		SegmentUserTurn:        proto.Uint32(3),
	})
	if err != nil {
		t.Fatalf("BranchSessionFromTurn(turn 3): %v", err)
	}
	branchID := res.GetSession().GetId()
	if branchID == "" || branchID == src.ID() {
		t.Fatalf("expected distinct new branch session ID, got %q", branchID)
	}
	t.Cleanup(func() { _ = d.closeSession(branchID) })

	if res.GetDraftPrompt() != "continue" {
		t.Fatalf("DraftPrompt = %q, want %q", res.GetDraftPrompt(), "continue")
	}
	if res.GetHandoff().GetTotalTurns() != 3 {
		t.Fatalf("Handoff.TotalTurns = %d, want 3 (turns 0..2 strictly before turn 3)", res.GetHandoff().GetTotalTurns())
	}
	if res.GetHandoff().GetMcpPointers() {
		t.Fatal("Handoff.McpPointers must be false for branched sessions")
	}

	// Verify source session was NOT stopped, mutated, or truncated.
	if src.PID() != srcPID || src.Info().GetState() != protocol.StateRunning || src.Info().GetConversationId() != convID {
		t.Fatalf("source session was mutated: pid=%d (want %d), state=%q, conv=%q", src.PID(), srcPID, src.Info().GetState(), src.Info().GetConversationId())
	}

	// Verify the new session's shared host draft is pre-populated with "continue".
	branchLive, ok := d.sessions.get(branchID)
	if !ok {
		t.Fatalf("branched session %q not live", branchID)
	}
	h, releaseHost, err := d.host(t.Context(), branchLive)
	if err != nil {
		t.Fatalf("host(%s): %v", branchID, err)
	}
	defer releaseHost()
	h.mu.Lock()
	gotDraft := h.state.GetDraft().GetText()
	h.mu.Unlock()
	if gotDraft != "continue" {
		t.Fatalf("new session shared host draft = %q, want %q", gotDraft, "continue")
	}

	// Wait for initial handoff prompt delivery to the branched agent's stdin and
	// verify ZERO post-T bytes and ZERO post-T goal leaked!
	branchLive.SetStatus(protocol.AgentIdle)
	waitUntil(t, 5*time.Second, func() bool {
		raw, _ := os.ReadFile(promptCapture)
		return strings.Contains(string(raw), "PROGRESS_1")
	}, "branched handoff prompt did not reach new agent stdin")
	rawPrompt, _ := os.ReadFile(promptCapture)
	handedOff := string(rawPrompt)
	if !strings.Contains(handedOff, "initial request ALPHA") || !strings.Contains(handedOff, "early active goal EARLY_GOAL") {
		t.Fatalf("handoff prompt missing pre-T content/goal:\n%s", handedOff)
	}
	for _, forbidden := range []string{"FUTURE_GOAL_SECRET", "POST_T_LEAK", "TURN5_SECRET", "read_agent("} {
		if strings.Contains(handedOff, forbidden) {
			t.Fatalf("handoff prompt leaked post-T/MCP token %q:\n%s", forbidden, handedOff)
		}
	}

	// 5. Branch at Turn 0 (segment 0, T == 0): 0 prior turns -> fresh session
	//    with NO handoff prompt, yet turn 0's prompt IS seeded in shared draft!
	res0, err := cli.BranchSessionFromTurn(t.Context(), &protocol.BranchSessionFromTurn{
		SourceSessionId:        src.ID(),
		ExpectedConversationId: convID,
		PromptSha256:           protocol.PromptSHA256("initial request ALPHA"),
		SegmentUserTurn:        proto.Uint32(0),
	})
	if err != nil {
		t.Fatalf("BranchSessionFromTurn(turn 0): %v", err)
	}
	branch0ID := res0.GetSession().GetId()
	t.Cleanup(func() { _ = d.closeSession(branch0ID) })
	if res0.GetHandoff().GetTotalTurns() != 0 {
		t.Fatalf("turn 0 Handoff.TotalTurns = %d, want 0", res0.GetHandoff().GetTotalTurns())
	}
	if res0.GetDraftPrompt() != "initial request ALPHA" {
		t.Fatalf("turn 0 DraftPrompt = %q, want %q", res0.GetDraftPrompt(), "initial request ALPHA")
	}
	branch0Live, ok := d.sessions.get(branch0ID)
	if !ok {
		t.Fatalf("branch0 session %q not live", branch0ID)
	}
	h0, releaseHost0, err := d.host(t.Context(), branch0Live)
	if err != nil {
		t.Fatalf("host(%s): %v", branch0ID, err)
	}
	defer releaseHost0()
	h0.mu.Lock()
	gotDraft0 := h0.state.GetDraft().GetText()
	h0.mu.Unlock()
	if gotDraft0 != "initial request ALPHA" {
		t.Fatalf("turn 0 shared host draft = %q, want %q", gotDraft0, "initial request ALPHA")
	}

	// 6. Verify prior SwitchSessionAgent segment inclusion:
	//    Attach a prior segment 0 to saved.Segments and branch from current segment (index 1) turn 1.
	priorConvID := "11111111-1111-1111-1111-111111111111"
	priorLogPath := filepath.Join(home, ".gemini", "antigravity-cli", "brain", priorConvID, ".system_generated", "logs", "transcript_full.jsonl")
	if err := os.MkdirAll(filepath.Dir(priorLogPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(priorLogPath, []byte(
		writeAgyTurnLine(1, "user", "prior segment turn ZERO_SEG", "")+
			writeAgyTurnLine(2, "assistant", "prior segment reply ZERO_SEG_REPLY", ""),
	), 0o600); err != nil {
		t.Fatal(err)
	}
	entry := mustTestRecord(t, d, src.ID())
	entry.Conv.Segments = []sessionstore.TranscriptSegment{{
		Agent:          "agy",
		Project:        project,
		ConversationID: priorConvID,
		TranscriptPath: priorLogPath,
		TurnCount:      1,
	}}
	seedTestRecord(t, d, *entry)

	// Branch at current segment (latest, SegmentIndex == nil) Turn 1 ("/goal early active goal EARLY_GOAL"):
	// priorTurns should include Segment 0's 1 turn + Segment 1's Turn 0 = 2 total turns!
	resSeg, err := cli.BranchSessionFromTurn(t.Context(), &protocol.BranchSessionFromTurn{
		SourceSessionId:        src.ID(),
		ExpectedConversationId: convID,
		PromptSha256:           protocol.PromptSHA256("/goal early active goal EARLY_GOAL"),
		SegmentUserTurn:        proto.Uint32(1),
	})
	if err != nil {
		t.Fatalf("BranchSessionFromTurn(multi-segment): %v", err)
	}
	t.Cleanup(func() { _ = d.closeSession(resSeg.GetSession().GetId()) })
	if resSeg.GetHandoff().GetTotalTurns() != 2 {
		t.Fatalf("multi-segment Handoff.TotalTurns = %d, want 2 (1 prior segment turn + 1 current pre-T turn)", resSeg.GetHandoff().GetTotalTurns())
	}

	// 7. Direct-SSH session must be rejected with CodeUnsupported.
	sshSess, err := session.StartHeadless(session.Spec{
		ID:     "ssh-branch-src",
		NodeID: "ssh:box",
		Agent:  "agy",
		Remote: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer sshSess.ExitHeadless(0)
	d.sessions.add(sshSess)
	_, err = d.branchSessionFromTurn(t.Context(), &protocol.BranchSessionFromTurn{
		NodeId:          "ssh:box",
		SourceSessionId: sshSess.ID(),
		PromptSha256:    protocol.PromptSHA256("hello"),
	})
	if !protocol.HasCode(err, protocol.CodeUnsupported) {
		t.Fatalf("direct-SSH branch err = %v, want CodeUnsupported", err)
	}
}

func claudeJSONLine(t *testing.T, v map[string]any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b) + "\n"
}

// TestBranchSessionFromTurnResumeIsolation verifies that branching a Claude
// session originally launched with --resume <srcUUID> / positional args at T=0
// and T=1 strips all resume/selector flags, allocates a brand-new conversation
// ID, and later resuming the branched session ONLY resumes its own ID.
func TestBranchSessionFromTurnResumeIsolation(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	claudeCmd, claudeRoot := fakeAgent(t, "claude")

	const srcUUID = "11111111-aaaa-4bbb-8ccc-111111111111"
	dir := t.TempDir()
	t.Setenv("MAKO_HOME", dir)
	cfg := config.Default()
	cfg.P2P.Disabled = true
	cfg.NodeID = "node-branch-resume"
	cfg.Agents = map[string]agentspec.Agent{
		"claude": {
			Command: []string{claudeCmd},
			Args:    []string{"--resume", srcUUID}, // even profile-level --resume must be stripped!
			Env: map[string]string{
				"MAKO_FAKE_AGENT":   "claude",
				"MAKO_FAKE_ROOT":    claudeRoot,
				"CLAUDE_CONFIG_DIR": claudeRoot,
			},
		},
	}
	d := New(cfg, slog.New(slog.DiscardHandler))
	d.dir, d.mcp, d.hookBinary = dir, nil, "/bin/makod"
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() { errCh <- d.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-errCh
	})
	select {
	case <-d.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("daemon not ready")
	}

	project := t.TempDir()
	logPath := filepath.Join(claudeRoot, "projects", "project", srcUUID+".jsonl")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
		t.Fatal(err)
	}
	transcriptData := claudeJSONLine(t, map[string]any{
		"sessionId": srcUUID,
		"cwd":       project,
		"type":      "user",
		"message":   map[string]any{"role": "user", "content": "turn zero prompt"},
	}) + claudeJSONLine(t, map[string]any{
		"sessionId": srcUUID,
		"cwd":       project,
		"type":      "assistant",
		"message": map[string]any{
			"id":      "a0",
			"role":    "assistant",
			"model":   "claude-sonnet-4-20250514",
			"content": []map[string]any{{"type": "text", "text": "reply zero"}},
		},
	}) + claudeJSONLine(t, map[string]any{
		"sessionId": srcUUID,
		"cwd":       project,
		"type":      "user",
		"message":   map[string]any{"role": "user", "content": "turn one prompt"},
	})
	if err := os.WriteFile(logPath, []byte(transcriptData), 0o600); err != nil {
		t.Fatal(err)
	}

	src, err := session.Start(session.Spec{
		ID:       "src-claude-resume",
		NodeID:   cfg.NodeID,
		Agent:    "claude",
		Project:  project,
		Command:  testSleepCommand(),
		OnChange: d.pokeStatus,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = src.Close() })
	src.SetConversation(srcUUID, logPath)
	d.sessions.add(src)
	srcInfo := src.Info()
	seedTestRecord(t, d, sessionstore.Record{
		ID: src.ID(),
		Def: sessionstore.Definition{
			Request: &protocol.OpenSession{
				Agent:   "claude",
				Project: project,
				Args:    []string{"--resume", srcUUID, "--model", "claude-sonnet-4-20250514", "old positional prompt"},
			},
			NodeID: srcInfo.GetNodeId(),
			Agent:  srcInfo.GetAgent(),
		},
		Place: sessionstore.Place{Project: project},
		Conv:  sessionstore.Conversation{ConversationID: srcUUID, TranscriptPath: logPath},
	})

	readArgs := func() []string {
		t.Helper()
		var args []string
		waitUntil(t, 5*time.Second, func() bool {
			raw, err := os.ReadFile(filepath.Join(claudeRoot, "args.json"))
			if err != nil || len(raw) == 0 {
				return false
			}
			return json.Unmarshal(raw, &args) == nil
		}, "fake claude did not write args.json")
		return args
	}

	for _, tc := range []struct {
		name   string
		turn   uint32
		prompt string
	}{
		{name: "T0", turn: 0, prompt: "turn zero prompt"},
		{name: "T1", turn: 1, prompt: "turn one prompt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_ = os.Remove(filepath.Join(claudeRoot, "args.json"))
			res, err := d.branchSessionFromTurn(t.Context(), &protocol.BranchSessionFromTurn{
				SourceSessionId:        src.ID(),
				ExpectedConversationId: srcUUID,
				SegmentUserTurn:        new(tc.turn),
				PromptSha256:           protocol.PromptSHA256(tc.prompt),
			})
			if err != nil {
				t.Fatalf("branchSessionFromTurn(%s): %v", tc.name, err)
			}
			branchID := res.GetSession().GetId()
			t.Cleanup(func() { _ = d.closeSession(branchID) })

			branchConvID := res.GetSession().GetConversationId()
			if branchConvID == "" || branchConvID == srcUUID {
				t.Fatalf("branched ConversationId = %q, want fresh UUID != %q", branchConvID, srcUUID)
			}
			if res.GetHandoff().GetMcpPointers() {
				t.Fatal("McpPointers must be false")
			}

			// Verify launched args contain fresh --session-id <branchConvID>, keep --model,
			// and NEVER carry --resume, srcUUID, or the positional prompt.
			args := readArgs()
			if slices.Contains(args, "--resume") || slices.Contains(args, srcUUID) || slices.Contains(args, "old positional prompt") {
				t.Fatalf("branched launch inherited source resume/prompt args: %v", args)
			}
			idx := slices.Index(args, "--session-id")
			if idx < 0 || idx+1 >= len(args) || args[idx+1] != branchConvID {
				t.Fatalf("expected --session-id %s in launch args, got %v", branchConvID, args)
			}
			if !slices.Contains(args, "--model") || !slices.Contains(args, "claude-sonnet-4-20250514") {
				t.Fatalf("expected --model runtime setting preserved, got %v", args)
			}

			// Verify persisted Request.Args is also stripped of --resume / srcUUID / positional args.
			savedBranch, ok := d.savedRecord(branchID)
			if !ok {
				t.Fatalf("branched session %q missing from sessionstore", branchID)
			}
			if slices.Contains(savedBranch.Def.Request.GetArgs(), "--resume") || slices.Contains(savedBranch.Def.Request.GetArgs(), srcUUID) {
				t.Fatalf("saved branched Request.Args still contains source resume: %v", savedBranch.Def.Request.GetArgs())
			}

			// Wait for branch transcript to be written, stop/sleep the branch, then resume it:
			// restarting/resuming MUST resume branchConvID, NEVER srcUUID!
			branchLive, ok := d.sessions.get(branchID)
			if !ok {
				t.Fatalf("branched session %q not live", branchID)
			}
			waitConversation(t, branchLive)
			_ = branchLive.Close()
			d.waitSessionCleanup(branchLive)
			d.sessions.remove(branchID)
			if run, ok := d.storeSessions().Run(branchID); ok {
				if err := d.storeSessions().Commit(func(tx *sessionstore.Tx) error {
					return tx.EndRun(branchID, run, nil, sessionstore.EndRunOpts{})
				}); err != nil {
					t.Fatal(err)
				}
			}
			ent := mustTestRecord(t, d, branchID)
			ent.Conv.ConversationID = branchConvID
			ent.Conv.TranscriptPath = branchLive.TranscriptPath()
			seedTestRecord(t, d, *ent)

			_ = os.Remove(filepath.Join(claudeRoot, "args.json"))
			resumed, err := d.resumeSession(t.Context(), branchID)
			if err != nil {
				t.Fatalf("resumeSession(%s): %v", branchID, err)
			}
			if resumed.Info().GetConversationId() != branchConvID {
				t.Fatalf("resumed ConversationId = %q, want %q", resumed.Info().GetConversationId(), branchConvID)
			}
			resumedArgs := readArgs()
			if slices.Contains(resumedArgs, srcUUID) {
				t.Fatalf("resumed branched session leaked source UUID %s: %v", srcUUID, resumedArgs)
			}
			rIdx := slices.Index(resumedArgs, "--resume")
			if rIdx < 0 || rIdx+1 >= len(resumedArgs) || resumedArgs[rIdx+1] != branchConvID {
				t.Fatalf("resumed branched session did not pass --resume %s: %v", branchConvID, resumedArgs)
			}
		})
	}
}

// TestBranchSessionFromTurnPostCutoffToolResultAndModelExclusion verifies that
// a tool call in turn < T whose result appears after turn T's record never
// leaks its post-cutoff output, and a post-cutoff model switch does not
// mislabel prior turns.
func TestBranchSessionFromTurnPostCutoffToolResultAndModelExclusion(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	project := t.TempDir()

	promptCapture := filepath.Join(t.TempDir(), "branch-posttool.log")
	agentScript := filepath.Join(t.TempDir(), "fake-agent.sh")
	scriptBody := "#!/bin/sh\nstty -echo 2>/dev/null\nprintf '\\033[?2004hready\\n'\ncat >> " + promptCapture + "\n"
	if err := os.WriteFile(agentScript, []byte(scriptBody), 0o755); err != nil {
		t.Fatal(err)
	}

	d, cli := startTestDaemonForBranch(t, []string{agentScript})

	const (
		convID     = "33333333-4444-4555-8666-777777777777"
		earlyModel = "claude-sonnet-4-20250514"
		lateModel  = "claude-opus-4-6"
	)
	logPath := filepath.Join(home, ".claude", "projects", "project", convID+".jsonl")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
		t.Fatal(err)
	}

	var sb strings.Builder
	sb.WriteString(claudeJSONLine(t, map[string]any{
		"sessionId": convID,
		"cwd":       project,
		"type":      "user",
		"message":   map[string]any{"role": "user", "content": "turn zero run tool"},
	}))
	sb.WriteString(claudeJSONLine(t, map[string]any{
		"sessionId": convID,
		"cwd":       project,
		"type":      "assistant",
		"message": map[string]any{
			"id":    "a0",
			"role":  "assistant",
			"model": earlyModel,
			"usage": map[string]any{"input_tokens": 50, "output_tokens": 10},
			"content": []map[string]any{
				{"type": "tool_use", "id": "tc-pre", "name": "Bash", "input": map[string]any{"command": "echo pre"}},
				{"type": "tool_use", "id": "tc-late", "name": "Bash", "input": map[string]any{"command": "sleep 60"}},
			},
		},
	}))
	sb.WriteString(claudeJSONLine(t, map[string]any{
		"sessionId": convID,
		"cwd":       project,
		"type":      "user",
		"message": map[string]any{
			"role": "user",
			"content": []map[string]any{
				{"type": "tool_result", "tool_use_id": "tc-pre", "content": "PRE_SAFE_RESULT"},
			},
		},
	}))
	sb.WriteString(claudeJSONLine(t, map[string]any{
		"sessionId": convID,
		"cwd":       project,
		"type":      "user",
		"message":   map[string]any{"role": "user", "content": "turn one branch target"},
	}))
	// Post-cutoff tool_result answering turn 0's tc-late + post-cutoff model change!
	sb.WriteString(claudeJSONLine(t, map[string]any{
		"sessionId": convID,
		"cwd":       project,
		"type":      "user",
		"message": map[string]any{
			"role": "user",
			"content": []map[string]any{
				{"type": "tool_result", "tool_use_id": "tc-late", "content": "POST_T_TOOL_SECRET"},
			},
		},
	}))
	sb.WriteString(claudeJSONLine(t, map[string]any{
		"sessionId": convID,
		"cwd":       project,
		"type":      "assistant",
		"message": map[string]any{
			"id":    "a1",
			"role":  "assistant",
			"model": lateModel,
			"usage": map[string]any{"input_tokens": 100, "output_tokens": 20},
			"content": []map[string]any{
				{"type": "text", "text": "POST_T_REPLY"},
			},
		},
	}))
	if err := os.WriteFile(logPath, []byte(sb.String()), 0o600); err != nil {
		t.Fatal(err)
	}

	src, err := session.Start(session.Spec{
		ID:       "src-post-tool",
		NodeID:   d.config().NodeID,
		Agent:    "claude",
		Project:  project,
		Command:  testSleepCommand(),
		OnChange: d.pokeStatus,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = src.Close() })
	src.SetConversation(convID, logPath)
	// Report post-cutoff model on live session to prove branch does NOT use live model!
	src.Report(&protocol.Usage{Model: lateModel})
	d.sessions.add(src)
	srcInfo := src.Info()
	seedTestRecord(t, d, sessionstore.Record{
		ID:    src.ID(),
		Def:   sessionstore.Definition{Request: &protocol.OpenSession{Agent: "claude", Project: project}, NodeID: srcInfo.GetNodeId(), Agent: srcInfo.GetAgent()},
		Place: sessionstore.Place{Project: project},
		Conv:  sessionstore.Conversation{ConversationID: convID, TranscriptPath: logPath},
	})

	res, err := cli.BranchSessionFromTurn(t.Context(), &protocol.BranchSessionFromTurn{
		SourceSessionId:        src.ID(),
		ExpectedConversationId: convID,
		SegmentUserTurn:        proto.Uint32(1),
		PromptSha256:           protocol.PromptSHA256("turn one branch target"),
	})
	if err != nil {
		t.Fatalf("BranchSessionFromTurn: %v", err)
	}
	branchID := res.GetSession().GetId()
	t.Cleanup(func() { _ = d.closeSession(branchID) })

	if got := res.GetHandoff().GetFromModel(); got != earlyModel {
		t.Fatalf("Handoff.FromModel = %q, want %q (must not leak post-cutoff %q)", got, earlyModel, lateModel)
	}
	if res.GetHandoff().GetMcpPointers() {
		t.Fatal("McpPointers must be false")
	}

	branchLive, ok := d.sessions.get(branchID)
	if !ok {
		t.Fatalf("branched session %q not live", branchID)
	}
	branchLive.SetStatus(protocol.AgentIdle)
	waitUntil(t, 5*time.Second, func() bool {
		raw, _ := os.ReadFile(promptCapture)
		return strings.Contains(string(raw), "PRE_SAFE_RESULT")
	}, "handoff prompt did not reach branched agent stdin")

	handedOffRaw, _ := os.ReadFile(promptCapture)
	handedOff := string(handedOffRaw)
	if !strings.Contains(handedOff, earlyModel) {
		t.Fatalf("handoff prompt missing pre-cutoff model %q:\n%s", earlyModel, handedOff)
	}
	for _, forbidden := range []string{"POST_T_TOOL_SECRET", "POST_T_REPLY", lateModel, "read_agent("} {
		if strings.Contains(handedOff, forbidden) {
			t.Fatalf("handoff prompt leaked forbidden post-T token %q:\n%s", forbidden, handedOff)
		}
	}
}

// TestBranchSessionFromTurnSandboxInheritance verifies that a branched session
// inherits the source session's workspace sandbox mode monotonically.
func TestBranchSessionFromTurnSandboxInheritance(t *testing.T) {
	if err := sandbox.Supported(); err != nil {
		t.Skipf("workspace sandbox unsupported on this host: %v", err)
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	project := t.TempDir()

	d, cli := startTestDaemonForBranch(t, testSleepCommand())

	const convID = "44444444-5555-4666-8777-888888888888"
	logPath := filepath.Join(home, ".gemini", "antigravity-cli", "brain", convID, ".system_generated", "logs", "transcript_full.jsonl")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(logPath, []byte(
		writeAgyTurnLine(1, "user", "sandboxed prompt", "")+
			writeAgyTurnLine(2, "assistant", "sandboxed reply", ""),
	), 0o600); err != nil {
		t.Fatal(err)
	}

	src, err := session.Start(session.Spec{
		ID:       "src-sandboxed",
		NodeID:   d.config().NodeID,
		Agent:    "agy",
		Project:  project,
		Command:  testSleepCommand(),
		OnChange: d.pokeStatus,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = src.Close() })
	src.SetConversation(convID, logPath)
	d.sessions.add(src)
	srcInfo := src.Info()
	_, run := seedTestRecordWithRun(t, d, sessionstore.Record{
		ID: src.ID(),
		Def: sessionstore.Definition{
			Request: &protocol.OpenSession{Agent: "agy", Project: project},
			NodeID:  srcInfo.GetNodeId(),
			Agent:   srcInfo.GetAgent(),
			Sandbox: agentspec.SandboxWorkspace,
		},
		Place: sessionstore.Place{Project: project},
		Conv:  sessionstore.Conversation{ConversationID: convID, TranscriptPath: logPath},
	}, sessionstore.PhaseLive, sessionstore.ExecState{})
	d.storeSessions().RunAttachSession(run, src)

	res, err := cli.BranchSessionFromTurn(t.Context(), &protocol.BranchSessionFromTurn{
		SourceSessionId:        src.ID(),
		ExpectedConversationId: convID,
		SegmentUserTurn:        proto.Uint32(0),
		PromptSha256:           protocol.PromptSHA256("sandboxed prompt"),
	})
	if err != nil {
		t.Fatalf("BranchSessionFromTurn(sandboxed): %v", err)
	}
	branchID := res.GetSession().GetId()
	t.Cleanup(func() { _ = d.closeSession(branchID) })

	savedBranch, ok := d.savedRecord(branchID)
	if !ok {
		t.Fatalf("branched session %q missing from sessionstore", branchID)
	}
	if savedBranch.Def.Sandbox != agentspec.SandboxWorkspace {
		t.Fatalf("branched Sandbox = %q, want %q", savedBranch.Def.Sandbox, agentspec.SandboxWorkspace)
	}
}

// newHookedOMPRPCBridge creates a fake live OMP RPC bridge whose get_tree
// handler invokes onGetTree(callNum) so tests can simulate concurrent leaf
// navigation or session switches between scan and pre-spawn re-check.
func newHookedOMPRPCBridge(t *testing.T, d *Daemon, s *session.Session, sessionID, sessionFile string, onGetTree func(call int) string) *ompRPCBridge {
	t.Helper()
	clientIn, serverOut := io.Pipe()
	serverIn, clientOut := io.Pipe()

	var getTreeCalls atomic.Int32
	go func() {
		defer serverOut.Close()
		_, _ = io.WriteString(serverOut, `{"type":"ready","protocolVersion":1}`+"\n")
		reader := bufio.NewReader(serverIn)
		for {
			line, err := reader.ReadBytes('\n')
			if line = bytes.TrimSpace(line); len(line) > 0 {
				var req struct {
					ID   string `json:"id"`
					Type string `json:"type"`
				}
				if json.Unmarshal(line, &req) == nil && req.ID != "" {
					var resp string
					switch req.Type {
					case "get_tree":
						n := int(getTreeCalls.Add(1))
						leaf := onGetTree(n)
						data, _ := json.Marshal(map[string]any{"tree": []any{}, "leafId": leaf})
						resp = fmt.Sprintf(`{"type":"response","id":%q,"command":%q,"success":true,"data":%s}`, req.ID, req.Type, data)
					default:
						resp = fmt.Sprintf(`{"type":"response","id":%q,"command":%q,"success":true,"data":{}}`, req.ID, req.Type)
					}
					_, _ = io.WriteString(serverOut, resp+"\n")
				}
			}
			if err != nil {
				break
			}
		}
	}()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	rpcClient, err := omprpc.NewClient(ctx, clientIn, clientOut)
	if err != nil {
		t.Fatalf("omprpc.NewClient: %v", err)
	}
	go func() {
		for range rpcClient.Frames() {
		}
	}()

	lifetime, cancelLife := context.WithCancel(context.Background())
	readDone := make(chan struct{})
	workDone := make(chan struct{})
	close(readDone)
	close(workDone)
	b := &ompRPCBridge{
		d:           d,
		session:     s,
		client:      rpcClient,
		sessionID:   sessionID,
		sessionFile: sessionFile,
		ctx:         lifetime,
		cancel:      cancelLife,
		initialized: make(chan struct{}),
		readDone:    readDone,
		workDone:    workDone,
	}
	b.commands = omprpc.Commands{Transport: b}
	close(b.initialized)
	t.Cleanup(func() {
		_ = b.Close()
		_ = serverIn.Close()
		_ = clientOut.Close()
		_ = clientIn.Close()
	})
	return b
}

// TestBranchSessionFromTurnOMPRPCAndConcurrentChanges verifies:
// (d) OMP-RPC branching with post-cutoff tool result exclusion and active-leaf re-check,
// (f) concurrent conversation switch / segment switch during scan rejected with CodeChanged,
// (g) empty expected_conversation_id rejected when segment has non-empty conversation ID.
func TestBranchSessionFromTurnOMPRPCAndConcurrentChanges(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	project := t.TempDir()

	promptCapture := filepath.Join(t.TempDir(), "omp-branch-stdin.log")
	agentScript := filepath.Join(t.TempDir(), "fake-agent.sh")
	scriptBody := "#!/bin/sh\nstty -echo 2>/dev/null\nprintf '\\033[?2004hready\\n'\ncat >> " + promptCapture + "\n"
	if err := os.WriteFile(agentScript, []byte(scriptBody), 0o755); err != nil {
		t.Fatal(err)
	}

	d, cli := startTestDaemonForBranch(t, []string{agentScript})

	const convID = "55555555-6666-4777-8888-999999999999"
	logPath := filepath.Join(home, ".omp", "agent", "sessions", "proj", convID+".jsonl")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
		t.Fatal(err)
	}
	lines := strings.Join([]string{
		fmt.Sprintf(`{"type":"session","id":%q}`, convID),
		`{"type":"message","id":"u0","parentId":null,"message":{"role":"user","content":"omp turn zero"}}`,
		`{"type":"message","id":"a0","parentId":"u0","message":{"role":"assistant","content":[{"type":"toolCall","id":"tc-pre","name":"bash","arguments":{"command":"echo pre"}},{"type":"toolCall","id":"tc-late","name":"bash","arguments":{"command":"sleep 10"}}]}}`,
		`{"type":"message","id":"r0","parentId":"a0","message":{"role":"toolResult","toolCallId":"tc-pre","content":[{"type":"text","text":"PRE_OMP_OK"}]}}`,
		`{"type":"message","id":"detour","parentId":"r0","message":{"role":"user","content":"OFF_BRANCH_DETOUR"}}`,
		`{"type":"message","id":"u1","parentId":"r0","message":{"role":"user","content":"omp branch target"}}`,
		`{"type":"message","id":"r1","parentId":"u1","message":{"role":"toolResult","toolCallId":"tc-late","content":[{"type":"text","text":"POST_T_OMP_SECRET"}]}}`,
		`{"type":"message","id":"a1","parentId":"r1","message":{"role":"assistant","content":[{"type":"text","text":"POST_T_OMP_REPLY"}]}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(logPath, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}

	src, err := session.StartHeadless(session.Spec{
		ID:            "src-omp-rpc",
		NodeID:        d.config().NodeID,
		Agent:         "omp",
		AgentProtocol: agentspec.ProtocolOMPRPC,
		Project:       project,
		Caps:          ompRPCCaps,
		OnChange:      d.pokeStatus,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = src.Close() })
	src.SetConversation(convID, logPath)

	var leafMu sync.Mutex
	var onGetTreeFn func(call int) string
	bridge := newHookedOMPRPCBridge(t, d, src, convID, logPath, func(call int) string {
		leafMu.Lock()
		fn := onGetTreeFn
		leafMu.Unlock()
		if fn != nil {
			return fn(call)
		}
		return "a1"
	})

	srcInfo := src.Info()
	_, run := seedTestRecordWithRun(t, d, sessionstore.Record{
		ID: src.ID(),
		Def: sessionstore.Definition{
			Request:  &protocol.OpenSession{Agent: "omp", Project: project},
			NodeID:   srcInfo.GetNodeId(),
			Agent:    srcInfo.GetAgent(),
			Protocol: srcInfo.GetAgentProtocol(),
			Headless: srcInfo.GetHeadless(),
		},
		Place: sessionstore.Place{Project: project},
		Conv:  sessionstore.Conversation{ConversationID: convID, TranscriptPath: logPath},
	}, sessionstore.PhaseLive, sessionstore.ExecState{})
	d.storeSessions().RunAttachSession(run, src)
	bridge.run = run
	d.sessions.add(src)
	d.auxMu.Lock()
	if d.ompRPCBridges == nil {
		d.ompRPCBridges = map[string]*ompRPCBridge{}
	}
	d.ompRPCBridges[src.ID()] = bridge
	d.auxMu.Unlock()

	// (g) Empty expected_conversation_id must be rejected with CodeChanged when active convID is non-empty!
	_, err = cli.BranchSessionFromTurn(t.Context(), &protocol.BranchSessionFromTurn{
		SourceSessionId: src.ID(),
		SegmentUserTurn: proto.Uint32(1),
		PromptSha256:    protocol.PromptSHA256("omp branch target"),
		TargetAgent:     "claude",
	})
	if !protocol.HasCode(err, protocol.CodeChanged) {
		t.Fatalf("empty expected_conversation_id err = %v, want CodeChanged", err)
	}

	// (d1) Valid OMP-RPC branch at T=1 targeting claude: zero post-T tool/assistant/off-branch leak!
	res, err := cli.BranchSessionFromTurn(t.Context(), &protocol.BranchSessionFromTurn{
		SourceSessionId:        src.ID(),
		ExpectedConversationId: convID,
		SegmentUserTurn:        proto.Uint32(1),
		PromptSha256:           protocol.PromptSHA256("omp branch target"),
		TargetAgent:            "claude",
	})
	if err != nil {
		t.Fatalf("BranchSessionFromTurn(omp-rpc): %v", err)
	}
	branchID := res.GetSession().GetId()
	t.Cleanup(func() { _ = d.closeSession(branchID) })
	if res.GetDraftPrompt() != "omp branch target" {
		t.Fatalf("DraftPrompt = %q, want %q", res.GetDraftPrompt(), "omp branch target")
	}
	branchLive, ok := d.sessions.get(branchID)
	if !ok {
		t.Fatalf("branch %q not live", branchID)
	}
	branchLive.SetStatus(protocol.AgentIdle)
	waitUntil(t, 5*time.Second, func() bool {
		raw, _ := os.ReadFile(promptCapture)
		return strings.Contains(string(raw), "PRE_OMP_OK")
	}, "OMP-RPC branch handoff prompt did not reach target stdin")
	handedOffRaw, _ := os.ReadFile(promptCapture)
	handedOff := string(handedOffRaw)
	for _, forbidden := range []string{"POST_T_OMP_SECRET", "POST_T_OMP_REPLY", "OFF_BRANCH_DETOUR", "read_agent("} {
		if strings.Contains(handedOff, forbidden) {
			t.Fatalf("OMP-RPC branch leaked %q:\n%s", forbidden, handedOff)
		}
	}

	// (d2) OMP active leaf changes between scan (call 1 -> "a1") and pre-spawn re-check (call 2 -> "detour"):
	// MUST reject with CodeChanged and spawn zero new sessions!
	beforeCount := len(d.sessions.list())
	var leafCall atomic.Int32
	leafMu.Lock()
	onGetTreeFn = func(int) string {
		if leafCall.Add(1) == 1 {
			return "a1"
		}
		return "detour"
	}
	leafMu.Unlock()
	_, err = cli.BranchSessionFromTurn(t.Context(), &protocol.BranchSessionFromTurn{
		SourceSessionId:        src.ID(),
		ExpectedConversationId: convID,
		SegmentUserTurn:        proto.Uint32(1),
		PromptSha256:           protocol.PromptSHA256("omp branch target"),
		TargetAgent:            "claude",
	})
	if !protocol.HasCode(err, protocol.CodeChanged) {
		t.Fatalf("OMP leaf change during scan err = %v, want CodeChanged", err)
	}
	if got := len(d.sessions.list()); got != beforeCount {
		t.Fatalf("leaf change still spawned session: count %d -> %d", beforeCount, got)
	}

	// (f) Concurrent conversation switch during scan (mutating live convID during 1st get_tree):
	// MUST reject with CodeChanged and spawn zero new sessions!
	leafMu.Lock()
	onGetTreeFn = func(int) string {
		src.SetConversation("other-conv-id", logPath)
		return "a1"
	}
	leafMu.Unlock()
	_, err = cli.BranchSessionFromTurn(t.Context(), &protocol.BranchSessionFromTurn{
		SourceSessionId:        src.ID(),
		ExpectedConversationId: convID,
		SegmentUserTurn:        proto.Uint32(1),
		PromptSha256:           protocol.PromptSHA256("omp branch target"),
		TargetAgent:            "claude",
	})
	if !protocol.HasCode(err, protocol.CodeChanged) {
		t.Fatalf("concurrent conv switch during scan err = %v, want CodeChanged", err)
	}
	if got := len(d.sessions.list()); got != beforeCount {
		t.Fatalf("concurrent switch still spawned session: count %d -> %d", beforeCount, got)
	}

	// Restore convID and verify empty expected_conversation_id on an archived segment is also rejected!
	src.SetConversation(convID, logPath)
	ent := mustTestRecord(t, d, src.ID())
	ent.Conv.Segments = []sessionstore.TranscriptSegment{{
		Agent:          "omp",
		AgentProtocol:  agentspec.ProtocolOMPRPC,
		Project:        project,
		ConversationID: "archived-conv-id",
		TranscriptPath: logPath,
	}}
	seedTestRecord(t, d, *ent)
	_, err = cli.BranchSessionFromTurn(t.Context(), &protocol.BranchSessionFromTurn{
		SourceSessionId: src.ID(),
		SegmentIndex:    proto.Uint32(0),
		SegmentUserTurn: proto.Uint32(0),
		PromptSha256:    protocol.PromptSHA256("omp turn zero"),
		TargetAgent:     "claude",
	})
	if !protocol.HasCode(err, protocol.CodeChanged) {
		t.Fatalf("archived empty expected_conversation_id err = %v, want CodeChanged", err)
	}
}

// TestBranchSessionFromTurnLargeTranscriptAndRawPromptOver32KiB verifies (e):
// a transcript exceeding ReadAllBound's 16 MiB threshold is scanned sequentially
// without eliding middle turn ordinals, and a >32 KiB (48 KiB) user prompt
// hashes consistently and seeds into the composer draft without "\n…" truncation.
func TestBranchSessionFromTurnLargeTranscriptAndRawPromptOver32KiB(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	project := t.TempDir()

	d, cli := startTestDaemonForBranch(t, testSleepCommand())

	const convID = "66666666-7777-4888-8999-aaaaaaaaaaaa"
	logPath := filepath.Join(home, ".claude", "projects", "project", convID+".jsonl")
	if err := os.MkdirAll(filepath.Dir(logPath), 0o700); err != nil {
		t.Fatal(err)
	}

	// 48 KiB user prompt (> 32 KiB maxText, <= 64 KiB hostDraftMax).
	largePrompt := "LARGE_PROMPT_HEAD-" + strings.Repeat("0123456789abcdef", 3000) + "-LARGE_PROMPT_TAIL"
	if len(largePrompt) <= 32<<10 || len(largePrompt) > hostDraftMax {
		t.Fatalf("unexpected largePrompt length: %d", len(largePrompt))
	}

	// Write 16 turns with ~1.1 MiB assistant text each -> >17 MiB file (> 16 MiB ReadAllBound limit).
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	bigAssistant := strings.Repeat("A", 1100*1024)
	for turn := range 16 {
		userText := fmt.Sprintf("large-log turn %d prompt", turn)
		if turn == 10 {
			userText = largePrompt
		}
		if _, err := f.WriteString(claudeJSONLine(t, map[string]any{
			"sessionId": convID,
			"cwd":       project,
			"type":      "user",
			"message":   map[string]any{"role": "user", "content": userText},
		})); err != nil {
			t.Fatal(err)
		}
		if _, err := f.WriteString(claudeJSONLine(t, map[string]any{
			"sessionId": convID,
			"cwd":       project,
			"type":      "assistant",
			"message": map[string]any{
				"id":      fmt.Sprintf("a-%d", turn),
				"role":    "assistant",
				"content": []map[string]any{{"type": "text", "text": bigAssistant}},
			},
		})); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	stat, err := os.Stat(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if stat.Size() <= 16<<20 {
		t.Fatalf("test log size %d must exceed 16 MiB ReadAllBound threshold", stat.Size())
	}

	src, err := session.Start(session.Spec{
		ID:       "src-large-transcript",
		NodeID:   d.config().NodeID,
		Agent:    "claude",
		Project:  project,
		Command:  testSleepCommand(),
		OnChange: d.pokeStatus,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = src.Close() })
	src.SetConversation(convID, logPath)
	d.sessions.add(src)
	srcInfo := src.Info()
	seedTestRecord(t, d, sessionstore.Record{
		ID:    src.ID(),
		Def:   sessionstore.Definition{Request: &protocol.OpenSession{Agent: "claude", Project: project}, NodeID: srcInfo.GetNodeId(), Agent: srcInfo.GetAgent()},
		Place: sessionstore.Place{Project: project},
		Conv:  sessionstore.Conversation{ConversationID: convID, TranscriptPath: logPath},
	})

	res, err := cli.BranchSessionFromTurn(t.Context(), &protocol.BranchSessionFromTurn{
		SourceSessionId:        src.ID(),
		ExpectedConversationId: convID,
		SegmentUserTurn:        proto.Uint32(10),
		PromptSha256:           protocol.PromptSHA256(largePrompt),
	})
	if err != nil {
		t.Fatalf("BranchSessionFromTurn(large transcript, turn 10): %v", err)
	}
	branchID := res.GetSession().GetId()
	t.Cleanup(func() { _ = d.closeSession(branchID) })

	if res.GetHandoff().GetTotalTurns() != 10 {
		t.Fatalf("Handoff.TotalTurns = %d, want 10", res.GetHandoff().GetTotalTurns())
	}
	if res.GetHandoff().GetMcpPointers() {
		t.Fatal("McpPointers must be false")
	}
	if res.GetDraftPrompt() != largePrompt {
		t.Fatalf("DraftPrompt len=%d (tail=%v), want full un-truncated 48 KiB prompt len=%d",
			len(res.GetDraftPrompt()), strings.HasSuffix(res.GetDraftPrompt(), "-LARGE_PROMPT_TAIL"), len(largePrompt))
	}

	branchLive, ok := d.sessions.get(branchID)
	if !ok {
		t.Fatalf("branch %q not live", branchID)
	}
	h, releaseHost, err := d.host(t.Context(), branchLive)
	if err != nil {
		t.Fatalf("host(%s): %v", branchID, err)
	}
	defer releaseHost()
	h.mu.Lock()
	gotDraft := h.state.GetDraft().GetText()
	h.mu.Unlock()
	if gotDraft != largePrompt {
		t.Fatalf("shared host draft len=%d, want exact 48 KiB prompt len=%d", len(gotDraft), len(largePrompt))
	}
}

// TestArchivedSegmentDividerJSONMetadata verifies (h): withPriorSegments and
// handoffDividerMessage emit structured JSON with segment, conversation_id
// (omitempty), truncated (omitempty), turns, and tokens.
func TestArchivedSegmentDividerJSONMetadata(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	project := t.TempDir()

	conv0 := "77777777-8888-4999-8aaa-bbbbbbbbbbbb"
	conv1 := "88888888-9999-4aaa-8bbb-cccccccccccc"
	log0 := filepath.Join(home, ".claude", "projects", "project", conv0+".jsonl")
	log1 := filepath.Join(home, ".claude", "projects", "project", conv1+".jsonl")
	if err := os.MkdirAll(filepath.Dir(log0), 0o700); err != nil {
		t.Fatal(err)
	}
	// Segment 0: small, non-truncated.
	if err := os.WriteFile(log0, []byte(claudeJSONLine(t, map[string]any{
		"sessionId": conv0,
		"cwd":       project,
		"type":      "user",
		"message":   map[string]any{"role": "user", "content": "seg0 prompt"},
	})), 0o600); err != nil {
		t.Fatal(err)
	}
	// Segment 1: message text > 32 KiB maxText so ReadAllBound sets truncated=true.
	if err := os.WriteFile(log1, []byte(claudeJSONLine(t, map[string]any{
		"sessionId": conv1,
		"cwd":       project,
		"type":      "user",
		"message":   map[string]any{"role": "user", "content": strings.Repeat("x", 40<<10)},
	})), 0o600); err != nil {
		t.Fatal(err)
	}

	d := New(&config.Config{NodeID: "node-div"}, slog.New(slog.DiscardHandler))
	sid := "sess-dividers"
	now := time.Now().UTC()
	seedTestRecord(t, d, sessionstore.Record{
		ID:    sid,
		Def:   sessionstore.Definition{Agent: "codex"},
		Place: sessionstore.Place{Project: project},
		Conv: sessionstore.Conversation{
			Segments: []sessionstore.TranscriptSegment{
				{
					Agent:          "claude",
					SandboxKnown:   true,
					ConversationID: conv0,
					TranscriptPath: log0,
					SwitchedAt:     now.Add(-2 * time.Minute),
					TurnCount:      2,
					HandoffTokens:  310,
					HandoffToAgent: "claude",
				},
				{
					Agent:          "claude",
					SandboxKnown:   true,
					ConversationID: conv1,
					TranscriptPath: log1,
					SwitchedAt:     now.Add(-time.Minute),
					TurnCount:      4,
					HandoffTokens:  900,
					HandoffToAgent: "codex",
				},
			},
		},
	})

	merged := d.withPriorSegments(t.Context(), sid, &protocol.Chat{
		Supported:    true,
		Conversation: "cur-conv",
		Messages:     []*protocol.ChatMessage{{Role: "user", Text: "current"}},
	}, transcript.Span{})

	var dividers []*protocol.ChatMessage
	for _, m := range merged.GetMessages() {
		if m.GetRole() == "handoff" {
			dividers = append(dividers, m)
		}
	}
	if len(dividers) != 2 {
		t.Fatalf("got %d handoff dividers, want 2", len(dividers))
	}

	type divMeta struct {
		Segment        int    `json:"segment"`
		ConversationID string `json:"conversation_id"`
		Truncated      bool   `json:"truncated"`
		Turns          int    `json:"turns"`
		Tokens         int    `json:"tokens"`
	}
	var m0, m1 divMeta
	if err := json.Unmarshal([]byte(dividers[0].GetResult()), &m0); err != nil {
		t.Fatalf("unmarshal divider 0: %v", err)
	}
	if m0.Segment != 0 || m0.ConversationID != conv0 || m0.Truncated || m0.Turns != 2 || m0.Tokens != 310 {
		t.Fatalf("divider 0 meta = %+v", m0)
	}
	if strings.Contains(dividers[0].GetResult(), `"truncated"`) {
		t.Fatalf("non-truncated divider 0 should omit truncated key: %s", dividers[0].GetResult())
	}

	if err := json.Unmarshal([]byte(dividers[1].GetResult()), &m1); err != nil {
		t.Fatalf("unmarshal divider 1: %v", err)
	}
	if m1.Segment != 1 || m1.ConversationID != conv1 || !m1.Truncated || m1.Turns != 4 || m1.Tokens != 900 {
		t.Fatalf("divider 1 meta = %+v", m1)
	}

	// Verify omitempty on empty conversation_id too.
	emptyDiv := handoffDividerMessage(2, transcriptSegment{Agent: "claude", TurnCount: 1, HandoffTokens: 50}, false)
	if strings.Contains(emptyDiv.GetResult(), `"conversation_id"`) || strings.Contains(emptyDiv.GetResult(), `"truncated"`) {
		t.Fatalf("empty conv/non-truncated divider should omit optional keys: %s", emptyDiv.GetResult())
	}
}

// TestBranchSessionTunnelRestampAndRevisionGate verifies rpc.go SSH tunnel
// restamping of BranchSessionResult.Session and RevisionBranchSession gating.
func TestBranchSessionTunnelRestampAndRevisionGate(t *testing.T) {
	d := New(&config.Config{NodeID: "local-node"}, slog.New(slog.DiscardHandler))
	d.ssh = &sshManager{
		entries: map[string]*sshEntry{
			"ssh:box": {
				remoteNode: &protocol.Node{Id: "remote-internal-id", Revision: protocol.RevisionBranchSession},
			},
		},
	}

	rawReply := &protocol.BranchSessionResult{
		Session: &protocol.SessionInfo{
			Id:           "br-1",
			NodeId:       "remote-internal-id",
			ParentNodeId: "remote-internal-id",
		},
		DraftPrompt: "hello",
	}
	stamped := stampTunnelReply(d, "ssh:box", rawReply)
	if stamped.GetSession().GetNodeId() != "ssh:box" || stamped.GetSession().GetParentNodeId() != "ssh:box" {
		t.Fatalf("restamped session = %+v, want NodeId & ParentNodeId = ssh:box", stamped.GetSession())
	}
	if rawReply.GetSession().GetNodeId() != "remote-internal-id" {
		t.Fatal("stampTunnelReply mutated original reply in place")
	}

	// Older peer (< RevisionBranchSession) must fail with CodeUnsupported in streamFor.
	d.ssh.entries["ssh:oldbox"] = &sshEntry{
		nodeID:     "ssh:oldbox",
		host:       config.SSHHost{ID: "oldbox"},
		link:       protocol.LinkUp,
		activeMode: sshremote.FeatureSSHDaemon,
		remoteNode: &protocol.Node{Id: "old-internal", Revision: protocol.RevisionBranchSession - 1},
	}
	_, err := d.streamFor(t.Context(), &protocol.BranchSessionFromTurn{
		NodeId:          "ssh:oldbox",
		SourceSessionId: "s1",
	})
	if !protocol.HasCode(err, protocol.CodeUnsupported) {
		t.Fatalf("old rev streamFor(BranchSessionFromTurn) err = %v, want CodeUnsupported", err)
	}
}
