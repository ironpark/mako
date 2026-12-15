package config

import (
	"fmt"
	"net"
	"path"
	"strconv"
	"strings"
)

// LoopbackHost reports whether host is "localhost" or a loopback IP literal.
func LoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// CheckAHPListen validates an AHP TCP listen address against allowRemote.
// Without allowRemote, the host must be localhost or a loopback IP (ports 0..65535).
// With allowRemote, the port must be fixed (1..65535) and the host may also be
// a single global-unicast IP address (never 0.0.0.0, ::, multicast, or a DNS name).
func CheckAHPListen(addr string, allowRemote bool) error {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("ahp: listen %q: %w", addr, err)
	}
	n, perr := strconv.Atoi(port)
	if allowRemote {
		if perr != nil || n < 1 || n > 65535 {
			return fmt.Errorf("ahp: listen %q needs a fixed port from 1 to 65535 with ahp.allow_remote", addr)
		}
	} else if perr != nil || n < 0 || n > 65535 {
		return fmt.Errorf("ahp: listen %q has invalid port %q", addr, port)
	}
	if LoopbackHost(host) {
		return nil
	}
	if !allowRemote {
		return fmt.Errorf("ahp: listen %q is not a loopback address (set ahp.allow_remote to listen on another address)", addr)
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsGlobalUnicast() {
		return fmt.Errorf("ahp: listen %q must be one IP address of this machine, not every interface or a host name", addr)
	}
	return nil
}

// ParseAHPOriginPattern validates and normalizes one AHP browser origin pattern
// (http:// or https:// followed by a path.Match host[:port] pattern such as
// "http://localhost:*" or "http://127.0.0.1:*").
func ParseAHPOriginPattern(s string) (scheme, hostPat string, err error) {
	rawScheme, rest, ok := strings.Cut(s, "://")
	if !ok {
		return "", "", fmt.Errorf("ahp: origin %q must include scheme (http:// or https://)", s)
	}
	scheme = strings.ToLower(rawScheme)
	if scheme != "http" && scheme != "https" {
		return "", "", fmt.Errorf("ahp: origin %q has unsupported scheme %q", s, scheme)
	}
	if rest == "" || strings.ContainsAny(rest, `/?#@\`) {
		return "", "", fmt.Errorf("ahp: origin %q must be scheme://host[:port]", s)
	}
	hostPat = strings.ToLower(rest)
	if strings.ContainsAny(hostPat, "[]") {
		if !strings.HasPrefix(hostPat, "[") {
			return "", "", fmt.Errorf("ahp: bad origin pattern %q: unexpected bracket", s)
		}
		closeIdx := strings.IndexByte(hostPat, ']')
		if closeIdx <= 1 {
			return "", "", fmt.Errorf("ahp: bad origin pattern %q: invalid IPv6 host", s)
		}
		ipLit := hostPat[1:closeIdx]
		if net.ParseIP(ipLit) == nil || !strings.Contains(ipLit, ":") {
			return "", "", fmt.Errorf("ahp: bad origin pattern %q: invalid IPv6 host %q", s, ipLit)
		}
		suffix := hostPat[closeIdx+1:]
		if strings.ContainsAny(suffix, "[]") || (suffix != "" && !strings.HasPrefix(suffix, ":")) {
			return "", "", fmt.Errorf("ahp: bad origin pattern %q: invalid port suffix %q", s, suffix)
		}
		// Escape IPv6 brackets so path.Match matches them literally instead of
		// treating [...] as a character-class expression.
		hostPat = `\[` + ipLit + `\]` + suffix
	}
	if _, merr := path.Match(hostPat, ""); merr != nil {
		return "", "", fmt.Errorf("ahp: bad origin pattern %q: %w", s, merr)
	}
	return scheme, hostPat, nil
}
