package gitref

import (
	"bufio"
	"bytes"
	"io"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ironpark/mako/internal/wire/protocol"
)

const (
	// DefaultSearchMaxMatches is the default total match cap for cross-file diff search.
	DefaultSearchMaxMatches = 500
	// HardSearchMaxMatches is the upper bound on total matches returned by diff search.
	HardSearchMaxMatches = 1000
	// PerFileSearchMaxMatches prevents a single large file (e.g. a lockfile) from
	// consuming the entire search result budget.
	PerFileSearchMaxMatches = 50
	// MaxSearchSnippetRunes bounds each returned match snippet in runes.
	MaxSearchSnippetRunes = 300
	// MaxShownDiffLines matches the native GUI's inline diff display cap so matches
	// beyond this line index are flagged as drawer_only.
	MaxShownDiffLines = 2000
	// MaxSearchFileBytes skips untracked files larger than 4 MiB during diff search.
	MaxSearchFileBytes = 4 << 20
)

// runeFoldEqual reports whether a and b are equal under Unicode simple case folding.
func runeFoldEqual(a, b rune) bool {
	if a == b {
		return true
	}
	if a < utf8.RuneSelf && b < utf8.RuneSelf {
		if a >= 'A' && a <= 'Z' {
			a += 'a' - 'A'
		}
		if b >= 'A' && b <= 'Z' {
			b += 'a' - 'A'
		}
		return a == b
	}
	if unicode.ToLower(a) == unicode.ToLower(b) {
		return true
	}
	for r := unicode.SimpleFold(a); r != a; r = unicode.SimpleFold(r) {
		if r == b {
			return true
		}
	}
	return false
}

// PrefixFold reports whether s begins with prefix under Unicode case folding,
// returning the byte length consumed in s.
func PrefixFold(s, prefix string) (int, bool) {
	i := 0
	for _, p := range prefix {
		if i >= len(s) {
			return 0, false
		}
		r, w := utf8.DecodeRuneInString(s[i:])
		if !runeFoldEqual(r, p) {
			return 0, false
		}
		i += w
	}
	return i, true
}

// IndexFold returns where needle is first found in s at or after byte offset
// from under Unicode case folding, as the byte range [lo, hi) of s. lo is -1
// when not found. The returned offsets are always valid byte boundaries in s.
func IndexFold(s, needle string, from int) (lo, hi int) {
	if needle == "" {
		return -1, -1
	}
	start := max(from, 0)
	for i := start; i < len(s); {
		if j, ok := PrefixFold(s[i:], needle); ok {
			return i, i + j
		}
		_, w := utf8.DecodeRuneInString(s[i:])
		i += w
	}
	return -1, -1
}

// FindFoldSpans returns all non-overlapping [lo, hi) byte ranges in s matching
// needle under Unicode case folding.
func FindFoldSpans(s, needle string) [][2]int {
	if needle == "" || s == "" {
		return nil
	}
	var spans [][2]int
	for pos := 0; pos < len(s); {
		lo, hi := IndexFold(s, needle, pos)
		if lo < 0 || hi <= lo {
			break
		}
		spans = append(spans, [2]int{lo, hi})
		pos = hi
	}
	return spans
}

// ClipSearchSnippet sanitizes s to valid UTF-8 and clips it to at most maxRunes
// runes on rune boundaries, centering around the first case-folded match of
// query when the line is longer than maxRunes.
func ClipSearchSnippet(s, query string, maxRunes int) string {
	s = strings.TrimSuffix(s, "\r")
	s = strings.ToValidUTF8(s, "\uFFFD")
	if maxRunes <= 0 {
		maxRunes = MaxSearchSnippetRunes
	}
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	// Collect rune byte offsets so clipping is strictly on rune boundaries.
	offsets := make([]int, 0, len(s)+1)
	for i := range s {
		offsets = append(offsets, i)
	}
	offsets = append(offsets, len(s))
	totalRunes := len(offsets) - 1
	if totalRunes <= maxRunes {
		return s
	}

	startRune := 0
	if lo, hi := IndexFold(s, query, 0); lo >= 0 {
		matchStart := 0
		for matchStart < totalRunes && offsets[matchStart] < lo {
			matchStart++
		}
		matchEnd := matchStart
		for matchEnd < totalRunes && offsets[matchEnd] < hi {
			matchEnd++
		}
		matchLen := max(matchEnd-matchStart, 1)
		if matchLen >= maxRunes {
			startRune = matchStart
		} else {
			margin := (maxRunes - matchLen) / 2
			startRune = max(matchStart-margin, 0)
		}
		if startRune+maxRunes > totalRunes {
			startRune = max(totalRunes-maxRunes, 0)
		}
	}
	endRune := min(startRune+maxRunes, totalRunes)
	out := s[offsets[startRune]:offsets[endRune]]
	if startRune > 0 {
		out = "…" + out
	}
	if endRune < totalRunes {
		out += "…"
	}
	return out
}

// DiffSearchOptions configures ParseDiffSearchStream and SearchUntrackedReader.
type DiffSearchOptions struct {
	MaxMatches    int
	PerFileMax    int
	MaxShownLines int
}

func (o DiffSearchOptions) normalized() DiffSearchOptions {
	if o.MaxMatches <= 0 {
		o.MaxMatches = DefaultSearchMaxMatches
	}
	if o.MaxMatches > HardSearchMaxMatches {
		o.MaxMatches = HardSearchMaxMatches
	}
	if o.PerFileMax <= 0 {
		o.PerFileMax = PerFileSearchMaxMatches
	}
	if o.MaxShownLines <= 0 {
		o.MaxShownLines = MaxShownDiffLines
	}
	return o
}

// DiffSearchOutput holds the matches parsed from a unified diff stream.
type DiffSearchOutput struct {
	Matches       []*protocol.GitDiffSearchMatch
	TotalFiles    int
	Truncated     bool
	BudgetReached bool // true when total MaxMatches cap was hit (caller can kill git early)
}

// ParseDiffSearchStream parses a git unified diff stream line by line using
// bufio.Reader (no 64 KiB token cap), tracking hunk old/new line counts so
// deleted lines starting with "-- " or added lines starting with "++ " are
// never misparsed as file headers.
func ParseDiffSearchStream(r io.Reader, query string, opts DiffSearchOptions) (DiffSearchOutput, error) {
	opts = opts.normalized()
	var out DiffSearchOutput
	if query == "" {
		return out, nil
	}

	br := bufio.NewReaderSize(r, 64*1024)
	var (
		curPath        string
		curFrom        string
		curStatus      string
		curBinary      bool
		curFileMatches int
		curFileMatched bool
		shownLineIdx   int

		inHunk  bool
		oldRem  int
		newRem  int
		oldLine int64
		newLine int64
	)

	resetFile := func(aPath, bPath string) {
		curPath = bPath
		curFrom = ""
		curStatus = protocol.GitModified
		curBinary = false
		curFileMatches = 0
		curFileMatched = false
		shownLineIdx = 0
		inHunk = false
		oldRem, newRem = 0, 0
		if curPath == "" {
			curPath = aPath
		}
	}

	for {
		raw, err := br.ReadString('\n')
		if len(raw) == 0 && err == io.EOF {
			break
		}
		if err != nil && err != io.EOF {
			return out, err
		}
		line := strings.TrimSuffix(raw, "\n")

		if inHunk {
			if strings.HasPrefix(line, `\`) {
				// "\ No newline at end of file" does not consume old/new counts.
				if oldRem <= 0 && newRem <= 0 {
					inHunk = false
				}
				if err == io.EOF {
					break
				}
				continue
			}

			var op, text string
			var ol, nl int64
			if line == "" {
				// Some diff emitters omit the leading space on blank context lines.
				op = " "
				text = ""
				ol, nl = oldLine, newLine
				oldLine++
				newLine++
				oldRem--
				newRem--
			} else {
				switch line[0] {
				case '+':
					op = "+"
					text = line[1:]
					nl = newLine
					newLine++
					newRem--
				case '-':
					op = "-"
					text = line[1:]
					ol = oldLine
					oldLine++
					oldRem--
				case ' ':
					op = " "
					text = line[1:]
					ol, nl = oldLine, newLine
					oldLine++
					newLine++
					oldRem--
					newRem--
				default:
					// Unexpected header line (e.g. malformed or truncated hunk): exit hunk and re-evaluate as header.
					inHunk = false
				}
			}

			if inHunk {
				shownLineIdx++
				if oldRem <= 0 && newRem <= 0 {
					inHunk = false
				}
				if !curBinary && curPath != "" {
					cleanText := strings.TrimSuffix(text, "\r")
					if lo, _ := IndexFold(cleanText, query, 0); lo >= 0 {
						if curFileMatches >= opts.PerFileMax {
							out.Truncated = true
						} else if len(out.Matches) >= opts.MaxMatches {
							out.Truncated = true
							out.BudgetReached = true
							return out, nil
						} else {
							if !curFileMatched {
								curFileMatched = true
								out.TotalFiles++
							}
							curFileMatches++
							out.Matches = append(out.Matches, &protocol.GitDiffSearchMatch{
								Path:       strings.ToValidUTF8(curPath, "\uFFFD"),
								From:       strings.ToValidUTF8(curFrom, "\uFFFD"),
								Status:     curStatus,
								Op:         op,
								OldLine:    ol,
								NewLine:    nl,
								Text:       ClipSearchSnippet(cleanText, query, MaxSearchSnippetRunes),
								DrawerOnly: shownLineIdx > opts.MaxShownLines,
							})
						}
					}
				}
				if err == io.EOF {
					break
				}
				continue
			}
		}

		// Outside hunk body: parse file headers and hunk headers.
		line = strings.TrimSuffix(line, "\r")
		switch {
		case strings.HasPrefix(line, "diff --git "):
			aPath, bPath := parseDiffGitHeader(line)
			resetFile(aPath, bPath)
		case strings.HasPrefix(line, "new file mode "):
			curStatus = protocol.GitAdded
		case strings.HasPrefix(line, "deleted file mode "):
			curStatus = protocol.GitDeleted
		case strings.HasPrefix(line, "rename from "):
			curFrom = trimDiffHeaderPath(strings.TrimPrefix(line, "rename from "))
			curStatus = protocol.GitRenamed
		case strings.HasPrefix(line, "rename to "):
			curPath = trimDiffHeaderPath(strings.TrimPrefix(line, "rename to "))
			curStatus = protocol.GitRenamed
		case strings.HasPrefix(line, "Binary files ") || line == "GIT binary patch":
			curBinary = true
		case strings.HasPrefix(line, "--- "):
			p := trimDiffHeaderPath(strings.TrimPrefix(line, "--- "))
			if p == "/dev/null" {
				curStatus = protocol.GitAdded
			} else if p, ok := strings.CutPrefix(p, "a/"); ok {
				if curStatus == protocol.GitDeleted || curPath == "" {
					curPath = p
				}
			}
		case strings.HasPrefix(line, "+++ "):
			p := trimDiffHeaderPath(strings.TrimPrefix(line, "+++ "))
			if p == "/dev/null" {
				curStatus = protocol.GitDeleted
			} else if p, ok := strings.CutPrefix(p, "b/"); ok {
				curPath = p
			}
		case strings.HasPrefix(line, "@@ "):
			if os, oc, ns, nc, ok := ParseHunkRange(line); ok {
				oldLine, newLine = os, ns
				oldRem, newRem = oc, nc
				inHunk = oldRem > 0 || newRem > 0
				shownLineIdx++
			}
		}

		if err == io.EOF {
			break
		}
	}
	return out, nil
}

// ParseHunkRange parses a unified diff hunk header "@@ -a[,b] +c[,d] @@".
// Omitted counts default to 1; explicit ",0" returns 0.
func ParseHunkRange(hdr string) (oldStart int64, oldCount int, newStart int64, newCount int, ok bool) {
	rest, found := strings.CutPrefix(hdr, "@@ ")
	if !found {
		return 0, 0, 0, 0, false
	}
	end := strings.Index(rest, " @@")
	if end < 0 {
		return 0, 0, 0, 0, false
	}
	fields := strings.Fields(rest[:end])
	if len(fields) < 2 || !strings.HasPrefix(fields[0], "-") || !strings.HasPrefix(fields[1], "+") {
		return 0, 0, 0, 0, false
	}
	os, oc, ok1 := parseRangeSpec(fields[0][1:])
	ns, nc, ok2 := parseRangeSpec(fields[1][1:])
	if !ok1 || !ok2 {
		return 0, 0, 0, 0, false
	}
	return os, oc, ns, nc, true
}

func parseRangeSpec(spec string) (start int64, count int, ok bool) {
	sStr, cStr, hasComma := strings.Cut(spec, ",")
	s, err := strconv.ParseInt(sStr, 10, 64)
	if err != nil || s < 0 {
		return 0, 0, false
	}
	if !hasComma {
		return s, 1, true
	}
	c, err := strconv.Atoi(cStr)
	if err != nil || c < 0 {
		return 0, 0, false
	}
	return s, c, true
}

func parseDiffGitHeader(line string) (aPath, bPath string) {
	rest := strings.TrimPrefix(line, "diff --git ")
	// With -c core.quotePath=false --src-prefix=a/ --dst-prefix=b/, the format is
	// "a/<path1> b/<path2>". Split on " b/" from the right when unquoted, or parse
	// quoted tokens if a path contains control characters.
	if strings.HasPrefix(rest, `"`) {
		aTok, after, ok := unquoteDiffToken(rest)
		if ok {
			after = strings.TrimLeft(after, " ")
			bTok, _, _ := unquoteDiffToken(after)
			return strings.TrimPrefix(aTok, "a/"), strings.TrimPrefix(bTok, "b/")
		}
	}
	if idx := strings.Index(rest, " b/"); idx >= 0 {
		a := strings.TrimPrefix(rest[:idx], "a/")
		b := rest[idx+3:]
		return a, b
	}
	return "", ""
}

func trimDiffHeaderPath(raw string) string {
	// Git appends a trailing tab when filenames contain spaces without quoting.
	p, _, _ := strings.Cut(raw, "\t")
	if strings.HasPrefix(p, `"`) {
		if u, _, ok := unquoteDiffToken(p); ok {
			return u
		}
	}
	return p
}

func unquoteDiffToken(s string) (unquoted, rest string, ok bool) {
	if !strings.HasPrefix(s, `"`) {
		tok, after, _ := strings.Cut(s, " ")
		return tok, after, true
	}
	for i := 1; i < len(s); i++ {
		if s[i] == '\\' {
			i++
			continue
		}
		if s[i] == '"' {
			u, err := strconv.Unquote(s[:i+1])
			if err != nil {
				return s[1:i], s[i+1:], true
			}
			return u, s[i+1:], true
		}
	}
	return s, "", false
}

// SearchUntrackedReader scans a non-ignored untracked file for query matches,
// appending them to out. Files larger than MaxSearchFileBytes or containing a
// NUL byte in the first 8000 bytes are skipped.
func SearchUntrackedReader(filePath, query string, r io.Reader, opts DiffSearchOptions, out *DiffSearchOutput) error {
	if query == "" || filePath == "" || out == nil {
		return nil
	}
	opts = opts.normalized()
	if out.BudgetReached || len(out.Matches) >= opts.MaxMatches {
		out.BudgetReached = true
		return nil
	}

	// Read up to MaxSearchFileBytes+1 to detect oversized files cleanly.
	limited := io.LimitReader(r, MaxSearchFileBytes+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return err
	}
	if len(data) > MaxSearchFileBytes {
		return nil
	}
	sample := data
	if len(sample) > 8000 {
		sample = sample[:8000]
	}
	if bytes.IndexByte(sample, 0) >= 0 {
		return nil // binary
	}

	var (
		lineNo      int64
		fileMatches int
		fileMatched bool
		cleanPath   = strings.ToValidUTF8(filePath, "\uFFFD")
	)
	s := string(data)
	for len(s) > 0 {
		var line string
		if idx := strings.IndexByte(s, '\n'); idx >= 0 {
			line = s[:idx]
			s = s[idx+1:]
		} else {
			line = s
			s = ""
		}
		lineNo++
		line = strings.TrimSuffix(line, "\r")
		if lo, _ := IndexFold(line, query, 0); lo < 0 {
			continue
		}
		if fileMatches >= opts.PerFileMax {
			out.Truncated = true
			break
		}
		if len(out.Matches) >= opts.MaxMatches {
			out.Truncated = true
			out.BudgetReached = true
			return nil
		}
		if !fileMatched {
			fileMatched = true
			out.TotalFiles++
		}
		fileMatches++
		// Untracked file diff has 1 hunk header before line 1, so displayed line index is lineNo + 1.
		out.Matches = append(out.Matches, &protocol.GitDiffSearchMatch{
			Path:       cleanPath,
			Status:     protocol.GitAdded,
			Op:         "+",
			NewLine:    lineNo,
			Text:       ClipSearchSnippet(line, query, MaxSearchSnippetRunes),
			DrawerOnly: int(lineNo+1) > opts.MaxShownLines,
		})
	}
	return nil
}
