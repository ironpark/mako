// Package codesearch provides sandboxed, SIMD-accelerated code search powered
// by github.com/ironpark/ggrep with a pooled persistent mmap trigram index
// cache for repeated exploration from Code Mode, Meta Prompts, and daemon tools.
package codesearch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/ironpark/ggrep"
)

const (
	// DefaultMaxMatches is the default cap on returned matches (or files when files_only=true).
	DefaultMaxMatches = 100
	// MaxMatchesLimit is the upper bound on MaxMatches.
	MaxMatchesLimit = 1000
	// MaxContextLines is the upper bound on before/after context lines.
	MaxContextLines = 20
	// MaxLineBytes bounds individual match and context line lengths on UTF-8 boundaries.
	MaxLineBytes = 512
	// DefaultMaxOpen is the default number of concurrent mmap-backed ggrep indexes held open.
	DefaultMaxOpen = 16

	maxSearchFileSize  = 16 << 20 // skip huge binary/data blobs
	indexOpenTimeout   = 30 * time.Second
	maxPatternBytes    = 4096
	maxSubpathCount    = 64
	maxFilterItemCount = 64
)

// ErrPathDenied is returned when a requested path escapes the project root or targets .git.
var ErrPathDenied = errors.New("path denied")

var foldCaseFS = runtime.GOOS == "darwin" || runtime.GOOS == "windows"

// Request configures a project-scoped ggrep search.
type Request struct {
	Pattern       string   `json:"pattern" jsonschema:"Regex pattern (or literal substring when fixed_strings is true) to search for."`
	Paths         []string `json:"paths,omitempty" jsonschema:"Optional project-relative files or directories to restrict the search to."`
	Types         []string `json:"types,omitempty" jsonschema:"Optional ripgrep file types to include (e.g. ['go', 'ts', 'rust']). Stays on the cached trigram index."`
	TypesNot      []string `json:"types_not,omitempty" jsonschema:"Optional ripgrep file types to exclude (e.g. ['md', 'json'])."`
	Globs         []string `json:"globs,omitempty" jsonschema:"Optional ripgrep globs (e.g. ['!vendor/**', '!*_test.go', '*.go']). Negative globs stay on the cached index."`
	FixedStrings  bool     `json:"fixed_strings,omitempty" jsonschema:"Treat pattern as a literal substring instead of a regular expression."`
	IgnoreCase    bool     `json:"ignore_case,omitempty" jsonschema:"Force case-insensitive matching."`
	CaseSensitive bool     `json:"case_sensitive,omitempty" jsonschema:"Force case-sensitive matching (overrides default smart-case behavior)."`
	WordRegexp    bool     `json:"word_regexp,omitempty" jsonschema:"Match whole words only."`
	Hidden        bool     `json:"hidden,omitempty" jsonschema:"Include hidden files and directories (always excluding .git)."`
	NoIgnore      bool     `json:"no_ignore,omitempty" jsonschema:"Ignore .gitignore/.ignore rules (always excluding .git)."`
	Context       int      `json:"context,omitempty" jsonschema:"Number of context lines before and after each match (0..20)."`
	Before        int      `json:"before,omitempty" jsonschema:"Number of context lines before each match (0..20, overrides context)."`
	After         int      `json:"after,omitempty" jsonschema:"Number of context lines after each match (0..20, overrides context)."`
	MaxMatches    int      `json:"max_matches,omitempty" jsonschema:"Maximum total matches (or files when files_only=true) to return (default 100, max 1000)."`
	MaxPerFile    int      `json:"max_per_file,omitempty" jsonschema:"Maximum matches returned per file (0 = unlimited up to max_matches)."`
	FilesOnly     bool     `json:"files_only,omitempty" jsonschema:"Return only deduplicated matching file paths in files[] with an empty matches[] array."`
}

// ContextLine represents a non-matching line immediately before or after a match.
type ContextLine struct {
	Line int    `json:"line"`
	Text string `json:"text"`
}

// Span represents a [Start, End) byte offset range within Match.Text.
type Span struct {
	Start int `json:"start"`
	End   int `json:"end"`
}

// Match represents one matching line inside a project file.
type Match struct {
	Path   string        `json:"path"`
	Line   int           `json:"line"`
	Column int           `json:"column,omitempty"`
	Text   string        `json:"text"`
	Spans  []Span        `json:"spans,omitempty"`
	Before []ContextLine `json:"before,omitempty"`
	After  []ContextLine `json:"after,omitempty"`
}

// Result is the structured output of a project-scoped grep search.
type Result struct {
	Matches   []Match  `json:"matches"`
	Files     []string `json:"files"`
	Count     int      `json:"count"`
	Truncated bool     `json:"truncated,omitempty"`
	Cached    bool     `json:"cached"`
}

// PoolConfig configures a cached ggrep Index pool.
type PoolConfig struct {
	// CacheDir overrides the directory where persistent .idx files are stored.
	// Defaults to DefaultCacheDir().
	CacheDir string
	// MaxOpen bounds the number of mmap-backed indexes kept open concurrently.
	// Defaults to DefaultMaxOpen.
	MaxOpen int
}

type poolEntry struct {
	idx      *ggrep.Index
	lastUsed time.Time
	refs     int  // the searches that use idx
	evicted  bool // to be closed by the last of those
}

type inflightOpen struct {
	done    chan struct{}
	waiters int // each has a ref of entry once done
	entry   *poolEntry
	err     error
}

// Pool manages persistent, mmap-backed ggrep.Index instances across project
// roots with bounded LRU eviction and deduplicated cold opens.
type Pool struct {
	cacheDir string
	maxOpen  int

	mu      sync.Mutex
	closed  bool
	entries map[string]*poolEntry
	opening map[string]*inflightOpen
}

// DefaultCacheDir returns Mako's default ggrep index cache directory.
func DefaultCacheDir() string {
	base, err := os.UserCacheDir()
	if err != nil || strings.TrimSpace(base) == "" {
		return ""
	}
	return filepath.Join(base, "mako", "ggrep")
}

// NewPool creates a new cached ggrep index pool.
func NewPool(cfg PoolConfig) *Pool {
	maxOpen := cfg.MaxOpen
	if maxOpen <= 0 {
		maxOpen = DefaultMaxOpen
	}
	cacheDir := strings.TrimSpace(cfg.CacheDir)
	if cacheDir == "" {
		cacheDir = DefaultCacheDir()
	}
	return &Pool{
		cacheDir: cacheDir,
		maxOpen:  maxOpen,
		entries:  make(map[string]*poolEntry),
		opening:  make(map[string]*inflightOpen),
	}
}

// CacheDir returns the directory storing persistent ggrep .idx files.
func (p *Pool) CacheDir() string {
	if p == nil {
		return ""
	}
	return p.cacheDir
}

// Close closes all open mmap indexes and prevents further caching on this pool.
// In-flight searches safely complete on their retained snapshots.
func (p *Pool) Close() error {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	toClose := make([]*ggrep.Index, 0, len(p.entries))
	for k, e := range p.entries {
		toClose = append(toClose, e.idx)
		delete(p.entries, k)
	}
	p.mu.Unlock()

	var firstErr error
	for _, idx := range toClose {
		if err := idx.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// Invalidate marks one or more paths dirty in the cached index for root if open.
func (p *Pool) Invalidate(root string, paths ...string) {
	if p == nil || len(paths) == 0 {
		return
	}
	realRoot, err := resolveRoot(root)
	if err != nil {
		return
	}
	p.mu.Lock()
	e := p.entries[realRoot]
	var idx *ggrep.Index
	if e != nil {
		idx = e.idx
	}
	p.mu.Unlock()
	if idx != nil {
		_ = idx.Invalidate(paths...)
	}
}

// ClearCache closes currently open index handles and removes ggrep index files
// from the pool's cache directory. The pool remains usable for future searches.
func (p *Pool) ClearCache() (removed int, freedBytes int64, err error) {
	if p == nil {
		return 0, 0, nil
	}
	p.mu.Lock()
	toClose := make([]*ggrep.Index, 0, len(p.entries))
	for k, e := range p.entries {
		toClose = append(toClose, e.idx)
		delete(p.entries, k)
	}
	cacheDir := p.cacheDir
	p.mu.Unlock()

	for _, idx := range toClose {
		_ = idx.Close()
	}
	if cacheDir == "" {
		return 0, 0, nil
	}
	ents, rerr := os.ReadDir(cacheDir)
	if rerr != nil {
		if os.IsNotExist(rerr) {
			return 0, 0, nil
		}
		return 0, 0, rerr
	}
	for _, e := range ents {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		isIdx := slices.ContainsFunc(indexFiles, func(ext string) bool { return strings.HasSuffix(name, ext) }) ||
			(strings.HasPrefix(name, ".ggrep-idx-") && strings.HasSuffix(name, ".tmp"))
		if !isIdx {
			continue
		}
		full := filepath.Join(cacheDir, name)
		var sz int64
		if fi, ierr := e.Info(); ierr == nil {
			sz = fi.Size()
		}
		if rmErr := os.Remove(full); rmErr != nil && !os.IsNotExist(rmErr) {
			return removed, freedBytes, rmErr
		}
		removed++
		freedBytes += sz
	}
	return removed, freedBytes, nil
}

// Search searches root using req, accelerating default-scope searches with the
// pool's persistent mmap trigram index and transparently falling back to
// uncached SIMD ggrep when scope-widening options (hidden, no_ignore, positive
// globs) or root restrictions apply.
func (p *Pool) Search(ctx context.Context, root string, req Request) (Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if req.Pattern == "" {
		return Result{}, errors.New("grep pattern is required")
	}
	if len(req.Pattern) > maxPatternBytes {
		return Result{}, fmt.Errorf("grep pattern exceeds maximum length (%d bytes)", maxPatternBytes)
	}
	if len(req.Paths) > maxSubpathCount {
		return Result{}, fmt.Errorf("grep paths exceeds maximum count (%d)", maxSubpathCount)
	}
	if len(req.Types) > maxFilterItemCount || len(req.TypesNot) > maxFilterItemCount || len(req.Globs) > maxFilterItemCount {
		return Result{}, fmt.Errorf("grep filter lists exceed maximum count (%d)", maxFilterItemCount)
	}

	realRoot, err := resolveRoot(root)
	if err != nil {
		return Result{}, err
	}
	subpaths, err := resolveSubpaths(realRoot, req.Paths)
	if err != nil {
		return Result{}, err
	}

	maxMatches := req.MaxMatches
	if maxMatches <= 0 {
		maxMatches = DefaultMaxMatches
	} else if maxMatches > MaxMatchesLimit {
		maxMatches = MaxMatchesLimit
	}

	beforeCtx := clampContext(req.Context)
	afterCtx := beforeCtx
	if req.Before > 0 {
		beforeCtx = clampContext(req.Before)
	}
	if req.After > 0 {
		afterCtx = clampContext(req.After)
	}

	opts := make([]ggrep.Option, 0, 12)
	if req.FixedStrings {
		opts = append(opts, ggrep.WithFixedStrings())
	}
	switch {
	case req.IgnoreCase:
		opts = append(opts, ggrep.WithIgnoreCase())
	case !req.CaseSensitive:
		opts = append(opts, ggrep.WithSmartCase())
	}
	if req.WordRegexp {
		opts = append(opts, ggrep.WithWordRegexp())
	}
	if req.Hidden {
		opts = append(opts, ggrep.WithHidden())
	}
	if req.NoIgnore {
		opts = append(opts, ggrep.WithNoIgnore())
	}
	if !req.FilesOnly {
		if beforeCtx > 0 {
			opts = append(opts, ggrep.WithBeforeContext(beforeCtx))
		}
		if afterCtx > 0 {
			opts = append(opts, ggrep.WithAfterContext(afterCtx))
		}
		if req.MaxPerFile > 0 {
			opts = append(opts, ggrep.WithMaxCount(min(req.MaxPerFile, maxMatches)))
		}
	} else {
		opts = append(opts, ggrep.WithMaxCount(1))
	}
	opts = append(opts, ggrep.WithMaxFilesize(maxSearchFileSize))

	if types := cleanStrings(req.Types); len(types) > 0 {
		opts = append(opts, ggrep.WithTypes(types...))
	}
	if typesNot := cleanStrings(req.TypesNot); len(typesNot) > 0 {
		opts = append(opts, ggrep.WithTypesNot(typesNot...))
	}
	globs := cleanStrings(req.Globs)
	if req.Hidden || req.NoIgnore {
		// Prevent traversing .git when hidden/no_ignore widen scope.
		globs = append([]string{"!.git", "!.git/**"}, globs...)
	}
	if len(globs) > 0 {
		opts = append(opts, ggrep.WithGlobs(globs...))
	}

	eng, err := ggrep.Compile(req.Pattern, opts...)
	if err != nil {
		return Result{}, fmt.Errorf("invalid grep pattern: %w", err)
	}

	useIndex := p != nil && !req.Hidden && !req.NoIgnore && allowAutoIndex(realRoot)

	if useIndex {
		res, used, searchErr := p.searchWithIndex(ctx, realRoot, eng, subpaths, req.FilesOnly, maxMatches)
		if searchErr != nil {
			return Result{}, searchErr
		}
		if used {
			return res, nil
		}
	}

	return searchDirect(ctx, realRoot, eng, subpaths, req.FilesOnly, maxMatches)
}

func (p *Pool) searchWithIndex(
	ctx context.Context,
	realRoot string,
	eng *ggrep.Engine,
	subpaths []string,
	filesOnly bool,
	maxMatches int,
) (Result, bool, error) {
	for attempt := range 2 {
		e, err := p.acquire(ctx, realRoot)
		if err != nil {
			if ctx.Err() != nil {
				return Result{}, false, ctx.Err()
			}
			// Fall back to direct uncached ggrep if the on-disk index cannot be opened.
			return Result{}, false, nil
		}
		if e == nil {
			return Result{}, false, nil
		}
		col := newCollector(realRoot, filesOnly, maxMatches)
		err = e.idx.SearchEngine(ctx, eng, subpaths, col.emit)
		p.release(e)
		if err == nil {
			return col.result(true), true, nil
		}
		if errors.Is(err, ggrep.ErrIndexScopeMismatch) {
			return Result{}, false, nil
		}
		if errors.Is(err, ggrep.ErrIndexClosed) && attempt == 0 {
			p.dropIfSame(realRoot, e)
			continue
		}
		if ctx.Err() != nil {
			return Result{}, false, ctx.Err()
		}
		return Result{}, false, nil
	}
	return Result{}, false, nil
}

func searchDirect(
	ctx context.Context,
	realRoot string,
	eng *ggrep.Engine,
	subpaths []string,
	filesOnly bool,
	maxMatches int,
) (Result, error) {
	targets := make([]string, 0, max(1, len(subpaths)))
	if len(subpaths) == 0 {
		targets = append(targets, realRoot)
	} else {
		for _, rel := range subpaths {
			targets = append(targets, filepath.Join(realRoot, filepath.FromSlash(rel)))
		}
	}
	col := newCollector(realRoot, filesOnly, maxMatches)
	if err := eng.SearchFunc(ctx, targets, col.emit); err != nil {
		return Result{}, err
	}
	return col.result(false), nil
}

// acquire is the index of realRoot, opened if it is not, to be given back with
// release: one evicted meanwhile stays open until then. It is nil once the
// pool is closed.
func (p *Pool) acquire(ctx context.Context, realRoot string) (*poolEntry, error) {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, nil
	}
	if e, ok := p.entries[realRoot]; ok {
		e.lastUsed = time.Now()
		e.refs++
		p.mu.Unlock()
		return e, nil
	}
	if call, ok := p.opening[realRoot]; ok {
		call.waiters++
		p.mu.Unlock()
		select {
		case <-call.done:
			return call.entry, call.err
		case <-ctx.Done():
		}
		p.mu.Lock()
		call.waiters--
		e := call.entry
		p.mu.Unlock()
		if e != nil {
			p.release(e)
		}
		return nil, ctx.Err()
	}
	call := &inflightOpen{done: make(chan struct{})}
	p.opening[realRoot] = call
	cacheDir := p.cacheDir
	p.mu.Unlock()

	// Decouple from a single caller's cancellation so concurrent waiters on the
	// same cold repo do not share a premature cancel, while capping open time.
	openCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), indexOpenTimeout)
	var openOpts []ggrep.IndexOption
	if cacheDir != "" {
		openOpts = append(openOpts, ggrep.WithIndexCacheDir(cacheDir))
	}
	openOpts = append(openOpts,
		ggrep.WithRefreshMode(ggrep.RefreshStrict),
		ggrep.WithMaxIndexFileSize(maxSearchFileSize),
	)
	idx, err := ggrep.OpenIndex(openCtx, realRoot, openOpts...)
	cancel()

	var entry *poolEntry
	var evicted *ggrep.Index
	p.mu.Lock()
	delete(p.opening, realRoot)
	if p.closed {
		call.err = ggrep.ErrIndexClosed
		close(call.done)
		p.mu.Unlock()
		if idx != nil {
			_ = idx.Close()
		}
		return nil, nil
	}
	call.err = err
	if err == nil && idx != nil {
		entry = &poolEntry{idx: idx, lastUsed: time.Now(), refs: 1 + call.waiters}
		call.entry, p.entries[realRoot] = entry, entry
		if len(p.entries) > p.maxOpen {
			var oldestKey string
			var oldestTime time.Time
			for k, e := range p.entries {
				if k == realRoot {
					continue
				}
				if oldestKey == "" || e.lastUsed.Before(oldestTime) {
					oldestKey = k
					oldestTime = e.lastUsed
				}
			}
			if oldestKey != "" {
				oldest := p.entries[oldestKey]
				if oldest.evicted = true; oldest.refs == 0 {
					evicted = oldest.idx
				}
				delete(p.entries, oldestKey)
			}
		}
	}
	close(call.done)
	p.mu.Unlock()

	if evicted != nil {
		_ = evicted.Close()
	}
	if err == nil && cacheDir != "" {
		// A root not open yet is when the cache grows, and seldom.
		_ = noteRoot(idx)
		p.dropGone(cacheDir)
	}
	if ctx.Err() != nil {
		if entry != nil {
			p.release(entry)
		}
		return nil, ctx.Err()
	}
	return entry, err
}

// release gives back what acquire returned.
func (p *Pool) release(e *poolEntry) {
	p.mu.Lock()
	e.refs--
	last := e.evicted && e.refs == 0
	p.mu.Unlock()
	if last {
		_ = e.idx.Close()
	}
}

func (p *Pool) dropIfSame(realRoot string, e *poolEntry) {
	p.mu.Lock()
	if p.entries[realRoot] == e {
		delete(p.entries, realRoot)
	}
	p.mu.Unlock()
}

type collector struct {
	realRoot   string
	filesOnly  bool
	maxMatches int

	mu        sync.Mutex
	matches   []Match
	seenFiles map[string]struct{}
	files     []string
	truncated bool
}

func newCollector(realRoot string, filesOnly bool, maxMatches int) *collector {
	return &collector{
		realRoot:   realRoot,
		filesOnly:  filesOnly,
		maxMatches: maxMatches,
		matches:    make([]Match, 0, min(maxMatches, 64)),
		seenFiles:  make(map[string]struct{}),
		files:      make([]string, 0, 16),
	}
}

func (c *collector) emit(m ggrep.Match) bool {
	rel, ok := normalizeMatchPath(c.realRoot, m.Path)
	if !ok || isGitPath(rel) {
		return true
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if c.filesOnly {
		if _, dup := c.seenFiles[rel]; dup {
			return true
		}
		if len(c.files) >= c.maxMatches {
			c.truncated = true
			return false
		}
		c.seenFiles[rel] = struct{}{}
		c.files = append(c.files, rel)
		return true
	}

	if len(c.matches) >= c.maxMatches {
		c.truncated = true
		return false
	}

	text, clippedLen := clipLine(m.Line)
	var spans []Span
	if len(m.Submatches) > 0 {
		spans = make([]Span, 0, len(m.Submatches))
		for _, sp := range m.Submatches {
			if sp.Start >= clippedLen {
				continue
			}
			end := min(sp.End, clippedLen)
			if end >= sp.Start {
				spans = append(spans, Span{Start: sp.Start, End: end})
			}
		}
	}
	var before, after []ContextLine
	if len(m.Before) > 0 {
		before = make([]ContextLine, len(m.Before))
		for i, cl := range m.Before {
			t, _ := clipLine(cl.Text)
			before[i] = ContextLine{Line: cl.LineNumber, Text: t}
		}
	}
	if len(m.After) > 0 {
		after = make([]ContextLine, len(m.After))
		for i, cl := range m.After {
			t, _ := clipLine(cl.Text)
			after[i] = ContextLine{Line: cl.LineNumber, Text: t}
		}
	}

	c.matches = append(c.matches, Match{
		Path:   rel,
		Line:   m.LineNumber,
		Column: m.Column,
		Text:   text,
		Spans:  spans,
		Before: before,
		After:  after,
	})
	if _, dup := c.seenFiles[rel]; !dup {
		c.seenFiles[rel] = struct{}{}
		c.files = append(c.files, rel)
	}
	return true
}

func (c *collector) result(cached bool) Result {
	c.mu.Lock()
	defer c.mu.Unlock()

	slices.Sort(c.files)
	if c.filesOnly {
		return Result{
			Matches:   []Match{},
			Files:     c.files,
			Count:     len(c.files),
			Truncated: c.truncated,
			Cached:    cached,
		}
	}
	slices.SortFunc(c.matches, func(a, b Match) int {
		if d := strings.Compare(a.Path, b.Path); d != 0 {
			return d
		}
		if d := a.Line - b.Line; d != 0 {
			return d
		}
		return a.Column - b.Column
	})
	return Result{
		Matches:   c.matches,
		Files:     c.files,
		Count:     len(c.matches),
		Truncated: c.truncated,
		Cached:    cached,
	}
}

func clampContext(n int) int {
	if n < 0 {
		return 0
	}
	if n > MaxContextLines {
		return MaxContextLines
	}
	return n
}

func cleanStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	out := make([]string, 0, len(in))
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

func clipLine(s string) (text string, keptBytes int) {
	s = strings.TrimRight(s, "\r")
	if len(s) <= MaxLineBytes {
		return s, len(s)
	}
	n := MaxLineBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…", n
}

func resolveRoot(root string) (string, error) {
	root = strings.TrimSpace(root)
	if root == "" {
		return "", errors.New("project root is empty")
	}
	if strings.IndexByte(root, 0) >= 0 {
		return "", errors.New("project root contains NUL byte")
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("resolve project root: %w", err)
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return "", fmt.Errorf("resolve project root: %w", err)
	}
	realRoot = filepath.Clean(realRoot)
	info, err := os.Stat(realRoot)
	if err != nil {
		return "", fmt.Errorf("stat project root: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("project root %q is not a directory", root)
	}
	return realRoot, nil
}

func allowAutoIndex(realRoot string) bool {
	if realRoot == "" || realRoot == string(filepath.Separator) || filepath.Dir(realRoot) == realRoot {
		return false
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		cleanHome := filepath.Clean(home)
		if realHome, err := filepath.EvalSymlinks(cleanHome); err == nil {
			cleanHome = filepath.Clean(realHome)
		}
		if samePath(realRoot, cleanHome) {
			return false
		}
	}
	return true
}

func resolveSubpaths(realRoot string, rawPaths []string) ([]string, error) {
	if len(rawPaths) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(rawPaths))
	out := make([]string, 0, len(rawPaths))
	wholeRoot := false

	for _, raw := range rawPaths {
		p := strings.TrimSpace(raw)
		if p == "" {
			return nil, errors.New("grep path must not be empty")
		}
		if strings.IndexByte(p, 0) >= 0 {
			return nil, errors.New("grep path contains NUL byte")
		}
		if slices.Contains(strings.FieldsFunc(p, func(r rune) bool { return r == '/' || r == '\\' }), "..") {
			return nil, fmt.Errorf("%w: path %q escapes project root", ErrPathDenied, raw)
		}
		var candidate string
		isAbs := filepath.IsAbs(p) || strings.HasPrefix(p, "/") || strings.HasPrefix(p, "\\") || filepath.VolumeName(p) != ""
		if isAbs {
			candidate = filepath.Clean(p)
		} else {
			candidate = filepath.Join(realRoot, filepath.FromSlash(p))
		}
		if preRel, ok := relWithinRoot(realRoot, candidate); ok && preRel != "." && isGitPath(filepath.ToSlash(preRel)) {
			return nil, fmt.Errorf("%w: path %q cannot access .git", ErrPathDenied, raw)
		}
		resolved, err := filepath.EvalSymlinks(candidate)
		if err != nil {
			if isAbs {
				// Avoid leaking whether arbitrary absolute paths outside the project exist.
				if _, ok := relWithinRoot(realRoot, candidate); !ok {
					return nil, fmt.Errorf("%w: path %q escapes project root", ErrPathDenied, raw)
				}
			}
			if errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("path %q does not exist", raw)
			}
			return nil, fmt.Errorf("path %q: %w", raw, err)
		}
		resolved = filepath.Clean(resolved)
		rel, ok := relWithinRoot(realRoot, resolved)
		if !ok {
			return nil, fmt.Errorf("%w: path %q escapes project root", ErrPathDenied, raw)
		}
		if rel == "." {
			wholeRoot = true
			continue
		}
		relSlash := filepath.ToSlash(rel)
		if isGitPath(relSlash) {
			return nil, fmt.Errorf("%w: path %q cannot access .git", ErrPathDenied, raw)
		}
		if _, dup := seen[relSlash]; !dup {
			seen[relSlash] = struct{}{}
			out = append(out, relSlash)
		}
	}
	if wholeRoot {
		return nil, nil
	}
	slices.Sort(out)
	return out, nil
}

func normalizeMatchPath(realRoot, raw string) (string, bool) {
	if raw == "" {
		return "", false
	}
	if filepath.IsAbs(raw) {
		rel, ok := relWithinRoot(realRoot, filepath.Clean(raw))
		if !ok || rel == "." {
			return "", false
		}
		return filepath.ToSlash(rel), true
	}
	clean := filepath.ToSlash(filepath.Clean(filepath.FromSlash(raw)))
	clean = strings.TrimPrefix(clean, "./")
	if clean == "" || clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", false
	}
	return clean, true
}

func isGitPath(rel string) bool {
	for seg := range strings.SplitSeq(filepath.ToSlash(rel), "/") {
		if isGitSegment(seg) {
			return true
		}
	}
	return false
}

func isGitSegment(seg string) bool {
	if foldCaseFS {
		return strings.EqualFold(seg, ".git")
	}
	return seg == ".git"
}

func samePath(a, b string) bool {
	if foldCaseFS {
		return strings.EqualFold(a, b)
	}
	return a == b
}

func relWithinRoot(root, target string) (string, bool) {
	if rel, err := filepath.Rel(root, target); err == nil && isSafeRel(rel) {
		return rel, true
	}
	if !foldCaseFS {
		return "", false
	}
	r := filepath.Clean(root)
	t := filepath.Clean(target)
	rv, tv := filepath.VolumeName(r), filepath.VolumeName(t)
	if !strings.EqualFold(rv, tv) {
		return "", false
	}
	rSegs := splitPathSegments(r[len(rv):])
	tSegs := splitPathSegments(t[len(tv):])
	if len(tSegs) < len(rSegs) {
		return "", false
	}
	for i := range rSegs {
		if !strings.EqualFold(rSegs[i], tSegs[i]) {
			return "", false
		}
	}
	rest := tSegs[len(rSegs):]
	if len(rest) == 0 {
		return ".", true
	}
	return filepath.Join(rest...), true
}

func isSafeRel(rel string) bool {
	if rel == "." {
		return true
	}
	return rel != "" && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func splitPathSegments(p string) []string {
	if p == "" || p == "." {
		return nil
	}
	return strings.FieldsFunc(p, func(r rune) bool { return r == filepath.Separator })
}
