package agy

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ironpark/mako/internal/agent"
)

func TestAgyInspectComposerAndClearKeys(t *testing.T) {
	a := New()
	rule := strings.Repeat("─", 50)

	t.Run("active composer with swarm status band below", func(t *testing.T) {
		screen := strings.Join([]string{
			"  • Done.",
			rule,
			"> /btw check status",
			rule,
			"  ● Swarm(Improve fuzzing)  Done · 40 posts · alt+s board · alt+x dismiss",
			rule,
		}, "\n")
		st := a.InspectComposer(screen, "", 19, 2, 100, 24)
		if !st.Active || st.Text != "/btw check status" || !st.CursorAtEnd {
			t.Fatalf("got %+v, want Active=true Text=/btw check status CursorAtEnd=true", st)
		}
	})

	t.Run("empty mode hint placeholder from testdata", func(t *testing.T) {
		raw, err := os.ReadFile(filepath.Join("testdata", "screen_swarm_band.txt"))
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(string(raw), "\n")
		promptY := -1
		for i, line := range lines {
			if strings.HasPrefix(line, "> Auto mode:") {
				promptY = i
				break
			}
		}
		if promptY < 0 {
			t.Fatal("could not locate prompt line in screen_swarm_band.txt")
		}
		st := a.InspectComposer(string(raw), "", 2, promptY, 120, 40)
		if !st.Active || st.Text != "" || !st.CursorAtEnd {
			t.Fatalf("screen_swarm_band.txt = %+v, want empty active composer", st)
		}
	})

	t.Run("slash menu testdata rejected", func(t *testing.T) {
		raw, err := os.ReadFile(filepath.Join("testdata", "screen_slash_menu.txt"))
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(string(raw), "\n")
		promptY := -1
		for i, line := range lines {
			if strings.TrimSpace(line) == "> /" {
				promptY = i
				break
			}
		}
		if promptY < 0 {
			t.Fatal("could not locate > / in screen_slash_menu.txt")
		}
		if st := a.InspectComposer(string(raw), "", 3, promptY, 130, 50); st.Active {
			t.Fatalf("screen_slash_menu.txt returned Active=true: %+v", st)
		}
	})

	t.Run("vim normal mode badge and cursor geometry rejected", func(t *testing.T) {
		// Indicator in footer: Active == false.
		vimBadge := strings.Join([]string{
			rule,
			"> /btw check status",
			rule,
			"-- NORMAL -- · ? for shortcuts       auto · Gemini 4 Neon · high",
		}, "\n")
		if st := a.InspectComposer(vimBadge, "", 19, 1, 100, 24); st.Active {
			t.Fatalf("Vim NORMAL badge returned Active=true: %+v", st)
		}
		// Normal-mode cursor ON last cell ('s' at col 18 instead of 19): CursorAtEnd == false.
		normalGeom := strings.Join([]string{
			rule,
			"> /btw check status",
			rule,
			"? for shortcuts       auto · Gemini 4 Neon · high",
		}, "\n")
		st := a.InspectComposer(normalGeom, "", 18, 1, 100, 24)
		if !st.Active || st.Text != "/btw check status" || st.CursorAtEnd {
			t.Fatalf("Normal-mode cursor geometry = %+v, want CursorAtEnd=false", st)
		}
	})

	t.Run("scrollback old prompt never matches active composer", func(t *testing.T) {
		screen := strings.Join([]string{
			rule,
			"> /btw check status",
			rule,
			"● Old output",
			rule,
			">\u00a0user draft",
			rule,
			"? for shortcuts",
		}, "\n")
		st := a.InspectComposer(screen, "", 12, 5, 100, 24)
		if !st.Active || st.Text != "user draft" || !st.CursorAtEnd {
			t.Fatalf("got %+v, want user draft", st)
		}
		if old := a.InspectComposer(screen, "", 19, 1, 100, 24); old.Active {
			t.Fatalf("scrollback box returned Active=true: %+v", old)
		}
	})

	t.Run("multiline draft and case sensitivity", func(t *testing.T) {
		screen := strings.Join([]string{
			rule,
			"> /btw Check status",
			"",
			"second line",
			rule,
			"? for shortcuts",
		}, "\n")
		st := a.InspectComposer(screen, "", 11, 3, 100, 24)
		if !st.Active || !strings.Contains(st.Text, "Check") || !strings.Contains(st.Text, "\n") {
			t.Fatalf("multiline/case misread: %+v", st)
		}
	})

	t.Run("clear keys never return Ctrl+E Esc Ctrl+C Ctrl+Z", func(t *testing.T) {
		legacy := a.ClearComposerKeys("/btw check status", func(names []string) []byte {
			if len(names) == 1 && names[0] == "Ctrl+U" {
				return []byte{0x15}
			}
			return nil
		})
		if !bytes.Equal(legacy, []byte{0x15}) || agent.ContainsForbiddenClearKey(legacy) {
			t.Fatalf("ClearComposerKeys = %x", legacy)
		}
	})
}

func FuzzComposerInspect(f *testing.F) {
	rule := strings.Repeat("─", 40)
	f.Add(rule+"\n> /btw check\n"+rule+"\n? for shortcuts", "", 12, 1, 80, 24)
	f.Add(rule+"\n>\u00a0/btw check\n"+rule+"\n-- NORMAL --", "", 12, 1, 80, 24)
	f.Add(rule+"\n> /btw a\n\nb\n"+rule+"\n  ● Swarm(x) Done\n"+rule, "", 1, 3, 80, 24)
	f.Add(rule+"\n> /\n"+rule+"\n> /btw Ask side\n  ↑/↓ Navigate · enter Select · tab Complete", "", 3, 1, 80, 24)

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
		vimScreen := strings.Join([]string{
			rule,
			"> " + safeBody,
			rule,
			"-- NORMAL --  ? for shortcuts",
		}, "\n")
		if vst := a.InspectComposer(vimScreen, title, 2+agent.TerminalDisplayWidth(safeBody), 1, 80, 24); vst.Active {
			t.Fatalf("Vim Normal screen returned Active=true: %+v", vst)
		}

		scrollScreen := strings.Join([]string{
			rule,
			"> /btw old scrollback cmd",
			rule,
			"● Output",
			rule,
			"> draft " + safeBody,
			rule,
			"? for shortcuts",
		}, "\n")
		if sst := a.InspectComposer(scrollScreen, "", 8, 5, 120, 24); sst.Active && sst.Text == "/btw old scrollback cmd" {
			t.Fatalf("scrollback old /btw leaked into active composer: %+v", sst)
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
