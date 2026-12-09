package codex

import (
	"bytes"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/agent"
)

func TestCodexInspectComposerAndClearKeys(t *testing.T) {
	a := New()

	t.Run("active prompt cursor at end", func(t *testing.T) {
		screen := strings.Join([]string{
			"• Working (3s • esc to interrupt)",
			"",
			"› /side check status",
			"",
			"  100% context left",
		}, "\n")
		st := a.InspectComposer(screen, "⠙ mako", 20, 2, 80, 24)
		if !st.Active || st.Text != "/side check status" || !st.CursorAtEnd {
			t.Fatalf("got %+v, want Active=true Text=/side check status CursorAtEnd=true", st)
		}
	})

	t.Run("empty placeholder prompt", func(t *testing.T) {
		screen := strings.Join([]string{
			"• Done.",
			"",
			"› Ask Codex to do anything",
			"",
			"  100% context left",
		}, "\n")
		st := a.InspectComposer(screen, "mako", 2, 2, 80, 24)
		if !st.Active || st.Text != "" || !st.CursorAtEnd {
			t.Fatalf("placeholder = %+v, want Active=true Text=\"\" CursorAtEnd=true", st)
		}
	})

	t.Run("vim normal cursor on last cell abstains", func(t *testing.T) {
		screen := "• Done.\n\n› /side check status\n\n  100% context left"
		st := a.InspectComposer(screen, "mako", 19, 2, 80, 24)
		if !st.Active || st.Text != "/side check status" || st.CursorAtEnd {
			t.Fatalf("got %+v, want CursorAtEnd=false", st)
		}
	})

	t.Run("vim normal footer inactive", func(t *testing.T) {
		screen := "• Done.\n\n› /side check status\n\n  -- NORMAL --  100% context left"
		if st := a.InspectComposer(screen, "mako", 20, 2, 80, 24); st.Active {
			t.Fatalf("Vim Normal footer returned Active=true: %+v", st)
		}
	})

	t.Run("scrollback old side command never matches active draft", func(t *testing.T) {
		screen := strings.Join([]string{
			"› /side check status",
			"• Old answer",
			"",
			"› my unsent draft",
			"",
			"  100% context left",
		}, "\n")
		st := a.InspectComposer(screen, "mako", 17, 3, 80, 24)
		if !st.Active || st.Text != "my unsent draft" || !st.CursorAtEnd {
			t.Fatalf("got %+v, want active draft", st)
		}
		if old := a.InspectComposer(screen, "mako", 20, 0, 80, 24); old.Active {
			t.Fatalf("scrollback row returned Active=true: %+v", old)
		}
	})

	t.Run("multiline draft with blank line preserved", func(t *testing.T) {
		screen := strings.Join([]string{
			"• Done.",
			"",
			"› /side check status",
			"",
			"second paragraph",
			"",
			"  100% context left",
		}, "\n")
		st := a.InspectComposer(screen, "mako", 16, 4, 80, 24)
		if !st.Active || !strings.Contains(st.Text, "\n") || st.Text == "/side check status" {
			t.Fatalf("multiline misread as %+v", st)
		}
	})

	t.Run("dialog and slash popup rejected", func(t *testing.T) {
		dialog := "› /side check status\nWhich file?\nEnter to submit answer"
		if st := a.InspectComposer(dialog, "mako", 20, 0, 80, 24); st.Active {
			t.Fatalf("dialog returned Active=true: %+v", st)
		}
		slash := "› /side\n  /side   Ask a side question\n  /diff   Show diff"
		if st := a.InspectComposer(slash, "mako", 7, 0, 80, 24); st.Active {
			t.Fatalf("slash popup returned Active=true: %+v", st)
		}
	})

	t.Run("soft wrapped single line reconstructed", func(t *testing.T) {
		screen := strings.Join([]string{
			"• Done.",
			"› /side how does the retry backoff work",
			"  in daemon side questions?",
			"  100% context left",
		}, "\n")
		st := a.InspectComposer(screen, "mako", 27, 2, 40, 24)
		want := "/side how does the retry backoff work in daemon side questions?"
		if !st.Active || st.Text != want || !st.CursorAtEnd {
			t.Fatalf("got %+v, want Active=true Text=%q CursorAtEnd=true", st, want)
		}
	})

	t.Run("clear keys kitty and legacy", func(t *testing.T) {
		kitty := a.ClearComposerKeys("/side check status", func(names []string) []byte {
			if len(names) == 1 && names[0] == "Ctrl+U" {
				return []byte("\x1b[117;5u")
			}
			return nil
		})
		if string(kitty) != "\x1b[117;5u" || agent.ContainsForbiddenClearKey(kitty) {
			t.Fatalf("kitty ClearComposerKeys = %q", kitty)
		}
		legacy := a.ClearComposerKeys("/side check status", func([]string) []byte { return []byte{0x15} })
		if !bytes.Equal(legacy, []byte{0x15}) {
			t.Fatalf("legacy ClearComposerKeys = %x", legacy)
		}
	})
}

func FuzzComposerInspect(f *testing.F) {
	f.Add("• Done.\n\n› /side check\n\n  100% context left", "mako", 13, 2, 80, 24)
	f.Add("› /side old\n• Reply\n›\u00a0draft\n  -- NORMAL --", "", 7, 2, 80, 24)
	f.Add("› /side a\n\nb\n  100% context left", "", 1, 2, 40, 10)
	f.Add("Allow command?\n  go test\n  Press enter to confirm or esc to cancel", "Action Required", 4, 0, 80, 24)

	a := New()
	f.Fuzz(func(t *testing.T, screen, title string, cursorX, cursorY, cols, rows int) {
		st := a.InspectComposer(screen, title, cursorX, cursorY, cols, rows)
		if cols <= 0 || rows <= 0 || cursorX < 0 || cursorX > cols || cursorY < 0 || cursorY >= rows {
			if st.Active {
				t.Fatalf("invalid geometry (%d,%d,%d,%d) returned Active=true", cursorX, cursorY, cols, rows)
			}
		}
		if st.Active {
			lines := strings.Split(screen, "\n")
			if cursorY >= len(lines) {
				t.Fatalf("Active=true with cursorY=%d >= len(lines)=%d", cursorY, len(lines))
			}
		}

		safeBody := strings.ReplaceAll(strings.ReplaceAll(screen, "\r", ""), "\n", " ")
		if len(safeBody) > 40 {
			safeBody = safeBody[:40]
		}
		vimScreen := "• Done.\n\n› " + safeBody + "\n\n  [NORMAL]  100% context left"
		if vst := a.InspectComposer(vimScreen, "mako", 2+agent.TerminalDisplayWidth(safeBody), 2, 80, 24); vst.Active {
			t.Fatalf("Vim Normal screen returned Active=true: %+v", vst)
		}

		scrollScreen := "› /side old scrollback cmd\n• Old answer\n\n› draft " + safeBody + "\n\n  100% context left"
		if sst := a.InspectComposer(scrollScreen, "mako", 8, 3, 120, 24); sst.Active && sst.Text == "/side old scrollback cmd" {
			t.Fatalf("scrollback old /side leaked into active composer: %+v", sst)
		}

		for _, enc := range []func([]string) []byte{
			func([]string) []byte { return []byte{0x15} },
			func([]string) []byte { return []byte("\x1b[117;5u") },
		} {
			keys := a.ClearComposerKeys(st.Text, enc)
			if agent.ContainsForbiddenClearKey(keys) {
				t.Fatalf("ClearComposerKeys emitted forbidden key %x for %q", keys, st.Text)
			}
			if (st.Text == "" || strings.ContainsAny(st.Text, "\r\n")) && len(keys) > 0 {
				t.Fatalf("ClearComposerKeys emitted %x for empty/multiline %q", keys, st.Text)
			}
		}
	})
}
