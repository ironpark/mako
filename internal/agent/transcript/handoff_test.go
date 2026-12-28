package transcript

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ironpark/mako/internal/sys/homefs"
	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestGroupTurnsAndBuildHandoffAllFit(t *testing.T) {
	t.Parallel()
	exit0 := int32(0)
	msgs := []*protocol.ChatMessage{
		{Role: "user", Text: "Investigate retry backoff in daemon"},
		{Role: "tool", Tool: "Bash", Kind: protocol.ToolShell, Detail: "rg retry internal/daemon", Result: "internal/daemon/codex_appserver.go:42", ExitCode: &exit0},
		{Role: "assistant", Text: "Found retry logic in internal/daemon/codex_appserver.go."},
		{Role: "user", Text: "Propose a fix plan"},
		{Role: "assistant", Text: "Add exponential backoff with jitter and cap at 30s."},
	}
	turns := GroupTurns(msgs, TurnMeta{Segment: 0, Agent: "claude", Model: "claude-opus-4-6"}, 1)
	if len(turns) != 2 {
		t.Fatalf("len(turns) = %d, want 2", len(turns))
	}
	if turns[0].Index != 1 || turns[1].Index != 2 {
		t.Fatalf("indices = [%d, %d], want [1, 2]", turns[0].Index, turns[1].Index)
	}

	slice := BuildHandoff(HandoffRequest{
		SessionID:    "sess-1",
		Project:      "/work/mako",
		FromAgent:    "claude",
		FromModel:    "claude-opus-4-6",
		ToAgent:      "codex",
		ToModel:      "gpt-5.4",
		Goal:         "Fix retry backoff",
		Turns:        turns,
		BudgetTokens: 16000,
		HasMakoMCP:   true,
	})
	if slice.TotalTurns != 2 || len(slice.IncludedTurns) != 2 {
		t.Fatalf("included = %v (total %d), want 2 turns", slice.IncludedTurns, slice.TotalTurns)
	}
	if slice.OmittedFrom != 0 || slice.OmittedTo != 0 {
		t.Fatalf("unexpected omission range %d..%d", slice.OmittedFrom, slice.OmittedTo)
	}
	if !strings.Contains(slice.Prompt, "[Mako Agent Handoff: claude (claude-opus-4-6) -> codex (gpt-5.4)]") {
		t.Fatalf("missing handoff header:\n%s", slice.Prompt)
	}
	if !strings.Contains(slice.Prompt, "Investigate retry backoff in daemon") || !strings.Contains(slice.Prompt, "exponential backoff") {
		t.Fatalf("missing turn content:\n%s", slice.Prompt)
	}
	if !strings.Contains(slice.Prompt, `read_agent(session_id="sess-1"`) {
		t.Fatalf("missing MCP read_agent hint:\n%s", slice.Prompt)
	}
	if slice.EstimatedTokens > slice.BudgetTokens {
		t.Fatalf("estimated tokens %d exceeded budget %d", slice.EstimatedTokens, slice.BudgetTokens)
	}
}

func TestBuildHandoffBudgetedPreservesOriginalRecentKeyOutputsAndPointers(t *testing.T) {
	t.Parallel()
	exit1 := int32(1)
	exit0 := int32(0)
	var turns []Turn
	turns = append(turns, Turn{
		Index:     1,
		Agent:     "claude",
		User:      "ORIGINAL_REQUEST: Build mid-session agent switching with budgeted handoff.",
		Assistant: []string{"I will inspect internal/transcript and internal/daemon first."},
	})
	filler := strings.Repeat("Detailed investigation notes and code walkthrough context. ", 40)
	for i := 2; i <= 18; i++ {
		tr := Turn{
			Index:     i,
			Agent:     "claude",
			User:      fmt.Sprintf("Step %d: check subsystem %d", i, i),
			Assistant: []string{fmt.Sprintf("Completed step %d. %s", i, filler)},
		}
		if i == 6 {
			tr.Tools = []TurnTool{{
				Tool:     "Bash",
				Kind:     protocol.ToolShell,
				Detail:   "go test ./internal/daemon",
				Result:   "FAIL: TestRetryBackoff expected 3 retries got 0",
				Error:    true,
				ExitCode: &exit1,
			}}
		}
		if i == 10 {
			tr.Tools = []TurnTool{{
				Tool:     "Edit",
				Kind:     protocol.ToolEdit,
				Detail:   "internal/daemon/handoff.go",
				Result:   "updated 12 lines",
				ExitCode: &exit0,
			}}
		}
		turns = append(turns, tr)
	}
	turns = append(turns, Turn{
		Index:     19,
		Agent:     "claude",
		User:      "LATEST_REQUEST: Ready to hand off to Codex for final implementation.",
		Assistant: []string{"All design questions resolved; ready for Codex."},
	})

	slice := BuildHandoff(HandoffRequest{
		SessionID:    "sess-42",
		Project:      "/work/mako",
		FromAgent:    "claude",
		ToAgent:      "codex",
		Turns:        turns,
		BudgetTokens: 2000,
		HasMakoMCP:   true,
		ExtraNote:    "Implement the RPC handler and tests.",
	})

	if slice.EstimatedTokens > slice.BudgetTokens {
		t.Fatalf("estimated tokens %d exceeded budget %d", slice.EstimatedTokens, slice.BudgetTokens)
	}
	if slice.OmittedFrom == 0 || slice.OmittedTo == 0 {
		t.Fatalf("expected intermediate turns to be omitted under 2000-token budget, got %+v", slice)
	}
	if !strings.Contains(slice.Prompt, "ORIGINAL_REQUEST: Build mid-session agent switching") {
		t.Fatalf("original request (Turn 1) was dropped:\n%s", slice.Prompt)
	}
	if !strings.Contains(slice.Prompt, "LATEST_REQUEST: Ready to hand off to Codex") {
		t.Fatalf("latest turn was dropped:\n%s", slice.Prompt)
	}
	if !strings.Contains(slice.Prompt, "FAIL: TestRetryBackoff") {
		t.Fatalf("failed command output from Turn 6 was not preserved in key outputs:\n%s", slice.Prompt)
	}
	if slice.KeyOutputsCount == 0 {
		t.Fatalf("expected KeyOutputsCount > 0")
	}
	if !strings.Contains(slice.Prompt, fmt.Sprintf(`read_agent(session_id="sess-42", from_turn=%d`, slice.OmittedFrom)) {
		t.Fatalf("missing MCP fetch pointer for omitted range %d..%d:\n%s", slice.OmittedFrom, slice.OmittedTo, slice.Prompt)
	}
	if !strings.Contains(slice.Prompt, "Implement the RPC handler and tests.") {
		t.Fatalf("missing user handoff note:\n%s", slice.Prompt)
	}
}

func TestNormalizeHandoffBudget(t *testing.T) {
	t.Parallel()
	if got := NormalizeHandoffBudget(0); got != DefaultHandoffBudgetTokens {
		t.Fatalf("NormalizeHandoffBudget(0) = %d, want %d", got, DefaultHandoffBudgetTokens)
	}
	if got := NormalizeHandoffBudget(100); got != MinHandoffBudgetTokens {
		t.Fatalf("NormalizeHandoffBudget(100) = %d, want %d", got, MinHandoffBudgetTokens)
	}
	if got := NormalizeHandoffBudget(999999); got != MaxHandoffBudgetTokens {
		t.Fatalf("NormalizeHandoffBudget(999999) = %d, want %d", got, MaxHandoffBudgetTokens)
	}
	if got := NormalizeHandoffBudget(24000); got != 24000 {
		t.Fatalf("NormalizeHandoffBudget(24000) = %d, want 24000", got)
	}
}

func TestReadAllLogRejectsSandboxSymlink(t *testing.T) {
	makoHome := t.TempDir()
	t.Setenv("MAKO_HOME", makoHome)

	outside := filepath.Join(t.TempDir(), "secret.jsonl")
	writeLog(t, outside, claudeUserLine("s1", "outside secret"))

	sandboxHome := filepath.Join(makoHome, "sandbox", "sess-home")
	logDir := filepath.Join(sandboxHome, ".claude", "projects", "-p")
	if err := os.MkdirAll(logDir, 0o700); err != nil {
		t.Fatal(err)
	}
	escaped := filepath.Join(logDir, "s1.jsonl")
	if err := os.Symlink(outside, escaped); err != nil {
		t.Fatal(err)
	}

	claude, ok := logsOf("claude")
	if !ok {
		t.Fatal("claude logs driver not found")
	}
	if _, _, err := readAllLog(escaped, claude); !errors.Is(err, homefs.ErrLink) {
		t.Fatalf("readAllLog(symlink) err = %v, want %v", err, homefs.ErrLink)
	}

	// Confined regular file inside sandbox succeeds.
	confined := filepath.Join(logDir, "ok.jsonl")
	writeLog(t, confined, claudeUserLine("ok", "inside sandbox"))
	msgs, _, err := readAllLog(confined, claude)
	if err != nil {
		t.Fatalf("readAllLog(confined) err = %v", err)
	}
	if len(msgs) != 1 || msgs[0].GetText() != "inside sandbox" {
		t.Fatalf("readAllLog(confined) = %+v, want 1 message", msgs)
	}
}

func TestBuildHandoffSanitizesTerminalSequences(t *testing.T) {
	t.Parallel()
	exit0 := int32(0)
	turns := []Turn{
		{
			Index: 1,
			Agent: "claude",
			User:  "Check paste \x1b[201~INJECTED\x1b[200~ and \x1b[31;1mred\x1b[0m\tcol\r\nnext",
			Tools: []TurnTool{{
				Tool:     "Bash",
				Kind:     protocol.ToolShell,
				Detail:   "echo \x1b]0;evil title\x07ok",
				Result:   "out\x1bP+q544e\x1b\\\x00\x07\x08\x0b\x0c\x7f\xc2\x9b201~한글\tkept\nline2",
				ExitCode: &exit0,
			}},
			Assistant: []string{"Link \x1b]8;;https://example.com\x1b\\click\x1b]8;;\x1b\\ and \x1b[?25ldone"},
		},
	}

	slice := BuildHandoff(HandoffRequest{
		SessionID:    "sess-esc",
		Project:      "/work/mako",
		FromAgent:    "claude",
		ToAgent:      "codex",
		Goal:         "Fix \x1b[201~goal\x07",
		Turns:        turns,
		BudgetTokens: 4000,
		ExtraNote:    "Continue\x1b[201~ safely\x1b[32m!\x1b[0m",
	})

	p := slice.Prompt
	if strings.Contains(p, "\x1b[201~") {
		t.Fatalf("prompt still contains bracketed paste end marker:\n%q", p)
	}
	if strings.ContainsRune(p, 0x1b) {
		t.Fatalf("prompt still contains ESC byte:\n%q", p)
	}
	for _, r := range p {
		if (r < 0x20 && r != '\n' && r != '\t') || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
			t.Fatalf("prompt contains raw control rune %U:\n%q", r, p)
		}
	}
	for _, want := range []string{"Check paste INJECTED and red\tcol\nnext", "out한글\tkept\nline2", "Link click and done", "Continue safely!"} {
		if !strings.Contains(p, want) {
			t.Fatalf("expected sanitized text %q in prompt:\n%s", want, p)
		}
	}
}

func TestReadAllLogLargeFilePreservesTurn1AndAlignsTailBoundary(t *testing.T) {
	t.Parallel()
	claude, ok := logsOf("claude")
	if !ok {
		t.Fatal("claude logs driver not found")
	}

	t.Run("multi-turn over maxRead", func(t *testing.T) {
		var b strings.Builder
		b.WriteString(claudeUserLine("s1", "TURN1_ORIGINAL_PROMPT"))
		b.WriteString(claudeAssistantLine("TURN1_ASSISTANT_REPLY"))
		for i := 2; i <= 15; i++ {
			b.WriteString(claudeUserLine("s1", fmt.Sprintf("TURN_%d_USER_%s", i, strings.Repeat("u", 200))))
			b.WriteString(claudeAssistantLine(fmt.Sprintf("TURN_%d_ORPHAN_A_%s", i, strings.Repeat("a", 300))))
			b.WriteString(claudeAssistantLine(fmt.Sprintf("TURN_%d_ORPHAN_B_%s", i, strings.Repeat("b", 300))))
		}
		b.WriteString(claudeUserLine("s1", "FINAL_TURN_USER"))
		b.WriteString(claudeAssistantLine("FINAL_TURN_ASSISTANT"))

		path := filepath.Join(t.TempDir(), "large.jsonl")
		writeLog(t, path, b.String())

		// Force the tail window (2500 bytes) to start mid-turn so orphaned
		// assistant records appear before the next user message in the tail.
		msgs, truncated, err := readAllLogWithLimits(path, claude, 2500, 1024, maxHandoffMessages)
		if err != nil {
			t.Fatalf("readAllLogWithLimits err = %v", err)
		}
		if !truncated {
			t.Fatal("expected truncated = true")
		}
		turns := GroupTurns(msgs, TurnMeta{Agent: "claude"}, 1)
		if len(turns) < 2 {
			t.Fatalf("expected >= 2 turns, got %d: %+v", len(turns), turns)
		}
		if turns[0].User != "TURN1_ORIGINAL_PROMPT" {
			t.Fatalf("Turn 1 user = %q, want TURN1_ORIGINAL_PROMPT", turns[0].User)
		}
		if len(turns[0].Assistant) != 1 || turns[0].Assistant[0] != "TURN1_ASSISTANT_REPLY" {
			t.Fatalf("Turn 1 assistant polluted with orphaned tail messages: %+v", turns[0].Assistant)
		}
		last := turns[len(turns)-1]
		if last.User != "FINAL_TURN_USER" {
			t.Fatalf("last turn user = %q, want FINAL_TURN_USER", last.User)
		}
	})

	t.Run("single-turn over maxRead", func(t *testing.T) {
		var b strings.Builder
		b.WriteString(claudeUserLine("s1", "SINGLE_TURN_ORIGIN"))
		for i := range 30 {
			b.WriteString(claudeAssistantLine(fmt.Sprintf("STEP_%02d_%s", i, strings.Repeat("x", 200))))
		}
		path := filepath.Join(t.TempDir(), "single-large.jsonl")
		writeLog(t, path, b.String())

		msgs, truncated, err := readAllLogWithLimits(path, claude, 2000, 1024, maxHandoffMessages)
		if err != nil {
			t.Fatalf("readAllLogWithLimits err = %v", err)
		}
		if !truncated {
			t.Fatal("expected truncated = true")
		}
		turns := GroupTurns(msgs, TurnMeta{Agent: "claude"}, 1)
		if len(turns) != 1 {
			t.Fatalf("len(turns) = %d, want 1", len(turns))
		}
		if turns[0].User != "SINGLE_TURN_ORIGIN" {
			t.Fatalf("Turn 1 user = %q, want SINGLE_TURN_ORIGIN", turns[0].User)
		}
		if len(turns[0].Assistant) == 0 || !strings.HasPrefix(turns[0].Assistant[len(turns[0].Assistant)-1], "STEP_29_") {
			t.Fatalf("missing newest assistant message from single turn: %+v", turns[0].Assistant)
		}
	})
}

func TestReadAllLogMessageCapTurnBoundaryIntegrity(t *testing.T) {
	t.Parallel()
	claude, ok := logsOf("claude")
	if !ok {
		t.Fatal("claude logs driver not found")
	}

	t.Run("single-turn over maxHandoffMessages keeps messages[0]", func(t *testing.T) {
		var b strings.Builder
		b.WriteString(claudeUserLine("s1", "ONLY_USER_PROMPT"))
		for i := range maxHandoffMessages + 150 {
			b.WriteString(claudeAssistantLine(fmt.Sprintf("msg-%d", i)))
		}
		path := filepath.Join(t.TempDir(), "single-many.jsonl")
		writeLog(t, path, b.String())

		msgs, truncated, err := readAllLog(path, claude)
		if err != nil {
			t.Fatalf("readAllLog err = %v", err)
		}
		if !truncated {
			t.Fatal("expected truncated = true")
		}
		if len(msgs) != maxHandoffMessages {
			t.Fatalf("len(msgs) = %d, want %d", len(msgs), maxHandoffMessages)
		}
		if msgs[0].GetRole() != "user" || msgs[0].GetText() != "ONLY_USER_PROMPT" {
			t.Fatalf("msgs[0] = (%q, %q), want user ONLY_USER_PROMPT", msgs[0].GetRole(), msgs[0].GetText())
		}
		wantLast := fmt.Sprintf("msg-%d", maxHandoffMessages+149)
		if msgs[len(msgs)-1].GetText() != wantLast {
			t.Fatalf("last msg = %q, want %q", msgs[len(msgs)-1].GetText(), wantLast)
		}
	})

	t.Run("multi-turn over maxHandoffMessages aligns tail to user boundary", func(t *testing.T) {
		var msgs []*protocol.ChatMessage
		msgs = append(msgs,
			&protocol.ChatMessage{Role: "user", Text: "TURN_1"},
			&protocol.ChatMessage{Role: "assistant", Text: "TURN_1_ONLY_REPLY"},
		)
		// 500 turns of 10 messages each = 5000 messages (> 4000).
		for turn := 2; turn <= 501; turn++ {
			msgs = append(msgs, &protocol.ChatMessage{Role: "user", Text: fmt.Sprintf("TURN_%d", turn)})
			for j := range 9 {
				msgs = append(msgs, &protocol.ChatMessage{Role: "assistant", Text: fmt.Sprintf("T%d_A%d", turn, j)})
			}
		}

		trimmed, changed := trimHandoffMessages(msgs, maxHandoffMessages)
		if !changed {
			t.Fatal("expected trimmed = true")
		}
		if len(trimmed) > maxHandoffMessages {
			t.Fatalf("len(trimmed) = %d > %d", len(trimmed), maxHandoffMessages)
		}
		turns := GroupTurns(trimmed, TurnMeta{Agent: "claude"}, 1)
		if turns[0].User != "TURN_1" {
			t.Fatalf("Turn 1 user = %q, want TURN_1", turns[0].User)
		}
		if !slices.Equal(turns[0].Assistant, []string{"TURN_1_ONLY_REPLY"}) {
			t.Fatalf("Turn 1 was polluted with orphaned messages: %+v", turns[0].Assistant)
		}
		// Second kept turn must start cleanly with its own user message.
		if !strings.HasPrefix(turns[1].User, "TURN_") {
			t.Fatalf("second kept turn user = %q", turns[1].User)
		}
		if turns[len(turns)-1].User != "TURN_501" {
			t.Fatalf("last turn user = %q, want TURN_501", turns[len(turns)-1].User)
		}
	})

	t.Run("multi-turn where final turn alone exceeds maxHandoffMessages", func(t *testing.T) {
		var msgs []*protocol.ChatMessage
		msgs = append(msgs,
			&protocol.ChatMessage{Role: "user", Text: "TURN_1"},
			&protocol.ChatMessage{Role: "assistant", Text: "TURN_1_REPLY"},
			&protocol.ChatMessage{Role: "user", Text: "TURN_2_HUGE"},
		)
		for i := range maxHandoffMessages + 200 {
			msgs = append(msgs, &protocol.ChatMessage{Role: "tool", Tool: "Bash", Detail: fmt.Sprintf("cmd-%d", i)})
		}

		trimmed, changed := trimHandoffMessages(msgs, maxHandoffMessages)
		if !changed {
			t.Fatal("expected trimmed = true")
		}
		if len(trimmed) > maxHandoffMessages {
			t.Fatalf("len(trimmed) = %d > %d", len(trimmed), maxHandoffMessages)
		}
		turns := GroupTurns(trimmed, TurnMeta{Agent: "claude"}, 1)
		if len(turns) != 2 {
			t.Fatalf("len(turns) = %d, want 2", len(turns))
		}
		if turns[0].User != "TURN_1" || len(turns[0].Tools) != 0 || !slices.Equal(turns[0].Assistant, []string{"TURN_1_REPLY"}) {
			t.Fatalf("Turn 1 polluted: %+v", turns[0])
		}
		if turns[1].User != "TURN_2_HUGE" {
			t.Fatalf("Turn 2 user = %q, want TURN_2_HUGE", turns[1].User)
		}
		if last := turns[1].Tools[len(turns[1].Tools)-1].Detail; last != fmt.Sprintf("cmd-%d", maxHandoffMessages+199) {
			t.Fatalf("Turn 2 last tool = %q", last)
		}
	})
}

func TestBuildHandoffBudgetNeverTailClipsLatestTurnOrExtraNote(t *testing.T) {
	t.Parallel()
	t.Run("minimum budget with many turns and substantial ExtraNote", func(t *testing.T) {
		exit1 := int32(1)
		var turns []Turn
		turns = append(turns, Turn{
			Index:     1,
			Agent:     "claude",
			User:      "ORIGINAL_TURN_1: " + strings.Repeat("requirements context ", 80),
			Assistant: []string{strings.Repeat("initial plan ", 80)},
		})
		for i := 2; i <= 15; i++ {
			turns = append(turns, Turn{
				Index:     i,
				Agent:     "claude",
				User:      fmt.Sprintf("Step %d: %s", i, strings.Repeat("detail ", 40)),
				Assistant: []string{strings.Repeat("analysis ", 80)},
				Tools: []TurnTool{{
					Tool:     "Bash",
					Kind:     protocol.ToolShell,
					Detail:   fmt.Sprintf("go test ./pkg%d", i),
					Result:   strings.Repeat("FAIL output line\n", 20),
					Error:    true,
					ExitCode: &exit1,
				}},
			})
		}
		turns = append(turns, Turn{
			Index:     16,
			Agent:     "claude",
			User:      "LATEST_TURN_16_MUST_SURVIVE",
			Assistant: []string{"LATEST_ASSISTANT_16_MUST_SURVIVE"},
		})

		note := "CRITICAL_HANDOFF_NOTE: " + strings.Repeat("Finish PR review fixes cleanly. ", 25) + "END_OF_NOTE"
		slice := BuildHandoff(HandoffRequest{
			SessionID:    "sess-tight",
			Project:      "/work/mako",
			FromAgent:    "claude",
			ToAgent:      "codex",
			Turns:        turns,
			BudgetTokens: MinHandoffBudgetTokens, // 1000 tokens
			HasMakoMCP:   true,
			ExtraNote:    note,
		})

		if slice.EstimatedTokens > slice.BudgetTokens {
			t.Fatalf("estimated tokens %d exceeded budget %d", slice.EstimatedTokens, slice.BudgetTokens)
		}
		if !strings.Contains(slice.Prompt, "## Recent Turns") || !strings.Contains(slice.Prompt, "LATEST_TURN_16_MUST_SURVIVE") {
			t.Fatalf("latest turn was clipped away:\n%s", slice.Prompt)
		}
		if !strings.Contains(slice.Prompt, "## Handoff Instruction") || !strings.Contains(slice.Prompt, "END_OF_NOTE") {
			t.Fatalf("ExtraNote footer was clipped away:\n%s", slice.Prompt)
		}
		if !slices.Contains(slice.IncludedTurns, 16) {
			t.Fatalf("IncludedTurns = %v, must contain latest turn 16", slice.IncludedTurns)
		}
		for _, idx := range slice.IncludedTurns {
			if idx == 1 {
				if !strings.Contains(slice.Prompt, "## Original Request (Turn 1") {
					t.Fatalf("IncludedTurns claims Turn 1, but Original Request section is absent:\n%s", slice.Prompt)
				}
			} else if !strings.Contains(slice.Prompt, fmt.Sprintf("### Turn %d", idx)) {
				t.Fatalf("IncludedTurns claims Turn %d, but heading is absent:\n%s", idx, slice.Prompt)
			}
		}
	})

	t.Run("single oversized turn still included with footer", func(t *testing.T) {
		turns := []Turn{{
			Index:     1,
			Agent:     "claude",
			User:      "SINGLE_OVERSIZED_TURN: " + strings.Repeat("context ", 1500),
			Assistant: []string{strings.Repeat("reply ", 1500)},
		}}
		slice := BuildHandoff(HandoffRequest{
			SessionID:    "sess-one",
			Project:      "/work/mako",
			FromAgent:    "claude",
			ToAgent:      "codex",
			Turns:        turns,
			BudgetTokens: MinHandoffBudgetTokens,
			ExtraNote:    "SINGLE_TURN_NOTE_KEEP",
		})
		if slice.EstimatedTokens > slice.BudgetTokens {
			t.Fatalf("estimated tokens %d exceeded budget %d", slice.EstimatedTokens, slice.BudgetTokens)
		}
		if !slices.Equal(slice.IncludedTurns, []int{1}) {
			t.Fatalf("IncludedTurns = %v, want [1]", slice.IncludedTurns)
		}
		if !strings.Contains(slice.Prompt, "SINGLE_OVERSIZED_TURN") {
			t.Fatalf("single oversized turn dropped:\n%s", slice.Prompt)
		}
		if !strings.Contains(slice.Prompt, "SINGLE_TURN_NOTE_KEEP") {
			t.Fatalf("ExtraNote dropped:\n%s", slice.Prompt)
		}
	})

	t.Run("oversized ExtraNote clips note without losing latest turn or footer heading", func(t *testing.T) {
		turns := []Turn{
			{Index: 1, Agent: "claude", User: "Turn 1 prompt", Assistant: []string{"Turn 1 reply"}},
			{Index: 2, Agent: "claude", User: "LATEST_TURN_2_SURVIVES", Assistant: []string{"Latest reply"}},
		}
		hugeNote := "NOTE_HEAD_SURVIVES " + strings.Repeat("instruction detail ", 1500)
		slice := BuildHandoff(HandoffRequest{
			SessionID:    "sess-note",
			Project:      "/work/mako",
			FromAgent:    "claude",
			ToAgent:      "codex",
			Turns:        turns,
			BudgetTokens: MinHandoffBudgetTokens,
			ExtraNote:    hugeNote,
		})
		if slice.EstimatedTokens > slice.BudgetTokens {
			t.Fatalf("estimated tokens %d exceeded budget %d", slice.EstimatedTokens, slice.BudgetTokens)
		}
		if !strings.Contains(slice.Prompt, "LATEST_TURN_2_SURVIVES") {
			t.Fatalf("latest turn dropped under huge ExtraNote:\n%s", slice.Prompt)
		}
		if !strings.Contains(slice.Prompt, "## Handoff Instruction") || !strings.Contains(slice.Prompt, "NOTE_HEAD_SURVIVES") {
			t.Fatalf("handoff instruction dropped under huge ExtraNote:\n%s", slice.Prompt)
		}
		if !slices.Contains(slice.IncludedTurns, 2) {
			t.Fatalf("IncludedTurns = %v, must include 2", slice.IncludedTurns)
		}
	})
}

func TestGroupTurnsPopulatesChronologicalParts(t *testing.T) {
	t.Parallel()
	exit0 := int32(0)
	msgs := []*protocol.ChatMessage{
		{Role: "user", Text: "Run checks and fix"},
		{Role: "assistant", Text: "First I will inspect tests."},
		{Role: "tool", Tool: "Bash", Kind: protocol.ToolShell, Detail: "go test ./...", Result: "FAIL", ExitCode: &exit0},
		{Role: "assistant", Text: "Now editing the file."},
		{Role: "tool", Tool: "Edit", Kind: protocol.ToolEdit, Detail: "handoff.go", Result: "ok"},
		{Role: "assistant", Text: "All tests pass."},
	}
	turns := GroupTurns(msgs, TurnMeta{Segment: 1, Agent: "claude", Model: "claude-opus-4-6"}, 3)
	if len(turns) != 1 {
		t.Fatalf("len(turns) = %d, want 1", len(turns))
	}
	tr := turns[0]
	if tr.Index != 3 || tr.Segment != 1 {
		t.Fatalf("index=%d segment=%d, want 3, 1", tr.Index, tr.Segment)
	}
	// Backward-compatible slices remain populated.
	if len(tr.Assistant) != 3 || len(tr.Tools) != 2 {
		t.Fatalf("Assistant=%d Tools=%d, want 3, 2", len(tr.Assistant), len(tr.Tools))
	}
	// Chronological interleaved Parts.
	if len(tr.Parts) != 5 {
		t.Fatalf("len(Parts) = %d, want 5: %+v", len(tr.Parts), tr.Parts)
	}
	wantKinds := []string{"text", "tool", "text", "tool", "text"}
	for i, wk := range wantKinds {
		if tr.Parts[i].Kind != wk {
			t.Fatalf("Parts[%d].Kind = %q, want %q", i, tr.Parts[i].Kind, wk)
		}
	}
	if tr.Parts[0].Text != "First I will inspect tests." ||
		tr.Parts[1].Tool.Tool != "Bash" || tr.Parts[1].Tool.Detail != "go test ./..." ||
		tr.Parts[2].Text != "Now editing the file." ||
		tr.Parts[3].Tool.Tool != "Edit" || tr.Parts[3].Tool.Detail != "handoff.go" ||
		tr.Parts[4].Text != "All tests pass." {
		t.Fatalf("unexpected Parts content: %+v", tr.Parts)
	}
}

func TestEstimateTokensAndClipToTokensCJK(t *testing.T) {
	t.Parallel()
	if got := EstimateTokens(""); got != 0 {
		t.Fatalf("EstimateTokens(\"\") = %d, want 0", got)
	}
	if got := EstimateTokens(strings.Repeat("a", 40)); got != 10 {
		t.Fatalf("EstimateTokens(40 ASCII) = %d, want 10", got)
	}
	// 100 Korean Hangul characters (300 UTF-8 bytes) must be ~100 tokens, not
	// underestimated to 75 by the old bytes/4 formula.
	korean := strings.Repeat("한", 100)
	if got := EstimateTokens(korean); got != 100 {
		t.Fatalf("EstimateTokens(100 Hangul) = %d, want 100", got)
	}
	cjk := "日本語テスト中文测试"
	if got := EstimateTokens(cjk); got != utf8.RuneCountInString(cjk) {
		t.Fatalf("EstimateTokens(CJK) = %d, want %d", got, utf8.RuneCountInString(cjk))
	}
	// Mixed ASCII + Korean: 6 ASCII bytes -> ceil(6/4)=2, + 5 Hangul = 7.
	if got := EstimateTokens("Hello 안녕하세요"); got != 7 {
		t.Fatalf("EstimateTokens(mixed) = %d, want 7", got)
	}
	clipped := clipToTokens(korean, 25)
	if !utf8.ValidString(clipped) {
		t.Fatalf("clipToTokens produced invalid UTF-8: %q", clipped)
	}
	if got := EstimateTokens(clipped); got > 25 {
		t.Fatalf("EstimateTokens(clipToTokens(korean, 25)) = %d, want <= 25", got)
	}
	if !strings.HasSuffix(clipped, "…") {
		t.Fatalf("clipped = %q, want trailing ellipsis", clipped)
	}
}

func claudeUserLine(sessionID, text string) string {
	data, _ := json.Marshal(map[string]any{
		"type":      "user",
		"cwd":       "/project",
		"sessionId": sessionID,
		"message":   map[string]any{"role": "user", "content": text},
	})
	return string(data) + "\n"
}

func claudeAssistantLine(text string) string {
	data, _ := json.Marshal(map[string]any{
		"type":    "assistant",
		"message": map[string]any{"role": "assistant", "content": []map[string]any{{"type": "text", "text": text}}},
	})
	return string(data) + "\n"
}
