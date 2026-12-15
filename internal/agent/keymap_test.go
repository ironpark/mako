package agent_test

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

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
		// Modified uppercase letters must NOT silently inject Shift.
		{"Alt+O", []string{"Alt+o"}, "alt+o"},
		{"Alt+M", []string{"Alt+m"}, "alt+m"},
		{"Alt+Shift+O", []string{"Alt+Shift+o"}, "alt+shift+o"},
		{"Ctrl+G", []string{"Ctrl+g"}, "ctrl+g"},
		// Bare unmodified uppercase letter maps to Shift+<lower>.
		{"G", []string{"Shift+g"}, "shift+g"},
		// Ctrl++ and Ctrl+plus normalize identically.
		{"Ctrl++", []string{"Ctrl+Shift+="}, "ctrl+shift+="},
		{"Ctrl+plus", []string{"Ctrl+Shift+="}, "ctrl+shift+="},
		{"Ctrl+-", []string{"Ctrl+minus"}, "ctrl+-"},
		{"Ctrl+minus", []string{"Ctrl+minus"}, "ctrl+-"},
		{"F1", []string{"F1"}, "f1"},
		{"Shift+F12", []string{"Shift+F12"}, "shift+f12"},
		{"F24", []string{"F24"}, "f24"},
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

	for _, bad := range []string{"", "   ", "ctrl+", "unknownkey", "f0", "f01", "f+1", "f25"} {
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
		{"Alt+O", []byte("\x1bo")},
		{"Alt+M", []byte("\x1bm")},
		{"Alt+Shift+O", []byte("\x1bO")},
		{"Ctrl+O", []byte("\x0f")},
		{"Tab", []byte("\t")},
		{"q", []byte("q")},
		{"F1", []byte("\x1bOP")},
		{"F4", []byte("\x1bOS")},
		{"Shift+F1", []byte("\x1b[1;2P")},
		{"F5", []byte("\x1b[15~")},
		{"F12", []byte("\x1b[24~")},
		{"Ctrl+F12", []byte("\x1b[24;5~")},
		{"F24", []byte("\x1b[45~")},
	}
	for _, tc := range cases {
		got, err := kc.EncodeChord(tc.chord)
		if err != nil || !bytes.Equal(got, tc.want) {
			t.Errorf("EncodeChord(%q) = (%q, %v), want (%q, nil)", tc.chord, got, err, tc.want)
		}
	}

	steps, err := kc.EncodeSteps([]string{"Escape", "q"})
	if err != nil || len(steps) != 2 || !bytes.Equal(steps[0], []byte{0x1b}) || !bytes.Equal(steps[1], []byte("q")) {
		t.Fatalf("EncodeSteps([Escape q]) = (%q, %v), want [[\\x1b] [q]]", steps, err)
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

func TestKeymapFileCacheStatValidationAndInvalidation(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfgPath := filepath.Join(home, "keybindings.json")

	var cache agent.KeymapFileCache[string]
	parses := 0
	parseFn := func(b []byte) (string, bool) {
		parses++
		return string(b), true
	}

	// Missing file caches negative stat without invoking parseFn.
	if _, ok := cache.Load(cfgPath, parseFn); ok || parses != 0 {
		t.Fatalf("missing Load = ok=%v parses=%d, want false/0", ok, parses)
	}

	if err := os.WriteFile(cfgPath, []byte("v1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if v, ok := cache.Load(cfgPath, parseFn); !ok || v != "v1" || parses != 1 {
		t.Fatalf("first Load = (%q, %v) parses=%d, want (v1, true) parses=1", v, ok, parses)
	}
	// Second Load with unchanged (mtime, size) must NOT re-parse.
	if v, ok := cache.Load(cfgPath, parseFn); !ok || v != "v1" || parses != 1 {
		t.Fatalf("cached Load = (%q, %v) parses=%d, want (v1, true) parses=1", v, ok, parses)
	}

	// Changing content/mtime invalidates cache immediately.
	if err := os.WriteFile(cfgPath, []byte("version-2"), 0o600); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(cfgPath, future, future)
	if v, ok := cache.Load(cfgPath, parseFn); !ok || v != "version-2" || parses != 2 {
		t.Fatalf("updated Load = (%q, %v) parses=%d, want (version-2, true) parses=2", v, ok, parses)
	}
}

func FuzzNormalizeChordTokens(f *testing.F) {
	seeds := []string{
		"",
		" ",
		"Enter",
		"shift+tab",
		"ctrl+x enter",
		"<c-x><cr>",
		"Alt+O",
		"Alt+Shift+O",
		"Ctrl++",
		"Ctrl+plus",
		"Ctrl+-",
		"esc esc",
		"F1",
		"Ctrl+Shift+F24",
		"^C",
		"^[",
		"^?",
		"cmd+enter",
		"<><<>>",
		"ctrl+alt+shift+super+enter",
	}
	for _, s := range seeds {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, input string) {
		toks, ok := agent.NormalizeChordTokens(input)
		canon := agent.CanonicalChord(input)
		if ok != (canon != "") {
			t.Fatalf("NormalizeChordTokens(%q) ok=%v != CanonicalChord(%q)=%q", input, ok, input, canon)
		}
		if !ok {
			return
		}
		if len(toks) == 0 {
			t.Fatalf("NormalizeChordTokens(%q) returned ok=true with 0 tokens", input)
		}
		// CanonicalChord and NormalizeChordTokens must be idempotent on their own outputs.
		if canon2 := agent.CanonicalChord(canon); canon2 != canon {
			t.Fatalf("CanonicalChord not idempotent: %q -> %q -> %q", input, canon, canon2)
		}
		joined := strings.Join(toks, " ")
		if canonFromToks := agent.CanonicalChord(joined); canonFromToks != canon {
			t.Fatalf("CanonicalChord(tokens %q) = %q, want %q (input %q)", joined, canonFromToks, canon, input)
		}
		for _, tok := range toks {
			if _, _, err := agent.ParseKeyToken(tok); err != nil {
				t.Fatalf("ParseKeyToken(%q) from NormalizeChordTokens(%q) failed: %v", tok, input, err)
			}
		}
		// LegacyEncodeTokens may return an unsupported-in-legacy error, never panic.
		_, _ = agent.LegacyEncodeTokens(toks)
	})
}
