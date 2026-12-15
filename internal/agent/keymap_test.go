package agent_test

import (
	"bytes"
	"slices"
	"testing"

	"github.com/ironpark/mako/internal/agent"
)

func TestNormalizeChordTokensAndCanonicalChord(t *testing.T) {
	cases := []struct {
		chord     string
		wantToks  []string
		wantCanon string
	}{
		{"shift+tab", []string{"Shift+Tab"}, "shift+tab"},
		{"Shift-Tab", []string{"Shift+Tab"}, "shift+tab"},
		{"backtab", []string{"Shift+Tab"}, "shift+tab"},
		{"back_tab", []string{"Shift+Tab"}, "shift+tab"},
		{"ctrl+x enter", []string{"Ctrl+x", "Enter"}, "ctrl+x enter"},
		{"<c-x><cr>", []string{"Ctrl+x", "Enter"}, "ctrl+x enter"},
		{"ctrl+x ctrl+s", []string{"Ctrl+x", "Ctrl+s"}, "ctrl+x ctrl+s"},
		{"esc esc", []string{"Escape", "Escape"}, "escape escape"},
		{"Escape Escape", []string{"Escape", "Escape"}, "escape escape"},
		{"opt+arrow_left", []string{"Alt+Left"}, "alt+left"},
		{"M-Right", []string{"Alt+Right"}, "alt+right"},
		{"^O", []string{"Ctrl+o"}, "ctrl+o"},
		{"^[", []string{"Escape"}, "escape"},
		{" ", []string{"Space"}, "space"},
	}

	for _, tc := range cases {
		toks, ok := agent.NormalizeChordTokens(tc.chord)
		if !ok || !slices.Equal(toks, tc.wantToks) {
			t.Errorf("NormalizeChordTokens(%q) = (%v, %v), want (%v, true)", tc.chord, toks, ok, tc.wantToks)
		}
		if canon := agent.CanonicalChord(tc.chord); canon != tc.wantCanon {
			t.Errorf("CanonicalChord(%q) = %q, want %q", tc.chord, canon, tc.wantCanon)
		}
	}

	for _, bad := range []string{"", "   ", "ctrl+", "unknownkey"} {
		if toks, ok := agent.NormalizeChordTokens(bad); ok {
			t.Errorf("NormalizeChordTokens(%q) unexpectedly succeeded: %v", bad, toks)
		}
	}
}

func TestKeymapContextEncodeChordLegacyAndCustomEncoder(t *testing.T) {
	var kc agent.KeymapContext
	cases := []struct {
		chord string
		want  []byte
	}{
		{"Shift+Tab", []byte("\x1b[Z")},
		{"Ctrl+X Enter", []byte("\x18\r")},
		{"Ctrl+X Ctrl+S", []byte("\x18\x13")},
		{"Escape Escape", []byte("\x1b\x1b")},
		{"Alt+Left", []byte("\x1b[1;3D")},
		{"Ctrl+O", []byte("\x0f")},
		{"Tab", []byte("\t")},
		{"q", []byte("q")},
	}
	for _, tc := range cases {
		got, err := kc.EncodeChord(tc.chord)
		if err != nil || !bytes.Equal(got, tc.want) {
			t.Errorf("EncodeChord(%q) = (%q, %v), want (%q, nil)", tc.chord, got, err, tc.want)
		}
	}

	// Ctrl+Enter has no distinct legacy terminal encoding without Kitty / modifyOtherKeys.
	if _, err := kc.EncodeChord("Ctrl+Enter"); err == nil {
		t.Error("expected legacy EncodeChord(\"Ctrl+Enter\") to fail without Kitty/modifyOtherKeys")
	}

	custom := agent.KeymapContext{
		Encode: func(names []string) ([]byte, error) {
			if slices.Equal(names, []string{"Ctrl+Enter"}) {
				return []byte("\x1b[13;5u"), nil
			}
			return agent.LegacyEncodeTokens(names)
		},
	}
	got, err := custom.EncodeChord("Ctrl+Enter")
	if err != nil || string(got) != "\x1b[13;5u" {
		t.Fatalf("custom EncodeChord(\"Ctrl+Enter\") = (%q, %v), want \\x1b[13;5u", got, err)
	}
}
