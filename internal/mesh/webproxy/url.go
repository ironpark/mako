// Package webproxy provides an in-process authenticated HTTP/WebSocket/CONNECT
// proxy, synthetic node loopback authority mapping (n-<slug>.localhost), and
// credential-stripping URL sanitization for Mako's in-app browser.
package webproxy

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"

	"github.com/ironpark/mako/internal/mesh/openforward"
)

const (
	syntheticPrefix = "n-"
	syntheticSuffix = ".localhost"
)

// NodeSlug returns a deterministic, DNS-label-safe, collision-resistant slug
// for nodeID. An empty nodeID maps to "local".
func NodeSlug(nodeID string) string {
	trimmed := strings.TrimSpace(nodeID)
	if trimmed == "" {
		return "local"
	}
	sum := sha256.Sum256([]byte(trimmed))
	hash := hex.EncodeToString(sum[:4]) // 8 hex chars

	var b strings.Builder
	prevDash := false
	for i := 0; i < len(trimmed) && b.Len() < 16; i++ {
		c := trimmed[i]
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
			b.WriteByte(c)
			prevDash = false
		case c >= 'A' && c <= 'Z':
			b.WriteByte(c - 'A' + 'a')
			prevDash = false
		default:
			if b.Len() > 0 && !prevDash {
				b.WriteByte('-')
				prevDash = true
			}
		}
	}
	prefix := strings.Trim(b.String(), "-")
	if prefix == "" {
		return hash
	}
	return prefix + "-" + hash
}

// SyntheticHost returns the synthetic loopback hostname for nodeID
// (n-<slug>.localhost), which routes through WebView proxyConfigurations on
// macOS (unlike literal localhost/127.0.0.1/[::1]), keeps isSecureContext true,
// and isolates cookies/storage per node by Origin.
func SyntheticHost(nodeID string) string {
	return syntheticPrefix + NodeSlug(nodeID) + syntheticSuffix
}

// CanonicalHost normalizes a hostname for comparison (lowercase, trimmed,
// trailing dot stripped, IPv6 brackets removed).
func CanonicalHost(host string) string {
	h := strings.TrimSpace(host)
	h = strings.TrimPrefix(h, "[")
	h = strings.TrimSuffix(h, "]")
	h = strings.TrimSuffix(h, ".")
	return strings.ToLower(h)
}

// IsSyntheticHost reports whether host has the n-<slug>.localhost form.
func IsSyntheticHost(host string) bool {
	h := CanonicalHost(host)
	if !strings.HasPrefix(h, syntheticPrefix) || !strings.HasSuffix(h, syntheticSuffix) {
		return false
	}
	slug := strings.TrimSuffix(strings.TrimPrefix(h, syntheticPrefix), syntheticSuffix)
	return slug != "" && !strings.Contains(slug, ".")
}

// MatchesSyntheticHost reports whether host is the exact synthetic hostname
// assigned to nodeID.
func MatchesSyntheticHost(host, nodeID string) bool {
	return CanonicalHost(host) == SyntheticHost(nodeID)
}

// IsLiteralLoopback reports whether host is a literal loopback or unspecified
// address (localhost, 127.0.0.0/8, ::1, 0.0.0.0, ::, or non-synthetic
// *.localhost, or integer/hex/octal IPv4 loopback forms).
func IsLiteralLoopback(host string) bool {
	h := CanonicalHost(host)
	if h == "" {
		return false
	}
	if IsSyntheticHost(h) {
		return false
	}
	if openforward.IsLoopbackHost(h) {
		return true
	}
	// Catch numeric/shorthand IPv4 loopback forms (e.g. 127.1, 0x7f000001,
	// 2130706433, 0177.0.0.1) that browsers normalize to 127.x.x.x.
	if ip, ok := parseLegacyIPv4(h); ok {
		return ip.IsLoopback() || ip.IsUnspecified()
	}
	return false
}

// parseLegacyIPv4 parses non-canonical IPv4 literals (hex/octal/shorthand)
// using BSD inet_aton rules so loopback checks cannot be bypassed.
func parseLegacyIPv4(s string) (net.IP, bool) {
	if s == "" || strings.Contains(s, ":") {
		return nil, false
	}
	parts := strings.Split(s, ".")
	if len(parts) < 1 || len(parts) > 4 {
		return nil, false
	}
	vals := make([]uint64, len(parts))
	for i, p := range parts {
		if p == "" {
			return nil, false
		}
		v, err := strconv.ParseUint(p, 0, 32)
		if err != nil {
			return nil, false
		}
		vals[i] = v
	}
	var addr uint32
	switch len(vals) {
	case 1:
		addr = uint32(vals[0])
	case 2:
		if vals[0] > 0xff || vals[1] > 0xffffff {
			return nil, false
		}
		addr = uint32(vals[0]<<24 | vals[1])
	case 3:
		if vals[0] > 0xff || vals[1] > 0xff || vals[2] > 0xffff {
			return nil, false
		}
		addr = uint32(vals[0]<<24 | vals[1]<<16 | vals[2])
	case 4:
		for _, v := range vals {
			if v > 0xff {
				return nil, false
			}
		}
		addr = uint32(vals[0]<<24 | vals[1]<<16 | vals[2]<<8 | vals[3])
	}
	return net.IPv4(byte(addr>>24), byte(addr>>16), byte(addr>>8), byte(addr)), true
}

// MapToSynthetic rewrites a loopback http(s)/ws(s) URL to nodeID's synthetic
// authority n-<slug>.localhost[:port]. Non-loopback URLs and URLs already using
// nodeID's synthetic host are returned unchanged with rewritten=false.
func MapToSynthetic(rawURL, nodeID string) (mapped string, rewritten bool, err error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return "", false, fmt.Errorf("empty URL")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", false, err
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "http", "https", "ws", "wss":
	default:
		return trimmed, false, nil
	}
	host := u.Hostname()
	if host == "" {
		return "", false, fmt.Errorf("URL %q has no host", rawURL)
	}
	target := SyntheticHost(nodeID)
	if CanonicalHost(host) == target {
		return u.String(), false, nil
	}
	if !IsLiteralLoopback(host) {
		return u.String(), false, nil
	}
	if port := u.Port(); port != "" {
		u.Host = net.JoinHostPort(target, port)
	} else {
		u.Host = target
	}
	return u.String(), true, nil
}

// NormalizeAddressInput turns user-entered address bar text into an http(s) URL.
// Bare hosts like "localhost:3000" or "example.com" default to http:// for
// loopback hosts and https:// for non-loopback hosts.
func NormalizeAddressInput(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", fmt.Errorf("empty address")
	}
	if !strings.Contains(s, "://") {
		probe := "http://" + s
		u, err := url.Parse(probe)
		if err != nil || u.Hostname() == "" {
			return "", fmt.Errorf("invalid address %q", raw)
		}
		h := u.Hostname()
		if IsLiteralLoopback(h) || IsSyntheticHost(h) {
			s = "http://" + s
		} else {
			s = "https://" + s
		}
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", err
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
		if u.Hostname() == "" {
			return "", fmt.Errorf("URL %q has no host", raw)
		}
		return u.String(), nil
	default:
		return "", fmt.Errorf("unsupported URL scheme %q", u.Scheme)
	}
}

// sensitiveParamNames are query/fragment parameter keys stripped when saving
// browser tabs to local disk so credentials and OAuth tokens are never persisted.
var sensitiveParamNames = map[string]bool{
	"access_token":         true,
	"api_key":              true,
	"apikey":               true,
	"auth":                 true,
	"auth_token":           true,
	"bearer":               true,
	"client_secret":        true,
	"code":                 true,
	"cookie":               true,
	"credential":           true,
	"credentials":          true,
	"id_token":             true,
	"jwt":                  true,
	"key":                  true,
	"nonce":                true,
	"oauth_token":          true,
	"oauth_verifier":       true,
	"pass":                 true,
	"passwd":               true,
	"password":             true,
	"private_key":          true,
	"pwd":                  true,
	"refresh_token":        true,
	"secret":               true,
	"session":              true,
	"session_id":           true,
	"sessionid":            true,
	"sid":                  true,
	"sig":                  true,
	"signature":            true,
	"state":                true,
	"token":                true,
	"x-amz-credential":     true,
	"x-amz-security-token": true,
	"x-amz-signature":      true,
}

func isSensitiveParam(k string) bool {
	lk := strings.ToLower(strings.TrimSpace(k))
	if sensitiveParamNames[lk] {
		return true
	}
	for _, needle := range []string{"token", "secret", "password", "passwd", "apikey", "api_key", "credential", "signature", "auth"} {
		if strings.Contains(lk, needle) {
			return true
		}
	}
	return false
}

// SanitizeURLForPersistence strips userinfo credentials and sensitive query or
// OAuth fragment parameters from rawURL before writing local browser tab state.
// Only http and https URLs with a non-empty host are accepted.
func SanitizeURLForPersistence(rawURL string) (string, bool) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return "", false
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", false
	}
	if u.Hostname() == "" {
		return "", false
	}
	// Always remove embedded credentials (user:pass@host).
	u.User = nil

	if u.RawQuery != "" {
		q, err := url.ParseQuery(u.RawQuery)
		if err != nil {
			// Unparseable query string might hide credentials; drop it safely.
			u.RawQuery = ""
		} else {
			for k := range q {
				if isSensitiveParam(k) {
					q.Del(k)
				}
			}
			u.RawQuery = q.Encode()
		}
	}

	if u.Fragment != "" && strings.Contains(u.Fragment, "=") {
		if fq, err := url.ParseQuery(u.Fragment); err == nil {
			stripped := false
			for k := range fq {
				if isSensitiveParam(k) {
					fq.Del(k)
					stripped = true
				}
			}
			if stripped {
				u.Fragment = fq.Encode()
			}
		}
	}

	return u.String(), true
}
