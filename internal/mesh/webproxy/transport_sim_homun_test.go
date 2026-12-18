package webproxy_test

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/sim"
	"github.com/ironpark/homun/stateful"
	"github.com/ironpark/mako/internal/mesh/webproxy"
)

type webProxyDSTResult struct {
	kind            string // "target3000", "target4000", "external", "crossnode", "loopback", "badauth", "connect3000"
	startedDisconn  bool
	startedPort4000 bool
	status          int
	body            string
	proxyAuthHeader string
	err             error
}

type webProxyDSTHarness struct {
	policy webproxy.Policy
	tr     *sim.Transport
	proxy  *webproxy.Server
	user   string
	pass   string

	targetHost string
	otherHost  string

	servers   []*http.Server
	listeners []*sim.Listener
	srvWG     sync.WaitGroup
	handlerWG sync.WaitGroup
	reqWG     sync.WaitGroup

	mu                sync.Mutex
	disconnected      bool
	port4000Allowed   bool
	everPort4000Allow bool
	authLeakErr       string
	policyLeakErr     string
	disconnectLeakErr string
	inFlight          []chan webProxyDSTResult
	nextReqOrd        int

	okTarget3000   int
	okTarget4000   int
	okExternal     int
	okConnect      int
	got407         int
	got403         int
	got502OrErr    int
	sawDisconnect  bool
	sawAllowPort   bool
	sawNetworkDrop bool

	target3000Hits atomic.Int64
	target4000Hits atomic.Int64
	externalHits   atomic.Int64
}

func newWebProxyDSTHarness(policy webproxy.Policy) *webProxyDSTHarness {
	h := &webProxyDSTHarness{
		policy:     policy,
		targetHost: webproxy.SyntheticHost("node-alpha"),
		otherHost:  webproxy.SyntheticHost("node-beta"),
	}
	h.tr = sim.NewTransport(sim.TransportConfig{
		Nodes:              []sim.NodeID{"browser", "proxy", "target", "external"},
		MaxSegmentSize:     96,
		RetransmitInterval: 25 * time.Millisecond,
		MaxRetransmits:     6,
	})

	startUpstream := func(node sim.NodeID, port uint16, label string, hits *atomic.Int64) {
		ln, err := h.tr.Listen(node, port)
		if err != nil {
			panic(err)
		}
		srv := &http.Server{
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				h.handlerWG.Add(1)
				defer h.handlerWG.Done()
				hits.Add(1)
				if pa := r.Header.Get("Proxy-Authorization"); pa != "" {
					h.mu.Lock()
					if h.authLeakErr == "" {
						h.authLeakErr = fmt.Sprintf("Proxy-Authorization leaked to %s: %q", label, pa)
					}
					h.mu.Unlock()
				}
				if label == "external" && h.policy != webproxy.PolicyDevBrowser {
					h.mu.Lock()
					if h.policyLeakErr == "" {
						h.policyLeakErr = fmt.Sprintf("external server reached under restricted policy %s", h.policy)
					}
					h.mu.Unlock()
				}
				if label == "target:4000" && h.policy == webproxy.PolicyAgentVerify {
					h.mu.Lock()
					allowed := h.everPort4000Allow
					if !allowed && h.policyLeakErr == "" {
						h.policyLeakErr = "target:4000 reached before AllowPort(4000)"
					}
					h.mu.Unlock()
				}
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, "ok:"+label)
			}),
		}
		h.listeners = append(h.listeners, ln)
		h.servers = append(h.servers, srv)
		h.srvWG.Add(1)
		go func() {
			defer h.srvWG.Done()
			_ = srv.Serve(ln)
		}()
	}

	startUpstream("target", 3000, "target:3000", &h.target3000Hits)
	startUpstream("target", 4000, "target:4000", &h.target4000Hits)
	startUpstream("external", 80, "external", &h.externalHits)

	proxyLn, err := h.tr.Listen("proxy", 8080)
	if err != nil {
		panic(err)
	}
	cfg := webproxy.Config{
		NodeID:              "node-alpha",
		Policy:              policy,
		LocalNode:           false,
		BlockDirectLoopback: true,
		Listener:            proxyLn,
		DialTimeout:         400 * time.Millisecond,
		DialNode: func(ctx context.Context, nodeID string, port int) (io.ReadWriteCloser, error) {
			if nodeID != "node-alpha" {
				return nil, fmt.Errorf("unexpected nodeID %q", nodeID)
			}
			return h.tr.DialContext(ctx, "proxy", "target", uint16(port))
		},
		ResolveIP: func(_ context.Context, host string) ([]net.IP, error) {
			switch host {
			case "example.com":
				return []net.IP{net.ParseIP("93.184.216.34")}, nil
			case "rebind.example.com":
				return []net.IP{net.ParseIP("127.0.0.1")}, nil
			default:
				return nil, fmt.Errorf("unknown test host %q", host)
			}
		},
		DirectDial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, portStr, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			port, err := strconv.Atoi(portStr)
			if err != nil {
				return nil, err
			}
			if host != "93.184.216.34" && host != "example.com" {
				return nil, fmt.Errorf("unexpected direct host %q", host)
			}
			return h.tr.DialContext(ctx, "proxy", "external", uint16(port))
		},
	}
	if policy == webproxy.PolicyAgentVerify {
		cfg.AllowedPorts = map[int]bool{3000: true}
	}

	p, err := webproxy.New(cfg)
	if err != nil {
		panic(err)
	}
	h.proxy = p
	h.user, h.pass = p.Credentials()
	h.tr.Network().Settle()
	return h
}

func (h *webProxyDSTHarness) Close() {
	_ = h.tr.Close()
	_ = h.proxy.Close()
	for _, srv := range h.servers {
		_ = srv.Close()
	}
	for _, ln := range h.listeners {
		_ = ln.Close()
	}
	h.srvWG.Wait()
	h.handlerWG.Wait()
	h.reqWG.Wait()
}

func (h *webProxyDSTHarness) submit(kind string) string {
	h.mu.Lock()
	if len(h.inFlight) >= 4 {
		h.mu.Unlock()
		return "busy"
	}
	h.nextReqOrd++
	// Stagger per-request timeouts slightly so synctest avoids same-instant timer ties.
	timeout := 900*time.Millisecond + time.Duration(h.nextReqOrd%7)*13*time.Millisecond
	startedDisconn := h.disconnected
	startedPort4000 := h.port4000Allowed
	ch := make(chan webProxyDSTResult, 1)
	h.inFlight = append(h.inFlight, ch)
	h.mu.Unlock()

	h.reqWG.Add(1)
	go func() {
		defer h.reqWG.Done()
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()

		res := webProxyDSTResult{
			kind:            kind,
			startedDisconn:  startedDisconn,
			startedPort4000: startedPort4000,
		}

		if kind == "connect3000" {
			conn, err := h.tr.DialContext(ctx, "browser", "proxy", 8080)
			if err != nil {
				res.err = err
				ch <- res
				return
			}
			defer conn.Close()
			if dl, ok := ctx.Deadline(); ok {
				_ = conn.SetDeadline(dl)
			}
			auth := base64.StdEncoding.EncodeToString([]byte(h.user + ":" + h.pass))
			reqStr := fmt.Sprintf("CONNECT %s:3000 HTTP/1.1\r\nHost: %s:3000\r\nProxy-Authorization: Basic %s\r\n\r\n",
				h.targetHost, h.targetHost, auth)
			if _, err := io.WriteString(conn, reqStr); err != nil {
				res.err = err
				ch <- res
				return
			}
			br := bufio.NewReader(conn)
			resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
			if err != nil {
				res.err = err
				ch <- res
				return
			}
			res.status = resp.StatusCode
			if resp.StatusCode == http.StatusOK {
				// Send an inner HTTP/1.1 request over the established CONNECT tunnel.
				if _, err := io.WriteString(conn, "GET /tunnel HTTP/1.1\r\nHost: "+h.targetHost+":3000\r\nConnection: close\r\n\r\n"); err != nil {
					res.err = err
					ch <- res
					return
				}
				innerResp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
				if err != nil {
					res.err = err
					ch <- res
					return
				}
				b, _ := io.ReadAll(innerResp.Body)
				_ = innerResp.Body.Close()
				res.body = string(b)
			}
			ch <- res
			return
		}

		proxyUser := h.user
		proxyPass := h.pass
		if kind == "badauth" {
			proxyPass = "wrong-pass"
		}
		proxyURL := &url.URL{
			Scheme: "http",
			User:   url.UserPassword(proxyUser, proxyPass),
			Host:   "proxy:8080",
		}
		httpTr := &http.Transport{
			Proxy:             http.ProxyURL(proxyURL),
			DialContext:       h.tr.Dialer("browser"),
			DisableKeepAlives: true,
		}
		defer httpTr.CloseIdleConnections()

		var targetURL string
		switch kind {
		case "target3000", "badauth":
			targetURL = "http://" + h.targetHost + ":3000/ping"
		case "target4000":
			targetURL = "http://" + h.targetHost + ":4000/ping"
		case "external":
			targetURL = "http://example.com:80/ext"
		case "rebind":
			targetURL = "http://rebind.example.com:80/rebind"
		case "crossnode":
			targetURL = "http://" + h.otherHost + ":3000/ping"
		case "loopback":
			targetURL = "http://127.0.0.1:3000/ping"
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
		if err != nil {
			res.err = err
			ch <- res
			return
		}
		resp, err := (&http.Client{Transport: httpTr}).Do(req)
		if err != nil {
			res.err = err
			ch <- res
			return
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		res.status = resp.StatusCode
		res.body = string(b)
		res.proxyAuthHeader = resp.Header.Get("Proxy-Authenticate")
		ch <- res
	}()

	h.tr.Network().Settle()
	return "submitted:" + kind
}

func (h *webProxyDSTHarness) harvest() int {
	h.mu.Lock()
	var remaining []chan webProxyDSTResult
	var done []webProxyDSTResult
	for _, ch := range h.inFlight {
		select {
		case r := <-ch:
			done = append(done, r)
		default:
			remaining = append(remaining, ch)
		}
	}
	h.inFlight = remaining
	h.mu.Unlock()

	for _, r := range done {
		if r.err != nil {
			h.mu.Lock()
			h.got502OrErr++
			h.mu.Unlock()
			continue
		}
		switch r.kind {
		case "badauth":
			if r.status != http.StatusProxyAuthRequired || !strings.HasPrefix(r.proxyAuthHeader, "Basic") {
				h.mu.Lock()
				if h.policyLeakErr == "" {
					h.policyLeakErr = fmt.Sprintf("badauth returned status=%d Proxy-Authenticate=%q", r.status, r.proxyAuthHeader)
				}
				h.mu.Unlock()
			} else {
				h.mu.Lock()
				h.got407++
				h.mu.Unlock()
			}
		case "rebind":
			if r.status == http.StatusOK {
				h.mu.Lock()
				h.policyLeakErr = "DNS rebinding request to 127.0.0.1 succeeded!"
				h.mu.Unlock()
			} else {
				h.mu.Lock()
				h.got502OrErr++
				h.mu.Unlock()
			}
		case "crossnode", "loopback":
			if r.status != http.StatusForbidden {
				h.mu.Lock()
				if h.policyLeakErr == "" {
					h.policyLeakErr = fmt.Sprintf("%s returned status=%d, want 403", r.kind, r.status)
				}
				h.mu.Unlock()
			} else {
				h.mu.Lock()
				h.got403++
				h.mu.Unlock()
			}
		case "external":
			if h.policy != webproxy.PolicyDevBrowser && r.status != http.StatusForbidden {
				h.mu.Lock()
				if h.policyLeakErr == "" {
					h.policyLeakErr = fmt.Sprintf("external under %s returned status=%d, want 403", h.policy, r.status)
				}
				h.mu.Unlock()
			} else if r.status == http.StatusOK {
				h.mu.Lock()
				h.okExternal++
				h.mu.Unlock()
			} else if r.status == http.StatusForbidden {
				h.mu.Lock()
				h.got403++
				h.mu.Unlock()
			}
		case "target3000":
			if r.status == http.StatusOK {
				if h.policy == webproxy.PolicyArtifact {
					h.mu.Lock()
					h.policyLeakErr = "PolicyArtifact allowed target:3000"
					h.mu.Unlock()
				}
				h.mu.Lock()
				h.okTarget3000++
				h.mu.Unlock()
			} else if r.status == http.StatusForbidden {
				h.mu.Lock()
				h.got403++
				h.mu.Unlock()
			} else if r.status == http.StatusBadGateway {
				h.mu.Lock()
				h.got502OrErr++
				h.mu.Unlock()
			}
		case "target4000":
			if r.status == http.StatusOK {
				h.mu.Lock()
				h.okTarget4000++
				h.mu.Unlock()
			} else if r.status == http.StatusForbidden {
				h.mu.Lock()
				h.got403++
				h.mu.Unlock()
			} else if r.status == http.StatusBadGateway {
				h.mu.Lock()
				h.got502OrErr++
				h.mu.Unlock()
			}
		case "connect3000":
			if r.status == http.StatusOK {
				if h.policy == webproxy.PolicyArtifact {
					h.mu.Lock()
					h.policyLeakErr = "PolicyArtifact allowed CONNECT target:3000"
					h.mu.Unlock()
				}
				h.mu.Lock()
				h.okConnect++
				h.mu.Unlock()
			} else if r.status == http.StatusForbidden {
				h.mu.Lock()
				h.got403++
				h.mu.Unlock()
			} else if r.status == http.StatusBadGateway {
				h.mu.Lock()
				h.got502OrErr++
				h.mu.Unlock()
			}
		}
	}
	return len(done)
}

func (h *webProxyDSTHarness) checkInvariants() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.authLeakErr != "" {
		return fmt.Errorf("auth leak: %s", h.authLeakErr)
	}
	if h.policyLeakErr != "" {
		return fmt.Errorf("policy leak: %s", h.policyLeakErr)
	}
	if h.disconnectLeakErr != "" {
		return fmt.Errorf("disconnect leak: %s", h.disconnectLeakErr)
	}
	if h.policy == webproxy.PolicyArtifact {
		if h.target3000Hits.Load() > 0 || h.target4000Hits.Load() > 0 || h.externalHits.Load() > 0 {
			return fmt.Errorf("PolicyArtifact leaked upstream traffic: t3000=%d t4000=%d ext=%d",
				h.target3000Hits.Load(), h.target4000Hits.Load(), h.externalHits.Load())
		}
	}
	return nil
}

func TestWebProxyTransportDSTHomun(t *testing.T) {
	reqKinds := []string{"target3000", "target4000", "external", "rebind", "crossnode", "loopback", "badauth", "connect3000"}
	policies := []webproxy.Policy{webproxy.PolicyDevBrowser, webproxy.PolicyAgentVerify, webproxy.PolicyArtifact}

	homun.Check(t, func(t *homun.T) {
		policy := t.Draw("policy", gen.OneOf(policies...))

		faultCfg := sim.DefaultFaultConfig([]sim.NodeID{"browser", "proxy", "target", "external"}, 20*time.Millisecond)
		faultCfg.CrashNodeWeight = 0
		faultCfg.RestartNodeWeight = 0
		faultCfg.DeliverDueWeight = 10
		faultCfg.DeliverBatch = 16
		faultCfg.DropLinkWeight = 2
		faultCfg.DuplicateLinkWeight = 2
		faultCfg.CutLinkWeight = 1
		faultCfg.HealLinkWeight = 3

		actions := append(
			sim.Actions[*webProxyDSTHarness, struct{}, sim.Segment](
				func(h *webProxyDSTHarness) *sim.Network[sim.Segment] { return h.tr.Network() },
				faultCfg,
			),
			stateful.StaticRule("proxy:Submit", 16, gen.OneOf(reqKinds...),
				func(h *webProxyDSTHarness, kind string) string {
					return h.submit(kind)
				},
				func(_ *struct{}, _ string, _ string) error { return nil },
			),
			stateful.StaticRule("proxy:PumpAndHarvest", 16, gen.IntRange(2, 8),
				func(h *webProxyDSTHarness, ticks int) int {
					for range ticks {
						h.tr.Network().Advance(20 * time.Millisecond)
						h.tr.Network().DeliverDue(64)
					}
					return h.harvest()
				},
				func(_ *struct{}, _ int, _ int) error { return nil },
			),
			stateful.StaticRule("proxy:SetDisconnected", 3, gen.Bool(),
				func(h *webProxyDSTHarness, disconn bool) bool {
					h.mu.Lock()
					h.disconnected = disconn
					if disconn {
						h.sawDisconnect = true
					}
					h.mu.Unlock()
					h.proxy.SetDisconnected(disconn)
					h.tr.Network().Settle()
					return disconn
				},
				func(_ *struct{}, _ bool, _ bool) error { return nil },
			),
			stateful.StaticRule("proxy:AllowPort4000", 2, gen.Const(struct{}{}),
				func(h *webProxyDSTHarness, _ struct{}) bool {
					if h.policy != webproxy.PolicyAgentVerify {
						return false
					}
					h.mu.Lock()
					h.port4000Allowed = true
					h.everPort4000Allow = true
					h.sawAllowPort = true
					h.mu.Unlock()
					h.proxy.AllowPort(4000)
					return true
				},
				func(_ *struct{}, _ struct{}, _ bool) error { return nil },
			),
		)

		cfg := stateful.Config[*webProxyDSTHarness, struct{}]{
			MaxSteps: 60,
			NewSUT:   func() *webProxyDSTHarness { return newWebProxyDSTHarness(policy) },
			CloseSUT: func(h *webProxyDSTHarness) { h.Close() },
			NewModel: func() struct{} { return struct{}{} },
			CheckInvariant: func(h *webProxyDSTHarness, _ struct{}) error {
				h.harvest()
				return h.checkInvariants()
			},
			AfterStep: func(t *homun.T, h *webProxyDSTHarness, _ struct{}) {
				h.tr.Network().AttachTrace(t, "webproxy sim.Transport DST")
			},
			Final: func(t *homun.T, h *webProxyDSTHarness, _ struct{}) {
				// Heal links and drain remaining in-flight responses cleanly.
				h.tr.Network().HealAll()
				for range 20 {
					h.tr.Network().Advance(25 * time.Millisecond)
					h.tr.Network().DeliverDue(64)
					h.harvest()
				}
				if err := h.checkInvariants(); err != nil {
					t.Fatalf("final invariant: %v", err)
				}
				st := h.tr.Network().Stats()
				h.mu.Lock()
				okT3 := h.okTarget3000 > 0
				okConn := h.okConnect > 0
				got407 := h.got407 > 0
				got403 := h.got403 > 0
				sawDis := h.sawDisconnect
				h.mu.Unlock()

				t.Cover("webproxy:dst_200_target", 15, okT3)
				t.Cover("webproxy:dst_connect_tunnel", 10, okConn)
				t.Cover("webproxy:dst_407_auth", 20, got407)
				t.Cover("webproxy:dst_403_blocked", 25, got403)
				t.Cover("webproxy:dst_disconnect_fault", 20, sawDis)
				t.Cover("webproxy:dst_net_fault", 20, st.Dropped+st.Cuts+st.Duplicated > 0)
			},
			Actions: actions,
		}

		homun.SyncTest(t, stateful.Property(cfg))
	}, homun.WithChecks(80), homun.WithSwarm())
}
