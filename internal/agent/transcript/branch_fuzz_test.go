package transcript

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ironpark/mako/internal/wire/protocol"
	"google.golang.org/protobuf/proto"
)

func claudeLine(t testing.TB, v map[string]any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b) + "\n"
}

func TestReadFullSequentialZeroPostCutoffToolAndModelLeak(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "conv-leak-test.jsonl")

	const (
		convID     = "11111111-2222-3333-4444-555555555555"
		project    = "/work/project"
		earlyModel = "claude-sonnet-4-20250514"
		lateModel  = "claude-opus-4-6"
	)

	var sb strings.Builder
	// Turn 0: starts a tool call tc-pre (answered before T) and tc-late (answered AFTER turn T!).
	sb.WriteString(claudeLine(t, map[string]any{
		"sessionId": convID,
		"cwd":       project,
		"type":      "user",
		"uuid":      "u0",
		"message":   map[string]any{"role": "user", "content": "turn zero prompt"},
	}))
	sb.WriteString(claudeLine(t, map[string]any{
		"sessionId": convID,
		"cwd":       project,
		"type":      "assistant",
		"message": map[string]any{
			"id":    "a0",
			"role":  "assistant",
			"model": earlyModel,
			"usage": map[string]any{"input_tokens": 100, "output_tokens": 20},
			"content": []map[string]any{
				{"type": "tool_use", "id": "tc-pre", "name": "Bash", "input": map[string]any{"command": "echo ok"}},
				{"type": "tool_use", "id": "tc-late", "name": "Bash", "input": map[string]any{"command": "sleep 60"}},
			},
		},
	}))
	sb.WriteString(claudeLine(t, map[string]any{
		"sessionId": convID,
		"cwd":       project,
		"type":      "user",
		"message": map[string]any{
			"role": "user",
			"content": []map[string]any{
				{"type": "tool_result", "tool_use_id": "tc-pre", "content": "SAFE_PRE_OUTPUT"},
			},
		},
	}))
	// Turn 1 (target T=1):
	sb.WriteString(claudeLine(t, map[string]any{
		"sessionId": convID,
		"cwd":       project,
		"type":      "user",
		"uuid":      "u1",
		"message":   map[string]any{"role": "user", "content": "unique branch target turn one"},
	}))
	// Post-cutoff record: answers tc-late with a secret, and switches model to lateModel!
	sb.WriteString(claudeLine(t, map[string]any{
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
	sb.WriteString(claudeLine(t, map[string]any{
		"sessionId": convID,
		"cwd":       project,
		"type":      "assistant",
		"message": map[string]any{
			"id":    "a1",
			"role":  "assistant",
			"model": lateModel,
			"usage": map[string]any{"input_tokens": 200, "output_tokens": 50},
			"content": []map[string]any{
				{"type": "text", "text": "POST_T_ASSISTANT_SECRET"},
			},
		},
	}))

	if err := os.WriteFile(path, []byte(sb.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	info := &protocol.SessionInfo{Agent: "claude", Project: project, ConversationId: convID}

	for _, tc := range []struct {
		name   string
		anchor *BranchAnchor
	}{
		{
			name: "explicit_turn",
			anchor: &BranchAnchor{
				HasUserTurn:  true,
				UserTurn:     1,
				PromptSHA256: protocol.PromptSHA256("unique branch target turn one"),
			},
		},
		{
			name: "partial_history_unique_anchor",
			anchor: &BranchAnchor{
				HasUserTurn:  false,
				PromptSHA256: protocol.PromptSHA256("unique branch target turn one"),
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seg, err := ReadFullSequential(t.Context(), info, path, tc.anchor)
			if err != nil {
				t.Fatalf("ReadFullSequential: %v", err)
			}
			if seg.ResolvedTurn != 1 {
				t.Fatalf("ResolvedTurn = %d, want 1", seg.ResolvedTurn)
			}
			if seg.DraftPrompt != "unique branch target turn one" {
				t.Fatalf("DraftPrompt = %q", seg.DraftPrompt)
			}
			if seg.PriorModel != earlyModel {
				t.Fatalf("PriorModel = %q, want %q (must not leak post-cutoff %q)", seg.PriorModel, earlyModel, lateModel)
			}

			var sawPre, sawLate bool
			for _, m := range seg.Messages {
				if strings.Contains(m.GetText(), "POST_T_") || strings.Contains(m.GetResult(), "POST_T_") {
					t.Fatalf("leaked post-cutoff data in message: %+v", m)
				}
				if m.GetRole() == "tool" && m.GetId() == "tc-pre" {
					sawPre = true
					if !strings.Contains(m.GetResult(), "SAFE_PRE_OUTPUT") || m.GetPending() {
						t.Fatalf("pre-T tool tc-pre should have completed output, got %+v", m)
					}
				}
				if m.GetRole() == "tool" && m.GetId() == "tc-late" {
					sawLate = true
					if m.GetResult() != "" || !m.GetPending() {
						t.Fatalf("tc-late answered after T MUST remain pending with empty result, got %+v", m)
					}
				}
			}
			if !sawPre || !sawLate {
				t.Fatalf("expected both tc-pre and tc-late in pre-T messages: sawPre=%v sawLate=%v", sawPre, sawLate)
			}
		})
	}
}

func TestReadFullSequentialRawPromptOver32KiBAndContextCancel(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "conv-large-prompt.jsonl")

	const (
		convID  = "22222222-3333-4444-5555-666666666666"
		project = "/work/project"
	)
	// 48 KiB user prompt (> 32 KiB maxText, <= 64 KiB MaxBranchDraftBytes).
	largePrompt := "HEADER-" + strings.Repeat("abcdefghij", 4800) + "-TAIL_MARKER"
	if len(largePrompt) <= maxText || len(largePrompt) > MaxBranchDraftBytes {
		t.Fatalf("unexpected largePrompt len %d", len(largePrompt))
	}

	var sb strings.Builder
	sb.WriteString(claudeLine(t, map[string]any{
		"sessionId": convID,
		"cwd":       project,
		"type":      "user",
		"message":   map[string]any{"role": "user", "content": "turn 0"},
	}))
	sb.WriteString(claudeLine(t, map[string]any{
		"sessionId": convID,
		"cwd":       project,
		"type":      "user",
		"message":   map[string]any{"role": "user", "content": largePrompt},
	}))
	if err := os.WriteFile(path, []byte(sb.String()), 0o600); err != nil {
		t.Fatal(err)
	}
	info := &protocol.SessionInfo{Agent: "claude", Project: project, ConversationId: convID}

	// 1. Hashing the full raw 48 KiB prompt matches and returns the full un-truncated prompt.
	seg, err := ReadFullSequential(t.Context(), info, path, &BranchAnchor{
		HasUserTurn:  true,
		UserTurn:     1,
		PromptSHA256: protocol.PromptSHA256(largePrompt),
	})
	if err != nil {
		t.Fatalf("ReadFullSequential(raw hash): %v", err)
	}
	if seg.DraftPrompt != largePrompt {
		t.Fatalf("DraftPrompt len=%d (hasSuffix tail=%v), want exact 48 KiB raw prompt len=%d",
			len(seg.DraftPrompt), strings.HasSuffix(seg.DraftPrompt, "-TAIL_MARKER"), len(largePrompt))
	}
	if strings.HasSuffix(seg.DraftPrompt, "\n…") {
		t.Fatal("DraftPrompt must not be truncated with display ellipsis")
	}

	// 2. Hashing the 32 KiB display-clipped text (as a client reading ReadChat gets)
	//    ALSO resolves the anchor and still returns the full un-truncated 48 KiB DraftPrompt.
	displayClipped := trimUTF8(largePrompt, maxText) + "\n…"
	seg2, err := ReadFullSequential(t.Context(), info, path, &BranchAnchor{
		HasUserTurn:  true,
		UserTurn:     1,
		PromptSHA256: protocol.PromptSHA256(displayClipped),
	})
	if err != nil {
		t.Fatalf("ReadFullSequential(display hash): %v", err)
	}
	if seg2.DraftPrompt != largePrompt {
		t.Fatalf("display-hash DraftPrompt len=%d, want exact full raw len=%d", len(seg2.DraftPrompt), len(largePrompt))
	}

	// 3. Cancelled context aborts before scanning.
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := ReadFullSequential(canceled, info, path, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled ReadFullSequential err = %v, want context.Canceled", err)
	}
}

func TestReadFullOMPBranchSequentialZeroPostCutoffToolLeak(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "omp-branch.jsonl")
	lines := strings.Join([]string{
		`{"type":"session","id":"omp-tree"}`,
		`{"type":"message","id":"u0","parentId":null,"message":{"role":"user","content":"turn zero"}}`,
		`{"type":"message","id":"a0","parentId":"u0","message":{"role":"assistant","content":[{"type":"toolCall","id":"tc-pre","name":"bash","arguments":{"command":"echo pre"}},{"type":"toolCall","id":"tc-post","name":"bash","arguments":{"command":"sleep 10"}}]}}`,
		`{"type":"message","id":"r0","parentId":"a0","message":{"role":"toolResult","toolCallId":"tc-pre","content":[{"type":"text","text":"PRE_OK"}]}}`,
		`{"type":"message","id":"u1","parentId":"r0","message":{"role":"user","content":"branch target turn one"}}`,
		`{"type":"message","id":"r1","parentId":"u1","message":{"role":"toolResult","toolCallId":"tc-post","content":[{"type":"text","text":"POST_T_OMP_SECRET"}]}}`,
		`{"type":"message","id":"a1","parentId":"r1","message":{"role":"assistant","content":[{"type":"text","text":"POST_T_OMP_REPLY"}]}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(path, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	info := &protocol.SessionInfo{Agent: "omp", ConversationId: "omp-tree"}

	for _, hasTurn := range []bool{true, false} {
		anchor := &BranchAnchor{
			HasUserTurn:  hasTurn,
			UserTurn:     1,
			PromptSHA256: protocol.PromptSHA256("branch target turn one"),
		}
		seg, err := ReadFullOMPBranchSequential(t.Context(), info, path, "a1", anchor)
		if err != nil {
			t.Fatalf("ReadFullOMPBranchSequential(hasTurn=%v): %v", hasTurn, err)
		}
		if seg.ResolvedTurn != 1 || seg.DraftPrompt != "branch target turn one" {
			t.Fatalf("resolved=(%d, %q), want (1, %q)", seg.ResolvedTurn, seg.DraftPrompt, "branch target turn one")
		}
		for _, m := range seg.Messages {
			if strings.Contains(m.GetText(), "POST_T_") || strings.Contains(m.GetResult(), "POST_T_") {
				t.Fatalf("OMP branch leaked post-T content: %+v", m)
			}
			if m.GetRole() == "tool" && m.GetId() == "tc-post" && (m.GetResult() != "" || !m.GetPending()) {
				t.Fatalf("tc-post answered after turn 1 must remain pending/empty, got %+v", m)
			}
		}
	}

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := ReadFullOMPBranchSequential(canceled, info, path, "a1", nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled ReadFullOMPBranchSequential err = %v, want context.Canceled", err)
	}
}

// FuzzBranchAnchorResolution fuzzes sequential branch anchor resolution across
// arbitrary sequences of user turns, duplicate prompts, pre- and post-cutoff
// tool calls/results, and both explicit (HasUserTurn=true) and partial-history
// (HasUserTurn=false) anchors, asserting strict cutoff integrity (zero
// post-cutoff message or tool-result leakage) and deterministic anchor errors.
func FuzzBranchAnchorResolution(f *testing.F) {
	f.Add([]byte{1, 2, 3, 4, 5, 6, 7, 8}, uint8(1), true, "turn-1")
	f.Add([]byte{0, 0, 2, 0, 3, 0, 1}, uint8(0), false, "dup")
	f.Add([]byte{4, 5, 6, 7, 8, 9, 10, 11}, uint8(2), true, " \t\r\nhello\r\n ")
	f.Add([]byte{2, 2, 2, 2, 2}, uint8(3), false, "repeat")

	f.Fuzz(func(t *testing.T, ops []byte, targetTurn uint8, hasTurn bool, rawPrompt string) {
		if len(ops) == 0 || len(ops) > 64 {
			return
		}
		if !utf8.ValidString(rawPrompt) {
			rawPrompt = strings.ToValidUTF8(rawPrompt, "")
		}
		if len(rawPrompt) > 1024 {
			rawPrompt = trimUTF8(rawPrompt, 1024)
		}

		type rec struct {
			msgs []*protocol.ChatMessage
		}
		var records []rec
		var userTexts []string
		var userIDs []string
		var userRecIdx []int
		openToolIDs := 0

		for i, b := range ops {
			switch b % 4 {
			case 0: // user turn
				uIdx := len(userTexts)
				var text string
				if b&4 != 0 {
					text = rawPrompt
				} else {
					text = fmt.Sprintf("prompt-%d-%s", uIdx, rawPrompt)
				}
				id := fmt.Sprintf("u-%d", uIdx)
				userTexts = append(userTexts, text)
				userIDs = append(userIDs, id)
				userRecIdx = append(userRecIdx, len(records))
				records = append(records, rec{msgs: []*protocol.ChatMessage{{
					Role: "user",
					Id:   id,
					Text: text,
				}}})
			case 1: // assistant text
				records = append(records, rec{msgs: []*protocol.ChatMessage{{
					Role: "assistant",
					Text: fmt.Sprintf("AST_REC_%d", len(records)),
				}}})
			case 2: // tool call
				tid := fmt.Sprintf("tc-%d", openToolIDs)
				openToolIDs++
				records = append(records, rec{msgs: []*protocol.ChatMessage{{
					Role:   "tool",
					Id:     tid,
					Tool:   "Bash",
					Kind:   protocol.ToolShell,
					Detail: fmt.Sprintf("cmd-%d", i),
				}}})
			case 3: // tool result for an earlier tool call (may cross user-turn boundary!)
				if openToolIDs == 0 {
					continue
				}
				tid := fmt.Sprintf("tc-%d", int(b/4)%openToolIDs)
				records = append(records, rec{msgs: []*protocol.ChatMessage{{
					Role:   "tool",
					Output: true,
					Id:     tid,
					Text:   fmt.Sprintf("RES_REC_%d", len(records)),
				}}})
			}
		}

		// Choose an anchor targeting one of the generated user turns (or out-of-range).
		anchor := &BranchAnchor{
			HasUserTurn: hasTurn,
			UserTurn:    int(targetTurn),
		}
		if len(userTexts) > 0 {
			pick := int(targetTurn) % len(userTexts)
			anchor.PromptSHA256 = protocol.PromptSHA256(userTexts[pick])
			if ops[0]&8 != 0 {
				anchor.MessageID = userIDs[pick]
			}
		} else {
			anchor.PromptSHA256 = protocol.PromptSHA256(rawPrompt)
		}

		fold := newBranchFold(nil, "fuzz-conv", anchor)
		for _, r := range records {
			// Clone messages so test assertions can inspect original records cleanly.
			cloned := make([]*protocol.ChatMessage, len(r.msgs))
			for j, m := range r.msgs {
				cloned[j] = proto.CloneOf(m)
			}
			fold.takeRecord(nil, cloned)
			if fold.stop {
				break
			}
		}
		seg, err := fold.finish()

		// Compute ground truth independently.
		matches := func(u int) bool {
			if anchor.MessageID != "" && userIDs[u] != anchor.MessageID {
				return false
			}
			return promptMatchesSHA(userTexts[u], clipDisplayText(userTexts[u]), anchor.PromptSHA256)
		}

		if hasTurn {
			if anchor.UserTurn < 0 || anchor.UserTurn >= len(userTexts) {
				if !errors.Is(err, ErrBranchAnchorNotFound) {
					t.Fatalf("out-of-range turn %d (have %d): err=%v, want ErrBranchAnchorNotFound", anchor.UserTurn, len(userTexts), err)
				}
				return
			}
			if !matches(anchor.UserTurn) {
				if !errors.Is(err, ErrBranchAnchorMismatch) {
					t.Fatalf("mismatched turn %d: err=%v, want ErrBranchAnchorMismatch", anchor.UserTurn, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error for valid explicit turn %d: %v", anchor.UserTurn, err)
			}
		} else {
			var matched []int
			for u := range userTexts {
				if matches(u) {
					matched = append(matched, u)
				}
			}
			switch len(matched) {
			case 0:
				if !errors.Is(err, ErrBranchAnchorNotFound) {
					t.Fatalf("0 matches: err=%v, want ErrBranchAnchorNotFound", err)
				}
				return
			case 1:
				if err != nil {
					t.Fatalf("1 match (%d): unexpected err=%v", matched[0], err)
				}
				if seg.ResolvedTurn != matched[0] {
					t.Fatalf("ResolvedTurn=%d, want %d", seg.ResolvedTurn, matched[0])
				}
			default:
				if !errors.Is(err, ErrBranchAnchorAmbiguous) {
					t.Fatalf("%d matches: err=%v, want ErrBranchAnchorAmbiguous", len(matched), err)
				}
				return
			}
		}

		// Verify strict cutoff integrity for the resolved turn T!
		cutoffRec := userRecIdx[seg.ResolvedTurn]
		if wantDraft := clipRawDraft(userTexts[seg.ResolvedTurn]); seg.DraftPrompt != wantDraft {
			t.Fatalf("DraftPrompt mismatch: got len %d, want len %d", len(seg.DraftPrompt), len(wantDraft))
		}
		for _, m := range seg.Messages {
			for postRec := cutoffRec; postRec < len(records); postRec++ {
				if m.GetRole() == "tool" && strings.Contains(m.GetResult(), fmt.Sprintf("RES_REC_%d", postRec)) {
					t.Fatalf("leaked post-cutoff tool result from record %d (cutoff %d) into %+v", postRec, cutoffRec, m)
				}
				if m.GetRole() == "assistant" && strings.Contains(m.GetText(), fmt.Sprintf("AST_REC_%d", postRec)) {
					t.Fatalf("leaked post-cutoff assistant message from record %d (cutoff %d)", postRec, cutoffRec)
				}
			}
			if m.GetRole() == "user" && m.GetId() == userIDs[seg.ResolvedTurn] {
				t.Fatalf("target user turn %d leaked into pre-cutoff Messages", seg.ResolvedTurn)
			}
		}
		_ = time.Second
	})
}
