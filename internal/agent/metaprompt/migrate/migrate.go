// Package migrate implements deterministic, lossless migration from legacy v1
// prompt templates to Meta Prompts v2 and detects legacy api = 1 plugins in
// pure Go (without QuickJS or Wasmtime).
package migrate

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/BurntSushi/toml"
	"go.yaml.in/yaml/v3"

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
//
// When nil, MigrateContent and MigrateUserDir perform static-only validation
// via spec.ParseStatic (front matter, tags, static scope, and JS delimiter
// checks, without QuickJS). Callers requiring full JavaScript syntax
// verification should pass metaprompt.Validate.
type ValidateFunc func(name string, content []byte) error

// Options controls directory migration behavior.
type Options struct {
	DryRun bool
	Force  bool
	// Validate checks migrated v2 content. When nil, MigrateUserDir performs
	// static-only validation via spec.ParseStatic; pass metaprompt.Validate
	// when full QuickJS syntax verification is required.
	Validate ValidateFunc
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
//
// When validate is nil, MigrateContent performs static-only validation via
// spec.ParseStatic. Callers requiring full JavaScript syntax verification
// should pass metaprompt.Validate.
//
// Any residual v1 construct that cannot be safely rewritten with strict
// semantic preservation (such as shadowed/ambiguous globalThis access,
// unprovable .allowTemplate access, or shadowed/aliased mako.prompt) is left
// untouched and reported with StatusNeedsAgent and concrete diagnostics.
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

	var residualDiags []string
	if !unclosedFront {
		argNames := extractArgNames(outNorm, hasFront, frontStart, frontEnd)
		body := outNorm[bodyStart:]
		rewrittenBody := rewriteBody(body, argNames)
		if rewrittenBody != body {
			outNorm = outNorm[:bodyStart] + rewrittenBody
		}
		residualDiags = detectResidualV1(rewrittenBody)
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

	var diags []string
	diags = append(diags, residualDiags...)
	if err := validate(name, out); err != nil {
		diags = append(diags, err.Error())
	}
	if len(diags) > 0 {
		return ContentResult{
			Content:     out,
			Changed:     changed,
			Status:      StatusNeedsAgent,
			Diagnostics: diags,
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
//
// When opts.Validate is nil, static-only validation via spec.ParseStatic is
// used; callers requiring full JavaScript syntax verification should set
// opts.Validate to metaprompt.Validate.
//
// MigrateUserDir refuses to run if legacyTemplatesDir and targetMetaDir refer
// to the same directory (including via symlinks), even when opts.Force is true.
func MigrateUserDir(legacyTemplatesDir, targetMetaDir, pluginsDir string, opts Options) (Report, error) {
	validate := opts.Validate
	if validate == nil {
		validate = defaultValidate
	}

	if legacyTemplatesDir != "" && targetMetaDir != "" {
		same, err := sameDirectory(legacyTemplatesDir, targetMetaDir)
		if err != nil {
			return Report{}, err
		}
		if same {
			return Report{}, fmt.Errorf("legacy templates directory %q and target meta-prompts directory %q refer to the same directory", legacyTemplatesDir, targetMetaDir)
		}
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

					if !spec.ValidName(name) {
						raw, err := os.ReadFile(srcPath)
						if err != nil {
							return Report{}, err
						}
						report.Items = append(report.Items, Item{
							Kind:        KindMetaPrompt,
							Name:        name,
							Path:        srcPath,
							Status:      StatusNeedsAgent,
							Original:    string(raw),
							Diagnostics: []string{invalidFilenameDiagnostic(fname)},
						})
						continue
					}

					dstPath := srcPath
					if targetMetaDir != "" {
						dstPath = filepath.Join(targetMetaDir, fname)
					}

					if !opts.Force && targetMetaDir != "" {
						item, exists, err := checkExistingTarget(name, srcPath, dstPath, validate)
						if err != nil {
							return Report{}, err
						}
						if exists {
							report.Items = append(report.Items, item)
							continue
						}
					}

					raw, err := os.ReadFile(srcPath)
					if err != nil {
						return Report{}, err
					}
					res := MigrateContent(name, raw, validate)
					if res.Status == StatusMigrated {
						if !opts.DryRun && targetMetaDir != "" {
							if opts.Force {
								if err := writeFileAtomic(dstPath, res.Content, 0o600); err != nil {
									return Report{}, err
								}
							} else {
								err := writeFileAtomicExclusive(dstPath, res.Content, 0o600)
								if errors.Is(err, os.ErrExist) {
									item, exists, cerr := checkExistingTarget(name, srcPath, dstPath, validate)
									if cerr != nil {
										return Report{}, cerr
									}
									if exists {
										report.Items = append(report.Items, item)
										continue
									}
								}
								if err != nil {
									return Report{}, err
								}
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
					if err := writeFileAtomic(markerPath, []byte("v2\n"), 0o600); err != nil {
						return Report{}, err
					}
				}
			} else {
				// Marker exists and !Force: never write files, but report any legacy
				// template with an invalid filename or lacking a valid migrated
				// counterpart in targetMetaDir.
				for _, fname := range mdFiles {
					name := strings.TrimSuffix(fname, ".md")
					srcPath := filepath.Join(legacyTemplatesDir, fname)

					if !spec.ValidName(name) {
						raw, err := os.ReadFile(srcPath)
						if err != nil {
							return Report{}, err
						}
						report.Items = append(report.Items, Item{
							Kind:        KindMetaPrompt,
							Name:        name,
							Path:        srcPath,
							Status:      StatusNeedsAgent,
							Original:    string(raw),
							Diagnostics: []string{invalidFilenameDiagnostic(fname)},
						})
						continue
					}

					dstPath := filepath.Join(targetMetaDir, fname)
					item, exists, err := checkExistingTarget(name, srcPath, dstPath, validate)
					if err != nil {
						return Report{}, err
					}
					if exists {
						if item.Status == StatusSkipped {
							continue
						}
						report.Items = append(report.Items, item)
						continue
					}

					raw, err := os.ReadFile(srcPath)
					if err != nil {
						return Report{}, err
					}
					res := MigrateContent(name, raw, validate)
					diags := res.Diagnostics
					if len(diags) == 0 {
						diags = []string{"legacy template has no migrated counterpart in meta-prompts directory"}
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

func invalidFilenameDiagnostic(fname string) string {
	return fmt.Sprintf("legacy template filename %q is not a valid v2 meta-prompt name (must match ^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$); rename before migrating", fname)
}

func checkExistingTarget(name, srcPath, dstPath string, validate ValidateFunc) (Item, bool, error) {
	existing, err := os.ReadFile(dstPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Item{}, false, nil
		}
		return Item{}, false, err
	}
	if dstErr := validate(name, existing); dstErr != nil {
		raw, readErr := os.ReadFile(srcPath)
		if readErr != nil {
			return Item{}, false, readErr
		}
		return Item{
			Kind:        KindMetaPrompt,
			Name:        name,
			Path:        dstPath,
			Status:      StatusNeedsAgent,
			Original:    string(raw),
			Diagnostics: []string{fmt.Sprintf("existing migrated file is invalid: %v", dstErr)},
		}, true, nil
	}
	return Item{
		Kind:   KindMetaPrompt,
		Name:   name,
		Path:   dstPath,
		Status: StatusSkipped,
	}, true, nil
}

func sameDirectory(dirA, dirB string) (bool, error) {
	canonA, err := canonicalPath(dirA)
	if err != nil {
		return false, err
	}
	canonB, err := canonicalPath(dirB)
	if err != nil {
		return false, err
	}
	if infoA, errA := os.Stat(canonA); errA == nil {
		if infoB, errB := os.Stat(canonB); errB == nil && os.SameFile(infoA, infoB) {
			return true, nil
		}
	}
	if canonA == canonB {
		return true, nil
	}
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		return strings.EqualFold(canonA, canonB), nil
	}
	return false, nil
}

func canonicalPath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	abs = filepath.Clean(abs)

	const maxSymlinkHops = 40
	for range maxSymlinkHops {
		if resolved, err := filepath.EvalSymlinks(abs); err == nil {
			return filepath.Clean(resolved), nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		// If abs itself is a dangling symlink, resolve its link target and retry.
		if info, lerr := os.Lstat(abs); lerr == nil && info.Mode()&os.ModeSymlink != 0 {
			target, rerr := os.Readlink(abs)
			if rerr != nil {
				return "", rerr
			}
			if !filepath.IsAbs(target) {
				target = filepath.Join(filepath.Dir(abs), target)
			}
			abs = filepath.Clean(target)
			continue
		}
		// Walk up to the nearest existing ancestor and resolve symlinks there.
		cur := abs
		var tail []string
		for {
			parent := filepath.Dir(cur)
			if parent == cur {
				return abs, nil
			}
			tail = append(tail, filepath.Base(cur))
			cur = parent
			if resolved, rerr := filepath.EvalSymlinks(cur); rerr == nil {
				parts := make([]string, 0, len(tail)+1)
				parts = append(parts, resolved)
				for i := len(tail) - 1; i >= 0; i-- {
					parts = append(parts, tail[i])
				}
				return filepath.Clean(filepath.Join(parts...)), nil
			} else if !errors.Is(rerr, os.ErrNotExist) {
				return "", rerr
			}
		}
	}
	return abs, nil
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

// writeFileAtomicExclusive writes data to path without ever clobbering an
// existing file. It stages data in a temp file and atomically links it into
// place via os.Link; on filesystems that do not support hard links it falls
// back to O_CREATE|O_EXCL. Returns os.ErrExist if path already exists.
func writeFileAtomicExclusive(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".migrate-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() {
		_ = os.Remove(tmpName)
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
	if err := os.Link(tmpName, path); err == nil {
		return nil
	} else if errors.Is(err, os.ErrExist) {
		return err
	}

	// Fallback for filesystems without hard-link support.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return err
	}
	return nil
}

// --- Front matter splitting and YAML AST rewriting ---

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

// rewriteFrontMatter parses YAML front matter into a yaml.Node AST and splices
// ONLY exact args[*].type scalar nodes whose decoded value is "choice" to
// `select`, preserving all other scalars, comments, blank lines, and
// indentation byte-for-byte.
func rewriteFrontMatter(front string) string {
	if front == "" {
		return front
	}
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(front), &doc); err != nil {
		return front
	}
	argsSeq := findArgsSequence(&doc)
	if argsSeq == nil {
		return front
	}

	lineStarts := computeLineStarts(front)
	var edits []textEdit

	for _, item := range argsSeq.Content {
		if item.Kind != yaml.MappingNode {
			continue
		}
		for k := 0; k+1 < len(item.Content); k += 2 {
			keyNode, valNode := item.Content[k], item.Content[k+1]
			if keyNode.Kind != yaml.ScalarNode || keyNode.Value != "type" {
				continue
			}
			if valNode.Kind != yaml.ScalarNode || valNode.Value != "choice" {
				continue
			}
			start, ok := lineColToByteOffset(front, lineStarts, valNode.Line, valNode.Column)
			if !ok {
				continue
			}
			end, ok := matchChoiceScalarSpan(front, start, valNode.Style)
			if !ok {
				continue
			}
			edits = append(edits, textEdit{start: start, end: end, repl: "select"})
		}
	}

	if len(edits) == 0 {
		return front
	}
	return applyEdits(front, edits)
}

func findArgsSequence(doc *yaml.Node) *yaml.Node {
	if doc == nil || doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return nil
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return nil
	}
	for k := 0; k+1 < len(root.Content); k += 2 {
		keyNode, valNode := root.Content[k], root.Content[k+1]
		if keyNode.Kind == yaml.ScalarNode && keyNode.Value == "args" && valNode.Kind == yaml.SequenceNode {
			return valNode
		}
	}
	return nil
}

func computeLineStarts(s string) []int {
	starts := []int{0}
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			starts = append(starts, i+1)
		} else if s[i] == '\r' {
			if i+1 < len(s) && s[i+1] == '\n' {
				i++
			}
			starts = append(starts, i+1)
		}
	}
	return starts
}

// lineColToByteOffset converts a 1-based (line, column) from yaml.v3 (where
// column counts UTF-8 runes) into a byte offset in s.
func lineColToByteOffset(s string, lineStarts []int, line, col int) (int, bool) {
	if line < 1 || col < 1 || line > len(lineStarts) {
		return 0, false
	}
	pos := lineStarts[line-1]
	lineEnd := len(s)
	if line < len(lineStarts) {
		lineEnd = lineStarts[line]
	}
	for r := 1; r < col; r++ {
		if pos >= lineEnd || s[pos] == '\n' || s[pos] == '\r' {
			return 0, false
		}
		_, sz := utf8.DecodeRuneInString(s[pos:lineEnd])
		if sz == 0 {
			return 0, false
		}
		pos += sz
	}
	if pos > lineEnd {
		return 0, false
	}
	return pos, true
}

func matchChoiceScalarSpan(s string, start int, style yaml.Style) (int, bool) {
	if start < 0 || start >= len(s) {
		return 0, false
	}
	switch style {
	case yaml.DoubleQuotedStyle:
		if strings.HasPrefix(s[start:], `"choice"`) {
			return start + len(`"choice"`), true
		}
		return 0, false
	case yaml.SingleQuotedStyle:
		if strings.HasPrefix(s[start:], `'choice'`) {
			return start + len(`'choice'`), true
		}
		return 0, false
	case 0: // plain scalar
		if !strings.HasPrefix(s[start:], "choice") {
			return 0, false
		}
		end := start + len("choice")
		if end == len(s) {
			return end, true
		}
		switch s[end] {
		case ' ', '\t', '\n', '\r', ',', '}', ']':
			return end, true
		default:
			return 0, false
		}
	default:
		return 0, false
	}
}

var malformedArgNameRe = regexp.MustCompile(`^[ \t]*(?:-[ \t]+)?name[ \t]*:[ \t]*(?:"([^"\n]+)"|'([^'\n]+)'|([^\s#]+))`)

func extractArgNames(norm string, hasFront bool, frontStart, frontEnd int) map[string]bool {
	out := map[string]bool{}
	if !hasFront {
		return out
	}
	front := norm[frontStart:frontEnd]
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(front), &doc); err == nil {
		if argsSeq := findArgsSequence(&doc); argsSeq != nil {
			for _, item := range argsSeq.Content {
				if item.Kind == yaml.AliasNode && item.Alias != nil {
					item = item.Alias
				}
				if item.Kind != yaml.MappingNode {
					continue
				}
				for k := 0; k+1 < len(item.Content); k += 2 {
					keyNode, valNode := item.Content[k], item.Content[k+1]
					if valNode.Kind == yaml.AliasNode && valNode.Alias != nil {
						valNode = valNode.Alias
					}
					if keyNode.Kind == yaml.ScalarNode && keyNode.Value == "name" &&
						valNode.Kind == yaml.ScalarNode && valNode.Value != "" {
						out[valNode.Value] = true
					}
				}
			}
		}
		return out
	}

	// Best-effort fallback only when YAML front matter is syntactically malformed.
	for rawLine := range strings.SplitSeq(front, "\n") {
		if m := malformedArgNameRe.FindStringSubmatch(rawLine); m != nil {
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
	tokens    []spec.JSToken
	braces    []spec.BraceKind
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
		regions[i].tokens = spec.LexJS(body[regions[i].start:regions[i].end])
		regions[i].braces = classifyRegionBraces(regions[i].kind, regions[i].tokens)
	}

	userBound := collectAllUserBoundNames(argNames, tmplDeclared, regions)
	forbidden := buildForbiddenNames(userBound)
	candidates := analyzeGlobalThis(regions, forbidden)
	makoShadowed := userBound["mako"]

	var edits []textEdit
	for rIdx, r := range regions {
		toks := r.tokens
		safeAllowTemplate := findSafeAllowTemplateIndices(toks, r.braces, makoShadowed)

		for i := 0; i < len(toks); i++ {
			t := toks[i]

			// 1. mako.prompt( -> mako.ask( (only when mako is unshadowed)
			if !makoShadowed &&
				t.Kind == spec.JSTokIdent && t.Text == "mako" &&
				!isMemberProp(toks, i) &&
				i+3 < len(toks) &&
				toks[i+1].Kind == spec.JSTokPunct && toks[i+1].Text == "." &&
				toks[i+2].Kind == spec.JSTokIdent && toks[i+2].Text == "prompt" &&
				toks[i+3].Kind == spec.JSTokPunct && toks[i+3].Text == "(" {
				edits = append(edits, textEdit{
					start: r.start + toks[i+2].Start,
					end:   r.start + toks[i+2].End,
					repl:  "ask",
				})
				continue
			}

			// 2. .allowTemplate -> .allowMetaPrompt ONLY when provably chained on mako.agents(...)
			if safeAllowTemplate[i] {
				edits = append(edits, textEdit{
					start: r.start + t.Start,
					end:   r.start + t.End,
					repl:  "allowMetaPrompt",
				})
				continue
			}

			// 3. Unambiguous globalThis.<id> rewrites
			if t.Kind == spec.JSTokIdent && t.Text == "globalThis" &&
				!isMemberProp(toks, i) &&
				i+2 < len(toks) &&
				toks[i+1].Kind == spec.JSTokPunct && toks[i+1].Text == "." &&
				toks[i+2].Kind == spec.JSTokIdent {
				cand := candidates[toks[i+2].Text]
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
						start: r.start + t.Start,
						end:   r.start + toks[i+2].End,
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

// detectResidualV1 re-scans all code regions of the rewritten body and reports
// human-readable diagnostics for any remaining v1 construct that could not be
// safely upgraded automatically.
func detectResidualV1(body string) []string {
	regions, _ := collectCodeRegions(body)
	if len(regions) == 0 {
		return nil
	}

	seen := map[string]bool{}
	var diags []string
	addDiag := func(msg string) {
		if !seen[msg] {
			seen[msg] = true
			diags = append(diags, msg)
		}
	}

	for _, r := range regions {
		toks := spec.LexJS(body[r.start:r.end])
		for i, t := range toks {
			// Residual globalThis.<id>, globalThis?.<id>, globalThis[...], globalThis?.[...].
			if t.Kind == spec.JSTokIdent && t.Text == "globalThis" && !isMemberProp(toks, i) {
				if i+2 < len(toks) && isDotPunct(toks[i+1]) && toks[i+2].Kind == spec.JSTokIdent {
					addDiag(fmt.Sprintf("residual globalThis.%s reference could not be safely rewritten to a lexical binding; migrate manually", toks[i+2].Text))
					continue
				}
				if i+1 < len(toks) && toks[i+1].Kind == spec.JSTokPunct && toks[i+1].Text == "[" {
					addDiag("residual dynamic globalThis[...] access cannot be automatically migrated to v2 lexical bindings")
					continue
				}
				if i+2 < len(toks) && toks[i+1].Kind == spec.JSTokPunct && toks[i+1].Text == "?." &&
					toks[i+2].Kind == spec.JSTokPunct && toks[i+2].Text == "[" {
					addDiag("residual dynamic globalThis?.[... ] access cannot be automatically migrated to v2 lexical bindings")
					continue
				}
			}

			// Residual mako.prompt or mako?.prompt (shadowed, aliased, or optional-chained).
			if t.Kind == spec.JSTokIdent && t.Text == "mako" && !isMemberProp(toks, i) &&
				i+2 < len(toks) && isDotPunct(toks[i+1]) &&
				toks[i+2].Kind == spec.JSTokIdent && toks[i+2].Text == "prompt" {
				addDiag("residual mako.prompt reference could not be automatically rewritten to mako.ask (may be shadowed, aliased, or optional-chained); migrate manually")
				continue
			}

			// Residual .allowTemplate / ?.allowTemplate not provably chained on mako.agents(...).
			if t.Kind == spec.JSTokIdent && t.Text == "allowTemplate" &&
				i > 0 && isDotPunct(toks[i-1]) {
				addDiag("residual .allowTemplate property access could not be proven to come from mako.agents(); review and upgrade to .allowMetaPrompt if it accesses Mako agent catalog entries")
			}
		}
	}
	return diags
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

var snippetRe = regexp.MustCompile(`^([A-Za-z_$][\w$]*)\s*\((.*)\)\s*$`)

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
				argStr := body[s:e]
				if at := lastTopLevel(argStr, " as "); at > 0 {
					regions = append(regions, codeRegion{start: s, end: s + at, kind: regionExpr, tmplDepth: d})
					rest := strings.TrimSpace(argStr[at+4:])
					// Strip optional trailing key expression `(key)`.
					if k := strings.LastIndexByte(rest, '('); k > 0 && strings.HasSuffix(rest, ")") && isTopLevelPos(rest, k) {
						rest = strings.TrimSpace(rest[:k])
					}
					itemPat, indexPat := rest, ""
					if c := lastTopLevel(rest, ","); c >= 0 {
						itemPat = strings.TrimSpace(rest[:c])
						indexPat = strings.TrimSpace(rest[c+1:])
					}
					for _, id := range spec.ExtractBindingIdents(spec.LexJS(itemPat)) {
						tmplDeclared[id] = true
					}
					if indexPat != "" {
						for _, id := range spec.ExtractBindingIdents(spec.LexJS(indexPat)) {
							tmplDeclared[id] = true
						}
					}
				}
			}
		case spec.TagConst:
			if s, e, ok := tagArgSpan(body, t.Start, t.End); ok {
				regions = append(regions, codeRegion{start: s, end: e, kind: regionExpr, tmplDepth: d})
				lhs := body[s:e]
				if eq := firstTopLevelAssign(lhs); eq >= 0 {
					lhs = lhs[:eq]
				}
				for _, id := range spec.ExtractBindingIdents(spec.LexJS(lhs)) {
					tmplDeclared[id] = true
				}
			}
		case spec.TagUse:
			if s, e, ok := tagArgSpan(body, t.Start, t.End); ok {
				for _, span := range useArgValueSpans(body[s:e], s) {
					regions = append(regions, codeRegion{start: span[0], end: span[1], kind: regionExpr, tmplDepth: d})
				}
			}
		case spec.TagSnippet:
			if m := snippetRe.FindStringSubmatch(t.Arg); m != nil {
				tmplDeclared[m[1]] = true
				for _, id := range spec.ExtractBindingIdents(spec.LexJS(m[2])) {
					tmplDeclared[id] = true
				}
			}
			// Include `(params)` as an expression region so default-value
			// expressions (e.g. `a = globalThis.x` or `a = mako.prompt(...)`)
			// are analyzed with parenDepth > 0.
			if s, e, ok := tagArgSpan(body, t.Start, t.End); ok {
				if openP := strings.IndexByte(body[s:e], '('); openP >= 0 {
					if closeP := strings.LastIndexByte(body[s:e], ')'); closeP > openP {
						regions = append(regions, codeRegion{start: s + openP, end: s + closeP + 1, kind: regionExpr, tmplDepth: d})
					}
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

// --- Complete binding analysis, forbidden names, and globalThis analysis ---

var compilerInternals = map[string]bool{
	"globalThis":  true,
	"__o":         true,
	"__where":     true,
	"__prevWhere": true,
	"__e":         true,
	"__s":         true,
	"__join":      true,
	"__num":       true,
	"__list":      true,
	"__val":       true,
	"__raw":       true,
	"__a":         true,
	"__i":         true,
	"__v":         true,
	"__n":         true,
	"__tagged":    true,
	"__tagErr":    true,
}

var nonStmtStartKeywords = map[string]bool{
	"else": true, "do": true, "return": true, "throw": true, "yield": true,
	"await": true, "typeof": true, "void": true, "delete": true, "new": true,
	"in": true, "of": true, "instanceof": true, "case": true, "const": true,
	"let": true, "var": true, "export": true, "import": true, "extends": true,
	"default": true,
}

func isDotPunct(t spec.JSToken) bool {
	return t.Kind == spec.JSTokPunct && (t.Text == "." || t.Text == "?.")
}

func isMemberProp(toks []spec.JSToken, i int) bool {
	if i <= 0 {
		return false
	}
	prev := toks[i-1]
	return isDotPunct(prev) || (prev.Kind == spec.JSTokPunct && prev.Text == "#")
}

// collectAllUserBoundNames gathers EVERY identifier bound anywhere in the
// template: front-matter args, template bindings ({#each}, {#snippet} name and
// params, {@const} at any depth), and JS/TS declarations & parameters at any
// nesting depth across all code regions.
func collectAllUserBoundNames(argNames, tmplDeclared map[string]bool, regions []codeRegion) map[string]bool {
	out := make(map[string]bool, len(argNames)+len(tmplDeclared))
	for k := range argNames {
		out[k] = true
	}
	for k := range tmplDeclared {
		out[k] = true
	}
	for _, r := range regions {
		for _, d := range spec.ExtractJSDecls(r.tokens) {
			out[d.Name] = true
		}
		collectAllBoundNamesInTokens(r.tokens, r.braces, out)
	}
	return out
}

func buildForbiddenNames(userBound map[string]bool) map[string]bool {
	out := make(map[string]bool, len(userBound)+len(spec.Builtins)+len(compilerInternals))
	for k := range userBound {
		out[k] = true
	}
	for _, b := range spec.Builtins {
		out[b] = true
	}
	for k := range compilerInternals {
		out[k] = true
	}
	return out
}

// collectAllBoundNamesInTokens collects every JS/TS binding at any nesting
// depth: const/let/var declarators, function/class/enum names, single-ident
// and parenthesized arrow params, function/method/setter/constructor params,
// and catch params.
func collectAllBoundNamesInTokens(toks []spec.JSToken, braces []spec.BraceKind, out map[string]bool) {
	for i := 0; i < len(toks); i++ {
		t := toks[i]

		if t.Kind == spec.JSTokIdent && !isMemberProp(toks, i) {
			nextIsColon := i+1 < len(toks) && toks[i+1].Kind == spec.JSTokPunct && toks[i+1].Text == ":"

			// Single-parameter arrow: `ident => ...`
			if !spec.IsJSKeyword(t.Text) &&
				i+1 < len(toks) && toks[i+1].Kind == spec.JSTokPunct && toks[i+1].Text == "=>" {
				out[t.Text] = true
				continue
			}

			if !nextIsColon {
				switch t.Text {
				case "const", "let", "var":
					if i+1 < len(toks) && canStartBindingPattern(toks[i+1]) {
						for _, id := range collectDeclaratorIdents(toks, i+1) {
							out[id] = true
						}
					}
				case "function":
					j := i + 1
					if j < len(toks) && toks[j].Kind == spec.JSTokPunct && toks[j].Text == "*" {
						j++
					}
					if j < len(toks) && toks[j].Kind == spec.JSTokIdent && !spec.IsJSKeyword(toks[j].Text) {
						out[toks[j].Text] = true
					}
				case "class":
					if i+1 < len(toks) && toks[i+1].Kind == spec.JSTokIdent &&
						toks[i+1].Text != "extends" && !spec.IsJSKeyword(toks[i+1].Text) {
						out[toks[i+1].Text] = true
					}
				case "enum":
					if i+1 < len(toks) && toks[i+1].Kind == spec.JSTokIdent && !spec.IsJSKeyword(toks[i+1].Text) {
						out[toks[i+1].Text] = true
					}
				}
			}
			continue
		}

		// Parenthesized parameter list: catch (...), (...) => ..., function/method/setter/constructor (...) { ... }
		if t.Kind == spec.JSTokPunct && t.Text == "(" {
			closeParen := matchBalanced(toks, i, "(", ")")
			if closeParen < 0 {
				continue
			}
			if i > 0 && toks[i-1].Kind == spec.JSTokIdent && toks[i-1].Text == "catch" && !isMemberProp(toks, i-1) {
				for _, id := range spec.ExtractBindingIdents(toks[i+1 : closeParen]) {
					out[id] = true
				}
				continue
			}
			if isParamListParen(toks, braces, i, closeParen) {
				for _, id := range spec.ExtractBindingIdents(toks[i+1 : closeParen]) {
					out[id] = true
				}
			}
		}
	}
}

func canStartBindingPattern(t spec.JSToken) bool {
	if t.Kind == spec.JSTokIdent && !spec.IsJSKeyword(t.Text) {
		return true
	}
	return t.Kind == spec.JSTokPunct && (t.Text == "{" || t.Text == "[")
}

// isParamListParen reports whether toks[openParen:closeParen+1] is the
// parameter list of an arrow function, function declaration/expression, or
// object/class method/setter/constructor.
func isParamListParen(toks []spec.JSToken, braces []spec.BraceKind, openParen, closeParen int) bool {
	k := closeParen + 1
	if k >= len(toks) {
		return false
	}
	if toks[k].Kind == spec.JSTokPunct {
		if toks[k].Text == "=>" {
			return true
		}
		if toks[k].Text == "{" && braces[k] == spec.BraceFunction {
			return true
		}
		// Optional TS return type annotation `(...) : ReturnType =>` or `{`
		if toks[k].Text == ":" && !hasUnmatchedTernaryBefore(toks, openParen) {
			depth := 0
			angleDepth := 0
			for j := k + 1; j < len(toks); j++ {
				tj := toks[j]
				if tj.Kind != spec.JSTokPunct {
					continue
				}
				switch tj.Text {
				case "(", "[", "${":
					depth++
				case ")", "]":
					if depth == 0 {
						return false
					}
					depth--
				case "{":
					if depth == 0 && angleDepth == 0 && braces[j] == spec.BraceFunction {
						return true
					}
					depth++
				case "}":
					if depth == 0 {
						return false
					}
					depth--
				case "<":
					if depth == 0 {
						angleDepth++
					}
				case ">":
					if depth == 0 && angleDepth > 0 {
						angleDepth--
					}
				case ">>":
					if depth == 0 && angleDepth > 0 {
						angleDepth = max(0, angleDepth-2)
					}
				case ">>>":
					if depth == 0 && angleDepth > 0 {
						angleDepth = max(0, angleDepth-3)
					}
				case "=>":
					if depth == 0 && angleDepth == 0 {
						return true
					}
				case ";", "=", ",":
					if depth == 0 && angleDepth == 0 {
						return false
					}
				}
			}
		}
	}
	return false
}

func hasUnmatchedTernaryBefore(toks []spec.JSToken, pos int) bool {
	depth := 0
	ternaryDepth := 0
	for k := pos - 1; k >= 0; k-- {
		t := toks[k]
		if t.Kind != spec.JSTokPunct {
			continue
		}
		switch t.Text {
		case ")", "]", "}":
			depth++
		case "(", "[", "{", "${":
			if depth == 0 {
				return false
			}
			depth--
		case ":":
			if depth == 0 {
				ternaryDepth++
			}
		case "?":
			if depth == 0 {
				// Skip TypeScript optional modifier `prop? = 1` / `param? ,` / `prop?;`
				if k+1 < pos && toks[k+1].Kind == spec.JSTokPunct {
					switch toks[k+1].Text {
					case "=", ";", ",", ")":
						continue
					}
				}
				if ternaryDepth == 0 {
					return true
				}
				ternaryDepth--
			}
		case ";", ",":
			if depth == 0 {
				return false
			}
		case "=>":
			if depth == 0 && ternaryDepth == 0 && k+1 < pos && toks[k+1].Kind == spec.JSTokPunct && toks[k+1].Text == "{" {
				return false
			}
		}
	}
	return false
}

// collectDeclaratorIdents extracts bound identifiers from a const/let/var
// declarator list starting at startIdx, skipping type annotations and
// initializer expressions without mutating the caller's scan position.
func collectDeclaratorIdents(toks []spec.JSToken, startIdx int) []string {
	var out []string
	i := startIdx
	for i < len(toks) {
		patStart := i
		depth := 0
		for i < len(toks) {
			t := toks[i]
			if t.Kind == spec.JSTokPunct {
				switch t.Text {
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
					} else {
						goto patDone
					}
				case "=", ",", ";", ":":
					if depth == 0 {
						goto patDone
					}
				}
			} else if depth == 0 {
				if t.Kind == spec.JSTokIdent && (t.Text == "in" || t.Text == "of") {
					goto patDone
				}
				if i > patStart && t.NewlineBefore {
					goto patDone
				}
			}
			i++
		}
	patDone:
		out = append(out, spec.ExtractBindingIdents(toks[patStart:i])...)

		// Skip optional TS type annotation `: Type`.
		if i < len(toks) && toks[i].Kind == spec.JSTokPunct && toks[i].Text == ":" {
			i++
			depth = 0
			angleDepth := 0
			for i < len(toks) {
				t := toks[i]
				if t.Kind == spec.JSTokPunct {
					switch t.Text {
					case "(", "[", "{", "${":
						depth++
					case ")", "]", "}":
						if depth == 0 {
							goto typeDone
						}
						depth--
					case "<":
						if depth == 0 {
							angleDepth++
						}
					case ">":
						if depth == 0 && angleDepth > 0 {
							angleDepth--
						}
					case ">>":
						if depth == 0 && angleDepth > 0 {
							angleDepth = max(0, angleDepth-2)
						}
					case ">>>":
						if depth == 0 && angleDepth > 0 {
							angleDepth = max(0, angleDepth-3)
						}
					case "=", ",", ";":
						if depth == 0 && angleDepth == 0 {
							goto typeDone
						}
					}
				} else if depth == 0 && angleDepth == 0 && t.NewlineBefore && i > 0 && !spec.ContinuesExpr(toks[i-1], t) {
					goto typeDone
				}
				i++
			}
		}
	typeDone:

		// Skip optional initializer `= expr`.
		if i < len(toks) && toks[i].Kind == spec.JSTokPunct && toks[i].Text == "=" {
			i++
			depth = 0
			for i < len(toks) {
				t := toks[i]
				if t.Kind == spec.JSTokPunct {
					switch t.Text {
					case "(", "[", "{", "${":
						depth++
					case ")", "]", "}":
						if depth == 0 {
							goto initDone
						}
						depth--
					case ",", ";":
						if depth == 0 {
							goto initDone
						}
					}
				}
				if depth == 0 && i > 0 && t.NewlineBefore && !spec.ContinuesExpr(toks[i-1], t) {
					goto initDone
				}
				i++
			}
		}
	initDone:

		if i < len(toks) && toks[i].Kind == spec.JSTokPunct && toks[i].Text == "," {
			i++
			continue
		}
		break
	}
	return out
}

func matchBalanced(toks []spec.JSToken, openIdx int, openStr, closeStr string) int {
	depth := 0
	for k := openIdx; k < len(toks); k++ {
		if toks[k].Kind != spec.JSTokPunct {
			continue
		}
		if toks[k].Text == openStr || (openStr == "{" && toks[k].Text == "${") {
			depth++
		} else if toks[k].Text == closeStr {
			depth--
			if depth == 0 {
				return k
			}
		}
	}
	return -1
}

func classifyRegionBraces(kind regionKind, toks []spec.JSToken) []spec.BraceKind {
	if kind != regionExpr || len(toks) == 0 {
		return spec.ClassifyBraces(toks)
	}
	wrapped := make([]spec.JSToken, len(toks)+2)
	wrapped[0] = spec.JSToken{Kind: spec.JSTokPunct, Text: "("}
	copy(wrapped[1:], toks)
	wrapped[len(wrapped)-1] = spec.JSToken{Kind: spec.JSTokPunct, Text: ")"}
	return spec.ClassifyBraces(wrapped)[1 : len(toks)+1]
}

type jsContainerFrame struct {
	openTok        string
	braceKind      spec.BraceKind
	afterColon     bool // inside BraceObject: true after `:`, `=`, or `...` until `,`
	inFieldInit    bool // inside BraceClass: true after `=` until `;` or ASI newline
	afterTypeColon bool // inside BraceClass: true after `:` (when !inFieldInit) until `=`, `;`, ASI newline, or method/static body `}`
	isControlParen bool // for `(`: spec.IsControlParen(toks, i)
}

// jsContainerStack tracks nested `(`, `[`, `{`, and `${` containers in a single
// unified stack so punctuation inside nested parens/brackets (for example
// `{ [a ? b : c]: 1 }` or `{ a: (b ? c : d), x: 2 }`) never perturbs the
// enclosing object literal's `afterColon` state.
type jsContainerStack struct {
	frames              []jsContainerFrame
	lastParenWasControl bool
}

func (s *jsContainerStack) depth() int { return len(s.frames) }

func (s *jsContainerStack) inObjectKeyPos() bool {
	if len(s.frames) == 0 {
		return false
	}
	top := s.frames[len(s.frames)-1]
	return top.openTok == "{" && top.braceKind == spec.BraceObject && !top.afterColon
}

func (s *jsContainerStack) inClassMemberPos() bool {
	if len(s.frames) == 0 {
		return false
	}
	top := s.frames[len(s.frames)-1]
	return top.openTok == "{" && top.braceKind == spec.BraceClass && !top.inFieldInit && !top.afterTypeColon
}

func (s *jsContainerStack) inStatementContext(exprRoot bool) bool {
	if len(s.frames) == 0 {
		return !exprRoot
	}
	top := s.frames[len(s.frames)-1]
	return top.openTok == "{" && (top.braceKind == spec.BraceBlock || top.braceKind == spec.BraceFunction)
}

// isObjectKeyOrLabelColon reports whether `toks[i]` (an identifier immediately
// followed by `:`) is genuinely an object property key, a class field name, or
// a statement-start label — never a ternary consequent (`cond ? x : y`).
func (s *jsContainerStack) isObjectKeyOrLabelColon(toks []spec.JSToken, i int, exprRoot bool) bool {
	if i+1 >= len(toks) || toks[i+1].Kind != spec.JSTokPunct || toks[i+1].Text != ":" {
		return false
	}
	if hasUnmatchedTernaryBefore(toks, i) {
		return false
	}
	if s.inObjectKeyPos() || s.inClassMemberPos() {
		return true
	}
	return s.inStatementContext(exprRoot) &&
		isLabelStart(toks, i, s.lastParenWasControl)
}

func (s *jsContainerStack) isMethodName(toks []spec.JSToken, i int) bool {
	if i+1 >= len(toks) || toks[i+1].Kind != spec.JSTokPunct {
		return false
	}
	next := toks[i+1].Text
	if s.inObjectKeyPos() {
		return next == "("
	}
	if s.inClassMemberPos() {
		return next == "(" || next == "<"
	}
	return false
}

func (s *jsContainerStack) beforeToken(toks []spec.JSToken, i int) {
	if len(s.frames) == 0 {
		return
	}
	t := toks[i]
	top := &s.frames[len(s.frames)-1]
	if top.openTok == "{" && top.braceKind == spec.BraceClass &&
		t.NewlineBefore && (top.inFieldInit || top.afterTypeColon) && i > 0 && !spec.ContinuesExpr(toks[i-1], t) {
		top.inFieldInit = false
		top.afterTypeColon = false
	}
}

func (s *jsContainerStack) step(toks []spec.JSToken, braces []spec.BraceKind, i int) {
	s.beforeToken(toks, i)
	t := toks[i]

	s.lastParenWasControl = false
	if t.Kind != spec.JSTokPunct {
		return
	}
	switch t.Text {
	case "(":
		s.frames = append(s.frames, jsContainerFrame{
			openTok:        "(",
			isControlParen: spec.IsControlParen(toks, i),
		})
	case "[":
		s.frames = append(s.frames, jsContainerFrame{openTok: "["})
	case "${":
		s.frames = append(s.frames, jsContainerFrame{openTok: "${", braceKind: spec.BraceTemplate})
	case "{":
		var bk spec.BraceKind
		if i < len(braces) {
			bk = braces[i]
		}
		s.frames = append(s.frames, jsContainerFrame{openTok: "{", braceKind: bk})
	case ")", "]", "}":
		if len(s.frames) > 0 {
			top := s.frames[len(s.frames)-1]
			matches := (t.Text == ")" && top.openTok == "(") ||
				(t.Text == "]" && top.openTok == "[") ||
				(t.Text == "}" && (top.openTok == "{" || top.openTok == "${"))
			if matches {
				s.frames = s.frames[:len(s.frames)-1]
				if t.Text == ")" {
					s.lastParenWasControl = top.isControlParen
				} else if t.Text == "}" && top.openTok == "{" {
					if len(s.frames) > 0 {
						enc := &s.frames[len(s.frames)-1]
						if enc.openTok == "{" && enc.braceKind == spec.BraceClass && !enc.inFieldInit &&
							(top.braceKind == spec.BraceFunction || top.braceKind == spec.BraceBlock) {
							enc.afterTypeColon = false
						}
					}
				}
			}
		}
	case "...":
		if len(s.frames) > 0 {
			top := &s.frames[len(s.frames)-1]
			if top.openTok == "{" && top.braceKind == spec.BraceObject {
				top.afterColon = true
			}
		}
	case ":":
		if len(s.frames) > 0 {
			top := &s.frames[len(s.frames)-1]
			if top.openTok == "{" && top.braceKind == spec.BraceObject {
				top.afterColon = true
			} else if top.openTok == "{" && top.braceKind == spec.BraceClass && !top.inFieldInit {
				top.afterTypeColon = true
			}
		}
	case ",":
		if len(s.frames) > 0 {
			top := &s.frames[len(s.frames)-1]
			if top.openTok == "{" && top.braceKind == spec.BraceObject {
				top.afterColon = false
			}
		}
	case "=":
		if len(s.frames) > 0 {
			top := &s.frames[len(s.frames)-1]
			if top.openTok == "{" && top.braceKind == spec.BraceObject {
				top.afterColon = true
			} else if top.openTok == "{" && top.braceKind == spec.BraceClass {
				top.inFieldInit = true
				top.afterTypeColon = false
			}
		}
	case ";":
		if len(s.frames) > 0 {
			top := &s.frames[len(s.frames)-1]
			if top.openTok == "{" && top.braceKind == spec.BraceClass {
				top.inFieldInit = false
				top.afterTypeColon = false
			}
		}
	}
}

func isBreakOrContinueLabel(toks []spec.JSToken, i int) bool {
	if i <= 0 || toks[i].NewlineBefore {
		return false
	}
	prev := toks[i-1]
	return prev.Kind == spec.JSTokIdent &&
		(prev.Text == "break" || prev.Text == "continue") &&
		!isMemberProp(toks, i-1)
}

func isLabelStart(toks []spec.JSToken, i int, lastParenWasControl bool) bool {
	if isStatementStart(toks, i, lastParenWasControl) {
		return true
	}
	if i <= 0 {
		return false
	}
	prev := toks[i-1]
	switch prev.Kind {
	case spec.JSTokPunct:
		if prev.Text == "{" {
			return true
		}
		return prev.Text == ")" && lastParenWasControl
	case spec.JSTokIdent:
		return prev.Text == "else" || prev.Text == "do"
	default:
		return false
	}
}

// hasDisqualifyingGlobalThisUse reports whether ANY code region references
// globalThis without a plain `.ident` property access (for example
// `globalThis[k]`, `globalThis?.[k]`, `globalThis?.x`, `const g = globalThis`,
// `Object.keys(globalThis)`). When true, all globalThis.<id> rewrites must be
// disqualified to preserve dynamic/aliased globalThis semantics.
func hasDisqualifyingGlobalThisUse(regions []codeRegion) bool {
	for _, r := range regions {
		toks := r.tokens
		exprRoot := r.kind == regionExpr
		var stack jsContainerStack
		for i, t := range toks {
			stack.beforeToken(toks, i)
			if t.Kind == spec.JSTokIdent && t.Text == "globalThis" && !isMemberProp(toks, i) {
				if !stack.isObjectKeyOrLabelColon(toks, i, exprRoot) &&
					!stack.isMethodName(toks, i) &&
					!isBreakOrContinueLabel(toks, i) {
					// Only `globalThis.<ident>` is a candidate for automatic migration;
					// anything else (brackets, optional chaining, bare aliasing) disqualifies all.
					if !(i+2 < len(toks) &&
						toks[i+1].Kind == spec.JSTokPunct && toks[i+1].Text == "." &&
						toks[i+2].Kind == spec.JSTokIdent) {
						return true
					}
				}
			}
			stack.step(toks, r.braces, i)
		}
	}
	return false
}

func analyzeGlobalThis(regions []codeRegion, forbidden map[string]bool) map[string]*globalCandidate {
	candidates := map[string]*globalCandidate{}
	if hasDisqualifyingGlobalThisUse(regions) {
		return candidates
	}

	for rIdx, r := range regions {
		toks := r.tokens
		parenDepth, bracketDepth, braceDepth := 0, 0, 0
		var parenIsControl []bool
		lastParenWasControl := false

		for i := 0; i < len(toks); i++ {
			t := toks[i]

			if t.Kind == spec.JSTokIdent && t.Text == "globalThis" &&
				!isMemberProp(toks, i) &&
				i+2 < len(toks) &&
				toks[i+1].Kind == spec.JSTokPunct && toks[i+1].Text == "." &&
				toks[i+2].Kind == spec.JSTokIdent {

				id := toks[i+2].Text
				cand, exists := candidates[id]

				isDelete := i > 0 && toks[i-1].Kind == spec.JSTokIdent && toks[i-1].Text == "delete"
				if !exists {
					cand = &globalCandidate{name: id, firstReg: rIdx, firstTok: i}
					candidates[id] = cand
					atTop := parenDepth == 0 && bracketDepth == 0 && braceDepth == 0
					qualifies := !isDelete &&
						r.kind == regionRunScript &&
						r.tmplDepth == 0 &&
						atTop &&
						!forbidden[id] &&
						spec.IsJSIdent(id) &&
						!spec.IsJSReserved(id) &&
						isStatementStart(toks, i, lastParenWasControl) &&
						i+3 < len(toks) && toks[i+3].Kind == spec.JSTokPunct && toks[i+3].Text == "=" &&
						i+4 < len(toks) &&
						assignRHSClean(toks, r.braces, i+3, id)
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
			if t.Kind == spec.JSTokPunct {
				switch t.Text {
				case "(":
					parenIsControl = append(parenIsControl, spec.IsControlParen(toks, i))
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

	// Second pass: check bare identifier uses of each active candidate:
	//  1. If referenced before its first assignment (TDZ risk), disqualify.
	//  2. If reassigned anywhere as a bare identifier (e.g. `count += 1`,
	//     `count++`, destructuring assignment, or `for (... of/in ...)`),
	//     promote its declaration from `const` to `let`.
	hasActive := false
	for _, c := range candidates {
		if !c.disqualified {
			hasActive = true
			break
		}
	}
	if hasActive {
		for rIdx, r := range regions {
			toks := r.tokens
			exprRoot := r.kind == regionExpr
			var stack jsContainerStack
			for i, t := range toks {
				stack.beforeToken(toks, i)
				if t.Kind == spec.JSTokIdent {
					cand := candidates[t.Text]
					if cand != nil && !cand.disqualified && !isMemberProp(toks, i) &&
						!stack.isObjectKeyOrLabelColon(toks, i, exprRoot) &&
						!stack.isMethodName(toks, i) &&
						!isBreakOrContinueLabel(toks, i) {
						if rIdx < cand.firstReg || (rIdx == cand.firstReg && i < cand.firstTok) {
							cand.disqualified = true
						} else if !cand.reassigned && isReassignedTarget(toks, i, i) {
							cand.reassigned = true
						}
					}
				}
				stack.step(toks, r.braces, i)
			}
		}
	}

	return candidates
}

func isStatementStart(toks []spec.JSToken, i int, lastParenWasControl bool) bool {
	if i == 0 {
		return true
	}
	prev := toks[i-1]
	switch prev.Kind {
	case spec.JSTokPunct:
		switch prev.Text {
		case ";", "}":
			return true
		case ")":
			if lastParenWasControl {
				return false
			}
			return toks[i].NewlineBefore
		case "]":
			return toks[i].NewlineBefore
		case "++", "--":
			if !toks[i].NewlineBefore {
				return false
			}
			// Only postfix `expr++` / `expr--` can end a statement via ASI; prefix
			// `a = ++\nx` continues into its operand `x`.
			if i < 2 || toks[i-1].NewlineBefore {
				return false
			}
			prev2 := toks[i-2]
			switch prev2.Kind {
			case spec.JSTokIdent:
				return !nonStmtStartKeywords[prev2.Text]
			case spec.JSTokPunct:
				return prev2.Text == ")" || prev2.Text == "]"
			default:
				return false
			}
		default:
			return false
		}
	case spec.JSTokLiteral:
		return toks[i].NewlineBefore
	case spec.JSTokIdent:
		if !toks[i].NewlineBefore {
			return false
		}
		return !nonStmtStartKeywords[prev.Text]
	default:
		return false
	}
}

// assignRHSClean reports whether the RHS of `globalThis.<id> = <expr>` has no
// top-level comma expression and does not self-reference `globalThis.<id>` or
// bare `<id>` (which would trigger a TDZ ReferenceError after rewriting to
// `const`/`let <id> = ...`).
func assignRHSClean(toks []spec.JSToken, braces []spec.BraceKind, eqIdx int, id string) bool {
	var stack jsContainerStack
	for k := eqIdx + 1; k < len(toks); k++ {
		stack.beforeToken(toks, k)
		t := toks[k]
		if stack.depth() == 0 {
			if t.Kind == spec.JSTokPunct && t.Text == ";" {
				return true
			}
			if t.Kind == spec.JSTokPunct && t.Text == "," {
				return false
			}
			if k > eqIdx+1 && t.NewlineBefore && !spec.ContinuesExpr(toks[k-1], t) {
				return true
			}
		}
		if t.Kind == spec.JSTokIdent && t.Text == "globalThis" &&
			!isMemberProp(toks, k) &&
			k+2 < len(toks) && toks[k+1].Kind == spec.JSTokPunct && toks[k+1].Text == "." &&
			toks[k+2].Kind == spec.JSTokIdent && toks[k+2].Text == id {
			return false
		}
		if t.Kind == spec.JSTokIdent && t.Text == id &&
			!isMemberProp(toks, k) &&
			!stack.isObjectKeyOrLabelColon(toks, k, true) &&
			!stack.isMethodName(toks, k) &&
			!isBreakOrContinueLabel(toks, k) {
			return false
		}
		stack.step(toks, braces, k)
	}
	return true
}

func isForControlParen(toks []spec.JSToken, openIdx int) bool {
	if !spec.IsControlParen(toks, openIdx) {
		return false
	}
	prev := toks[openIdx-1]
	return prev.Text == "for" || prev.Text == "await"
}

func isReassignedTarget(toks []spec.JSToken, startIdx, endIdx int) bool {
	for startIdx > 0 && endIdx+1 < len(toks) &&
		toks[startIdx-1].Kind == spec.JSTokPunct && toks[startIdx-1].Text == "(" &&
		toks[endIdx+1].Kind == spec.JSTokPunct && toks[endIdx+1].Text == ")" {
		startIdx--
		endIdx++
	}
	if startIdx > 0 && toks[startIdx-1].Kind == spec.JSTokPunct && (toks[startIdx-1].Text == "++" || toks[startIdx-1].Text == "--") {
		return true
	}
	if endIdx+1 < len(toks) && toks[endIdx+1].Kind == spec.JSTokPunct {
		next := toks[endIdx+1].Text
		if spec.IsAssignOp(next) || next == "++" || next == "--" {
			return true
		}
	}
	if startIdx > 0 && isForControlParen(toks, startIdx-1) &&
		endIdx+1 < len(toks) && toks[endIdx+1].Kind == spec.JSTokIdent &&
		(toks[endIdx+1].Text == "in" || toks[endIdx+1].Text == "of") {
		return true
	}
	return isInDestructuringAssign(toks, startIdx, endIdx)
}

func isInDestructuringAssign(toks []spec.JSToken, startIdx, endIdx int) bool {
	curStart, curEnd := startIdx, endIdx
	inPattern := false

	for {
		// Walk backward from curStart-1 to find the innermost unclosed enclosing delimiter.
		depth := 0
		openIdx := -1
		for k := curStart - 1; k >= 0; k-- {
			if toks[k].Kind != spec.JSTokPunct {
				continue
			}
			switch toks[k].Text {
			case "]", "}", ")":
				depth++
			case "[", "{", "(", "${":
				if depth == 0 {
					openIdx = k
					goto foundOpen
				}
				depth--
			}
		}
	foundOpen:
		if openIdx < 0 {
			return false
		}

		openTok := toks[openIdx].Text
		if openTok == "${" {
			return false
		}

		var closeStr string
		switch openTok {
		case "[":
			closeStr = "]"
		case "{":
			closeStr = "}"
		case "(":
			closeStr = ")"
		}
		closeIdx := matchBalanced(toks, openIdx, openTok, closeStr)
		if closeIdx < curEnd {
			return false
		}

		if openTok == "(" {
			// Only walk through pure balanced grouping parens wrapping an
			// already-discovered destructuring pattern, e.g. `((({ a: x })) = ...)`.
			if !inPattern || openIdx != curStart-1 || closeIdx != curEnd+1 || spec.IsControlParen(toks, openIdx) {
				return false
			}
		} else {
			inPattern = true
		}

		// Pattern assignment: `[[x]] = ...`, `({ a: { b: x } } = ...)`, `((({ a: x })) = ...)`
		if closeIdx+1 < len(toks) && toks[closeIdx+1].Kind == spec.JSTokPunct && toks[closeIdx+1].Text == "=" {
			return true
		}
		// Destructuring for-in / for-of / for-await-of header:
		// `for ([x] of ...)`, `for ({ a: x } of ...)`, `for await ([x] of ...)`, `for ([x] in ...)`
		if openIdx > 0 && isForControlParen(toks, openIdx-1) &&
			closeIdx+1 < len(toks) && toks[closeIdx+1].Kind == spec.JSTokIdent &&
			(toks[closeIdx+1].Text == "in" || toks[closeIdx+1].Text == "of") {
			return true
		}

		curStart = openIdx
		curEnd = closeIdx
	}
}

// --- Provable mako.agents(...) chain analysis for .allowTemplate ---

type catalogValKind int

const (
	catNone catalogValKind = iota
	catCatalog
	catAgentList
	catAgentEntry
	catProfileList
	catProfileEntry
)

// findSafeAllowTemplateIndices returns the set of token indices for
// `.allowTemplate` / `?.allowTemplate` property accesses that are unequivocally
// chained on an unshadowed `mako.agents(...)` call expression (including direct
// array indexing and callback parameters of array methods on `.agents` or
// `.profiles`).
func findSafeAllowTemplateIndices(toks []spec.JSToken, braces []spec.BraceKind, makoShadowed bool) map[int]bool {
	if makoShadowed {
		return nil
	}
	var safe map[int]bool
	mark := func(idx int) {
		if safe == nil {
			safe = map[int]bool{}
		}
		safe[idx] = true
	}

	for i := 0; i+3 < len(toks); i++ {
		if toks[i].Kind != spec.JSTokIdent || toks[i].Text != "mako" || isMemberProp(toks, i) {
			continue
		}
		if toks[i+1].Kind != spec.JSTokPunct || toks[i+1].Text != "." {
			continue
		}
		if toks[i+2].Kind != spec.JSTokIdent || toks[i+2].Text != "agents" {
			continue
		}
		if toks[i+3].Kind != spec.JSTokPunct || toks[i+3].Text != "(" {
			continue
		}
		callEnd := matchBalanced(toks, i+3, "(", ")")
		if callEnd < 0 {
			continue
		}
		exprStart, exprEnd := expandAwaitAndParens(toks, i, callEnd)
		_ = exprStart
		walkCatalogChain(toks, braces, exprEnd+1, catCatalog, mark)
	}
	return safe
}

func expandAwaitAndParens(toks []spec.JSToken, start, end int) (int, int) {
	for {
		if start > 0 && toks[start-1].Kind == spec.JSTokIdent && toks[start-1].Text == "await" && !isMemberProp(toks, start-1) {
			start--
			continue
		}
		if start > 0 && toks[start-1].Kind == spec.JSTokPunct && toks[start-1].Text == "(" &&
			end+1 < len(toks) && toks[end+1].Kind == spec.JSTokPunct && toks[end+1].Text == ")" {
			start--
			end++
			continue
		}
		return start, end
	}
}

func walkCatalogChain(toks []spec.JSToken, braces []spec.BraceKind, pos int, kind catalogValKind, mark func(int)) {
	for pos < len(toks) && kind != catNone {
		t := toks[pos]
		if t.Kind == spec.JSTokPunct && t.Text == "[" {
			closeBr := matchBalanced(toks, pos, "[", "]")
			if closeBr < 0 {
				return
			}
			switch kind {
			case catAgentList:
				kind = catAgentEntry
			case catProfileList:
				kind = catProfileEntry
			default:
				return
			}
			pos = closeBr + 1
			continue
		}

		if !isDotPunct(t) {
			return
		}
		if pos+1 >= len(toks) {
			return
		}
		// Optional chaining index `?.[0]`
		if t.Text == "?." && toks[pos+1].Kind == spec.JSTokPunct && toks[pos+1].Text == "[" {
			closeBr := matchBalanced(toks, pos+1, "[", "]")
			if closeBr < 0 {
				return
			}
			switch kind {
			case catAgentList:
				kind = catAgentEntry
			case catProfileList:
				kind = catProfileEntry
			default:
				return
			}
			pos = closeBr + 1
			continue
		}

		if toks[pos+1].Kind != spec.JSTokIdent {
			return
		}
		propIdx := pos + 1
		prop := toks[propIdx].Text

		switch kind {
		case catCatalog:
			if prop != "agents" {
				return
			}
			kind = catAgentList
			pos = propIdx + 1

		case catAgentEntry:
			switch prop {
			case "allowTemplate":
				mark(propIdx)
				return
			case "profiles":
				kind = catProfileList
				pos = propIdx + 1
			default:
				return
			}

		case catProfileEntry:
			if prop == "allowTemplate" {
				mark(propIdx)
			}
			return

		case catAgentList, catProfileList:
			elemKind := catAgentEntry
			if kind == catProfileList {
				elemKind = catProfileEntry
			}
			if propIdx+1 >= len(toks) || toks[propIdx+1].Kind != spec.JSTokPunct || toks[propIdx+1].Text != "(" {
				return
			}
			callClose := matchBalanced(toks, propIdx+1, "(", ")")
			if callClose < 0 {
				return
			}
			switch prop {
			case "at":
				kind = elemKind
				pos = callClose + 1
			case "slice", "toReversed", "toSorted", "reverse", "sort":
				pos = callClose + 1
			case "filter":
				inspectEntryCallback(toks, braces, propIdx+2, callClose, elemKind, mark)
				pos = callClose + 1
			case "find", "findLast":
				inspectEntryCallback(toks, braces, propIdx+2, callClose, elemKind, mark)
				kind = elemKind
				pos = callClose + 1
			case "some", "every", "findIndex", "findLastIndex", "map", "flatMap", "forEach":
				inspectEntryCallback(toks, braces, propIdx+2, callClose, elemKind, mark)
				return
			default:
				return
			}
		}
	}
}

func inspectEntryCallback(toks []spec.JSToken, braces []spec.BraceKind, argStart, argEnd int, elemKind catalogValKind, mark func(int)) {
	if argStart >= argEnd {
		return
	}
	// Limit to first callback argument (up to top-level comma).
	firstEnd := argEnd
	depth := 0
	for k := argStart; k < argEnd; k++ {
		if toks[k].Kind == spec.JSTokPunct {
			switch toks[k].Text {
			case "(", "[", "{", "${":
				depth++
			case ")", "]", "}":
				if depth > 0 {
					depth--
				}
			case ",":
				if depth == 0 {
					firstEnd = k
					goto gotFirstArg
				}
			}
		}
	}
gotFirstArg:

	paramName, bodyStart, bodyEnd, ok := parseCallbackParamAndBody(toks, braces, argStart, firstEnd)
	if !ok || paramName == "" || bodyStart >= bodyEnd {
		return
	}

	// Ensure paramName is never shadowed inside the callback body.
	bodyToks := toks[bodyStart:bodyEnd]
	bodyBound := map[string]bool{}
	collectAllBoundNamesInTokens(bodyToks, spec.ClassifyBraces(bodyToks), bodyBound)
	if bodyBound[paramName] {
		return
	}

	for k := bodyStart; k < bodyEnd; k++ {
		if toks[k].Kind != spec.JSTokIdent || toks[k].Text != paramName {
			continue
		}
		if isMemberProp(toks, k) {
			continue
		}
		if k+1 < bodyEnd && toks[k+1].Kind == spec.JSTokPunct && toks[k+1].Text == ":" {
			continue
		}
		_, exprEnd := expandAwaitAndParens(toks, k, k)
		if exprEnd >= bodyEnd {
			exprEnd = k
		}
		walkCatalogChain(toks, braces, exprEnd+1, elemKind, mark)
	}
}

func parseCallbackParamAndBody(toks []spec.JSToken, braces []spec.BraceKind, start, end int) (paramName string, bodyStart, bodyEnd int, ok bool) {
	i := start
	// Unwrap optional outer parens around callback expression.
	for i < end && toks[i].Kind == spec.JSTokPunct && toks[i].Text == "(" {
		if closeIdx := matchBalanced(toks, i, "(", ")"); closeIdx == end-1 {
			i++
			end--
			continue
		}
		break
	}
	if i >= end {
		return "", 0, 0, false
	}

	if toks[i].Kind == spec.JSTokIdent && toks[i].Text == "async" && i+1 < end {
		i++
	}

	// 1. Single-ident arrow: `a => ...`
	if toks[i].Kind == spec.JSTokIdent && !spec.IsJSKeyword(toks[i].Text) &&
		i+1 < end && toks[i+1].Kind == spec.JSTokPunct && toks[i+1].Text == "=>" {
		return toks[i].Text, i + 2, end, true
	}

	// 2. Parenthesized arrow: `(a, ...) => ...`
	if toks[i].Kind == spec.JSTokPunct && toks[i].Text == "(" {
		closeParen := matchBalanced(toks, i, "(", ")")
		if closeParen < 0 || closeParen >= end {
			return "", 0, 0, false
		}
		pName, hasParam := firstSimpleParamIdent(toks[i+1 : closeParen])
		if !hasParam {
			return "", 0, 0, false
		}
		arrowIdx := closeParen + 1
		if arrowIdx < end && toks[arrowIdx].Kind == spec.JSTokPunct && toks[arrowIdx].Text == ":" {
			// Skip optional return type to `=>`.
			depth := 0
			for arrowIdx++; arrowIdx < end; arrowIdx++ {
				if toks[arrowIdx].Kind == spec.JSTokPunct {
					switch toks[arrowIdx].Text {
					case "(", "[", "{", "${", "<":
						depth++
					case ")", "]", "}", ">":
						if depth > 0 {
							depth--
						}
					case "=>":
						if depth == 0 {
							goto foundArrow
						}
					}
				}
			}
		}
	foundArrow:
		if arrowIdx < end && toks[arrowIdx].Kind == spec.JSTokPunct && toks[arrowIdx].Text == "=>" {
			return pName, arrowIdx + 1, end, true
		}
		return "", 0, 0, false
	}

	// 3. Function expression: `function [name](a, ...) { ... }`
	if toks[i].Kind == spec.JSTokIdent && toks[i].Text == "function" {
		j := i + 1
		if j < end && toks[j].Kind == spec.JSTokIdent {
			j++
		}
		if j < end && toks[j].Kind == spec.JSTokPunct && toks[j].Text == "(" {
			closeParen := matchBalanced(toks, j, "(", ")")
			if closeParen < 0 || closeParen >= end {
				return "", 0, 0, false
			}
			pName, hasParam := firstSimpleParamIdent(toks[j+1 : closeParen])
			if !hasParam {
				return "", 0, 0, false
			}
			bodyBrace := closeParen + 1
			for bodyBrace < end && !(toks[bodyBrace].Kind == spec.JSTokPunct && toks[bodyBrace].Text == "{" && braces[bodyBrace] == spec.BraceFunction) {
				bodyBrace++
			}
			if bodyBrace < end {
				closeBrace := matchBalanced(toks, bodyBrace, "{", "}")
				if closeBrace > bodyBrace && closeBrace < end {
					return pName, bodyBrace + 1, closeBrace, true
				}
			}
		}
	}
	return "", 0, 0, false
}

func firstSimpleParamIdent(params []spec.JSToken) (string, bool) {
	if len(params) == 0 || params[0].Kind != spec.JSTokIdent || spec.IsJSKeyword(params[0].Text) {
		return "", false
	}
	if len(params) == 1 {
		return params[0].Text, true
	}
	next := params[1]
	if next.Kind == spec.JSTokPunct && (next.Text == "," || next.Text == ":" || next.Text == "?") {
		return params[0].Text, true
	}
	return "", false
}

func isASCIILetter(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}
