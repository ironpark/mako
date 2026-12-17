package rope

import (
	"fmt"
	"math"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/stateful"
)

const maxRopeSnapshots = 8

type ropeSUT struct {
	cur      *Rope
	snaps    []*Rope
	snapNext int
}

func newRopeSUT() *ropeSUT {
	return &ropeSUT{cur: New("")}
}

func (s *ropeSUT) recordSnapshot(r *Rope) {
	if len(s.snaps) < maxRopeSnapshots {
		s.snaps = append(s.snaps, r)
		return
	}
	s.snaps[s.snapNext] = r
	s.snapNext = (s.snapNext + 1) % maxRopeSnapshots
}

type ropeModel struct {
	text     string
	snaps    []string
	snapNext int

	curHeight        int
	maxHeight        int
	heightIncreases  int
	heightDrops      int
	hadOutOfBounds   bool
	hadInverted      bool
	hadMultiChunk    bool
	hadShrinkToEmpty bool
	snapshotChecks   int
	totalEdits       int
}

func (m *ropeModel) recordSnapshot(s string) {
	if len(m.snaps) < maxRopeSnapshots {
		m.snaps = append(m.snaps, s)
		return
	}
	m.snaps[m.snapNext] = s
	m.snapNext = (m.snapNext + 1) % maxRopeSnapshots
}

func (m *ropeModel) noteHeight(h int) {
	if h > m.curHeight {
		m.heightIncreases++
	} else if h < m.curHeight {
		m.heightDrops++
	}
	m.curHeight = h
	if h > m.maxHeight {
		m.maxHeight = h
	}
}

// --- Pure string oracle helpers ---

func oracleLines(s string) int {
	return strings.Count(s, "\n") + 1
}

func oracleLongestLine(s string) int {
	longest := 0
	cur := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			if cur > longest {
				longest = cur
			}
			cur = 0
		} else {
			cur++
		}
	}
	if cur > longest {
		longest = cur
	}
	return longest
}

func oracleLineStart(s string, row int) int {
	if row <= 0 {
		return 0
	}
	count := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			count++
			if count == row {
				return i + 1
			}
		}
	}
	return len(s)
}

func oracleLineEnd(s string, row int) int {
	if row < 0 {
		return 0
	}
	totalNL := strings.Count(s, "\n")
	if row >= totalNL {
		return len(s)
	}
	return oracleLineStart(s, row+1) - 1
}

func oracleLine(s string, row int) string {
	start := oracleLineStart(s, row)
	end := oracleLineEnd(s, row)
	if start >= end {
		return ""
	}
	return s[start:end]
}

func oracleLineOf(s string, offset int) int {
	if offset <= 0 {
		return 0
	}
	if offset >= len(s) {
		return strings.Count(s, "\n")
	}
	return strings.Count(s[:offset], "\n")
}

func oracleOffsetToPoint(s string, offset int) Point {
	off := min(max(offset, 0), len(s))
	row := oracleLineOf(s, off)
	start := oracleLineStart(s, row)
	return Point{Row: row, Col: off - start}
}

func oraclePointToOffset(s string, pt Point) int {
	start := oracleLineStart(s, pt.Row)
	end := oracleLineEnd(s, pt.Row)
	if pt.Col <= 0 {
		return start
	}
	if pt.Col >= end-start {
		return end
	}
	return start + pt.Col
}

func oracleSlice(s string, start, end int) string {
	st := max(start, 0)
	en := min(end, len(s))
	if st >= en {
		return ""
	}
	return s[st:en]
}

// verifyRopeTreeInvariants validates full SumTree structural invariants and
// summary agreement against the plain string oracle.
func verifyRopeTreeInvariants(r *Rope, want string) error {
	if r == nil || r.root == nil {
		return fmt.Errorf("nil rope or root")
	}
	if got := r.String(); got != want {
		return fmt.Errorf("String() mismatch: got len=%d, want len=%d", len(got), len(want))
	}
	if got := r.Len(); got != len(want) {
		return fmt.Errorf("Len() = %d, want %d", got, len(want))
	}
	wantLines := oracleLines(want)
	if got := r.Lines(); got != wantLines {
		return fmt.Errorf("Lines() = %d, want %d", got, wantLines)
	}

	var checkNode func(n node, isRoot bool) (Summary, error)
	checkNode = func(n node, isRoot bool) (Summary, error) {
		if n == nil {
			return Summary{}, fmt.Errorf("nil child node")
		}
		if n.leaf() {
			if n.height() != 0 {
				return Summary{}, fmt.Errorf("leaf has non-zero height %d", n.height())
			}
			l := n.(*leafNode)
			if !isRoot && len(l.text) == 0 {
				return Summary{}, fmt.Errorf("empty leaf in non-root position")
			}
			if len(l.text) > maxChunk {
				return Summary{}, fmt.Errorf("leaf len %d exceeds maxChunk %d", len(l.text), maxChunk)
			}
			wantSumm := computeSummary(l.text)
			if l.summ != wantSumm {
				return Summary{}, fmt.Errorf("leaf summary mismatch: got %+v, want %+v", l.summ, wantSumm)
			}
			return wantSumm, nil
		}

		in := n.(*internalNode)
		if in.h <= 0 {
			return Summary{}, fmt.Errorf("internal node has non-positive height %d", in.h)
		}
		if len(in.children) < minChildren || len(in.children) > maxChildren {
			return Summary{}, fmt.Errorf("internal node child count %d out of [%d, %d]", len(in.children), minChildren, maxChildren)
		}
		var agg Summary
		for i, c := range in.children {
			if c == nil {
				return Summary{}, fmt.Errorf("internal node child %d is nil", i)
			}
			if c.height() != in.h-1 {
				return Summary{}, fmt.Errorf("child %d height %d != parent height %d - 1", i, c.height(), in.h)
			}
			cs, err := checkNode(c, false)
			if err != nil {
				return Summary{}, err
			}
			agg = agg.Add(cs)
		}
		if in.summ != agg {
			return Summary{}, fmt.Errorf("internal summary mismatch: got %+v, want %+v", in.summ, agg)
		}
		return agg, nil
	}

	totalSumm, err := checkNode(r.root, true)
	if err != nil {
		return err
	}
	wantSumm := computeSummary(want)
	if totalSumm != wantSumm {
		return fmt.Errorf("root summary %+v != computeSummary %+v", totalSumm, wantSumm)
	}
	if r.LongestLine() != wantSumm.LongestLine {
		return fmt.Errorf("LongestLine() = %d, want %d", r.LongestLine(), wantSumm.LongestLine)
	}
	return nil
}

// --- Generators ---

var ropeSnippets = []string{
	"\n",
	"\r\n",
	"\n\n",
	"a",
	"hello world\n",
	"안녕하세요\n",
	"세계 여러분! 🚀✨\r\n",
	"日本語テスト漢字\n",
	"emoji👨‍👩‍👧‍👦end",
	"\x00null\tbyte\n",
}

// genRopePayload generates empty, small UTF-8 edge, newline/CRLF/CJK/emoji,
// chunk-boundary, and multi-chunk (> maxChunk) payloads.
// All-zero tape produces "".
func genRopePayload() homun.Gen[string] {
	return homun.Custom(func(s *homun.Source) string {
		switch s.Draw(gen.IntRange(0, 5)) {
		case 0:
			return ""
		case 1:
			return s.Draw(gen.StringUTF8Edge(0, 40))
		case 2:
			n := s.Draw(gen.IntRange(1, 8))
			var b strings.Builder
			for range n {
				b.WriteString(s.Draw(gen.OneOf(ropeSnippets...)))
			}
			return b.String()
		case 3:
			// Chunk-boundary size around minChunk..maxChunk.
			unit := s.Draw(gen.OneOf("abc\n", "한글텍스트\n", "line\r\n", "🚀✨🔥", "x"))
			target := s.Draw(gen.IntRange(minChunk, maxChunk+64))
			return repeatToBytes(unit, target)
		case 4:
			// Multi-chunk (> maxChunk) to trigger leaf splits and height >= 1.
			unit := s.Draw(gen.OneOf(
				"alpha beta gamma\n",
				"안녕하세요 세계\n",
				"crlf-row-0123456789\r\n",
				"漢字🚀no-newline-payload-",
			))
			target := s.Draw(gen.IntRange(maxChunk+1, maxChunk*3))
			return repeatToBytes(unit, target)
		default:
			// Large multi-chunk (9..12 leaves, ~14-24 KiB) to reliably trigger
			// internal B-tree node splits (height >= 2) while keeping memory
			// and CPU small under -race.
			unit := s.Draw(gen.OneOf(
				strings.Repeat("L", 1600)+"\n",
				strings.Repeat("한", 540)+"\n",
				strings.Repeat("a", 1500)+"\r\n",
				strings.Repeat("🚀", 512),
			))
			chunks := s.Draw(gen.IntRange(9, 12))
			return strings.Repeat(unit, chunks)
		}
	})
}

func repeatToBytes(unit string, targetBytes int) string {
	if len(unit) == 0 || targetBytes <= 0 {
		return ""
	}
	reps := (targetBytes + len(unit) - 1) / len(unit)
	return strings.Repeat(unit, reps)
}

func genOffsetForLen(n int) homun.Gen[int] {
	return homun.Custom(func(s *homun.Source) int {
		switch s.Draw(gen.IntRange(0, 4)) {
		case 0:
			return 0
		case 1:
			return s.Draw(gen.IntRange(0, n))
		case 2:
			return n
		case 3:
			return -s.Draw(gen.IntRange(1, 64))
		default:
			return n + s.Draw(gen.IntRange(1, 64))
		}
	})
}

type rangeArgs struct {
	Start int
	End   int
}

func genRangeForLen(n int) homun.Gen[rangeArgs] {
	return homun.Custom(func(s *homun.Source) rangeArgs {
		switch s.Draw(gen.IntRange(0, 5)) {
		case 0:
			// Valid ordered range [start, end] within [0, n].
			a := s.Draw(gen.IntRange(0, n))
			b := s.Draw(gen.IntRange(a, n))
			return rangeArgs{Start: a, End: b}
		case 1:
			// Full buffer (drives shrink-to-empty & height drops).
			return rangeArgs{Start: 0, End: n}
		case 2:
			// Large interior/prefix/suffix deletion (drives height drops without emptying).
			if n == 0 {
				return rangeArgs{Start: 0, End: 0}
			}
			a := s.Draw(gen.IntRange(0, n/2))
			b := s.Draw(gen.IntRange(n/2, n))
			return rangeArgs{Start: a, End: b}
		case 3:
			// Inverted range start > end (in-bounds or out-of-bounds).
			lo := s.Draw(gen.IntRange(-16, n+16))
			hi := lo + s.Draw(gen.IntRange(1, 32))
			return rangeArgs{Start: hi, End: lo}
		case 4:
			// Negative start or end > n clamping.
			a := -s.Draw(gen.IntRange(1, 32))
			b := s.Draw(gen.IntRange(-16, n+32))
			return rangeArgs{Start: a, End: b}
		default:
			// Past-end range clamping.
			a := s.Draw(gen.IntRange(0, n+32))
			b := n + s.Draw(gen.IntRange(1, 64))
			return rangeArgs{Start: a, End: b}
		}
	})
}

type insertArgs struct {
	Offset int
	Text   string
}

type replaceArgs struct {
	Start int
	End   int
	Text  string
}

type lineQueryArgs struct {
	Row    int
	Offset int
	Pt     Point
}

type lineQueryResult struct {
	Lines       int
	LongestLine int
	Line        string
	LineStart   int
	LineEnd     int
	LineOf      int
	OffToPt     Point
	OffRound    int
	PtToOff     int
	PtRound     Point
}

type editResult struct {
	SamePtr bool
	Height  int
	Len     int
	Text    string
}

type snapshotCheckResult struct {
	IdxErr   error
	SnapText string
	SnapLen  int
	SnapLine int
	SnapLong int
	AllTexts []string
}

func genLineQueryArgs(m ropeModel) homun.Gen[lineQueryArgs] {
	n := len(m.text)
	numLines := oracleLines(m.text)
	return homun.Custom(func(s *homun.Source) lineQueryArgs {
		var row int
		switch s.Draw(gen.IntRange(0, 4)) {
		case 0:
			row = 0
		case 1:
			row = s.Draw(gen.IntRange(0, numLines-1))
		case 2:
			row = numLines - 1
		case 3:
			row = -s.Draw(gen.IntRange(1, 8))
		default:
			row = numLines + s.Draw(gen.IntRange(0, 8))
		}

		offset := s.Draw(genOffsetForLen(n))

		var ptRow int
		switch s.Draw(gen.IntRange(0, 3)) {
		case 0:
			ptRow = s.Draw(gen.IntRange(0, numLines-1))
		case 1:
			ptRow = -s.Draw(gen.IntRange(1, 4))
		case 2:
			ptRow = numLines + s.Draw(gen.IntRange(0, 4))
		default:
			ptRow = row
		}

		var ptCol int
		switch s.Draw(gen.IntRange(0, 4)) {
		case 0:
			ptCol = 0
		case 1:
			lineLen := len(oracleLine(m.text, ptRow))
			ptCol = s.Draw(gen.IntRange(0, lineLen))
		case 2:
			ptCol = -s.Draw(gen.IntRange(1, 16))
		case 3:
			ptCol = len(oracleLine(m.text, ptRow)) + s.Draw(gen.IntRange(1, 64))
		default:
			ptCol = math.MaxInt
		}

		return lineQueryArgs{
			Row:    row,
			Offset: offset,
			Pt:     Point{Row: ptRow, Col: ptCol},
		}
	})
}

func TestRopeStatefulOracleHomun(t *testing.T) {
	payloadGen := genRopePayload()

	insertRule := stateful.Rule("Insert", 5,
		func(m ropeModel) homun.Gen[insertArgs] {
			n := len(m.text)
			return homun.Custom(func(s *homun.Source) insertArgs {
				// Prevent unbounded growth so -race stays fast while still allowing
				// multi-level internal splits (height >= 2).
				var text string
				if n > maxChunk*24 {
					text = s.Draw(gen.StringUTF8Edge(0, 32))
				} else {
					text = s.Draw(payloadGen)
				}
				return insertArgs{
					Offset: s.Draw(genOffsetForLen(n)),
					Text:   text,
				}
			})
		},
		func(sut *ropeSUT, a insertArgs) editResult {
			prev := sut.cur
			sut.recordSnapshot(prev)
			next := prev.Insert(a.Offset, a.Text)
			sut.cur = next
			return editResult{
				SamePtr: next == prev,
				Height:  next.root.height(),
				Len:     next.Len(),
				Text:    next.String(),
			}
		},
		func(m *ropeModel, a insertArgs, res editResult) error {
			m.recordSnapshot(m.text)
			m.totalEdits++
			if a.Offset < 0 || a.Offset > len(m.text) {
				m.hadOutOfBounds = true
			}
			if len(a.Text) > maxChunk {
				m.hadMultiChunk = true
			}
			off := min(max(a.Offset, 0), len(m.text))
			m.text = m.text[:off] + a.Text + m.text[off:]
			m.noteHeight(res.Height)

			if a.Text == "" && !res.SamePtr {
				return fmt.Errorf("Insert empty text did not preserve receiver pointer")
			}
			if res.Len != len(m.text) {
				return fmt.Errorf("Insert Len() = %d, want %d", res.Len, len(m.text))
			}
			if res.Text != m.text {
				return fmt.Errorf("Insert String() mismatch: got len=%d, want len=%d", len(res.Text), len(m.text))
			}
			return nil
		},
	)

	deleteRule := stateful.Rule("Delete", 4,
		func(m ropeModel) homun.Gen[rangeArgs] {
			return genRangeForLen(len(m.text))
		},
		func(sut *ropeSUT, a rangeArgs) editResult {
			prev := sut.cur
			sut.recordSnapshot(prev)
			next := prev.Delete(a.Start, a.End)
			sut.cur = next
			return editResult{
				SamePtr: next == prev,
				Height:  next.root.height(),
				Len:     next.Len(),
				Text:    next.String(),
			}
		},
		func(m *ropeModel, a rangeArgs, res editResult) error {
			m.recordSnapshot(m.text)
			m.totalEdits++
			n := len(m.text)
			if a.Start < 0 || a.Start > n || a.End < 0 || a.End > n {
				m.hadOutOfBounds = true
			}
			if a.Start > a.End {
				m.hadInverted = true
			}
			start := min(max(a.Start, 0), n)
			end := min(max(a.End, start), n)
			wasNonEmpty := n > 0
			m.text = m.text[:start] + m.text[end:]
			if wasNonEmpty && len(m.text) == 0 {
				m.hadShrinkToEmpty = true
			}
			m.noteHeight(res.Height)

			if start == end && !res.SamePtr {
				return fmt.Errorf("no-op Delete(%d, %d) did not preserve receiver pointer", a.Start, a.End)
			}
			if res.Len != len(m.text) {
				return fmt.Errorf("Delete Len() = %d, want %d", res.Len, len(m.text))
			}
			if res.Text != m.text {
				return fmt.Errorf("Delete String() mismatch: got len=%d, want len=%d", len(res.Text), len(m.text))
			}
			return nil
		},
	)

	replaceRule := stateful.Rule("Replace", 5,
		func(m ropeModel) homun.Gen[replaceArgs] {
			n := len(m.text)
			return homun.Custom(func(s *homun.Source) replaceArgs {
				rng := s.Draw(genRangeForLen(n))
				var text string
				if n > maxChunk*24 {
					text = s.Draw(gen.StringUTF8Edge(0, 32))
				} else {
					text = s.Draw(payloadGen)
				}
				return replaceArgs{Start: rng.Start, End: rng.End, Text: text}
			})
		},
		func(sut *ropeSUT, a replaceArgs) editResult {
			prev := sut.cur
			sut.recordSnapshot(prev)
			next := prev.Replace(a.Start, a.End, a.Text)
			sut.cur = next
			return editResult{
				SamePtr: next == prev,
				Height:  next.root.height(),
				Len:     next.Len(),
				Text:    next.String(),
			}
		},
		func(m *ropeModel, a replaceArgs, res editResult) error {
			m.recordSnapshot(m.text)
			m.totalEdits++
			n := len(m.text)
			if a.Start < 0 || a.Start > n || a.End < 0 || a.End > n {
				m.hadOutOfBounds = true
			}
			if a.Start > a.End {
				m.hadInverted = true
			}
			if len(a.Text) > maxChunk {
				m.hadMultiChunk = true
			}
			start := min(max(a.Start, 0), n)
			end := min(max(a.End, start), n)
			wasNonEmpty := n > 0
			m.text = m.text[:start] + a.Text + m.text[end:]
			if wasNonEmpty && len(m.text) == 0 {
				m.hadShrinkToEmpty = true
			}
			m.noteHeight(res.Height)

			if start == end && a.Text == "" && !res.SamePtr {
				return fmt.Errorf("no-op Replace(%d, %d, \"\") did not preserve receiver pointer", a.Start, a.End)
			}
			if res.Len != len(m.text) {
				return fmt.Errorf("Replace Len() = %d, want %d", res.Len, len(m.text))
			}
			if res.Text != m.text {
				return fmt.Errorf("Replace String() mismatch: got len=%d, want len=%d", len(res.Text), len(m.text))
			}
			return nil
		},
	)

	sliceRule := stateful.Rule("Slice", 3,
		func(m ropeModel) homun.Gen[rangeArgs] {
			return genRangeForLen(len(m.text))
		},
		func(sut *ropeSUT, a rangeArgs) string {
			return sut.cur.Slice(a.Start, a.End)
		},
		func(m *ropeModel, a rangeArgs, got string) error {
			n := len(m.text)
			if a.Start < 0 || a.Start > n || a.End < 0 || a.End > n {
				m.hadOutOfBounds = true
			}
			if a.Start > a.End {
				m.hadInverted = true
			}
			want := oracleSlice(m.text, a.Start, a.End)
			if got != want {
				return fmt.Errorf("Slice(%d, %d) mismatch: got len=%d, want len=%d", a.Start, a.End, len(got), len(want))
			}
			return nil
		},
	)

	lineQueriesRule := stateful.Rule("LineQueries", 3,
		genLineQueryArgs,
		func(sut *ropeSUT, a lineQueryArgs) lineQueryResult {
			r := sut.cur
			offToPt := r.OffsetToPoint(a.Offset)
			ptToOff := r.PointToOffset(a.Pt)
			return lineQueryResult{
				Lines:       r.Lines(),
				LongestLine: r.LongestLine(),
				Line:        r.Line(a.Row),
				LineStart:   r.LineStart(a.Row),
				LineEnd:     r.LineEnd(a.Row),
				LineOf:      r.LineOf(a.Offset),
				OffToPt:     offToPt,
				OffRound:    r.PointToOffset(offToPt),
				PtToOff:     ptToOff,
				PtRound:     r.OffsetToPoint(ptToOff),
			}
		},
		func(m *ropeModel, a lineQueryArgs, got lineQueryResult) error {
			s := m.text
			if want := oracleLines(s); got.Lines != want {
				return fmt.Errorf("Lines() = %d, want %d", got.Lines, want)
			}
			if want := oracleLongestLine(s); got.LongestLine != want {
				return fmt.Errorf("LongestLine() = %d, want %d", got.LongestLine, want)
			}
			if want := oracleLineStart(s, a.Row); got.LineStart != want {
				return fmt.Errorf("LineStart(%d) = %d, want %d", a.Row, got.LineStart, want)
			}
			if want := oracleLineEnd(s, a.Row); got.LineEnd != want {
				return fmt.Errorf("LineEnd(%d) = %d, want %d", a.Row, got.LineEnd, want)
			}
			if want := oracleLine(s, a.Row); got.Line != want {
				return fmt.Errorf("Line(%d) = %q, want %q", a.Row, got.Line, want)
			}
			if want := oracleLineOf(s, a.Offset); got.LineOf != want {
				return fmt.Errorf("LineOf(%d) = %d, want %d", a.Offset, got.LineOf, want)
			}
			wantOffToPt := oracleOffsetToPoint(s, a.Offset)
			if got.OffToPt != wantOffToPt {
				return fmt.Errorf("OffsetToPoint(%d) = %+v, want %+v", a.Offset, got.OffToPt, wantOffToPt)
			}
			wantClampedOff := min(max(a.Offset, 0), len(s))
			if got.OffRound != wantClampedOff {
				return fmt.Errorf("PointToOffset(OffsetToPoint(%d)) = %d, want %d", a.Offset, got.OffRound, wantClampedOff)
			}
			wantPtToOff := oraclePointToOffset(s, a.Pt)
			if got.PtToOff != wantPtToOff {
				return fmt.Errorf("PointToOffset(%+v) = %d, want %d", a.Pt, got.PtToOff, wantPtToOff)
			}
			wantPtRound := oracleOffsetToPoint(s, wantPtToOff)
			if got.PtRound != wantPtRound {
				return fmt.Errorf("OffsetToPoint(PointToOffset(%+v)) = %+v, want %+v", a.Pt, got.PtRound, wantPtRound)
			}
			return nil
		},
	)

	snapshotCheckRule := stateful.Rule("SnapshotCheck", 2,
		func(m ropeModel) homun.Gen[int] {
			if len(m.snaps) == 0 {
				return gen.Const(0)
			}
			return gen.IntRange(0, len(m.snaps)-1)
		},
		func(sut *ropeSUT, idx int) snapshotCheckResult {
			snap := sut.snaps[idx]
			all := make([]string, len(sut.snaps))
			for i, sr := range sut.snaps {
				all[i] = sr.String()
			}
			return snapshotCheckResult{
				IdxErr:   verifyRopeTreeInvariants(snap, snap.String()),
				SnapText: snap.String(),
				SnapLen:  snap.Len(),
				SnapLine: snap.Lines(),
				SnapLong: snap.LongestLine(),
				AllTexts: all,
			}
		},
		func(m *ropeModel, idx int, got snapshotCheckResult) error {
			m.snapshotChecks++
			if got.IdxErr != nil {
				return fmt.Errorf("snapshot[%d] structural invariant failed: %w", idx, got.IdxErr)
			}
			want := m.snaps[idx]
			if got.SnapText != want {
				return fmt.Errorf("snapshot[%d] mutated: got len=%d, want len=%d", idx, len(got.SnapText), len(want))
			}
			if got.SnapLen != len(want) {
				return fmt.Errorf("snapshot[%d] Len() = %d, want %d", idx, got.SnapLen, len(want))
			}
			if got.SnapLine != oracleLines(want) {
				return fmt.Errorf("snapshot[%d] Lines() = %d, want %d", idx, got.SnapLine, oracleLines(want))
			}
			if got.SnapLong != oracleLongestLine(want) {
				return fmt.Errorf("snapshot[%d] LongestLine() = %d, want %d", idx, got.SnapLong, oracleLongestLine(want))
			}
			if len(got.AllTexts) != len(m.snaps) {
				return fmt.Errorf("snapshot ring length mismatch: got %d, want %d", len(got.AllTexts), len(m.snaps))
			}
			for i, txt := range got.AllTexts {
				if txt != m.snaps[i] {
					return fmt.Errorf("snapshot ring[%d] mutated after later edits", i)
				}
			}
			return nil
		},
		stateful.RuleOpts[ropeModel, int]{
			Pre: func(m ropeModel, _ int) bool { return len(m.snaps) > 0 },
		},
	)

	stateful.Run(t, stateful.Config[*ropeSUT, ropeModel]{
		MaxSteps: 32,
		NewSUT:   newRopeSUT,
		NewModel: func() ropeModel { return ropeModel{} },
		Actions: []stateful.ActionSpec[*ropeSUT, ropeModel]{
			insertRule,
			deleteRule,
			replaceRule,
			sliceRule,
			lineQueriesRule,
			snapshotCheckRule,
		},
		CheckInvariant: func(sut *ropeSUT, m ropeModel) error {
			return verifyRopeTreeInvariants(sut.cur, m.text)
		},
		AfterStep: func(t *homun.T, sut *ropeSUT, m ropeModel) {
			score := float64(m.maxHeight*100 + m.heightIncreases*30 + m.heightDrops*40 + m.totalEdits*2)
			t.Target(score)

			t.Cover("tree_height_ge_1", 30, m.maxHeight >= 1)
			t.Cover("tree_height_ge_2", 15, m.maxHeight >= 2)
			t.Cover("tree_height_drop", 15, m.heightDrops > 0)
			t.Cover("oob_or_inverted_clamped", 30, m.hadOutOfBounds || m.hadInverted)
			t.Cover("multi_chunk_edit", 30, m.hadMultiChunk)
			t.Cover("snapshot_immutability_checked", 25, m.snapshotChecks > 0)
			t.Cover("shrunk_to_empty", 10, m.hadShrinkToEmpty)
		},
	}, homun.WithChecks(120), homun.WithPropID("rope_stateful_oracle"))
}

func genUTF8AndMultiChunkString() homun.Gen[string] {
	return homun.Custom(func(s *homun.Source) string {
		switch s.Draw(gen.IntRange(0, 4)) {
		case 0:
			return ""
		case 1:
			return s.Draw(gen.StringUTF8Edge(0, 128))
		case 2:
			// Mix of UTF8Edge, CRLF, Korean/CJK, emoji, and trailing newlines.
			parts := s.Draw(gen.IntRange(1, 16))
			var b strings.Builder
			for range parts {
				if s.Draw(gen.Bool()) {
					b.WriteString(s.Draw(gen.StringUTF8Edge(0, 32)))
				} else {
					b.WriteString(s.Draw(gen.OneOf(ropeSnippets...)))
				}
			}
			return b.String()
		case 3:
			// Multi-chunk with newlines and multi-byte runes (> maxChunk).
			head := s.Draw(gen.StringUTF8Edge(0, 48))
			unit := s.Draw(gen.OneOf(
				"안녕하세요 세계\n",
				"line-with-crlf\r\n",
				"🚀emoji✨CJK漢字\n",
				"\n",
			))
			body := repeatToBytes(unit, s.Draw(gen.IntRange(maxChunk+1, maxChunk*4)))
			if s.Draw(gen.Bool()) {
				return head + body
			}
			tail := s.Draw(gen.StringUTF8Edge(0, 48))
			return head + body + tail
		default:
			// Multi-chunk WITHOUT newlines (forces UTF-8 rune-boundary chunk splitting
			// in New(s) without hitting newline cuts).
			unit := s.Draw(gen.OneOf("한", "🚀", "ab한🚀", "x"))
			return repeatToBytes(unit, s.Draw(gen.IntRange(maxChunk+1, maxChunk*3)))
		}
	})
}

func hasMultiByteRune(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return true
		}
	}
	return false
}

func TestRopeUTF8AndLineBoundaryPropertiesHomun(t *testing.T) {
	strGen := genUTF8AndMultiChunkString()

	homun.Check(t, func(t *homun.T) {
		s := t.Draw("s", strGen)
		r := New(s)

		t.Cover("empty", 5, len(s) == 0)
		t.Cover("multi_chunk", 20, len(s) > maxChunk)
		t.Cover("multibyte_utf8", 30, hasMultiByteRune(s))
		t.Cover("has_crlf", 5, strings.Contains(s, "\r\n"))
		t.Cover("trailing_newline", 10, strings.HasSuffix(s, "\n"))
		t.Cover("no_newline_multi_chunk", 5, len(s) > maxChunk && !strings.ContainsRune(s, '\n'))

		if len(s) == 0 {
			for _, zr := range []*Rope{nil, {}} {
				if zr.Len() != 0 || zr.Lines() != 1 || zr.LongestLine() != 0 || zr.String() != "" {
					t.Fatalf("nil/zero rope metadata mismatch")
				}
				if got := zr.OffsetToPoint(10); got != (Point{Row: 0, Col: 0}) {
					t.Fatalf("nil/zero OffsetToPoint(10) = %+v, want {0 0}", got)
				}
				if got := zr.PointToOffset(Point{Row: 0, Col: math.MaxInt}); got != 0 {
					t.Fatalf("nil/zero PointToOffset(MaxInt) = %d, want 0", got)
				}
			}
		}

		if err := verifyRopeTreeInvariants(r, s); err != nil {
			t.Fatalf("structural invariant failed for len=%d: %v", len(s), err)
		}

		// Verify Summary.Add homomorphism on an arbitrary split point.
		if len(s) > 0 {
			splitAt := t.Draw("split_at", gen.IntRange(0, len(s)))
			lhs := computeSummary(s[:splitAt])
			rhs := computeSummary(s[splitAt:])
			combined := lhs.Add(rhs)
			wantSumm := computeSummary(s)
			if combined != wantSumm {
				t.Fatalf("Summary.Add homomorphism failed at split %d: got %+v, want %+v", splitAt, combined, wantSumm)
			}
		}

		lines := strings.Split(s, "\n")
		if r.Lines() != len(lines) {
			t.Fatalf("Lines() = %d, want %d", r.Lines(), len(lines))
		}
		if r.LongestLine() != oracleLongestLine(s) {
			t.Fatalf("LongestLine() = %d, want %d", r.LongestLine(), oracleLongestLine(s))
		}

		// Check every line boundary: LineStart, LineEnd, Line, LineOf,
		// and OffsetToPoint <-> PointToOffset bijection.
		offset := 0
		for row, line := range lines {
			start := offset
			end := offset + len(line)

			if got := r.LineStart(row); got != start {
				t.Fatalf("LineStart(%d) = %d, want %d", row, got, start)
			}
			if got := r.LineEnd(row); got != end {
				t.Fatalf("LineEnd(%d) = %d, want %d", row, got, end)
			}
			if got := r.Line(row); got != line {
				t.Fatalf("Line(%d) = %q, want %q", row, got, line)
			}

			// Probe start, end, and representative interior offsets (including
			// multi-byte rune starts and midpoints) for exact bijection.
			probeOffsets := []int{start, end}
			if len(line) > 1 {
				probeOffsets = append(probeOffsets, start+1, end-1, start+len(line)/2)
			}
			for _, off := range probeOffsets {
				if gotRow := r.LineOf(off); gotRow != row {
					t.Fatalf("LineOf(%d) = %d, want %d (line [%d, %d])", off, gotRow, row, start, end)
				}
				wantPt := Point{Row: row, Col: off - start}
				gotPt := r.OffsetToPoint(off)
				if gotPt != wantPt {
					t.Fatalf("OffsetToPoint(%d) = %+v, want %+v", off, gotPt, wantPt)
				}
				if backOff := r.PointToOffset(gotPt); backOff != off {
					t.Fatalf("PointToOffset(OffsetToPoint(%d) = %+v) = %d, want %d", off, gotPt, backOff, off)
				}
				if backPt := r.OffsetToPoint(r.PointToOffset(wantPt)); backPt != wantPt {
					t.Fatalf("OffsetToPoint(PointToOffset(%+v)) = %+v, want %+v", wantPt, backPt, wantPt)
				}
			}

			offset = end + 1 // skip '\n'
		}

		// Boundary & out-of-bounds checks (including nil receiver parity on empty).
		if got := r.LineStart(-1); got != 0 {
			t.Fatalf("LineStart(-1) = %d, want 0", got)
		}
		if got := r.LineEnd(-1); got != 0 {
			t.Fatalf("LineEnd(-1) = %d, want 0", got)
		}
		if got := r.Line(-1); got != "" {
			t.Fatalf("Line(-1) = %q, want empty", got)
		}
		if got := r.LineStart(len(lines)); got != len(s) {
			t.Fatalf("LineStart(%d) = %d, want %d", len(lines), got, len(s))
		}
		if got := r.LineEnd(len(lines)); got != len(s) {
			t.Fatalf("LineEnd(%d) = %d, want %d", len(lines), got, len(s))
		}
		if got := r.Line(len(lines)); got != "" {
			t.Fatalf("Line(%d) = %q, want empty", len(lines), got)
		}
		if got := r.LineOf(-1); got != 0 {
			t.Fatalf("LineOf(-1) = %d, want 0", got)
		}
		if got := r.LineOf(len(s) + 10); got != len(lines)-1 {
			t.Fatalf("LineOf(%d) = %d, want %d", len(s)+10, got, len(lines)-1)
		}
		if got := r.OffsetToPoint(-1); got != (Point{Row: 0, Col: 0}) {
			t.Fatalf("OffsetToPoint(-1) = %+v, want {0 0}", got)
		}
		lastPt := Point{Row: len(lines) - 1, Col: len(lines[len(lines)-1])}
		if got := r.OffsetToPoint(len(s) + 10); got != lastPt {
			t.Fatalf("OffsetToPoint(%d) = %+v, want %+v", len(s)+10, got, lastPt)
		}
		if got := r.PointToOffset(Point{Row: -1, Col: 5}); got != 0 {
			t.Fatalf("PointToOffset({-1 5}) = %d, want 0", got)
		}
		if got := r.PointToOffset(Point{Row: len(lines) + 5, Col: 5}); got != len(s) {
			t.Fatalf("PointToOffset({%d 5}) = %d, want %d", len(lines)+5, got, len(s))
		}
		if got := r.PointToOffset(Point{Row: len(lines) - 1, Col: math.MaxInt}); got != len(s) {
			t.Fatalf("PointToOffset({lastRow MaxInt}) = %d, want %d", got, len(s))
		}
	}, homun.WithChecks(200), homun.WithPropID("rope_utf8_line_boundaries"))
}
