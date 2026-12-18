package openforward_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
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
	"github.com/ironpark/mako/internal/mesh/openforward"
)

type echoResult struct {
	remotePort int
	sent       []byte
	got        []byte
	err        error
}

type openForwardDSTHarness struct {
	tr  *sim.Transport
	fwd *openforward.Forwarder

	remoteListeners []*sim.Listener
	srvWG           sync.WaitGroup
	connWG          sync.WaitGroup
	reqWG           sync.WaitGroup

	nextEphemeral atomic.Uint32

	mu            sync.Mutex
	portMap       map[int]int // remotePort -> last localPort
	inFlight      []chan echoResult
	mismatchErr   string
	sawEchoOK     bool
	sawMaxTunnels bool
	sawIdleReap   bool
	sawOAuthFwd   bool
	reqOrd        int
}

func newOpenForwardDSTHarness() *openForwardDSTHarness {
	h := &openForwardDSTHarness{
		portMap: map[int]int{},
	}
	h.nextEphemeral.Store(41000)

	h.tr = sim.NewTransport(sim.TransportConfig{
		Nodes:              []sim.NodeID{"client", "local", "remote"},
		MaxSegmentSize:     64,
		RetransmitInterval: 20 * time.Millisecond,
		MaxRetransmits:     6,
	})

	// Start 3 deterministic echo servers on "remote" ports 3001, 3002, 3003.
	for _, rp := range []uint16{3001, 3002, 3003} {
		ln, err := h.tr.Listen("remote", rp)
		if err != nil {
			panic(err)
		}
		h.remoteListeners = append(h.remoteListeners, ln)
		h.srvWG.Add(1)
		go func(l *sim.Listener, port uint16) {
			defer h.srvWG.Done()
			prefix := fmt.Appendf(nil, "p%d:", port)
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				h.connWG.Add(1)
				go func(conn net.Conn) {
					defer h.connWG.Done()
					defer conn.Close()
					data, err := io.ReadAll(conn)
					if err != nil {
						return
					}
					_, _ = conn.Write(append(bytes.Clone(prefix), data...))
				}(c)
			}
		}(ln, rp)
	}

	h.fwd = openforward.New(openforward.Options{
		IdleTimeout:       300 * time.Millisecond,
		CheckPeriod:       50 * time.Millisecond,
		DialTimeout:       500 * time.Millisecond,
		MaxTunnels:        2,
		MaxConnsPerTunnel: 3,
		Dial: func(ctx context.Context, nodeID string, port int) (io.ReadWriteCloser, error) {
			if nodeID != "remote-node" {
				return nil, fmt.Errorf("unexpected nodeID %q", nodeID)
			}
			return h.tr.DialContext(ctx, "local", "remote", uint16(port))
		},
		Listen: func(network, addr string) (net.Listener, error) {
			if network == "tcp6" {
				return nil, errors.New("ipv6 disabled in sim")
			}
			_, portStr, err := net.SplitHostPort(addr)
			if err != nil {
				return nil, err
			}
			p, err := strconv.Atoi(portStr)
			if err != nil {
				return nil, err
			}
			if p == 0 {
				p = int(h.nextEphemeral.Add(1))
			}
			return h.tr.Listen("local", uint16(p))
		},
	})

	h.tr.Network().Settle()
	return h
}

func (h *openForwardDSTHarness) Close() {
	_ = h.tr.Close()
	_ = h.fwd.Close()
	for _, ln := range h.remoteListeners {
		_ = ln.Close()
	}
	h.srvWG.Wait()
	h.connWG.Wait()
	h.reqWG.Wait()
}

func (h *openForwardDSTHarness) submitEcho(remotePort int, payload []byte) string {
	h.mu.Lock()
	localPort, ok := h.portMap[remotePort]
	if !ok || len(h.inFlight) >= 4 {
		h.mu.Unlock()
		return "skip"
	}
	h.reqOrd++
	timeout := 600*time.Millisecond + time.Duration(h.reqOrd%5)*13*time.Millisecond
	ch := make(chan echoResult, 1)
	h.inFlight = append(h.inFlight, ch)
	h.mu.Unlock()

	sent := bytes.Clone(payload)
	h.reqWG.Add(1)
	go func() {
		defer h.reqWG.Done()
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		conn, err := h.tr.DialContext(ctx, "client", "local", uint16(localPort))
		if err != nil {
			ch <- echoResult{remotePort: remotePort, sent: sent, err: err}
			return
		}
		defer conn.Close()
		if dl, ok := ctx.Deadline(); ok {
			_ = conn.SetDeadline(dl)
		}
		if _, err := conn.Write(sent); err != nil {
			ch <- echoResult{remotePort: remotePort, sent: sent, err: err}
			return
		}
		_ = conn.CloseWrite()
		got, err := io.ReadAll(conn)
		ch <- echoResult{remotePort: remotePort, sent: sent, got: got, err: err}
	}()
	h.tr.Network().Settle()
	return "submitted"
}

func (h *openForwardDSTHarness) harvest() int {
	h.mu.Lock()
	var rem []chan echoResult
	var done []echoResult
	for _, ch := range h.inFlight {
		select {
		case r := <-ch:
			done = append(done, r)
		default:
			rem = append(rem, ch)
		}
	}
	h.inFlight = rem
	h.mu.Unlock()

	for _, r := range done {
		if r.err != nil || len(r.got) == 0 {
			continue
		}
		want := append(fmt.Appendf(nil, "p%d:", r.remotePort), r.sent...)
		if !bytes.Equal(r.got, want) {
			h.mu.Lock()
			if h.mismatchErr == "" {
				h.mismatchErr = fmt.Sprintf("echo payload mismatch on port %d: got %q, want %q", r.remotePort, r.got, want)
			}
			h.mu.Unlock()
		} else {
			h.mu.Lock()
			h.sawEchoOK = true
			h.mu.Unlock()
		}
	}
	return len(done)
}

func TestOpenForwardTransportDSTHomun(t *testing.T) {
	ports := []int{3001, 3002, 3003}

	homun.Check(t, func(t *homun.T) {
		faultCfg := sim.DefaultFaultConfig([]sim.NodeID{"client", "local", "remote"}, 20*time.Millisecond)
		faultCfg.CrashNodeWeight = 0
		faultCfg.RestartNodeWeight = 0
		faultCfg.DeliverDueWeight = 10
		faultCfg.DeliverBatch = 16
		faultCfg.DropLinkWeight = 2
		faultCfg.DuplicateLinkWeight = 2
		faultCfg.CutLinkWeight = 1
		faultCfg.HealLinkWeight = 3

		type fwdArg struct {
			Port  int
			OAuth bool
		}
		fwdArgGen := homun.Custom(func(s *homun.Source) fwdArg {
			return fwdArg{
				Port:  s.Draw(gen.OneOf(ports...)),
				OAuth: s.Draw(gen.Bool()),
			}
		})
		type echoArg struct {
			Port    int
			Payload []byte
		}
		echoArgGen := homun.Custom(func(s *homun.Source) echoArg {
			return echoArg{
				Port:    s.Draw(gen.OneOf(ports...)),
				Payload: s.Draw(gen.Bytes(1, 140)),
			}
		})

		actions := append(
			sim.Actions[*openForwardDSTHarness, struct{}, sim.Segment](
				func(h *openForwardDSTHarness) *sim.Network[sim.Segment] { return h.tr.Network() },
				faultCfg,
			),
			stateful.StaticRule("fwd:ForwardURL", 12, fwdArgGen,
				func(h *openForwardDSTHarness, a fwdArg) string {
					rawURL := fmt.Sprintf("http://localhost:%d/app", a.Port)
					if a.OAuth {
						cb := url.QueryEscape(fmt.Sprintf("http://127.0.0.1:%d/cb", a.Port))
						rawURL = "https://auth.example.com/authorize?redirect_uri=" + cb
					}
					res, err := h.fwd.ForwardURL(context.Background(), "local-node", "remote-node", rawURL, false)
					if err != nil {
						if strings.Contains(err.Error(), "maximum active forwarded ports") {
							h.mu.Lock()
							h.sawMaxTunnels = true
							h.mu.Unlock()
						}
						return "err:" + err.Error()
					}
					if res.Tunneled {
						h.mu.Lock()
						h.portMap[a.Port] = res.LocalPort
						if a.OAuth {
							h.sawOAuthFwd = true
						}
						h.mu.Unlock()
					}
					h.tr.Network().Settle()
					return fmt.Sprintf("ok:%d->%d", a.Port, res.LocalPort)
				},
				func(_ *struct{}, _ fwdArg, _ string) error { return nil },
			),
			stateful.StaticRule("fwd:EchoConn", 12, echoArgGen,
				func(h *openForwardDSTHarness, a echoArg) string {
					return h.submitEcho(a.Port, a.Payload)
				},
				func(_ *struct{}, _ echoArg, _ string) error { return nil },
				stateful.RuleOpts[struct{}, echoArg]{
					CloneArgs: func(a echoArg) echoArg {
						a.Payload = bytes.Clone(a.Payload)
						return a
					},
				},
			),
			stateful.StaticRule("fwd:PumpAndHarvest", 12, gen.IntRange(2, 6),
				func(h *openForwardDSTHarness, ticks int) int {
					for range ticks {
						h.tr.Network().Advance(25 * time.Millisecond)
						h.tr.Network().DeliverDue(64)
					}
					return h.harvest()
				},
				func(_ *struct{}, _ int, _ int) error { return nil },
			),
			stateful.StaticRule("fwd:AdvanceIdleReap", 4, gen.Const(struct{}{}),
				func(h *openForwardDSTHarness, _ struct{}) int {
					before := h.fwd.ActiveCount()
					for range 8 {
						h.tr.Network().Advance(60 * time.Millisecond)
						h.tr.Network().DeliverDue(64)
						h.harvest()
					}
					after := h.fwd.ActiveCount()
					if before > 0 && after < before {
						h.mu.Lock()
						h.sawIdleReap = true
						h.mu.Unlock()
					}
					return after
				},
				func(_ *struct{}, _ struct{}, _ int) error { return nil },
			),
		)

		cfg := stateful.Config[*openForwardDSTHarness, struct{}]{
			MaxSteps: 45,
			NewSUT:   newOpenForwardDSTHarness,
			CloseSUT: func(h *openForwardDSTHarness) { h.Close() },
			NewModel: func() struct{} { return struct{}{} },
			CheckInvariant: func(h *openForwardDSTHarness, _ struct{}) error {
				h.harvest()
				if n := h.fwd.ActiveCount(); n > 2 {
					return fmt.Errorf("ActiveCount=%d exceeded MaxTunnels=2", n)
				}
				h.mu.Lock()
				merr := h.mismatchErr
				h.mu.Unlock()
				if merr != "" {
					return errors.New(merr)
				}
				return nil
			},
			AfterStep: func(t *homun.T, h *openForwardDSTHarness, _ struct{}) {
				h.tr.Network().AttachTrace(t, "openforward sim.Transport DST")
			},
			Final: func(t *homun.T, h *openForwardDSTHarness, _ struct{}) {
				h.tr.Network().HealAll()
				for range 20 {
					h.tr.Network().Advance(40 * time.Millisecond)
					h.tr.Network().DeliverDue(64)
					h.harvest()
				}
				h.mu.Lock()
				merr := h.mismatchErr
				sawEcho := h.sawEchoOK
				sawMax := h.sawMaxTunnels
				sawIdle := h.sawIdleReap
				sawOAuth := h.sawOAuthFwd
				h.mu.Unlock()
				if merr != "" {
					t.Fatalf("final invariant: %s", merr)
				}
				if h.fwd.ActiveCount() > 2 {
					t.Fatalf("final ActiveCount=%d > MaxTunnels=2", h.fwd.ActiveCount())
				}
				t.Cover("openforward:dst_echo_ok", 20, sawEcho)
				t.Cover("openforward:dst_max_tunnels", 10, sawMax)
				t.Cover("openforward:dst_idle_reap", 15, sawIdle)
				t.Cover("openforward:dst_oauth_fwd", 20, sawOAuth)
			},
			Actions: actions,
		}

		homun.SyncTest(t, stateful.Property(cfg))
	}, homun.WithChecks(60), homun.WithSwarm())
}

func TestOpenForwardSecurityPropertiesHomun(t *testing.T) {
	dangerousSchemes := []string{"file", "javascript", "data", "vbscript", "ftp", "ssh", "smb", "tel", "ms-msdt"}
	dangerousExts := []string{".sh", ".command", ".terminal", ".bat", ".cmd", ".exe", ".vbs", ".js", ".py", ".hta", ".lnk", ".desktop", ".html", ".htm", ".svg", ""}
	safeExts := []string{".png", ".jpg", ".jpeg", ".gif", ".webp", ".pdf", ".txt", ".md", ".json", ".csv"}

	homun.Check(t, func(t *homun.T) {
		// 1. Leading hyphen (CLI flag injection) and dangerous schemes must NEVER pass IsSafeRemoteURL.
		flagLike := "-" + t.Draw("flag_suffix", gen.StringN(0, 24))
		if openforward.IsSafeRemoteURL(flagLike) {
			t.Fatalf("IsSafeRemoteURL accepted leading-hyphen string %q", flagLike)
		}
		scheme := t.Draw("bad_scheme", gen.OneOf(dangerousSchemes...))
		rest := t.Draw("rest", gen.StringN(1, 32))
		if openforward.IsSafeRemoteURL(scheme + "://" + rest) {
			t.Fatalf("IsSafeRemoteURL accepted dangerous scheme %q", scheme)
		}

		// 2. Dangerous/executable/scriptable extensions must NEVER pass IsSafeRemoteFile.
		base := t.Draw("base", gen.StringAlphaNum(1, 12))
		badExt := t.Draw("bad_ext", gen.OneOf(dangerousExts...))
		if t.Draw("upper_bad", gen.Bool()) {
			badExt = strings.ToUpper(badExt)
		}
		if openforward.IsSafeRemoteFile(base + badExt) {
			t.Fatalf("IsSafeRemoteFile accepted dangerous file %q", base+badExt)
		}

		// 3. Passive media/doc extensions must pass IsSafeRemoteFile regardless of case.
		goodExt := t.Draw("good_ext", gen.OneOf(safeExts...))
		if t.Draw("upper_good", gen.Bool()) {
			goodExt = strings.ToUpper(goodExt)
		}
		if !openforward.IsSafeRemoteFile(base + goodExt) {
			t.Fatalf("IsSafeRemoteFile rejected passive file %q", base+goodExt)
		}

		// 4. Loopback host classification consistency.
		sub := strings.ToLower(t.Draw("sub", gen.StringAlphaNum(1, 10)))
		if !openforward.IsLoopbackHost(sub + ".localhost") {
			t.Fatalf("IsLoopbackHost rejected %q", sub+".localhost")
		}
		if !openforward.IsLoopbackHost("127.0.0.1") || !openforward.IsLoopbackHost("::1") || !openforward.IsLoopbackHost("0.0.0.0") {
			t.Fatalf("IsLoopbackHost rejected standard loopback/unspecified IP")
		}
		if openforward.IsLoopbackHost(sub + ".example.com") {
			t.Fatalf("IsLoopbackHost falsely accepted external host %q", sub+".example.com")
		}
	}, homun.WithChecks(200), homun.WithPropID("openforward_security_props"))
}

func FuzzOpenForwardURLSecurity(f *testing.F) {
	f.Add("https://example.com/a?redirect_uri=http%3A%2F%2Flocalhost%3A3000%2Fcb")
	f.Add("file:///etc/passwd")
	f.Add("javascript:alert(1)")
	f.Add("-o/tmp/pwn")
	f.Add("http://127.0.0.1:8080/test")
	f.Add("mailto:user@example.com")
	f.Fuzz(func(t *testing.T, raw string) {
		if openforward.IsSafeRemoteURL(raw) {
			trimmed := strings.TrimSpace(raw)
			if strings.HasPrefix(trimmed, "-") {
				t.Fatalf("accepted flag-like URL: %q", raw)
			}
			u, err := url.Parse(trimmed)
			if err != nil {
				t.Fatalf("accepted unparseable URL %q: %v", raw, err)
			}
			switch strings.ToLower(u.Scheme) {
			case "http", "https":
				if u.Host == "" {
					t.Fatalf("accepted hostless http(s) URL: %q", raw)
				}
			case "mailto":
			default:
				t.Fatalf("accepted non-allowlisted scheme %q in %q", u.Scheme, raw)
			}
		}
		_, _, _ = openforward.LoopbackWebPort(raw)
	})
}
