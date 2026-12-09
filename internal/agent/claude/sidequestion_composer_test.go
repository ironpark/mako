package claude

import (
	"bytes"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/agent"
)

func TestClaudeInspectComposerAndClearKeys(t *testing.T) {
	a := New()
	rule := strings.Repeat("─", 50)

	t.Run("active nbsp prompt cursor at end", func(t *testing.T) {
		screen := strings.Join([]string{
			"✻ Pondering… (5s · esc to interrupt)",
			rule,
			"❯\u00a0/btw check status",
			rule,
			"  ? for shortcuts",
		}, "\n")
		st := a.InspectComposer(screen, "⠂ Fix", 19, 2, 80, 24)
		if !st.Active || st.Text != "/btw check status" || !st.CursorAtEnd {
			t.Fatalf("got %+v, want Active=true Text=/btw check status CursorAtEnd=true", st)
		}
	})

	t.Run("vim normal cursor on last char abstains", func(t *testing.T) {
		screen := strings.Join([]string{
			"⏺ Done.",
			rule,
			"❯\u00a0/btw check status",
			rule,
			"  ? for shortcuts",
		}, "\n")
		st := a.InspectComposer(screen, "✳ Fix", 18, 2, 80, 24)
		if !st.Active || st.Text != "/btw check status" || st.CursorAtEnd {
			t.Fatalf("got %+v, want CursorAtEnd=false", st)
		}
	})

	t.Run("vim normal badge below composer inactive", func(t *testing.T) {
		for _, footer := range []string{"  -- NORMAL --", "  [NORMAL]  ? for shortcuts", "  -- VISUAL --", "  NORMAL · ? for shortcuts"} {
			screen := strings.Join([]string{
				"⏺ Done.",
				rule,
				"❯\u00a0/btw check status",
				rule,
				footer,
			}, "\n")
			if st := a.InspectComposer(screen, "✳ Fix", 19, 2, 80, 24); st.Active {
				t.Errorf("footer %q: got Active=true (%+v), want Active=false", footer, st)
			}
		}
	})

	t.Run("question mentioning normal mode stays active", func(t *testing.T) {
		cmd := "/btw what is normal mode?"
		screen := strings.Join([]string{
			"⏺ Done.",
			rule,
			"❯\u00a0" + cmd,
			rule,
			"  ? for shortcuts",
		}, "\n")
		st := a.InspectComposer(screen, "✳ Fix", 2+len(cmd), 2, 80, 24)
		if !st.Active || st.Text != cmd || !st.CursorAtEnd {
			t.Fatalf("got %+v, want Active=true Text=%q CursorAtEnd=true", st, cmd)
		}
	})

	t.Run("exact case preserved", func(t *testing.T) {
		screen := strings.Join([]string{
			"⏺ Done.",
			rule,
			"❯\u00a0/btw Check status",
			rule,
			"  ? for shortcuts",
		}, "\n")
		st := a.InspectComposer(screen, "✳ Fix", 19, 2, 80, 24)
		if !st.Active || st.Text != "/btw Check status" || st.Text == "/btw check status" {
			t.Fatalf("got %+v, want exact case preserved", st)
		}
	})

	t.Run("scrollback old btw never matches active user draft", func(t *testing.T) {
		screen := strings.Join([]string{
			rule,
			"❯ /btw check status",
			rule,
			"⏺ Earlier answer.",
			rule,
			"❯\u00a0my unsent draft",
			rule,
			"  ? for shortcuts",
		}, "\n")
		st := a.InspectComposer(screen, "✳ Fix", 17, 5, 80, 24)
		if !st.Active || st.Text != "my unsent draft" || !st.CursorAtEnd {
			t.Fatalf("got %+v, want active draft", st)
		}
		// Cursor pointing into old scrollback box MUST be rejected.
		if old := a.InspectComposer(screen, "✳ Fix", 19, 1, 80, 24); old.Active {
			t.Fatalf("cursor in scrollback box returned Active=true: %+v", old)
		}
	})

	t.Run("multiline draft preserves blank lines and newlines", func(t *testing.T) {
		screen := strings.Join([]string{
			"⏺ Done.",
			rule,
			"❯\u00a0/btw check status",
			"",
			"  second paragraph",
			rule,
			"  ? for shortcuts",
		}, "\n")
		st := a.InspectComposer(screen, "✳ Fix", 18, 4, 80, 24)
		if !st.Active || !strings.Contains(st.Text, "\n") || st.Text == "/btw check status" {
			t.Fatalf("multiline draft misread as %+v", st)
		}
	})

	t.Run("soft wrapped single line reconstructed", func(t *testing.T) {
		screen := strings.Join([]string{
			"⏺ Done.",
			strings.Repeat("─", 40),
			"❯\u00a0/btw how does the retry backoff work",
			"  in daemon side questions?",
			strings.Repeat("─", 40),
			"  ? for shortcuts",
		}, "\n")
		st := a.InspectComposer(screen, "✳ Fix", 27, 3, 40, 24)
		want := "/btw how does the retry backoff work in daemon side questions?"
		if !st.Active || st.Text != want || !st.CursorAtEnd {
			t.Fatalf("got %+v, want Active=true Text=%q CursorAtEnd=true", st, want)
		}
	})

	t.Run("slash menu below composer inactive", func(t *testing.T) {
		screen := strings.Join([]string{
			"⏺ Done.",
			rule,
			"❯\u00a0/btw check status",
			rule,
			"  /btw       Ask a quick side question",
		}, "\n")
		if st := a.InspectComposer(screen, "✳ Fix", 19, 2, 80, 24); st.Active {
			t.Fatalf("slash menu below composer returned Active=true: %+v", st)
		}
	})

	t.Run("compacting outside blocks while compacting inside allowed", func(t *testing.T) {
		cmd := "/btw What does compacting mean?"
		okScreen := strings.Join([]string{
			"✻ Pondering… (5s · esc to interrupt)",
			rule,
			"❯\u00a0" + cmd,
			rule,
			"  ? for shortcuts",
		}, "\n")
		st := a.InspectComposer(okScreen, "⠂ Fix", 2+len(cmd), 2, 80, 24)
		if !st.Active || st.Text != cmd || !st.CursorAtEnd {
			t.Fatalf("compacting inside composer rejected: %+v", st)
		}
		badScreen := strings.Join([]string{
			"✻ Compacting conversation…",
			rule,
			"❯\u00a0" + cmd,
			rule,
			"  ? for shortcuts",
		}, "\n")
		if st := a.InspectComposer(badScreen, "⠂ Fix", 2+len(cmd), 2, 80, 24); st.Active {
			t.Fatalf("external compacting allowed: %+v", st)
		}
	})

	t.Run("empty nbsp prompt", func(t *testing.T) {
		screen := strings.Join([]string{
			"⏺ Done.",
			rule,
			"❯\u00a0",
			rule,
			"  ? for shortcuts",
		}, "\n")
		st := a.InspectComposer(screen, "✳ Fix", 2, 2, 80, 24)
		if !st.Active || st.Text != "" || !st.CursorAtEnd {
			t.Fatalf("empty prompt = %+v, want Active=true Text=\"\" CursorAtEnd=true", st)
		}
	})

	t.Run("clear keys use Ctrl+U and forbid dangerous keys", func(t *testing.T) {
		legacy := a.ClearComposerKeys("/btw check status", func(names []string) []byte {
			if len(names) == 1 && names[0] == "Ctrl+U" {
				return []byte{0x15}
			}
			return nil
		})
		if !bytes.Equal(legacy, []byte{0x15}) || agent.ContainsForbiddenClearKey(legacy) {
			t.Fatalf("legacy ClearComposerKeys = %x", legacy)
		}
		kitty := a.ClearComposerKeys("/btw check status", func(names []string) []byte {
			if len(names) == 1 && names[0] == "Ctrl+U" {
				return []byte("\x1b[117;5u")
			}
			return nil
		})
		if string(kitty) != "\x1b[117;5u" || agent.ContainsForbiddenClearKey(kitty) {
			t.Fatalf("kitty ClearComposerKeys = %q", kitty)
		}
		if got := a.ClearComposerKeys("/btw line1\nline2", func([]string) []byte { return []byte{0x15} }); got != nil {
			t.Fatalf("multiline ClearComposerKeys = %x, want nil", got)
		}
		if got := a.ClearComposerKeys("", func([]string) []byte { return []byte{0x15} }); got != nil {
			t.Fatalf("empty ClearComposerKeys = %x, want nil", got)
		}
	})
}

func FuzzComposerInspect(f *testing.F) {
	rule := strings.Repeat("─", 40)
	f.Add("⏺ Done.\n"+rule+"\n❯\u00a0/btw check\n"+rule+"\n  ? for shortcuts", "✳ Fix", 12, 2, 80, 24)
	f.Add("❯ /btw old\n"+rule+"\n❯\u00a0user draft\n"+rule+"\n  -- NORMAL --", "", 12, 2, 80, 24)
	f.Add(rule+"\n❯ /btw a\n\nb\n"+rule+"\n  Esc to cancel", "", 3, 3, 40, 10)
	f.Add("Do you want to proceed?\n❯ 1. Yes\n  2. No\nEsc to cancel", "", 8, 1, 80, 24)
	f.Add(rule+"\n❯\u00a0/btw 👨‍👩‍👧‍👦 안녕\n"+rule+"\n  ? for shortcuts", "", 16, 1, 80, 24)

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

		// Synthesized Vim Normal footer below composer MUST be inactive.
		safeBody := strings.ReplaceAll(strings.ReplaceAll(screen, "\r", ""), "\n", " ")
		if len(safeBody) > 40 {
			safeBody = safeBody[:40]
		}
		vimScreen := strings.Join([]string{
			"⏺ Done.",
			rule,
			"❯\u00a0" + safeBody,
			rule,
			"  -- NORMAL --",
		}, "\n")
		if vst := a.InspectComposer(vimScreen, title, 2+agent.TerminalDisplayWidth(safeBody), 2, 80, 24); vst.Active {
			t.Fatalf("Vim Normal screen returned Active=true: %+v", vst)
		}

		// Scrollback old /btw above active draft MUST NEVER match old /btw.
		scrollScreen := strings.Join([]string{
			rule,
			"❯ /btw old scrollback cmd",
			rule,
			"⏺ Done.",
			rule,
			"❯\u00a0draft " + safeBody,
			rule,
			"  ? for shortcuts",
		}, "\n")
		if sst := a.InspectComposer(scrollScreen, "", 8, 5, 120, 24); sst.Active && sst.Text == "/btw old scrollback cmd" {
			t.Fatalf("scrollback old /btw leaked into active composer: %+v", sst)
		}

		// ClearComposerKeys must never emit forbidden keys.
		for _, enc := range []func([]string) []byte{
			func([]string) []byte { return []byte{0x15} },
			func([]string) []byte { return []byte("\x1b[117;5u") },
			func([]string) []byte { return []byte("\x1b[27;5;117~") },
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
