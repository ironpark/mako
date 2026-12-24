package gui

import (
	"fmt"
	"image/color"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/config"
)

func TestSettingsDaemonLogLinesVirtualizesAndFollowsEnd(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")
	signal.Set(m.settings.DaemonState, daemonState{Mode: "external", Addr: m.externalAddr()})
	signal.Set(m.settings.Section, "computer")

	p := ggui.ProbeBuilder(func() ggui.Widget {
		return widget.Scroll(computerSettings(m))
	}, ggui.Sz(1100, 2200))
	defer p.Close()
	p.Settle(time.Second)

	if !strings.Contains(p.Semantics().String(), T("Nothing logged yet.")) {
		t.Fatalf("expected empty daemon log message before any lines arrive")
	}

	// Populate 400 lines including duplicate entries; FollowEnd should show the
	// tail while virtualization avoids building the head.
	lines := make([]string, 400)
	for i := range lines {
		if i == 396 || i == 397 {
			lines[i] = "daemon heartbeat duplicate"
			continue
		}
		lines[i] = fmt.Sprintf("daemon log entry %03d", i)
	}
	signal.Set(m.settings.DaemonLog, lines)
	p.Settle(time.Second)

	sem := p.Semantics().String()
	if strings.Contains(sem, T("Nothing logged yet.")) {
		t.Fatalf("empty placeholder remained after daemon log populated")
	}
	if !strings.Contains(sem, "daemon log entry 399") {
		t.Fatalf("expected FollowEnd to show last log line 399; semantics:\n%s", sem)
	}
	if strings.Contains(sem, "daemon log entry 000") {
		t.Fatalf("expected virtualized LinesKeyed not to build off-screen line 000")
	}

	// Slide the 400-line window forward by 5 lines (simulating TailLog).
	slid := append(append([]string(nil), lines[5:]...),
		"daemon log entry 400",
		"daemon log entry 401",
		"daemon log entry 402",
		"daemon log entry 403",
		"daemon log entry 404",
	)
	signal.Set(m.settings.DaemonLog, slid)
	p.Settle(time.Second)

	sem = p.Semantics().String()
	if !strings.Contains(sem, "daemon log entry 404") {
		t.Fatalf("expected FollowEnd to track appended line 404 after sliding tail")
	}
}

func TestLinesKeyedDaemonLogSelectionSurvivesSlidingWindowAndCopies(t *testing.T) {
	initial := make([]string, 50)
	for i := range initial {
		initial[i] = fmt.Sprintf("entry-%02d alpha beta", i)
	}
	src := ggui.State(initial)
	logLines := keyedDaemonLog(src)

	var lw *widget.LinesWidget[daemonLogLine, int]
	var sc widget.ScrollController
	p := ggui.ProbeBuilder(func() ggui.Widget {
		lw = widget.LinesKeyed(logLines, func(l daemonLogLine) int { return l.seq }, func(l daemonLogLine) []widget.TextSpan {
			return []widget.TextSpan{widget.Span(l.text)}
		}).Style(ggui.TextStyle{Font: ggui.DefaultMonoFont(), Size: 11.5}).Wrap(true)
		return widget.Scroll(widget.Padding(lw, 12, 4, 12, 14)).FollowEnd().Gutter().Controller(&sc)
	}, ggui.Sz(420, 180))
	defer p.Close()
	p.Settle(time.Second)

	if sc.Offset() <= 0 {
		t.Fatalf("expected FollowEnd scroll offset > 0, got %v", sc.Offset())
	}

	// Find two visible tail lines in semantics and drag-select across them.
	n47, ok := p.Semantics().Find(ggui.RoleText, "entry-47 alpha beta")
	if !ok {
		t.Fatalf("expected entry-47 to be visible at tail")
	}
	n48, ok := p.Semantics().Find(ggui.RoleText, "entry-48 alpha beta")
	if !ok {
		t.Fatalf("expected entry-48 to be visible at tail")
	}
	startPt := ggui.Pt(n47.Rect.Origin.X+2, n47.Rect.Origin.Y+n47.Rect.Size.H/2)
	endPt := ggui.Pt(n48.Rect.Origin.X+n48.Rect.Size.W-2, n48.Rect.Origin.Y+n48.Rect.Size.H/2)
	p.Press(startPt)
	p.Move(endPt)
	p.Release(endPt)
	p.Settle(time.Second)

	selected := lw.SelectedText()
	if !strings.Contains(selected, "entry-47") || !strings.Contains(selected, "entry-48") || !strings.Contains(selected, "\n") {
		t.Fatalf("cross-line drag selected %q, want both entry-47 and entry-48 separated by newline", selected)
	}

	// Copy selected text to clipboard.
	p.Key("cmd+c")
	if got := p.Clipboard().Read(); got != selected {
		t.Fatalf("cmd+c copied %q, want %q", got, selected)
	}

	// Slide the tail window forward by 5 lines: LinesKeyed must keep selection
	// pinned to entry-47..entry-48 rather than shifting by index.
	next := append(append([]string(nil), initial[5:]...),
		"entry-50 alpha beta",
		"entry-51 alpha beta",
		"entry-52 alpha beta",
		"entry-53 alpha beta",
		"entry-54 alpha beta",
	)
	signal.Set(src, next)
	p.Settle(time.Second)

	if got := lw.SelectedText(); got != selected {
		t.Fatalf("selection drifted after sliding window: got %q, want %q", got, selected)
	}

	// Select-all selects every line including off-screen lines.
	p.Key("cmd+a")
	allSel := lw.SelectedText()
	if got := strings.Count(allSel, "\n") + 1; got != len(next) {
		t.Fatalf("cmd+a selected %d lines, want %d", got, len(next))
	}
	if !strings.HasPrefix(allSel, "entry-05") || !strings.HasSuffix(allSel, "entry-54 alpha beta") {
		t.Fatalf("cmd+a bounds mismatch: starts=%q ends=%q", allSel[:min(16, len(allSel))], allSel[max(0, len(allSel)-24):])
	}

	// Escape clears selection.
	p.Key("escape")
	if lw.HasSelection() {
		t.Fatalf("expected escape to clear selection")
	}
}

func TestCodeTextLinesTabsSelectionAndHorizontalScrollWidth(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")

	// 1. Short code inside a padded horizontal Scroll must have zero horizontal
	// scroll reach (verifying ggui v0.16.1 Lines horizontal-scroll width fix).
	shortSrc := "func hi() {\n\treturn\n}\n"
	var shortCtl widget.ScrollController
	var shortLines *widget.LinesWidget[codeLine, int]
	pShort := ggui.ProbeBuilder(func() ggui.Widget {
		shortLines = codeText(m, shortSrc, language{TabSize: 2}, false, 12)
		return widget.Scroll(
			widget.Scroll(widget.Padding(shortLines, 8, 10, 0, 10)).Horizontal().Gutter().Controller(&shortCtl),
		)
	}, ggui.Sz(320, 140))
	defer pShort.Close()
	pShort.Settle(time.Second)

	if shortLines.Len() != 3 {
		t.Fatalf("shortLines.Len() = %d, want 3 (trailing newline trimmed)", shortLines.Len())
	}
	if reach := shortCtl.MaxOffset(); reach != 0 {
		t.Fatalf("short code in padded horizontal Scroll has MaxOffset=%v, want 0", reach)
	}
	// Verify SelectAll preserves exact tab-expanded text with TabSize=4 (has=false uses defaultTab=4).
	shortLines.SelectAll()
	if got, want := shortLines.SelectedText(), "func hi() {\n    return\n}"; got != want {
		t.Fatalf("SelectedText() = %q, want %q", got, want)
	}

	// 2. Wide code inside a horizontal Scroll must scroll horizontally and
	// virtualize vertically when placed inside a vertical Scroll.
	var sb strings.Builder
	for i := range 200 {
		if i == 2 {
			sb.WriteString("\t" + strings.Repeat("wideToken_", 40) + "\n")
			continue
		}
		fmt.Fprintf(&sb, "line %03d := %d\n", i, i)
	}
	var wideCtl widget.ScrollController
	var wideLines *widget.LinesWidget[codeLine, int]
	pWide := ggui.ProbeBuilder(func() ggui.Widget {
		wideLines = codeText(m, sb.String(), language{}, false, 12)
		return widget.Scroll(
			widget.Scroll(widget.Padding(wideLines, 8, 10, 0, 10)).Horizontal().Gutter().Controller(&wideCtl),
		)
	}, ggui.Sz(320, 140))
	defer pWide.Close()
	pWide.Settle(time.Second)

	if wideLines.Len() != 200 {
		t.Fatalf("wideLines.Len() = %d, want 200", wideLines.Len())
	}
	if reach := wideCtl.MaxOffset(); reach <= 0 {
		t.Fatalf("wide code in horizontal Scroll has MaxOffset=%v, want > 0", reach)
	}
	sem := pWide.Semantics().String()
	if !strings.Contains(sem, "line 000 := 0") {
		t.Fatalf("expected line 000 in view")
	}
	if strings.Contains(sem, "line 199 := 199") {
		t.Fatalf("expected virtualized codeText not to build off-screen line 199")
	}
}

func TestCodeViewShrinksShortAndVirtualizesTall(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	m := newModel(config.Default(), "")

	// Short codeView should shrink below maxToolHeight.
	shortProbe := ggui.ProbeBuilder(func() ggui.Widget {
		return widget.Column(codeView(m, "short.txt", "alpha\nbeta\ngamma\n")).Stretch()
	}, ggui.Sz(480, 600))
	defer shortProbe.Close()
	shortProbe.Settle(time.Second)

	nGamma, ok := shortProbe.Semantics().Find(ggui.RoleText, "gamma")
	if !ok {
		t.Fatalf("expected 'gamma' in short codeView")
	}
	if nGamma.Rect.Origin.Y+nGamma.Rect.Size.H >= maxToolHeight {
		t.Fatalf("short codeView expanded past maxToolHeight: bottom=%v", nGamma.Rect.Origin.Y+nGamma.Rect.Size.H)
	}

	// Tall codeView (300 lines) should cap at maxToolHeight and virtualize lines.
	var sb strings.Builder
	for i := range 300 {
		fmt.Fprintf(&sb, "tool code line %03d\n", i)
	}
	tallProbe := ggui.ProbeBuilder(func() ggui.Widget {
		return widget.Column(codeView(m, "tall.txt", sb.String())).Stretch()
	}, ggui.Sz(480, 600))
	defer tallProbe.Close()
	tallProbe.Settle(time.Second)

	sem := tallProbe.Semantics().String()
	if !strings.Contains(sem, "tool code line 000") {
		t.Fatalf("expected line 000 visible in tall codeView")
	}
	if strings.Contains(sem, "tool code line 299") {
		t.Fatalf("expected tall codeView to virtualize off-screen line 299 via Scroll.Shrink")
	}
}

func TestSplitCodeLinesMultiLineAndOverlappingSpans(t *testing.T) {
	red := color.RGBA{R: 255, A: 255}
	green := color.RGBA{G: 255, A: 255}
	blue := color.RGBA{B: 255, A: 255}

	src := "/* line 1\nline 2\nline 3 */\nx := 1"
	ranges := splitCodeRanges(src)
	// Block comment covers [0, 26), overlapping inner span [3, 8) should be dropped,
	// identifier 'x' at [27, 28) colored blue.
	styles := []styleSpan{
		{Start: 0, End: 26, Color: green},
		{Start: 3, End: 8, Color: red},
		{Start: 27, End: 28, Color: blue},
	}
	lines := splitCodeLines(src, ranges, styles)
	if len(lines) != 4 {
		t.Fatalf("got %d lines, want 4", len(lines))
	}

	// Verify each line's concatenated text and colors match single-buffer semantics.
	wantTexts := []string{"/* line 1", "line 2", "line 3 */", "x := 1"}
	for i, ln := range lines {
		spans := codeLineSpans(ln)
		var got strings.Builder
		for _, sp := range spans {
			got.WriteString(sp.Text())
		}
		if got.String() != wantTexts[i] {
			t.Fatalf("line %d text = %q, want %q", i, got.String(), wantTexts[i])
		}
		if i < 3 {
			if len(spans) != 1 {
				t.Fatalf("line %d (multi-line comment) got %d spans, want 1", i, len(spans))
			}
		} else {
			if len(spans) != 2 || spans[0].Text() != "x" || spans[1].Text() != " := 1" {
				t.Fatalf("line 3 spans = %v, want [\"x\", \" := 1\"]", spans)
			}
		}
	}
}

func FuzzSplitCodeLines(f *testing.F) {
	f.Add("hello\nworld\n", 0, 5, 6, 11)
	f.Add("/* a\nb\nc */\nx", 0, 11, 2, 7)
	f.Add("", 0, 0, 0, 10)
	f.Add("\n\n\n", 0, 3, 1, 2)
	f.Add("한글\n줄바꿈\t탭", 0, 6, 7, 16)

	c1 := color.RGBA{R: 200, A: 255}
	c2 := color.RGBA{G: 200, A: 255}

	f.Fuzz(func(t *testing.T, src string, s1, e1, s2, e2 int) {
		// Normalize arbitrary fuzz inputs into non-negative start-ordered style spans.
		if s1 < 0 {
			s1 = -s1
		}
		if e1 < 0 {
			e1 = -e1
		}
		if s2 < 0 {
			s2 = -s2
		}
		if e2 < 0 {
			e2 = -e2
		}
		n := len(src) + 1
		s1, e1 = s1%n, e1%n
		s2, e2 = s2%n, e2%n
		spans := []styleSpan{
			{Start: s1, End: e1, Color: c1},
			{Start: s2, End: e2, Color: c2},
		}
		if spans[1].Start < spans[0].Start {
			spans[0], spans[1] = spans[1], spans[0]
		}

		ranges := splitCodeRanges(src)
		lines := splitCodeLines(src, ranges, spans)
		if len(lines) != strings.Count(src, "\n")+1 {
			t.Fatalf("line count %d != %d", len(lines), strings.Count(src, "\n")+1)
		}

		// Reassemble all line span texts and verify byte-for-byte identity with src.
		parts := make([]string, len(lines))
		for i, ln := range lines {
			var b strings.Builder
			for _, sp := range codeLineSpans(ln) {
				b.WriteString(sp.Text())
			}
			parts[i] = b.String()
		}
		if got := strings.Join(parts, "\n"); got != src {
			t.Fatalf("reconstructed %q != %q", got, src)
		}
	})
}

func FuzzKeyedDaemonLog(f *testing.F) {
	f.Add([]byte{0, 1, 2, 1, 2, 3, 255, 4, 4, 4})
	f.Add([]byte{5, 5, 5, 5, 5})
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, ops []byte) {
		src := ggui.State([]string(nil))
		keyed := keyedDaemonLog(src)
		var cur []string

		for step, op := range ops {
			switch op % 5 {
			case 0: // append unique line
				cur = append(cur, fmt.Sprintf("u-%d-%d", step, op))
			case 1: // append duplicate line
				cur = append(cur, "dup")
			case 2: // slide window: drop 1 from front, append 1
				if len(cur) > 0 {
					cur = append(append([]string(nil), cur[1:]...), fmt.Sprintf("s-%d", step))
				}
			case 3: // clear
				cur = nil
			case 4: // rotate to fresh batch
				cur = []string{fmt.Sprintf("rot-%d-a", step), fmt.Sprintf("rot-%d-b", step)}
			}
			signal.Set(src, append([]string(nil), cur...))
			got := signal.Peek(keyed)
			if len(got) != len(cur) {
				t.Fatalf("step %d: len=%d, want %d", step, len(got), len(cur))
			}
			seen := make(map[int]bool, len(got))
			for i, l := range got {
				if l.text != cur[i] {
					t.Fatalf("step %d index %d: text=%q, want %q", step, i, l.text, cur[i])
				}
				if seen[l.seq] {
					t.Fatalf("step %d: duplicate seq %d", step, l.seq)
				}
				seen[l.seq] = true
				if i > 0 && l.seq <= got[i-1].seq {
					t.Fatalf("step %d: non-increasing seq %d <= %d", step, l.seq, got[i-1].seq)
				}
			}
		}
	})
}
