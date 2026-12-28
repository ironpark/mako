package runner

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestEditorKeys(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name, in, text string
		key            key
		rest           string
	}{
		{"typed", "hi\rmore", "hi", keySubmit, "more"},
		{"erased", "hé\x7f\x7fx", "x", keyNone, ""},
		{"line cleared", "abc\x15d", "d", keyNone, ""},
		{"arrows ignored", "a\x1b[A\x1bOBb", "ab", keyNone, ""},
		{"stray esc before enter", "hi\x1b\r", "hi", keySubmit, ""},
		{"stray esc before paste", "\x1b" + pasteStart + "one\rtwo" + pasteEnd + "\r", "one\ntwo", keySubmit, ""},
		{"stray esc before utf8", "\x1b한글\r", "한글", keySubmit, ""},
		{"unfinished csi before paste", "\x1b[" + pasteStart + "ok" + pasteEnd + "\r", "ok", keySubmit, ""},
		{"pasted lines", pasteStart + "one\r\n\ttwo\rthree" + pasteEnd + "\r", "one\n\ttwo\nthree", keySubmit, ""},
		{"control in a paste", pasteStart + "a\x03\x04b" + pasteEnd, "ab", keyNone, ""},
		{"cancel", "a\x03", "a", keyCancel, ""},
		{"end only when empty", "a\x04", "a", keyNone, ""},
		{"end", "\x04", "", keyEOF, ""},
	} {
		var e editor
		k, rest := e.feed([]byte(c.in))
		if k != c.key || string(e.text) != c.text || string(rest) != c.rest {
			t.Errorf("%s: %q, key %d, rest %q", c.name, string(e.text), k, rest)
		}
	}
}

func TestEditorLine(t *testing.T) {
	t.Parallel()
	e := editor{text: []rune("abcdef")}
	if got := e.line(3); got != "def" {
		t.Errorf("long: %q", got)
	}
	e.text = []rune("가나다")
	if got := e.line(4); got != "나다" {
		t.Errorf("wide: %q", got)
	}
	e.text = []rune("one\ntwo")
	if got := e.line(40); got != "[2 lines]" {
		t.Errorf("lines: %q", got)
	}
}

// However a terminal's bytes are cut up, the message is the same.
func FuzzEditorSplits(f *testing.F) {
	f.Add("한글 "+pasteStart+"a\rb"+pasteEnd+"\x7f", 3)
	f.Add("\x1b[1;5Cx\x1b", 1)
	f.Add(pasteStart+"a\xff\x1b[20", 7)
	f.Fuzz(func(t *testing.T, in string, at int) {
		if strings.ContainsAny(in, "\r\x03\x04") && !strings.Contains(in, pasteStart) || !utf8.ValidString(in) {
			return
		}
		at = max(0, min(at, len(in)))
		all := func(parts ...string) string {
			var e editor
			for _, p := range parts {
				for b := []byte(p); len(b) > 0; {
					_, b = e.feed(b)
				}
			}
			return string(e.text)
		}
		if whole, cut := all(in), all(in[:at], in[at:]); whole != cut {
			t.Errorf("%q cut at %d: %q, want %q", in, at, cut, whole)
		}
	})
}

func TestEditorSplitCRLFPaste(t *testing.T) {
	t.Parallel()
	var e editor
	if k, _ := e.feed([]byte(pasteStart + "one\r")); k != keyNone {
		t.Fatalf("unexpected key %d", k)
	}
	if k, _ := e.feed([]byte("\ntwo" + pasteEnd + "\r")); k != keySubmit {
		t.Fatalf("expected submit, got %d", k)
	}
	if got := e.take(); got != "one\ntwo" {
		t.Fatalf("got %q, want %q", got, "one\ntwo")
	}
}
