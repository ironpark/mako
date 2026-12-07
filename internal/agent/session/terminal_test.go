//go:build unix

package session

import (
	"strings"
	"testing"
	"time"

	"github.com/ironpark/mako/internal/wire/protocol"
)

type procBackend struct {
	name string
	spec func(t *testing.T, base Spec) Spec
}

func procBackends() []procBackend {
	return []procBackend{
		{
			name: "directProc",
			spec: func(_ *testing.T, base Spec) Spec { return base },
		},
		{
			name: "coreProc",
			spec: func(t *testing.T, base Spec) Spec {
				sp, _ := newTestCoreSpawner(t, nil)
				base.Spawner = sp
				return base
			},
		},
	}
}

// replies starts a program that waits for a byte, then runs prompt and
// prints what the terminal answers it, ESC shown as E. ready runs once the
// program waits.
func replies(t *testing.T, backend procBackend, prompt string, ready func(s *Session)) string {
	t.Helper()
	script := `stty raw -echo; printf R; head -c1 >/dev/null; stty min 0 time 10; printf 'Q'; ` + prompt + `; cat | tr '\033' E; printf DONE; sleep 5`
	s, err := Start(backend.spec(t, Spec{ID: "replies", Command: []string{"/bin/sh", "-c", script}, Cols: 80, Rows: 24}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	screen := func() string {
		snap, _ := s.Snapshot(false)
		return snap.GetText()
	}
	waitFor(t, func() bool { return strings.Contains(screen(), "R") })
	ready(s)
	if _, err := s.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return strings.Contains(screen(), "DONE") })
	text := screen()
	return text[strings.Index(text, "Q")+1 : strings.Index(text, "DONE")]
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A program that asked for in-band size reports is told of a resize.
func TestAResizeIsReportedInBand(t *testing.T) {
	for _, b := range procBackends() {
		t.Run(b.name, func(t *testing.T) {
			got := replies(t, b, `printf '\033[?2048h'; sleep 0.3`, func(s *Session) {
				go func() {
					time.Sleep(100 * time.Millisecond)
					if err := s.ResizeCells(100, 30, 8, 16); err != nil {
						t.Error(err)
					}
				}()
			})
			if want := "E[48;30;100;480;800t"; !strings.Contains(got, want) {
				t.Fatalf("report = %q, want %q", got, want)
			}
		})
	}
}

// The terminal answers with the front-end's colours, and says it is dark
// when the front-end is.
func TestTheTerminalAnswersWithTheFrontEndsColours(t *testing.T) {
	for _, b := range procBackends() {
		t.Run(b.name, func(t *testing.T) {
			got := replies(t, b, `printf '\033]11;?\033\\\033]10;?\033\\\033[?996n'`, func(s *Session) {
				s.SetColors(&protocol.TerminalColors{Foreground: 0xfafafa, Background: 0x181b1a, Dark: true})
			})
			for _, want := range []string{"E]11;rgb:1818/1b1b/1a1a", "E]10;rgb:fafa/fafa/fafa", "E[?997;1n"} {
				if !strings.Contains(got, want) {
					t.Errorf("replies %q lack %q", got, want)
				}
			}
		})
	}
}

// Bells and the program's own notifications are counted for front-ends.
func TestBellsAndNotificationsReachTheInfo(t *testing.T) {
	for _, b := range procBackends() {
		t.Run(b.name, func(t *testing.T) {
			s, err := Start(b.spec(t, Spec{ID: "bell", Command: []string{"/bin/sh", "-c", `printf '\a\a\033]9;hello\a\033]777;notify;Built;all done\033\\'`}, Cols: 40, Rows: 5}))
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			select {
			case <-s.Done():
			case <-time.After(5 * time.Second):
				t.Fatal("timeout")
			}
			info := s.Info()
			if info.GetBells() != 2 {
				t.Errorf("bells = %d, want 2", info.GetBells())
			}
			if n := info.GetNotice(); n.GetTitle() != "Built" || n.GetBody() != "all done" || n.GetSeq() != 2 {
				t.Errorf("notice = %v", n)
			}
		})
	}
}

// A program that asks the terminal things and never reads the answers
// fills its input, and the answers then wait without holding the session.
func TestUnreadRepliesDoNotHoldTheSession(t *testing.T) {
	for _, b := range procBackends() {
		t.Run(b.name, func(t *testing.T) {
			script := `stty raw -echo; while :; do printf '\033[c\033[6n\033[c\033[6n\033[c\033[6n\033[c\033[6n'; done`
			s, err := Start(b.spec(t, Spec{ID: "unread", Command: []string{"/bin/sh", "-c", script}}))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { s.Close() })
			time.Sleep(time.Second) // long enough to fill the PTY's input
			got := make(chan struct{})
			go func() {
				for range 10 {
					s.Info()
					time.Sleep(50 * time.Millisecond)
				}
				close(got)
			}()
			select {
			case <-got:
			case <-time.After(5 * time.Second):
				t.Fatal("Info blocked behind the program's unread input")
			}
		})
	}
}

// PlainTextUnwrapped is the whole buffer, scrollback and all, with
// soft-wrapped rows joined back into logical lines, while the agent runs
// and once it exited; the screen it shows is only the rows on screen.
func TestPlainTextUnwrappedKeepsTheScrollback(t *testing.T) {
	for _, b := range procBackends() {
		t.Run(b.name, func(t *testing.T) {
			long := strings.Repeat("abcdefghij", 6) // 60 cols on a 40-col terminal
			s, err := Start(b.spec(t, Spec{
				ID: "unwrap",
				Command: []string{"/bin/sh", "-c",
					`i=0; while [ $i -lt 30 ]; do echo "scrolled $i"; i=$((i+1)); done; printf '%s\n' "` + long + `"; read _`},
				Cols: 40,
				Rows: 6,
			}))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close() })
			whole := func(when string) {
				t.Helper()
				text, err := s.PlainTextUnwrapped()
				if err != nil {
					t.Fatalf("%s: %v", when, err)
				}
				if !strings.Contains(text, "scrolled 0\n") || !strings.Contains(text, long) {
					t.Fatalf("%s: PlainTextUnwrapped lost the scrollback or a joined row:\n%q", when, text)
				}
				snap, err := s.Snapshot(false)
				if err != nil || !strings.Contains(snap.GetText(), "scrolled 0\n") {
					t.Fatalf("%s: the plain snapshot lost the scrollback: %v\n%q", when, err, snap.GetText())
				}
			}

			waitFor(t, func() bool {
				text, err := s.PlainTextUnwrapped()
				return err == nil && strings.Contains(text, long)
			})
			whole("running")
			screen, _, ok := s.ScreenState()
			if !ok || strings.Contains(screen, "scrolled 0\n") || !strings.Contains(screen, "scrolled 29") {
				t.Fatalf("ScreenState is not the rows on screen:\n%q", screen)
			}

			if _, err := s.Write([]byte("\n")); err != nil {
				t.Fatal(err)
			}
			select {
			case <-s.Done():
			case <-time.After(5 * time.Second):
				t.Fatal("the program did not exit")
			}
			whole("exited")
			if _, _, ok := s.ScreenState(); ok {
				t.Fatal("an exited session has a screen state")
			}
		})
	}
}

// StyledScreen formats the rows on screen and none of the scrollback above
// them, keeping their styles and joining a soft-wrapped row back up.
func TestStyledScreenIsTheRowsOnScreen(t *testing.T) {
	for _, b := range procBackends() {
		t.Run(b.name, func(t *testing.T) {
			long := strings.Repeat("abcdefghij", 6) // 60 cols on a 40-col terminal
			s, err := Start(b.spec(t, Spec{
				ID: "styled-screen",
				Command: []string{"/bin/sh", "-c",
					`i=0; while [ $i -lt 30 ]; do echo "scrolled $i"; i=$((i+1)); done; printf '\033[2m%s\033[0m\n' "` + long + `"; sleep 5`},
				Cols: 40,
				Rows: 6,
			}))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close() })
			var screen string
			waitFor(t, func() bool {
				var err error
				screen, err = s.StyledScreen()
				return err == nil && strings.Contains(screen, long)
			})
			if strings.Contains(screen, "scrolled 0") || strings.Contains(screen, "scrolled 20") {
				t.Fatalf("StyledScreen holds the scrollback:\n%q", screen)
			}
			if !strings.Contains(screen, "scrolled 29") {
				t.Fatalf("StyledScreen lost a row on screen:\n%q", screen)
			}
			if !strings.Contains(screen, "\x1b[2m") {
				t.Fatalf("StyledScreen dropped the dim style:\n%q", screen)
			}
		})
	}
}
