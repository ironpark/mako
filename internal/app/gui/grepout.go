package gui

import (
	"strconv"
	"strings"

	"github.com/ironpark/ggrep/regexp"
)

// A search's output is ripgrep's, as the agents run it: "path:line:text"
// over several files, "line:text" in one, a path a line when it lists the
// files that match, with "--" between runs of context and a line that
// says how many it found. grepOutput reads it back into its matches, so
// the chat can number them, group them by file and mark what matched.

// grepLine is a line of a search's output.
type grepLine struct {
	File string // "" in a search of one file, and for a line of no file
	Line int    // 0 when it says none
	Text string
	Gap  bool // the "--" between runs of context
}

// grepOutput is a search's output read back.
type grepOutput struct {
	Lines []grepLine
	Files bool // a list of the files that match, not of the lines
	Hits  int  // the matches: lines, or files for a list of them
}

// grepMatchRE reads "path:12:text", a match, and grepContextRE
// "path-12-text", a line of context about one; grepNumRE reads "12:text"
// in a search of one file.
var (
	grepMatchRE   = regexp.MustCompile(`^(.+?):(\d+):(.*)$`)
	grepContextRE = regexp.MustCompile(`^(.+?)-(\d+)-(.*)$`)
	grepNumRE     = regexp.MustCompile(`^(\d+)[:-](.*)$`)
)

// readGrep reads result, the output of a search of mode, as the canonical
// search arguments name it ("content", "files_with_matches", "count", or
// "" for the agent's default).
func readGrep(result, mode string) grepOutput {
	var out grepOutput
	files := mode == "files_with_matches" || mode == "files"
	lines := strings.Split(strings.TrimRight(result, "\n"), "\n")
	if mode == "" && looksLikePaths(lines) {
		files = true
	}
	out.Files = files
	for _, l := range lines {
		switch {
		case strings.TrimSpace(l) == "", tallyLine(l):
			continue
		case l == "--":
			out.Lines = append(out.Lines, grepLine{Gap: true})
			continue
		case files:
			out.Lines = append(out.Lines, grepLine{File: l})
			out.Hits++
			continue
		}
		line, hit := grepRead(l)
		out.Lines = append(out.Lines, line)
		if hit {
			out.Hits++
		}
	}
	return out
}

// grepRead reads a line of a search's output of lines, and whether it is
// a match rather than context about one.
func grepRead(l string) (grepLine, bool) {
	if m := grepNumRE.FindStringSubmatch(l); m != nil {
		n, _ := strconv.Atoi(m[1])
		return grepLine{Line: n, Text: m[2]}, l[len(m[1])] == ':'
	}
	if m := grepMatchRE.FindStringSubmatch(l); m != nil {
		n, _ := strconv.Atoi(m[2])
		return grepLine{File: m[1], Line: n, Text: m[3]}, true
	}
	if m := grepContextRE.FindStringSubmatch(l); m != nil {
		n, _ := strconv.Atoi(m[2])
		return grepLine{File: m[1], Line: n, Text: m[3]}, false
	}
	return grepLine{Text: l}, true
}

// tallyLine reports whether l is the line an agent's search tool adds to
// say how much it found, not a match.
func tallyLine(l string) bool {
	for _, p := range []string{"Found ", "No files found", "No matches found"} {
		if strings.HasPrefix(l, p) {
			return true
		}
	}
	return false
}

// looksLikePaths reports whether every line of a search's output is a path
// alone: the files that match, which a search lists when asked nothing
// else.
func looksLikePaths(lines []string) bool {
	seen := false
	for _, l := range lines {
		if strings.TrimSpace(l) == "" || tallyLine(l) {
			continue
		}
		if grepNumRE.MatchString(l) || grepMatchRE.MatchString(l) || strings.ContainsAny(l, " \t") {
			return false
		}
		seen = true
	}
	return seen
}

// grepHits are the spans of text pattern matches, as byte offsets; none
// for a pattern Go cannot read as a regular expression.
func grepHits(re *regexp.Regexp, text string) [][2]int {
	if re == nil {
		return nil
	}
	var out [][2]int
	for _, m := range re.FindAllStringIndex(text, maxInlineSearchSpans) {
		if m[1] > m[0] {
			out = append(out, [2]int{m[0], m[1]})
		}
	}
	return out
}

// grepPattern compiles a search's pattern as ripgrep reads it, near
// enough: Go's syntax is a subset of its; nil for one Go does not read.
func grepPattern(pattern string) *regexp.Regexp {
	if pattern == "" {
		return nil
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return nil
	}
	return re
}
