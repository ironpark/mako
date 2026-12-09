package agent

import (
	"bytes"
	"testing"
)

func TestContainsForbiddenClearKey(t *testing.T) {
	forbidden := []struct {
		name string
		keys []byte
	}{
		{"bare_esc", []byte{0x1b}},
		{"alt_key", []byte("\x1bu")},
		{"ctrl_c_legacy", []byte{0x03}},
		{"ctrl_e_legacy", []byte{0x05}},
		{"ctrl_z_legacy", []byte{0x1a}},
		{"kitty_esc", []byte("\x1b[27u")},
		{"kitty_esc_mod", []byte("\x1b[27;1u")},
		{"kitty_ctrl_c", []byte("\x1b[99;5u")},
		{"kitty_ctrl_e", []byte("\x1b[101;5u")},
		{"kitty_ctrl_z", []byte("\x1b[122;5u")},
		{"mok2_ctrl_c", []byte("\x1b[27;5;99~")},
		{"mok2_ctrl_e", []byte("\x1b[27;5;101~")},
		{"mok2_ctrl_z", []byte("\x1b[27;5;122~")},
		{"ctrl_e_then_ctrl_u", []byte{0x05, 0x15}},
		{"incomplete_csi", []byte("\x1b[117")},
	}
	for _, tc := range forbidden {
		if !ContainsForbiddenClearKey(tc.keys) {
			t.Errorf("%s (%q): ContainsForbiddenClearKey = false, want true", tc.name, tc.keys)
		}
	}

	allowed := []struct {
		name string
		keys []byte
	}{
		{"ctrl_u_legacy", []byte{0x15}},
		{"kitty_ctrl_u", []byte("\x1b[117;5u")},
		{"mok2_ctrl_u", []byte("\x1b[27;5;117~")},
		{"backspace_legacy", []byte{0x7f}},
		{"kitty_backspace", []byte("\x1b[127u")},
	}
	for _, tc := range allowed {
		if ContainsForbiddenClearKey(tc.keys) {
			t.Errorf("%s (%q): ContainsForbiddenClearKey = true, want false", tc.name, tc.keys)
		}
	}
}

func TestClearSingleLineComposerKeys(t *testing.T) {
	enc := func(names []string) []byte {
		if len(names) == 1 && names[0] == "Ctrl+U" {
			return []byte("\x1b[117;5u")
		}
		return nil
	}
	if got := ClearSingleLineComposerKeys("/btw hello", enc); !bytes.Equal(got, []byte("\x1b[117;5u")) {
		t.Fatalf("got %q, want Kitty Ctrl+U", got)
	}
	if got := ClearSingleLineComposerKeys("", enc); got != nil {
		t.Fatalf("empty cmd returned %q, want nil", got)
	}
	if got := ClearSingleLineComposerKeys("/btw a\nb", enc); got != nil {
		t.Fatalf("multiline cmd returned %q, want nil", got)
	}
	if got := ClearSingleLineComposerKeys("/btw hello", nil); got != nil {
		t.Fatalf("nil encode returned %q, want nil", got)
	}
	// Defense-in-depth: an encoder returning Ctrl+E is rejected.
	if got := ClearSingleLineComposerKeys("/btw hello", func([]string) []byte { return []byte{0x05} }); got != nil {
		t.Fatalf("forbidden key encoder returned %x, want nil", got)
	}
}

func TestTerminalDisplayWidthAndExtractComposerBoxEdgeCases(t *testing.T) {
	if got := TerminalDisplayWidth("❯\u00a0/btw 안녕😀"); got != 1+1+5+4+2 {
		t.Fatalf("TerminalDisplayWidth = %d, want %d", got, 1+1+5+4+2)
	}
	// Mode 2027 ZWJ family emoji occupies 2 cells.
	if got := TerminalDisplayWidth("👨‍👩‍👧‍👦"); got != 2 {
		t.Fatalf("ZWJ TerminalDisplayWidth = %d, want 2", got)
	}

	// Trailing space edit (cursorX = endCol + 1) must report CursorAtEnd=false.
	st := ExtractComposerBox([]string{"❯\u00a0/btw hi"}, "❯", 10, 0, 0, 80, nil)
	if !st.Active || st.Text != "/btw hi" || st.CursorAtEnd {
		t.Fatalf("trailing space cursor = %+v, want CursorAtEnd=false", st)
	}

	// Exact full-width row with pending-wrap cursorX == cols.
	full := "❯ /btw 1234567890123" // width 20
	st = ExtractComposerBox([]string{full}, "❯", 20, 0, 0, 20, nil)
	if !st.Active || st.Text != "/btw 1234567890123" || !st.CursorAtEnd {
		t.Fatalf("pending-wrap full row = %+v, want CursorAtEnd=true", st)
	}
	// Vim Normal cursor on last cell (col 19) of full-width row.
	st = ExtractComposerBox([]string{full}, "❯", 19, 0, 0, 20, nil)
	if !st.Active || st.CursorAtEnd {
		t.Fatalf("normal cursor on last cell of full row = %+v, want CursorAtEnd=false", st)
	}

	// Cursor on blank row below single line (Shift+Enter trailing newline).
	st = ExtractComposerBox([]string{"❯\u00a0/btw hi", ""}, "❯", 0, 1, 0, 80, nil)
	if !st.Active || st.Text != "/btw hi\n" || st.CursorAtEnd {
		t.Fatalf("trailing newline cursor = %+v, want Text=\"/btw hi\\n\" CursorAtEnd=false", st)
	}

	// Two prompt glyphs inside the same box -> ambiguous -> Active=false.
	st = ExtractComposerBox([]string{"❯ /btw one", "❯ /btw two"}, "❯", 10, 1, 0, 80, nil)
	if st.Active {
		t.Fatalf("duplicate prompt glyphs returned Active=true: %+v", st)
	}

	// Extra leading space typed by user after prompt separator is preserved.
	st = ExtractComposerBox([]string{"❯\u00a0 /btw hi"}, "❯", 10, 0, 0, 80, nil)
	if !st.Active || st.Text != " /btw hi" {
		t.Fatalf("extra leading space = %+v, want %q", st, " /btw hi")
	}
}
