// Package main writes a release's notes from its Conventional Commits.
//
// Usage:
//
//	go run ./release/notes -repo OWNER/NAME -to TAG [-from PREV_TAG] [-rev REV]
//
// It reads `git log --no-merges PREV_TAG..REV` (REV defaults to HEAD; without
// -from, PREV_TAG is the newest release tag before TAG, or the newest tag at
// all for a prerelease TAG) and
// groups the commits by type: breaking changes first, then features, fixes
// and performance, with refactoring, build, CI, tests, docs and chores folded
// into a collapsed section. Each entry links its pull request, when the
// subject ends in "(#N)", or else its commit. Version bumps are left out.
package main

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ironpark/ggrep/regexp"
)

// commit is one parsed commit.
type commit struct {
	Hash     string
	Type     string // lower-case Conventional Commit type; "" when it has none
	Scope    string
	Subject  string // the description, without type, scope or PR reference
	PR       int    // the pull request the subject ends with, or 0
	Breaking bool
}

var (
	headerRe = regexp.MustCompile(`^([A-Za-z]+)(?:\(([^()]*)\))?(!)?:\s*(.*)$`)
	prRe     = regexp.MustCompile(`\s*\(#(\d+)\)\s*$`)
)

// parse reads a commit from its hash, subject line and body.
func parse(hash, subject, body string) commit {
	c := commit{Hash: hash, Subject: strings.TrimSpace(subject)}
	if m := prRe.FindStringSubmatchIndex(c.Subject); m != nil {
		var n int
		if _, err := fmt.Sscanf(c.Subject[m[2]:m[3]], "%d", &n); err == nil && n > 0 {
			c.PR = n
			c.Subject = strings.TrimSpace(c.Subject[:m[0]])
		}
	}
	if m := headerRe.FindStringSubmatch(c.Subject); m != nil && strings.TrimSpace(m[4]) != "" {
		c.Type = strings.ToLower(m[1])
		c.Scope = strings.TrimSpace(m[2])
		c.Breaking = m[3] == "!"
		c.Subject = strings.TrimSpace(m[4])
	}
	for line := range strings.SplitSeq(body, "\n") {
		if strings.HasPrefix(line, "BREAKING CHANGE:") || strings.HasPrefix(line, "BREAKING-CHANGE:") {
			c.Breaking = true
		}
	}
	return c
}

// skipped says whether a commit stays out of the notes: version bumps.
func skipped(c commit) bool {
	return c.Type == "chore" && c.Scope == "release" && strings.HasPrefix(strings.ToLower(c.Subject), "bump version")
}

// section is one heading of the notes and the types it gathers.
type section struct {
	Title  string
	Types  []string
	Folded bool // inside the collapsed "Maintenance" block
}

var sections = []section{
	{Title: "Features", Types: []string{"feat"}},
	{Title: "Fixes", Types: []string{"fix"}},
	{Title: "Performance", Types: []string{"perf"}},
	{Title: "Refactoring", Types: []string{"refactor", "style"}, Folded: true},
	{Title: "Documentation", Types: []string{"docs"}, Folded: true},
	{Title: "Build and CI", Types: []string{"build", "ci"}, Folded: true},
	{Title: "Tests", Types: []string{"test"}, Folded: true},
	{Title: "Other changes", Types: nil, Folded: true}, // chores and unconventional commits
}

// sectionOf is the index in sections a commit's type belongs to.
func sectionOf(c commit) int {
	for i, s := range sections {
		for _, t := range s.Types {
			if c.Type == t {
				return i
			}
		}
	}
	return len(sections) - 1
}

// render writes the notes of commits, newest first as git log gives them.
func render(repo, from, to string, commits []commit) string {
	var b strings.Builder
	var breaking []commit
	grouped := make([][]commit, len(sections))
	for _, c := range commits {
		if skipped(c) {
			continue
		}
		if c.Breaking {
			breaking = append(breaking, c)
		}
		i := sectionOf(c)
		grouped[i] = append(grouped[i], c)
	}

	writeList := func(level string, title string, cs []commit) {
		if len(cs) == 0 {
			return
		}
		fmt.Fprintf(&b, "%s %s\n\n", level, title)
		for _, c := range cs {
			b.WriteString(entry(repo, c))
		}
		b.WriteString("\n")
	}

	writeList("###", "⚠️ Breaking changes", breaking)
	var folded []int
	for i, s := range sections {
		if s.Folded {
			if len(grouped[i]) > 0 {
				folded = append(folded, i)
			}
			continue
		}
		writeList("###", s.Title, grouped[i])
	}
	if len(folded) > 0 {
		n := 0
		for _, i := range folded {
			n += len(grouped[i])
		}
		fmt.Fprintf(&b, "<details>\n<summary>Maintenance (%d)</summary>\n\n", n)
		for _, i := range folded {
			writeList("####", sections[i].Title, grouped[i])
		}
		b.WriteString("</details>\n\n")
	}
	if b.Len() == 0 {
		b.WriteString("No user-facing changes.\n\n")
	}
	if repo != "" && from != "" && to != "" {
		fmt.Fprintf(&b, "**Full changelog**: https://github.com/%s/compare/%s...%s\n", repo, from, to)
	}
	return b.String()
}

// entry is one commit's list item.
func entry(repo string, c commit) string {
	var b strings.Builder
	b.WriteString("- ")
	if c.Scope != "" {
		fmt.Fprintf(&b, "**%s:** ", escape(c.Scope))
	}
	b.WriteString(escape(capitalize(c.Subject)))
	switch {
	case c.PR > 0 && repo != "":
		fmt.Fprintf(&b, " ([#%d](https://github.com/%s/pull/%d))", c.PR, repo, c.PR)
	case c.PR > 0:
		fmt.Fprintf(&b, " (#%d)", c.PR)
	case c.Hash != "":
		short := c.Hash
		if len(short) > 8 {
			short = short[:8]
		}
		if repo != "" {
			fmt.Fprintf(&b, " ([%s](https://github.com/%s/commit/%s))", short, repo, c.Hash)
		} else {
			fmt.Fprintf(&b, " (%s)", short)
		}
	}
	b.WriteString("\n")
	return b.String()
}

func capitalize(s string) string {
	r, n := utf8.DecodeRuneInString(s)
	if n == 0 || !unicode.IsLower(r) {
		return s
	}
	return string(unicode.ToUpper(r)) + s[n:]
}

// escape keeps a subject from opening HTML in the notes, which GitHub and
// an appcast's description would otherwise render.
func escape(s string) string {
	return strings.NewReplacer("<", "&lt;", ">", "&gt;").Replace(s)
}
