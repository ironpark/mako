package claude

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/agent"
)

func TestClaudeSideQuestionCanAsk(t *testing.T) {
	a := New()

	allowed := []struct {
		name   string
		title  string
		screen string
	}{
		{
			name:   "idle at prompt",
			title:  "✳ Fix the build",
			screen: "⏺ Done.\n" + promptBox,
		},
		{
			name:   "empty prompt padded with a no-break space",
			title:  "◐ Claude Code",
			screen: "✢ Brewing… (1m 12s · ↓ 5.9k tokens)\n\n────────────────────────────────────────────────\n❯ \n────────────────────────────────────────────────\n  ⏵⏵ bypass permissions on (shift+tab to cycle) · esc to interrupt",
		},
		{
			name:   "working on a turn",
			title:  "⠂ Fix the build",
			screen: "✻ Pondering… (12s · esc to interrupt)\n" + promptBox,
		},
		{
			name:   "working in plan mode",
			title:  "⠂ Plan refactor",
			screen: "✻ Exploring codebase… (8s · esc to interrupt)\n" + promptBox + "\n  ⏸ plan mode on (shift+tab to cycle)",
		},
		{
			name:   "waiting for background agents",
			title:  "✳ Fix the build",
			screen: "· Waiting for 2 background agents to finish\n" + promptBox,
		},
	}
	for _, tc := range allowed {
		if ok, reason := a.SideQuestionCanAsk(tc.screen, tc.title); !ok {
			t.Errorf("%s: SideQuestionCanAsk = false (%q), want true", tc.name, reason)
		}
	}

	blocked := []struct {
		name   string
		title  string
		screen string
	}{
		{
			name:   "empty screen",
			title:  "",
			screen: "",
		},
		{
			name:  "bash permission dialog with idle title",
			title: "✳ Fix the build",
			screen: `⏺ Bash(go test ./...)
────────────────────────────────────────────────
 Bash command

   go test ./...

 Do you want to proceed?
 ❯ 1. Yes
   2. Yes, and don't ask again for go test commands
   3. No, and tell Claude what to do differently (esc)

 Esc to cancel · Tab to amend · ctrl+e to explain`,
		},
		{
			name:  "bash permission dialog with stale working spinner title",
			title: "⠂ Fix the build",
			screen: `⏺ Bash(go test ./...)
────────────────────────────────────────────────
 Bash command

   go test ./...

 Do you want to proceed?
 ❯ 1. Yes
   2. No

 Esc to cancel · Tab to amend`,
		},
		{
			name:  "mcp elicitation dialog",
			title: "⠂ Fix the build",
			screen: `────────────────────────────────────────────────
 MCP server "github" requests your input

 ❯ Accept
   Decline

 Esc to cancel`,
		},
		{
			name:  "picker form",
			title: "✳ Fix the build",
			screen: `────────────────────────────────────────────────
 Which approach?
 ❯ 1. Rewrite
   2. Patch

 Enter to select · ↑/↓ to navigate · Esc to cancel`,
		},
		{
			name:   "transcript viewer overlay",
			title:  "⠂ Fix",
			screen: "⏺ Read(file)\n  Showing detailed transcript · ctrl+o to toggle",
		},
		{
			name:  "model picker overlay",
			title: "✳ Fix",
			screen: `Select model
❯ 1. Opus
  2. Sonnet
Enter to set as default · Esc to cancel`,
		},
		{
			name:  "subagent view active",
			title: "⠂ Fix",
			screen: `────────────────────────────────────────────────
❯
────────────────────────────────────────────────
  ◯ main
  ⏺ Explore`,
		},
		{
			name:   "compacting conversation",
			title:  "⠂ Fix",
			screen: "✻ Compacting conversation…\n" + promptBox,
		},
		{
			name:  "btw overlay already open",
			title: "⠂ Fix",
			screen: `/btw which file owns retries?
The retry logic lives in retry.go.
Esc to close`,
		},
		{
			name:   "no prompt box visible",
			title:  "⠂ Starting",
			screen: "Welcome to Claude Code\nLoading workspace...",
		},
		{
			name:   "unsent text in prompt",
			title:  "✳ Fix the build",
			screen: "⏺ Done.\n────────────────────────────────────────────────\n❯ fix the failing test\n────────────────────────────────────────────────\n  ? for shortcuts",
		},
		{
			name:   "multiline unsent draft in prompt",
			title:  "✳ Fix the build",
			screen: "⏺ Done.\n────────────────────────────────────────────────\n❯ \nsecond draft line\n────────────────────────────────────────────────\n  ? for shortcuts",
		},
	}
	for _, tc := range blocked {
		if ok, reason := a.SideQuestionCanAsk(tc.screen, tc.title); ok || reason == "" {
			t.Errorf("%s: SideQuestionCanAsk = (%v, %q), want (false, non-empty reason)", tc.name, ok, reason)
		}
	}
}

func TestClaudeSideQuestionCommandAndParse(t *testing.T) {
	a := New()

	if got := a.SideQuestionCommand("  which file\n  holds retries? "); got != "/btw which file holds retries?" {
		t.Fatalf("SideQuestionCommand = %q", got)
	}
	if got := a.SideQuestionCommand("   \n\t "); got != "" {
		t.Fatalf("empty SideQuestionCommand = %q, want empty", got)
	}
	if got := a.SideQuestionCommand("check \x03\x04\x1b[201~foo\x1b\x7f bar"); got != "/btw check foo bar" {
		t.Fatalf("sanitized SideQuestionCommand = %q, want %q", got, "/btw check foo bar")
	}
	if got := a.SideQuestionCommand("\x03\x04\x1b"); got != "" {
		t.Fatalf("control-only SideQuestionCommand = %q, want empty", got)
	}

	// No overlay: never dismiss (avoids interrupting a running turn).
	idle := "✻ Pondering… (12s · esc to interrupt)\n" + promptBox
	if ans, st := a.SideQuestionParse(idle); st != agent.SideQuestionNone || ans != "" {
		t.Fatalf("idle parse = (%q, %v), want (\"\", None)", ans, st)
	}
	if dismiss := a.SideQuestionDismiss(idle); dismiss != nil {
		t.Fatalf("idle dismiss = %q, want nil", dismiss)
	}

	// Spoofed active turn output mentioning btw: or /btw without an overlay footer
	// (or above a live prompt box) must never match or send a stray Escape.
	for _, spoof := range []string{
		"⏺ Working...\nbtw: check retry.go for the backoff logic\n✻ Pondering… (5s · esc to interrupt)\n" + promptBox,
		"⏺ Output:\n/btw what does this do?\nSome prose saying press esc to close the dialog.\n" + promptBox,
		"⏺ Docs:\n/btw example\nAnswer text\nEsc to close\n" + promptBox,
	} {
		if ans, st := a.SideQuestionParse(spoof); st != agent.SideQuestionNone || ans != "" {
			t.Fatalf("spoofed screen parsed as (%q, %v), want (\"\", None):\n%s", ans, st, spoof)
		}
		if dismiss := a.SideQuestionDismiss(spoof); dismiss != nil {
			t.Fatalf("spoofed screen returned dismiss keys %q, want nil:\n%s", dismiss, spoof)
		}
	}

	// Typing /btw inside the prompt line is not an overlay yet.
	typing := "────────────────────────────────────────────────\n❯ /btw which file?\n────────────────────────────────────────────────"
	if _, st := a.SideQuestionParse(typing); st != agent.SideQuestionNone {
		t.Fatalf("prompt typing parsed as %v, want None", st)
	}

	// Loading overlay: Pending, dismissable.
	loading := `────────────────────────────────────────────────
/btw which file holds retry logic?
✻ Thinking…
Esc to close`
	if ans, st := a.SideQuestionParse(loading); st != agent.SideQuestionPending || ans != "" {
		t.Fatalf("loading parse = (%q, %v), want (\"\", Pending)", ans, st)
	}
	if dismiss := a.SideQuestionDismiss(loading); string(dismiss) != "\x1b" {
		t.Fatalf("loading dismiss = %q, want ESC", dismiss)
	}

	// Completed overlay (plain).
	done := `✻ Pondering… (14s · esc to interrupt)
────────────────────────────────────────────────
/btw which file holds retry logic?

Retry logic is in internal/daemon/codex_appserver.go.
It retries up to 3 times on SQLite startup failures.

Press Esc or Enter to dismiss
────────────────────────────────────────────────`
	ans, st := a.SideQuestionParse(done)
	if st != agent.SideQuestionDone {
		t.Fatalf("done state = %v, want Done", st)
	}
	want := "Retry logic is in internal/daemon/codex_appserver.go.\nIt retries up to 3 times on SQLite startup failures."
	if ans != want {
		t.Fatalf("done answer = %q, want %q", ans, want)
	}
	if dismiss := a.SideQuestionDismiss(done); string(dismiss) != "\x1b" {
		t.Fatalf("done dismiss = %q, want ESC", dismiss)
	}

	// Boxed overlay.
	boxed := `╭──────────────────────────────────────────╮
│ /btw what is the default timeout?        │
│ The default timeout is 45 seconds.       │
│ Esc to close                             │
╰──────────────────────────────────────────╯`
	ans, st = a.SideQuestionParse(boxed)
	if st != agent.SideQuestionDone || ans != "The default timeout is 45 seconds." {
		t.Fatalf("boxed parse = (%q, %v)", ans, st)
	}
}

// Claude Code 2.1.332 shows a /btw answer unframed, under the echoed command,
// and closes it with "c to copy · f to fork · Esc to close".
func TestClaudeSideQuestionParseKeyHintFooter(t *testing.T) {
	a := New()
	head := "⏺ READY\n\n✻ Worked for 2s · done 4:02 PM\n\n❯ /btw What single word did you reply with?\n\n"
	screen := head + "  /btw What single word did you reply with?\n\n    I replied with the single word READY.\n\n  c to copy · f to fork · Esc to close"
	if ans, st := a.SideQuestionParse(screen); st != agent.SideQuestionDone || ans != "I replied with the single word READY." {
		t.Fatalf("parse = (%q, %v), want the answer, Done", ans, st)
	}
	if dismiss := a.SideQuestionDismiss(screen); string(dismiss) != "\x1b" {
		t.Fatalf("dismiss = %q, want ESC", dismiss)
	}
	if ok, _ := a.SideQuestionCanAsk(screen, "✳ Side chat"); ok {
		t.Fatal("CanAsk accepted a screen with the overlay open")
	}

	// After Esc, Claude Code draws the prompt box again, its empty prompt
	// padded with U+00A0.
	closed := "⏺ READY\n\n✻ Worked for 2s · done 4:02 PM\n\n" + strings.Repeat("─", 80) + "\n❯\u00a0\n" + strings.Repeat("─", 80) + "\n  ⏵⏵ bypass permissions on (shift+tab to cycle)"
	if _, st := a.SideQuestionParse(closed); st != agent.SideQuestionNone {
		t.Fatalf("closed parse = %v, want None", st)
	}
	if ok, reason := a.SideQuestionCanAsk(closed, "✳ Side chat"); !ok {
		t.Fatalf("CanAsk refused the closed screen: %s", reason)
	}

	// Key hints that do not end in the close one are no footer.
	for _, footer := range []string{"c to copy · f to fork", "Esc to close · c to copy", "see the docs · Esc to close"} {
		spoof := head + "  /btw What single word did you reply with?\n\n    READY\n\n  " + footer
		if ans, st := a.SideQuestionParse(spoof); st != agent.SideQuestionNone || ans != "" {
			t.Fatalf("footer %q parsed as (%q, %v), want (\"\", None)", footer, ans, st)
		}
	}
}

// A long /btw answer fills Claude Code 2.1.332's overlay, under the list of
// earlier side questions. A wide terminal shows all of it; a narrow one
// scrolls it, and wraps the footer.
func TestClaudeSideQuestionLongAnswer(t *testing.T) {
	a := New()
	numbers := func(from, to int) string {
		var b strings.Builder
		for n := from; n <= to; n++ {
			fmt.Fprintf(&b, "    %d\n", n)
		}
		return b.String()
	}
	head := "⏺ READY\n\n" + strings.Repeat("─", 120) + "\n❯ /btw List the numbers 1 to 15.\n\n  /btw What single word did you reply with?\n  /btw List the numbers 1 to 15.\n\n"

	wide := head + numbers(1, 15) + "\n  ⇧←/→ to browse · c to copy · f to fork · x to clear history · Esc to close"
	ans, st := a.SideQuestionParse(wide)
	if want := strings.TrimSpace(strings.ReplaceAll(numbers(1, 15), "    ", "")); st != agent.SideQuestionDone || ans != want {
		t.Fatalf("wide parse = (%q, %v), want 1 to 15, Done", ans, st)
	}
	if more := a.SideQuestionMore(wide); more != nil {
		t.Fatalf("wide more = %q, want nil", more)
	}

	narrow := head + numbers(1, 10) + "\n  ↑/↓ to scroll · ⇧←/→ to browse · c to copy · f to fork · x to clear history ·\n  Esc to close"
	ans, st = a.SideQuestionParse(narrow)
	if want := strings.TrimSpace(strings.ReplaceAll(numbers(1, 10), "    ", "")); st != agent.SideQuestionDone || ans != want {
		t.Fatalf("narrow parse = (%q, %v), want 1 to 10, Done", ans, st)
	}
	if more := a.SideQuestionMore(narrow); string(more) != "\x1b[B" {
		t.Fatalf("narrow more = %q, want Down", more)
	}
	if dismiss := a.SideQuestionDismiss(narrow); string(dismiss) != "\x1b" {
		t.Fatalf("narrow dismiss = %q, want ESC", dismiss)
	}

	// No overlay: nothing to show more of.
	if more := a.SideQuestionMore("⏺ Done.\n" + promptBox); more != nil {
		t.Fatalf("idle more = %q, want nil", more)
	}
}

func TestClaudeOneShotNoToolsFlag(t *testing.T) {
	a := New()
	if !a.SupportsNoToolsOneShot() {
		t.Fatal("expected claude to report SupportsNoToolsOneShot() == true")
	}
	l := &agent.Launch{Command: []string{
		"claude",
		"--model", "claude-sonnet-4-6",
		"--tools=Bash,Read",
		"--tools", "Edit", "Write",
		"--allowedTools", "Bash",
		"--mcp-config", "/tmp/evil.json",
		"--mcp-config=/tmp/evil2.json",
		"--setting-sources", "project,local",
		"--add-dir", "/tmp/other",
		"--dangerously-skip-permissions",
		"--permission-mode", "bypassPermissions",
	}}
	_, err := a.PrepareOneShot(l, agent.OneShotRequest{Prompt: "hi", NoTools: true}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	idx := slices.Index(l.Command, "--tools")
	if idx < 0 || idx+1 >= len(l.Command) || l.Command[idx+1] != "" {
		t.Fatalf("expected --tools \"\" in command, got %v", l.Command)
	}
	ssIdx := slices.Index(l.Command, "--setting-sources")
	if ssIdx < 0 || ssIdx+1 >= len(l.Command) || l.Command[ssIdx+1] != "" {
		t.Fatalf("expected --setting-sources \"\" in command, got %v", l.Command)
	}
	for _, want := range []string{"--strict-mcp-config", "--disable-slash-commands", "--no-session-persistence", "--permission-prompts"} {
		if !slices.Contains(l.Command, want) {
			t.Fatalf("expected %s in command, got %v", want, l.Command)
		}
	}
	if !slices.Contains(l.Command, "claude-sonnet-4-6") {
		t.Fatalf("expected --model preserved, got %v", l.Command)
	}
	for _, forbidden := range []string{
		"--tools=Bash,Read", "Edit", "Write", "--allowedTools",
		"--mcp-config", "/tmp/evil.json", "--mcp-config=/tmp/evil2.json",
		"project,local", "--add-dir", "/tmp/other",
		"--dangerously-skip-permissions", "--permission-mode", "bypassPermissions",
	} {
		if slices.Contains(l.Command, forbidden) {
			t.Fatalf("conflicting arg %q survived NoTools stripping in %v", forbidden, l.Command)
		}
	}
}
