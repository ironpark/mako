package runner

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// maxContext bounds what the first message carries of the user's own.
	// The message is one argument of claude's, which Linux ends at 128 KiB.
	maxContext = 72 << 10
	// maxArgBytes keeps the full "--cloud=<msg>" argument safely under Linux's
	// 128 KiB MAX_ARG_STRLEN single-argument limit.
	maxArgBytes = 120 << 10
	// maxOmittedBytes caps the omitted-files note so a long list of paths
	// cannot push the first message past maxArgBytes.
	maxOmittedBytes = 512
	// maxImports is how deep a CLAUDE.md's imports are followed, as Claude
	// Code does.
	maxImports = 5
)

var errFirstMessageTooLong = errors.New("first message is too long for claude --cloud")

// userContext is what a local Claude Code session reads of the user's own,
// and a cloud session, started from a clone, does not have.
type userContext struct {
	text    string
	files   int      // the files text holds
	names   []string // display paths of the files text holds
	omitted []string // the files left out, as they did not fit
	docs    []doc    // ordered blocks used to build text (may be trimmed for large tasks)
	home    string
}

// doc is one of the files.
type doc struct {
	path, text string
}

// collectContext reads the instructions and memory a session in project
// would have here: the user's CLAUDE.md with what it imports, the project's
// CLAUDE.local.md (when untracked), and the memory kept for the project. The
// repository's own CLAUDE.md is in the clone already.
//
// Imports are resolved through symlinks and confined to their owning root
// (configDir for user/memory files, project for CLAUDE.local.md), skipping
// non-regular files, binary/non-UTF-8 files, and reads larger than maxContext.
//
// Memory is an index, MEMORY.md, whose files Claude reads when it needs one.
// It can't from the cloud, so they go along, the project's before others'
// and the smallest first, while they fit.
func collectContext(configDir, home, project string) userContext {
	var docs []doc
	var tooBig []string
	seen := map[string]bool{}
	configRoots := resolveRoots(configDir)
	projectAllow := resolveRoots(project)

	var add func(path string, depth int, roots []string)
	add = func(path string, depth int, roots []string) {
		if depth > maxImports {
			return
		}
		real, err := filepath.EvalSymlinks(path)
		if err != nil {
			return
		}
		real = filepath.Clean(real)
		if seen[real] || !withinAnyRoot(real, roots) {
			return
		}
		seen[real] = true
		text, ok, big := readTextFile(real, maxContext)
		if big {
			tooBig = append(tooBig, tilde(real, home))
			return
		}
		if !ok {
			return
		}
		docs = append(docs, doc{real, text})
		for _, imported := range imports(text) {
			add(resolveImport(imported, filepath.Dir(real), home), depth+1, roots)
		}
	}
	// Trust the user's own top-level ~/.claude/CLAUDE.md even when symlinked
	// (e.g. dotfiles/stow), while confining its imports to configDir and its
	// own resolved directory.
	topClaude := filepath.Join(configDir, "CLAUDE.md")
	topRoots := configRoots
	if realTop, err := filepath.EvalSymlinks(topClaude); err == nil {
		dir := filepath.Clean(filepath.Dir(realTop))
		if !withinAnyRoot(dir, topRoots) {
			topRoots = append(slices.Clone(topRoots), dir)
		}
	}
	add(topClaude, 0, topRoots)
	if project != "" && !isGitTracked(project, "CLAUDE.local.md") {
		add(filepath.Join(project, "CLAUDE.local.md"), 0, projectAllow)
	}
	var memory []string
	for _, root := range projectRoots(project) {
		dir := filepath.Join(configDir, "projects", projectSlug(root), "memory")
		add(filepath.Join(dir, "MEMORY.md"), 0, configRoots)
		memory = append(memory, dir)
	}
	for _, d := range docs {
		// Only scan sibling notes of MEMORY.md files located within configRoots
		// (never arbitrary project directories referenced by CLAUDE.local.md).
		if dir := filepath.Dir(d.path); filepath.Base(d.path) == "MEMORY.md" && withinAnyRoot(dir, configRoots) && !slices.Contains(memory, dir) {
			memory = append(memory, dir)
		}
	}

	out := userContext{home: home, omitted: tooBig}
	var b strings.Builder
	put := func(d doc) {
		block := formatFileBlock(d, home)
		if b.Len()+len(block) > maxContext {
			out.omitted = append(out.omitted, tilde(d.path, home))
			return
		}
		b.WriteString(block)
		out.files++
		out.names = append(out.names, tilde(d.path, home))
		out.docs = append(out.docs, d)
	}
	for _, d := range docs {
		put(d)
	}
	for _, dir := range memory {
		realDir, err := filepath.EvalSymlinks(dir)
		if err != nil {
			continue
		}
		realDir = filepath.Clean(realDir)
		// Reject a symlinked memory directory that escapes configRoots.
		if !withinAnyRoot(realDir, configRoots) {
			continue
		}
		var notes []doc
		paths, _ := filepath.Glob(filepath.Join(escapeGlob(realDir), "*.md"))
		for _, path := range paths {
			real, err := filepath.EvalSymlinks(path)
			if err != nil {
				continue
			}
			real = filepath.Clean(real)
			if seen[real] || !withinAnyRoot(real, configRoots) {
				continue
			}
			seen[real] = true
			text, ok, big := readTextFile(real, maxContext)
			if big {
				out.omitted = append(out.omitted, tilde(real, home))
				continue
			}
			if ok {
				notes = append(notes, doc{real, text})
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

func formatFileBlock(d doc, home string) string {
	// Escape any closing wrapper tag inside file content so withoutContext can
	// always split cleanly at the first closing tag.
	safe := strings.ReplaceAll(d.text, contextEnd, "<\\/user_context>")
	return fmt.Sprintf("<file path=%q>\n%s\n</file>\n", tilde(d.path, home), safe)
}

func resolveRoots(dirs ...string) []string {
	var out []string
	for _, d := range dirs {
		if d == "" {
			continue
		}
		if real, err := filepath.EvalSymlinks(d); err == nil {
			out = append(out, filepath.Clean(real))
		} else {
			out = append(out, filepath.Clean(d))
		}
	}
	return out
}

func withinAnyRoot(path string, roots []string) bool {
	for _, root := range roots {
		rel, err := filepath.Rel(root, path)
		if err != nil {
			continue
		}
		if rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))) {
			return true
		}
	}
	return false
}

// readTextFile reads up to maxBytes of a regular UTF-8 text file without NUL
// bytes. When a valid text file exceeds maxBytes, tooBig is true.
func readTextFile(path string, maxBytes int) (text string, ok bool, tooBig bool) {
	fi, err := os.Stat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return "", false, false
	}
	f, err := os.Open(path)
	if err != nil {
		return "", false, false
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, int64(maxBytes)+1))
	if err != nil {
		return "", false, false
	}
	if bytes.IndexByte(b, 0) >= 0 {
		return "", false, false
	}
	if len(b) > maxBytes {
		// Check prefix up to last rune boundary for valid UTF-8 so binary files
		// aren't misreported as omitted text files.
		check := b[:maxBytes]
		for len(check) > 0 && !utf8.Valid(check) && len(b[:maxBytes])-len(check) < utf8.UTFMax {
			check = check[:len(check)-1]
		}
		if !utf8.Valid(check) {
			return "", false, false
		}
		return "", false, true
	}
	if !utf8.Valid(b) {
		return "", false, false
	}
	s := strings.TrimSpace(string(b))
	if s == "" {
		return "", false, false
	}
	return s, true, false
}

// isGitTracked reports whether relPath is tracked in project's git index.
func isGitTracked(project, relPath string) bool {
	cmd := exec.Command("git", "-C", project, "ls-files", "--error-unmatch", "--", relPath)
	cmd.Env = cleanGitEnv()
	return cmd.Run() == nil
}

const contextStart, contextEnd = "<user_context>", "</user_context>"

// withoutContext is a message's task alone, without what mako put before it.
func withoutContext(text string) string {
	text = withoutProgressNote(text)
	if !strings.HasPrefix(text, contextStart) {
		return text
	}
	// File content escapes contextEnd, so the first closing marker always
	// ends the wrapper even when the user's task quotes it.
	if i := strings.Index(text, contextEnd+"\n\n"); i >= 0 {
		return text[i+len(contextEnd)+2:]
	}
	return text
}

const contextHeader = contextStart + "\n" +
	"These are the user's own instructions and memory, copied from their computer, where they started this session. Follow them as you would your CLAUDE.md. This session runs in the cloud, so folders, apps and tools they name on that computer are not here.\n"

// builtMessage is the formatted first message along with the effective context
// metadata actually included after trimming to maxArgBytes.
type builtMessage struct {
	text      string
	sentNames []string
	sentBytes int
	omitted   []string
}

// message is a cloud session's first message: task, after what it needs to
// know of the user. It shrinks optional context when task is large so the
// combined "--cloud=<msg>" argument stays within maxArgBytes.
func (c userContext) message(task string) string {
	b, _ := c.buildMessage(task)
	return b.text
}

func (c userContext) buildMessage(task string) (builtMessage, error) {
	const prefixLen = len("--cloud=")
	if prefixLen+len(task) > maxArgBytes {
		return builtMessage{}, errFirstMessageTooLong
	}
	if c.files == 0 && len(c.docs) == 0 {
		return builtMessage{text: task, omitted: slices.Clone(c.omitted)}, nil
	}
	docs := c.docs
	omitted := slices.Clone(c.omitted)
	render := func(body string, om []string) string {
		var b strings.Builder
		b.WriteString(contextHeader)
		b.WriteString(body)
		if note := formatOmitted(om); note != "" {
			b.WriteString(note)
		}
		b.WriteString(contextEnd + "\n\n")
		b.WriteString(task)
		return b.String()
	}
	if len(docs) == 0 {
		// Constructed directly in tests via userContext{text: ..., files: N}.
		msg := render(c.text, omitted)
		if prefixLen+len(msg) <= maxArgBytes {
			return builtMessage{text: msg, sentNames: slices.Clone(c.names), sentBytes: len(c.text), omitted: omitted}, nil
		}
		return builtMessage{text: task, omitted: omitted}, nil
	}
	for len(docs) > 0 {
		var body strings.Builder
		for _, d := range docs {
			body.WriteString(formatFileBlock(d, c.home))
		}
		msg := render(body.String(), omitted)
		if prefixLen+len(msg) <= maxArgBytes {
			names := make([]string, len(docs))
			for i, d := range docs {
				names[i] = tilde(d.path, c.home)
			}
			return builtMessage{text: msg, sentNames: names, sentBytes: body.Len(), omitted: omitted}, nil
		}
		dropped := docs[len(docs)-1]
		docs = docs[:len(docs)-1]
		omitted = append(omitted, tilde(dropped.path, c.home))
	}
	return builtMessage{text: task, omitted: omitted}, nil
}

func formatOmitted(omitted []string) string {
	if len(omitted) == 0 {
		return ""
	}
	const lead = "Left out, as they did not fit (ask the user if you need one): "
	var b strings.Builder
	b.WriteString(lead)
	for i, name := range omitted {
		sep := ""
		if i > 0 {
			sep = ", "
		}
		remAfter := len(omitted) - i - 1
		reserve := 0
		if remAfter > 0 {
			reserve = len(fmt.Sprintf(", and %d more", remAfter))
		}
		if b.Len()+len(sep)+len(name)+reserve+1 > maxOmittedBytes {
			if i == 0 {
				fmt.Fprintf(&b, "%d files", len(omitted))
			} else {
				fmt.Fprintf(&b, ", and %d more", len(omitted)-i)
			}
			break
		}
		b.WriteString(sep)
		b.WriteString(name)
	}
	b.WriteByte('\n')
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
	cmd := exec.Command("git", "-C", project, "rev-parse", "--path-format=absolute", "--git-common-dir")
	cmd.Env = cleanGitEnv()
	out, err := cmd.Output()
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
	if home == "" {
		return path
	}
	if rest, ok := strings.CutPrefix(path, home+string(filepath.Separator)); ok {
		return "~/" + filepath.ToSlash(rest)
	}
	if realHome, err := filepath.EvalSymlinks(home); err == nil && realHome != home {
		if rest, ok := strings.CutPrefix(path, realHome+string(filepath.Separator)); ok {
			return "~/" + filepath.ToSlash(rest)
		}
	}
	return path
}

// cleanGitEnv returns os.Environ() without Git repository-override variables
// that could redirect git or claude subprocesses to an unrelated repository,
// with extra key=value pairs appended.
func cleanGitEnv(extra ...string) []string {
	env := make([]string, 0, len(os.Environ())+len(extra))
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		switch k {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE",
			"GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES",
			"GIT_COMMON_DIR", "GIT_NAMESPACE", "GIT_SUPER_PREFIX",
			"GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT":
			continue
		}
		env = append(env, kv)
	}
	return append(env, extra...)
}
