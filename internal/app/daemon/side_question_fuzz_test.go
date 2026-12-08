package daemon

import (
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ironpark/mako/internal/agent"
)

// FuzzComposerHoldsOnly draws a side-question command into an agent's
// prompt, hard-wrapped at any width as a terminal wraps it, and checks that
// the prompt is found to hold exactly the command, and not once the user
// typed more after it: an aborted side question deletes only a prompt that
// holds its paste alone.
func FuzzComposerHoldsOnly(f *testing.F) {
	f.Add("what is running?", uint8(40), uint8(0), "and more")
	f.Add("지금 무엇을 실행 중이야? 로그를 보여줘", uint8(17), uint8(1), "x")
	f.Add("a", uint8(3), uint8(2), "b")

	glyphs := []string{"❯", "›", ">"}
	f.Fuzz(func(t *testing.T, question string, width, glyph uint8, extra string) {
		q := agent.NormalizeSideQuestion(question)
		more := agent.NormalizeSideQuestion(extra)
		if q == "" || more == "" || !utf8.ValidString(q) {
			return
		}
		if strings.ContainsAny(q+more, "│┃─━═╭╮╰╯┌┐└┘├┤┬┴┼") {
			return // the composer's own frame, which plain text cannot tell from it
		}
		cmd := "/btw " + q
		g := glyphs[int(glyph)%len(glyphs)]
		w := 8 + int(width)%72

		draw := func(text string) string {
			runes := []rune(text)
			var b strings.Builder
			b.WriteString("✻ Pondering… (5s · esc to interrupt)\n")
			b.WriteString(strings.Repeat("─", w+4) + "\n")
			for i := 0; i < len(runes); i += w {
				lead := "  "
				if i == 0 {
					lead = g + " "
				}
				b.WriteString(lead + string(runes[i:min(i+w, len(runes))]) + "\n")
			}
			b.WriteString(strings.Repeat("─", w+4) + "\n")
			b.WriteString("  ? for shortcuts\n")
			return b.String()
		}
		if strings.Count(draw(cmd), "\n") > 12 {
			return // the echo is looked for in the bottom twelve lines
		}
		for line := range strings.SplitSeq(draw(cmd), "\n") {
			t := strings.TrimSpace(line)
			if strings.HasPrefix(line, "  ") && t != "" && (isComposerBorderLine(line) ||
				slices.ContainsFunc(glyphs, func(g string) bool { return strings.HasPrefix(t, g) })) {
				// The command wrapped into a line that reads as a border or
				// another prompt: its echo is not verified, and the paste is
				// left in place, which fails closed.
				return
			}
		}

		if screen := draw(cmd); !composerHoldsOnly(screen, cmd) {
			t.Fatalf("prompt holding exactly %q not recognized:\n%s", cmd, screen)
		}
		if screen := draw(cmd + " " + more); composerHoldsOnly(screen, cmd) {
			t.Fatalf("prompt holding %q taken for %q alone:\n%s", cmd+" "+more, cmd, screen)
		}
		if screen := draw(more + " " + cmd); composerHoldsOnly(screen, cmd) {
			t.Fatalf("prompt holding %q taken for %q alone:\n%s", more+" "+cmd, cmd, screen)
		}
	})
}
