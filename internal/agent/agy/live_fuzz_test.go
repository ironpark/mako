package agy

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ironpark/mako/internal/agent"
)

// FuzzExtractLivePromptEchoAndReply lays out an agy turn as agy draws it, a
// prompt echo and the reply's lines, quotes and glyph bullets in the reply's
// margin, maybe a tool step, its detail right above the reply or not, and
// an earlier turn, and checks that the live text is the reply, whole, and
// nothing of the prompts, or nothing at all where the echo's end cannot be
// told.
//
// The prompts are written in capitals and digits, the earlier reply in
// digits, and the current reply in small letters, so a leak of either
// shows. A prompt's lines may read like anything a reply or agy's chrome
// holds ("Tip:", fences, list items, quotes, tool glyphs) and may hold
// blank lines. agy echoes a blank line as a blank row, which plain text
// cannot tell from the one that ends the echo, so a prompt with one is
// not checked by layout alone.
//
// The logged prompt the screen is read against (ForPrompt) varies as the
// daemon may have it: the prompt itself; the prompt, answered, as when the
// turn on screen is a newer one's not logged yet; its first lines only, a
// stale shorter prompt (with answered=true at blank-line boundaries where the
// shorter prompt is otherwise indistinguishable from an active turn); or
// another prompt. Read against the first, the live text is the reply; against
// any of the others, nothing.
func FuzzExtractLivePromptEchoAndReply(f *testing.F) {
	f.Add("FIX THE BUILD\nTHEN RUN THE TESTS", "here is the fix\n│ note, careful\n│ │ nested quote\n● alpha\n✓ beta\n✗ gamma\n> literal quote\n- list item", uint8(3))
	f.Add("ONE LINE PROMPT", "a short reply", uint8(0))
	f.Add("1. FIRST\n-2. SECOND\n- THIRD", "│ quote first\nthen prose", uint8(1))
	f.Add("A\nB\nC\nD", "● x\n● y", uint8(2))
	f.Add("HEADER\n\nBODY PARAGRAPH\n\n>QUOTED", "ready", uint8(2))
	f.Add("ADD A TIP\nTip: USE TASKS\n```GO\n│ BAR\n● DOT", "done", uint8(3))
	f.Add("RUN IT", "│ hello", uint8(2|4))                     // a quote right under the tool's detail
	f.Add("RUN IT", "│ ends in a bar │", uint8(2))             // a quote ending in a bar after a tool
	f.Add("HELLO\nWORLD", "reply", uint8(2<<3))                // a stale, shorter logged prompt
	f.Add("HELLO\n\nWORLD\n\nAGAIN", "reply", uint8(1<<3))     // the logged prompt, answered
	f.Add("FIRST\nSECOND\nTHIRD", "reply", uint8(2<<3|1<<5))   // its first two lines logged
	f.Add("HELLO\n\nWORLD", "│ quote\nprose", uint8(3<<3|2|4)) // another logged prompt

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
			b.WriteString("● Ran (go test ./...) (ctrl+o to expand)\n  ⎿  ok\n")
			if layout&4 == 0 { // else the reply right under its detail
				b.WriteString("\n")
			}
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

		noPrompt := func(how, got string) {
			t.Helper()
			if strings.ContainsFunc(got, isPromptRune) {
				t.Fatalf("%s: live text holds the prompts' text:\n%q\nscreen:\n%s", how, got, screen)
			}
		}
		check := func(how string, live agent.ScreenLive, turn agent.ScreenLiveTurn) {
			t.Helper()
			got := live.ExtractLive(screen, "")
			noPrompt(how, got)
			var gotWords []string
			for w := range strings.FieldsSeq(got) {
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
		nothing := func(how string, live agent.ScreenLive) {
			t.Helper()
			if got := live.ExtractLive(screen, ""); got != "" {
				t.Fatalf("%s: live text = %q, want none\nscreen:\n%s", how, got, screen)
			}
		}

		switch anchor := layout >> 3 & 3; {
		case anchor == 0:
			view := a.ForPrompt(strings.Join(echo, "\n"), false)
			check("against the logged prompt", view, view.(agent.ScreenLiveTurn))
		case anchor == 1:
			nothing("against the logged prompt, answered", a.ForPrompt(strings.Join(echo, "\n"), true))
		case anchor == 2 && len(echo) > 1:
			// A blank line after the shorter prompt's lines is indistinguishable
			// from the end of that prompt's echo unless answered marks it as a
			// completed prior turn.
			k := 1 + int(layout>>5)%(len(echo)-1)
			for echo[k-1] == "" { // the logged prompt's edges hold no blank line
				k--
			}
			nothing("against a shorter logged prompt", a.ForPrompt(strings.Join(echo[:k], "\n"), echo[k] == ""))
		case anchor == 3:
			// Any other logged prompt fails closed so an unlogged prompt's
			// later paragraphs can never leak as the reply.
			nothing("against another logged prompt", a.ForPrompt("zz another prompt", false))
		}
		if slices.Contains(echo, "") {
			// The echo's blank line ends it, by layout, and the rest of the
			// prompt is taken for the reply's: what the anchor is for.
			return
		}
		check("by layout", a, a)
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

// FuzzExtractLivePastePlaceholder fuzzes agy prompt echoes containing inline
// "[Pasted text #N +M lines]" / "[Pasted text #N M chars]" placeholders with
// optional prefix/suffix/follow-up user paragraphs, verifying that anchored
// replies stream without leaking prompt text and unrelated/answered anchors
// fail closed.
func FuzzExtractLivePastePlaceholder(f *testing.F) {
	f.Add("LINE ONE\nLINE TWO\n\nLINE THREE", "FIX THIS", "AFTER PASTE", "reply text", uint8(0))
	f.Add("SINGLE LINE LONG PASTE", "INTRO", "FOLLOW UP", "answer here", uint8(1|2|4))
	f.Add("A\n\nB\n\nC", "", "SECOND PARA", "done", uint8(4))

	rule := strings.Repeat("─", 90)
	divider := strings.Repeat("─", 60)
	a := New()
	f.Fuzz(func(t *testing.T, pasted, prefix, followUp, reply string, mode uint8) {
		if !utf8.ValidString(pasted) || !utf8.ValidString(prefix) || !utf8.ValidString(followUp) || !utf8.ValidString(reply) {
			return
		}
		pasteLines := fuzzPromptLines(pasted)
		replyLines := fuzzReplyLines(reply)
		if len(pasteLines) == 0 || len(replyLines) == 0 {
			return
		}
		var prefixText string
		if mode&2 != 0 {
			if p := fuzzLines(prefix, isPromptRune, 1, 20); len(p) > 0 {
				prefixText = p[0]
			}
		}
		var followLines []string
		if mode&4 != 0 {
			followLines = fuzzPromptLines(followUp)
		}

		// Build placeholder token matching the pasted content shape.
		useChars := mode&1 != 0 && len(pasteLines) == 1
		var placeholder string
		if useChars {
			placeholder = fmt.Sprintf("[Pasted text #1 %d chars]", utf8.RuneCountInString(pasteLines[0]))
		} else {
			if len(pasteLines) < 2 {
				pasteLines = append(pasteLines, "SECOND LINE")
			}
			placeholder = fmt.Sprintf("[Pasted text #1 +%d lines]", len(pasteLines)-1)
		}

		// Construct the expanded logged prompt and the collapsed screen echo.
		var promptBuf strings.Builder
		if prefixText != "" {
			promptBuf.WriteString(prefixText + " ")
		}
		promptBuf.WriteString(strings.Join(pasteLines, "\n"))
		if len(followLines) > 0 {
			promptBuf.WriteString("\n\n")
			promptBuf.WriteString(strings.Join(followLines, "\n"))
		}
		loggedPrompt := promptBuf.String()

		var screenBuf strings.Builder
		screenBuf.WriteString(divider + "\n> ")
		if prefixText != "" {
			screenBuf.WriteString(prefixText + " ")
		}
		screenBuf.WriteString(placeholder + "\n")
		if len(followLines) > 0 {
			screenBuf.WriteString("\n")
			for _, fl := range followLines {
				if fl == "" {
					screenBuf.WriteString("\n")
				} else {
					screenBuf.WriteString("  " + fl + "\n")
				}
			}
		}
		screenBuf.WriteString("\n")
		var words []string
		for _, l := range replyLines {
			screenBuf.WriteString("  " + l.marker + l.text + "\n")
			words = append(words, strings.Fields(l.text)...)
		}
		screenBuf.WriteString("⣽  Working...\n" + rule + "\n>\n" + rule + "\n" +
			"esc to cancel                                                 auto · Gemini 4 Neon · xhigh\n")
		screen := screenBuf.String()

		// 1. Anchored against logged prompt: reply streams cleanly, zero prompt leak.
		got := a.ForPrompt(loggedPrompt, false).ExtractLive(screen, "")
		if strings.ContainsFunc(got, isPromptRune) {
			t.Fatalf("anchored paste leaked prompt text: %q\nscreen:\n%s", got, screen)
		}
		var gotWords []string
		for w := range strings.FieldsSeq(got) {
			switch w {
			case ">", "-", "●", "✓", "✗":
				continue
			}
			gotWords = append(gotWords, w)
		}
		if strings.Join(gotWords, " ") != strings.Join(words, " ") {
			t.Fatalf("anchored paste reply mismatch:\ngot  %q\nwant %q\nscreen:\n%s", gotWords, words, screen)
		}

		// 2. Answered prompt always fails closed.
		if got := a.ForPrompt(loggedPrompt, true).ExtractLive(screen, ""); got != "" {
			t.Fatalf("answered paste extracted %q, want empty", got)
		}

		// 3. Unrelated prompts with mismatched line/char counts fail closed
		//    (covering both "+M lines" and "M chars" placeholders with no skip).
		pasteRunes := utf8.RuneCountInString(pasteLines[0])
		tooLongChars := "zz " + strings.Repeat("z", pasteRunes+32)
		if got := a.ForPrompt(tooLongChars, false).ExtractLive(screen, ""); got != "" {
			t.Fatalf("unrelated long single-line prompt matched paste: %q\nscreen:\n%s", got, screen)
		}
		tooManyLines := strings.Repeat("zz unrelated line\n", len(pasteLines)+len(followLines)+5) + "zz end"
		if got := a.ForPrompt(tooManyLines, false).ExtractLive(screen, ""); got != "" {
			t.Fatalf("unrelated many-line prompt matched paste: %q\nscreen:\n%s", got, screen)
		}
		if len(pasteLines) >= 4 {
			if got := a.ForPrompt("zz one\nzz two", false).ExtractLive(screen, ""); got != "" {
				t.Fatalf("unrelated short 2-line prompt matched %d-line paste: %q\nscreen:\n%s", len(pasteLines), got, screen)
			}
		}
		if useChars && pasteRunes >= 7 {
			if got := a.ForPrompt("zz old", false).ExtractLive(screen, ""); got != "" {
				t.Fatalf("unrelated short prompt matched %d-char paste: %q\nscreen:\n%s", pasteRunes, got, screen)
			}
		}
	})
}

func FuzzLiveScreenLineEndings(f *testing.F) {
	f.Add("> prompt\n\nanswer\n⠋ Thinking…\n")
	f.Add("\n \n")
	f.Fuzz(func(t *testing.T, screen string) {
		if len(screen) > 4096 || strings.ContainsRune(screen, '\r') {
			t.Skip()
		}
		a := new(Agent)
		snapshot := func(s string) []string {
			count, prompt := a.ExtractTurn(s)
			return []string{fmt.Sprint(count), prompt, a.ExtractLive(s, ""), a.ExtractBaseline(s), a.ExtractStatus(s), a.ExtractActivity(s)}
		}
		want := snapshot(screen)
		for _, sep := range []string{"\r\n", "\r"} {
			if got := snapshot(strings.ReplaceAll(screen, "\n", sep)); !slices.Equal(got, want) {
				t.Fatalf("line ending %q: %q vs %q", sep, got, want)
			}
		}
	})
}
