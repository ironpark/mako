package agy

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/agent"
	"github.com/ironpark/mako/internal/agent/detect"
)

func TestAgySideQuestionCanAsk(t *testing.T) {
	a := New()

	for _, file := range []string{
		"screen_idle.txt",
		"screen_working.txt",
		"screen_running_command.txt",
		"screen_done.txt",
		"screen_interrupted.txt",
		"screen_swarm_band.txt",
	} {
		raw, err := os.ReadFile(filepath.Join("testdata", file))
		if err != nil {
			t.Fatal(err)
		}
		if ok, reason := a.SideQuestionCanAsk(string(raw), ""); !ok {
			t.Errorf("%s: SideQuestionCanAsk = false (%q), want true", file, reason)
		}
	}

	for _, file := range []string{
		"screen_permission.txt",
		"screen_trust.txt",
		"screen_slash_menu.txt",
	} {
		raw, err := os.ReadFile(filepath.Join("testdata", file))
		if err != nil {
			t.Fatal(err)
		}
		if ok, reason := a.SideQuestionCanAsk(string(raw), ""); ok || reason == "" {
			t.Errorf("%s: SideQuestionCanAsk = (%v, %q), want (false, non-empty reason)", file, ok, reason)
		}
	}

	extraBlocked := []struct {
		name   string
		screen string
	}{
		{
			name:   "empty screen",
			screen: "",
		},
		{
			name:   "question dialog",
			screen: "Which one?\n> A\n  B\n  ↑/↓ Navigate · enter Select · esc Skip\nesc to cancel",
		},
		{
			name:   "skills modal overlay",
			screen: "Skills\n10 skills\n> mako\nKeyboard: ↑/↓ Navigate  enter View  esc Cancel\nesc to cancel   auto · Gemini 4 Neon · xhigh",
		},
		{
			name:   "compacting conversation",
			screen: "⣾ Compacting conversation…\n────────────────────────\n>\n────────────────────────\nesc to cancel",
		},
		{
			name:   "btw overlay already open",
			screen: " ┃ /btw which file?\n ┃ It is in server.go.\n ┃ esc to dismiss\n────────────────────────\n>\n────────────────────────",
		},
		{
			name:   "missing prompt box",
			screen: "Antigravity CLI\nStarting up...",
		},
		{
			name:   "unsent text in prompt",
			screen: "────────────────────────\n> fix the build\n────────────────────────\n? for shortcuts",
		},
		{
			name:   "multiline unsent draft in prompt",
			screen: "────────────────────────\n>\nsecond line\n────────────────────────\n? for shortcuts",
		},
	}
	for _, tc := range extraBlocked {
		if ok, reason := a.SideQuestionCanAsk(tc.screen, ""); ok || reason == "" {
			t.Errorf("%s: SideQuestionCanAsk = (%v, %q), want (false, non-empty reason)", tc.name, ok, reason)
		}
	}
}

func TestAgySideQuestionCommandAndParse(t *testing.T) {
	a := New()

	if got := a.SideQuestionCommand("  which package\nowns retry? "); got != "/btw which package owns retry?" {
		t.Fatalf("SideQuestionCommand = %q", got)
	}

	idle, err := os.ReadFile(filepath.Join("testdata", "screen_working.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if _, st := a.SideQuestionParse(string(idle)); st != agent.SideQuestionNone {
		t.Fatalf("working screen parsed as %v, want None", st)
	}
	if dismiss := a.SideQuestionDismiss(string(idle)); dismiss != nil {
		t.Fatalf("working screen dismiss = %q, want nil", dismiss)
	}

	// Unframed output or framed text missing an anchored close footer must
	// never parse as an overlay or emit Escape.
	for _, spoof := range []string{
		"side question: check retry\nThe answer is in retry.go\nesc to dismiss",
		" ┃ /btw which file?\n ┃ Still working without footer",
		" ┃ /btw which file?\n ┃ Old answer\n ┃ esc to dismiss\n● New tool output after overlay",
	} {
		if ans, st := a.SideQuestionParse(spoof); st != agent.SideQuestionNone || ans != "" {
			t.Fatalf("spoofed agy screen parsed as (%q, %v), want (\"\", None):\n%s", ans, st, spoof)
		}
		if dismiss := a.SideQuestionDismiss(spoof); dismiss != nil {
			t.Fatalf("spoofed agy screen returned dismiss keys %q, want nil:\n%s", dismiss, spoof)
		}
	}

	// The overlay as agy draws it: a last row of key hints once it has
	// answered, a spinner's while it answers, and a long answer cut short
	// until Tab unfolds it.
	box := "\n" + strings.Repeat("─", 40) + "\n>\n" + strings.Repeat("─", 40) + "\n? for shortcuts                auto · Gemini 4 Neon · high"
	short := " ┃ /btw 테스트\n ┃\n ┃   네, 사이드 질문이 동작합니다.\n ┃ Tab to expand · Enter/Esc to dismiss" + box
	if ans, st := a.SideQuestionParse(short); st != agent.SideQuestionDone || ans != "네, 사이드 질문이 동작합니다." {
		t.Fatalf("answered overlay parsed as (%q, %v), want the answer, Done", ans, st)
	}
	if keys := a.SideQuestionExpand(short); keys != nil {
		t.Fatalf("answered overlay expand = %q, want nil", keys)
	}
	if ok, reason := a.SideQuestionCanAsk(short, ""); ok || reason == "" {
		t.Fatalf("SideQuestionCanAsk over an open overlay = (%v, %q), want refused", ok, reason)
	}
	busy := " ┃ /btw which packages?\n ┃   ✓ run_command find internal/agent\n ┃   ✓ read_file\n ┃\n ┃ ⢿  Generating... (Enter/Esc to cancel)\n" + strings.Repeat("─", 40) + "\n>  ⣯\n" + strings.Repeat("─", 40) + "\n? for shortcuts"
	if _, st := a.SideQuestionParse(busy); st != agent.SideQuestionPending {
		t.Fatalf("answering overlay parsed as %v, want Pending", st)
	}
	if keys := a.SideQuestionDismiss(busy); string(keys) != "\x1b" {
		t.Fatalf("answering overlay dismiss = %q, want Escape", keys)
	}
	cut := " ┃ /btw which packages?\n ┃\n ┃   Called 12 tools (9 read_file, 3 run_command)\n ┃\n ┃   There are seven.\n ┃   • internal/agent: the drivers' interfaces\n ┃ ... (truncated) — Tab to expand · ←/→ to navigate · Enter/Esc to dismiss" + box
	if _, st := a.SideQuestionParse(cut); st != agent.SideQuestionPending {
		t.Fatalf("cut answer parsed as %v, want Pending until unfolded", st)
	}
	if keys := a.SideQuestionExpand(cut); string(keys) != "\t" {
		t.Fatalf("cut answer expand = %q, want Tab", keys)
	}
	// Unfolded, it is taller than the rows its last row is looked for in.
	var tall strings.Builder
	tall.WriteString(" ┃ /btw which packages?\n ┃\n ┃   Called 12 tools (9 read_file, 3 run_command)\n ┃\n ┃   There are seven.\n")
	for range 40 {
		tall.WriteString(" ┃   • one more line\n")
	}
	tall.WriteString(" ┃ Tab to collapse · ←/→ to navigate · Enter/Esc to dismiss" + box)
	ans, st := a.SideQuestionParse(tall.String())
	if st != agent.SideQuestionDone || !strings.HasPrefix(ans, "There are seven.\n• one more line") || strings.Count(ans, "one more line") != 40 {
		t.Fatalf("unfolded answer parsed as (%q, %v), want all of it, Done", ans, st)
	}
	if keys := a.SideQuestionExpand(tall.String()); keys != nil {
		t.Fatalf("unfolded answer expand = %q, want nil", keys)
	}

	// A status band under the prompt box does not hide the overlay above it.
	banded := " ┃ /btw which file owns retry?\n ┃ retry.go owns it.\n ┃ esc to dismiss\n──────────\n> \n──────────\n  ● Swarm(Improve fuzzing)  Done · 40 posts · alt+s board · alt+x dismiss\n──────────"
	if ans, st := a.SideQuestionParse(banded); st != agent.SideQuestionDone || ans != "retry.go owns it." {
		t.Fatalf("overlay over a status band parsed as (%q, %v), want the answer, Done", ans, st)
	}

	pending := ` ┃ /btw which file owns retry?
 ┃ ⣾ Generating...
 ┃ esc to dismiss`
	if _, st := a.SideQuestionParse(pending); st != agent.SideQuestionPending {
		t.Fatalf("pending parse = %v, want Pending", st)
	}
	if dismiss := a.SideQuestionDismiss(pending); string(dismiss) != "\x1b" {
		t.Fatalf("pending dismiss = %q, want ESC", dismiss)
	}

	done := ` ┃ /btw which file owns retry?
 ┃ Retry logic is in internal/daemon/codex_appserver.go.
 ┃ esc to dismiss
────────────────────────────────────────────────────────────────
>
────────────────────────────────────────────────────────────────
esc to cancel                                              auto`
	ans, st = a.SideQuestionParse(done)
	if st != agent.SideQuestionDone {
		t.Fatalf("done state = %v, want Done", st)
	}
	if ans != "Retry logic is in internal/daemon/codex_appserver.go." {
		t.Fatalf("done answer = %q", ans)
	}
	if dismiss := a.SideQuestionDismiss(done); string(dismiss) != "\x1b" {
		t.Fatalf("done dismiss = %q, want ESC", dismiss)
	}
}

// agy 1.5.20 closes its /btw overlay with "Tab to expand · Enter/Esc to
// dismiss", key hints before the dismiss one.
func TestAgySideQuestionParseKeyHintFooter(t *testing.T) {
	a := New()
	raw, err := os.ReadFile(filepath.Join("testdata", "screen_btw_tab_to_expand.txt"))
	if err != nil {
		t.Fatal(err)
	}
	screen := string(raw)
	if ans, st := a.SideQuestionParse(screen); st != agent.SideQuestionDone || ans != "READY" {
		t.Fatalf("parse = (%q, %v), want (\"READY\", Done)", ans, st)
	}
	if dismiss := a.SideQuestionDismiss(screen); string(dismiss) != "\x1b" {
		t.Fatalf("dismiss = %q, want ESC", dismiss)
	}
	if ok, reason := a.SideQuestionCanAsk(screen, ""); ok {
		t.Fatal("CanAsk accepted a screen with the overlay open")
	} else if !strings.Contains(reason, "overlay") {
		t.Fatalf("CanAsk reason = %q, want the open overlay", reason)
	}
	if r := screenRules.Detect(detect.Input{Screen: screen}); r.ID != "btw_overlay" {
		t.Fatalf("screen rule = %q, want btw_overlay", r.ID)
	}

	pending := " ┃ /btw which file owns retry?\n ┃ ⣾ Generating...\n ┃ Tab to expand · Enter/Esc to dismiss"
	if _, st := a.SideQuestionParse(pending); st != agent.SideQuestionPending {
		t.Fatalf("pending parse = %v, want Pending", st)
	}

	// Key hints that do not end in the dismiss one are no footer.
	for _, spoof := range []string{
		" ┃ /btw which file?\n ┃ retry.go\n ┃ Tab to expand · Enter to submit",
		" ┃ /btw which file?\n ┃ retry.go\n ┃ Esc to dismiss · Tab to expand",
		" ┃ /btw which file?\n ┃ retry.go\n ┃ see the docs · Esc to dismiss",
	} {
		if ans, st := a.SideQuestionParse(spoof); st != agent.SideQuestionNone || ans != "" {
			t.Fatalf("spoof parsed as (%q, %v), want (\"\", None):\n%s", ans, st, spoof)
		}
	}
}

// agy 1.5.20 collapses a long /btw answer, marked "(truncated)" in the
// footer, until Tab expands it: it is pending until then.
func TestAgySideQuestionLongAnswer(t *testing.T) {
	a := New()
	numbers := func(from, to int) string {
		var b strings.Builder
		for n := from; n <= to; n++ {
			fmt.Fprintf(&b, " ┃   %d\n", n)
		}
		return b.String()
	}
	want := func(to int) string {
		var out []string
		for n := 1; n <= to; n++ {
			out = append(out, fmt.Sprint(n))
		}
		return strings.Join(out, "\n")
	}
	rule := strings.Repeat("─", 120)
	tail := rule + "\n>\n" + rule + "\n? for shortcuts                                  auto · Gemini 4 Neon · xhigh"
	head := "  READY\n\n ┃ /btw List the numbers 1 to 15.\n ┃\n"

	collapsed := head + numbers(1, 12) + " ┃ ... (truncated) — Tab to expand · ←/→ to navigate · Enter/Esc to dismiss\n" + tail
	if ans, st := a.SideQuestionParse(collapsed); st != agent.SideQuestionPending || ans != want(12) {
		t.Fatalf("collapsed parse = (%q, %v), want 1 to 12, Pending", ans, st)
	}
	if more := a.SideQuestionExpand(collapsed); string(more) != "\t" {
		t.Fatalf("collapsed expand = %q, want Tab", more)
	}

	expanded := head + numbers(1, 15) + " ┃ Tab to collapse · ←/→ to navigate · Enter/Esc to dismiss\n" + tail
	if ans, st := a.SideQuestionParse(expanded); st != agent.SideQuestionDone || ans != want(15) {
		t.Fatalf("expanded parse = (%q, %v), want 1 to 15, Done", ans, st)
	}
	if more := a.SideQuestionExpand(expanded); more != nil {
		t.Fatalf("expanded expand = %q, want nil", more)
	}

	// A short answer offers Tab too, but shows all of it.
	raw, err := os.ReadFile(filepath.Join("testdata", "screen_btw_tab_to_expand.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if more := a.SideQuestionExpand(string(raw)); more != nil {
		t.Fatalf("short answer expand = %q, want nil", more)
	}
}

func TestAgyBtwOverlayDoesNotMaskDialogs(t *testing.T) {
	overlay := " ┃ /btw which file?\n ┃ retry.go\n ┃ esc to dismiss\n"

	perm := overlay + "Allow bash?\n  ↑/↓ Navigate · tab Amend · ctrl+g edit/expand command"
	if r := screenRules.Detect(detect.Input{Screen: perm}); r.State != detect.Blocked || r.ID != "permission_prompt" {
		t.Fatalf("permission_prompt masked by %+v", r)
	}

	question := overlay + "Which option?\n  ↑/↓ Navigate · enter Select · esc Skip"
	if r := screenRules.Detect(detect.Input{Screen: question}); r.State != detect.Blocked || r.ID != "question_prompt" {
		t.Fatalf("question_prompt masked by %+v", r)
	}

	trust := overlay + "Do you trust the contents of this project?\n> Yes, I trust this folder\n  ↑/↓ Navigate · enter Confirm"
	if r := screenRules.Detect(detect.Input{Screen: trust}); r.State != detect.Blocked || r.ID != "trust_prompt" {
		t.Fatalf("trust_prompt masked by %+v", r)
	}
}

func TestAgyOneShotRejectsNoTools(t *testing.T) {
	a := New()
	l := &agent.Launch{Command: []string{"agy"}}
	if _, err := a.PrepareOneShot(l, agent.OneShotRequest{Prompt: "hi", NoTools: true}, "", ""); !errors.Is(err, agent.ErrNoToolsUnsupported) {
		t.Fatalf("PrepareOneShot(NoTools) err = %v, want ErrNoToolsUnsupported", err)
	}
}
