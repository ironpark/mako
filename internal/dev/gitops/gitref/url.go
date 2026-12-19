// Package gitref provides lightweight, pure-Go Git URL parsing, .git/config
// remote extraction, worktree/HEAD inspection, checkpoint metadata, and line
// diffs without linking github.com/go-git/go-git/v5.
package gitref

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/ironpark/ggrep/regexp"
)

var scpLikePattern = regexp.MustCompile(`^[A-Za-z0-9._-]+@[A-Za-z0-9._-]+:[^\s]+$`)

// HTTPSCredential holds HTTP(S) basic-auth or token credentials for a git
// remote origin. When Username is empty, "x-access-token" is used.
type HTTPSCredential struct {
	Username string
	Password string
}

// HTTPSAuthRequest is the JSON payload carried by protocol.GitOpAuth.
type HTTPSAuthRequest struct {
	URL      string `json:"url,omitempty"`
	Username string `json:"username,omitempty"`
	Password string `json:"password"`
	Save     bool   `json:"save,omitempty"`
}

// parseEndpoint splits a git remote URL or SCP-like locator into its host
// (empty for local paths and file:// URLs) and path.
func parseEndpoint(raw string) (host, epPath string, ok bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", "", false
	}
	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil {
			return "", "", false
		}
		if strings.EqualFold(u.Scheme, "file") {
			return "", u.Path, true
		}
		return u.Hostname(), u.Path, true
	}
	// Windows drive path such as C:\repos\team\app or C:/repos/team/app.
	if len(s) >= 2 && s[1] == ':' && ((s[0] >= 'a' && s[0] <= 'z') || (s[0] >= 'A' && s[0] <= 'Z')) {
		return "", s, true
	}
	// SCP-like [user@]host:path (colon before any slash).
	if colon := strings.IndexByte(s, ':'); colon > 0 {
		before := s[:colon]
		if !strings.ContainsAny(before, `/\`) {
			if at := strings.LastIndexByte(before, '@'); at >= 0 {
				before = before[at+1:]
			}
			// Strip optional [ipv6] brackets if present.
			h := strings.TrimPrefix(strings.TrimSuffix(before, "]"), "[")
			return h, s[colon+1:], true
		}
	}
	return "", s, true
}

// URLOwner returns the user or organization a remote URL's repository is under,
// with the host that serves it (e.g. "github.com/ironpark"), or the parent
// folder alone for a local path.
func URLOwner(raw string) string {
	host, epPath, ok := parseEndpoint(raw)
	if !ok {
		return ""
	}
	parts := strings.FieldsFunc(epPath, func(r rune) bool { return r == '/' || r == '\\' })
	if len(parts) < 2 {
		return ""
	}
	owner := parts[len(parts)-2]
	if host == "" {
		return owner
	}
	return strings.ToLower(host) + "/" + owner
}

// URLRemote names the repository a remote URL is of in normalized lowercase
// "host/path" form without port, credentials, or ".git" suffix. Returns "" for
// local paths.
func URLRemote(raw string) string {
	host, epPath, ok := parseEndpoint(raw)
	if !ok || host == "" {
		return ""
	}
	p := strings.TrimSuffix(strings.Trim(epPath, "/"), ".git")
	if p == "" {
		return ""
	}
	return strings.ToLower(host + "/" + p)
}

// RepoPath returns the normalized lowercase host and repository path (without
// leading/trailing slashes or ".git") for a remote git URL.
func RepoPath(raw string) (host, repoPath string) {
	h, epPath, ok := parseEndpoint(raw)
	if !ok || h == "" {
		return "", ""
	}
	return strings.ToLower(h), strings.TrimSuffix(strings.Trim(epPath, "/"), ".git")
}

// IsGitURL reports whether raw looks like a remote git repository URL
// (https://, http://, ssh://, git://, file://, or SCP-style user@host:path).
func IsGitURL(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" || strings.HasPrefix(s, "-") || strings.ContainsAny(s, " \t\r\n") {
		return false
	}
	lower := strings.ToLower(s)
	if strings.HasPrefix(lower, "ext::") {
		return false
	}
	for _, scheme := range []string{"https://", "http://", "ssh://", "git://", "file://"} {
		if strings.HasPrefix(lower, scheme) {
			return len(s) > len(scheme)
		}
	}
	return scpLikePattern.MatchString(s)
}

// ParseGitURL validates a git URL and extracts its default repository folder
// name, owner ("host/owner"), and normalized remote ("host/owner/repo").
func ParseGitURL(raw string) (repoName, owner, remote string, err error) {
	s := strings.TrimSpace(raw)
	if !IsGitURL(s) {
		return "", "", "", fmt.Errorf("%q is not a valid git URL", s)
	}
	lower := strings.ToLower(s)
	var rawPath string
	if strings.HasPrefix(lower, "file://") {
		rawPath = strings.TrimPrefix(s, s[:len("file://")])
	} else {
		_, repoPath := RepoPath(s)
		rawPath = repoPath
		owner = URLOwner(s)
		remote = URLRemote(s)
	}
	trimmed := strings.TrimSuffix(strings.TrimRight(rawPath, "/\\"), ".git")
	if idx := strings.LastIndexAny(trimmed, "/\\"); idx >= 0 {
		repoName = trimmed[idx+1:]
	} else {
		repoName = trimmed
	}
	repoName = strings.TrimSpace(repoName)
	if repoName == "" || repoName == "." || repoName == ".." {
		return "", owner, remote, fmt.Errorf("could not determine repository name from %q", raw)
	}
	return repoName, owner, remote, nil
}

// HTTPSHost returns the normalized host (with non-default port, if any) of an
// HTTP or HTTPS git remote URL.
func HTTPSHost(rawURL string) string {
	_, host := parseHTTPOrigin(rawURL)
	return host
}

// HTTPSOrigin returns the normalized "scheme://host[:port]" origin of an HTTP
// or HTTPS git remote URL, omitting default ports (:443 for https, :80 for http).
func HTTPSOrigin(rawURL string) string {
	scheme, host := parseHTTPOrigin(rawURL)
	if scheme == "" || host == "" {
		return ""
	}
	return scheme + "://" + host
}

// IsHTTPURL reports whether rawURL is an http:// or https:// URL.
func IsHTTPURL(rawURL string) bool {
	return HTTPSOrigin(rawURL) != ""
}

func parseHTTPOrigin(rawURL string) (scheme, host string) {
	s := strings.TrimSpace(rawURL)
	if s == "" {
		return "", ""
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", ""
	}
	scheme = strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "http" {
		return "", ""
	}
	hostname := strings.ToLower(u.Hostname())
	if hostname == "" {
		return "", ""
	}
	port := u.Port()
	if (scheme == "https" && port == "443") || (scheme == "http" && port == "80") {
		port = ""
	}
	if port != "" {
		if strings.Contains(hostname, ":") {
			host = "[" + hostname + "]:" + port
		} else {
			host = hostname + ":" + port
		}
	} else {
		host = hostname
	}
	return scheme, host
}

// IsHTTPSAuthError reports whether a git stderr message indicates an HTTP(S)
// authentication failure where prompting for credentials can help.
func IsHTTPSAuthError(msg string) bool {
	s := strings.ToLower(strings.TrimSpace(msg))
	if s == "" {
		return false
	}
	for _, needle := range []string{
		"could not read username",
		"could not read password",
		"terminal prompts disabled",
		"authentication failed",
		"invalid username or password",
		"invalid username or token",
		"credentials rejected",
		"logon failed",
		"returned error: 401",
		"returned error: 403",
		"http 401",
		"http 403",
		"http basic: access denied",
	} {
		if strings.Contains(s, needle) {
			return true
		}
	}
	return false
}
