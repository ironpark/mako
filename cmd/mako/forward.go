package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/sys/accept"
	"github.com/ironpark/mako/internal/sys/makoenv"
	"github.com/ironpark/mako/internal/sys/safeexec"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
	"github.com/ironpark/mako/pkg/fsutil"
)

const forwardCmdUsage = `Usage:
  mako forward [-node <node>] [-session <id>] [-L <spec>...] [-R <spec>...] [-port <port>] [--auto] [--open] [--no-reconnect] [--json] [<node-or-session>]
  mako forward -L 0:<http-port> --portal <reviewer> <node>
  mako forward ssh-agent [-node <node>] [--no-reconnect] [--json] <session-id>

Forward TCP ports or Unix domain sockets in either direction, auto-detect a
session's listening port and open it locally, or attach your local SSH agent
to an already-running remote terminal session without restarting shells.

--portal starts the separately installed Portal CLI for one loopback HTTP
forward. It publishes a hidden HTTPS endpoint requiring a reviewer credential.
Use portal auth issue in a private terminal with the printed identity path.

Specs (-L <local>:<remote>, -R <remote>:<local>):
  8080:8080                        TCP loopback port to TCP loopback port
  8080:127.0.0.1:3000              local TCP port to remote host:port
  127.0.0.1:8080:127.0.0.1:3000    explicit bind address and target host:port
  /tmp/a.sock:/var/run/docker.sock Unix domain socket to Unix domain socket
  2375:/var/run/docker.sock        TCP loopback port to Unix domain socket
  /tmp/pg.sock:127.0.0.1:5432      Unix domain socket to TCP host:port
`

type stringSliceFlag []string

func (s *stringSliceFlag) String() string { return strings.Join(*s, ",") }
func (s *stringSliceFlag) Set(v string) error {
	*s = append(*s, v)
	return nil
}

type forwardEndpoint struct {
	host     string
	port     int
	unixPath string
}

func (e forwardEndpoint) isUnix() bool { return e.unixPath != "" }

func (e forwardEndpoint) String() string {
	if e.isUnix() {
		return e.unixPath
	}
	h := cmp.Or(e.host, "127.0.0.1")
	return net.JoinHostPort(h, strconv.Itoa(e.port))
}

type forwardSpec struct {
	raw    string
	listen forwardEndpoint
	dial   forwardEndpoint
}

func isCLILocalhostName(host string) bool {
	h := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	return h == "localhost" || strings.HasSuffix(h, ".localhost")
}

func isCLILoopbackHost(host string) bool {
	h := strings.TrimSpace(host)
	if h == "" || isCLILocalhostName(h) {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// splitForwardTokens splits spec on ':' outside '[...]' IPv6 brackets.
func splitForwardTokens(spec string) ([]string, error) {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return nil, errors.New("empty forward spec")
	}
	var tokens []string
	inBracket := false
	start := 0
	for i := 0; i < len(spec); i++ {
		switch spec[i] {
		case '[':
			if inBracket {
				return nil, fmt.Errorf("invalid bracket in forward spec %q", spec)
			}
			inBracket = true
		case ']':
			if !inBracket {
				return nil, fmt.Errorf("unmatched ']' in forward spec %q", spec)
			}
			inBracket = false
		case ':':
			if !inBracket {
				tokens = append(tokens, spec[start:i])
				start = i + 1
			}
		}
	}
	if inBracket {
		return nil, fmt.Errorf("unclosed '[' in forward spec %q", spec)
	}
	tokens = append(tokens, spec[start:])
	return tokens, nil
}

func isUnixEndpointToken(tok string) bool {
	tok = strings.TrimSpace(tok)
	if tok == "" {
		return false
	}
	if strings.HasPrefix(tok, "[") {
		return false
	}
	return strings.Contains(tok, "/") || strings.Contains(tok, `\`) || strings.HasPrefix(tok, "~") || strings.HasSuffix(tok, ".sock")
}

func unbracketHostDefault(h, emptyDefault string) (string, error) {
	h = strings.TrimSpace(h)
	if strings.HasPrefix(h, "[") {
		if !strings.HasSuffix(h, "]") {
			return "", fmt.Errorf("invalid bracketed host %q", h)
		}
		inner := strings.TrimSpace(h[1 : len(h)-1])
		if inner == "" {
			return "", errors.New("empty bracketed host")
		}
		return inner, nil
	}
	if strings.Contains(h, "]") {
		return "", fmt.Errorf("invalid bracketed host %q", h)
	}
	if h == "" {
		return emptyDefault, nil
	}
	return h, nil
}

func parseForwardPort(raw string, allowZero bool) (int, error) {
	p, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return 0, fmt.Errorf("invalid TCP port %q", raw)
	}
	if allowZero && p == 0 {
		return 0, nil
	}
	if p <= 0 || p > 65535 {
		return 0, fmt.Errorf("TCP port %d out of range (1..65535)", p)
	}
	return p, nil
}

func checkUnixTokenChars(raw string) error {
	if len(raw) > 1024 {
		return errors.New("unix socket path is too long")
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < 0x20 || raw[i] == 0x7f {
			return errors.New("unix socket path contains control characters")
		}
	}
	return nil
}

func normalizeLocalUnixPath(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("empty unix socket path")
	}
	if err := checkUnixTokenChars(trimmed); err != nil {
		return "", err
	}
	p := fsutil.ExpandHome(trimmed)
	if p == "" {
		return "", errors.New("empty unix socket path")
	}
	if err := checkUnixTokenChars(p); err != nil {
		return "", err
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	return filepath.Clean(abs), nil
}

func normalizeRemoteUnixPath(raw string) (string, error) {
	p := strings.TrimSpace(raw)
	if p == "" {
		return "", errors.New("empty remote unix socket path")
	}
	if err := checkUnixTokenChars(p); err != nil {
		return "", err
	}
	if !strings.HasPrefix(p, "/") && !strings.HasPrefix(p, "~/") && !strings.HasPrefix(p, `~\`) {
		return "", fmt.Errorf("remote unix socket path %q must be absolute (or start with ~/)", raw)
	}
	return p, nil
}

// parseForwardSpec parses a -L (<local-listen>:<remote-dial>) or -R
// (<remote-listen>:<local-dial>) forwarding specification.
func parseForwardSpec(raw string, localListen bool) (forwardSpec, error) {
	tokens, err := splitForwardTokens(raw)
	if err != nil {
		return forwardSpec{}, err
	}
	normUnix := func(tok string, isLocal bool) (forwardEndpoint, error) {
		if isLocal {
			p, err := normalizeLocalUnixPath(tok)
			if err != nil {
				return forwardEndpoint{}, err
			}
			return forwardEndpoint{unixPath: p}, nil
		}
		p, err := normalizeRemoteUnixPath(tok)
		if err != nil {
			return forwardEndpoint{}, err
		}
		return forwardEndpoint{unixPath: p}, nil
	}

	var listenEp, dialEp forwardEndpoint
	switch len(tokens) {
	case 1:
		if isUnixEndpointToken(tokens[0]) {
			return forwardSpec{}, fmt.Errorf("forward spec %q needs both source and target endpoints", raw)
		}
		p, err := parseForwardPort(tokens[0], false)
		if err != nil {
			return forwardSpec{}, fmt.Errorf("invalid forward spec %q: %w", raw, err)
		}
		listenEp = forwardEndpoint{host: "127.0.0.1", port: p}
		dialEp = forwardEndpoint{host: "", port: p}

	case 2:
		if isUnixEndpointToken(tokens[0]) {
			listenEp, err = normUnix(tokens[0], localListen)
		} else {
			p, perr := parseForwardPort(tokens[0], true)
			err = perr
			listenEp = forwardEndpoint{host: "127.0.0.1", port: p}
		}
		if err != nil {
			return forwardSpec{}, fmt.Errorf("invalid forward spec %q: %w", raw, err)
		}
		if isUnixEndpointToken(tokens[1]) {
			dialEp, err = normUnix(tokens[1], !localListen)
		} else {
			p, perr := parseForwardPort(tokens[1], false)
			err = perr
			dialEp = forwardEndpoint{host: "", port: p}
		}
		if err != nil {
			return forwardSpec{}, fmt.Errorf("invalid forward spec %q: %w", raw, err)
		}

	case 3:
		switch {
		case isUnixEndpointToken(tokens[2]) && !isUnixEndpointToken(tokens[0]):
			// <bind_host>:<bind_port>:<unix_path>
			h, herr := unbracketHostDefault(tokens[0], "127.0.0.1")
			if herr != nil {
				return forwardSpec{}, fmt.Errorf("invalid forward spec %q: %w", raw, herr)
			}
			p, perr := parseForwardPort(tokens[1], true)
			if perr != nil {
				return forwardSpec{}, fmt.Errorf("invalid forward spec %q: %w", raw, perr)
			}
			listenEp = forwardEndpoint{host: h, port: p}
			dialEp, err = normUnix(tokens[2], !localListen)
			if err != nil {
				return forwardSpec{}, fmt.Errorf("invalid forward spec %q: %w", raw, err)
			}
		case isUnixEndpointToken(tokens[0]) && !isUnixEndpointToken(tokens[2]):
			// <unix_path>:<target_host>:<target_port>
			listenEp, err = normUnix(tokens[0], localListen)
			if err != nil {
				return forwardSpec{}, fmt.Errorf("invalid forward spec %q: %w", raw, err)
			}
			h, herr := unbracketHostDefault(tokens[1], "")
			if herr != nil {
				return forwardSpec{}, fmt.Errorf("invalid forward spec %q: %w", raw, herr)
			}
			p, perr := parseForwardPort(tokens[2], false)
			if perr != nil {
				return forwardSpec{}, fmt.Errorf("invalid forward spec %q: %w", raw, perr)
			}
			dialEp = forwardEndpoint{host: h, port: p}
		default:
			// <bind_port>:<target_host>:<target_port>
			lp, perr := parseForwardPort(tokens[0], true)
			if perr != nil {
				return forwardSpec{}, fmt.Errorf("invalid forward spec %q: %w", raw, perr)
			}
			h, herr := unbracketHostDefault(tokens[1], "")
			if herr != nil {
				return forwardSpec{}, fmt.Errorf("invalid forward spec %q: %w", raw, herr)
			}
			dp, dperr := parseForwardPort(tokens[2], false)
			if dperr != nil {
				return forwardSpec{}, fmt.Errorf("invalid forward spec %q: %w", raw, dperr)
			}
			listenEp = forwardEndpoint{host: "127.0.0.1", port: lp}
			dialEp = forwardEndpoint{host: h, port: dp}
		}

	case 4:
		lh, herr := unbracketHostDefault(tokens[0], "127.0.0.1")
		if herr != nil {
			return forwardSpec{}, fmt.Errorf("invalid forward spec %q: %w", raw, herr)
		}
		lp, lperr := parseForwardPort(tokens[1], true)
		if lperr != nil {
			return forwardSpec{}, fmt.Errorf("invalid forward spec %q: %w", raw, lperr)
		}
		dh, dherr := unbracketHostDefault(tokens[2], "")
		if dherr != nil {
			return forwardSpec{}, fmt.Errorf("invalid forward spec %q: %w", raw, dherr)
		}
		dp, dperr := parseForwardPort(tokens[3], false)
		if dperr != nil {
			return forwardSpec{}, fmt.Errorf("invalid forward spec %q: %w", raw, dperr)
		}
		listenEp = forwardEndpoint{host: lh, port: lp}
		dialEp = forwardEndpoint{host: dh, port: dp}

	default:
		return forwardSpec{}, fmt.Errorf("invalid forward spec %q", raw)
	}

	if localListen && !dialEp.isUnix() && !isCLILoopbackHost(dialEp.host) {
		return forwardSpec{}, fmt.Errorf("invalid forward spec %q: remote target host %q must be a loopback address", raw, dialEp.host)
	}
	if !localListen && !listenEp.isUnix() && !isCLILoopbackHost(listenEp.host) {
		return forwardSpec{}, fmt.Errorf("invalid forward spec %q: remote bind host %q must be a loopback address", raw, listenEp.host)
	}

	return forwardSpec{
		raw:    raw,
		listen: listenEp,
		dial:   dialEp,
	}, nil
}

func canonCLIPath(p string) string {
	return makoenv.CanonicalizePathWithMissingTail(p)
}

func isLocalDaemonTarget(c *client.Client, nodeID string) bool {
	if nodeID == "" {
		return true
	}
	if c != nil && c.Node() != nil && c.Node().GetId() != "" {
		return nodeID == c.Node().GetId()
	}
	return false
}

func wouldSelfLoopOnLocalNode(spec forwardSpec) bool {
	if spec.listen.isUnix() != spec.dial.isUnix() {
		return false
	}
	if spec.listen.isUnix() {
		lp := canonCLIPath(spec.listen.unixPath)
		dp := canonCLIPath(fsutil.ExpandHome(spec.dial.unixPath))
		if lp == "" || dp == "" {
			return false
		}
		if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
			return strings.EqualFold(lp, dp)
		}
		return lp == dp
	}
	if spec.listen.port <= 0 || spec.listen.port != spec.dial.port {
		return false
	}
	lh := cmp.Or(strings.TrimSpace(spec.listen.host), "127.0.0.1")
	dh := strings.TrimSpace(spec.dial.host)
	lip := net.IPv4(127, 0, 0, 1)
	if !isCLILocalhostName(lh) {
		lip = net.ParseIP(lh)
	}
	if lip != nil && lip.IsUnspecified() {
		return true
	}
	if dh == "" || isCLILocalhostName(dh) {
		return isCLILocalhostName(lh) || (lip != nil && lip.IsLoopback())
	}
	dip := net.ParseIP(dh)
	if dip != nil && dip.IsUnspecified() {
		return true
	}
	return lip != nil && dip != nil && lip.Equal(dip)
}

func bindEphemeralLoopbackAvoiding(avoidPort int) (net.Listener, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	if avoidPort > 0 {
		if tcpAddr, ok := ln.Addr().(*net.TCPAddr); ok && tcpAddr.Port == avoidPort {
			ln2, err2 := net.Listen("tcp", "127.0.0.1:0")
			_ = ln.Close()
			if err2 != nil {
				return nil, err2
			}
			return ln2, nil
		}
	}
	return ln, nil
}

type forwardMainArgs struct {
	nodeRef     string
	sessionID   string
	localSpecs  []string
	remoteSpecs []string
	port        int
	auto        bool
	openBrowser bool
	portal      string
	noReconnect bool
	jsonOut     bool
	pos         []string
}

func parseForwardMainArgs(args []string, defaultNodeID string, stderr io.Writer) (forwardMainArgs, error) {
	fs := flag.NewFlagSet("forward", flag.ContinueOnError)
	fs.SetOutput(stderr)
	nodeFlag := fs.String("node", defaultNodeID, "target node ID or name")
	sessionFlag := fs.String("session", "", "target session ID")
	var localSpecs, remoteSpecs stringSliceFlag
	fs.Var(&localSpecs, "L", "local port/socket forward specification (repeatable)")
	fs.Var(&remoteSpecs, "R", "remote port/socket forward specification (repeatable)")
	portFlag := fs.Int("port", 0, "remote session TCP port to forward")
	autoFlag := fs.Bool("auto", false, "auto-detect listening port in the session")
	openFlag := fs.Bool("open", false, "open forwarded URL in local browser")
	var reviewer string
	fs.Func("portal", "share one HTTP forward via Portal with this credential subject", func(s string) error {
		if reviewer != "" || s == "" || strings.ContainsAny(s, ", \t\r\n") || strings.HasPrefix(s, "-") {
			return errors.New("expected one non-empty Portal reviewer name")
		}
		reviewer = s
		return nil
	})
	noReconnectFlag := fs.Bool("no-reconnect", false, "exit instead of reconnecting when disconnected")
	jsonFlag := fs.Bool("json", false, "emit structured JSON lines")

	pos, err := parseFlagsBeforeDashDash(fs, args)
	if err != nil {
		return forwardMainArgs{}, err
	}
	if *portFlag < 0 || *portFlag > 65535 {
		return forwardMainArgs{}, fmt.Errorf("invalid -port %d (must be 1..65535)", *portFlag)
	}
	if reviewer != "" {
		if len(localSpecs) != 1 || len(remoteSpecs) != 0 || *autoFlag || *portFlag != 0 || *jsonFlag || *openFlag {
			return forwardMainArgs{}, errors.New("--portal requires exactly one -L without -R, --auto, --port, --json or --open")
		}
		spec, err := parseForwardSpec(localSpecs[0], true)
		if err != nil {
			return forwardMainArgs{}, err
		}
		if spec.listen.isUnix() || spec.dial.isUnix() || spec.listen.host != "127.0.0.1" || (spec.dial.host != "" && spec.dial.host != "127.0.0.1") {
			return forwardMainArgs{}, errors.New("--portal requires a loopback TCP forward such as -L 0:3000")
		}
	}
	return forwardMainArgs{
		portal:      reviewer,
		nodeRef:     strings.TrimSpace(*nodeFlag),
		sessionID:   strings.TrimSpace(*sessionFlag),
		localSpecs:  localSpecs,
		remoteSpecs: remoteSpecs,
		port:        *portFlag,
		auto:        *autoFlag,
		openBrowser: *openFlag,
		noReconnect: *noReconnectFlag,
		jsonOut:     *jsonFlag,
		pos:         pos,
	}, nil
}

type forwardSSHAgentArgs struct {
	nodeRef     string
	noReconnect bool
	jsonOut     bool
	sessionID   string
}

func parseForwardSSHAgentArgs(args []string, defaultNodeID string, stderr io.Writer) (forwardSSHAgentArgs, error) {
	fs := flag.NewFlagSet("forward ssh-agent", flag.ContinueOnError)
	fs.SetOutput(stderr)
	nodeFlag := fs.String("node", defaultNodeID, "target node ID or name")
	noReconnectFlag := fs.Bool("no-reconnect", false, "exit instead of reconnecting when disconnected")
	jsonFlag := fs.Bool("json", false, "emit structured JSON lines")

	pos, err := parseFlagsBeforeDashDash(fs, args)
	if err != nil {
		return forwardSSHAgentArgs{}, err
	}
	if len(pos) != 1 || strings.TrimSpace(pos[0]) == "" {
		return forwardSSHAgentArgs{}, errors.New("forward ssh-agent needs a <session-id>")
	}
	return forwardSSHAgentArgs{
		nodeRef:     strings.TrimSpace(*nodeFlag),
		noReconnect: *noReconnectFlag,
		jsonOut:     *jsonFlag,
		sessionID:   strings.TrimSpace(pos[0]),
	}, nil
}

type forwardEvent struct {
	Type       string `json:"type"`
	Direction  string `json:"direction,omitempty"`
	Status     string `json:"status"`
	NodeID     string `json:"node_id,omitempty"`
	SessionID  string `json:"session_id,omitempty"`
	LocalAddr  string `json:"local_addr,omitempty"`
	LocalPort  int    `json:"local_port,omitempty"`
	LocalUnix  string `json:"local_unix,omitempty"`
	RemoteAddr string `json:"remote_addr,omitempty"`
	RemotePort int    `json:"remote_port,omitempty"`
	RemoteUnix string `json:"remote_unix,omitempty"`
	URL        string `json:"url,omitempty"`
	Error      string `json:"error,omitempty"`
}

type forwardDeps struct {
	dialClient       func(ctx context.Context) (*client.Client, error)
	openBrowser      func(url string) error
	sshAuthSock      string
	reconnectBackoff time.Duration
	onEvent          func(forwardEvent)
}

type forwardOutput struct {
	mu      sync.Mutex
	jsonOut bool
	stdout  io.Writer
	stderr  io.Writer
	onEvent func(forwardEvent)
}

func (o *forwardOutput) emit(ev forwardEvent) {
	if o.onEvent != nil {
		o.onEvent(ev)
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.jsonOut {
		if raw, err := json.Marshal(ev); err == nil {
			fmt.Fprintln(o.stdout, string(raw))
		}
		return
	}
	switch ev.Status {
	case "listening":
		switch ev.Direction {
		case "auto":
			fmt.Fprintf(o.stdout, "%s -> %s (session %s)\n", ev.URL, ev.RemoteAddr, ev.SessionID)
		case "local":
			localDesc := cmp.Or(ev.LocalUnix, ev.LocalAddr)
			remoteDesc := cmp.Or(ev.RemoteUnix, ev.RemoteAddr)
			fmt.Fprintf(o.stdout, "forwarding local %s -> %s\n", localDesc, remoteDesc)
		case "remote":
			remoteDesc := cmp.Or(ev.RemoteUnix, ev.RemoteAddr)
			localDesc := cmp.Or(ev.LocalUnix, ev.LocalAddr)
			fmt.Fprintf(o.stdout, "forwarding remote %s -> %s\n", remoteDesc, localDesc)
		}
	case "attached":
		fmt.Fprintf(o.stdout, "forwarding ssh-agent -> session %s (%s)\n", ev.SessionID, ev.RemoteUnix)
	case "reconnecting":
		fmt.Fprintf(o.stderr, "mako: forward disconnected (%s); reconnecting...\n", ev.Error)
	case "dial_error":
		fmt.Fprintf(o.stderr, "mako: forward connection failed (%s)\n", ev.Error)
	}
}

type forwardClientManager struct {
	dialMu  sync.Mutex
	mu      sync.Mutex
	cur     *client.Client
	ownsCur bool
	dial    func(ctx context.Context) (*client.Client, error)
}

func newForwardClientManager(initial *client.Client, dial func(ctx context.Context) (*client.Client, error)) *forwardClientManager {
	return &forwardClientManager{
		cur:  initial,
		dial: dial,
	}
}

func (m *forwardClientManager) get(ctx context.Context) (*client.Client, error) {
	m.mu.Lock()
	c := m.cur
	m.mu.Unlock()
	if c != nil {
		return c, nil
	}
	return m.reconnect(ctx, nil)
}

func (m *forwardClientManager) reconnect(ctx context.Context, failed *client.Client) (*client.Client, error) {
	m.dialMu.Lock()
	defer m.dialMu.Unlock()

	m.mu.Lock()
	if m.cur != nil && (failed != nil && m.cur != failed) {
		c := m.cur
		m.mu.Unlock()
		return c, nil
	}
	if m.cur != nil && failed == nil {
		c := m.cur
		m.mu.Unlock()
		return c, nil
	}
	if m.dial == nil {
		c := m.cur
		m.mu.Unlock()
		if c != nil {
			return c, nil
		}
		return nil, errors.New("no daemon dialer configured")
	}
	old := m.cur
	ownsOld := m.ownsCur
	m.cur = nil
	m.ownsCur = false
	m.mu.Unlock()

	if old != nil && ownsOld {
		_ = old.Close()
	}
	next, err := m.dial(ctx)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	if m.cur != nil && m.cur != next {
		keep := m.cur
		m.mu.Unlock()
		_ = next.Close()
		return keep, nil
	}
	m.cur = next
	m.ownsCur = true
	m.mu.Unlock()
	return next, nil
}

func (m *forwardClientManager) closeOwned() {
	m.mu.Lock()
	c := m.cur
	owns := m.ownsCur
	m.cur = nil
	m.ownsCur = false
	m.mu.Unlock()
	if c != nil && owns {
		_ = c.Close()
	}
}

func defaultOpenBrowser(url string) error {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
		safeexec.HideConsole(cmd)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	return safeexec.Start(cmd)
}

func isForwardHelpArgs(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch args[0] {
	case "-h", "--help", "help":
		return true
	case "ssh-agent":
		return len(args) > 1 && (args[1] == "-h" || args[1] == "--help" || args[1] == "help")
	}
	return false
}

func forwardCmd(ctx context.Context, daemonAddr string, autoStart bool, c *client.Client, nodeID string, args []string, stdout, stderr io.Writer) error {
	if isForwardHelpArgs(args) {
		_, err := io.WriteString(stdout, forwardCmdUsage)
		return err
	}
	sigCtx, stopSig := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stopSig()

	deps := forwardDeps{
		dialClient: func(dctx context.Context) (*client.Client, error) {
			return dialOrStartDaemon(dctx, daemonAddr, autoStart, io.Discard)
		},
		openBrowser:      defaultOpenBrowser,
		reconnectBackoff: 250 * time.Millisecond,
	}
	return runForwardCmdWithDeps(sigCtx, c, nodeID, args, deps, stdout, stderr)
}

func runForwardCmdWithDeps(ctx context.Context, c *client.Client, defaultNodeID string, args []string, deps forwardDeps, stdout, stderr io.Writer) error {
	if isForwardHelpArgs(args) {
		_, err := io.WriteString(stdout, forwardCmdUsage)
		return err
	}
	if len(args) > 0 && args[0] == "ssh-agent" {
		parsed, err := parseForwardSSHAgentArgs(args[1:], defaultNodeID, stderr)
		if err != nil {
			return err
		}
		return executeForwardSSHAgent(ctx, c, parsed, deps, stdout, stderr)
	}

	parsed, err := parseForwardMainArgs(args, defaultNodeID, stderr)
	if err != nil {
		return err
	}
	if len(parsed.pos) > 0 && parsed.pos[0] == "ssh-agent" &&
		len(parsed.localSpecs) == 0 && len(parsed.remoteSpecs) == 0 &&
		parsed.sessionID == "" && parsed.port == 0 && !parsed.auto && !parsed.openBrowser {
		subParsed, err := parseForwardSSHAgentArgs(parsed.pos[1:], parsed.nodeRef, stderr)
		if err != nil {
			return err
		}
		if parsed.noReconnect {
			subParsed.noReconnect = true
		}
		if parsed.jsonOut {
			subParsed.jsonOut = true
		}
		return executeForwardSSHAgent(ctx, c, subParsed, deps, stdout, stderr)
	}
	if len(parsed.pos) > 1 {
		return fmt.Errorf("unexpected extra argument %q", parsed.pos[1])
	}

	return executeForwardMain(ctx, c, parsed, deps, stdout, stderr)
}

func resolveForwardTarget(ctx context.Context, c *client.Client, nodeRef, sessionID string, pos []string, hasSpecs bool) (resolvedNode, resolvedSession string, err error) {
	resolvedNode = strings.TrimSpace(nodeRef)
	resolvedSession = strings.TrimSpace(sessionID)
	if resolvedNode != "" {
		resolvedNode, err = resolveNode(ctx, c, resolvedNode)
		if err != nil {
			return "", "", err
		}
	}

	if len(pos) == 1 {
		arg := strings.TrimSpace(pos[0])
		if arg != "" {
			if resolvedSession == "" {
				if sessions, serr := c.Sessions(ctx); serr == nil {
					for _, s := range sessions {
						if s.GetId() == arg {
							resolvedSession = s.GetId()
							if resolvedNode == "" {
								resolvedNode = s.GetNodeId()
							}
							break
						}
					}
				}
			}
			if resolvedSession == "" {
				nodeMatched, nerr := findNode(ctx, c, arg)
				if nerr != nil {
					if !hasSpecs {
						return "", "", fmt.Errorf("unknown session or node %q", arg)
					}
					return "", "", nerr
				}
				if resolvedNode != "" && resolvedNode != nodeMatched {
					return "", "", fmt.Errorf("conflicting target nodes %q and %q", resolvedNode, nodeMatched)
				}
				resolvedNode = nodeMatched
			}
		}
	}

	if resolvedSession != "" && resolvedNode == "" {
		resolvedNode, err = sessionNode(ctx, c, "", resolvedSession)
		if err != nil {
			return "", "", err
		}
	}
	return resolvedNode, resolvedSession, nil
}

func executeForwardMain(ctx context.Context, c *client.Client, parsed forwardMainArgs, deps forwardDeps, stdout, stderr io.Writer) error {
	hasSpecs := len(parsed.localSpecs) > 0 || len(parsed.remoteSpecs) > 0
	nodeID, sessionID, err := resolveForwardTarget(ctx, c, parsed.nodeRef, parsed.sessionID, parsed.pos, hasSpecs)
	if err != nil {
		return err
	}

	autoMode := parsed.auto || (!hasSpecs && (sessionID != "" || parsed.port > 0 || parsed.openBrowser))
	if autoMode && sessionID == "" && parsed.port == 0 {
		if envSession := strings.TrimSpace(os.Getenv("AGENT_MAKO_SESSION")); envSession != "" {
			sessionID = envSession
			if nodeID == "" {
				nodeID, err = sessionNode(ctx, c, "", sessionID)
				if err != nil {
					return err
				}
			}
		} else {
			return errors.New("forward --auto needs a session ID (-session <id> or positional <session-id>)")
		}
	}
	if !hasSpecs && !autoMode {
		return errors.New("forward needs -L <spec>, -R <spec>, or --auto / -session <id>")
	}
	if err := ensureRevisionSupport(ctx, c, nodeID, protocol.RevisionForward, "forward"); err != nil {
		return err
	}

	localTarget := isLocalDaemonTarget(c, nodeID)

	var localForwards []forwardSpec
	for _, raw := range parsed.localSpecs {
		spec, perr := parseForwardSpec(raw, true)
		if perr != nil {
			return perr
		}
		if localTarget && wouldSelfLoopOnLocalNode(spec) {
			return fmt.Errorf("refusing local self-loop forward %q: listener and target resolve to the same local endpoint", spec.raw)
		}
		localForwards = append(localForwards, spec)
	}
	var remoteForwards []forwardSpec
	for _, raw := range parsed.remoteSpecs {
		spec, perr := parseForwardSpec(raw, false)
		if perr != nil {
			return perr
		}
		if localTarget && wouldSelfLoopOnLocalNode(spec) {
			return fmt.Errorf("refusing local self-loop forward %q: listener and target resolve to the same local endpoint", spec.raw)
		}
		remoteForwards = append(remoteForwards, spec)
	}

	out := &forwardOutput{
		jsonOut: parsed.jsonOut,
		stdout:  stdout,
		stderr:  stderr,
		onEvent: deps.onEvent,
	}

	backoffBase := deps.reconnectBackoff
	if backoffBase <= 0 {
		backoffBase = 250 * time.Millisecond
	}

	cm := newForwardClientManager(c, deps.dialClient)
	defer cm.closeOwned()

	var wg sync.WaitGroup
	defer wg.Wait()

	var (
		cleanupsMu sync.Mutex
		cleanups   []func()
	)
	addCleanup := func(fn func()) {
		cleanupsMu.Lock()
		cleanups = append(cleanups, fn)
		cleanupsMu.Unlock()
	}
	defer func() {
		cleanupsMu.Lock()
		fns := cleanups
		cleanups = nil
		cleanupsMu.Unlock()
		for i := len(fns) - 1; i >= 0; i-- {
			fns[i]()
		}
	}()

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	errCh := make(chan error, len(localForwards)+len(remoteForwards)+2)

	// 1. Auto-detect / session port forward mode.
	if autoMode {
		remotePort := parsed.port
		dialHost := ""
		if remotePort == 0 {
			detCtx, detCancel := context.WithTimeout(runCtx, 10*time.Second)
			detected, derr := c.DetectSessionPorts(detCtx, &protocol.DetectSessionPorts{
				NodeId:    nodeID,
				SessionId: sessionID,
			})
			detCancel()
			if derr != nil {
				return derr
			}
			if len(detected.GetPorts()) == 0 {
				return fmt.Errorf("no listening TCP ports detected in session %q", sessionID)
			}
			first := detected.GetPorts()[0]
			remotePort = int(first.GetPort())
			if h := strings.TrimSpace(first.GetHost()); h != "" && !isCLILocalhostName(h) && h != "127.0.0.1" && isCLILoopbackHost(h) {
				dialHost = h
			}
		}

		var ln net.Listener
		var lerr error
		if localTarget {
			ln, lerr = bindEphemeralLoopbackAvoiding(remotePort)
		} else {
			ln, lerr = net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(remotePort)))
			if lerr != nil {
				ln, lerr = net.Listen("tcp", "127.0.0.1:0")
			}
		}
		if lerr != nil {
			return lerr
		}
		addCleanup(func() { _ = ln.Close() })
		stopLn := context.AfterFunc(runCtx, func() { _ = ln.Close() })
		addCleanup(func() { stopLn() })

		localPort := ln.Addr().(*net.TCPAddr).Port
		localAddr := net.JoinHostPort("127.0.0.1", strconv.Itoa(localPort))
		remoteAddr := net.JoinHostPort(cmp.Or(dialHost, "127.0.0.1"), strconv.Itoa(remotePort))
		localURL := fmt.Sprintf("http://127.0.0.1:%d", localPort)

		out.emit(forwardEvent{
			Type:       "forward",
			Direction:  "auto",
			Status:     "listening",
			NodeID:     nodeID,
			SessionID:  sessionID,
			LocalAddr:  localAddr,
			LocalPort:  localPort,
			RemoteAddr: remoteAddr,
			RemotePort: remotePort,
			URL:        localURL,
		})
		if parsed.openBrowser && deps.openBrowser != nil {
			if berr := deps.openBrowser(localURL); berr != nil {
				fmt.Fprintf(stderr, "mako: failed to open browser: %v\n", berr)
			}
		}

		dialTarget := forwardEndpoint{host: dialHost, port: remotePort}
		wg.Go(func() {
			serveLocalForwardListener(runCtx, ln, cm, nodeID, dialTarget, !parsed.noReconnect, backoffBase, out)
		})
	}

	// 2. Explicit -L local listeners.
	for _, spec := range localForwards {
		ln, localAddr, localPort, localUnix, cleanup, lerr := bindLocalForwardEndpoint(spec.listen)
		if lerr != nil {
			return lerr
		}
		addCleanup(cleanup)
		// Hold the port until Portal has exited, so it cannot be reused
		// while the public tunnel is shutting down.
		if parsed.portal == "" {
			stopLn := context.AfterFunc(runCtx, func() { _ = ln.Close() })
			addCleanup(func() { stopLn() })
		}

		if localTarget && !spec.listen.isUnix() && !spec.dial.isUnix() && localPort == spec.dial.port {
			checkSpec := spec
			checkSpec.listen.port = localPort
			if wouldSelfLoopOnLocalNode(checkSpec) {
				return fmt.Errorf("refusing local self-loop forward %q: bound ephemeral port %d collided with target", spec.raw, localPort)
			}
		}

		ev := forwardEvent{
			Type:      "forward",
			Direction: "local",
			Status:    "listening",
			NodeID:    nodeID,
			LocalAddr: localAddr,
			LocalPort: localPort,
			LocalUnix: localUnix,
		}
		if spec.dial.isUnix() {
			ev.RemoteUnix = spec.dial.unixPath
		} else {
			ev.RemoteAddr = spec.dial.String()
			ev.RemotePort = spec.dial.port
		}
		out.emit(ev)

		dialEp := spec.dial
		wg.Go(func() {
			serveLocalForwardListener(runCtx, ln, cm, nodeID, dialEp, !parsed.noReconnect, backoffBase, out)
			if parsed.portal != "" {
				cancelRun()
			}
		})
		if parsed.portal != "" {
			return runPortalPreview(runCtx, localAddr, parsed.portal, stdout, stderr)
		}
	}

	// 3. Explicit -R remote listeners (with initial bind verification and reconnect supervision).
	for _, spec := range remoteForwards {
		initialRF, initialClient, rerr := openRemoteForwardOnce(runCtx, cm, nodeID, spec.listen)
		if rerr != nil {
			return rerr
		}
		emitRemoteForwardReady(out, nodeID, initialRF.Ready(), spec.dial)

		rfSpec := spec
		rfFirst := initialRF
		rfFirstClient := initialClient
		wg.Go(func() {
			if serr := superviseRemoteForward(runCtx, cm, nodeID, rfSpec, rfFirst, rfFirstClient, !parsed.noReconnect, backoffBase, out); serr != nil && runCtx.Err() == nil {
				select {
				case errCh <- serr:
				default:
				}
				cancelRun()
			}
		})
	}

	select {
	case <-runCtx.Done():
	case runErr := <-errCh:
		cancelRun()
		return runErr
	}
	select {
	case runErr := <-errCh:
		return runErr
	default:
		return nil
	}
}

func runPortalPreview(ctx context.Context, addr, reviewer string, stdout, stderr io.Writer) error {
	dir, err := os.MkdirTemp("", "mako-portal-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	identity := filepath.Join(dir, "identity.json")
	cmd := exec.CommandContext(ctx, "portal", "expose", addr, "--hide", "--ban-mitm",
		"--auth", "credential", "--auth-allow", reviewer, "--identity-path", identity, "--exit-on-stdin-eof")
	cmd.Stdout, cmd.Stderr = stdout, stderr
	// Portal's inline identity takes precedence over --identity-path.
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if !strings.EqualFold(key, "IDENTITY_JSON") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	// EOF stops the tunnel even if mako exits without running its cleanup.
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	defer in.Close()
	cmd.Cancel = in.Close
	cmd.WaitDelay = 5 * time.Second
	fmt.Fprintf(stderr, "Portal preview identity: %s (temporary; use with portal auth issue --identity-path)\n", identity)
	if err := safeexec.Run(cmd); err != nil && ctx.Err() == nil {
		return fmt.Errorf("Portal preview: %w", err)
	}
	return nil
}

func isCLIStaleUnixSocketDialError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, syscall.ECONNREFUSED) || os.IsNotExist(err) {
		return true
	}
	if runtime.GOOS == "windows" && errors.Is(err, syscall.Errno(10061)) {
		return true
	}
	return false
}

func bindLocalForwardEndpoint(ep forwardEndpoint) (ln net.Listener, addr string, port int, unixPath string, cleanup func(), err error) {
	if ep.isUnix() {
		cleanPath := ep.unixPath
		if st, serr := os.Lstat(cleanPath); serr == nil {
			if st.Mode()&os.ModeSymlink != 0 {
				return nil, "", 0, "", nil, fmt.Errorf("refusing to overwrite symlink %q", cleanPath)
			}
			if st.Mode()&os.ModeSocket == 0 {
				return nil, "", 0, "", nil, fmt.Errorf("refusing to overwrite non-socket path %q", cleanPath)
			}
			probe, derr := net.DialTimeout("unix", cleanPath, 200*time.Millisecond)
			if derr == nil {
				_ = probe.Close()
				return nil, "", 0, "", nil, fmt.Errorf("local unix socket %q is already listening", cleanPath)
			}
			if !isCLIStaleUnixSocketDialError(derr) {
				return nil, "", 0, "", nil, fmt.Errorf("refusing to unlink active or non-stream unix socket %q: %w", cleanPath, derr)
			}
			if rerr := os.Remove(cleanPath); rerr != nil && !os.IsNotExist(rerr) {
				return nil, "", 0, "", nil, rerr
			}
		} else if !os.IsNotExist(serr) {
			return nil, "", 0, "", nil, serr
		}

		rawLn, lerr := net.Listen("unix", cleanPath)
		if lerr != nil {
			return nil, "", 0, "", nil, lerr
		}
		owned := transport.OwnListener(rawLn, cleanPath)
		if runtime.GOOS != "windows" {
			if cerr := os.Chmod(cleanPath, 0o600); cerr != nil {
				_ = owned.Close()
				return nil, "", 0, "", nil, cerr
			}
		}
		cleanup = func() { _ = owned.Close() }
		return owned, cleanPath, 0, cleanPath, cleanup, nil
	}

	host := strings.TrimSpace(ep.host)
	if host == "" || isCLILocalhostName(host) {
		host = "127.0.0.1"
	}
	ln, err = net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(ep.port)))
	if err != nil {
		return nil, "", 0, "", nil, err
	}
	if tcpAddr, ok := ln.Addr().(*net.TCPAddr); ok {
		addr = tcpAddr.String()
		port = tcpAddr.Port
	} else {
		addr = ln.Addr().String()
	}
	cleanup = func() { _ = ln.Close() }
	return ln, addr, port, "", cleanup, nil
}

func serveLocalForwardListener(ctx context.Context, ln net.Listener, cm *forwardClientManager, nodeID string, remoteEp forwardEndpoint, allowReconnect bool, backoffBase time.Duration, out *forwardOutput) {
	accept.Loop(ctx, ln, slog.Default(), func(conn net.Conn) {
		go handleLocalForwardConn(ctx, conn, cm, nodeID, remoteEp, allowReconnect, backoffBase, out)
	})
}

func handleLocalForwardConn(ctx context.Context, localConn net.Conn, cm *forwardClientManager, nodeID string, remoteEp forwardEndpoint, allowReconnect bool, backoffBase time.Duration, out *forwardOutput) {
	req := &protocol.ForwardDial{NodeId: nodeID}
	if remoteEp.isUnix() {
		req.UnixPath = remoteEp.unixPath
	} else {
		req.Host = remoteEp.host
		req.Port = int32(remoteEp.port)
	}

	dialCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	stream, err := dialForwardStreamWithRetry(dialCtx, cm, req, allowReconnect, backoffBase)
	cancel()
	if err != nil {
		_ = localConn.Close()
		if ctx.Err() == nil && out != nil {
			out.emit(forwardEvent{
				Type:      "forward",
				Direction: "local",
				Status:    "dial_error",
				NodeID:    nodeID,
				Error:     err.Error(),
			})
		}
		return
	}
	_ = transport.Splice(ctx, localConn, stream)
}

func dialForwardStreamWithRetry(ctx context.Context, cm *forwardClientManager, req *protocol.ForwardDial, allowReconnect bool, backoffBase time.Duration) (io.ReadWriteCloser, error) {
	wait := backoffBase
	for attempt := 0; ; attempt++ {
		c, err := cm.get(ctx)
		if err == nil {
			_, stream, derr := c.ForwardDial(ctx, req)
			if derr == nil {
				return stream, nil
			}
			err = derr
			if client.Unreachable(derr) || errors.Is(derr, net.ErrClosed) {
				_, _ = cm.reconnect(ctx, c)
			}
		}
		if !allowReconnect || ctx.Err() != nil || attempt >= 3 {
			return nil, err
		}
		var ce *protocol.CodedError
		if errors.As(err, &ce) {
			return nil, err
		}
		select {
		case <-time.After(wait):
			wait = min(wait*2, 2*time.Second)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

func openRemoteForwardOnce(ctx context.Context, cm *forwardClientManager, nodeID string, listenEp forwardEndpoint) (*client.RemoteForwardStream, *client.Client, error) {
	c, err := cm.get(ctx)
	if err != nil {
		return nil, nil, err
	}
	req := &protocol.RemoteForwardListen{NodeId: nodeID}
	if listenEp.isUnix() {
		req.UnixPath = listenEp.unixPath
	} else {
		req.BindHost = listenEp.host
		req.BindPort = int32(listenEp.port)
	}
	rf, err := c.OpenRemoteForwardListen(ctx, req)
	if err != nil && (client.Unreachable(err) || errors.Is(err, net.ErrClosed)) {
		if next, rerr := cm.reconnect(ctx, c); rerr == nil {
			c = next
			rf, err = next.OpenRemoteForwardListen(ctx, req)
		}
	}
	if err != nil {
		return nil, nil, err
	}
	return rf, c, nil
}

func emitRemoteForwardReady(out *forwardOutput, nodeID string, ready *protocol.RemoteForwardEvent, localDial forwardEndpoint) {
	ev := forwardEvent{
		Type:      "forward",
		Direction: "remote",
		Status:    "listening",
		NodeID:    nodeID,
	}
	if ready.GetUnixPath() != "" {
		ev.RemoteUnix = ready.GetUnixPath()
	} else {
		ev.RemotePort = int(ready.GetBoundPort())
		ev.RemoteAddr = net.JoinHostPort(cmp.Or(ready.GetBoundAddr(), "127.0.0.1"), strconv.Itoa(int(ready.GetBoundPort())))
	}
	if localDial.isUnix() {
		ev.LocalUnix = localDial.unixPath
	} else {
		ev.LocalAddr = localDial.String()
		ev.LocalPort = localDial.port
	}
	out.emit(ev)
}

func superviseRemoteForward(
	ctx context.Context,
	cm *forwardClientManager,
	nodeID string,
	spec forwardSpec,
	initial *client.RemoteForwardStream,
	initialClient *client.Client,
	allowReconnect bool,
	backoffBase time.Duration,
	out *forwardOutput,
) error {
	rf := initial
	rfClient := initialClient
	wait := backoffBase

	for {
		if rf == nil {
			var err error
			rf, rfClient, err = openRemoteForwardOnce(ctx, cm, nodeID, spec.listen)
			if err != nil {
				if ctx.Err() != nil {
					return nil
				}
				if !allowReconnect {
					return err
				}
				select {
				case <-time.After(wait):
					wait = min(wait*2, 2*time.Second)
				case <-ctx.Done():
					return nil
				}
				continue
			}
			wait = backoffBase
			emitRemoteForwardReady(out, nodeID, rf.Ready(), spec.dial)
		}

		listenerID := rf.Ready().GetListenerId()
		var recvErr error
		for {
			ev, err := rf.Recv()
			if err != nil {
				recvErr = err
				break
			}
			if ev.GetAcceptId() == "" {
				continue
			}
			go handleRemoteForwardAccepted(ctx, cm, nodeID, cmp.Or(ev.GetListenerId(), listenerID), ev.GetAcceptId(), spec.dial, out)
		}
		_ = rf.Close()
		failedClient := rfClient
		rf = nil
		rfClient = nil

		if ctx.Err() != nil {
			return nil
		}
		if !allowReconnect {
			return fmt.Errorf("remote forward %s disconnected: %w", spec.raw, recvErr)
		}
		out.emit(forwardEvent{
			Type:      "forward",
			Direction: "remote",
			Status:    "reconnecting",
			NodeID:    nodeID,
			Error:     recvErr.Error(),
		})
		if failedClient != nil && (client.Unreachable(recvErr) || errors.Is(recvErr, net.ErrClosed)) {
			_, _ = cm.reconnect(ctx, failedClient)
		}
		select {
		case <-time.After(wait):
			wait = min(wait*2, 2*time.Second)
		case <-ctx.Done():
			return nil
		}
	}
}

func dialCLILocalTarget(ctx context.Context, localEp forwardEndpoint) (net.Conn, error) {
	dialer := net.Dialer{Timeout: 5 * time.Second}
	if localEp.isUnix() {
		return dialer.DialContext(ctx, "unix", localEp.unixPath)
	}
	h := strings.TrimSpace(localEp.host)
	if h == "" || isCLILocalhostName(h) {
		var first error
		for _, cand := range []string{"127.0.0.1", "::1"} {
			conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(cand, strconv.Itoa(localEp.port)))
			if err == nil {
				return conn, nil
			}
			if first == nil {
				first = err
			}
		}
		return nil, first
	}
	return dialer.DialContext(ctx, "tcp", net.JoinHostPort(h, strconv.Itoa(localEp.port)))
}

func handleRemoteForwardAccepted(ctx context.Context, cm *forwardClientManager, nodeID, listenerID, acceptID string, localEp forwardEndpoint, out *forwardOutput) {
	acceptCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	c, err := cm.get(acceptCtx)
	if err != nil {
		cancel()
		return
	}
	_, remoteStream, err := c.RemoteForwardAccept(acceptCtx, &protocol.RemoteForwardAccept{
		NodeId:     nodeID,
		ListenerId: listenerID,
		AcceptId:   acceptID,
	})
	cancel()
	if err != nil {
		if client.Unreachable(err) || errors.Is(err, net.ErrClosed) {
			_, _ = cm.reconnect(ctx, c)
		}
		return
	}

	localConn, err := dialCLILocalTarget(ctx, localEp)
	if err != nil {
		_ = remoteStream.Close()
		if ctx.Err() == nil && out != nil {
			out.emit(forwardEvent{
				Type:      "forward",
				Direction: "remote",
				Status:    "dial_error",
				NodeID:    nodeID,
				Error:     err.Error(),
			})
		}
		return
	}
	_ = transport.Splice(ctx, localConn, remoteStream)
}

func executeForwardSSHAgent(ctx context.Context, c *client.Client, parsed forwardSSHAgentArgs, deps forwardDeps, stdout, stderr io.Writer) error {
	localSock := strings.TrimSpace(cmp.Or(deps.sshAuthSock, os.Getenv("SSH_AUTH_SOCK")))
	if localSock == "" {
		return errors.New("SSH_AUTH_SOCK is not set in the local environment")
	}
	localSock = fsutil.ExpandHome(localSock)
	if st, err := os.Stat(localSock); err != nil {
		return fmt.Errorf("local SSH_AUTH_SOCK %q is unavailable: %w", localSock, err)
	} else if st.IsDir() {
		return fmt.Errorf("local SSH_AUTH_SOCK %q is a directory", localSock)
	}

	nodeID := parsed.nodeRef
	var err error
	if nodeID != "" {
		nodeID, err = resolveNode(ctx, c, nodeID)
		if err != nil {
			return err
		}
	}
	nodeID, err = sessionNode(ctx, c, nodeID, parsed.sessionID)
	if err != nil {
		return err
	}
	if err := ensureRevisionSupport(ctx, c, nodeID, protocol.RevisionForward, "forward ssh-agent"); err != nil {
		return err
	}

	cm := newForwardClientManager(c, deps.dialClient)
	defer cm.closeOwned()

	out := &forwardOutput{
		jsonOut: parsed.jsonOut,
		stdout:  stdout,
		stderr:  stderr,
		onEvent: deps.onEvent,
	}

	backoffBase := deps.reconnectBackoff
	if backoffBase <= 0 {
		backoffBase = 250 * time.Millisecond
	}
	wait := backoffBase
	everAttached := false
	conflictRetries := 0

	for {
		cur, cerr := cm.get(ctx)
		if cerr != nil {
			if ctx.Err() != nil {
				return nil
			}
			if !everAttached || parsed.noReconnect {
				return cerr
			}
		} else {
			dialCtx, dialCancel := context.WithTimeout(ctx, 10*time.Second)
			connected, stream, ferr := cur.ForwardSSHAgent(dialCtx, &protocol.ForwardSSHAgent{
				NodeId:    nodeID,
				SessionId: parsed.sessionID,
			})
			dialCancel()
			if ferr == nil {
				everAttached = true
				conflictRetries = 0
				wait = backoffBase
				out.emit(forwardEvent{
					Type:       "ssh_agent",
					Status:     "attached",
					NodeID:     nodeID,
					SessionID:  parsed.sessionID,
					LocalUnix:  localSock,
					RemoteUnix: connected.GetUnixPath(),
				})
				streamErr := serveSSHAgentForwardStream(ctx, stream, localSock)
				if ctx.Err() != nil {
					return nil
				}
				if parsed.noReconnect {
					return fmt.Errorf("ssh-agent forward disconnected: %w", streamErr)
				}
				out.emit(forwardEvent{
					Type:      "ssh_agent",
					Status:    "reconnecting",
					NodeID:    nodeID,
					SessionID: parsed.sessionID,
					Error:     streamErr.Error(),
				})
				if client.Unreachable(streamErr) || errors.Is(streamErr, net.ErrClosed) {
					_, _ = cm.reconnect(ctx, cur)
				}
			} else {
				if ctx.Err() != nil {
					return nil
				}
				if !everAttached || parsed.noReconnect {
					return ferr
				}
				if protocol.HasCode(ferr, protocol.CodeUnsupported) {
					return ferr
				}
				if protocol.HasCode(ferr, protocol.CodeConflict) {
					conflictRetries++
					if conflictRetries > 2 {
						return ferr
					}
				}
				var ce *protocol.CodedError
				if errors.As(ferr, &ce) && (strings.Contains(ce.Message, "unknown session") || strings.Contains(ce.Message, "not running") || strings.Contains(ce.Message, "stopped") || strings.Contains(ce.Message, "sandboxed")) {
					return ferr
				}
				if client.Unreachable(ferr) || errors.Is(ferr, net.ErrClosed) {
					_, _ = cm.reconnect(ctx, cur)
				}
			}
		}

		select {
		case <-time.After(wait):
			wait = min(wait*2, 2*time.Second)
		case <-ctx.Done():
			return nil
		}
	}
}

const (
	maxSSHAgentUpstreamSessions = 64
	sshAgentLocalRequestTimeout = 60 * time.Second
)

type localSSHAgentSession struct {
	localSock string
	reqCh     chan []byte
	done      chan struct{}
	closeOnce sync.Once

	connMu         sync.Mutex
	conn           net.Conn
	hadSessionBind bool
}

func newLocalSSHAgentSession(
	ctx context.Context,
	localSock string,
	sessionID uint32,
	sem chan struct{},
	writeReply func(uint32, []byte) error,
	wg *sync.WaitGroup,
) *localSSHAgentSession {
	s := &localSSHAgentSession{
		localSock: localSock,
		reqCh:     make(chan []byte, 16),
		done:      make(chan struct{}),
	}
	wg.Add(1)
	go func() {
		defer func() {
			s.closeConn()
			wg.Done()
		}()
		for {
			select {
			case <-ctx.Done():
				return
			case <-s.done:
				return
			case payload, ok := <-s.reqCh:
				if !ok {
					return
				}
				select {
				case sem <- struct{}{}:
				case <-ctx.Done():
					return
				case <-s.done:
					return
				}
				reply := s.query(ctx, payload)
				<-sem
				if err := writeReply(sessionID, reply); err != nil {
					return
				}
			}
		}
	}()
	return s
}

func (s *localSSHAgentSession) enqueue(ctx context.Context, payload []byte) bool {
	select {
	case s.reqCh <- payload:
		return true
	case <-s.done:
		return false
	case <-ctx.Done():
		return false
	}
}

func (s *localSSHAgentSession) close() {
	s.closeOnce.Do(func() {
		close(s.done)
		s.closeConn()
	})
}

func (s *localSSHAgentSession) closeConn() {
	s.connMu.Lock()
	c := s.conn
	s.conn = nil
	s.hadSessionBind = false
	s.connMu.Unlock()
	if c != nil {
		_ = c.Close()
	}
}

func (s *localSSHAgentSession) query(ctx context.Context, reqPayload []byte) []byte {
	if !protocol.IsAllowedSSHAgentRequest(reqPayload) {
		return []byte{protocol.SSHAgentMsgFailure}
	}
	for attempt := 0; attempt < 2; attempt++ {
		s.connMu.Lock()
		c := s.conn
		reused := c != nil
		s.connMu.Unlock()

		if !reused {
			dialer := net.Dialer{Timeout: 5 * time.Second}
			dialed, err := dialer.DialContext(ctx, "unix", s.localSock)
			if err != nil {
				return []byte{protocol.SSHAgentMsgFailure}
			}
			s.connMu.Lock()
			select {
			case <-s.done:
				s.connMu.Unlock()
				_ = dialed.Close()
				return []byte{protocol.SSHAgentMsgFailure}
			default:
				s.conn = dialed
				s.hadSessionBind = false
				c = dialed
			}
			s.connMu.Unlock()
		}

		rep, err := querySSHAgentConnWithContext(ctx, c, reqPayload)
		if err == nil && len(rep) > 0 {
			if protocol.IsSSHSessionBindExtensionFrame(reqPayload) && rep[0] != protocol.SSHAgentMsgFailure {
				s.connMu.Lock()
				if s.conn == c {
					s.hadSessionBind = true
				}
				s.connMu.Unlock()
			}
			return rep
		}

		s.connMu.Lock()
		wasBound := s.hadSessionBind
		if s.conn == c {
			s.conn = nil
			s.hadSessionBind = false
		}
		s.connMu.Unlock()
		_ = c.Close()

		if !reused || wasBound || ctx.Err() != nil {
			return []byte{protocol.SSHAgentMsgFailure}
		}
	}
	return []byte{protocol.SSHAgentMsgFailure}
}

func querySSHAgentConnWithContext(ctx context.Context, conn net.Conn, reqPayload []byte) ([]byte, error) {
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()

	_ = conn.SetDeadline(time.Now().Add(sshAgentLocalRequestTimeout))
	if err := protocol.WriteSSHAgentFrame(conn, reqPayload, protocol.MaxSSHAgentFrameSize); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	rep, err := protocol.ReadSSHAgentFrame(conn, protocol.MaxSSHAgentFrameSize)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, err
	}
	return rep, nil
}

func queryLocalSSHAgent(ctx context.Context, localSock string, reqPayload []byte) []byte {
	if !protocol.IsAllowedSSHAgentRequest(reqPayload) {
		return []byte{protocol.SSHAgentMsgFailure}
	}
	dialer := net.Dialer{Timeout: 5 * time.Second}
	conn, err := dialer.DialContext(ctx, "unix", localSock)
	if err != nil {
		return []byte{protocol.SSHAgentMsgFailure}
	}
	defer conn.Close()
	rep, err := querySSHAgentConnWithContext(ctx, conn, reqPayload)
	if err != nil || len(rep) == 0 {
		return []byte{protocol.SSHAgentMsgFailure}
	}
	return rep
}

func serveSSHAgentForwardStream(ctx context.Context, stream io.ReadWriteCloser, localSock string) error {
	streamCtx, cancelStream := context.WithCancel(ctx)
	defer cancelStream()

	var (
		writeMu  sync.Mutex
		writeErr error
	)
	writeFrame := func(id uint32, payload []byte) error {
		writeMu.Lock()
		err := protocol.WriteSSHAgentMuxFrame(stream, id, payload, protocol.MaxSSHAgentFrameSize)
		if err != nil && writeErr == nil {
			writeErr = err
		}
		writeMu.Unlock()
		if err != nil {
			cancelStream()
			_ = stream.Close()
		}
		return err
	}

	sem := make(chan struct{}, 32)
	var wg sync.WaitGroup
	var sessMu sync.Mutex
	sessions := make(map[uint32]*localSSHAgentSession)

	stop := context.AfterFunc(streamCtx, func() { _ = stream.Close() })
	defer func() {
		stop()
		cancelStream()
		_ = stream.Close()
		sessMu.Lock()
		for id, s := range sessions {
			s.close()
			delete(sessions, id)
		}
		sessMu.Unlock()
		wg.Wait()
	}()

	for {
		sessionID, reqPayload, err := protocol.ReadSSHAgentMuxFrame(stream, protocol.MaxSSHAgentFrameSize)
		if err != nil {
			writeMu.Lock()
			werr := writeErr
			writeMu.Unlock()
			if werr != nil {
				return werr
			}
			return err
		}
		if sessionID == 0 {
			if werr := writeFrame(0, nil); werr != nil {
				return werr
			}
			continue
		}
		if len(reqPayload) == 0 {
			// Client connection closed on remote proxy: tear down persistent upstream Unix socket.
			sessMu.Lock()
			s, ok := sessions[sessionID]
			if ok {
				delete(sessions, sessionID)
			}
			sessMu.Unlock()
			if ok {
				s.close()
			}
			continue
		}

		sessMu.Lock()
		s, ok := sessions[sessionID]
		if !ok {
			if len(sessions) >= maxSSHAgentUpstreamSessions {
				sessMu.Unlock()
				if werr := writeFrame(sessionID, []byte{protocol.SSHAgentMsgFailure}); werr != nil {
					return werr
				}
				continue
			}
			s = newLocalSSHAgentSession(streamCtx, localSock, sessionID, sem, writeFrame, &wg)
			sessions[sessionID] = s
		}
		sessMu.Unlock()

		if !s.enqueue(streamCtx, reqPayload) {
			if streamCtx.Err() != nil {
				writeMu.Lock()
				werr := writeErr
				writeMu.Unlock()
				if werr != nil {
					return werr
				}
				return streamCtx.Err()
			}
		}
	}
}
