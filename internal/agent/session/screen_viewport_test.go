//go:build unix

package session

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/gostty"

	"github.com/ironpark/mako/internal/agent/claude"
	"github.com/ironpark/mako/internal/agent/codex"
	"github.com/ironpark/mako/internal/agent/detect"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// The screen's watch reads what the agent shows now: a dialog it shows
// keeps it waiting, and one it answered, scrolled up out of the rows on
// screen, is history and no longer does.
func TestAnAnsweredDialogScrolledUpDoesNotWait(t *testing.T) {
	t.Parallel()
	const cols, rows = 80, 24
	for _, c := range []struct {
		name   string
		agent  string
		rules  *detect.Rules
		dialog string
		rule   string
		title  string // a title the dialog's rule does not outweigh
	}{
		{
			name:  "codex trusting its folder",
			agent: "codex",
			rules: codex.New().ScreenRules(),
			dialog: "> You are in /tmp/project\r\n\r\n" +
				"  Do you trust the contents of this directory?\r\n\r\n" +
				"› 1. Yes, continue\r\n  2. No, quit\r\n",
			rule:  "trust_directory",
			title: "project",
		},
		{
			name:  "claude asking to run a command",
			agent: "claude",
			rules: claude.New().ScreenRules(),
			dialog: "⏺ Bash(go test ./...)\r\n" +
				"────────────────────────────────────────────────\r\n" +
				" Bash command\r\n\r\n   go test ./...\r\n\r\n" +
				" Do you want to proceed?\r\n" +
				" ❯ 1. Yes\r\n   2. Yes, and don't ask again for go test commands\r\n" +
				"   3. No, and tell Claude what to do differently (esc)\r\n\r\n" +
				" Esc to cancel · Tab to amend · ctrl+e to explain\r\n",
			rule:  "bash_permission",
			title: "✳ Fix the build",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			term, err := gostty.New(cols, rows)
			if err != nil {
				t.Fatal(err)
			}
			defer term.Close()
			now := time.Now()
			s := &Session{
				spec:    Spec{Agent: c.agent, Cols: cols, Rows: rows},
				state:   protocol.StateRunning,
				started: now.Add(-time.Minute),
				term:    term,
				title:   c.title,
				screen:  &screenWatch{rules: c.rules},
			}
			show := func(text string) {
				if _, err := term.Write([]byte(text)); err != nil {
					t.Fatal(err)
				}
				s.outputs.Add(1)
			}

			show(c.dialog)
			s.scanScreen(now)
			if got := s.screen.state; got != detect.Blocked {
				t.Fatalf("the dialog on screen reads %s, want %s", got, detect.Blocked)
			}
			if got := statusOf(s); got != protocol.AgentWaiting {
				t.Fatalf("the dialog on screen leaves the agent %q, want %q", got, protocol.AgentWaiting)
			}

			// Answered, the dialog scrolls up under the agent's work.
			var work strings.Builder
			for i := range 2 * rows {
				fmt.Fprintf(&work, "  line %d of the agent's work\r\n", i)
			}
			show(work.String())
			// The whole buffer still holds the dialog: only the rows on
			// screen are what the agent shows.
			if r := c.rules.Detect(detect.Input{Screen: fullPlain(t, term), Title: c.title}); r.ID != c.rule {
				t.Fatalf("the scrollback reads %q, want the answered dialog %q there", r.ID, c.rule)
			}
			s.scanScreen(now.Add(screenTick))
			if got := s.screen.state; got == detect.Blocked {
				t.Fatalf("a dialog scrolled up reads %s", got)
			}
			if got := statusOf(s); got == protocol.AgentWaiting {
				t.Fatalf("a dialog scrolled up leaves the agent %q", got)
			}
			if screen, _, ok := s.ScreenState(); !ok || strings.Contains(screen, "line 0 ") {
				t.Fatalf("ScreenState holds rows scrolled up: %q", screen)
			}
		})
	}
}

func fullPlain(t *testing.T, term *gostty.Session) string {
	t.Helper()
	text, err := term.FormatString(gostty.FormatOptions{Format: gostty.FormatterFormatPlain})
	if err != nil {
		t.Fatal(err)
	}
	return text
}
