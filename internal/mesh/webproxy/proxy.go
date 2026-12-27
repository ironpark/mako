package webproxy

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ironpark/mako/internal/wire/transport"
)

// Policy defines the egress boundary enforced by an in-process proxy instance.
type Policy string

const (
	// PolicyDevBrowser allows the bound node's synthetic loopback authority
	// (n-<node>.localhost:<port>) and normal external HTTP/HTTPS egress.
	// Other nodes' synthetic hosts are always blocked; literal loopback is
	// blocked whenever BlockDirectLoopback is true.
	PolicyDevBrowser Policy = "dev"

	// PolicyAgentVerify allows ONLY the bound node's synthetic loopback
	// authority (optionally restricted to AllowedPorts). All external internet
	// hosts, literal loopback, and other nodes are denied.
	PolicyAgentVerify Policy = "agent-verify"

	// PolicyArtifact is default-deny: every network target is blocked unless
	// explicitly granted via AllowedPorts or AllowedExternalHosts.
	PolicyArtifact Policy = "artifact"
)

// NodeDialer opens a raw bidirectional stream to 127.0.0.1:port on nodeID.
type NodeDialer func(ctx context.Context, nodeID string, port int) (io.ReadWriteCloser, error)

// DirectDialer dials a regular network address (used for external egress in
// PolicyDevBrowser). Defaults to (&net.Dialer{Timeout: 15 * time.Second}).DialContext.
type DirectDialer func(ctx context.Context, network, addr string) (net.Conn, error)

// Config configures an immutable in-process proxy bound to a single
// (NodeID, Policy, session) tuple.
type Config struct {
	NodeID string
	Policy Policy

	// LocalNode indicates NodeID refers to this GUI machine rather than a
	// remote mesh/SSH node.
	LocalNode bool

	// BlockDirectLoopback denies literal loopback hosts (localhost, 127.0.0.1,
	// [::1], etc.) and blocks external hostnames that resolve to loopback/unspecified
	// IPs (DNS rebinding defense). Always enforced for remote nodes,
	// PolicyAgentVerify, and PolicyArtifact.
	BlockDirectLoopback bool

	// AllowedPorts, when non-empty, restricts bound-node loopback connections
	// to these TCP ports. Under PolicyArtifact, an empty AllowedPorts blocks
	// node loopback unless explicitly granted.
	AllowedPorts map[int]bool

	// AllowExternal permits direct egress to non-loopback external hosts under
	// PolicyAgentVerify while still enforcing BlockDirectLoopback (blocking
	// literal loopback, DNS rebinding to loopback/unspecified IPs, and other
	// nodes' synthetic hosts).
	AllowExternal bool

	// AllowedExternalHosts, when non-empty under restricted policies, permits
	// direct egress to these canonical hostnames only.
	AllowedExternalHosts map[string]bool

	// DialNode dials a loopback port on the bound node (e.g. via daemon Tunnel RPC).
	DialNode NodeDialer

	// DirectDial dials non-loopback external hosts (optional; defaults to net.Dialer).
	DirectDial DirectDialer

	// ResolveIP resolves external hostnames before direct egress so DNS rebinding
	// checks can inspect every address. Defaults to net.DefaultResolver.LookupIPAddr.
	ResolveIP func(ctx context.Context, host string) ([]net.IP, error)

	// DialTimeout bounds each upstream dial attempt. Defaults to 15s.
	DialTimeout time.Duration

	// Listener optionally supplies a pre-bound listener (e.g. a virtual test
	// listener). When nil, New listens on 127.0.0.1:0.
	Listener net.Listener
}

// Server is an authenticated in-process HTTP/WebSocket/CONNECT proxy bound to
// one immutable (NodeID, Policy, session) combination.
type Server struct {
	cfg  Config
	user string
	pass string

	ln        net.Listener
	httpSv    *http.Server
	tr        *http.Transport
	serveDone chan struct{}

	disconnected atomic.Bool
	closed       atomic.Bool

	mu          sync.Mutex
	activeConns map[io.Closer]struct{}
	allowPorts  map[int]bool
}

// New starts a new authenticated in-process proxy listening on 127.0.0.1:0.
func New(cfg Config) (*Server, error) {
	if cfg.Policy == "" {
		cfg.Policy = PolicyDevBrowser
	}
	if !cfg.LocalNode || cfg.Policy != PolicyDevBrowser {
		cfg.BlockDirectLoopback = true
	}
	if cfg.DialTimeout <= 0 {
		cfg.DialTimeout = 15 * time.Second
	}
	if cfg.DirectDial == nil {
		d := &net.Dialer{Timeout: cfg.DialTimeout, KeepAlive: 30 * time.Second}
		cfg.DirectDial = d.DialContext
	}

	user, err := randomHex(12)
	if err != nil {
		return nil, fmt.Errorf("webproxy: generate username: %w", err)
	}
	pass, err := randomHex(24)
	if err != nil {
		return nil, fmt.Errorf("webproxy: generate password: %w", err)
	}

	ln := cfg.Listener
	if ln == nil {
		ln, err = net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			return nil, fmt.Errorf("webproxy: listen: %w", err)
		}
	}

	s := &Server{
		cfg:         cfg,
		user:        user,
		pass:        pass,
		ln:          ln,
		serveDone:   make(chan struct{}),
		activeConns: make(map[io.Closer]struct{}),
	}
	if len(cfg.AllowedPorts) > 0 {
		s.allowPorts = make(map[int]bool, len(cfg.AllowedPorts))
		for p, ok := range cfg.AllowedPorts {
			if ok && p > 0 && p <= 65535 {
				s.allowPorts[p] = true
			}
		}
	}
	s.tr = &http.Transport{
		Proxy:                 nil, // never recurse into env proxies
		DialContext:           s.dialFromContext,
		DisableCompression:    true,
		ForceAttemptHTTP2:     false,
		MaxIdleConns:          32,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 2 * time.Second,
	}
	s.httpSv = &http.Server{
		Handler:           http.HandlerFunc(s.serveHTTP),
		ReadHeaderTimeout: 15 * time.Second,
	}
	go func() {
		defer close(s.serveDone)
		_ = s.httpSv.Serve(ln)
	}()
	return s, nil
}

// Addr returns the listener's host:port on 127.0.0.1.
func (s *Server) Addr() string {
	if s == nil || s.ln == nil {
		return ""
	}
	return s.ln.Addr().String()
}

// URL returns the http://127.0.0.1:<port> proxy URL for WebViewConfig.ProxyURL.
func (s *Server) URL() string {
	addr := s.Addr()
	if addr == "" {
		return ""
	}
	return "http://" + addr
}

// Credentials returns the profile-lifetime Basic authentication credentials.
func (s *Server) Credentials() (user, pass string) {
	if s == nil {
		return "", ""
	}
	return s.user, s.pass
}

// SetDisconnected marks whether the bound remote node is disconnected.
// Transitioning to disconnected immediately closes every active tunnel and
// idle connection (fail-closed).
func (s *Server) SetDisconnected(disconnected bool) {
	if s == nil {
		return
	}
	s.disconnected.Store(disconnected)
	if disconnected {
		s.CloseActiveTunnels()
	}
}

// AllowPort dynamically authorizes an additional loopback TCP port on the
// proxy's bound node (used when an agent explicitly navigates to a new port
// on its own node while keeping all other ports, nodes, and literal loopback blocked).
func (s *Server) AllowPort(port int) {
	if s == nil || port <= 0 || port > 65535 {
		return
	}
	s.mu.Lock()
	if s.allowPorts == nil {
		s.allowPorts = map[int]bool{}
	}
	s.allowPorts[port] = true
	s.mu.Unlock()
}

func (s *Server) portAllowed(port int) (restricted bool, allowed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.allowPorts) == 0 {
		return false, false
	}
	return true, s.allowPorts[port]
}

// CloseActiveTunnels immediately closes all active CONNECT/WebSocket/HTTP
// upstream tunnels and drops idle connections.
func (s *Server) CloseActiveTunnels() {
	if s == nil {
		return
	}
	if s.tr != nil {
		s.tr.CloseIdleConnections()
	}
	s.mu.Lock()
	conns := make([]io.Closer, 0, len(s.activeConns))
	for c := range s.activeConns {
		conns = append(conns, c)
	}
	clear(s.activeConns)
	s.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

// Close stops accepting new proxy connections and tears down all active tunnels.
func (s *Server) Close() error {
	if s == nil || !s.closed.CompareAndSwap(false, true) {
		return nil
	}
	s.CloseActiveTunnels()
	var err error
	if s.httpSv != nil {
		_ = s.httpSv.Close()
	}
	if s.ln != nil {
		err = s.ln.Close()
	}
	if s.serveDone != nil {
		<-s.serveDone
	}
	return err
}

func (s *Server) trackConn(c io.Closer, forNode bool) (func(), bool) {
	if c == nil {
		return func() {}, true
	}
	s.mu.Lock()
	if s.closed.Load() || (forNode && s.disconnected.Load()) {
		s.mu.Unlock()
		_ = c.Close()
		return func() {}, false
	}
	s.activeConns[c] = struct{}{}
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		delete(s.activeConns, c)
		s.mu.Unlock()
		_ = c.Close()
	}, true
}

// authenticate validates Proxy-Authorization: Basic <base64(user:pass)>.
// Missing or invalid credentials MUST fail with 407 + Proxy-Authenticate: Basic.
func (s *Server) authenticate(r *http.Request) bool {
	hdr := strings.TrimSpace(r.Header.Get("Proxy-Authorization"))
	if len(hdr) < 6 || !strings.EqualFold(hdr[:6], "Basic ") {
		return false
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(hdr[6:]))
	if err != nil {
		return false
	}
	u, p, ok := strings.Cut(string(raw), ":")
	if !ok {
		return false
	}
	uOK := subtle.ConstantTimeCompare([]byte(u), []byte(s.user)) == 1
	pOK := subtle.ConstantTimeCompare([]byte(p), []byte(s.pass)) == 1
	return uOK && pOK
}

func writeProxyAuthRequired(w http.ResponseWriter) {
	w.Header().Set("Proxy-Authenticate", `Basic realm="mako-proxy"`)
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusProxyAuthRequired)
	_, _ = io.WriteString(w, "proxy authentication required\n")
}

type routeKind int

const (
	routeDeny routeKind = iota
	routeNodeTunnel
	routeDirect
)

type resolvedRoute struct {
	kind routeKind
	host string
	port int
	err  string
}

// resolvePolicy decides whether and how (host, port) may be dialed under s.cfg.
func (s *Server) resolvePolicy(host string, port int) resolvedRoute {
	canon := CanonicalHost(host)
	if canon == "" || port <= 0 || port > 65535 {
		return resolvedRoute{kind: routeDeny, err: "invalid target authority"}
	}

	// 1. Bound node's synthetic loopback authority: ALWAYS pinned to DialNode.
	if MatchesSyntheticHost(canon, s.cfg.NodeID) {
		restricted, ok := s.portAllowed(port)
		if s.cfg.Policy == PolicyArtifact && !ok {
			return resolvedRoute{kind: routeDeny, err: "artifact policy denies node port"}
		}
		if restricted && !ok {
			return resolvedRoute{kind: routeDeny, err: "port not allowed by policy"}
		}
		return resolvedRoute{kind: routeNodeTunnel, host: canon, port: port}
	}

	// 2. Any OTHER node's synthetic loopback authority: ALWAYS denied.
	if IsSyntheticHost(canon) {
		return resolvedRoute{kind: routeDeny, err: "cross-node synthetic host blocked"}
	}

	// 3. Literal loopback / unspecified hosts.
	if IsLiteralLoopback(canon) {
		if s.cfg.BlockDirectLoopback || !s.cfg.LocalNode || s.cfg.Policy != PolicyDevBrowser {
			return resolvedRoute{kind: routeDeny, err: "literal loopback blocked"}
		}
		if restricted, ok := s.portAllowed(port); restricted && !ok {
			return resolvedRoute{kind: routeDeny, err: "local port not allowed"}
		}
		if s.cfg.DialNode != nil {
			return resolvedRoute{kind: routeNodeTunnel, host: canon, port: port}
		}
		return resolvedRoute{kind: routeDirect, host: "127.0.0.1", port: port}
	}

	// 4. External non-loopback hosts.
	switch s.cfg.Policy {
	case PolicyDevBrowser:
		return resolvedRoute{kind: routeDirect, host: canon, port: port}
	case PolicyAgentVerify:
		if s.cfg.AllowExternal || s.cfg.AllowedExternalHosts[canon] {
			return resolvedRoute{kind: routeDirect, host: canon, port: port}
		}
		return resolvedRoute{kind: routeDeny, err: "external egress blocked by policy"}
	case PolicyArtifact:
		if s.cfg.AllowedExternalHosts[canon] {
			return resolvedRoute{kind: routeDirect, host: canon, port: port}
		}
		return resolvedRoute{kind: routeDeny, err: "external egress blocked by policy"}
	default:
		return resolvedRoute{kind: routeDeny, err: "unknown policy"}
	}
}

type pinnedRouteKey struct{}

func (s *Server) dialRoute(ctx context.Context, route resolvedRoute) (net.Conn, error) {
	dialCtx, cancel := context.WithTimeout(ctx, s.cfg.DialTimeout)
	defer cancel()

	switch route.kind {
	case routeNodeTunnel:
		if s.disconnected.Load() {
			return nil, errors.New("bound node disconnected")
		}
		if s.cfg.DialNode == nil {
			return nil, errors.New("node tunnel dialer unavailable")
		}
		rwc, err := s.cfg.DialNode(dialCtx, s.cfg.NodeID, route.port)
		if err != nil {
			return nil, err
		}
		if conn, ok := rwc.(net.Conn); ok {
			return conn, nil
		}
		return &rwcNetConn{ReadWriteCloser: rwc}, nil

	case routeDirect:
		if s.cfg.BlockDirectLoopback {
			// Guard against DNS rebinding to loopback/unspecified/link-local IPs
			// when direct loopback is blocked (remote nodes & restricted policies).
			return s.dialDirectSafe(dialCtx, route.host, route.port)
		}
		return s.cfg.DirectDial(dialCtx, "tcp", net.JoinHostPort(route.host, strconv.Itoa(route.port)))

	default:
		return nil, errors.New("route denied")
	}
}

func (s *Server) dialDirectSafe(ctx context.Context, host string, port int) (net.Conn, error) {
	if ip := net.ParseIP(host); ip != nil {
		if isDisallowedExternalIP(ip) {
			return nil, fmt.Errorf("direct loopback IP %s blocked", ip)
		}
		return s.cfg.DirectDial(ctx, "tcp", net.JoinHostPort(ip.String(), strconv.Itoa(port)))
	}
	var resolved []net.IP
	if s.cfg.ResolveIP != nil {
		var err error
		resolved, err = s.cfg.ResolveIP(ctx, host)
		if err != nil {
			return nil, err
		}
	} else {
		ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
		if err != nil {
			return nil, err
		}
		resolved = make([]net.IP, 0, len(ips))
		for _, ipa := range ips {
			resolved = append(resolved, ipa.IP)
		}
	}
	if len(resolved) == 0 {
		return nil, fmt.Errorf("no addresses for %s", host)
	}
	var allowed []net.IP
	for _, ip := range resolved {
		if isDisallowedExternalIP(ip) {
			return nil, fmt.Errorf("host %s resolved to disallowed loopback IP %s", host, ip)
		}
		allowed = append(allowed, ip)
	}
	var lastErr error
	for _, ip := range allowed {
		conn, err := s.cfg.DirectDial(ctx, "tcp", net.JoinHostPort(ip.String(), strconv.Itoa(port)))
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

func isDisallowedExternalIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	return ip.IsLoopback() || ip.IsUnspecified()
}

func (s *Server) dialFromContext(ctx context.Context, _, _ string) (net.Conn, error) {
	route, ok := ctx.Value(pinnedRouteKey{}).(resolvedRoute)
	if !ok {
		return nil, errors.New("missing pinned proxy route")
	}
	return s.dialRoute(ctx, route)
}

func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if !s.authenticate(r) {
		writeProxyAuthRequired(w)
		return
	}
	if r.Method == http.MethodConnect {
		s.handleConnect(w, r)
		return
	}
	s.handleHTTPOrUpgrade(w, r)
}

func (s *Server) handleConnect(w http.ResponseWriter, r *http.Request) {
	host, port, err := splitAuthority(r.Host, 443)
	if err != nil {
		http.Error(w, "invalid CONNECT authority", http.StatusBadRequest)
		return
	}
	route := s.resolvePolicy(host, port)
	if route.kind == routeDeny {
		http.Error(w, route.err, http.StatusForbidden)
		return
	}

	upstream, err := s.dialRoute(r.Context(), route)
	if err != nil {
		http.Error(w, "upstream unavailable: "+err.Error(), http.StatusBadGateway)
		return
	}
	cleanupUp, ok := s.trackConn(upstream, route.kind == routeNodeTunnel)
	if !ok {
		http.Error(w, "upstream unavailable: bound node disconnected", http.StatusBadGateway)
		return
	}
	defer cleanupUp()

	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijacking not supported", http.StatusInternalServerError)
		return
	}
	clientConn, buf, err := hj.Hijack()
	if err != nil {
		return
	}
	cleanupClient, ok := s.trackConn(clientConn, route.kind == routeNodeTunnel)
	if !ok {
		return
	}
	defer cleanupClient()

	if _, err := io.WriteString(clientConn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}

	// Drain any bytes already buffered by net/http's bufio.Reader before splicing.
	var clientReader io.Reader = clientConn
	if buf != nil && buf.Reader.Buffered() > 0 {
		clientReader = io.MultiReader(buf.Reader, clientConn)
	}
	spliceConns(r.Context(), upstream, clientConn, clientReader)
}

func (s *Server) handleHTTPOrUpgrade(w http.ResponseWriter, r *http.Request) {
	// Plain HTTP proxy requests MUST provide an absolute URI with a host;
	// routing is pinned strictly to r.URL (ignoring Host header tampering).
	if r.URL == nil || r.URL.Host == "" {
		http.Error(w, "absolute proxy URL required", http.StatusBadRequest)
		return
	}
	scheme := strings.ToLower(r.URL.Scheme)
	if scheme != "http" && scheme != "https" {
		http.Error(w, "unsupported proxy scheme", http.StatusForbidden)
		return
	}
	defaultPort := 80
	if scheme == "https" {
		defaultPort = 443
	}
	host, port, err := splitAuthority(r.URL.Host, defaultPort)
	if err != nil {
		http.Error(w, "invalid target host", http.StatusBadRequest)
		return
	}
	route := s.resolvePolicy(host, port)
	if route.kind == routeDeny {
		http.Error(w, route.err, http.StatusForbidden)
		return
	}

	if isUpgradeRequest(r) {
		s.handleUpgrade(w, r, route)
		return
	}

	outReq := r.Clone(context.WithValue(r.Context(), pinnedRouteKey{}, route))
	outReq.RequestURI = ""
	outReq.URL.Scheme = scheme
	outReq.URL.Host = r.URL.Host
	// Pin Host header to the verified URL authority so Host smuggling cannot
	// diverge from the dialed target.
	outReq.Host = r.URL.Host
	stripProxyHeaders(outReq.Header)

	resp, err := s.tr.RoundTrip(outReq)
	if err != nil {
		http.Error(w, "upstream error: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()

	dst := w.Header()
	copyHeaders(dst, resp.Header)
	stripProxyHeaders(dst)
	w.WriteHeader(resp.StatusCode)
	_, _ = io.Copy(w, resp.Body)
}

func (s *Server) handleUpgrade(w http.ResponseWriter, r *http.Request, route resolvedRoute) {
	upstream, err := s.dialRoute(r.Context(), route)
	if err != nil {
		http.Error(w, "upstream unavailable: "+err.Error(), http.StatusBadGateway)
		return
	}
	cleanupUp, ok := s.trackConn(upstream, route.kind == routeNodeTunnel)
	if !ok {
		http.Error(w, "upstream unavailable: bound node disconnected", http.StatusBadGateway)
		return
	}
	defer cleanupUp()

	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijacking not supported", http.StatusInternalServerError)
		return
	}
	clientConn, buf, err := hj.Hijack()
	if err != nil {
		return
	}
	cleanupClient, ok := s.trackConn(clientConn, route.kind == routeNodeTunnel)
	if !ok {
		return
	}
	defer cleanupClient()

	outReq := r.Clone(r.Context())
	outReq.RequestURI = ""
	outReq.URL = &url.URL{
		Path:     r.URL.Path,
		RawPath:  r.URL.RawPath,
		RawQuery: r.URL.RawQuery,
	}
	if outReq.URL.Path == "" {
		outReq.URL.Path = "/"
	}
	outReq.Host = r.URL.Host
	stripProxyAuthOnly(outReq.Header)

	if err := outReq.Write(upstream); err != nil {
		_, _ = io.WriteString(clientConn, "HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\n\r\n")
		return
	}

	var clientReader io.Reader = clientConn
	if buf != nil && buf.Reader.Buffered() > 0 {
		clientReader = io.MultiReader(buf.Reader, clientConn)
	}
	spliceConns(r.Context(), upstream, clientConn, clientReader)
}

func isUpgradeRequest(r *http.Request) bool {
	if r.Header.Get("Upgrade") == "" {
		return false
	}
	for _, v := range r.Header.Values("Connection") {
		for _, tok := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(tok), "upgrade") {
				return true
			}
		}
	}
	return false
}

func stripProxyAuthOnly(h http.Header) {
	h.Del("Proxy-Authorization")
	h.Del("Proxy-Authenticate")
	h.Del("Proxy-Connection")
}

func stripProxyHeaders(h http.Header) {
	stripProxyAuthOnly(h)
	for _, v := range h.Values("Connection") {
		for _, tok := range strings.Split(v, ",") {
			if k := strings.TrimSpace(tok); k != "" {
				h.Del(k)
			}
		}
	}
	h.Del("Connection")
	h.Del("Keep-Alive")
	h.Del("TE")
	h.Del("Trailers")
	h.Del("Transfer-Encoding")
	h.Del("Upgrade")
}

func copyHeaders(dst, src http.Header) {
	for k, vals := range src {
		for _, v := range vals {
			dst.Add(k, v)
		}
	}
}

func splitAuthority(authority string, defaultPort int) (string, int, error) {
	authority = strings.TrimSpace(authority)
	if authority == "" {
		return "", 0, errors.New("empty authority")
	}
	if strings.HasPrefix(authority, "[") && strings.HasSuffix(authority, "]") {
		return strings.TrimSuffix(strings.TrimPrefix(authority, "["), "]"), defaultPort, nil
	}
	host, portStr, err := net.SplitHostPort(authority)
	if err != nil {
		// No explicit port.
		if strings.Contains(authority, ":") {
			return "", 0, err
		}
		return authority, defaultPort, nil
	}
	p, err := strconv.Atoi(portStr)
	if err != nil || p <= 0 || p > 65535 {
		return "", 0, fmt.Errorf("invalid port %q", portStr)
	}
	return host, p, nil
}

// halfClosedIdle is how long a tunnel outlives the browser's end of it with
// nothing coming from the other. A browser that has gone looks like one that
// has only sent all it will, and a server need not answer that.
const halfClosedIdle = time.Minute

// spliceConns joins up and client until both have ended, or client has and up
// is quiet, then closes both. clientReader is what client sends, with what of
// it was read already.
func spliceConns(ctx context.Context, up, client net.Conn, clientReader io.Reader) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	far := io.ReadWriteCloser(up)
	if c, ok := up.(*rwcNetConn); ok {
		far = c.ReadWriteCloser // which may close its write half
	}
	near := &clientEnd{Conn: client, r: clientReader, giveUp: cancel}
	_ = transport.Splice(ctx, near, far)
	if t := near.idle.Load(); t != nil {
		t.Stop()
	}
}

// clientEnd is the browser's connection in a splice. Once it has ended what
// it sends, giveUp is called when nothing was written to it for halfClosedIdle.
type clientEnd struct {
	net.Conn
	r      io.Reader
	giveUp func()
	idle   atomic.Pointer[time.Timer] // nil until r has ended
}

func (c *clientEnd) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if err == io.EOF {
		c.idle.Store(time.AfterFunc(halfClosedIdle, c.giveUp))
	}
	return n, err
}

func (c *clientEnd) Write(p []byte) (int, error) {
	if t := c.idle.Load(); t != nil {
		t.Reset(halfClosedIdle)
	}
	return c.Conn.Write(p)
}

func (c *clientEnd) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return errors.ErrUnsupported
}

func randomHex(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// rwcNetConn adapts an io.ReadWriteCloser (such as a daemon Tunnel stream) to
// net.Conn so it can be returned from http.Transport.DialContext and spliced.
type rwcNetConn struct {
	io.ReadWriteCloser
}

func (c *rwcNetConn) LocalAddr() net.Addr              { return dummyAddr("mako-local") }
func (c *rwcNetConn) RemoteAddr() net.Addr             { return dummyAddr("mako-node") }
func (c *rwcNetConn) SetDeadline(time.Time) error      { return nil }
func (c *rwcNetConn) SetReadDeadline(time.Time) error  { return nil }
func (c *rwcNetConn) SetWriteDeadline(time.Time) error { return nil }

type dummyAddr string

func (a dummyAddr) Network() string { return "tcp" }
func (a dummyAddr) String() string  { return string(a) }

// unused import guard check: bufio is used via Hijack's *bufio.ReadWriter.
var _ *bufio.ReadWriter
