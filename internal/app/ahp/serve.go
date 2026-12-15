package ahp

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/gosuda/go-ahp/jsonrpc"
	"github.com/gosuda/go-ahp/wstransport"

	"github.com/ironpark/mako/internal/app/ahp/listenaddr"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/protocol"
	"github.com/ironpark/mako/internal/wire/transport"
)

type ahpTransport = jsonrpc.Transport

// Path is where the endpoint takes WebSocket connections.
const Path = "/ahp"

// Subprotocol is the WebSocket subprotocol negotiated when a browser client
// authenticates with BearerSubprotocolPrefix.
const Subprotocol = "ahp"

// BearerSubprotocolPrefix carries the bearer token in Sec-WebSocket-Protocol
// for browser clients that cannot set custom headers on WebSocket requests.
// Clients send Sec-WebSocket-Protocol: ahp, ahp-bearer.<token>; the server
// negotiates "ahp" and never echoes the token back.
const BearerSubprotocolPrefix = "ahp-bearer."

// ConnectionTokenQuery is the query parameter that carries the token of a VS
// Code remote agent host. VS Code sends its connection token only there.
const ConnectionTokenQuery = "tkn"

// vscodeDesktopOrigin is the Origin of a VS Code desktop window. No web page
// can send it, so it is let in like the endpoint's own origin.
const vscodeDesktopOrigin = "vscode-file://vscode-app"

const (
	defaultMaxConns  = 64
	defaultReadLimit = 1 << 20 // 1 MiB
	wsPingInterval   = 30 * time.Second
)

// Endpoint is where a Bridge is served.
type Endpoint struct {
	// Listen is a loopback host:port for WebSocket, with Token or TokenFile.
	// With AllowRemote, it can also be one IP address of this machine that
	// is not loopback, such as its tailnet address (listenaddr.Check).
	Listen string
	// AllowRemote lets Listen be an address that is not loopback. Every
	// interface (0.0.0.0, ::) and host names stay refused, and the port
	// must be fixed, not 0.
	AllowRemote bool
	// Socket is a Unix socket path for WebSocket without a token: its mode,
	// 0600, keeps other users out. "" for none.
	Socket string
	// Token is a static secret for the loopback endpoint when TokenFile is
	// empty.
	Token string
	// TokenFile is a 0600 file holding the loopback endpoint's secret. When
	// set, Serve reloads it dynamically when the file changes (supporting
	// live rotation via RotateToken) and rejects insecure file modes.
	TokenFile string
	// Origins are the browser origins, with scheme (http:// or https://)
	// and a path.Match host:port pattern, that may connect besides the
	// endpoint's own and the VS Code desktop origin (vscode-file://vscode-app).
	Origins []string
	// MaxConns bounds concurrent WebSocket connections across the endpoint.
	// Zero uses defaultMaxConns.
	MaxConns int
	// ReadLimit bounds a single inbound WebSocket message in bytes.
	// Zero uses defaultReadLimit.
	ReadLimit int64
	// OnListen, if set, is called with the bound TCP address ("host:port")
	// before serving begins, once it is checked against Listen.
	OnListen func(addr string)
}

// DaemonOptions configure ServeDaemon.
type DaemonOptions struct {
	Dir           string
	Run           string
	Config        config.AHP
	NodeID        string
	Log           *slog.Logger
	Dial          func(ctx context.Context) (*client.Client, error)
	DialConn      func(ctx context.Context) (net.Conn, error)
	OnListen      func(addr string)
	OnClientDelta func(delta int)
}

// ServeDaemon runs a Bridge and Endpoint for a daemon until ctx ends, ensuring
// the bridge's background loop is stopped and awaited even if Serve fails on
// startup.
func ServeDaemon(ctx context.Context, o DaemonOptions) {
	log := o.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	dial := o.Dial
	if dial == nil && o.DialConn != nil {
		dial = func(dctx context.Context) (*client.Client, error) {
			return client.DialFunc(dctx, o.DialConn)
		}
	}
	tokenPath := filepath.Join(o.Dir, "ahp-token")
	if _, err := Token(tokenPath); err != nil {
		log.Warn("ahp: no token", "err", err)
		return
	}
	b, err := New(Options{
		Dial:          dial,
		EpochFile:     filepath.Join(o.Dir, "ahp-epoch"),
		Version:       "mako revision " + strconv.Itoa(protocol.Revision),
		NodeID:        o.NodeID,
		AllowCreate:   o.Config.AllowCreate,
		OnClientDelta: o.OnClientDelta,
		Log:           log,
	})
	if err != nil {
		log.Warn("ahp: not started", "err", err)
		return
	}
	runCtx, cancelRun := context.WithCancel(ctx)
	runDone := make(chan struct{})
	go func() {
		defer close(runDone)
		if err := b.Run(runCtx); err != nil && runCtx.Err() == nil {
			log.Warn("ahp: bridge stopped", "err", err)
		}
	}()
	defer func() {
		cancelRun()
		_ = b.Close()
		<-runDone
	}()
	sockPath := filepath.Join(o.Run, "ahp.sock")
	log.Info("ahp: serving", "listen", o.Config.Listen, "socket", sockPath)
	if err := Serve(ctx, b, Endpoint{
		Listen:      o.Config.Listen,
		AllowRemote: o.Config.AllowRemote,
		Socket:      sockPath,
		TokenFile:   tokenPath,
		Origins:     o.Config.Origins,
		OnListen:    o.OnListen,
	}); err != nil {
		log.Warn("ahp: not served", "listen", o.Config.Listen, "err", err)
	}
}

type originPattern struct {
	scheme string
	host   string
}

func parseOriginPatterns(raw []string) ([]originPattern, error) {
	out := make([]originPattern, 0, len(raw))
	for _, s := range raw {
		scheme, rest, ok := strings.Cut(s, "://")
		if !ok {
			return nil, fmt.Errorf("ahp: origin %q must include scheme (http:// or https://)", s)
		}
		scheme = strings.ToLower(scheme)
		if scheme != "http" && scheme != "https" {
			return nil, fmt.Errorf("ahp: origin %q has unsupported scheme %q", s, scheme)
		}
		if rest == "" || strings.ContainsAny(rest, `/?#@\`) {
			return nil, fmt.Errorf("ahp: origin %q must be scheme://host[:port]", s)
		}
		hostPat := strings.ToLower(rest)
		if strings.ContainsAny(hostPat, "[]") {
			if !strings.HasPrefix(hostPat, "[") {
				return nil, fmt.Errorf("ahp: bad origin pattern %q: unexpected bracket", s)
			}
			closeIdx := strings.IndexByte(hostPat, ']')
			if closeIdx <= 1 {
				return nil, fmt.Errorf("ahp: bad origin pattern %q: invalid IPv6 host", s)
			}
			ipLit := hostPat[1:closeIdx]
			if net.ParseIP(ipLit) == nil || !strings.Contains(ipLit, ":") {
				return nil, fmt.Errorf("ahp: bad origin pattern %q: invalid IPv6 host %q", s, ipLit)
			}
			suffix := hostPat[closeIdx+1:]
			if strings.ContainsAny(suffix, "[]") || (suffix != "" && !strings.HasPrefix(suffix, ":")) {
				return nil, fmt.Errorf("ahp: bad origin pattern %q: invalid port suffix %q", s, suffix)
			}
			// Escape IPv6 brackets so path.Match matches them literally
			// instead of treating [...] as a character-class expression.
			hostPat = `\[` + ipLit + `\]` + suffix
		}
		if _, err := path.Match(hostPat, ""); err != nil {
			return nil, fmt.Errorf("ahp: bad origin pattern %q: %w", s, err)
		}
		out = append(out, originPattern{scheme: scheme, host: hostPat})
	}
	return out, nil
}

// Serve serves b on e until ctx ends.
func Serve(ctx context.Context, b *Bridge, e Endpoint) error {
	if err := listenaddr.Check(e.Listen, e.AllowRemote); err != nil {
		return err
	}
	if e.Token == "" && e.TokenFile == "" {
		return errors.New("ahp: the TCP endpoint needs a token")
	}
	var loader *tokenLoader
	if e.TokenFile != "" {
		l, err := newTokenLoader(e.TokenFile)
		if err != nil {
			return err
		}
		loader = l
	}
	origins, err := parseOriginPatterns(e.Origins)
	if err != nil {
		return err
	}
	maxConns := e.MaxConns
	if maxConns <= 0 {
		maxConns = defaultMaxConns
	}
	readLimit := e.ReadLimit
	if readLimit <= 0 {
		readLimit = defaultReadLimit
	}

	ln, err := net.Listen("tcp", e.Listen)
	if err != nil {
		return err
	}
	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		_ = ln.Close()
		return fmt.Errorf("ahp: bound address %s is not TCP", ln.Addr())
	}
	if err := listenaddr.CheckBound(e.Listen, tcpAddr.IP); err != nil {
		_ = ln.Close()
		return err
	}
	// boundIP is the address that a Host header can name besides loopback;
	// nil for a loopback endpoint.
	var boundIP net.IP
	if !tcpAddr.IP.IsLoopback() {
		boundIP = tcpAddr.IP
		if !privateOrTailnet(boundIP) {
			b.log.Warn("ahp: the listen address is neither private nor on a tailnet, and ws:// has no TLS", "addr", ln.Addr().String())
		}
	}

	var uln net.Listener
	if e.Socket != "" {
		uln, err = transport.Listen(e.Socket)
		if err != nil {
			_ = ln.Close()
			return err
		}
	}

	sem := make(chan struct{}, maxConns)
	tcpHandler := &wsHandler{
		serve:       b.ServeConn,
		requireAuth: true,
		staticToken: e.Token,
		tokenFile:   loader,
		origins:     origins,
		boundIP:     boundIP,
		boundPort:   tcpAddr.Port,
		checkHost:   true,
		sem:         sem,
		readLimit:   readLimit,
		pingEvery:   wsPingInterval,
		log:         b.log,
	}

	if e.OnListen != nil {
		e.OnListen(ln.Addr().String())
	}

	var srvWG sync.WaitGroup
	servers := []*http.Server{serveOn(ctx, &srvWG, ln, tcpHandler)}
	if uln != nil {
		unixHandler := &wsHandler{
			serve:       b.ServeConn,
			requireAuth: false,
			origins:     origins,
			checkHost:   false,
			sem:         sem,
			readLimit:   readLimit,
			pingEvery:   wsPingInterval,
			log:         b.log,
		}
		servers = append(servers, serveOn(ctx, &srvWG, uln, unixHandler))
	}

	<-ctx.Done()
	for _, s := range servers {
		sctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = s.Shutdown(sctx)
		cancel()
	}
	srvWG.Wait()
	return nil
}

func serveOn(ctx context.Context, wg *sync.WaitGroup, ln net.Listener, h http.Handler) *http.Server {
	mux := http.NewServeMux()
	mux.Handle(Path, h)
	s := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	wg.Go(func() {
		_ = s.Serve(ln)
	})
	return s
}

type wsHandler struct {
	serve       func(ctx context.Context, t ahpTransport) error
	requireAuth bool
	staticToken string
	tokenFile   *tokenLoader
	origins     []originPattern
	boundIP     net.IP
	boundPort   int
	checkHost   bool
	sem         chan struct{}
	readLimit   int64
	pingEvery   time.Duration
	log         *slog.Logger
}

func (h *wsHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h.checkHost && !validHostHeader(r.Host, h.boundIP, h.boundPort) {
		http.Error(w, "invalid host", http.StatusForbidden)
		return
	}
	if !h.originAllowed(r) {
		http.Error(w, "origin not allowed", http.StatusForbidden)
		return
	}
	if h.requireAuth {
		if r.URL.Query().Has("token") {
			w.Header().Set("WWW-Authenticate", `Bearer realm="ahp"`)
			http.Error(w, "token query parameter is not allowed", http.StatusUnauthorized)
			return
		}
		if !h.authorized(r) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="ahp"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
	}
	select {
	case h.sem <- struct{}{}:
		defer func() { <-h.sem }()
	default:
		http.Error(w, "too many connections", http.StatusServiceUnavailable)
		return
	}
	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		Subprotocols:       []string{Subprotocol},
		InsecureSkipVerify: true, // Host and scheme-aware Origin checks ran above.
	})
	if err != nil {
		return
	}
	c.SetReadLimit(h.readLimit)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	if h.pingEvery > 0 {
		go keepAliveWS(ctx, c, h.pingEvery)
	}
	_ = h.serve(ctx, wstransport.New(c))
	_ = c.Close(websocket.StatusNormalClosure, "")
}

func (h *wsHandler) currentToken() (string, error) {
	if h.tokenFile != nil {
		return h.tokenFile.get()
	}
	return h.staticToken, nil
}

func (h *wsHandler) authorized(r *http.Request) bool {
	want, err := h.currentToken()
	if err != nil {
		if h.log != nil {
			h.log.Warn("ahp: refusing connection with invalid token file", "err", err)
		}
		return false
	}
	if want == "" {
		return false
	}
	got := ""
	if auth := r.Header.Get("Authorization"); auth != "" {
		scheme, cred, ok := strings.Cut(auth, " ")
		if ok && strings.EqualFold(scheme, "Bearer") {
			got = strings.TrimSpace(cred)
		}
	} else if got = bearerFromSubprotocol(r.Header.Values("Sec-WebSocket-Protocol")); got == "" {
		if v := r.URL.Query()[ConnectionTokenQuery]; len(v) == 1 {
			got = v[0]
		}
	}
	if got == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

func bearerFromSubprotocol(headers []string) string {
	hasAHP := false
	token := ""
	for _, hdr := range headers {
		for part := range strings.SplitSeq(hdr, ",") {
			p := strings.TrimSpace(part)
			if p == Subprotocol {
				hasAHP = true
				continue
			}
			if tok, ok := strings.CutPrefix(p, BearerSubprotocolPrefix); ok && tok != "" && token == "" {
				token = tok
			}
		}
	}
	if !hasAHP {
		return ""
	}
	return token
}

func (h *wsHandler) originAllowed(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" || origin == vscodeDesktopOrigin {
		return true
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	if u.Path != "" && u.Path != "/" {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return false
	}
	if h.checkHost && scheme == "http" && strings.EqualFold(u.Host, r.Host) {
		return true
	}
	host := strings.ToLower(u.Host)
	for _, p := range h.origins {
		if scheme == p.scheme {
			if ok, _ := path.Match(p.host, host); ok {
				return true
			}
		}
	}
	return false
}

// validHostHeader reports whether hostHdr names this endpoint: a loopback
// host, or boundIP when it is not nil, with the bound port. Host names other
// than localhost are refused, which keeps DNS rebinding out.
func validHostHeader(hostHdr string, boundIP net.IP, boundPort int) bool {
	if hostHdr == "" {
		return false
	}
	host, portStr, err := net.SplitHostPort(hostHdr)
	if err != nil {
		// Allow omitting default HTTP port 80 only if bound to port 80.
		// Without a port, an IPv6 address still needs its brackets.
		if boundPort != 80 {
			return false
		}
		host = hostHdr
		if inner, ok := strings.CutPrefix(host, "["); ok {
			if host, ok = strings.CutSuffix(inner, "]"); !ok || !strings.Contains(host, ":") {
				return false
			}
		} else if strings.Contains(host, ":") {
			return false
		}
	} else if port, err := strconv.Atoi(portStr); err != nil || port != boundPort {
		return false
	}
	if listenaddr.LoopbackHost(host) {
		return true
	}
	ip := net.ParseIP(host)
	return boundIP != nil && ip != nil && ip.Equal(boundIP)
}

// tailnetNets are the address ranges of a Tailscale tailnet: the shared
// address space 100.64.0.0/10 and the Tailscale IPv6 prefix.
var tailnetNets = []*net.IPNet{
	{IP: net.IPv4(100, 64, 0, 0), Mask: net.CIDRMask(10, 32)},
	{IP: net.ParseIP("fd7a:115c:a1e0::"), Mask: net.CIDRMask(48, 128)},
}

// privateOrTailnet reports whether ip is a private address (RFC 1918, RFC
// 4193) or a tailnet address, which other networks do not reach.
func privateOrTailnet(ip net.IP) bool {
	if ip.IsPrivate() {
		return true
	}
	for _, n := range tailnetNets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

func keepAliveWS(ctx context.Context, c *websocket.Conn, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			pctx, cancel := context.WithTimeout(ctx, every)
			err := c.Ping(pctx)
			cancel()
			if err != nil {
				_ = c.CloseNow()
				return
			}
		}
	}
}

// tokenLoader reloads a 0600 token file whenever it is replaced or modified.
type tokenLoader struct {
	path string

	mu    sync.Mutex
	info  os.FileInfo
	token string
}

func newTokenLoader(path string) (*tokenLoader, error) {
	l := &tokenLoader{path: path}
	if _, err := l.get(); err != nil {
		return nil, err
	}
	return l, nil
}

func (l *tokenLoader) get() (string, error) {
	lfi, err := os.Lstat(l.path)
	if err != nil {
		return "", err
	}
	if err := checkTokenFileInfo(l.path, lfi); err != nil {
		return "", err
	}
	l.mu.Lock()
	if l.info != nil && os.SameFile(l.info, lfi) && l.info.ModTime().Equal(lfi.ModTime()) && l.info.Size() == lfi.Size() && l.info.Mode() == lfi.Mode() {
		tok := l.token
		l.mu.Unlock()
		return tok, nil
	}
	l.mu.Unlock()

	tok, ffi, err := readTokenFile(l.path)
	if err != nil {
		return "", err
	}
	l.mu.Lock()
	l.info, l.token = ffi, tok
	l.mu.Unlock()
	return tok, nil
}

func checkTokenFileInfo(path string, fi os.FileInfo) error {
	if fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("ahp: token file %s must not be a symlink", path)
	}
	if !fi.Mode().IsRegular() {
		return fmt.Errorf("ahp: token file %s must be a regular file", path)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		return fmt.Errorf("ahp: token file %s has mode %04o, want 0600", path, fi.Mode().Perm())
	}
	return nil
}

func readTokenFile(path string) (string, os.FileInfo, error) {
	lfi, err := os.Lstat(path)
	if err != nil {
		return "", nil, err
	}
	if err := checkTokenFileInfo(path, lfi); err != nil {
		return "", nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		return "", nil, err
	}
	defer f.Close()
	ffi, err := f.Stat()
	if err != nil {
		return "", nil, err
	}
	if !os.SameFile(lfi, ffi) {
		return "", nil, fmt.Errorf("ahp: token file %s changed while opening", path)
	}
	if err := checkTokenFileInfo(path, ffi); err != nil {
		return "", nil, err
	}
	b, err := io.ReadAll(io.LimitReader(f, 4096))
	if err != nil {
		return "", nil, err
	}
	t := strings.TrimSpace(string(b))
	if t == "" {
		return "", nil, fmt.Errorf("ahp: token file %s is empty", path)
	}
	return t, ffi, nil
}

func writeTokenAtomic(path, token string, replace bool) (string, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	tmp := filepath.Join(dir, ".ahp-token-"+randomID())
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmp)
		}
	}()
	if _, err := f.WriteString(token + "\n"); err != nil {
		_ = f.Close()
		return "", err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	if !replace {
		if err := os.Link(tmp, path); err == nil {
			return token, nil
		} else if errors.Is(err, os.ErrExist) {
			tok, _, rerr := readTokenFile(path)
			if rerr != nil {
				return "", rerr
			}
			return tok, nil
		}
		// Fall back to atomic rename where hard links are unsupported.
	}
	if err := os.Rename(tmp, path); err != nil {
		return "", err
	}
	cleanup = false
	return token, nil
}

func generateToken() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw), nil
}

// Token returns the endpoint's secret kept at path, creating it atomically
// with mode 0600 on the first call and verifying the mode of an existing file.
func Token(path string) (string, error) {
	tok, _, err := readTokenFile(path)
	if err == nil {
		return tok, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	t, err := generateToken()
	if err != nil {
		return "", err
	}
	return writeTokenAtomic(path, t, false)
}

// RotateToken atomically replaces the secret at path with a new 0600 token.
// A running Serve configured with TokenFile adopts the new token on the next
// connection without restarting.
func RotateToken(path string) (string, error) {
	if fi, err := os.Lstat(path); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("ahp: token file %s must not be a symlink", path)
		}
		if !fi.Mode().IsRegular() {
			return "", fmt.Errorf("ahp: token file %s must be a regular file", path)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	t, err := generateToken()
	if err != nil {
		return "", err
	}
	return writeTokenAtomic(path, t, true)
}
