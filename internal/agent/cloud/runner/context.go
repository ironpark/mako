package runner

import (
	"cmp"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"
)

const (
	// maxContext bounds what the first message carries of the user's own.
	// The message is one argument of claude's, which Linux ends at 128 KiB.
	maxContext = 72 << 10
	// maxImports is how deep a CLAUDE.md's imports are followed, as Claude
	// Code does.
	maxImports = 5
)

// userContext is what a local Claude Code session reads of the user's own,
// and a cloud session, started from a clone, does not have.
type userContext struct {
	text    string
	files   int      // the files text holds
	omitted []string // the files left out, as they did not fit
}

// doc is one of the files.
type doc struct {
	path, text string
}

// collectContext reads the instructions and memory a session in project
// would have here: the user's CLAUDE.md with what it imports, the project's
// CLAUDE.local.md, and the memory kept for the project. The repository's own
// CLAUDE.md is in the clone already.
//
// Memory is an index, MEMORY.md, whose files Claude reads when it needs one.
// It can't from the cloud, so they go along, the project's before others'
// and the smallest first, while they fit.
func collectContext(configDir, home, project string) userContext {
	var docs []doc
	seen := map[string]bool{}
	var add func(path string, depth int)
	add = func(path string, depth int) {
		path = filepath.Clean(path)
		if depth > maxImports || seen[path] {
			return
		}
		seen[path] = true
		b, err := os.ReadFile(path)
		if err != nil || strings.TrimSpace(string(b)) == "" {
			return
		}
		docs = append(docs, doc{path, strings.TrimSpace(string(b))})
		for _, imported := range imports(string(b)) {
			add(resolveImport(imported, filepath.Dir(path), home), depth+1)
		}
	}
	add(filepath.Join(configDir, "CLAUDE.md"), 0)
	add(filepath.Join(project, "CLAUDE.local.md"), 0)
	var memory []string
	for _, root := range projectRoots(project) {
		dir := filepath.Join(configDir, "projects", projectSlug(root), "memory")
		add(filepath.Join(dir, "MEMORY.md"), 0)
		memory = append(memory, dir)
	}
	for _, d := range docs {
		if dir := filepath.Dir(d.path); filepath.Base(d.path) == "MEMORY.md" && !slices.Contains(memory, dir) {
			memory = append(memory, dir)
		}
	}

	var out userContext
	var b strings.Builder
	put := func(d doc) {
		block := fmt.Sprintf("<file path=%q>\n%s\n</file>\n", tilde(d.path, home), d.text)
		if b.Len()+len(block) > maxContext {
			out.omitted = append(out.omitted, tilde(d.path, home))
			return
		}
		b.WriteString(block)
		out.files++
	}
	for _, d := range docs {
		put(d)
	}
	for _, dir := range memory {
		var notes []doc
		paths, _ := filepath.Glob(filepath.Join(escapeGlob(dir), "*.md"))
		for _, path := range paths {
			if text, err := os.ReadFile(path); err == nil && !seen[path] && len(text) > 0 {
				seen[path] = true
				notes = append(notes, doc{path, strings.TrimSpace(string(text))})
			}
		}
		slices.SortStableFunc(notes, func(a, b doc) int { return cmp.Compare(len(a.text), len(b.text)) })
		for _, n := range notes {
			put(n)
		}
	}
	out.text = b.String()
	return out
}

const contextStart, contextEnd = "<user_context>", "</user_context>"

// withoutContext is a first message's task alone.
func withoutContext(text string) string {
	if !strings.HasPrefix(text, contextStart) {
		return text
	}
	// The last end, as the files may name it.
	if i := strings.LastIndex(text, contextEnd+"\n\n"); i >= 0 {
		return text[i+len(contextEnd)+2:]
	}
	return text
}

// message is a cloud session's first message: task, after what it needs to
// know of the user.
func (c userContext) message(task string) string {
	if c.files == 0 {
		return task
	}
	var b strings.Builder
	b.WriteString(contextStart + "\n")
	b.WriteString("These are the user's own instructions and memory, copied from their computer, where they started this session. Follow them as you would your CLAUDE.md. This session runs in the cloud, so folders, apps and tools they name on that computer are not here.\n")
	b.WriteString(c.text)
	if len(c.omitted) > 0 {
		fmt.Fprintf(&b, "Left out, as they did not fit (ask the user if you need one): %s\n", strings.Join(c.omitted, ", "))
	}
	b.WriteString(contextEnd + "\n\n")
	b.WriteString(task)
	return b.String()
}

var (
	fenced     = regexp.MustCompile("(?ms)^[ \t]*```.*?^[ \t]*```[ \t]*$")
	inlineCode = regexp.MustCompile("`[^`\n]*`")
	importMark = regexp.MustCompile(`(?m)(?:^|\s)@([^\s@]+)`)
)

// imports are the files text imports, written @path outside code.
func imports(text string) []string {
	text = inlineCode.ReplaceAllString(fenced.ReplaceAllString(text, ""), "")
	var out []string
	for _, m := range importMark.FindAllStringSubmatch(text, -1) {
		out = append(out, m[1])
	}
	return out
}

func resolveImport(path, dir, home string) string {
	if rest, ok := strings.CutPrefix(path, "~/"); ok {
		return filepath.Join(home, rest)
	}
	if filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(dir, path)
}

// projectRoots are the folders Claude Code may keep project's memory under:
// its own, and that of the repository it is in, which worktrees share.
func projectRoots(project string) []string {
	roots := []string{project}
	out, err := exec.Command("git", "-C", project, "rev-parse", "--path-format=absolute", "--git-common-dir").Output()
	if err != nil {
		return roots
	}
	if common := strings.TrimSpace(string(out)); filepath.Base(common) == ".git" {
		if root := filepath.Dir(common); root != project {
			roots = append(roots, root)
		}
	}
	return roots
}

// projectSlug is the name of project's folder in Claude Code's projects.
func projectSlug(project string) string {
	return strings.Map(func(r rune) rune {
		if r < unicode.MaxASCII && (unicode.IsLetter(r) || unicode.IsDigit(r)) {
			return r
		}
		return '-'
	}, project)
}

// escapeGlob has filepath.Glob take dir as it is.
func escapeGlob(dir string) string {
	return strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`).Replace(dir)
}

func tilde(path, home string) string {
	if rest, ok := strings.CutPrefix(path, home+string(filepath.Separator)); ok && home != "" {
		return "~/" + filepath.ToSlash(rest)
	}
	return path
}
