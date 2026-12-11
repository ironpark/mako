package termview

import (
	"testing"
	"unicode/utf8"
)

// What the IME rewrites of the text the program has is erased from it a
// character at a time: what is left is what the IME's new text begins with,
// and sending the rest of that text brings the program to it.
func FuzzRetract(f *testing.F) {
	for _, c := range [][2]string{
		{"안", "아"}, {"ㅌ가", "ㅌㄱ"}, {"abc", "abd"}, {"가나", "가나다"},
		{"", "x"}, {"x", ""}, {"한글", "한국"}, {"\xea\xb0", "\xea\xb0\x80"},
	} {
		f.Add(c[0], c[1])
	}
	f.Fuzz(func(t *testing.T, sent, s string) {
		keep, erase := retract(sent, s)
		if keep < 0 || keep > len(sent) || keep > len(s) {
			t.Fatalf("keep %d out of %q and %q", keep, sent, s)
		}
		if sent[:keep] != s[:keep] {
			t.Fatalf("kept %q of %q, which %q does not begin with", sent[:keep], sent, s)
		}
		for _, str := range []string{sent, s} {
			if keep > 0 && keep < len(str) && !utf8.RuneStart(str[keep]) {
				t.Fatalf("keep %d splits a character of %q", keep, str)
			}
		}
		// Erasing a character at a time leaves the program with sent[:keep].
		left := sent
		for range erase {
			_, n := utf8.DecodeLastRuneInString(left)
			left = left[:len(left)-n]
		}
		if left != sent[:keep] {
			t.Fatalf("erasing %d of %q leaves %q, want %q", erase, sent, left, sent[:keep])
		}
	})
}
