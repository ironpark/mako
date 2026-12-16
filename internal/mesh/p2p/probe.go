package p2p

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"syscall"
	"time"

	"gosuda.org/ivnp/foundation"
)

const (
	probeALPN                = "mako-probe/1"
	probeMaxBytes            = 64 << 10
	probeReadTimeout         = 2 * time.Second
	maxConcurrentProbes      = 32
	maxProbedRouterInfoAddrs = 8
	maxProbedRouterInfoIPs   = 2
)

// ProbeResult is what a local Mako IVNP probe endpoint returns: the remote
// node's canonical .b32.i2p peer ID, optional signed "lan" RouterInfo, and the
// connected remote IP observed on the TCP socket.
type ProbeResult struct {
	ID         PeerID
	RouterInfo []byte
	RemoteIP   netip.Addr
}

type probePayload struct {
	B32        string `json:"b32"`
	RouterInfo string `json:"router_info,omitempty"`
}

type probeServer struct {
	ln       net.Listener
	tlsCfg   *tls.Config
	getInfo  func() (string, []byte)
	sem      chan struct{}
	wg       sync.WaitGroup
	done     chan struct{}
	stopOnce sync.Once
}

func newProbeServer(bindAddr string, getInfo func() (string, []byte)) (*probeServer, error) {
	cert, err := generateProbeCert()
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", bindAddr)
	if err != nil {
		return nil, err
	}
	s := &probeServer{
		ln: ln,
		tlsCfg: &tls.Config{
			Certificates: []tls.Certificate{cert},
			MinVersion:   tls.VersionTLS13,
			NextProtos:   []string{probeALPN},
		},
		getInfo: getInfo,
		sem:     make(chan struct{}, maxConcurrentProbes),
		done:    make(chan struct{}),
	}
	go s.serve()
	return s, nil
}

func (s *probeServer) addr() string {
	if s == nil || s.ln == nil {
		return ""
	}
	return s.ln.Addr().String()
}

func (s *probeServer) port() int {
	if s == nil || s.ln == nil {
		return 0
	}
	if ta, ok := s.ln.Addr().(*net.TCPAddr); ok {
		return ta.Port
	}
	return 0
}

func (s *probeServer) close() {
	if s == nil {
		return
	}
	s.stopOnce.Do(func() {
		_ = s.ln.Close()
		<-s.done
		s.wg.Wait()
	})
}

func (s *probeServer) serve() {
	defer close(s.done)
	for {
		raw, err := s.ln.Accept()
		if err != nil {
			return
		}
		select {
		case s.sem <- struct{}{}:
			s.wg.Add(1)
			go func(c net.Conn) {
				defer s.wg.Done()
				defer func() { <-s.sem }()
				s.handleConn(c)
			}(raw)
		default:
			_ = raw.Close()
		}
	}
}

func (s *probeServer) handleConn(raw net.Conn) {
	defer raw.Close()
	_ = raw.SetDeadline(time.Now().Add(probeReadTimeout))
	tc := tls.Server(raw, s.tlsCfg)
	if err := tc.Handshake(); err != nil {
		return
	}
	if tc.ConnectionState().NegotiatedProtocol != probeALPN {
		return
	}
	b32, ri := s.getInfo()
	if b32 == "" {
		return
	}
	payload := probePayload{B32: b32}
	if len(ri) > 0 {
		payload.RouterInfo = base64.StdEncoding.EncodeToString(ri)
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return
	}
	body = append(body, '\n')
	_, _ = tc.Write(body)
	_ = tc.CloseWrite()
}

func generateProbeCert() (tls.Certificate, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return tls.Certificate{}, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return tls.Certificate{}, err
	}
	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber:          serial,
		Subject:               pkix.Name{CommonName: "mako-probe"},
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(10 * 365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, priv)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{
		Certificate: [][]byte{der},
		PrivateKey:  priv,
	}, nil
}

// ProbeInfo connects to addr over TLS 1.3 (ALPN "mako-probe/1") and reads the
// remote node's .b32.i2p peer ID and optional "lan" RouterInfo.
//
// InsecureSkipVerify is intentional: the probe is an unauthenticated discovery
// bootstrap hint. Cryptographic peer identity is enforced afterward by IVNP's
// end-to-end destination handshake and Mako's SSH key/cert trust protocol.
func ProbeInfo(ctx context.Context, addr string) (ProbeResult, error) {
	return ProbeInfoWithControl(ctx, addr, nil)
}

// ProbeInfoWithControl behaves like ProbeInfo while applying an optional
// net.Dialer.Control hook (such as Android Network.bindSocket) to the TCP dial.
func ProbeInfoWithControl(ctx context.Context, addr string, control func(network, address string, c syscall.RawConn) error) (ProbeResult, error) {
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, probeReadTimeout)
		defer cancel()
	}
	dialer := &tls.Dialer{
		NetDialer: &net.Dialer{Control: control},
		Config: &tls.Config{
			InsecureSkipVerify: true, //nolint:gosec // discovery hint only; IVNP destination key + SSH trust authenticate peer
			MinVersion:         tls.VersionTLS13,
			NextProtos:         []string{probeALPN},
		},
	}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return ProbeResult{}, err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	var remoteIP netip.Addr
	if ta, ok := conn.RemoteAddr().(*net.TCPAddr); ok {
		if ip, ok := netip.AddrFromSlice(ta.IP); ok {
			remoteIP = ip.Unmap()
		}
	} else if conn.RemoteAddr() != nil {
		if ap, err := netip.ParseAddrPort(conn.RemoteAddr().String()); err == nil {
			remoteIP = ap.Addr().Unmap()
		}
	}
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	body, err := io.ReadAll(io.LimitReader(conn, probeMaxBytes+1))
	if err != nil {
		return ProbeResult{}, err
	}
	if len(body) > probeMaxBytes {
		return ProbeResult{}, errors.New("p2p: probe response too large")
	}
	var payload probePayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return ProbeResult{}, fmt.Errorf("p2p: invalid probe response: %w", err)
	}
	id, err := ParsePeerID(payload.B32)
	if err != nil {
		return ProbeResult{}, err
	}
	var ri []byte
	if payload.RouterInfo != "" {
		ri, err = base64.StdEncoding.DecodeString(payload.RouterInfo)
		if err != nil {
			return ProbeResult{}, fmt.Errorf("p2p: invalid probe router_info: %w", err)
		}
	}
	return ProbeResult{ID: id, RouterInfo: ri, RemoteIP: remoteIP}, nil
}

// Probe learns the IVNP peer ID of the Mako daemon listening at addr (host:port).
func Probe(ctx context.Context, addr string) (PeerID, error) {
	res, err := ProbeInfo(ctx, addr)
	if err != nil {
		return "", err
	}
	return res.ID, nil
}

// ResolveInfo probes addr (host:port) and returns its ProbeResult along with
// normalized host:port dial hints.
func ResolveInfo(ctx context.Context, addr string) (ProbeResult, []string, error) {
	return ResolveInfoWithControl(ctx, addr, nil)
}

// ResolveInfoWithControl behaves like ResolveInfo with an optional socket
// control hook on the TCP probe dialer.
func ResolveInfoWithControl(ctx context.Context, addr string, control func(network, address string, c syscall.RawConn) error) (ProbeResult, []string, error) {
	addrs, err := AddrsOf(addr)
	if err != nil {
		return ProbeResult{}, nil, err
	}
	res, err := ProbeInfoWithControl(ctx, addr, control)
	if err != nil {
		return ProbeResult{}, nil, err
	}
	return res, addrs, nil
}

// Resolve is the host at addr, a host and its port: its peer ID, by a Probe,
// and its host:port address list, by AddrsOf.
func Resolve(ctx context.Context, addr string) (PeerID, []string, error) {
	res, addrs, err := ResolveInfo(ctx, addr)
	if err != nil {
		return "", nil, err
	}
	return res.ID, addrs, nil
}

// validateProbedRouterInfo defends against SSRF and NetDB poisoning from
// untrusted local/Tailscale probe responses before importing raw into "lan".
func validateProbedRouterInfo(raw []byte, probedAddr string, probedIP netip.Addr, allowLoopback bool) error {
	if len(raw) == 0 {
		return errors.New("p2p: empty router info")
	}
	ri, err := foundation.NetworkDatabaseParseRouterInfo(raw)
	if err != nil {
		return fmt.Errorf("p2p: parse router info: %w", err)
	}
	if ok, err := ri.Verify(); err != nil {
		return fmt.Errorf("p2p: verify router info: %w", err)
	} else if !ok {
		return errors.New("p2p: router info signature invalid")
	}
	if probedIP.IsValid() {
		probedIP = probedIP.Unmap()
	} else if probedAddr != "" {
		if host, _, splitErr := net.SplitHostPort(probedAddr); splitErr == nil {
			if ip, parseErr := netip.ParseAddr(host); parseErr == nil {
				probedIP = ip.Unmap()
			}
		} else if ip, parseErr := netip.ParseAddr(probedAddr); parseErr == nil {
			probedIP = ip.Unmap()
		}
	}
	if probedIP.IsValid() {
		if !isBasePermittedIP(probedIP, allowLoopback) {
			return fmt.Errorf("p2p: probed peer address %s rejected by LAN SSRF policy", probedIP)
		}
	}
	probedIsLocal := probedIP.IsValid() && (isRFC1918(probedIP) || isCGNAT(probedIP))

	addrs := ri.Addresses()
	validAddrCount := 0
	matchedProbedIP := !probedIP.IsValid()
	distinctIPs := make(map[netip.Addr]struct{}, maxProbedRouterInfoIPs)
	var secondaryIP netip.Addr
	for {
		addr, ok, iterErr := addrs.Next()
		if iterErr != nil {
			return fmt.Errorf("p2p: iterate router info addresses: %w", iterErr)
		}
		if !ok {
			break
		}
		var hostStr, portStr string
		it := addr.Options.Iterator()
		for {
			k, v, more, mErr := it.Next()
			if mErr != nil {
				return fmt.Errorf("p2p: iterate router address options: %w", mErr)
			}
			if !more {
				break
			}
			switch string(k) {
			case "host":
				hostStr = string(v)
			case "port":
				portStr = string(v)
			}
		}
		if hostStr == "" {
			continue
		}
		ip, parseErr := netip.ParseAddr(hostStr)
		if parseErr != nil {
			return fmt.Errorf("p2p: router info contains non-IP host %q", hostStr)
		}
		ip = ip.Unmap()
		if !isBasePermittedIP(ip, allowLoopback) {
			return fmt.Errorf("p2p: router info address %s rejected by LAN SSRF policy", ip)
		}
		if portStr == "" {
			return fmt.Errorf("p2p: router info missing port for host %s", ip)
		}
		p, pErr := strconv.Atoi(portStr)
		if pErr != nil || p < 1 || p > 65535 {
			return fmt.Errorf("p2p: router info invalid port %q", portStr)
		}
		if probedIP.IsValid() {
			if ip == probedIP {
				matchedProbedIP = true
			} else if probedIsLocal && isOppositeLocalRange(probedIP, ip) {
				// Allow at most one dual-homed partner IP (RFC1918 <-> Tailscale CGNAT IPv4)
				// so a LAN+Tailscale desktop's signed RouterInfo validates while blocking
				// arbitrary cross-host internal NetDB poisoning and fd7a:: -> CGNAT relaxation.
				if !secondaryIP.IsValid() {
					secondaryIP = ip
				} else if ip != secondaryIP {
					return fmt.Errorf("p2p: router info address %s rejected by LAN SSRF policy", ip)
				}
			} else {
				return fmt.Errorf("p2p: router info address %s does not match probed peer %s", ip, probedIP)
			}
		} else if !ip.IsPrivate() && !isCGNAT(ip) && !ip.IsLoopback() {
			return fmt.Errorf("p2p: router info address %s rejected by LAN SSRF policy", ip)
		}
		distinctIPs[ip] = struct{}{}
		if len(distinctIPs) > maxProbedRouterInfoIPs {
			return fmt.Errorf("p2p: router info exceeds maximum distinct IPs (%d)", maxProbedRouterInfoIPs)
		}
		validAddrCount++
		if validAddrCount > maxProbedRouterInfoAddrs {
			return fmt.Errorf("p2p: router info exceeds maximum address count (%d)", maxProbedRouterInfoAddrs)
		}
	}
	if validAddrCount == 0 {
		return errors.New("p2p: router info has no transport host addresses")
	}
	if !matchedProbedIP {
		return fmt.Errorf("p2p: router info does not advertise probed peer %s", probedIP)
	}
	return nil
}

func isBasePermittedIP(ip netip.Addr, allowLoopback bool) bool {
	if !ip.IsValid() || ip.Zone() != "" || ip.IsUnspecified() || ip.IsMulticast() {
		return false
	}
	if ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
		return false
	}
	if ip.IsLoopback() {
		return allowLoopback
	}
	return true
}

func isRFC1918(ip netip.Addr) bool {
	return ip.Is4() && ip.IsPrivate()
}

func isOppositeLocalRange(a, b netip.Addr) bool {
	if isRFC1918(a) {
		return isCGNAT(b)
	}
	if isCGNAT(a) {
		return isRFC1918(b)
	}
	return false
}

// isPermittedHintIP reports whether raw (host:port) names a literal IP allowed
// for automatic probe hints (private RFC1918, Tailscale CGNAT, or loopback when
// explicitly enabled). Hostnames and public/link-local IPs are rejected so
// untrusted peer gossip or rogue mDNS records cannot trigger SSRF or IP leaks.
func isPermittedHintAddr(raw string, allowLoopback bool) bool {
	host, _, err := net.SplitHostPort(raw)
	if err != nil {
		return false
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	ip = ip.Unmap()
	if !isBasePermittedIP(ip, allowLoopback) {
		return false
	}
	return ip.IsPrivate() || isCGNAT(ip) || (allowLoopback && ip.IsLoopback())
}

// IsPermittedLocalIP reports whether ip is a routable local-network IP
// (RFC1918 private or Tailscale CGNAT), excluding loopback, link-local,
// unspecified, and multicast addresses.
func IsPermittedLocalIP(ip net.IP) bool {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return false
	}
	addr = addr.Unmap()
	if !isBasePermittedIP(addr, false) {
		return false
	}
	return addr.IsPrivate() || isCGNAT(addr)
}

func isCGNAT(ip netip.Addr) bool {
	if !ip.Is4() {
		return false
	}
	b := ip.As4()
	return b[0] == 100 && b[1]&0xc0 == 64
}
