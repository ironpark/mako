package agy

import (
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// promptEcho is the echo of one user prompt: lines[start:end].
type promptEcho struct {
	start, end int
	divided    bool // a turn divider sits above it
	anchored   bool // it is one of exactly the anchor
}

// userPromptEchoes lists the user prompt echoes of body, top to bottom,
// skipping code fences in replies. An echo of exactly anchor, the user's
// latest prompt when known, spans all of its lines; any other ends where
// agy's layout says (promptEchoEnd).
func userPromptEchoes(body, anchor []string) []promptEcho {
	var echoes []promptEcho
	inFence := false
	for i := 0; i < len(body); i++ {
		line := body[i]
		if isFenceLine(line) {
			inFence = !inFence
			continue
		}
		if inFence || !isUserPromptLine(line) {
			continue
		}
		divided := i > 0 && isTurnDivider(body[i-1]) ||
			i > 1 && strings.TrimSpace(body[i-1]) == "" && isTurnDivider(body[i-2])
		end, anchored := anchoredEchoEnd(body, i, anchor)
		if !anchored {
			end = promptEchoEnd(body, i)
		}
		echoes = append(echoes, promptEcho{start: i, end: end, divided: divided, anchored: anchored})
		i = end - 1
	}
	return echoes
}

// anchoredEchoEnd returns the end of the echo opened at lines[i] if it is
// one of exactly anchor: each of anchor's lines in turn, hard-wrapped over
// screen lines or not (whitespace aside, as agy wraps CJK text between
// any two characters), each blank one a blank line. When agy collapses a
// pasted segment on screen into an inline placeholder token
// ("[Pasted text #N +M lines]" or "[Pasted text #N M chars]") while logging
// the expanded text in USER_INPUT, the placeholder matches the corresponding
// segment in anchor without introducing blank-line ambiguity.
func anchoredEchoEnd(lines []string, i int, anchor []string) (end int, ok bool) {
	if len(anchor) == 0 {
		return 0, false
	}
	if end, ok := anchoredExactEchoEnd(lines, i, anchor); ok {
		return end, true
	}
	return anchoredPasteEchoEnd(lines, i, anchor)
}

func anchoredExactEchoEnd(lines []string, i int, anchor []string) (end int, ok bool) {
	j := i
	first := true
	for _, want := range anchor {
		want = withoutSpace(want)
		if want == "" {
			if j >= len(lines) || strings.TrimSpace(lines[j]) != "" {
				return 0, false
			}
			j++
			continue
		}
		var got string
		for got != want {
			if j >= len(lines) {
				return 0, false
			}
			l := lines[j]
			if first {
				l, first = strings.TrimPrefix(l, "> "), false
			} else if !strings.HasPrefix(l, "  ") || strings.TrimSpace(l) == "" {
				return 0, false
			}
			got += withoutSpace(l)
			if !strings.HasPrefix(want, got) {
				return 0, false
			}
			j++
		}
	}
	// The echo ends with anchor: agy puts a blank line below an echo, so a
	// line of it there is of a longer prompt that only starts as anchor.
	if j < len(lines) && strings.TrimSpace(lines[j]) != "" {
		return 0, false
	}
	return j, true
}

type pastePlaceholder struct {
	isLines bool
	count   int
}

type screenEchoBlock struct {
	start       int
	end         int
	blanksAfter int
	validEnd    bool
	hasPaste    bool
	hasChars    bool
	lits        []string
	pastes      []pastePlaceholder
}

type rawCoord struct {
	runes int32
	u16   int32
	bytes int32
}

// anchorIndex precomputes compact text, per-line compact offsets, newline
// offsets, and (when char-count paste placeholders are present) raw coordinate
// maps from compact byte offsets back to anchor's pre-withoutSpace coordinates.
// Building this once per anchoredPasteEchoEnd avoids per-candidate allocations.
type anchorIndex struct {
	lines        []string
	compact      string
	lineStart    []int // compact byte offset where anchor line r starts (len = len(anchor)+1)
	nlOffsets    []int // compact byte offset of newline after anchor line r (len = max(0, len(anchor)-1))
	lineRawStart []rawCoord
	lineRawEnd   []rawCoord
	rawStart     []rawCoord // raw offset of the compact rune starting at compact byte c (len = len(compact)+1)
	rawEnd       []rawCoord // raw offset right after the compact rune ending at compact byte c (len = len(compact)+1)
}

func buildAnchorIndex(anchor []string, needRawCoords bool) *anchorIndex {
	n := len(anchor)
	idx := &anchorIndex{
		lines:     make([]string, n),
		lineStart: make([]int, n+1),
		nlOffsets: make([]int, max(0, n-1)),
	}
	totalCompact := 0
	for r, l := range anchor {
		c := withoutSpace(l)
		idx.lines[r] = c
		totalCompact += len(c)
	}

	var b strings.Builder
	b.Grow(totalCompact)
	if needRawCoords {
		idx.lineRawStart = make([]rawCoord, n)
		idx.lineRawEnd = make([]rawCoord, n)
		idx.rawStart = make([]rawCoord, totalCompact+1)
		idx.rawEnd = make([]rawCoord, totalCompact+1)
	}

	var cur rawCoord
	for r, rawLine := range anchor {
		idx.lineStart[r] = b.Len()
		if needRawCoords {
			idx.lineRawStart[r] = cur
			for p := 0; p < len(rawLine); {
				ch, sz := utf8.DecodeRuneInString(rawLine[p:])
				chU16 := int32(1)
				if ch > 0xFFFF {
					chU16 = 2
				}
				next := rawCoord{
					runes: cur.runes + 1,
					u16:   cur.u16 + chU16,
					bytes: cur.bytes + int32(sz),
				}
				if !unicode.IsSpace(ch) {
					cStart := b.Len()
					b.WriteString(rawLine[p : p+sz])
					cEnd := b.Len()
					idx.rawStart[cStart] = cur
					idx.rawEnd[cEnd] = next
				}
				cur = next
				p += sz
			}
			idx.lineRawEnd[r] = cur
			if r < n-1 {
				idx.nlOffsets[r] = b.Len()
				cur.runes++
				cur.u16++
				cur.bytes++
			}
		} else {
			b.WriteString(idx.lines[r])
			if r < n-1 {
				idx.nlOffsets[r] = b.Len()
			}
		}
	}
	idx.compact = b.String()
	idx.lineStart[n] = len(idx.compact)
	if needRawCoords {
		idx.rawStart[len(idx.compact)] = cur
	}
	return idx
}

// anchoredPasteEchoEnd matches an echo opened at lines[i] against anchor when
// one or more echo paragraphs contain agy inline paste placeholder tokens
// ("[Pasted text #N +M lines]" / "[Pasted text #N M chars]"). Every placeholder
// must plausibly match its corresponding anchor segment (fail-closed on
// line-count or raw char-count mismatch).
func anchoredPasteEchoEnd(lines []string, i int, anchor []string) (end int, ok bool) {
	anchorBlanks := 0
	for _, l := range anchor {
		if strings.TrimSpace(l) == "" {
			anchorBlanks++
		}
	}

	// Collect candidate screen echo blocks starting at lines[i], bounded by
	// the number of blank lines available in anchor. Fast-reject before
	// allocating anchorIndex when no paste placeholder appears on screen.
	var blocks []screenEchoBlock
	anyPaste := false
	anyChars := false
	totalBlanks := 0
	for j := i; j < len(lines); {
		if j > i && !strings.HasPrefix(lines[j], "  ") {
			break
		}
		bStart := j
		j++
		for j < len(lines) && strings.HasPrefix(lines[j], "  ") && strings.TrimSpace(lines[j]) != "" {
			j++
		}
		bEnd := j
		validEnd := bEnd == len(lines) || strings.TrimSpace(lines[bEnd]) == ""
		if !validEnd {
			break
		}
		blanks := 0
		for bEnd+blanks < len(lines) && strings.TrimSpace(lines[bEnd+blanks]) == "" {
			blanks++
		}

		blk := parseScreenEchoBlock(lines, bStart, bEnd, bStart == i, blanks, validEnd)
		if blk.hasPaste {
			anyPaste = true
			if blk.hasChars {
				anyChars = true
			}
		}
		blocks = append(blocks, blk)

		if blanks == 0 {
			break
		}
		totalBlanks += blanks
		if totalBlanks > anchorBlanks {
			break
		}
		j = bEnd + blanks
	}
	if !anyPaste {
		return 0, false
	}

	idx := buildAnchorIndex(anchor, anyChars)

	type matchRes struct {
		ok    bool
		exact bool
		end   int
	}
	better := func(cand, best matchRes) bool {
		if !cand.ok {
			return false
		}
		if !best.ok {
			return true
		}
		if cand.exact != best.exact {
			return cand.exact
		}
		return cand.end > best.end
	}

	memo := make(map[[2]int]matchRes)
	var match func(bi, ai int) matchRes
	match = func(bi, ai int) matchRes {
		if bi >= len(blocks) || ai >= len(idx.lines) || idx.lines[ai] == "" {
			return matchRes{}
		}
		key := [2]int{bi, ai}
		if res, cached := memo[key]; cached {
			return res
		}
		blk := blocks[bi]
		var best matchRes
		if !blk.hasPaste {
			aEnd := ai
			for aEnd < len(idx.lines) && idx.lines[aEnd] != "" {
				aEnd++
			}
			if matchExactBlock(lines, blk.start, blk.end, bi == 0, idx.lines, ai, aEnd) {
				if aEnd == len(idx.lines) {
					if blk.validEnd {
						best = matchRes{ok: true, exact: true, end: blk.end}
					}
				} else {
					aBlanks := 0
					for aEnd+aBlanks < len(idx.lines) && idx.lines[aEnd+aBlanks] == "" {
						aBlanks++
					}
					if blk.blanksAfter == aBlanks {
						best = match(bi+1, aEnd+aBlanks)
					}
				}
			}
			memo[key] = best
			return best
		}

		for aEnd := ai + 1; aEnd <= len(idx.lines); aEnd++ {
			if aEnd < len(idx.lines) && idx.lines[aEnd] != "" {
				continue
			}
			matched, exact := matchPasteBlock(blk, idx, ai, aEnd)
			if !matched {
				continue
			}
			if aEnd == len(idx.lines) {
				if blk.validEnd {
					cand := matchRes{ok: true, exact: exact, end: blk.end}
					if better(cand, best) {
						best = cand
					}
				}
				continue
			}
			aBlanks := 0
			for aEnd+aBlanks < len(idx.lines) && idx.lines[aEnd+aBlanks] == "" {
				aBlanks++
			}
			if blk.blanksAfter > 0 && blk.blanksAfter == aBlanks {
				sub := match(bi+1, aEnd+aBlanks)
				if sub.ok {
					cand := matchRes{ok: true, exact: exact && sub.exact, end: sub.end}
					if better(cand, best) {
						best = cand
					}
				}
			}
		}
		memo[key] = best
		return best
	}

	res := match(0, 0)
	if !res.ok {
		return 0, false
	}
	return res.end, true
}

func parseScreenEchoBlock(lines []string, bStart, bEnd int, isFirst bool, blanksAfter int, validEnd bool) screenEchoBlock {
	blk := screenEchoBlock{
		start:       bStart,
		end:         bEnd,
		blanksAfter: blanksAfter,
		validEnd:    validEnd,
	}
	var joined strings.Builder
	for k := bStart; k < bEnd; k++ {
		l := lines[k]
		if k == bStart && isFirst {
			l = strings.TrimPrefix(l, "> ")
		} else {
			l = strings.TrimPrefix(l, "  ")
		}
		if k > bStart {
			joined.WriteByte(' ')
		}
		joined.WriteString(l)
	}
	raw := joined.String()
	if !strings.Contains(raw, "[Pasted") {
		return blk
	}
	normBlock := strings.Join(strings.Fields(raw), " ")
	matches := pastePlaceholderRe.FindAllStringSubmatchIndex(normBlock, -1)
	if len(matches) == 0 {
		return blk
	}
	lits := make([]string, 0, len(matches)+1)
	pastes := make([]pastePlaceholder, 0, len(matches))
	hasChars := false
	prev := 0
	for _, m := range matches {
		var ph pastePlaceholder
		if m[2] >= 0 {
			n, err := strconv.Atoi(normBlock[m[2]:m[3]])
			if err != nil || n <= 0 {
				return blk
			}
			ph = pastePlaceholder{isLines: true, count: n}
		} else {
			n, err := strconv.Atoi(normBlock[m[4]:m[5]])
			if err != nil || n <= 0 {
				return blk
			}
			ph = pastePlaceholder{isLines: false, count: n}
			hasChars = true
		}
		lits = append(lits, withoutSpace(normBlock[prev:m[0]]))
		pastes = append(pastes, ph)
		prev = m[1]
	}
	lits = append(lits, withoutSpace(normBlock[prev:]))
	blk.hasPaste = true
	blk.hasChars = hasChars
	blk.lits = lits
	blk.pastes = pastes
	return blk
}

func matchExactBlock(lines []string, bStart, bEnd int, isFirst bool, anchorLines []string, aStart, aEnd int) bool {
	j := bStart
	first := isFirst
	for a := aStart; a < aEnd; a++ {
		want := anchorLines[a]
		var got string
		for got != want {
			if j >= bEnd {
				return false
			}
			l := lines[j]
			if first {
				l, first = strings.TrimPrefix(l, "> "), false
			} else if !strings.HasPrefix(l, "  ") {
				return false
			}
			got += withoutSpace(l)
			if !strings.HasPrefix(want, got) {
				return false
			}
			j++
		}
	}
	return j == bEnd
}

func matchPasteBlock(blk screenEchoBlock, idx *anchorIndex, aStart, aEnd int) (matched, exact bool) {
	segStart := idx.lineStart[aStart]
	segEnd := idx.lineStart[aEnd]
	segCompact := idx.compact[segStart:segEnd]

	firstLit := blk.lits[0]
	if !strings.HasPrefix(segCompact, firstLit) {
		return false, false
	}
	pos := segStart + len(firstLit)

	lastLit := blk.lits[len(blk.lits)-1]
	if !strings.HasSuffix(idx.compact[pos:segEnd], lastLit) {
		return false, false
	}
	endPos := segEnd - len(lastLit)

	segNL := idx.nlOffsets[aStart : aEnd-1]

	// Fast path for the common single-placeholder block: zero allocations.
	if len(blk.pastes) == 1 {
		return pasteSpanOK(idx, blk.pastes[0], pos, endPos, segStart, segEnd, aStart, aEnd, segNL)
	}

	type spanRes struct {
		ok    bool
		exact bool
	}
	memo := make(map[[2]int]spanRes)
	var solve func(k, cur int) spanRes
	solve = func(k, cur int) spanRes {
		if k == len(blk.pastes)-1 {
			ok, ex := pasteSpanOK(idx, blk.pastes[k], cur, endPos, segStart, segEnd, aStart, aEnd, segNL)
			return spanRes{ok: ok, exact: ex}
		}
		key := [2]int{k, cur}
		if res, cached := memo[key]; cached {
			return res
		}
		ph := blk.pastes[k]
		lit := blk.lits[k+1]
		var best spanRes
		trySplit := func(cand, nextPos int) bool {
			if ok, ex := pasteSpanOK(idx, ph, cur, cand, segStart, segEnd, aStart, aEnd, segNL); ok {
				sub := solve(k+1, nextPos)
				if sub.ok {
					candRes := spanRes{ok: true, exact: ex && sub.exact}
					if candRes.exact {
						best = candRes
						return true // cannot beat exact
					}
					if !best.ok {
						best = candRes
					}
				}
			}
			return false
		}

		if lit != "" {
			for searchFrom := cur; searchFrom <= endPos-len(lit); {
				rel := strings.Index(idx.compact[searchFrom:endPos], lit)
				if rel < 0 {
					break
				}
				cand := searchFrom + rel
				if exceedsPasteUpperBound(idx, ph, cur, cand, segNL) {
					break
				}
				if trySplit(cand, cand+len(lit)) {
					break
				}
				searchFrom = cand + 1
			}
		} else if ph.isLines {
			// Adjacent placeholders with no literal between them: try newline
			// boundaries (and one rune past each newline when the first paste
			// ends mid-line before the next paste starts).
			for nlIdx := sort.SearchInts(segNL, cur); nlIdx < len(segNL) && segNL[nlIdx] <= endPos; nlIdx++ {
				nl := segNL[nlIdx]
				if exceedsPasteUpperBound(idx, ph, cur, nl, segNL) {
					break
				}
				if trySplit(nl, nl) {
					break
				}
				if nl < endPos {
					_, sz := utf8.DecodeRuneInString(idx.compact[nl:endPos])
					if next := nl + sz; next <= endPos && !exceedsPasteUpperBound(idx, ph, cur, next, segNL) {
						if trySplit(next, next) {
							break
						}
					}
				}
			}
		} else {
			// Adjacent char-count placeholder with no literal separator: step
			// through rune boundaries until raw rune count exceeds ph.count.
			for cand := cur; cand < endPos; {
				_, sz := utf8.DecodeRuneInString(idx.compact[cand:endPos])
				cand += sz
				if exceedsPasteUpperBound(idx, ph, cur, cand, segNL) {
					break
				}
				if trySplit(cand, cand) {
					break
				}
			}
		}

		memo[key] = best
		return best
	}

	res := solve(0, pos)
	return res.ok, res.exact
}

func exceedsPasteUpperBound(idx *anchorIndex, ph pastePlaceholder, lo, hi int, segNL []int) bool {
	if hi < lo {
		return false
	}
	if ph.isLines {
		if lo+1 >= hi {
			return false
		}
		strictNL := sort.SearchInts(segNL, hi) - sort.SearchInts(segNL, lo+1)
		return strictNL > ph.count
	}
	if hi <= lo {
		return false
	}
	minRunes := int(idx.rawEnd[hi].runes - idx.rawStart[lo].runes)
	return minRunes > ph.count
}

func pasteSpanOK(idx *anchorIndex, ph pastePlaceholder, lo, hi, segStart, segEnd, aStart, aEnd int, segNL []int) (ok, exact bool) {
	if hi < lo || ph.count <= 0 {
		return false, false
	}
	atStartEdge := aStart == 0 && lo == 0
	atEndEdge := aEnd == len(idx.lines) && hi == len(idx.compact)

	if ph.isLines {
		inclNL := sort.SearchInts(segNL, hi+1) - sort.SearchInts(segNL, lo)
		var strictNL int
		if lo+1 < hi {
			strictNL = sort.SearchInts(segNL, hi) - sort.SearchInts(segNL, lo+1)
		}
		if inclNL == 0 || (hi == lo && inclNL < 2) {
			return false, false
		}
		// TrimSpace never adds lines, so internal newlines can never exceed count.
		if strictNL > ph.count {
			return false, false
		}
		// Exact match covers both "+M lines" = extra newlines (M) and total
		// lines (M-1 newlines), plus a single trimmed trailing newline.
		if inclNL >= ph.count-1 {
			return true, true
		}
		// At outer prompt boundaries of larger pastes, allow 1 additional
		// trimmed blank line (e.g. a trailing newline stripped by TrimSpace
		// when the placeholder counts total lines).
		if (atStartEdge || atEndEdge) && ph.count >= 5 && inclNL >= ph.count-2 {
			return true, false
		}
		return false, false
	}

	if hi <= lo {
		return false, false
	}
	innerStart := idx.rawStart[lo]
	innerEnd := idx.rawEnd[hi]
	outerStart := idx.lineRawStart[aStart]
	if lo > segStart {
		outerStart = idx.rawEnd[lo]
	}
	outerEnd := idx.lineRawEnd[aEnd-1]
	if hi < segEnd {
		outerEnd = idx.rawStart[hi]
	}

	edgeSlack := 0
	if (atStartEdge || atEndEdge) && ph.count >= 10 {
		edgeSlack = min(16, max(1, ph.count/50))
	}

	checkRange := func(loCount, hiCount int) (valid, ex bool) {
		if ph.count >= loCount && ph.count <= hiCount {
			return true, true
		}
		if edgeSlack > 0 && ph.count >= loCount && ph.count <= hiCount+edgeSlack {
			return true, false
		}
		return false, false
	}

	// Accept raw rune count, UTF-16 code unit count (JS .length), or UTF-8 byte count.
	var anyOK bool
	for _, pair := range [3][2]int{
		{int(innerEnd.runes - innerStart.runes), int(outerEnd.runes - outerStart.runes)},
		{int(innerEnd.u16 - innerStart.u16), int(outerEnd.u16 - outerStart.u16)},
		{int(innerEnd.bytes - innerStart.bytes), int(outerEnd.bytes - outerStart.bytes)},
	} {
		v, ex := checkRange(pair[0], pair[1])
		if ex {
			return true, true
		}
		if v {
			anyOK = true
		}
	}
	return anyOK, false
}

func withoutSpace(s string) string {
	return strings.Join(strings.Fields(s), "")
}

// promptEchoEnd returns the end of the prompt echo opened at lines[i]: the
// non-blank lines below it that agy indents as the prompt's own, up to the
// blank line that separates the echo from the next item. A prompt's text is
// the user's, so its continuation lines may look like anything a reply
// holds; only agy's own items, which are never part of an echo, end it.
func promptEchoEnd(lines []string, i int) int {
	j := i + 1
	for j < len(lines) && isPromptContinuation(lines[j]) {
		j++
	}
	return j
}

func isPromptContinuation(line string) bool {
	if isUserPromptLine(line) {
		return true // a prompt echoed with "> " on every line
	}
	if !strings.HasPrefix(line, "  ") || strings.TrimSpace(line) == "" {
		return false
	}
	// Only agy's own indented items end an echo; a prompt's own text may
	// read like any chrome that is not drawn there ("Tip: ..." included).
	return !isToolHeader(line) && !isToolDetail(line) && !isThoughtHeader(line) &&
		!isBoxStart(line) && !isAnnouncementLine(line) && !isInterruptedBanner(line) &&
		!isSpinnerLine(line) && !isArtifactTipLine(line) && !isSwarmChromeLine(line) &&
		!isTaskDockLine(line) && !isDockOverflowLine(line) && !isExpandHint(line)
}

// findCurrentTurnStart locates the first line after the latest user prompt
// echo, preferring one under a turn divider. Returns ok=false if only the
// splash banner is present, or if where the turn on screen starts is not
// known: with anchor, the user's latest logged prompt, whenever answered is
// true (so the turn on screen is of a newer prompt not logged yet) or whenever
// the latest echo does not match anchor (fail-closed so an unlogged
// multi-paragraph prompt can never leak its later paragraphs as the reply).
func findCurrentTurnStart(lines, anchor []string, answered bool) (start int, ok bool) {
	if len(anchor) > 0 && answered {
		return 0, false
	}
	echoes := userPromptEchoes(lines, anchor)
	if len(echoes) == 0 {
		return 0, !hasSplashBanner(lines)
	}
	latest := echoes[len(echoes)-1]
	for _, e := range slices.Backward(echoes) {
		if e.divided {
			latest = e
			break
		}
	}
	if len(anchor) == 0 || latest.anchored {
		return latest.end, true
	}
	return 0, false
}
