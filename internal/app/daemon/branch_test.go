//go:build unix

package daemon

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/agent/agentspec"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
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
	d.sessionMu.Lock()
	d.saved[src.ID()] = savedSession{
		Info:           src.Info(),
		Request:        &protocol.OpenSession{Agent: "agy", Project: project},
		TranscriptPath: logPath,
	}
	d.sessionMu.Unlock()

	// 1. Stale expected_conversation_id must be rejected with CodeChanged.
	_, err = cli.BranchSessionFromTurn(t.Context(), &protocol.BranchSessionFromTurn{
		SourceSessionId:        src.ID(),
		ExpectedConversationId: "stale-conv-id",
		PromptSha256:           protocol.PromptSHA256("continue"),
		HasSegmentTurn:         true,
		SegmentUserTurn:        3,
	})
	if !protocol.HasCode(err, protocol.CodeChanged) {
		t.Fatalf("stale convID err = %v, want CodeChanged", err)
	}

	// 2. Partial-history (HasSegmentTurn=false) with duplicate prompt "continue" must reject as ambiguous.
	_, err = cli.BranchSessionFromTurn(t.Context(), &protocol.BranchSessionFromTurn{
		SourceSessionId:        src.ID(),
		ExpectedConversationId: convID,
		PromptSha256:           protocol.PromptSHA256("continue"),
		HasSegmentTurn:         false,
	})
	if !protocol.HasCode(err, protocol.CodeChanged) {
		t.Fatalf("ambiguous duplicate prompt err = %v, want CodeChanged", err)
	}

	// 3. Mismatched prompt hash at Turn 3 must reject with CodeChanged.
	_, err = cli.BranchSessionFromTurn(t.Context(), &protocol.BranchSessionFromTurn{
		SourceSessionId:        src.ID(),
		ExpectedConversationId: convID,
		PromptSha256:           protocol.PromptSHA256("wrong prompt"),
		HasSegmentTurn:         true,
		SegmentUserTurn:        3,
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
		HasSegmentTurn:         true,
		SegmentUserTurn:        3,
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
	for _, forbidden := range []string{"FUTURE_GOAL_SECRET", "POST_T_LEAK", "TURN5_SECRET"} {
		if strings.Contains(handedOff, forbidden) {
			t.Fatalf("handoff prompt leaked post-T token %q:\n%s", forbidden, handedOff)
		}
	}

	// 5. Branch at Turn 0 (segment 0, T == 0): 0 prior turns -> fresh session
	//    with NO handoff prompt, yet turn 0's prompt IS seeded in shared draft!
	res0, err := cli.BranchSessionFromTurn(t.Context(), &protocol.BranchSessionFromTurn{
		SourceSessionId:        src.ID(),
		ExpectedConversationId: convID,
		PromptSha256:           protocol.PromptSHA256("initial request ALPHA"),
		HasSegmentTurn:         true,
		SegmentUserTurn:        0,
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
	d.sessionMu.Lock()
	entry := d.saved[src.ID()]
	entry.Segments = []transcriptSegment{{
		Agent:          "agy",
		Project:        project,
		ConversationID: priorConvID,
		TranscriptPath: priorLogPath,
		TurnCount:      1,
	}}
	d.saved[src.ID()] = entry
	d.sessionMu.Unlock()

	// Branch at current segment (latest, HasSegmentIndex=false) Turn 1 ("/goal early active goal EARLY_GOAL"):
	// priorTurns should include Segment 0's 1 turn + Segment 1's Turn 0 = 2 total turns!
	resSeg, err := cli.BranchSessionFromTurn(t.Context(), &protocol.BranchSessionFromTurn{
		SourceSessionId:        src.ID(),
		ExpectedConversationId: convID,
		PromptSha256:           protocol.PromptSHA256("/goal early active goal EARLY_GOAL"),
		HasSegmentTurn:         true,
		SegmentUserTurn:        1,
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
