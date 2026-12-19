// Package pathscope says which folders hold which: the rule the window
// groups its sidebar's projects by and the daemon scopes its agents by, so
// the two agree. Paths are a node's, written with either separator.
package pathscope

import (
	"path"
	"strings"
)

// HasDotDot reports whether p (using either slash or backslash separators)
// contains any ".." path segment.
func HasDotDot(p string) bool {
	for seg := range strings.SplitSeq(strings.ReplaceAll(p, `\`, "/"), "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

// CleanRemote normalizes a remote node's path to forward slashes, cleans
// redundant separators and "." segments, and trims trailing slashes while
// preserving "/". Returns "" for "".
func CleanRemote(p string) string {
	if p == "" {
		return ""
	}
	s := strings.ReplaceAll(p, `\`, "/")
	s = path.Clean(s)
	if len(s) > 1 {
		s = strings.TrimRight(s, "/")
	}
	return s
}

// SameRemote reports whether two non-empty, dot-dot-free remote paths name the
// same normalized path.
func SameRemote(a, b string) bool {
	if a == "" || b == "" || HasDotDot(a) || HasDotDot(b) {
		return false
	}
	return CleanRemote(a) == CleanRemote(b)
}

// WithinRemote reports whether target lies at or inside base for two non-empty,
// dot-dot-free remote paths.
func WithinRemote(target, base string) bool {
	if target == "" || base == "" || HasDotDot(target) || HasDotDot(base) {
		return false
	}
	return Within(CleanRemote(target), CleanRemote(base))
}

// JoinRemote joins name onto dir using dir's path separator (`\` when dir uses
// backslashes exclusively, otherwise `/`).
func JoinRemote(dir, name string) string {
	sep := "/"
	if strings.Contains(dir, `\`) && !strings.Contains(dir, "/") {
		sep = `\`
	}
	return strings.TrimSuffix(dir, sep) + sep + name
}

// Within reports whether dir is root or a folder inside it.
func Within(dir, root string) bool {
	if dir == root {
		return true
	}
	if root == "" {
		return false
	}
	sep := "/"
	if strings.Contains(root, `\`) && !strings.Contains(root, "/") {
		sep = `\`
	}
	trimmed := strings.TrimSuffix(root, sep)
	if trimmed == "" {
		return strings.HasPrefix(dir, sep)
	}
	if dir == trimmed && trimmed[len(trimmed)-1] != ':' {
		return true
	}
	return len(dir) > len(trimmed) && dir[len(trimmed)] == sep[0] && strings.HasPrefix(dir, trimmed)
}

// Covers reports whether a project's folder loc holds a session working
// in dir, in the repository whose main work tree is repo ("" outside one).
// A folder holds the folders inside it, but not a repository of its own
// inside it, which a home folder or a workspace folder would otherwise
// take whole; a repository's folder holds its worktrees, wherever they
// are.
func Covers(loc, dir, repo string) bool {
	if repo == "" {
		return Within(dir, loc)
	}
	if repo == loc || (Within(repo, loc) && Within(loc, repo)) {
		return true
	}
	return Within(dir, loc) && Within(loc, repo)
}
