package pathscope_test

import (
	"strings"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/mako/internal/sys/pathscope"
)

func genPathSegments() homun.Gen[[]string] {
	seg := gen.StringAlphaNum(1, 6)
	return gen.SliceOf(seg, 0, 5)
}

func joinPath(segs []string, windows bool, trailingSlash bool) string {
	sep := "/"
	prefix := "/"
	if windows {
		sep = `\`
		prefix = `C:\`
	}
	p := prefix + strings.Join(segs, sep)
	if trailingSlash && len(segs) > 0 {
		p += sep
	}
	return p
}

func TestPathScopeAlgebraHomun(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		win := t.Draw("windows", gen.Bool())
		trailA := t.Draw("trail_a", gen.Bool())
		trailB := t.Draw("trail_b", gen.Bool())
		segsA := t.Draw("segs_a", genPathSegments())
		extraB := t.Draw("extra_b", genPathSegments())
		extraC := t.Draw("extra_c", genPathSegments())

		pathA := joinPath(segsA, win, trailA)
		segsB := append(append([]string(nil), segsA...), extraB...)
		pathB := joinPath(segsB, win, trailB)
		segsC := append(append([]string(nil), segsB...), extraC...)
		pathC := joinPath(segsC, win, false)

		// 1. Reflexivity: every path is within itself.
		if !pathscope.Within(pathA, pathA) {
			t.Fatalf("Within(%q, %q) = false", pathA, pathA)
		}

		// 2. Descendant containment: extending segments is ALWAYS within ancestor.
		if !pathscope.Within(pathB, pathA) {
			t.Fatalf("descendant Within(%q, %q) = false", pathB, pathA)
		}
		if !pathscope.Within(pathC, pathA) {
			t.Fatalf("transitive Within(%q, %q) = false", pathC, pathA)
		}

		// 3. Prefix-confusion immunity: /a/bc is NEVER within /a/b.
		if len(segsA) > 0 {
			sibSegs := append([]string(nil), segsA...)
			sibSegs[len(sibSegs)-1] += "extra"
			sibling := joinPath(sibSegs, win, false)
			if pathscope.Within(sibling, pathA) {
				t.Fatalf("prefix confusion: Within(%q, %q) = true", sibling, pathA)
			}
		}

		// 4. Covers invariants:
		// - Empty loc never covers anything.
		if pathscope.Covers("", pathB, "") {
			t.Fatalf("Covers empty loc returned true for %q", pathB)
		}
		// - Without a separate nested repo, ancestor loc covers descendant dir.
		if !pathscope.Covers(pathA, pathB, "") {
			t.Fatalf("Covers(%q, %q, \"\") = false", pathA, pathB)
		}
		// - Worktree outside loc whose repo IS loc IS covered.
		worktreeDir := joinPath([]string{"tmp", "wt"}, win, false)
		if !pathscope.Covers(pathA, worktreeDir, pathA) {
			t.Fatalf("Covers(%q, %q, %q) = false for worktree of loc", pathA, worktreeDir, pathA)
		}
		// - Monorepo folder (loc=pathB inside repo=pathA) covers descendant pathC.
		if !pathscope.Covers(pathB, pathC, pathA) {
			t.Fatalf("Covers(%q, %q, %q) = false for monorepo folder", pathB, pathC, pathA)
		}
		// - A strictly nested git repo inside loc is its own project (NOT covered by ancestor loc).
		if len(extraB) > 0 && pathB != pathA {
			if pathscope.Covers(pathA, pathC, pathB) {
				t.Fatalf("Covers(%q, %q, %q) = true for strictly nested repo", pathA, pathC, pathB)
			}
			if pathscope.Covers(pathA, worktreeDir, pathB) {
				t.Fatalf("Covers(%q, %q, %q) = true for worktree of strictly nested repo", pathA, worktreeDir, pathB)
			}
		}

		t.Cover("pathscope:windows", 35, win)
		t.Cover("pathscope:unix", 35, !win)
	}, homun.WithChecks(300), homun.WithPropID("pathscope_algebra"))
}
