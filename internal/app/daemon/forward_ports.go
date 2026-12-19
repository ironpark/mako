package daemon

import (
	"context"
	"encoding/hex"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ironpark/ggrep/regexp"
	"github.com/ironpark/mako/internal/agent/procscope"
	"github.com/ironpark/mako/internal/agent/session"
	"github.com/ironpark/mako/internal/sys/procstat"
	"github.com/ironpark/mako/internal/wire/protocol"
)

type rawListeningPort struct {
	port    int
	host    string
	pid     int
	process string
}

type screenPortMatch struct {
	port int
	host string
	url  string
}

var screenLocalURLPattern = regexp.MustCompile(`(?i)\b(https?://(localhost|127(?:\.\d{1,3}){3}|0\.0\.0\.0|\[::1\]|\[::\]):(\d{1,5})(?:/[^\s"'<>)\]]*)?)`)

func (d *Daemon) detectSessionListeningPorts(ctx context.Context, s *session.Session) []*protocol.SessionListeningPort {
	if s == nil {
		return nil
	}
	deny := make(map[int]bool)
	for _, p := range d.sandboxDenyLoopbackPorts() {
		deny[p] = true
	}

	isDirectSSH := d.isLocalSSHSession(s.ID())
	var rawPorts []rawListeningPort
	if !isDirectSSH {
		scope, leader := s.ProcessScope()
		pids := procscope.Swept(scope, leader)
		if leader > 0 && !slices.Contains(pids, leader) {
			pids = append([]int{leader}, pids...)
		}
		if len(pids) > 0 {
			probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			rawPorts = discoverPIDListeningPorts(probeCtx, pids)
			cancel()
		}
	}

	var screenHits []screenPortMatch
	if captured, err := s.Capture(protocol.CaptureFormatText, false, true); err == nil && captured.GetText() != "" {
		screenHits = scanScreenListeningPorts(captured.GetText())
	}
	urlByPort := make(map[int]string, len(screenHits))
	for _, hit := range screenHits {
		if _, exists := urlByPort[hit.port]; !exists {
			urlByPort[hit.port] = hit.url
		}
	}

	seenPort := make(map[int]bool)
	var out []*protocol.SessionListeningPort
	for _, rp := range rawPorts {
		if rp.port <= 0 || rp.port > 65535 || deny[rp.port] || seenPort[rp.port] {
			continue
		}
		seenPort[rp.port] = true
		procName := rp.process
		if procName == "" && rp.pid > 0 {
			if st, ok := procstat.Read(rp.pid); ok {
				procName = st.Base()
			}
		}
		host := normalizeListenHost(rp.host)
		out = append(out, &protocol.SessionListeningPort{
			Port:    int32(rp.port),
			Host:    host,
			Pid:     int32(rp.pid),
			Process: procName,
			Source:  "process",
			Url:     urlByPort[rp.port],
		})
	}

	var reachableScreen, otherScreen []*protocol.SessionListeningPort
	for _, hit := range screenHits {
		if hit.port <= 0 || hit.port > 65535 || deny[hit.port] || seenPort[hit.port] {
			continue
		}
		seenPort[hit.port] = true
		entry := &protocol.SessionListeningPort{
			Port:   int32(hit.port),
			Host:   normalizeListenHost(hit.host),
			Source: "screen",
			Url:    hit.url,
		}
		if !isDirectSSH && probeLocalLoopbackListening(ctx, hit.port) {
			reachableScreen = append(reachableScreen, entry)
		} else {
			otherScreen = append(otherScreen, entry)
		}
	}
	out = append(out, reachableScreen...)
	out = append(out, otherScreen...)
	return out
}

func probeLocalLoopbackListening(ctx context.Context, port int) bool {
	dialCtx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	var dialer net.Dialer
	for _, host := range []string{"127.0.0.1", "::1"} {
		conn, err := dialer.DialContext(dialCtx, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
		if err == nil {
			_ = conn.Close()
			return true
		}
	}
	return false
}

func normalizeListenHost(host string) string {
	h := strings.TrimSpace(host)
	h = strings.TrimPrefix(h, "[")
	h = strings.TrimSuffix(h, "]")
	switch h {
	case "", "*", "0.0.0.0", "::":
		return "127.0.0.1"
	default:
		return h
	}
}

// scanScreenListeningPorts extracts http(s)://(localhost|127.0.0.1|[::1]):<port>
// URLs from terminal screen text, returning the most recently printed ports
// first so active dev servers win over older scrollback output.
func scanScreenListeningPorts(text string) []screenPortMatch {
	matches := screenLocalURLPattern.FindAllStringSubmatch(text, -1)
	if len(matches) == 0 {
		return nil
	}
	seen := make(map[int]bool, len(matches))
	out := make([]screenPortMatch, 0, len(matches))
	for i := len(matches) - 1; i >= 0; i-- {
		m := matches[i]
		if len(m) < 4 {
			continue
		}
		port, err := strconv.Atoi(m[3])
		if err != nil || port <= 0 || port > 65535 || seen[port] {
			continue
		}
		seen[port] = true
		rawURL := strings.TrimRight(m[1], ".,;:!)")
		out = append(out, screenPortMatch{
			port: port,
			host: normalizeListenHost(m[2]),
			url:  rawURL,
		})
	}
	return out
}

// parseLsofFieldOutput parses `lsof -Pan -iTCP -sTCP:LISTEN -F pcn` output.
func parseLsofFieldOutput(out string, allowedPIDs map[int]bool) []rawListeningPort {
	var (
		curPID  int
		curProc string
		res     []rawListeningPort
	)
	for line := range strings.SplitSeq(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if len(line) < 2 {
			continue
		}
		tag, val := line[0], line[1:]
		switch tag {
		case 'p':
			pid, err := strconv.Atoi(val)
			if err != nil {
				curPID = 0
				curProc = ""
				continue
			}
			curPID = pid
			curProc = ""
		case 'c':
			curProc = val
		case 'n':
			if curPID <= 0 || (len(allowedPIDs) > 0 && !allowedPIDs[curPID]) {
				continue
			}
			host, port, ok := splitListenHostPort(val)
			if !ok {
				continue
			}
			res = append(res, rawListeningPort{
				port:    port,
				host:    host,
				pid:     curPID,
				process: curProc,
			})
		}
	}
	return res
}

// parseWindowsNetstatOutput parses `netstat -ano` TCP listener lines on Windows.
func parseWindowsNetstatOutput(out string, allowedPIDs map[int]bool) []rawListeningPort {
	var res []rawListeningPort
	for line := range strings.SplitSeq(out, "\n") {
		fields := strings.Fields(line)
		// TCP  127.0.0.1:3000  0.0.0.0:0  LISTENING  1234
		if len(fields) < 5 || !strings.EqualFold(fields[0], "TCP") || !strings.EqualFold(fields[3], "LISTENING") {
			continue
		}
		pid, err := strconv.Atoi(fields[4])
		if err != nil || pid <= 0 {
			continue
		}
		if len(allowedPIDs) > 0 && !allowedPIDs[pid] {
			continue
		}
		host, port, ok := splitListenHostPort(fields[1])
		if !ok {
			continue
		}
		res = append(res, rawListeningPort{
			port: port,
			host: host,
			pid:  pid,
		})
	}
	return res
}

func splitListenHostPort(addr string) (string, int, bool) {
	addr = strings.TrimSpace(addr)
	if idx := strings.Index(addr, "->"); idx >= 0 {
		addr = addr[:idx]
	}
	// Handle "*:8080" from lsof as well as "[::1]:8080" and "127.0.0.1:8080".
	if strings.HasPrefix(addr, "*:") {
		p, err := strconv.Atoi(addr[2:])
		if err != nil || p <= 0 || p > 65535 {
			return "", 0, false
		}
		return "127.0.0.1", p, true
	}
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		// IPv6 without brackets in some netstat outputs, e.g. :::8080 or ::1:8080
		lastColon := strings.LastIndexByte(addr, ':')
		if lastColon <= 0 {
			return "", 0, false
		}
		host = addr[:lastColon]
		portStr = addr[lastColon+1:]
	}
	p, err := strconv.Atoi(portStr)
	if err != nil || p <= 0 || p > 65535 {
		return "", 0, false
	}
	return normalizeListenHost(host), p, true
}

// parseProcNetTCP parses Linux /proc/net/tcp or /proc/net/tcp6 contents and
// matches LISTEN (state "0A") sockets whose inode appears in inodeToPID.
func parseProcNetTCP(content string, inodeToPID map[string]int) []rawListeningPort {
	var res []rawListeningPort
	first := true
	for line := range strings.SplitSeq(content, "\n") {
		if first {
			first = false
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 10 {
			continue
		}
		// State 0A == TCP_LISTEN.
		if !strings.EqualFold(fields[3], "0A") {
			continue
		}
		inode := fields[9]
		if inode == "" || inode == "0" {
			continue
		}
		pid, ok := inodeToPID[inode]
		if !ok {
			continue
		}
		host, port, ok := decodeProcNetAddr(fields[1])
		if !ok {
			continue
		}
		res = append(res, rawListeningPort{
			port: port,
			host: host,
			pid:  pid,
		})
	}
	return res
}

func decodeProcNetAddr(localAddr string) (string, int, bool) {
	ipHex, portHex, ok := strings.Cut(localAddr, ":")
	if !ok {
		return "", 0, false
	}
	port64, err := strconv.ParseUint(portHex, 16, 16)
	if err != nil || port64 == 0 || port64 > 65535 {
		return "", 0, false
	}
	raw, err := hex.DecodeString(ipHex)
	if err != nil {
		return "", 0, false
	}
	switch len(raw) {
	case 4:
		ip := net.IPv4(raw[3], raw[2], raw[1], raw[0])
		return normalizeListenHost(ip.String()), int(port64), true
	case 16:
		var ip [16]byte
		for w := range 4 {
			base := w * 4
			ip[base+0] = raw[base+3]
			ip[base+1] = raw[base+2]
			ip[base+2] = raw[base+1]
			ip[base+3] = raw[base+0]
		}
		return normalizeListenHost(net.IP(ip[:]).String()), int(port64), true
	default:
		return "", 0, false
	}
}
