package agy

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// FuzzExtractLivePromptEchoAndReply lays out an agy turn as agy draws it, a
// prompt echo and the reply's lines, quotes and glyph bullets in the reply's
// margin, maybe a tool step and an earlier turn, and checks that the live
// text is the reply, whole, and nothing of the prompts.
//
// The prompts are written in capitals and digits, the earlier reply in
// digits, and the current reply in small letters, so a leak of either
// shows. A prompt holds no blank line here: agy echoes one as a blank row,
// which the plain-text screen cannot tell from the one that ends the echo.
func FuzzExtractLivePromptEchoAndReply(f *testing.F) {
	f.Add("FIX THE BUILD\nTHEN RUN THE TESTS", "here is the fix\n│ note, careful\n│ │ nested quote\n● alpha\n✓ beta\n✗ gamma\n> literal quote\n- list item", uint8(3))
	f.Add("ONE LINE PROMPT", "a short reply", uint8(0))
	f.Add("1. FIRST\n2. SECOND\n- THIRD", "│ quote first\nthen prose", uint8(1))
	f.Add("A\nB\nC\nD", "● x\n● y", uint8(2))

	rule := strings.Repeat("─", 90)
	divider := strings.Repeat("─", 60)
	a := New()
	f.Fuzz(func(t *testing.T, prompt, reply string, layout uint8) {
		if !utf8.ValidString(prompt) || !utf8.ValidString(reply) {
			return
		}
		echo := fuzzLines(prompt, func(r rune) bool { return isPromptRune(r) || r == '.' }, 8, 60)
		body := fuzzReplyLines(reply)
		if len(echo) == 0 || len(body) == 0 {
			return
		}

		var b strings.Builder
		if layout&1 != 0 { // an earlier, finished turn
			b.WriteString(divider + "\n> 1234 5678\n\n  9876 5432\n\n")
		}
		b.WriteString(divider + "\n")
		for i, l := range echo {
			if i == 0 {
				b.WriteString("> " + l + "\n")
			} else {
				b.WriteString("  " + l + "\n")
			}
		}
		b.WriteString("\n")
		if layout&2 != 0 { // a tool step before the reply
			b.WriteString("● Ran (go test ./...) (ctrl+o to expand)\n  ⎿  ok\n\n")
		}
		var words []string
		for _, l := range body {
			b.WriteString("  " + l.marker + l.text + "\n")
			words = append(words, strings.Fields(l.text)...)
		}
		b.WriteString("⣽  Working...\n" + rule + "\n>\n" + rule + "\n" +
			"esc to cancel                                                 auto · Gemini 4 Neon · xhigh\n")
		screen := b.String()

		got := a.ExtractLive(screen, "")
		if strings.ContainsFunc(got, isPromptRune) {
			t.Fatalf("live text holds the prompts' text:\n%q\nscreen:\n%s", got, screen)
		}
		var gotWords []string
		for _, w := range strings.Fields(got) {
			switch w {
			case ">", "-", "●", "✓", "✗":
				continue
			}
			gotWords = append(gotWords, w)
		}
		if strings.Join(gotWords, " ") != strings.Join(words, " ") {
			t.Fatalf("live text lost or changed the reply:\ngot  %q\nwant %q\nscreen:\n%s", gotWords, words, screen)
		}

		turns, last := a.ExtractTurn(screen)
		wantTurns := 1 + int(layout&1)
		if turns != wantTurns || last != strings.Join(echo, " ") {
			t.Fatalf("ExtractTurn() = (%d, %q), want (%d, %q)\nscreen:\n%s", turns, last, wantTurns, strings.Join(echo, " "), screen)
		}
	})
}

func isPromptRune(r rune) bool {
	return r >= 'A' && r <= 'Z' || r >= '0' && r <= '9'
}

func isReplyRune(r rune) bool {
	return r >= 'a' && r <= 'z' || r == ','
}

// fuzzLines keeps of s's lines their runes keep allows, single-spaced, up
// to n lines of width runes, dropping lines left empty.
func fuzzLines(s string, keep func(rune) bool, n, width int) []string {
	var out []string
	for line := range strings.SplitSeq(s, "\n") {
		if len(out) == n {
			break
		}
		var b strings.Builder
		for _, r := range line {
			if keep(r) {
				b.WriteRune(r)
			} else {
				b.WriteByte(' ')
			}
		}
		l := strings.Join(strings.Fields(b.String()), " ")
		if r := []rune(l); len(r) > width {
			l = strings.TrimSpace(string(r[:width]))
		}
		if l != "" {
			out = append(out, l)
		}
	}
	return out
}

type replyLine struct{ marker, text string }

// fuzzReplyLines renders s's lines as a reply's lines in agy's margin: a
// line starting "│" is a quote, "●", "✓" or "✗" a glyph bullet, ">" a
// literal ">" and "-" a "•" list item; the rest is prose. Lines are short
// enough that nothing joins them back as soft-wrapped.
func fuzzReplyLines(s string) []replyLine {
	var out []replyLine
	for line := range strings.SplitSeq(s, "\n") {
		marker := ""
		for _, m := range []struct{ prefix, marker string }{
			{"│ │", "│ │ "}, {"│", "│ "}, {"●", "● "}, {"✓", "✓ "}, {"✗", "✗ "}, {">", "> "}, {"-", "• "},
		} {
			if rest, ok := strings.CutPrefix(line, m.prefix); ok {
				marker, line = m.marker, rest
				break
			}
		}
		text := fuzzLines(line, isReplyRune, 1, 30)
		if len(text) == 0 {
			continue
		}
		out = append(out, replyLine{marker: marker, text: text[0]})
		if len(out) == 12 {
			break
		}
	}
	return out
}
