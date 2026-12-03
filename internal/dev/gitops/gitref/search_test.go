package gitref

import (
	"context"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ironpark/mako/internal/wire/protocol"
)

func TestIndexFoldAndFindFoldSpansUnicode(t *testing.T) {
	// ASCII + Unicode accented + multi-byte runes.
	s := "Café café CAFÉ Kelvin"
	spans := FindFoldSpans(s, "café")
	if len(spans) != 3 {
		t.Fatalf("spans = %v, want 3", spans)
	}
	for i, sp := range spans {
		got := s[sp[0]:sp[1]]
		if !utf8.ValidString(got) || !strings.EqualFold(got, "café") {
			t.Errorf("span[%d] = %q, want case-fold of café", i, got)
		}
	}
	// Kelvin sign U+212A folds to 'k'/'K'.
	lo, hi := IndexFold(s, "kelvin", 0)
	if lo < 0 || s[lo:hi] != "Kelvin" {
		t.Fatalf("Kelvin fold = [%d:%d] (%q), want Kelvin", lo, hi, s[max(lo, 0):max(hi, 0)])
	}
}

func TestClipSearchSnippetRuneBoundariesAndUTF8(t *testing.T) {
	// Invalid UTF-8 bytes are sanitized for proto3 safety.
	bad := "hello \xff\xfe needle world"
	clipped := ClipSearchSnippet(bad, "needle", 300)
	if !utf8.ValidString(clipped) {
		t.Fatalf("ClipSearchSnippet returned invalid UTF-8: %q", clipped)
	}
	if !strings.Contains(clipped, "needle") {
		t.Fatalf("ClipSearchSnippet dropped needle: %q", clipped)
	}

	// Huge minified multi-byte line > 80 KiB is clipped around the match on rune boundaries.
	prefix := strings.Repeat("한글", 20000) // 40,000 runes, 120,000 bytes
	suffix := strings.Repeat("가나", 20000)
	huge := prefix + "TARGET_TOKEN" + suffix
	out := ClipSearchSnippet(huge, "target_token", 100)
	if !utf8.ValidString(out) {
		t.Fatalf("clipped huge line is invalid UTF-8")
	}
	if !strings.Contains(out, "TARGET_TOKEN") {
		t.Fatalf("clipped huge line lost TARGET_TOKEN: %q", out)
	}
	if rc := utf8.RuneCountInString(out); rc > 102 { // 100 + 2 ellipses
		t.Fatalf("rune count = %d, want <= 102", rc)
	}
}

func TestParseHunkRange(t *testing.T) {
	cases := []struct {
		hdr    string
		os, ns int64
		oc, nc int
		wantOK bool
	}{
		{"@@ -1,3 +1,4 @@ func foo()", 1, 1, 3, 4, true},
		{"@@ -5 +5,2 @@", 5, 5, 1, 2, true},
		{"@@ -0,0 +1,3 @@", 0, 1, 0, 3, true},
		{"@@ -10,2 +0,0 @@", 10, 0, 2, 0, true},
		{"@@ -7 +8 @@", 7, 8, 1, 1, true},
		{"not a hunk", 0, 0, 0, 0, false},
	}
	for _, tc := range cases {
		os, oc, ns, nc, ok := ParseHunkRange(tc.hdr)
		if ok != tc.wantOK || os != tc.os || oc != tc.oc || ns != tc.ns || nc != tc.nc {
			t.Errorf("ParseHunkRange(%q) = (%d,%d,%d,%d,%v), want (%d,%d,%d,%d,%v)",
				tc.hdr, os, oc, ns, nc, ok, tc.os, tc.oc, tc.ns, tc.nc, tc.wantOK)
		}
	}
}

func TestParseDiffSearchStreamHardenedEdgeCases(t *testing.T) {
	// 1. Deleted line starting with "-- " (rendering as "--- ") and added line
	// starting with "++ " (rendering as "+++ ") inside a hunk must NOT be
	// misparsed as file headers.
	// 2. "\ No newline at end of file" must not break hunk counting.
	// 3. Lines > 64 KiB (minified) must parse without bufio.Scanner token errors.
	longMinified := strings.Repeat("a", 70*1024) + "NEEDLE_HUGE" + strings.Repeat("b", 1024)
	diffText := strings.Join([]string{
		"diff --git a/sql/query.sql b/sql/query.sql",
		"index 1111111..2222222 100644",
		"--- a/sql/query.sql",
		"+++ b/sql/query.sql",
		"@@ -1,3 +1,3 @@",
		"--- NEEDLE comment header that looks like diff minus",
		"+++ NEEDLE plus header that looks like diff plus",
		" SELECT 1;",
		" SELECT 2;",
		`\ No newline at end of file`,
		"diff --git a/old_name.ts b/new_name.ts",
		"similarity index 90%",
		"rename from old_name.ts",
		"rename to new_name.ts",
		"--- a/old_name.ts",
		"+++ b/new_name.ts",
		"@@ -1 +1 @@",
		"-const old = 1;",
		"+" + longMinified,
		"diff --git a/img.png b/img.png",
		"Binary files a/img.png and b/img.png differ",
		"",
	}, "\n")

	out, err := ParseDiffSearchStream(strings.NewReader(diffText), "needle", DiffSearchOptions{})
	if err != nil {
		t.Fatalf("ParseDiffSearchStream: %v", err)
	}
	if out.TotalFiles != 2 {
		t.Fatalf("TotalFiles = %d, want 2", out.TotalFiles)
	}
	if len(out.Matches) != 3 {
		t.Fatalf("len(Matches) = %d, want 3: %+v", len(out.Matches), out.Matches)
	}
	if out.Matches[0].GetPath() != "sql/query.sql" || out.Matches[0].GetOp() != "-" || out.Matches[0].GetOldLine() != 1 {
		t.Errorf("match[0] = %+v", out.Matches[0])
	}
	if out.Matches[1].GetPath() != "sql/query.sql" || out.Matches[1].GetOp() != "+" || out.Matches[1].GetNewLine() != 1 {
		t.Errorf("match[1] = %+v", out.Matches[1])
	}
	if out.Matches[2].GetPath() != "new_name.ts" || out.Matches[2].GetFrom() != "old_name.ts" || out.Matches[2].GetStatus() != protocol.GitRenamed {
		t.Errorf("match[2] = %+v", out.Matches[2])
	}
	if !strings.Contains(out.Matches[2].GetText(), "NEEDLE_HUGE") {
		t.Errorf("match[2] clipped snippet lost NEEDLE_HUGE: %q", out.Matches[2].GetText())
	}
}

func TestParseDiffSearchStreamPerFileCapTotalCapAndDrawerOnly(t *testing.T) {
	var b strings.Builder
	b.WriteString("diff --git a/big.lock b/big.lock\n")
	b.WriteString("new file mode 100644\n")
	b.WriteString("--- /dev/null\n+++ b/big.lock\n")
	b.WriteString("@@ -0,0 +1,2010 @@\n")
	for i := 1; i <= 2010; i++ {
		if i <= 60 || i == 2005 {
			b.WriteString("+hit line\n")
		} else {
			b.WriteString("+other line\n")
		}
	}
	b.WriteString("diff --git a/app.go b/app.go\n")
	b.WriteString("--- a/app.go\n+++ b/app.go\n")
	b.WriteString("@@ -1,1 +1,1 @@\n-old\n+hit app\n")

	// Per-file cap = 50 ensures app.go still gets matched even though big.lock had 61 hits.
	out, err := ParseDiffSearchStream(strings.NewReader(b.String()), "hit", DiffSearchOptions{
		MaxMatches:    100,
		PerFileMax:    50,
		MaxShownLines: 2000,
	})
	if err != nil {
		t.Fatalf("ParseDiffSearchStream: %v", err)
	}
	if !out.Truncated || out.BudgetReached {
		t.Fatalf("Truncated=%v BudgetReached=%v, want true/false", out.Truncated, out.BudgetReached)
	}
	if out.TotalFiles != 2 || len(out.Matches) != 51 {
		t.Fatalf("TotalFiles=%d len(Matches)=%d, want 2 and 51", out.TotalFiles, len(out.Matches))
	}
	if out.Matches[50].GetPath() != "app.go" {
		t.Fatalf("last match path = %q, want app.go", out.Matches[50].GetPath())
	}

	// Verify drawer_only past MaxShownLines=2000 (with higher PerFileMax so line 2005 is emitted).
	out2, err := ParseDiffSearchStream(strings.NewReader(b.String()), "hit", DiffSearchOptions{
		MaxMatches:    100,
		PerFileMax:    100,
		MaxShownLines: 2000,
	})
	if err != nil {
		t.Fatalf("ParseDiffSearchStream(2): %v", err)
	}
	foundDrawerOnly := false
	for _, m := range out2.Matches {
		if m.GetPath() == "big.lock" && m.GetNewLine() == 2005 && m.GetDrawerOnly() {
			foundDrawerOnly = true
		}
	}
	if !foundDrawerOnly {
		t.Fatal("expected match at line 2005 to be flagged drawer_only=true")
	}

	// Verify total MaxMatches triggers BudgetReached early stop.
	out3, err := ParseDiffSearchStream(strings.NewReader(b.String()), "hit", DiffSearchOptions{
		MaxMatches: 5,
		PerFileMax: 50,
	})
	if err != nil {
		t.Fatalf("ParseDiffSearchStream(3): %v", err)
	}
	if !out3.BudgetReached || !out3.Truncated || len(out3.Matches) != 5 {
		t.Fatalf("BudgetReached=%v Truncated=%v len=%d, want true/true/5", out3.BudgetReached, out3.Truncated, len(out3.Matches))
	}
}

func TestSearchUntrackedReader(t *testing.T) {
	var out DiffSearchOutput
	if err := SearchUntrackedReader("new.go", "hello", strings.NewReader("foo\nHELLO world\nbar\n"), DiffSearchOptions{}, &out); err != nil {
		t.Fatalf("SearchUntrackedReader: %v", err)
	}
	if len(out.Matches) != 1 || out.Matches[0].GetNewLine() != 2 || out.Matches[0].GetOp() != "+" || out.Matches[0].GetStatus() != protocol.GitAdded {
		t.Fatalf("untracked match = %+v", out.Matches)
	}
	// Binary file skipped.
	if err := SearchUntrackedReader("bin.dat", "hello", strings.NewReader("hello\x00world"), DiffSearchOptions{}, &out); err != nil {
		t.Fatalf("SearchUntrackedReader binary: %v", err)
	}
	if len(out.Matches) != 1 {
		t.Fatalf("binary untracked file was matched: %+v", out.Matches)
	}
}

func TestLinearFoldMatcherAndBoundedSnippet(t *testing.T) {
	// Pathological input that causes O(|s|*|needle|) in naive matchers.
	longLine := strings.Repeat("a", 200_000) + "b"
	needle := strings.Repeat("A", 1000) + "B"
	lo, hi := IndexFold(longLine, needle, 0)
	if lo != 200_000-1000 || hi != 200_001 {
		t.Fatalf("IndexFold = (%d, %d), want (%d, %d)", lo, hi, 199_000, 200_001)
	}

	// Bounded snippet clipping on a 1 MiB single line.
	huge := strings.Repeat("x", 500_000) + "NEEDLE" + strings.Repeat("y", 500_000)
	clip := ClipSearchSnippet(huge, "needle", 60)
	if !strings.Contains(clip, "NEEDLE") || len([]rune(clip)) > 62 {
		t.Fatalf("ClipSearchSnippet on huge line = %q (runes=%d)", clip, len([]rune(clip)))
	}
}

func TestParseDiffSearchStreamImmediateStopAndContextCancel(t *testing.T) {
	// Immediate stop when MaxMatches is appended, marking Truncated when stream isn't at EOF.
	diff := `diff --git a/f.txt b/f.txt
--- a/f.txt
+++ b/f.txt
@@ -1,3 +1,3 @@
+hit 1
+hit 2
+hit 3
`
	out, err := ParseDiffSearchStream(strings.NewReader(diff), "hit", DiffSearchOptions{MaxMatches: 1})
	if err != nil {
		t.Fatalf("ParseDiffSearchStream: %v", err)
	}
	if len(out.Matches) != 1 || !out.BudgetReached || !out.Truncated {
		t.Fatalf("got len=%d BudgetReached=%v Truncated=%v, want 1/true/true", len(out.Matches), out.BudgetReached, out.Truncated)
	}

	// Untracked phase entered at cap must set Truncated=true.
	outAtCap := DiffSearchOutput{
		Matches:       out.Matches,
		TotalFiles:    1,
		BudgetReached: true,
		Truncated:     false,
	}
	if err := SearchUntrackedReader("new.txt", "hit", strings.NewReader("hit\n"), DiffSearchOptions{MaxMatches: 1}, &outAtCap); err != nil {
		t.Fatalf("SearchUntrackedReader: %v", err)
	}
	if !outAtCap.Truncated {
		t.Fatal("expected Truncated=true when untracked phase is skipped at MaxMatches cap")
	}

	// Context cancellation stops matching inside a long single line.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	longDiff := "diff --git a/a.txt b/a.txt\n--- a/a.txt\n+++ b/a.txt\n@@ -0,0 +1,1 @@\n+" + strings.Repeat("z", 100_000) + "\n"
	if _, err := ParseDiffSearchStreamCtx(ctx, strings.NewReader(longDiff), "needle", DiffSearchOptions{}); err == nil {
		t.Fatal("expected context error on cancelled stream")
	}
}

func TestFindFoldSpansExpandedTabAndWhitespaceParity(t *testing.T) {
	raw := "\tfoo\tbar  baz"
	exp, spans := FindFoldSpansExpanded(raw, "foo\tbar", 4, 64)
	if exp != "    foo    bar  baz" {
		t.Fatalf("expanded = %q", exp)
	}
	if len(spans) != 1 || exp[spans[0][0]:spans[0][1]] != "foo    bar" {
		t.Fatalf("tab query spans = %v (slice=%q), want foo    bar", spans, exp[spans[0][0]:spans[0][1]])
	}
	// Literal 2-space query must match "  baz" in raw, NOT the expanded tab.
	exp2, spans2 := FindFoldSpansExpanded(raw, "  ", 4, 64)
	if len(spans2) != 1 || spans2[0][0] < 10 || exp2[spans2[0][0]:spans2[0][1]] != "  " {
		t.Fatalf("space query spans = %v on %q", spans2, exp2)
	}
}

func TestOversizedPathMarksDrawerOnly(t *testing.T) {
	diff := `diff --git a/big.txt b/big.txt
--- a/big.txt
+++ b/big.txt
@@ -1,1 +1,1 @@
-old
+new needle
`
	out, err := ParseDiffSearchStream(strings.NewReader(diff), "needle", DiffSearchOptions{
		OversizedPath: func(p string) bool { return p == "big.txt" },
	})
	if err != nil {
		t.Fatalf("ParseDiffSearchStream: %v", err)
	}
	if len(out.Matches) != 1 || !out.Matches[0].GetDrawerOnly() {
		t.Fatalf("expected oversized file match to be drawer_only, got %+v", out.Matches)
	}
}
