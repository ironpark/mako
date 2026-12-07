// Package migrate implements deterministic, lossless migration from legacy v1
// prompt templates to Meta Prompts v2 and detects legacy api = 1 plugins in
// pure Go (without QuickJS or Wasmtime).
package migrate

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/ironpark/mako/internal/agent/metaprompt/spec"
)

// MarkerFile is written into targetMetaDir once an automatic migration pass has
// completed, making subsequent runs idempotent while still reporting unresolved
// items that require agent-assisted migration.
const MarkerFile = ".migrated-v2"

const maxManifestBytes = 64 << 10

// Kind identifies what kind of user artifact a migration Item describes.
type Kind string

const (
	KindMetaPrompt Kind = "meta-prompt"
	KindPlugin     Kind = "plugin"
)

// Status describes the outcome for a migrated file or scanned item.
type Status string

const (
	StatusMigrated   Status = "migrated"
	StatusNeedsAgent Status = "needs_agent"
	StatusSkipped    Status = "skipped"
)

// ValidateFunc checks whether migrated meta-prompt content is valid v2.
// When nil, MigrateContent and MigrateUserDir default to spec.ParseStatic.
type ValidateFunc func(name string, content []byte) error

// Options controls directory migration behavior.
type Options struct {
	DryRun   bool
	Force    bool
	Validate ValidateFunc // nil defaults to spec.ParseStatic
}

// ContentResult is the outcome of migrating a single meta-prompt's content.
type ContentResult struct {
	Content     []byte
	Changed     bool
	Status      Status // StatusMigrated or StatusNeedsAgent
	Diagnostics []string
}

// Item describes one meta-prompt or plugin processed during MigrateUserDir.
type Item struct {
	Kind        Kind
	Name        string
	Path        string
	Status      Status
	Original    string
	Diagnostics []string
}

// Report aggregates all items produced by MigrateUserDir.
type Report struct {
	Items []Item
}

func defaultValidate(name string, content []byte) error {
	_, err := spec.ParseStatic(name, content)
	return err
}

// MigrateContent deterministically upgrades a legacy v1 prompt template's
// content to Meta Prompts v2 and validates the result.
func MigrateContent(name string, content []byte, validate ValidateFunc) ContentResult {
	if validate == nil {
		validate = defaultValidate
	}

	raw := string(content)
	hasCRLF := strings.Contains(raw, "\r\n")
	norm := raw
	allCRLF := false
	if hasCRLF {
		norm = strings.ReplaceAll(raw, "\r\n", "\n")
		allCRLF = !strings.Contains(norm, "\r") && strings.Count(raw, "\r\n") == strings.Count(norm, "\n")
	}

	outNorm := norm
	frontStart, frontEnd, bodyStart, hasFront, unclosedFront := splitFrontMatter(norm)

	if hasFront {
		front := norm[frontStart:frontEnd]
		rewrittenFront := rewriteFrontMatter(front)
		if rewrittenFront != front {
			outNorm = norm[:frontStart] + rewrittenFront + norm[frontEnd:]
			delta := len(rewrittenFront) - len(front)
			frontEnd += delta
			bodyStart += delta
		}
	}

	if !unclosedFront {
		argNames := extractArgNames(name, outNorm, hasFront, frontStart, frontEnd)
		body := outNorm[bodyStart:]
		rewrittenBody := rewriteBody(body, argNames)
		if rewrittenBody != body {
			outNorm = outNorm[:bodyStart] + rewrittenBody
		}
	}

	var out []byte
	changed := outNorm != norm
	if !changed {
		out = slices.Clone(content)
	} else if hasCRLF && allCRLF {
		out = []byte(strings.ReplaceAll(outNorm, "\n", "\r\n"))
	} else {
		out = []byte(outNorm)
	}

	if err := validate(name, out); err != nil {
		return ContentResult{
			Content:     out,
			Changed:     changed,
			Status:      StatusNeedsAgent,
			Diagnostics: []string{err.Error()},
		}
	}
	return ContentResult{
		Content: out,
		Changed: changed,
		Status:  StatusMigrated,
	}
}

// MigrateUserDir migrates legacy templates from legacyTemplatesDir into
// targetMetaDir without deleting or mutating any file in legacyTemplatesDir,
// and scans pluginsDir for legacy api = 1 plugins.
func MigrateUserDir(legacyTemplatesDir, targetMetaDir, pluginsDir string, opts Options) (Report, error) {
	validate := opts.Validate
	if validate == nil {
		validate = defaultValidate
	}

	var report Report

	markerPath := ""
	markerExists := false
	if targetMetaDir != "" {
		markerPath = filepath.Join(targetMetaDir, MarkerFile)
		if _, err := os.Stat(markerPath); err == nil {
			markerExists = true
		} else if !errors.Is(err, os.ErrNotExist) {
			return Report{}, err
		}
	}

	if legacyTemplatesDir != "" {
		entries, err := os.ReadDir(legacyTemplatesDir)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return Report{}, err
			}
		} else {
			mdFiles := make([]string, 0, len(entries))
			for _, e := range entries {
				if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
					continue
				}
				mdFiles = append(mdFiles, e.Name())
			}
			slices.Sort(mdFiles)

			if !markerExists || opts.Force {
				for _, fname := range mdFiles {
					name := strings.TrimSuffix(fname, ".md")
					srcPath := filepath.Join(legacyTemplatesDir, fname)
					dstPath := srcPath
					if targetMetaDir != "" {
						dstPath = filepath.Join(targetMetaDir, fname)
					}

					if !opts.Force && targetMetaDir != "" {
						if _, err := os.Stat(dstPath); err == nil {
							report.Items = append(report.Items, Item{
								Kind:   KindMetaPrompt,
								Name:   name,
								Path:   dstPath,
								Status: StatusSkipped,
							})
							continue
						} else if !errors.Is(err, os.ErrNotExist) {
							return Report{}, err
						}
					}

					raw, err := os.ReadFile(srcPath)
					if err != nil {
						return Report{}, err
					}
					res := MigrateContent(name, raw, validate)
					if res.Status == StatusMigrated {
						if !opts.DryRun && targetMetaDir != "" {
							if err := writeFileAtomic(dstPath, res.Content, 0o644); err != nil {
								return Report{}, err
							}
						}
						report.Items = append(report.Items, Item{
							Kind:   KindMetaPrompt,
							Name:   name,
							Path:   dstPath,
							Status: StatusMigrated,
						})
					} else {
						report.Items = append(report.Items, Item{
							Kind:        KindMetaPrompt,
							Name:        name,
							Path:        srcPath,
							Status:      StatusNeedsAgent,
							Original:    string(raw),
							Diagnostics: res.Diagnostics,
						})
					}
				}

				if !opts.DryRun && targetMetaDir != "" {
					if err := writeFileAtomic(markerPath, []byte("v2\n"), 0o644); err != nil {
						return Report{}, err
					}
				}
			} else {
				// Marker exists and !Force: never write files, but report any legacy
				// template that lacks a valid migrated counterpart in targetMetaDir.
				for _, fname := range mdFiles {
					name := strings.TrimSuffix(fname, ".md")
					srcPath := filepath.Join(legacyTemplatesDir, fname)
					dstPath := filepath.Join(targetMetaDir, fname)

					var dstErr error
					existing, err := os.ReadFile(dstPath)
					if err == nil {
						dstErr = validate(name, existing)
						if dstErr == nil {
							continue
						}
					} else if !errors.Is(err, os.ErrNotExist) {
						return Report{}, err
					}

					raw, err := os.ReadFile(srcPath)
					if err != nil {
						return Report{}, err
					}
					res := MigrateContent(name, raw, validate)
					diags := res.Diagnostics
					if len(diags) == 0 {
						if dstErr != nil {
							diags = []string{dstErr.Error()}
						} else {
							diags = []string{"legacy template has no migrated counterpart in meta-prompts directory"}
						}
					}
					report.Items = append(report.Items, Item{
						Kind:        KindMetaPrompt,
						Name:        name,
						Path:        srcPath,
						Status:      StatusNeedsAgent,
						Original:    string(raw),
						Diagnostics: diags,
					})
				}
			}
		}
	}

	if pluginsDir != "" {
		pluginItems, err := scanLegacyPlugins(pluginsDir)
		if err != nil {
			return Report{}, err
		}
		report.Items = append(report.Items, pluginItems...)
	}

	return report, nil
}

func scanLegacyPlugins(pluginsDir string) ([]Item, error) {
	entries, err := os.ReadDir(pluginsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Name())
	}
	slices.Sort(names)

	var items []Item
	for _, dirName := range names {
		manifestPath := filepath.Join(pluginsDir, dirName, "plugin.toml")
		f, err := os.Open(manifestPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			// Non-directory entries (e.g. README.md in pluginsDir) yield ENOTDIR.
			var pathErr *os.PathError
			if errors.As(err, &pathErr) {
				if info, statErr := os.Stat(filepath.Join(pluginsDir, dirName)); statErr == nil && !info.IsDir() {
					continue
				}
			}
			return nil, err
		}
		raw, readErr := io.ReadAll(io.LimitReader(f, maxManifestBytes+1))
		_ = f.Close()
		if readErr != nil {
			return nil, readErr
		}
		if len(raw) > maxManifestBytes {
			continue
		}

		var meta struct {
			ID  string `toml:"id"`
			API int    `toml:"api"`
		}
		if err := toml.Unmarshal(raw, &meta); err != nil {
			continue
		}
		if meta.API != 1 {
			continue
		}
		pluginName := strings.TrimSpace(meta.ID)
		if pluginName == "" {
			pluginName = dirName
		}
		items = append(items, Item{
			Kind:        KindPlugin,
			Name:        pluginName,
			Path:        manifestPath,
			Status:      StatusNeedsAgent,
			Original:    string(raw),
			Diagnostics: []string{"plugin uses legacy api = 1; upgrade to Plugin API v2 (api = 2, mako:plugin@2.0.0)"},
		})
	}
	return items, nil
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".migrate-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

// --- Front matter splitting and rewriting ---

func splitFrontMatter(s string) (frontStart, frontEnd, bodyStart int, hasFront, unclosed bool) {
	if !strings.HasPrefix(s, "---\n") {
		return 0, 0, 0, false, false
	}
	rest := s[len("---\n"):]
	switch {
	case strings.HasPrefix(rest, "---\n"):
		return 4, 4, 8, true, false
	case rest == "---":
		return 4, 4, 7, true, false
	}
	if i := strings.Index(rest, "\n---\n"); i >= 0 {
		return 4, 4 + i + 1, 4 + i + 5, true, false
	}
	if strings.HasSuffix(rest, "\n---") {
		return 4, len(s) - 3, len(s), true, false
	}
	return 0, 0, 0, false, true
}

var (
	frontChoiceLineRe = regexp.MustCompile(`^([ \t]*(?:-[ \t]+)?type[ \t]*:[ \t]*)(?:choice|"choice"|'choice')([ \t]*(?:#.*)?)$`)
	blockScalarValRe  = regexp.MustCompile(`^[|>][+-]?[1-9]?[+-]?(?:[ \t]+#.*)?$`)
	frontArgNameRe    = regexp.MustCompile(`^[ \t]*(?:-[ \t]+)?name[ \t]*:[ \t]*(?:"([^"\n]+)"|'([^'\n]+)'|([^\s#]+))`)
)

func rewriteFrontMatter(front string) string {
	if front == "" {
		return front
	}
	lines := strings.SplitAfter(front, "\n")
	inArgs := false
	blockScalarIndent := -1

	var b strings.Builder
	b.Grow(len(front))

	for _, rawLine := range lines {
		line, nl := strings.CutSuffix(rawLine, "\n")
		indent := leadingIndent(line)
		trimmed := strings.TrimSpace(line)

		if blockScalarIndent >= 0 {
			if trimmed == "" || indent > blockScalarIndent {
				b.WriteString(rawLine)
				continue
			}
			blockScalarIndent = -1
		}

		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			b.WriteString(rawLine)
			continue
		}

		if indent == 0 {
			if isTopLevelArgsLine(trimmed) {
				inArgs = true
				colon := strings.IndexByte(line, ':')
				rewritten := line[:colon+1] + rewriteFlowChoice(line[colon+1:])
				b.WriteString(rewritten)
				if nl {
					b.WriteByte('\n')
				}
				continue
			}
			if !strings.HasPrefix(trimmed, "-") {
				inArgs = false
				if startsBlockScalar(trimmed) {
					blockScalarIndent = 0
				}
				b.WriteString(rawLine)
				continue
			}
		}

		if !inArgs {
			if startsBlockScalar(trimmed) {
				blockScalarIndent = indent
			}
			b.WriteString(rawLine)
			continue
		}

		if startsBlockScalar(trimmed) {
			blockScalarIndent = indent
			b.WriteString(rawLine)
			continue
		}

		if m := frontChoiceLineRe.FindStringSubmatch(line); m != nil {
			b.WriteString(m[1])
			b.WriteString("select")
			b.WriteString(m[2])
			if nl {
				b.WriteByte('\n')
			}
			continue
		}

		if strings.ContainsRune(line, '{') {
			b.WriteString(rewriteFlowChoice(line))
			if nl {
				b.WriteByte('\n')
			}
			continue
		}

		b.WriteString(rawLine)
	}
	return b.String()
}

func leadingIndent(line string) int {
	n := 0
	for n < len(line) && (line[n] == ' ' || line[n] == '\t') {
		n++
	}
	return n
}

func isTopLevelArgsLine(trimmed string) bool {
	if !strings.HasPrefix(trimmed, "args:") {
		return false
	}
	if len(trimmed) == len("args:") {
		return true
	}
	c := trimmed[len("args:")]
	return c == ' ' || c == '\t' || c == '#'
}

func startsBlockScalar(trimmed string) bool {
	// Find first ':' outside single/double quotes that is followed by whitespace or EOL.
	var quote byte
	colon := -1
	for i := 0; i < len(trimmed); i++ {
		c := trimmed[i]
		if quote != 0 {
			if c == '\\' && quote == '"' {
				i++
			} else if c == quote {
				quote = 0
			}
			continue
		}
		if c == '"' || c == '\'' {
			quote = c
			continue
		}
		if c == '#' && (i == 0 || trimmed[i-1] == ' ' || trimmed[i-1] == '\t') {
			break
		}
		if c == ':' && (i+1 == len(trimmed) || trimmed[i+1] == ' ' || trimmed[i+1] == '\t') {
			colon = i
			break
		}
	}
	if colon < 0 {
		return false
	}
	val := strings.TrimSpace(trimmed[colon+1:])
	return blockScalarValRe.MatchString(val)
}

// rewriteFlowChoice replaces `type: choice` / `type: "choice"` / `type: 'choice'`
// inside YAML flow mappings `{ ... }` while ignoring quotes and `#` comments.
func rewriteFlowChoice(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	var flowStack []byte
	var quote byte
	expectKey := false

	inMapping := func() bool {
		return len(flowStack) > 0 && flowStack[len(flowStack)-1] == '{'
	}

	for i := 0; i < len(s); {
		c := s[i]
		if quote != 0 {
			b.WriteByte(c)
			if c == '\\' && quote == '"' && i+1 < len(s) {
				i++
				b.WriteByte(s[i])
			} else if c == quote {
				quote = 0
			}
			i++
			continue
		}
		if c == '#' && (i == 0 || s[i-1] == ' ' || s[i-1] == '\t') {
			b.WriteString(s[i:])
			break
		}
		if c == '"' || c == '\'' {
			quote = c
			expectKey = false
			b.WriteByte(c)
			i++
			continue
		}
		if c == '{' || c == '[' {
			flowStack = append(flowStack, c)
			expectKey = c == '{'
			b.WriteByte(c)
			i++
			continue
		}
		if c == '}' || c == ']' {
			if len(flowStack) > 0 {
				flowStack = flowStack[:len(flowStack)-1]
			}
			expectKey = false
			b.WriteByte(c)
			i++
			continue
		}
		if c == ',' && inMapping() {
			expectKey = true
			b.WriteByte(c)
			i++
			continue
		}
		if c == ' ' || c == '\t' {
			b.WriteByte(c)
			i++
			continue
		}

		if inMapping() && expectKey && strings.HasPrefix(s[i:], "type") {
			j := i + len("type")
			for j < len(s) && (s[j] == ' ' || s[j] == '\t') {
				j++
			}
			if j < len(s) && s[j] == ':' {
				k := j + 1
				for k < len(s) && (s[k] == ' ' || s[k] == '\t') {
					k++
				}
				valEnd := -1
				switch {
				case strings.HasPrefix(s[k:], `"choice"`):
					valEnd = k + len(`"choice"`)
				case strings.HasPrefix(s[k:], `'choice'`):
					valEnd = k + len(`'choice'`)
				case strings.HasPrefix(s[k:], "choice"):
					valEnd = k + len("choice")
				}
				if valEnd > 0 {
					after := valEnd
					for after < len(s) && (s[after] == ' ' || s[after] == '\t') {
						after++
					}
					if after < len(s) && (s[after] == ',' || s[after] == '}') {
						b.WriteString(s[i:k])
						b.WriteString("select")
						expectKey = false
						i = valEnd
						continue
					}
				}
			}
		}

		expectKey = false
		b.WriteByte(c)
		i++
	}
	return b.String()
}

func extractArgNames(name, norm string, hasFront bool, frontStart, frontEnd int) map[string]bool {
	out := map[string]bool{}
	if mp, err := spec.ParseMetadata(name, []byte(norm)); err == nil && mp != nil {
		for _, a := range mp.Args {
			if a.Name != "" {
				out[a.Name] = true
			}
		}
		return out
	}
	if !hasFront {
		return out
	}
	// Best-effort fallback when front matter has another error (e.g. invalid default).
	inArgs := false
	for _, rawLine := range strings.Split(norm[frontStart:frontEnd], "\n") {
		indent := leadingIndent(rawLine)
		trimmed := strings.TrimSpace(rawLine)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if indent == 0 {
			if isTopLevelArgsLine(trimmed) {
				inArgs = true
				continue
			}
			if !strings.HasPrefix(trimmed, "-") {
				inArgs = false
				continue
			}
		}
		if !inArgs {
			continue
		}
		if m := frontArgNameRe.FindStringSubmatch(rawLine); m != nil {
			argName := m[1] + m[2] + m[3]
			if argName != "" {
				out[argName] = true
			}
		}
	}
	return out
}

// --- Body region extraction and token-aware rewrites ---

type regionKind int

const (
	regionExpr regionKind = iota
	regionScript
	regionRunScript
)

type codeRegion struct {
	start     int
	end       int
	kind      regionKind
	tmplDepth int
	tokens    []jsToken
}

type textEdit struct {
	start int
	end   int
	repl  string
}

type globalCandidate struct {
	name         string
	firstReg     int
	firstTok     int
	reassigned   bool
	disqualified bool
}

func rewriteBody(body string, argNames map[string]bool) string {
	regions, tmplDeclared := collectCodeRegions(body)
	if len(regions) == 0 {
		return body
	}

	for i := range regions {
		regions[i].tokens = lexJS(body[regions[i].start:regions[i].end])
	}

	forbidden := buildForbiddenNames(argNames, tmplDeclared, regions)
	candidates := analyzeGlobalThis(regions, forbidden)

	var edits []textEdit
	for rIdx, r := range regions {
		toks := r.tokens
		for i := 0; i < len(toks); i++ {
			t := toks[i]

			// 1. mako.prompt( -> mako.ask(
			if t.kind == tokIdent && t.text == "mako" &&
				(i == 0 || (toks[i-1].text != "." && toks[i-1].text != "?.")) &&
				i+3 < len(toks) &&
				toks[i+1].kind == tokPunct && toks[i+1].text == "." &&
				toks[i+2].kind == tokIdent && toks[i+2].text == "prompt" &&
				toks[i+3].kind == tokPunct && toks[i+3].text == "(" {
				edits = append(edits, textEdit{
					start: r.start + toks[i+2].start,
					end:   r.start + toks[i+2].end,
					repl:  "ask",
				})
				continue
			}

			// 2. .allowTemplate -> .allowMetaPrompt (skip if globalThis.allowTemplate is being rewritten)
			if t.kind == tokIdent && t.text == "allowTemplate" &&
				i > 0 && toks[i-1].kind == tokPunct && (toks[i-1].text == "." || toks[i-1].text == "?.") {
				isGlobalCand := i >= 2 && toks[i-2].kind == tokIdent && toks[i-2].text == "globalThis" &&
					(i == 2 || (toks[i-3].text != "." && toks[i-3].text != "?.")) &&
					candidates["allowTemplate"] != nil && !candidates["allowTemplate"].disqualified
				if !isGlobalCand {
					edits = append(edits, textEdit{
						start: r.start + t.start,
						end:   r.start + t.end,
						repl:  "allowMetaPrompt",
					})
				}
				continue
			}

			// 3. Unambiguous globalThis.<id> rewrites
			if t.kind == tokIdent && t.text == "globalThis" &&
				(i == 0 || (toks[i-1].text != "." && toks[i-1].text != "?.")) &&
				i+2 < len(toks) &&
				toks[i+1].kind == tokPunct && toks[i+1].text == "." &&
				toks[i+2].kind == tokIdent {
				cand := candidates[toks[i+2].text]
				if cand != nil && !cand.disqualified {
					repl := cand.name
					if rIdx == cand.firstReg && i == cand.firstTok {
						if cand.reassigned {
							repl = "let " + cand.name
						} else {
							repl = "const " + cand.name
						}
					}
					edits = append(edits, textEdit{
						start: r.start + t.start,
						end:   r.start + toks[i+2].end,
						repl:  repl,
					})
				}
			}
		}
	}

	if len(edits) == 0 {
		return body
	}
	return applyEdits(body, edits)
}

func applyEdits(src string, edits []textEdit) string {
	slices.SortFunc(edits, func(a, b textEdit) int {
		if a.start != b.start {
			return a.start - b.start
		}
		return a.end - b.end
	})
	var b strings.Builder
	b.Grow(len(src))
	pos := 0
	for _, e := range edits {
		if e.start < pos || e.end < e.start || e.end > len(src) {
			continue
		}
		b.WriteString(src[pos:e.start])
		b.WriteString(e.repl)
		pos = e.end
	}
	b.WriteString(src[pos:])
	return b.String()
}

type depthEvent struct {
	pos   int
	delta int
}

var (
	snippetHeadRe = regexp.MustCompile(`^([A-Za-z_$][\w$]*)\s*\(`)
	jsIdentRe     = regexp.MustCompile(`^[A-Za-z_$][\w$]*$`)
)

func collectCodeRegions(body string) ([]codeRegion, map[string]bool) {
	tags := spec.Tags(body)
	holes := spec.Placeholders(body)
	scripts := spec.Scripts(body)

	var events []depthEvent
	for _, t := range tags {
		switch t.Kind {
		case spec.TagIf, spec.TagEach, spec.TagMatch, spec.TagSnippet:
			events = append(events, depthEvent{pos: t.End, delta: 1})
		case spec.TagEnd:
			if t.Block != spec.TagRaw {
				events = append(events, depthEvent{pos: t.Start, delta: -1})
			}
		}
	}
	slices.SortFunc(events, func(a, b depthEvent) int { return a.pos - b.pos })

	depthAt := func(pos int) int {
		d := 0
		for _, ev := range events {
			if ev.pos > pos {
				break
			}
			d += ev.delta
			if d < 0 {
				d = 0
			}
		}
		return d
	}

	var regions []codeRegion
	tmplDeclared := map[string]bool{}

	for _, sc := range scripts {
		nl := strings.IndexByte(body[sc.Start:sc.End], '\n')
		if nl < 0 {
			continue
		}
		codeStart := sc.Start + nl + 1
		codeEnd := codeStart + len(sc.Code)
		if codeEnd > sc.End || body[codeStart:codeEnd] != sc.Code {
			continue
		}
		kind := regionScript
		if sc.Run {
			kind = regionRunScript
		}
		regions = append(regions, codeRegion{
			start:     codeStart,
			end:       codeEnd,
			kind:      kind,
			tmplDepth: depthAt(sc.Start),
		})
	}

	for _, h := range holes {
		if h.Start+2 < h.End-2 {
			regions = append(regions, codeRegion{
				start:     h.Start + 2,
				end:       h.End - 2,
				kind:      regionExpr,
				tmplDepth: depthAt(h.Start),
			})
		}
	}

	for _, t := range tags {
		if t.Start+1 >= t.End-1 {
			continue
		}
		d := depthAt(t.Start)
		switch t.Kind {
		case spec.TagIf, spec.TagMatch, spec.TagRender:
			if s, e, ok := tagArgSpan(body, t.Start, t.End); ok {
				regions = append(regions, codeRegion{start: s, end: e, kind: regionExpr, tmplDepth: d})
			}
		case spec.TagElseIf:
			if s, e, ok := elseIfArgSpan(body, t.Start, t.End); ok {
				regions = append(regions, codeRegion{start: s, end: e, kind: regionExpr, tmplDepth: d})
			}
		case spec.TagEach:
			if s, e, ok := tagArgSpan(body, t.Start, t.End); ok {
				if at := lastTopLevel(body[s:e], " as "); at > 0 {
					regions = append(regions, codeRegion{start: s, end: s + at, kind: regionExpr, tmplDepth: d})
				}
			}
		case spec.TagConst:
			if s, e, ok := tagArgSpan(body, t.Start, t.End); ok {
				regions = append(regions, codeRegion{start: s, end: e, kind: regionExpr, tmplDepth: d})
				if d == 0 {
					lhs := body[s:e]
					if eq := firstTopLevelAssign(lhs); eq >= 0 {
						lhs = lhs[:eq]
					}
					for _, id := range bindingIdents(lexJS(lhs)) {
						tmplDeclared[id] = true
					}
				}
			}
		case spec.TagUse:
			if s, e, ok := tagArgSpan(body, t.Start, t.End); ok {
				for _, span := range useArgValueSpans(body[s:e], s) {
					regions = append(regions, codeRegion{start: span[0], end: span[1], kind: regionExpr, tmplDepth: d})
				}
			}
		case spec.TagSnippet:
			if d == 0 {
				if m := snippetHeadRe.FindStringSubmatch(t.Arg); m != nil {
					tmplDeclared[m[1]] = true
				}
			}
		}
	}

	slices.SortFunc(regions, func(a, b codeRegion) int {
		if a.start != b.start {
			return a.start - b.start
		}
		return a.end - b.end
	})
	return regions, tmplDeclared
}

func tagArgSpan(body string, start, end int) (int, int, bool) {
	// body[start:end] is "{#<kw> <arg>}" or "{@<kw> <arg>}"
	i := start + 2 // skip "{#" or "{@"
	for i < end-1 && isASCIILetter(body[i]) {
		i++
	}
	for i < end-1 && (body[i] == ' ' || body[i] == '\t') {
		i++
	}
	if i >= end-1 {
		return 0, 0, false
	}
	return i, end - 1, true
}

func elseIfArgSpan(body string, start, end int) (int, int, bool) {
	// body[start:end] is "{:else if <cond>}"
	i := start + 2 // skip "{:"
	if !strings.HasPrefix(body[i:end-1], "else") {
		return 0, 0, false
	}
	i += len("else")
	for i < end-1 && (body[i] == ' ' || body[i] == '\t') {
		i++
	}
	if !strings.HasPrefix(body[i:end-1], "if") {
		return 0, 0, false
	}
	i += len("if")
	for i < end-1 && (body[i] == ' ' || body[i] == '\t') {
		i++
	}
	if i >= end-1 {
		return 0, 0, false
	}
	return i, end - 1, true
}

func useArgValueSpans(arg string, base int) [][2]int {
	i := 0
	// Skip leading whitespace and target meta-prompt name.
	for i < len(arg) && (arg[i] == ' ' || arg[i] == '\t') {
		i++
	}
	for i < len(arg) && arg[i] != ' ' && arg[i] != '\t' {
		i++
	}

	var spans [][2]int
	for i < len(arg) {
		for i < len(arg) && (arg[i] == ' ' || arg[i] == '\t') {
			i++
		}
		if i >= len(arg) {
			break
		}
		keyStart := i
		for i < len(arg) && arg[i] != '=' && arg[i] != ' ' && arg[i] != '\t' {
			i++
		}
		if i == keyStart || i >= len(arg) || arg[i] != '=' {
			for i < len(arg) && arg[i] != ' ' && arg[i] != '\t' {
				i++
			}
			continue
		}
		i++ // skip '='
		valStart := i
		depth := 0
		var quote byte
		var tmplBraces []int
		for i < len(arg) {
			c := arg[i]
			if quote != 0 {
				if c == '\\' && i+1 < len(arg) {
					i += 2
					continue
				}
				if quote == '`' && c == '$' && i+1 < len(arg) && arg[i+1] == '{' {
					quote = 0
					tmplBraces = append(tmplBraces, 0)
					depth++
					i += 2
					continue
				}
				if c == quote {
					quote = 0
				}
				i++
				continue
			}
			switch c {
			case '"', '\'', '`':
				quote = c
			case '(', '[', '{':
				if c == '{' && len(tmplBraces) > 0 {
					tmplBraces[len(tmplBraces)-1]++
				}
				depth++
			case ')', ']', '}':
				if c == '}' && len(tmplBraces) > 0 {
					if tmplBraces[len(tmplBraces)-1] == 0 {
						tmplBraces = tmplBraces[:len(tmplBraces)-1]
						if depth > 0 {
							depth--
						}
						quote = '`'
						i++
						continue
					}
					tmplBraces[len(tmplBraces)-1]--
				}
				if depth > 0 {
					depth--
				}
			case ' ', '\t':
				if depth == 0 {
					goto doneVal
				}
			}
			i++
		}
	doneVal:
		if i > valStart {
			spans = append(spans, [2]int{base + valStart, base + i})
		}
	}
	return spans
}

func lastTopLevel(s, sep string) int {
	last := -1
	for i := 0; i+len(sep) <= len(s); i++ {
		if s[i:i+len(sep)] == sep && isTopLevelPos(s, i) {
			last = i
		}
	}
	return last
}

func firstTopLevelAssign(s string) int {
	for i := 0; i < len(s); i++ {
		if s[i] != '=' || !isTopLevelPos(s, i) {
			continue
		}
		if i+1 < len(s) && (s[i+1] == '=' || s[i+1] == '>') {
			continue
		}
		if i > 0 && strings.IndexByte("=!<>", s[i-1]) >= 0 {
			continue
		}
		return i
	}
	return -1
}

func isTopLevelPos(s string, pos int) bool {
	depth := 0
	var quote byte
	for j := 0; j < pos; j++ {
		c := s[j]
		switch {
		case quote != 0:
			if c == '\\' {
				j++
			} else if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'' || c == '`':
			quote = c
		case c == '(' || c == '[' || c == '{':
			depth++
		case c == ')' || c == ']' || c == '}':
			depth--
		}
	}
	return depth == 0 && quote == 0
}

// --- Forbidden names and globalThis analysis ---

var jsReserved = func() map[string]bool {
	m := map[string]bool{}
	words := "break case catch class const continue debugger default delete do else enum export extends false finally for function if import in instanceof new null return super switch this throw true try typeof var void while with yield let static implements interface package private protected public await async arguments eval undefined NaN Infinity globalThis args vars mako __o __where __e __s __num __list __val __raw __join __a __i __v __n"
	for w := range strings.FieldsSeq(words) {
		m[w] = true
	}
	return m
}()

func buildForbiddenNames(argNames, tmplDeclared map[string]bool, regions []codeRegion) map[string]bool {
	out := make(map[string]bool, len(jsReserved)+len(spec.Builtins)+len(argNames)+len(tmplDeclared))
	for k := range jsReserved {
		out[k] = true
	}
	for _, b := range spec.Builtins {
		out[b] = true
	}
	for k := range argNames {
		out[k] = true
	}
	for k := range tmplDeclared {
		out[k] = true
	}
	for _, r := range regions {
		if r.kind != regionRunScript {
			continue
		}
		for _, name := range topLevelDeclaredNames(r.tokens, r.tmplDepth == 0) {
			out[name] = true
		}
	}
	return out
}

// topLevelDeclaredNames collects top-level const/let/var/function/class names
// declared in a run script (plus hoisted var names at function depth 0).
func topLevelDeclaredNames(toks []jsToken, includeLexical bool) []string {
	var out []string
	parenDepth, bracketDepth, braceDepth := 0, 0, 0
	var braceIsFunc []bool
	inFunc := func() bool { return slices.Contains(braceIsFunc, true) }

	for i := 0; i < len(toks); i++ {
		t := toks[i]
		if t.kind == tokPunct {
			switch t.text {
			case "(":
				parenDepth++
			case ")":
				if parenDepth > 0 {
					parenDepth--
				}
			case "[":
				bracketDepth++
			case "]":
				if bracketDepth > 0 {
					bracketDepth--
				}
			case "{", "${":
				braceIsFunc = append(braceIsFunc, t.text == "{" && isFunctionBodyBrace(toks, i))
				braceDepth++
			case "}":
				if braceDepth > 0 {
					braceDepth--
				}
				if len(braceIsFunc) > 0 {
					braceIsFunc = braceIsFunc[:len(braceIsFunc)-1]
				}
			}
			continue
		}

		if t.kind != tokIdent {
			continue
		}
		if i > 0 && (toks[i-1].text == "." || toks[i-1].text == "?.") {
			continue
		}

		atTop := parenDepth == 0 && bracketDepth == 0 && braceDepth == 0
		switch t.text {
		case "const", "let":
			if includeLexical && atTop {
				out = append(out, collectVarDeclNames(toks, i+1)...)
			}
		case "var":
			if !inFunc() && bracketDepth == 0 {
				out = append(out, collectVarDeclNames(toks, i+1)...)
			}
		case "function":
			if includeLexical && atTop {
				j := i + 1
				if j < len(toks) && toks[j].kind == tokPunct && toks[j].text == "*" {
					j++
				}
				if j < len(toks) && toks[j].kind == tokIdent {
					out = append(out, toks[j].text)
				}
			}
		case "class":
			if includeLexical && atTop && i+1 < len(toks) && toks[i+1].kind == tokIdent {
				out = append(out, toks[i+1].text)
			}
		}
	}
	return out
}

func isFunctionBodyBrace(toks []jsToken, braceIdx int) bool {
	if braceIdx == 0 {
		return false
	}
	prev := toks[braceIdx-1]
	if prev.kind == tokPunct && prev.text == "=>" {
		return true
	}
	if prev.kind != tokPunct || prev.text != ")" {
		return false
	}
	// Walk back to matching '('.
	depth := 0
	openIdx := -1
	for k := braceIdx - 1; k >= 0; k-- {
		if toks[k].kind == tokPunct {
			if toks[k].text == ")" {
				depth++
			} else if toks[k].text == "(" {
				depth--
				if depth == 0 {
					openIdx = k
					break
				}
			}
		}
	}
	if openIdx <= 0 {
		return false
	}
	head := toks[openIdx-1]
	if head.kind != tokIdent {
		return false
	}
	switch head.text {
	case "if", "for", "while", "switch", "catch", "with":
		return false
	default:
		return true
	}
}

// collectVarDeclNames extracts bound identifiers from a const/let/var
// declarator list starting at startIdx, skipping initializer expressions.
func collectVarDeclNames(toks []jsToken, startIdx int) []string {
	var out []string
	i := startIdx
	for i < len(toks) {
		// Read one binding pattern (identifier, {...}, or [...])
		patStart := i
		depth := 0
		for i < len(toks) {
			t := toks[i]
			if t.kind == tokPunct {
				switch t.text {
				case "(", "[", "{", "${":
					depth++
				case ")":
					if depth == 0 {
						goto patDone
					}
					depth--
				case "]", "}":
					if depth > 0 {
						depth--
					}
				case "=", ",", ";", ":":
					if depth == 0 {
						goto patDone
					}
				}
			} else if depth == 0 {
				if t.kind == tokIdent && (t.text == "in" || t.text == "of") {
					goto patDone
				}
				if i > patStart && t.newlineBefore {
					goto patDone
				}
			}
			i++
		}
	patDone:
		out = append(out, bindingIdents(toks[patStart:i])...)

		// Skip optional TypeScript type annotation `: Type`
		if i < len(toks) && toks[i].kind == tokPunct && toks[i].text == ":" {
			i++
			depth = 0
			for i < len(toks) {
				t := toks[i]
				if t.kind == tokPunct {
					switch t.text {
					case "(", "[", "{", "${", "<":
						depth++
					case ")", "]", "}", ">":
						if depth > 0 {
							depth--
						}
					case "=", ",", ";":
						if depth == 0 {
							goto typeDone
						}
					}
				} else if depth == 0 && t.newlineBefore {
					goto typeDone
				}
				i++
			}
		}
	typeDone:

		// Skip optional initializer `= expr`
		if i < len(toks) && toks[i].kind == tokPunct && toks[i].text == "=" {
			i++
			depth = 0
			for i < len(toks) {
				t := toks[i]
				if t.kind == tokPunct {
					switch t.text {
					case "(", "[", "{", "${":
						depth++
					case ")", "]", "}":
						if depth > 0 {
							depth--
						}
					case ",", ";":
						if depth == 0 {
							goto initDone
						}
					}
				}
				if depth == 0 && i > 0 && t.newlineBefore && !continuesExpr(toks[i-1], t) {
					goto initDone
				}
				i++
			}
		}
	initDone:

		if i < len(toks) && toks[i].kind == tokPunct && toks[i].text == "," {
			i++
			continue
		}
		break
	}
	return out
}

func bindingIdents(toks []jsToken) []string {
	var out []string
	defaultDepth := 0
	inDefault := false
	for i := 0; i < len(toks); i++ {
		t := toks[i]
		if inDefault {
			if t.kind == tokPunct {
				switch t.text {
				case "(", "[", "{", "${":
					defaultDepth++
				case ")", "]", "}":
					if defaultDepth == 0 {
						inDefault = false
					} else {
						defaultDepth--
					}
				case ",":
					if defaultDepth == 0 {
						inDefault = false
					}
				}
			}
			continue
		}
		if t.kind == tokPunct && t.text == "=" {
			inDefault = true
			defaultDepth = 0
			continue
		}
		if t.kind != tokIdent {
			continue
		}
		// Skip object destructuring property keys (`{ prop: local }`).
		if i+1 < len(toks) && toks[i+1].kind == tokPunct && toks[i+1].text == ":" {
			continue
		}
		if !jsReserved[t.text] {
			out = append(out, t.text)
		}
	}
	return out
}

func analyzeGlobalThis(regions []codeRegion, forbidden map[string]bool) map[string]*globalCandidate {
	candidates := map[string]*globalCandidate{}

	for rIdx, r := range regions {
		toks := r.tokens
		parenDepth, bracketDepth, braceDepth := 0, 0, 0
		var parenIsControl []bool
		lastParenWasControl := false

		for i := 0; i < len(toks); i++ {
			t := toks[i]

			if t.kind == tokIdent && t.text == "globalThis" &&
				(i == 0 || (toks[i-1].text != "." && toks[i-1].text != "?.")) &&
				i+2 < len(toks) &&
				toks[i+1].kind == tokPunct && toks[i+1].text == "." &&
				toks[i+2].kind == tokIdent {

				id := toks[i+2].text
				cand, exists := candidates[id]

				isDelete := i > 0 && toks[i-1].kind == tokIdent && toks[i-1].text == "delete"
				if !exists {
					cand = &globalCandidate{name: id, firstReg: rIdx, firstTok: i}
					candidates[id] = cand
					atTop := parenDepth == 0 && bracketDepth == 0 && braceDepth == 0
					qualifies := !isDelete &&
						r.kind == regionRunScript &&
						r.tmplDepth == 0 &&
						atTop &&
						!forbidden[id] &&
						jsIdentRe.MatchString(id) &&
						isStatementStart(toks, i, lastParenWasControl) &&
						i+3 < len(toks) && toks[i+3].kind == tokPunct && toks[i+3].text == "=" &&
						i+4 < len(toks) &&
						assignRHSClean(toks, i+3, id)
					if !qualifies {
						cand.disqualified = true
					}
				} else if !cand.disqualified {
					if isDelete {
						cand.disqualified = true
					} else if isReassignedTarget(toks, i, i+2) {
						cand.reassigned = true
					}
				}
			}

			// Update depth state after inspecting token i.
			lastParenWasControl = false
			if t.kind == tokPunct {
				switch t.text {
				case "(":
					parenIsControl = append(parenIsControl, isControlParen(toks, i))
					parenDepth++
				case ")":
					if parenDepth > 0 {
						parenDepth--
					}
					if len(parenIsControl) > 0 {
						lastParenWasControl = parenIsControl[len(parenIsControl)-1]
						parenIsControl = parenIsControl[:len(parenIsControl)-1]
					}
				case "[":
					bracketDepth++
				case "]":
					if bracketDepth > 0 {
						bracketDepth--
					}
				case "{", "${":
					braceDepth++
				case "}":
					if braceDepth > 0 {
						braceDepth--
					}
				}
			}
		}
	}

	// Second pass: if any non-disqualified candidate is reassigned as a bare
	// identifier anywhere in scripts/expressions (e.g. `count += 1` or `count++`),
	// promote its declaration from `const` to `let`.
	hasActive := false
	for _, c := range candidates {
		if !c.disqualified && !c.reassigned {
			hasActive = true
			break
		}
	}
	if hasActive {
		for _, r := range regions {
			toks := r.tokens
			for i, t := range toks {
				if t.kind != tokIdent {
					continue
				}
				cand := candidates[t.text]
				if cand == nil || cand.disqualified || cand.reassigned {
					continue
				}
				if i > 0 && toks[i-1].kind == tokPunct && (toks[i-1].text == "." || toks[i-1].text == "?.") {
					continue
				}
				if isReassignedTarget(toks, i, i) {
					cand.reassigned = true
				}
			}
		}
	}

	return candidates
}

func isControlParen(toks []jsToken, openIdx int) bool {
	if openIdx == 0 {
		return false
	}
	prev := toks[openIdx-1]
	if prev.kind != tokIdent {
		return false
	}
	switch prev.text {
	case "if", "for", "while", "with":
		return true
	case "await":
		// `for await (...)`
		return openIdx >= 2 && toks[openIdx-2].kind == tokIdent && toks[openIdx-2].text == "for"
	default:
		return false
	}
}

var nonStmtStartKeywords = map[string]bool{
	"else": true, "do": true, "return": true, "throw": true, "yield": true,
	"await": true, "typeof": true, "void": true, "delete": true, "new": true,
	"in": true, "of": true, "instanceof": true, "case": true, "const": true,
	"let": true, "var": true, "export": true, "import": true, "extends": true,
	"default": true,
}

func isStatementStart(toks []jsToken, i int, lastParenWasControl bool) bool {
	if i == 0 {
		return true
	}
	prev := toks[i-1]
	switch prev.kind {
	case tokPunct:
		switch prev.text {
		case ";", "}":
			return true
		case ")":
			if lastParenWasControl {
				return false
			}
			return toks[i].newlineBefore
		case "]", "++", "--":
			return toks[i].newlineBefore
		default:
			return false
		}
	case tokLiteral:
		return toks[i].newlineBefore
	case tokIdent:
		if !toks[i].newlineBefore {
			return false
		}
		return !nonStmtStartKeywords[prev.text]
	default:
		return false
	}
}

// assignRHSClean reports whether the RHS of `globalThis.<id> = <expr>` has no
// top-level comma expression and does not self-reference `globalThis.<id>` or
// bare `<id>` (which would trigger a TDZ ReferenceError after rewriting to
// `const`/`let <id> = ...`).
func assignRHSClean(toks []jsToken, eqIdx int, id string) bool {
	depth := 0
	for k := eqIdx + 1; k < len(toks); k++ {
		t := toks[k]
		if depth == 0 {
			if t.kind == tokPunct && t.text == ";" {
				return true
			}
			if t.kind == tokPunct && t.text == "," {
				return false
			}
			if k > eqIdx+1 && t.newlineBefore && !continuesExpr(toks[k-1], t) {
				return true
			}
		}
		if t.kind == tokIdent && t.text == "globalThis" &&
			(k == 0 || (toks[k-1].text != "." && toks[k-1].text != "?.")) &&
			k+2 < len(toks) && toks[k+1].kind == tokPunct && toks[k+1].text == "." &&
			toks[k+2].kind == tokIdent && toks[k+2].text == id {
			return false
		}
		if t.kind == tokIdent && t.text == id &&
			(k == 0 || (toks[k-1].text != "." && toks[k-1].text != "?.")) &&
			!(k+1 < len(toks) && toks[k+1].kind == tokPunct && toks[k+1].text == ":") {
			return false
		}
		if t.kind == tokPunct {
			switch t.text {
			case "(", "[", "{", "${":
				depth++
			case ")", "]", "}":
				if depth > 0 {
					depth--
				}
			}
		}
	}
	return true
}

func continuesExpr(prev, curr jsToken) bool {
	if prev.kind == tokPunct {
		switch prev.text {
		case ";", ")", "]", "}", "++", "--":
		default:
			return true
		}
	}
	if prev.kind == tokIdent && nonStmtStartKeywords[prev.text] {
		return true
	}
	if curr.kind == tokPunct {
		switch curr.text {
		case ".", "?.", "+", "-", "*", "/", "%", "**", "&&", "||", "??", "?", ":", "(", "[", "=", "==", "===", "!=", "!==", "<", ">", "<=", ">=", "&", "|", "^", "<<", ">>", ">>>", ",":
			return true
		}
	}
	if curr.kind == tokIdent && (curr.text == "in" || curr.text == "instanceof") {
		return true
	}
	return false
}

func isAssignOp(s string) bool {
	switch s {
	case "=", "+=", "-=", "*=", "/=", "%=", "**=", "<<=", ">>=", ">>>=", "&=", "^=", "|=", "&&=", "||=", "??=":
		return true
	default:
		return false
	}
}

func isReassignedTarget(toks []jsToken, startIdx, endIdx int) bool {
	if startIdx > 0 && toks[startIdx-1].kind == tokPunct && (toks[startIdx-1].text == "++" || toks[startIdx-1].text == "--") {
		return true
	}
	if endIdx+1 < len(toks) && toks[endIdx+1].kind == tokPunct {
		next := toks[endIdx+1].text
		if isAssignOp(next) || next == "++" || next == "--" {
			return true
		}
	}
	return isInDestructuringAssign(toks, startIdx, endIdx)
}

func isInDestructuringAssign(toks []jsToken, startIdx, endIdx int) bool {
	// Walk backward to find an unclosed '[' or '{' enclosing startIdx.
	depth := 0
	openIdx := -1
	for k := startIdx - 1; k >= 0; k-- {
		if toks[k].kind != tokPunct {
			continue
		}
		switch toks[k].text {
		case "]", "}", ")":
			depth++
		case "[", "{", "(", "${":
			if depth == 0 {
				if toks[k].text == "[" || toks[k].text == "{" {
					openIdx = k
				}
				goto foundOpen
			}
			depth--
		}
	}
foundOpen:
	if openIdx < 0 {
		return false
	}
	// Walk forward from openIdx to its matching closing bracket/brace.
	depth = 0
	for k := openIdx; k < len(toks); k++ {
		if toks[k].kind != tokPunct {
			continue
		}
		switch toks[k].text {
		case "[", "{", "(", "${":
			depth++
		case "]", "}", ")":
			depth--
			if depth == 0 {
				if k < endIdx {
					return false
				}
				next := k + 1
				if next < len(toks) && toks[next].kind == tokPunct && toks[next].text == ")" {
					next++
				}
				return next < len(toks) && toks[next].kind == tokPunct && toks[next].text == "="
			}
		}
	}
	return false
}

// --- Pure Go JavaScript lexer ---

type jsTokKind int

const (
	tokIdent jsTokKind = iota
	tokPunct
	tokLiteral
)

type jsToken struct {
	kind          jsTokKind
	start, end    int
	text          string
	newlineBefore bool
}

func lexJS(src string) []jsToken {
	var tokens []jsToken
	var tmplBraces []int
	newline := false

	for i := 0; i < len(src); {
		c := src[i]
		switch c {
		case ' ', '\t', '\r', '\v', '\f':
			i++
			continue
		case '\n':
			newline = true
			i++
			continue
		}

		// Line comment `//...`
		if c == '/' && i+1 < len(src) && src[i+1] == '/' {
			i += 2
			for i < len(src) && src[i] != '\n' {
				i++
			}
			continue
		}

		// Block comment `/*...*/`
		if c == '/' && i+1 < len(src) && src[i+1] == '*' {
			i += 2
			for i < len(src) {
				if src[i] == '\n' {
					newline = true
				}
				if src[i] == '*' && i+1 < len(src) && src[i+1] == '/' {
					i += 2
					break
				}
				i++
			}
			continue
		}

		// String literal `'...'` or `"..."`
		if c == '\'' || c == '"' {
			start := i
			quote := c
			i++
			for i < len(src) {
				if src[i] == '\\' {
					if i+1 < len(src) && src[i+1] == '\n' {
						newline = true
					}
					i += 2
					if i > len(src) {
						i = len(src)
					}
					continue
				}
				if src[i] == quote {
					i++
					break
				}
				if src[i] == '\n' {
					break
				}
				i++
			}
			tokens = append(tokens, jsToken{kind: tokLiteral, start: start, end: i, text: src[start:i], newlineBefore: newline})
			newline = false
			continue
		}

		// Template literal `` `...` ``
		if c == '`' {
			start := i
			i++
			openedExpr := false
			for i < len(src) {
				if src[i] == '\\' {
					i += 2
					if i > len(src) {
						i = len(src)
					}
					continue
				}
				if src[i] == '`' {
					i++
					break
				}
				if src[i] == '$' && i+1 < len(src) && src[i+1] == '{' {
					openedExpr = true
					break
				}
				i++
			}
			tokens = append(tokens, jsToken{kind: tokLiteral, start: start, end: i, text: src[start:i], newlineBefore: newline})
			newline = false
			if openedExpr {
				tokens = append(tokens, jsToken{kind: tokPunct, start: i, end: i + 2, text: "${"})
				tmplBraces = append(tmplBraces, 0)
				i += 2
			}
			continue
		}

		// Template expression brace tracking
		if c == '{' && len(tmplBraces) > 0 {
			tmplBraces[len(tmplBraces)-1]++
			tokens = append(tokens, jsToken{kind: tokPunct, start: i, end: i + 1, text: "{", newlineBefore: newline})
			newline = false
			i++
			continue
		}
		if c == '}' && len(tmplBraces) > 0 {
			if tmplBraces[len(tmplBraces)-1] == 0 {
				tmplBraces = tmplBraces[:len(tmplBraces)-1]
				tokens = append(tokens, jsToken{kind: tokPunct, start: i, end: i + 1, text: "}", newlineBefore: newline})
				newline = false
				i++
				// Scan continuation of the enclosing template literal.
				contStart := i
				openedExpr := false
				for i < len(src) {
					if src[i] == '\\' {
						i += 2
						if i > len(src) {
							i = len(src)
						}
						continue
					}
					if src[i] == '`' {
						i++
						break
					}
					if src[i] == '$' && i+1 < len(src) && src[i+1] == '{' {
						openedExpr = true
						break
					}
					i++
				}
				tokens = append(tokens, jsToken{kind: tokLiteral, start: contStart, end: i, text: src[contStart:i]})
				if openedExpr {
					tokens = append(tokens, jsToken{kind: tokPunct, start: i, end: i + 2, text: "${"})
					tmplBraces = append(tmplBraces, 0)
					i += 2
				}
				continue
			}
			tmplBraces[len(tmplBraces)-1]--
			tokens = append(tokens, jsToken{kind: tokPunct, start: i, end: i + 1, text: "}", newlineBefore: newline})
			newline = false
			i++
			continue
		}

		// Regex literal vs division `/`
		if c == '/' && canStartRegex(tokens) {
			if end, ok := scanRegexLiteral(src, i); ok {
				tokens = append(tokens, jsToken{kind: tokLiteral, start: i, end: end, text: src[i:end], newlineBefore: newline})
				newline = false
				i = end
				continue
			}
		}

		// Numeric literal
		if isASCIIDigit(c) || (c == '.' && i+1 < len(src) && isASCIIDigit(src[i+1])) {
			start := i
			i++
			for i < len(src) {
				ch := src[i]
				if isASCIIDigit(ch) || isASCIILetter(ch) || ch == '_' || ch == '.' {
					if (ch == 'e' || ch == 'E') && i+1 < len(src) && (src[i+1] == '+' || src[i+1] == '-') {
						i += 2
						continue
					}
					i++
					continue
				}
				break
			}
			tokens = append(tokens, jsToken{kind: tokLiteral, start: start, end: i, text: src[start:i], newlineBefore: newline})
			newline = false
			continue
		}

		// Identifier or keyword
		if isJSIdentStart(c) {
			start := i
			i++
			for i < len(src) && isJSIdentPart(src[i]) {
				i++
			}
			tokens = append(tokens, jsToken{kind: tokIdent, start: start, end: i, text: src[start:i], newlineBefore: newline})
			newline = false
			continue
		}

		// Punctuator / operator (longest match)
		start := i
		plen := matchPunctLen(src[i:])
		i += plen
		tokens = append(tokens, jsToken{kind: tokPunct, start: start, end: i, text: src[start:i], newlineBefore: newline})
		newline = false
	}
	return tokens
}

var regexAfterKeywords = map[string]bool{
	"return": true, "throw": true, "case": true, "delete": true, "void": true,
	"typeof": true, "in": true, "instanceof": true, "new": true, "of": true,
	"yield": true, "await": true, "do": true, "else": true,
}

func canStartRegex(tokens []jsToken) bool {
	if len(tokens) == 0 {
		return true
	}
	prev := tokens[len(tokens)-1]
	switch prev.kind {
	case tokPunct:
		return prev.text != ")" && prev.text != "]" && prev.text != "++" && prev.text != "--"
	case tokIdent:
		return regexAfterKeywords[prev.text]
	default:
		return false
	}
}

func scanRegexLiteral(src string, start int) (int, bool) {
	i := start + 1
	inClass := false
	for i < len(src) {
		c := src[i]
		if c == '\n' || c == '\r' {
			return 0, false
		}
		if c == '\\' {
			if i+1 >= len(src) || src[i+1] == '\n' || src[i+1] == '\r' {
				return 0, false
			}
			i += 2
			continue
		}
		if c == '[' {
			inClass = true
		} else if c == ']' {
			inClass = false
		} else if c == '/' && !inClass {
			i++
			for i < len(src) && isASCIILetter(src[i]) {
				i++
			}
			return i, true
		}
		i++
	}
	return 0, false
}

func matchPunctLen(s string) int {
	if len(s) >= 4 && s[:4] == ">>>=" {
		return 4
	}
	if len(s) >= 3 {
		switch s[:3] {
		case "===", "!==", ">>>", "<<=", ">>=", "**=", "&&=", "||=", "??=", "...":
			return 3
		}
	}
	if len(s) >= 2 {
		switch s[:2] {
		case "==", "!=", "<=", ">=", "=>", "++", "--", "<<", ">>", "**", "&&", "||", "??", "?.", "+=", "-=", "*=", "/=", "%=", "&=", "^=", "|=":
			return 2
		}
	}
	return 1
}

func isASCIILetter(c byte) bool { return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') }
func isASCIIDigit(c byte) bool  { return c >= '0' && c <= '9' }
func isJSIdentStart(c byte) bool {
	return isASCIILetter(c) || c == '_' || c == '$'
}
func isJSIdentPart(c byte) bool {
	return isJSIdentStart(c) || isASCIIDigit(c)
}
