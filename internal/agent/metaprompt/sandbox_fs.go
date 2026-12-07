package metaprompt

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// ReadSandboxedFile reads up to maxBytes of the regular file at rel inside root.
// It rejects empty paths, absolute paths, NUL bytes, parent traversal, symlinks
// escaping root, and non-regular files (directories, FIFOs, devices, sockets),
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
	if maxBytes <= 0 {
		maxBytes = DefaultFSReadMaxBytes
	} else if maxBytes > MaxFSReadBytes {
		maxBytes = MaxFSReadBytes
	}

	joined := filepath.Join(realRoot, cleanRel)
	if _, err := os.Lstat(joined); err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(joined)
	if err != nil {
		return "", err
	}
	if !isWithinRoot(realRoot, resolved) {
		return "", fmt.Errorf("path %q escapes sandbox root", rel)
	}
	// Stat the resolved path before opening so FIFOs/devices never block Open.
	before, err := os.Lstat(resolved)
	if err != nil {
		return "", err
	}
	if !before.Mode().IsRegular() {
		return "", fmt.Errorf("path %q is not a regular file", filepath.ToSlash(cleanRel))
	}

	relResolved, err := filepath.Rel(realRoot, resolved)
	if err != nil || relResolved == "." || relResolved == ".." || strings.HasPrefix(relResolved, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes sandbox root", rel)
	}

	rootFS, err := os.OpenRoot(realRoot)
	if err != nil {
		return "", err
	}
	defer rootFS.Close()

	f, err := rootFS.Open(relResolved)
	if err != nil {
		return "", err
	}
	defer f.Close()

	after, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !after.Mode().IsRegular() || !os.SameFile(before, after) {
		return "", fmt.Errorf("path %q changed while opening", filepath.ToSlash(cleanRel))
	}

	data, err := io.ReadAll(io.LimitReader(f, int64(maxBytes)))
	if err != nil {
		return "", err
	}
	return string(data), nil
}

// GlobSandboxed finds regular files inside root matching pattern (supporting *,
// ?, [...], and recursive ** segments). It never follows symlinks outside root,
// skips .git unless pattern explicitly starts with .git, and returns sorted
// slash-separated relative paths capped at MaxFSGlobResults.
func GlobSandboxed(root, pattern string) ([]string, error) {
	realRoot, err := resolveSandboxRoot(root)
	if err != nil {
		return nil, err
	}
	pat, patSegs, err := normalizeGlobPattern(pattern)
	if err != nil {
		return nil, err
	}
	allowGit := pat == ".git" || strings.HasPrefix(pat, ".git/")

	matches := []string{}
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
		relFS, err := filepath.Rel(realRoot, fullPath)
		if err != nil {
			return nil
		}
		relSlash := filepath.ToSlash(relFS)

		if d.IsDir() {
			if d.Name() == ".git" && !allowGit {
				return filepath.SkipDir
			}
			return nil
		}

		if d.Type()&fs.ModeSymlink != 0 {
			resolved, err := filepath.EvalSymlinks(fullPath)
			if err != nil || !isWithinRoot(realRoot, resolved) {
				return nil
			}
			info, err := os.Lstat(resolved)
			if err != nil || !info.Mode().IsRegular() {
				return nil
			}
		} else if !d.Type().IsRegular() {
			return nil
		}

		if matchGlobSegments(patSegs, strings.Split(relSlash, "/")) {
			matches = append(matches, relSlash)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.Sort(matches)
	if len(matches) > MaxFSGlobResults {
		matches = matches[:MaxFSGlobResults]
	}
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
	for _, seg := range strings.FieldsFunc(rel, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == ".." {
			return "", fmt.Errorf("path %q escapes sandbox root", rel)
		}
	}
	clean := filepath.Clean(filepath.FromSlash(rel))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path %q escapes sandbox root", rel)
	}
	return clean, nil
}

func isWithinRoot(root, target string) bool {
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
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
