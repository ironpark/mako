package gitref

import (
	"bufio"
	"bytes"
	"context"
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

// canonFold maps a rune to the unique canonical representative of its Unicode
// simple case-folding equivalence class. Two runes match under simple case
// folding if and only if canonFold(a) == canonFold(b).
func canonFold(r rune) rune {
	if r < utf8.RuneSelf {
		if r >= 'A' && r <= 'Z' {
			return r + ('a' - 'A')
		}
		return r
	}
	best := r
	if lo := unicode.ToLower(r); lo < utf8.RuneSelf {
		return lo
	} else if lo < best {
		best = lo
	}
	for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
		if f < utf8.RuneSelf {
			if f >= 'A' && f <= 'Z' {
				return f + ('a' - 'A')
			}
			return f
		}
		if f < best {
			best = f
		}
	}
	return best
}

// runeFoldEqual reports whether a and b are equal under Unicode simple case folding.
func runeFoldEqual(a, b rune) bool {
	return a == b || canonFold(a) == canonFold(b)
}

// FoldMatcher performs linear-time O(len(s) + len(needle)) Unicode
// simple-case-folded substring matching with O(len(needle)) memory.
type FoldMatcher struct {
	pat []rune
	lps []int
}

// NewFoldMatcher compiles needle for repeated linear-time case-folded searches.
func NewFoldMatcher(needle string) *FoldMatcher {
	if needle == "" {
		return &FoldMatcher{}
	}
	pat := make([]rune, 0, len(needle))
	for _, r := range needle {
		pat = append(pat, canonFold(r))
	}
	lps := make([]int, len(pat))
	for i, l := 1, 0; i < len(pat); {
		if pat[i] == pat[l] {
			l++
			lps[i] = l
			i++
		} else if l > 0 {
			l = lps[l-1]
		} else {
			lps[i] = 0
			i++
		}
	}
	return &FoldMatcher{pat: pat, lps: lps}
}

// Index returns the first byte range [lo, hi) in s at or after byte offset from
// matching the compiled needle, or (-1, -1) if not found.
func (m *FoldMatcher) Index(s string, from int) (lo, hi int) {
	lo, hi, _ = m.IndexCtx(context.Background(), s, from)
	return lo, hi
}

// IndexCtx is Index with periodic context cancellation checks on long lines so
// search timeouts bound CPU work inside a single large line.
func (m *FoldMatcher) IndexCtx(ctx context.Context, s string, from int) (lo, hi int, err error) {
	if m == nil || len(m.pat) == 0 {
		return -1, -1, nil
	}
	start := max(from, 0)
	if start >= len(s) {
		return -1, -1, nil
	}
	pat := m.pat
	lps := m.lps
	mLen := len(pat)
	// Ring buffer of byte start offsets for the most recent mLen decoded runes.
	ring := make([]int, mLen)
	runeIdx := 0
	j := 0
	nextCheck := start + 4096

	for i := start; i < len(s); {
		if ctx != nil && i >= nextCheck {
			if err := ctx.Err(); err != nil {
				return -1, -1, err
			}
			nextCheck = i + 4096
		}
		var r rune
		var w int
		if b := s[i]; b < utf8.RuneSelf {
			if b >= 'A' && b <= 'Z' {
				r = rune(b + ('a' - 'A'))
			} else {
				r = rune(b)
			}
			w = 1
		} else {
			r, w = utf8.DecodeRuneInString(s[i:])
			r = canonFold(r)
		}
		ring[runeIdx%mLen] = i
		for j > 0 && r != pat[j] {
			j = lps[j-1]
		}
		if r == pat[j] {
			j++
			if j == mLen {
				matchStartIdx := runeIdx - mLen + 1
				return ring[matchStartIdx%mLen], i + w, nil
			}
		}
		runeIdx++
		i += w
	}
	return -1, -1, nil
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
	return NewFoldMatcher(needle).Index(s, from)
}

// FindFoldSpans returns all non-overlapping [lo, hi) byte ranges in s matching
// needle under Unicode case folding.
func FindFoldSpans(s, needle string) [][2]int {
	return FindFoldSpansLimit(s, needle, 0)
}

// FindFoldSpansLimit returns up to maxSpans (unlimited when <= 0)
// non-overlapping [lo, hi) byte ranges in s matching needle in O(len(s)) time.
func FindFoldSpansLimit(s, needle string, maxSpans int) [][2]int {
	if needle == "" || s == "" {
		return nil
	}
	m := NewFoldMatcher(needle)
	var spans [][2]int
	for pos := 0; pos < len(s); {
		lo, hi := m.Index(s, pos)
		if lo < 0 || hi <= lo {
			break
		}
		spans = append(spans, [2]int{lo, hi})
		if maxSpans > 0 && len(spans) >= maxSpans {
			break
		}
		pos = hi
	}
	return spans
}

// FindFoldSpansExpanded expands tabs in raw to tabWidth spaces and returns the
// expanded display string together with up to maxSpans non-overlapping match
// spans computed against raw (so queries with literal tabs or spaces match the
// exact same text as backend diff search) mapped onto byte offsets in expanded.
func FindFoldSpansExpanded(raw, needle string, tabWidth, maxSpans int) (string, [][2]int) {
	if tabWidth <= 0 {
		tabWidth = 4
	}
	spaces := strings.Repeat(" ", tabWidth)
	expanded := strings.ReplaceAll(raw, "\t", spaces)
	if needle == "" || raw == "" {
		return expanded, nil
	}
	rawSpans := FindFoldSpansLimit(raw, needle, maxSpans)
	if len(rawSpans) == 0 {
		return expanded, nil
	}
	if expanded == raw {
		return expanded, rawSpans
	}
	// Map raw byte positions to expanded byte positions in a single linear pass.
	out := make([][2]int, len(rawSpans))
	rawIdx := 0
	expIdx := 0
	advanceTo := func(target int) int {
		for rawIdx < target && rawIdx < len(raw) {
			if raw[rawIdx] == '\t' {
				expIdx += tabWidth
			} else {
				expIdx++
			}
			rawIdx++
		}
		return expIdx
	}
	for i, sp := range rawSpans {
		lo := advanceTo(sp[0])
		hi := advanceTo(sp[1])
		out[i] = [2]int{lo, hi}
	}
	return expanded, out
}

// ClipSearchSnippet sanitizes s to valid UTF-8 and clips it to at most maxRunes
// runes on rune boundaries, centering around the first case-folded match of
// query when the line is longer than maxRunes. Uses O(maxRunes) work and memory
// rather than allocating per-byte offset slices for huge lines.
func ClipSearchSnippet(s, query string, maxRunes int) string {
	s = strings.TrimSuffix(s, "\r")
	if maxRunes <= 0 {
		maxRunes = MaxSearchSnippetRunes
	}
	// Fast check: if byte length <= maxRunes, rune count is guaranteed <= maxRunes.
	if len(s) <= maxRunes {
		return strings.ToValidUTF8(s, "\uFFFD")
	}
	// Check if total rune count fits within maxRunes without scanning past maxRunes+1.
	pos := 0
	count := 0
	for pos < len(s) && count <= maxRunes {
		_, w := utf8.DecodeRuneInString(s[pos:])
		pos += w
		count++
	}
	if count <= maxRunes {
		return strings.ToValidUTF8(s, "\uFFFD")
	}

	lo, hi := IndexFold(s, query, 0)
	if lo < 0 {
		// No match: take leading maxRunes runes.
		end := stepForwardRunes(s, 0, maxRunes)
		return strings.ToValidUTF8(s[:end], "\uFFFD") + "…"
	}

	// Count runes in the matched span (capped at maxRunes).
	matchRunes := 0
	for p := lo; p < hi && matchRunes < maxRunes; {
		_, w := utf8.DecodeRuneInString(s[p:hi])
		p += w
		matchRunes++
	}
	if matchRunes == 0 {
		matchRunes = 1
	}

	winStart := lo
	if matchRunes < maxRunes {
		margin := (maxRunes - matchRunes) / 2
		winStart = stepBackwardRunes(s, lo, margin)
	}
	winEnd, took := stepForwardRunesCount(s, winStart, maxRunes)
	if took < maxRunes && winStart > 0 {
		// Near the end of the line: pull winStart back to use remaining budget.
		winStart = stepBackwardRunes(s, winStart, maxRunes-took)
		winEnd = len(s)
	}

	out := strings.ToValidUTF8(s[winStart:winEnd], "\uFFFD")
	if winStart > 0 {
		out = "…" + out
	}
	if winEnd < len(s) {
		out += "…"
	}
	return out
}

func stepForwardRunes(s string, from, n int) int {
	end, _ := stepForwardRunesCount(s, from, n)
	return end
}

func stepForwardRunesCount(s string, from, n int) (end, count int) {
	pos := from
	for pos < len(s) && count < n {
		_, w := utf8.DecodeRuneInString(s[pos:])
		pos += w
		count++
	}
	return pos, count
}

func stepBackwardRunes(s string, from, n int) int {
	pos := from
	for count := 0; pos > 0 && count < n; count++ {
		_, w := utf8.DecodeLastRuneInString(s[:pos])
		pos -= w
	}
	return pos
}

// DiffSearchOptions configures ParseDiffSearchStream and SearchUntrackedReader.
type DiffSearchOptions struct {
	MaxMatches    int
	PerFileMax    int
	MaxShownLines int
	// OversizedPath optionally reports whether matches in path should be marked
	// drawer_only because the full file preview exceeds the binary/size limit.
	OversizedPath func(path string) bool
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
	return ParseDiffSearchStreamCtx(context.Background(), r, query, opts)
}

// ParseDiffSearchStreamCtx is ParseDiffSearchStream with context cancellation
// enforced both between lines and inside very long single lines.
func ParseDiffSearchStreamCtx(ctx context.Context, r io.Reader, query string, opts DiffSearchOptions) (DiffSearchOutput, error) {
	opts = opts.normalized()
	var out DiffSearchOutput
	if query == "" {
		return out, nil
	}

	matcher := NewFoldMatcher(query)
	br := bufio.NewReaderSize(r, 64*1024)
	var (
		curPath        string
		curFrom        string
		curStatus      string
		curBinary      bool
		curOversized   bool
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
		curOversized = false
		curFileMatches = 0
		curFileMatched = false
		shownLineIdx = 0
		inHunk = false
		oldRem, newRem = 0, 0
		if curPath == "" {
			curPath = aPath
		}
		if curPath != "" && opts.OversizedPath != nil {
			curOversized = opts.OversizedPath(curPath)
		}
	}

	updateOversized := func() {
		if curPath != "" && opts.OversizedPath != nil {
			curOversized = opts.OversizedPath(curPath)
		}
	}

	for {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return out, err
			}
		}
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
					lo, _, matchErr := matcher.IndexCtx(ctx, cleanText, 0)
					if matchErr != nil {
						return out, matchErr
					}
					if lo >= 0 {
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
								DrawerOnly: curOversized || shownLineIdx > opts.MaxShownLines,
							})
							// Stop immediately once the global budget is filled so we do
							// not keep streaming a huge patch, and mark the scan truncated
							// unless we have already reached EOF.
							if len(out.Matches) >= opts.MaxMatches {
								out.BudgetReached = true
								if err != io.EOF {
									out.Truncated = true
								}
								return out, nil
							}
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
			updateOversized()
		case strings.HasPrefix(line, "Binary files ") || line == "GIT binary patch":
			curBinary = true
		case strings.HasPrefix(line, "--- "):
			p := trimDiffHeaderPath(strings.TrimPrefix(line, "--- "))
			if p == "/dev/null" {
				curStatus = protocol.GitAdded
			} else if p, ok := strings.CutPrefix(p, "a/"); ok {
				if curStatus == protocol.GitDeleted || curPath == "" {
					curPath = p
					updateOversized()
				}
			}
		case strings.HasPrefix(line, "+++ "):
			p := trimDiffHeaderPath(strings.TrimPrefix(line, "+++ "))
			if p == "/dev/null" {
				curStatus = protocol.GitDeleted
			} else if p, ok := strings.CutPrefix(p, "b/"); ok {
				curPath = p
				updateOversized()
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
	// "a/<path1> b/<path2>". Split on " b/" when unquoted, or parse quoted tokens
	// if a path contains control characters.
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
	return SearchUntrackedReaderCtx(context.Background(), filePath, query, r, opts, out)
}

// SearchUntrackedReaderCtx is SearchUntrackedReader with context cancellation
// and immediate stop + truncation marking when MaxMatches is reached.
func SearchUntrackedReaderCtx(ctx context.Context, filePath, query string, r io.Reader, opts DiffSearchOptions, out *DiffSearchOutput) error {
	if query == "" || filePath == "" || out == nil {
		return nil
	}
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	opts = opts.normalized()
	if out.BudgetReached || len(out.Matches) >= opts.MaxMatches {
		out.BudgetReached = true
		out.Truncated = true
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

	matcher := NewFoldMatcher(query)
	var (
		lineNo      int64
		fileMatches int
		fileMatched bool
		cleanPath   = strings.ToValidUTF8(filePath, "\uFFFD")
	)
	s := string(data)
	for len(s) > 0 {
		if ctx != nil {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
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
		lo, _, matchErr := matcher.IndexCtx(ctx, line, 0)
		if matchErr != nil {
			return matchErr
		}
		if lo < 0 {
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
		if len(out.Matches) >= opts.MaxMatches {
			out.BudgetReached = true
			if len(s) > 0 {
				out.Truncated = true
			}
			return nil
		}
	}
	return nil
}
