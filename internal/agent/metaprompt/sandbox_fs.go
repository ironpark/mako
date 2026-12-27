package metaprompt

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/ironpark/mako/internal/dev/codesearch"
)

var (
	defaultGrepPoolOnce sync.Once
	defaultGrepPool     *codesearch.Pool
)

func sharedGrepPool() *codesearch.Pool {
	defaultGrepPoolOnce.Do(func() {
		defaultGrepPool = codesearch.NewPool(codesearch.PoolConfig{})
	})
	return defaultGrepPool
}

// GrepSandboxed searches files inside root using github.com/ironpark/ggrep with
// the persistent trigram index cache enabled. When pool is nil, a shared
// package-level pool is used.
func GrepSandboxed(ctx context.Context, root string, req FSGrepRequest, pool *codesearch.Pool) (FSGrepResult, error) {
	if pool == nil {
		pool = sharedGrepPool()
	}
	return pool.Search(ctx, root, req.ToCodesearch())
}

// foldCase matches repotrust's convention for case-insensitive macOS/Windows filesystems.
var foldCase = runtime.GOOS == "darwin" || runtime.GOOS == "windows"

// maxFSGlobEntries bounds total filesystem entries visited during a single
// GlobSandboxed walk: more than the dependencies of a project take up, and a
// few seconds' work.
var maxFSGlobEntries = 500_000

// ReadSandboxedFile reads up to maxBytes of the regular file at rel inside root,
// less a character that a longer file has across the end of them.
// It rejects empty paths, absolute paths, NUL bytes, parent traversal, .git
// paths, symlinks escaping root or targeting .git, and non-regular files
// (directories, FIFOs, devices, sockets), using a rooted non-blocking open and
// re-verifying file identity after open to defend against TOCTOU swaps.
func ReadSandboxedFile(root, rel string, maxBytes int) (string, error) {
	realRoot, err := resolveSandboxRoot(root)
	if err != nil {
		return "", err
	}
	cleanRel, err := validateRelativePath(rel)
	if err != nil {
		return "", err
	}
	displayRel := filepath.ToSlash(cleanRel)
	if isGitPath(cleanRel) {
		return "", fmt.Errorf("path %q cannot access .git", displayRel)
	}
	if maxBytes <= 0 {
		maxBytes = DefaultFSReadMaxBytes
	} else if maxBytes > MaxFSReadBytes {
		maxBytes = MaxFSReadBytes
	}

	joined := filepath.Join(realRoot, cleanRel)
	if _, err := os.Lstat(joined); err != nil {
		return "", sanitizePathError(displayRel, err)
	}
	resolved, err := filepath.EvalSymlinks(joined)
	if err != nil {
		return "", sanitizePathError(displayRel, err)
	}
	relResolved, ok := relWithinRoot(realRoot, resolved)
	if !ok || relResolved == "." {
		return "", fmt.Errorf("path %q escapes sandbox root", displayRel)
	}
	if isGitPath(relResolved) {
		return "", fmt.Errorf("path %q cannot access .git", displayRel)
	}
	// Stat the resolved path before opening so FIFOs/devices fail early, then
	// open non-blockingly via os.Root and re-stat to defeat TOCTOU swaps.
	before, err := os.Lstat(resolved)
	if err != nil {
		return "", sanitizePathError(displayRel, err)
	}
	if !before.Mode().IsRegular() {
		return "", fmt.Errorf("path %q is not a regular file", displayRel)
	}

	rootFS, err := os.OpenRoot(realRoot)
	if err != nil {
		return "", sanitizePathError(displayRel, err)
	}
	defer rootFS.Close()

	f, err := openSandboxedRegular(rootFS, relResolved)
	if err != nil {
		return "", sanitizePathError(displayRel, err)
	}
	defer f.Close()

	after, err := f.Stat()
	if err != nil {
		return "", sanitizePathError(displayRel, err)
	}
	if !after.Mode().IsRegular() {
		return "", fmt.Errorf("path %q is not a regular file", displayRel)
	}
	if !os.SameFile(before, after) {
		return "", fmt.Errorf("path %q changed while opening", displayRel)
	}

	data, err := io.ReadAll(io.LimitReader(f, int64(maxBytes)+1))
	if err != nil {
		return "", sanitizePathError(displayRel, err)
	}
	if len(data) > maxBytes {
		data = trimPartialRune(data[:maxBytes])
	}
	return string(data), nil
}

// trimPartialRune is b without the UTF-8 character it ends in the middle of.
func trimPartialRune(b []byte) []byte {
	for i := len(b) - 1; i >= max(0, len(b)-utf8.UTFMax); i-- {
		if utf8.RuneStart(b[i]) {
			if !utf8.FullRune(b[i:]) {
				return b[:i]
			}
			break
		}
	}
	return b
}

// GlobSandboxed finds regular files inside root matching pattern (supporting *,
// ?, [...], and recursive ** segments). It never follows symlinks outside root,
// skips .git unless pattern explicitly starts with .git, prunes unreachable
// directories, and returns sorted slash-separated relative paths capped at
// MaxFSGlobResults. A walk that ctx or maxFSGlobEntries cuts short is an error,
// for the files it did not come to would read as files that are not there.
func GlobSandboxed(ctx context.Context, root, pattern string) ([]string, error) {
	realRoot, err := resolveSandboxRoot(root)
	if err != nil {
		return nil, err
	}
	_, patSegs, err := normalizeGlobPattern(pattern)
	if err != nil {
		return nil, err
	}
	allowGit := len(patSegs) > 0 && isGitSegment(patSegs[0])

	matches := []string{}
	visited := 0
	err = filepath.WalkDir(realRoot, func(fullPath string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if fullPath == realRoot {
				return walkErr
			}
			return nil
		}
		if fullPath == realRoot {
			return nil
		}
		visited++
		if visited > maxFSGlobEntries {
			return fmt.Errorf("glob %q looks through more than %d files and folders; start it from a folder", pattern, maxFSGlobEntries)
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		relFS, ok := relWithinRoot(realRoot, fullPath)
		if !ok || relFS == "." {
			return nil
		}
		relSlash := filepath.ToSlash(relFS)
		pathSegs := strings.Split(relSlash, "/")

		if d.IsDir() {
			if isGitSegment(d.Name()) && !allowGit {
				return filepath.SkipDir
			}
			if canPruneDir(patSegs, pathSegs) {
				return filepath.SkipDir
			}
			return nil
		}

		if d.Type()&fs.ModeSymlink != 0 {
			resolved, err := filepath.EvalSymlinks(fullPath)
			if err != nil {
				return nil
			}
			relResolved, ok := relWithinRoot(realRoot, resolved)
			if !ok || relResolved == "." || (!allowGit && isGitPath(relResolved)) {
				return nil
			}
			info, err := os.Lstat(resolved)
			if err != nil || !info.Mode().IsRegular() {
				return nil
			}
		} else if !d.Type().IsRegular() {
			return nil
		}

		if matchGlobSegments(patSegs, pathSegs) {
			matches = append(matches, relSlash)
			if len(matches) >= MaxFSGlobResults {
				return fs.SkipAll
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.Sort(matches)
	return matches, nil
}

func resolveSandboxRoot(root string) (string, error) {
	if strings.TrimSpace(root) == "" {
		return "", errors.New("sandbox root is empty")
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return "", fmt.Errorf("resolve sandbox root: %w", err)
	}
	realRoot, err := filepath.EvalSymlinks(absRoot)
	if err != nil {
		return "", fmt.Errorf("resolve sandbox root: %w", err)
	}
	info, err := os.Stat(realRoot)
	if err != nil {
		return "", fmt.Errorf("stat sandbox root: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("sandbox root %q is not a directory", root)
	}
	return realRoot, nil
}

func validateRelativePath(rel string) (string, error) {
	if rel == "" {
		return "", errors.New("path is empty")
	}
	if strings.IndexByte(rel, 0) >= 0 {
		return "", errors.New("path contains NUL byte")
	}
	if strings.HasPrefix(rel, "/") || strings.HasPrefix(rel, "\\") || filepath.IsAbs(rel) || filepath.VolumeName(rel) != "" {
		return "", fmt.Errorf("path %q must be relative to project root", rel)
	}
	// Reject any explicit parent traversal segment before cleaning.
	if slices.Contains(strings.FieldsFunc(rel, func(r rune) bool { return r == '/' || r == '\\' }), "..") {
		return "", fmt.Errorf("path %q escapes sandbox root", rel)
	}
	clean := filepath.Clean(filepath.FromSlash(rel))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes sandbox root", rel)
	}
	return clean, nil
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

func relWithinRoot(root, target string) (string, bool) {
	if rel, err := filepath.Rel(root, target); err == nil && isSafeRel(rel) {
		return rel, true
	}
	if !foldCase {
		return "", false
	}
	r := filepath.Clean(root)
	t := filepath.Clean(target)
	rv, tv := filepath.VolumeName(r), filepath.VolumeName(t)
	if !strings.EqualFold(rv, tv) {
		return "", false
	}
	rNoVol, tNoVol := r[len(rv):], t[len(tv):]
	rAbs := len(rNoVol) > 0 && rNoVol[0] == filepath.Separator
	tAbs := len(tNoVol) > 0 && tNoVol[0] == filepath.Separator
	if rAbs != tAbs {
		return "", false
	}
	rSegs := splitPathSegments(strings.TrimPrefix(rNoVol, string(filepath.Separator)))
	tSegs := splitPathSegments(strings.TrimPrefix(tNoVol, string(filepath.Separator)))
	if len(tSegs) < len(rSegs) {
		return "", false
	}
	for i := range rSegs {
		if !strings.EqualFold(rSegs[i], tSegs[i]) {
			return "", false
		}
	}
	if len(tSegs) == len(rSegs) {
		return ".", true
	}
	rel := filepath.Join(tSegs[len(rSegs):]...)
	if !isSafeRel(rel) {
		return "", false
	}
	return rel, true
}

func isGitSegment(seg string) bool {
	if foldCase {
		return strings.EqualFold(seg, ".git")
	}
	return seg == ".git"
}

func isGitPath(rel string) bool {
	return slices.ContainsFunc(strings.FieldsFunc(rel, func(r rune) bool { return r == '/' || r == '\\' }), isGitSegment)
}

func sanitizePathError(displayPath string, err error) error {
	if err == nil {
		return nil
	}
	if pathErr, ok := errors.AsType[*os.PathError](err); ok {
		return &os.PathError{Op: pathErr.Op, Path: displayPath, Err: pathErr.Err}
	}
	if linkErr, ok := errors.AsType[*os.LinkError](err); ok {
		return &os.PathError{Op: linkErr.Op, Path: displayPath, Err: linkErr.Err}
	}
	return fmt.Errorf("path %q: %w", displayPath, err)
}

func canPruneDir(patSegs, dirSegs []string) bool {
	k := len(dirSegs)
	for i := 0; i < k && i < len(patSegs); i++ {
		if patSegs[i] == "**" {
			return false
		}
	}
	if len(patSegs) <= k {
		return true
	}
	ok, err := path.Match(patSegs[k-1], dirSegs[k-1])
	return err != nil || !ok
}

func normalizeGlobPattern(pattern string) (string, []string, error) {
	if pattern == "" {
		return "", nil, errors.New("glob pattern is empty")
	}
	if strings.IndexByte(pattern, 0) >= 0 {
		return "", nil, errors.New("glob pattern contains NUL byte")
	}
	if strings.HasPrefix(pattern, "/") || strings.HasPrefix(pattern, "\\") || filepath.IsAbs(pattern) || filepath.VolumeName(pattern) != "" {
		return "", nil, fmt.Errorf("glob pattern %q must be relative to project root", pattern)
	}
	pat := filepath.ToSlash(pattern)
	rawSegs := strings.Split(pat, "/")
	var segs []string
	for _, seg := range rawSegs {
		switch seg {
		case "", ".":
			continue
		case "..":
			return "", nil, fmt.Errorf("glob pattern %q escapes sandbox root", pattern)
		default:
			if seg != "**" {
				if _, err := path.Match(seg, ""); err != nil {
					return "", nil, fmt.Errorf("invalid glob pattern %q: %w", pattern, err)
				}
			}
			// Collapse consecutive ** segments to avoid redundant DP states.
			if seg == "**" && len(segs) > 0 && segs[len(segs)-1] == "**" {
				continue
			}
			segs = append(segs, seg)
		}
	}
	if len(segs) == 0 {
		return "", nil, errors.New("glob pattern is empty")
	}
	return strings.Join(segs, "/"), segs, nil
}

func matchGlobSegments(patSegs, pathSegs []string) bool {
	m, n := len(patSegs), len(pathSegs)
	next := make([]bool, n+1)
	cur := make([]bool, n+1)
	next[n] = true

	for i := m - 1; i >= 0; i-- {
		clear(cur)
		if patSegs[i] == "**" {
			cur[n] = next[n]
			for j := n - 1; j >= 0; j-- {
				cur[j] = next[j] || cur[j+1]
			}
		} else {
			for j := n - 1; j >= 0; j-- {
				if next[j+1] {
					ok, err := path.Match(patSegs[i], pathSegs[j])
					if err == nil && ok {
						cur[j] = true
					}
				}
			}
		}
		cur, next = next, cur
	}
	return next[0]
}
