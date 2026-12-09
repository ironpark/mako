package main

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestParse(t *testing.T) {
	cases := []struct {
		subject, body string
		want          commit
	}{
		{"feat(gui): desktop auto-update via signed Sparkle 2 appcast", "",
			commit{Type: "feat", Scope: "gui", Subject: "desktop auto-update via signed Sparkle 2 appcast"}},
		{"fix(agy,daemon,mobile,usage): scraping bugs from #149 (#167)", "",
			commit{Type: "fix", Scope: "agy,daemon,mobile,usage", Subject: "scraping bugs from #149", PR: 167}},
		{"refactor!: drop the v1 wire format", "",
			commit{Type: "refactor", Subject: "drop the v1 wire format", Breaking: true}},
		{"feat(api): rename Open", "Body.\n\nBREAKING CHANGE: Open is now Start.",
			commit{Type: "feat", Scope: "api", Subject: "rename Open", Breaking: true}},
		{"Merge remote-tracking branch 'origin/main'", "",
			commit{Subject: "Merge remote-tracking branch 'origin/main'"}},
		{"fix: ", "", commit{Subject: "fix:"}},
		{"Fix(Core): Keep draining", "", commit{Type: "fix", Scope: "Core", Subject: "Keep draining"}},
	}
	for _, c := range cases {
		got := parse("", c.subject, c.body)
		if got != c.want {
			t.Errorf("parse(%q) = %+v, want %+v", c.subject, got, c.want)
		}
	}
}

func TestRender(t *testing.T) {
	commits := []commit{
		parse("aaaaaaaaaaaa", "chore(release): bump version to 0.19.0", ""),
		parse("bbbbbbbbbbbb", "feat(gui): add UI zoom", ""),
		parse("cccccccccccc", "fix(daemon): hide blocks (#174)", ""),
		parse("dddddddddddd", "test(gui): wait for <restore>", ""),
		parse("eeeeeeeeeeee", "refactor(api)!: rename Open", ""),
	}
	got := render("o/r", "v0.18.3", "v0.19.0", commits)
	for _, want := range []string{
		"### ⚠️ Breaking changes\n\n- **api:** Rename Open ([eeeeeeee](https://github.com/o/r/commit/eeeeeeeeeeee))\n",
		"### Features\n\n- **gui:** Add UI zoom ([bbbbbbbb](https://github.com/o/r/commit/bbbbbbbbbbbb))\n",
		"### Fixes\n\n- **daemon:** Hide blocks ([#174](https://github.com/o/r/pull/174))\n",
		"<summary>Maintenance (2)</summary>",
		"- **gui:** Wait for &lt;restore&gt;",
		"**Full changelog**: https://github.com/o/r/compare/v0.18.3...v0.19.0\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("notes lack %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "bump version") {
		t.Errorf("notes list the version bump:\n%s", got)
	}
	if strings.Index(got, "### Features") > strings.Index(got, "### Fixes") {
		t.Errorf("features are not listed before fixes:\n%s", got)
	}
}

func TestRenderNothing(t *testing.T) {
	got := render("", "", "", []commit{parse("a", "chore(release): bump version to 1.0.0", "")})
	if got != "No user-facing changes.\n\n" {
		t.Errorf("render = %q", got)
	}
}

// FuzzParse checks that any commit message parses into an entry that keeps
// to one line, opens no HTML, and never loses a non-empty subject.
func FuzzParse(f *testing.F) {
	for _, s := range []string{
		"feat(gui): x (#1)", "fix!: y", "refactor(a)(b): z", "fix: (#0)", "(#12)", ": x",
		"feat(): x", "feat(<b>): <script>", "fix: trailing (#99999999999999999999)",
	} {
		f.Add(s, "BREAKING CHANGE: z")
	}
	f.Fuzz(func(t *testing.T, subject, body string) {
		if strings.ContainsAny(subject, "\n\r") {
			t.Skip() // git's %s is one line
		}
		c := parse("0123456789abcdef", subject, body)
		if c.PR < 0 {
			t.Fatalf("negative PR %d", c.PR)
		}
		if strings.TrimSpace(subject) != "" && c.Subject == "" && c.PR == 0 {
			t.Fatalf("parse(%q) lost its subject: %+v", subject, c)
		}
		e := entry("o/r", c)
		if strings.Count(e, "\n") != 1 || !strings.HasSuffix(e, "\n") {
			t.Fatalf("entry spans lines: %q", e)
		}
		if strings.ContainsAny(strings.TrimPrefix(e, "- "), "<>") && utf8.ValidString(subject) {
			t.Fatalf("entry opens HTML: %q", e)
		}
	})
}
