package ompview

import (
	"math"
	"testing"
	"unicode/utf16"
)

func TestMediaCursorCountsUTF16Units(t *testing.T) {
	const text = "a💡한\n"
	if got := MediaCursor(text[:len("a💡한")]); got != 4 {
		t.Fatalf("cursor at end of first line = %d, want 4 UTF-16 units", got)
	}
	for _, cursor := range []int64{0, 1, 3, 4, 5} {
		if !ValidMediaCursor(text, cursor) {
			t.Errorf("valid UTF-16 cursor %d was rejected", cursor)
		}
	}
	for _, cursor := range []int64{-1, 2, 6} {
		if ValidMediaCursor(text, cursor) {
			t.Errorf("invalid UTF-16 cursor %d was accepted", cursor)
		}
	}
}

func FuzzValidMediaCursor(f *testing.F) {
	type seed struct {
		text   string
		cursor int64
	}
	for _, s := range []seed{
		{"", 0},
		{"", -1},
		{"", 1},
		{"ascii", 3},
		{"a💡한\n", 0},
		{"a💡한\n", 1},
		{"a💡한\n", 2},
		{"a💡한\n", 3},
		{"a💡한\n", 4},
		{"a💡한\n", 5},
		{"a💡한\n", 6},
		{"👨‍👩‍👧‍👦", 2},
		{"\U00010000\U0010FFFF", 1},
		{"\U00010000\U0010FFFF", 2},
		{"\U00010000\U0010FFFF", 3},
		{"\U00010000\U0010FFFF", 4},
		{"\xff\xfe\xed\xa0\x80", 1},
		{"hello", math.MinInt64},
		{"hello", math.MaxInt64},
	} {
		f.Add(s.text, s.cursor)
	}

	f.Fuzz(func(t *testing.T, text string, cursor int64) {
		u16 := utf16.Encode([]rune(text))
		total := MediaCursor(text)
		if total != int64(len(u16)) {
			t.Fatalf("MediaCursor(%q) = %d, want utf16 len %d", text, total, len(u16))
		}

		// Boundary invariants: 0 and total are always valid; out-of-range is always invalid.
		if !ValidMediaCursor(text, 0) {
			t.Fatalf("ValidMediaCursor(%q, 0) = false, want true", text)
		}
		if !ValidMediaCursor(text, total) {
			t.Fatalf("ValidMediaCursor(%q, %d) = false, want true", text, total)
		}
		if ValidMediaCursor(text, -1) {
			t.Fatalf("ValidMediaCursor(%q, -1) = true, want false", text)
		}
		if total < math.MaxInt64 && ValidMediaCursor(text, total+1) {
			t.Fatalf("ValidMediaCursor(%q, %d) = true, want false", text, total+1)
		}

		// Oracle check against UTF-16 code units: a cursor in [0, total] is valid iff
		// it does not point at a low surrogate (0xDC00..0xDFFF).
		want := cursor >= 0 && cursor <= total && (cursor == total || u16[cursor] < 0xDC00 || u16[cursor] > 0xDFFF)
		if got := ValidMediaCursor(text, cursor); got != want {
			t.Fatalf("ValidMediaCursor(%q, %d) = %v, want %v (utf16 len=%d)", text, cursor, got, want, len(u16))
		}

		// For short inputs, exhaustively verify every UTF-8 rune boundary and surrogate midpoint.
		if len(text) <= 256 {
			var pos int64
			for _, r := range text {
				if !ValidMediaCursor(text, pos) {
					t.Fatalf("rune boundary %d rejected for %q", pos, text)
				}
				if r > 0xffff {
					if ValidMediaCursor(text, pos+1) {
						t.Fatalf("surrogate midpoint %d accepted for %q", pos+1, text)
					}
					pos += 2
				} else {
					pos++
				}
			}
			if pos != total {
				t.Fatalf("accumulated UTF-16 units = %d, want %d", pos, total)
			}
		}
	})
}
