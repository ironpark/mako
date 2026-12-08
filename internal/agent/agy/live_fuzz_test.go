package agy

import (
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ironpark/mako/internal/agent"
)

// FuzzExtractLivePromptEchoAndReply lays out an agy turn as agy draws it, a
// prompt echo and the reply's lines, quotes and glyph bullets in the reply's
// margin, maybe a tool step and an earlier turn, and checks that the live
// text is the reply, whole, and nothing of the prompts.
//
// The prompts are written in capitals and digits, the earlier reply in
// digits, and the current reply in small letters, so a leak of either
// shows. A prompt's lines may read like anything a reply or agy's chrome
// holds ("Tip:", fences, list items, quotes, tool glyphs) and may hold
// blank lines. agy echoes a blank line as a blank row, which plain text
// cannot tell from the one that ends the echo, so a prompt with one is
// checked only read against the prompt the transcript logged (ForPrompt),
// as the daemon reads it; every prompt is checked that way.
func FuzzExtractLivePromptEchoAndReply(f *testing.F) {
	f.Add("FIX THE BUILD\nTHEN RUN THE TESTS", "here is the fix\n│ note, careful\n│ │ nested quote\n● alpha\n✓ beta\n✗ gamma\n> literal quote\n- list item", uint8(3))
	f.Add("ONE LINE PROMPT", "a short reply", uint8(0))
	f.Add("1. FIRST\n-2. SECOND\n- THIRD", "│ quote first\nthen prose", uint8(1))
	f.Add("A\nB\nC\nD", "● x\n● y", uint8(2))
	f.Add("HEADER\n\nBODY PARAGRAPH\n\n>QUOTED", "ready", uint8(2))
	f.Add("ADD A TIP\nTip: USE TASKS\n```GO\n│ BAR\n● DOT", "done", uint8(3))

	rule := strings.Repeat("─", 90)
	divider := strings.Repeat("─", 60)
	a := New()
	f.Fuzz(func(t *testing.T, prompt, reply string, layout uint8) {
		if !utf8.ValidString(prompt) || !utf8.ValidString(reply) {
			return
		}
		echo := fuzzPromptLines(prompt)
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
			switch {
			case i == 0:
				b.WriteString("> " + l + "\n")
			case l == "":
				b.WriteString("\n")
			default:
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
		wantPrompt := strings.Join(strings.Fields(strings.Join(echo, " ")), " ")
		wantTurns := 1 + int(layout&1)

		check := func(how string, live agent.ScreenLive, turn agent.ScreenLiveTurn) {
			t.Helper()
			got := live.ExtractLive(screen, "")
			if strings.ContainsFunc(got, isPromptRune) {
				t.Fatalf("%s: live text holds the prompts' text:\n%q\nscreen:\n%s", how, got, screen)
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
				t.Fatalf("%s: live text lost or changed the reply:\ngot  %q\nwant %q\nscreen:\n%s", how, gotWords, words, screen)
			}
			if turns, last := turn.ExtractTurn(screen); turns != wantTurns || last != wantPrompt {
				t.Fatalf("%s: ExtractTurn() = (%d, %q), want (%d, %q)\nscreen:\n%s", how, turns, last, wantTurns, wantPrompt, screen)
			}
		}
		view := a.ForPrompt(strings.Join(echo, "\n"))
		check("against the logged prompt", view, view.(agent.ScreenLiveTurn))
		if !slices.Contains(echo, "") {
			check("by layout", a, a)
		}
	})
}

func isPromptRune(r rune) bool {
	return r >= 'A' && r <= 'Z' || r >= '0' && r <= '9'
}

func isReplyRune(r rune) bool {
	return r >= 'a' && r <= 'z' || r == ','
}

// fuzzPromptLines renders s's lines as a prompt's: up to 8 lines of
// capitals, digits and dots, each maybe led by what a reply or agy's chrome
// starts a line with ("Tip:", a fence, "- ", "> ", "│ ", "● "), and empty
// lines kept as the prompt's blank ones, none at its edges.
func fuzzPromptLines(s string) []string {
	var out []string
	for line := range strings.SplitSeq(s, "\n") {
		if len(out) == 8 {
			break
		}
		if line == "" {
			if len(out) > 0 {
				out = append(out, "")
			}
			continue
		}
		lead := ""
		for _, m := range []struct{ prefix, lead string }{
			{"Tip:", "Tip: "}, {"```", "```"}, {"-", "- "}, {">", "> "}, {"│", "│ "}, {"●", "● "},
		} {
			if rest, ok := strings.CutPrefix(line, m.prefix); ok {
				lead, line = m.lead, rest
				break
			}
		}
		text := fuzzLines(line, func(r rune) bool { return isPromptRune(r) || r == '.' }, 1, 60)
		if len(text) == 0 {
			continue
		}
		out = append(out, lead+text[0])
	}
	for len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	return out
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
