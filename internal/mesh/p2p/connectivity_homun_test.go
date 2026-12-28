package p2p

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/stateful"
	"golang.org/x/crypto/ssh"
	"gosuda.org/ivnp/foundation"
)

// --- 1. Structured Signed RouterInfo Differential PBT & Fuzzing ---

type probedRouterInfoCase struct {
	AllowLoopback bool
	ProbedAddr    string
	ProbedIPStr   string
	TamperSig     bool
	Specs         []testRouterAddrSpec
}

func cloneProbedRouterInfoCase(in probedRouterInfoCase) probedRouterInfoCase {
	in.Specs = slices.Clone(in.Specs)
	return in
}

func buildSignedRouterInfoWithLRA(lra *foundation.LocalRouterAddress, specs []testRouterAddrSpec, tamperSig bool) ([]byte, error) {
	var unsigned bytes.Buffer
	unsigned.Write(lra.RouterIdentity)
	var ts [8]byte
	binary.BigEndian.PutUint64(ts[:], uint64(time.Unix(1_700_000_000, 0).UnixMilli()))
	unsigned.Write(ts[:])
	unsigned.WriteByte(byte(len(specs)))
	for _, spec := range specs {
		unsigned.WriteByte(10) // cost
		unsigned.Write(make([]byte, 8))
		style := spec.style
		if style == "" {
			style = "NTCP2"
		}
		unsigned.WriteByte(byte(len(style)))
		unsigned.WriteString(style)
		var entries []foundation.MappingEntry
		if spec.host != "" {
			entries = append(entries, foundation.MappingEntry{Key: []byte("host"), Value: []byte(spec.host)})
		}
		if spec.port != "" {
			entries = append(entries, foundation.MappingEntry{Key: []byte("port"), Value: []byte(spec.port)})
		}
		n, err := foundation.MappingEncodedLen(entries)
		if err != nil {
			return nil, err
		}
		buf := make([]byte, n)
		written, err := foundation.MarshalMappingTo(buf, entries)
		if err != nil {
			return nil, err
		}
		unsigned.Write(buf[:written])
	}
	unsigned.WriteByte(0)        // peer_size
	unsigned.Write([]byte{0, 0}) // empty options mapping

	sig := ed25519.Sign(lra.SigningPrivate, unsigned.Bytes())
	if tamperSig && len(sig) > 0 {
		sig[0] ^= 0xff
	}
	var full bytes.Buffer
	full.Write(unsigned.Bytes())
	full.Write(sig)
	return full.Bytes(), nil
}

func probedRouterInfoCaseGen() homun.Gen[probedRouterInfoCase] {
	probedIPs := []string{
		"192.168.1.10",
		"10.0.0.5",
		"100.64.10.20",
		"100.100.1.2",
		"203.0.113.10",
		"127.0.0.1",
		"::1",
		"fd7a:115c:a1e0::1",
		"169.254.1.1",
		"fe80::1",
		"0.0.0.0",
		"::ffff:192.168.1.10",
		"",
	}
	probedAddrs := []string{
		"192.168.1.10:4243",
		"100.64.10.20:4243",
		"203.0.113.10:4243",
		"127.0.0.1:4243",
		"[fd7a:115c:a1e0::1]:4243",
		"peer.local:4243",
		"",
	}
	specHosts := []string{
		"192.168.1.10",
		"100.64.10.20",
		"10.0.0.5",
		"100.100.1.2",
		"203.0.113.10",
		"198.51.100.7",
		"127.0.0.1",
		"fd7a:115c:a1e0::1",
		"169.254.1.1",
		"::ffff:192.168.1.10",
		"",
		"evil.local",
	}
	specPorts := []string{
		"4243",
		"1",
		"65535",
		"",
		"0",
		"70000",
		"-1",
		"abc",
	}
	styles := []string{"NTCP2", "VTLS"}

	specGen := homun.Custom(func(s *homun.Source) testRouterAddrSpec {
		return testRouterAddrSpec{
			style: s.Draw(gen.OneOf(styles...)),
			host:  s.Draw(gen.OneOf(specHosts...)),
			port:  s.Draw(gen.OneOf(specPorts...)),
		}
	})

	// Biased structured generator:
	// mode 0: general random case (minimal all-zero tape lands here cleanly)
	// mode 1: single matching IP (valid or near-valid)
	// mode 2: dual-homed RFC1918 + CGNAT pair
	return homun.Custom(func(s *homun.Source) probedRouterInfoCase {
		mode := s.Draw(gen.IntRange(0, 2))
		allowLoopback := s.Draw(gen.Bool())
		tamperSig := s.Draw(gen.OneOf(false, false, false, true))

		switch mode {
		case 1:
			ip := s.Draw(gen.OneOf("192.168.1.10", "100.64.10.20", "203.0.113.10", "127.0.0.1", "fd7a:115c:a1e0::1"))
			port := s.Draw(gen.OneOf("4243", "1", "65535", "", "0", "70000"))
			count := s.Draw(gen.IntRange(1, 9))
			specs := make([]testRouterAddrSpec, count)
			for i := range specs {
				specs[i] = testRouterAddrSpec{
					style: s.Draw(gen.OneOf(styles...)),
					host:  ip,
					port:  port,
				}
			}
			return probedRouterInfoCase{
				AllowLoopback: allowLoopback,
				ProbedAddr:    net.JoinHostPort(ip, "4243"),
				ProbedIPStr:   ip,
				TamperSig:     tamperSig,
				Specs:         specs,
			}
		case 2:
			rfc := s.Draw(gen.OneOf("192.168.1.10", "10.0.0.5"))
			cgnat := s.Draw(gen.OneOf("100.64.10.20", "100.100.1.2"))
			probedFirst := s.Draw(gen.Bool())
			probedIP := rfc
			if !probedFirst {
				probedIP = cgnat
			}
			extra := s.Draw(gen.SliceOf(specGen, 0, 1))
			specs := append([]testRouterAddrSpec{
				{style: "NTCP2", host: rfc, port: s.Draw(gen.OneOf("4243", "4243", "65535", "0"))},
				{style: "VTLS", host: cgnat, port: s.Draw(gen.OneOf("4243", "4243", "1", ""))},
			}, extra...)
			return probedRouterInfoCase{
				AllowLoopback: allowLoopback,
				ProbedAddr:    net.JoinHostPort(probedIP, "4243"),
				ProbedIPStr:   probedIP,
				TamperSig:     tamperSig,
				Specs:         specs,
			}
		default:
			return probedRouterInfoCase{
				AllowLoopback: allowLoopback,
				ProbedAddr:    s.Draw(gen.OneOf(probedAddrs...)),
				ProbedIPStr:   s.Draw(gen.OneOf(probedIPs...)),
				TamperSig:     tamperSig,
				Specs:         s.Draw(gen.SliceOf(specGen, 0, 10)),
			}
		}
	})
}

func oracleBasePermittedIP(ip netip.Addr, allowLoopback bool) bool {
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

func oracleIsRFC1918(ip netip.Addr) bool {
	return ip.Is4() && ip.IsPrivate()
}

func oracleIsCGNAT(ip netip.Addr) bool {
	if !ip.Is4() {
		return false
	}
	b := ip.As4()
	return b[0] == 100 && b[1] >= 64 && b[1] <= 127
}

func oracleValidateRouterInfoCase(in probedRouterInfoCase) (bool, error) {
	if in.TamperSig {
		return false, errors.New("tampered signature")
	}
	var probedIP netip.Addr
	if p, err := netip.ParseAddr(in.ProbedIPStr); err == nil {
		probedIP = p.Unmap()
	} else if in.ProbedAddr != "" {
		if h, _, err := net.SplitHostPort(in.ProbedAddr); err == nil {
			if p, err := netip.ParseAddr(h); err == nil {
				probedIP = p.Unmap()
			}
		} else if p, err := netip.ParseAddr(in.ProbedAddr); err == nil {
			probedIP = p.Unmap()
		}
	}
	if !probedIP.IsValid() || !oracleBasePermittedIP(probedIP, in.AllowLoopback) {
		return false, errors.New("invalid probed IP")
	}
	probedLocal := oracleIsRFC1918(probedIP) || oracleIsCGNAT(probedIP)
	distinct := map[netip.Addr]struct{}{}
	var secondary netip.Addr
	matched := false
	usable := 0
	for _, spec := range in.Specs {
		if spec.host == "" {
			continue
		}
		ip, err := netip.ParseAddr(spec.host)
		if err != nil {
			return false, errors.New("non-IP host")
		}
		ip = ip.Unmap()
		if !oracleBasePermittedIP(ip, in.AllowLoopback) {
			return false, errors.New("disallowed host IP")
		}
		if spec.port == "" {
			return false, errors.New("missing port")
		}
		port, err := strconv.Atoi(spec.port)
		if err != nil || port < 1 || port > 65535 {
			return false, errors.New("invalid port")
		}
		if ip == probedIP {
			matched = true
		} else if probedLocal && ((oracleIsRFC1918(probedIP) && oracleIsCGNAT(ip)) || (oracleIsCGNAT(probedIP) && oracleIsRFC1918(ip))) {
			if !secondary.IsValid() {
				secondary = ip
			} else if ip != secondary {
				return false, errors.New("multiple secondary IPs")
			}
		} else {
			return false, errors.New("unmatched IP")
		}
		distinct[ip] = struct{}{}
		if len(distinct) > maxProbedRouterInfoIPs {
			return false, errors.New("too many distinct IPs")
		}
		usable++
		if usable > maxProbedRouterInfoAddrs {
			return false, errors.New("too many addresses")
		}
	}
	if usable == 0 || !matched {
		return false, errors.New("missing matched address")
	}
	return true, nil
}

func makeValidateProbedRouterInfoProp(lra *foundation.LocalRouterAddress) func(t *homun.T) {
	caseGen := probedRouterInfoCaseGen()
	return func(t *homun.T) {
		in := t.Draw("case", caseGen)
		raw, err := buildSignedRouterInfoWithLRA(lra, in.Specs, in.TamperSig)
		if err != nil {
			t.Fatalf("buildSignedRouterInfoWithLRA: %v", err)
		}
		var probedIP netip.Addr
		if p, pErr := netip.ParseAddr(in.ProbedIPStr); pErr == nil {
			probedIP = p
		}
		refOK, refErr := oracleValidateRouterInfoCase(in)
		candErr := validateProbedRouterInfo(raw, in.ProbedAddr, probedIP, in.AllowLoopback)
		candOK := candErr == nil

		if refOK != candOK {
			t.Fatalf("validateProbedRouterInfo mismatch: oracle=(%v, %v) candidate=(%v, %v) input=%+v",
				refOK, refErr, candOK, candErr, in)
		}

		// Track distribution to guarantee we exercise accepted single/dual paths and rejection classes.
		hasOppositeLocal := false
		distinctAccepted := map[netip.Addr]struct{}{}
		if candOK {
			for _, spec := range in.Specs {
				if p, err := netip.ParseAddr(spec.host); err == nil {
					distinctAccepted[p.Unmap()] = struct{}{}
				}
			}
			hasOppositeLocal = len(distinctAccepted) == 2
		}
		t.Cover("accepted_single_ip", 5, candOK && len(distinctAccepted) == 1)
		t.Cover("accepted_dual_homed_rfc1918_cgnat", 5, candOK && hasOppositeLocal)
		t.Cover("rejected_ssrf_mismatch", 10, !candOK && !in.TamperSig)
		t.Cover("rejected_bad_port_or_cap", 5, !candOK && !in.TamperSig && (len(in.Specs) > maxProbedRouterInfoAddrs || slices.ContainsFunc(in.Specs, func(s testRouterAddrSpec) bool {
			return s.host != "" && (s.port == "" || s.port == "0" || s.port == "70000" || s.port == "-1" || s.port == "abc")
		})))
	}
}

func TestValidateProbedRouterInfoHomunDiff(t *testing.T) {
	t.Parallel()
	lra, err := foundation.GenerateLocalRouterAddress()
	if err != nil {
		t.Fatalf("GenerateLocalRouterAddress: %v", err)
	}
	// 1. Direct differential test with double-clone isolation.
	homun.CheckDiff(t, homun.DiffSpec[probedRouterInfoCase, bool]{
		Gen:   probedRouterInfoCaseGen(),
		Clone: cloneProbedRouterInfoCase,
		Reference: func(in probedRouterInfoCase) (bool, error) {
			return oracleValidateRouterInfoCase(in)
		},
		Candidate: func(in probedRouterInfoCase) (bool, error) {
			raw, buildErr := buildSignedRouterInfoWithLRA(&lra, in.Specs, in.TamperSig)
			if buildErr != nil {
				return false, buildErr
			}
			var probedIP netip.Addr
			if p, pErr := netip.ParseAddr(in.ProbedIPStr); pErr == nil {
				probedIP = p
			}
			if vErr := validateProbedRouterInfo(raw, in.ProbedAddr, probedIP, in.AllowLoopback); vErr != nil {
				return false, vErr
			}
			return true, nil
		},
		Equal: func(ref, cand bool) bool { return ref == cand },
	}, homun.WithChecks(300), homun.WithPropID("p2p_validate_probed_router_info_diff"))

	// 2. Coverage-verified property sharing corpus ID with FuzzValidateProbedRouterInfoHomun.
	homun.Check(t, makeValidateProbedRouterInfoProp(&lra),
		homun.WithChecks(400),
		homun.WithPropID("p2p_validate_probed_router_info"),
	)
}

func FuzzValidateProbedRouterInfoHomun(f *testing.F) {
	lra, err := foundation.GenerateLocalRouterAddress()
	if err != nil {
		f.Fatalf("GenerateLocalRouterAddress: %v", err)
	}
	homun.Fuzz(f, makeValidateProbedRouterInfoProp(&lra),
		homun.WithPropID("p2p_validate_probed_router_info"),
	)
}

// --- 2. Trust State Machine Sequential & Concurrent Linearizability ---

// discardNetConn is an in-memory net.Conn that accepts writes immediately and
// unblocks reads upon Close without OS sockets or pipe goroutines.
type discardNetConn struct {
	closeOnce sync.Once
	closed    chan struct{}
}

func newDiscardNetConn() *discardNetConn {
	return &discardNetConn{closed: make(chan struct{})}
}

func (c *discardNetConn) Read([]byte) (int, error) {
	<-c.closed
	return 0, io.EOF
}
func (c *discardNetConn) Write(p []byte) (int, error) {
	select {
	case <-c.closed:
		return 0, net.ErrClosed
	default:
		return len(p), nil
	}
}
func (c *discardNetConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return nil
}
func (c *discardNetConn) LocalAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1}
}
func (c *discardNetConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 2}
}
func (c *discardNetConn) SetDeadline(time.Time) error      { return nil }
func (c *discardNetConn) SetReadDeadline(time.Time) error  { return nil }
func (c *discardNetConn) SetWriteDeadline(time.Time) error { return nil }

const (
	homunLocalPeerID  = PeerID("homunlocal.b32.i2p")
	homunRemotePeerID = PeerID("homunremote.b32.i2p")
)

type trustKeyFixture struct {
	keyA      ssh.PublicKey
	keyB      ssh.PublicKey
	ownerPub  ssh.PublicKey
	ownerFP   string
	keyAFP    string
	keyBFP    string
	baseClock time.Time
}

func newTrustKeyFixture(t *testing.T) trustKeyFixture {
	t.Helper()
	keyA := testSSHKey(t)
	keyB := testSSHKey(t)
	ownerPub := testSSHKey(t)
	return trustKeyFixture{
		keyA:      keyA,
		keyB:      keyB,
		ownerPub:  ownerPub,
		ownerFP:   ssh.FingerprintSHA256(ownerPub),
		keyAFP:    ssh.FingerprintSHA256(keyA),
		keyBFP:    ssh.FingerprintSHA256(keyB),
		baseClock: time.Unix(1_700_000_000, 0),
	}
}

type trustSUT struct {
	dir       string
	fx        trustKeyFixture
	tr        *trust
	fh        *fakeTrustHost
	keys      *Keys
	sshKeys   *Keys
	clockMu   sync.Mutex
	now       time.Time
	sessMu    sync.Mutex
	nextID    int
	sessions  map[int]*ctrlSession
	states    map[int]*trustState
	dropCount atomic.Int32
	dropCh    chan struct{}
}

func newTrustSUT(fx trustKeyFixture) *trustSUT {
	dir, err := os.MkdirTemp("", "mako-trust-homun-*")
	if err != nil {
		panic(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	fh := &fakeTrustHost{
		id:     homunLocalPeerID,
		ctx:    ctx,
		cancel: cancel,
		ctrls:  map[PeerID]*ctrlSession{},
	}
	keys := NewKeys(filepath.Join(dir, "keys"))
	_ = keys.Add(fx.keyA, "keyA")
	sshKeys := NewKeys(filepath.Join(dir, "ssh"))
	_ = sshKeys.Add(fx.ownerPub, "owner")

	s := &trustSUT{
		dir:      dir,
		fx:       fx,
		fh:       fh,
		keys:     keys,
		sshKeys:  sshKeys,
		now:      fx.baseClock,
		sessions: map[int]*ctrlSession{},
		states:   map[int]*trustState{},
		dropCh:   make(chan struct{}, 128),
	}
	tr := newTrust(keys, sshKeys, intro{Node: "local"}, nil, discardLogger())
	tr.host = fh
	tr.clock = func() time.Time {
		s.clockMu.Lock()
		defer s.clockMu.Unlock()
		return s.now
	}
	tr.dropped = func(string) {
		s.dropCount.Add(1)
		select {
		case s.dropCh <- struct{}{}:
		default:
		}
	}
	s.tr = tr
	return s
}

func (s *trustSUT) close() {
	s.fh.mu.Lock()
	s.fh.closed = true
	s.fh.mu.Unlock()
	s.fh.cancel()
	s.sessMu.Lock()
	for _, sess := range s.sessions {
		sess.close()
	}
	s.sessMu.Unlock()
	if s.dir != "" {
		_ = os.RemoveAll(s.dir)
	}
}

func (s *trustSUT) bind(useKeyB bool) int {
	k := s.fx.keyA
	if useKeyB {
		k = s.fx.keyB
	}
	sess := &ctrlSession{
		remote:    homunRemotePeerID,
		remoteKey: k,
		conn:      newDiscardNetConn(),
		pingCh:    make(chan struct{}, 1),
		pongCh:    make(chan struct{}, 1),
		closed:    make(chan struct{}),
	}
	s.fh.setControl(homunRemotePeerID, sess)
	st := s.tr.bindSession(homunRemotePeerID, sess)
	s.sessMu.Lock()
	s.nextID++
	id := s.nextID
	s.sessions[id] = sess
	s.states[id] = st
	s.sessMu.Unlock()
	return id
}

func (s *trustSUT) getSess(id int) (*ctrlSession, *trustState) {
	s.sessMu.Lock()
	defer s.sessMu.Unlock()
	return s.sessions[id], s.states[id]
}

type trustSeqModel struct {
	Sessions         stateful.Bundle[int]
	Now              time.Time
	KeyAAuthorized   bool
	HasPeer          bool
	ActiveSessID     int
	ActiveKeyB       bool
	Settled          bool
	SettledOK        bool
	HadSettledOK     bool
	PeerTrusts       bool
	PeerHasOwner     bool
	PeerCertExpires  int64 // unix seconds, 0 if none
	HasCarry         bool
	CarryKeyB        bool
	CarryTrusts      bool
	CarryHasOwner    bool
	CarryCertExpires int64
	CarryDeadline    time.Time
	ExpectedDrops    int32
	CarryTransitions int
	Revocations      int
}

func (m trustSeqModel) lets(keyB, hasOwner bool) bool {
	if !keyB && m.KeyAAuthorized {
		return true
	}
	return hasOwner
}

func (m trustSeqModel) standingExpected() (ok bool, trusts bool) {
	if m.HasPeer && m.Settled && m.SettledOK {
		return true, m.PeerTrusts
	}
	if m.HasPeer && m.HasCarry && m.Now.Before(m.CarryDeadline) {
		return true, m.CarryTrusts
	}
	return false, false
}

func checkTrustSeqInvariants(sut *trustSUT, m trustSeqModel) error {
	// 1. Fail-closed get(p): true iff HasPeer && Settled && SettledOK.
	got, ok := sut.tr.get(homunRemotePeerID)
	wantGet := m.HasPeer && m.Settled && m.SettledOK
	if ok != wantGet {
		return fmt.Errorf("trust.get ok=%v, want %v (model=%+v)", ok, wantGet, m)
	}
	if wantGet && got.Trusts != m.PeerTrusts {
		return fmt.Errorf("trust.get Trusts=%v, want %v", got.Trusts, m.PeerTrusts)
	}

	// 2. Session-bound getForSession(p, sess): ONLY the active settled session is authorized.
	for _, id := range m.Sessions.Items() {
		sess, _ := sut.getSess(id)
		sgot, sok := sut.tr.getForSession(homunRemotePeerID, sess)
		wantSess := wantGet && id == m.ActiveSessID
		if sok != wantSess {
			return fmt.Errorf("getForSession(sess=%d) ok=%v, want %v (active=%d wantGet=%v)", id, sok, wantSess, m.ActiveSessID, wantGet)
		}
		if wantSess && sgot.Trusts != m.PeerTrusts {
			return fmt.Errorf("getForSession(sess=%d) Trusts=%v, want %v", id, sgot.Trusts, m.PeerTrusts)
		}
	}

	// 3. Continuity standing(p): settled OR unexpired carried standing.
	stand, sok := sut.tr.standing(homunRemotePeerID)
	wantStand, wantStandTrusts := m.standingExpected()
	if sok != wantStand {
		return fmt.Errorf("trust.standing ok=%v, want %v (now=%v carry=%v deadline=%v)",
			sok, wantStand, m.Now, m.HasCarry, m.CarryDeadline)
	}
	if wantStand && stand.Trusts != wantStandTrusts {
		return fmt.Errorf("trust.standing Trusts=%v, want %v", stand.Trusts, wantStandTrusts)
	}

	// 4. Carry deadline matches model (never extended across chained unsettled rebinds).
	sut.tr.mu.Lock()
	st := sut.tr.peers[homunRemotePeerID]
	var sutCarry *carriedStanding
	if st != nil {
		sutCarry = st.carry
	}
	sut.tr.mu.Unlock()
	if m.HasCarry {
		if sutCarry == nil {
			return fmt.Errorf("expected carriedStanding, got nil")
		}
		if !sutCarry.deadline.Equal(m.CarryDeadline) {
			return fmt.Errorf("carry deadline = %v, want %v", sutCarry.deadline, m.CarryDeadline)
		}
	} else if sutCarry != nil {
		return fmt.Errorf("unexpected carriedStanding: %+v", sutCarry)
	}

	// 5. Exact once-only OnDrop count.
	if gotDrops := sut.dropCount.Load(); gotDrops != m.ExpectedDrops {
		return fmt.Errorf("OnDrop count = %d, want %d", gotDrops, m.ExpectedDrops)
	}
	return nil
}

func waitForDrop(sut *trustSUT) bool {
	select {
	case <-sut.dropCh:
		return true
	case <-time.After(time.Second):
		return false
	}
}

func TestTrustStateMachineHomunStateful(t *testing.T) {
	t.Parallel()
	fx := newTrustKeyFixture(t)

	type settleArgs struct {
		WithOwnerCert bool
		CertTTLSec    int
	}

	bindRule := stateful.StaticRule("BindSession", 7, gen.OneOf(false, false, false, true),
		func(sut *trustSUT, useKeyB bool) int {
			return sut.bind(useKeyB)
		},
		func(m *trustSeqModel, useKeyB bool, id int) error {
			m.Sessions.Add(id)
			if m.HasPeer {
				if m.Settled {
					if m.SettledOK && m.ActiveKeyB == useKeyB {
						m.HadSettledOK = true
						m.HasCarry = true
						m.CarryKeyB = m.ActiveKeyB
						m.CarryTrusts = m.PeerTrusts
						m.CarryHasOwner = m.PeerHasOwner
						m.CarryCertExpires = m.PeerCertExpires
						m.CarryDeadline = m.Now.Add(trustTimeout)
						m.CarryTransitions++
					} else {
						m.HadSettledOK = m.SettledOK || m.HadSettledOK
						m.HasCarry = false
						m.CarryDeadline = time.Time{}
					}
					m.Settled = false
					m.SettledOK = false
					m.PeerTrusts = false
					m.PeerHasOwner = false
					m.PeerCertExpires = 0
				} else {
					// Unsettled rebind in place: carry kept ONLY if key matches and !now.After(deadline),
					// and carry deadline MUST NEVER extend.
					if m.HasCarry && (m.CarryKeyB != useKeyB || m.Now.After(m.CarryDeadline)) {
						m.HasCarry = false
						m.CarryDeadline = time.Time{}
					}
				}
			} else {
				m.HasPeer = true
				m.Settled = false
				m.SettledOK = false
				m.HadSettledOK = false
				m.HasCarry = false
				m.CarryDeadline = time.Time{}
			}
			m.ActiveSessID = id
			m.ActiveKeyB = useKeyB
			return nil
		},
	)

	settleOKRule := stateful.BundleRule("SettleOK", 7,
		func(m trustSeqModel) stateful.Bundle[int] { return m.Sessions },
		func(_ int, _ trustSeqModel) homun.Gen[settleArgs] {
			return homun.Custom(func(s *homun.Source) settleArgs {
				return settleArgs{
					WithOwnerCert: s.Draw(gen.Bool()),
					CertTTLSec:    s.Draw(gen.OneOf(5, 15, 30)),
				}
			})
		},
		func(sut *trustSUT, id int, args settleArgs) struct{} {
			sess, st := sut.getSess(id)
			if sess == nil || st == nil {
				return struct{}{}
			}
			var owner ssh.PublicKey
			var certExp int64
			if args.WithOwnerCert {
				owner = sut.fx.ownerPub
				sut.clockMu.Lock()
				certExp = sut.now.Unix() + int64(args.CertTTLSec)
				sut.clockMu.Unlock()
			}
			sut.tr.mu.Lock()
			gen := sut.tr.gen
			sut.tr.mu.Unlock()
			trusts := sut.tr.lets(sess.remoteKey, owner)
			sut.tr.applyExchange(homunRemotePeerID, sess, st, gen, 1, certExp, Peer{
				ID:        homunRemotePeerID,
				Node:      "remote",
				Key:       sess.remoteKey,
				Owner:     owner,
				Trusts:    trusts,
				TrustedBy: true,
			})
			sut.tr.settle(homunRemotePeerID, sess, st, gen, nil)
			return struct{}{}
		},
		func(m *trustSeqModel, id int, args settleArgs, _ struct{}) error {
			if !m.HasPeer || id != m.ActiveSessID {
				// Stale session settle is ignored by trust.go.
				return nil
			}
			m.Settled = true
			m.SettledOK = true
			m.HadSettledOK = false
			m.HasCarry = false
			m.CarryDeadline = time.Time{}
			m.PeerHasOwner = args.WithOwnerCert
			if args.WithOwnerCert {
				m.PeerCertExpires = m.Now.Unix() + int64(args.CertTTLSec)
			} else {
				m.PeerCertExpires = 0
			}
			m.PeerTrusts = m.lets(m.ActiveKeyB, m.PeerHasOwner)
			return nil
		},
	)

	settleErrRule := stateful.BundleRule("SettleErr", 2,
		func(m trustSeqModel) stateful.Bundle[int] { return m.Sessions },
		nil,
		func(sut *trustSUT, id int, _ struct{}) bool {
			sess, st := sut.getSess(id)
			if sess == nil || st == nil {
				return false
			}
			// Predict whether SUT will emit OnDrop so we synchronize on dropCh deterministically.
			sut.tr.mu.Lock()
			cur := sut.tr.peers[homunRemotePeerID]
			willDrop := cur != nil && cur == st && cur.sess == sess && (cur.settledOK || cur.hadSettledOK)
			sut.tr.mu.Unlock()
			sut.tr.settle(homunRemotePeerID, sess, st, 0, errors.New("handshake failed"))
			if willDrop {
				return waitForDrop(sut)
			}
			return true
		},
		func(m *trustSeqModel, id int, _ struct{}, ok bool) error {
			if !ok {
				return errors.New("timed out waiting for OnDrop after settleErr")
			}
			if !m.HasPeer || id != m.ActiveSessID {
				return nil
			}
			if m.SettledOK || m.HadSettledOK {
				m.ExpectedDrops++
			}
			m.HasPeer = false
			m.ActiveSessID = 0
			m.Settled = false
			m.SettledOK = false
			m.HadSettledOK = false
			m.HasCarry = false
			m.CarryDeadline = time.Time{}
			return nil
		},
	)

	forgetRule := stateful.BundleRule("Forget", 3,
		func(m trustSeqModel) stateful.Bundle[int] { return m.Sessions },
		func(_ int, _ trustSeqModel) homun.Gen[bool] { return gen.Bool() }, // quiet
		func(sut *trustSUT, id int, quiet bool) bool {
			sess, _ := sut.getSess(id)
			if sess == nil {
				return true
			}
			sut.tr.mu.Lock()
			cur := sut.tr.peers[homunRemotePeerID]
			willDrop := !quiet && cur != nil && cur.sess == sess && (cur.settledOK || cur.hadSettledOK)
			sut.tr.mu.Unlock()
			if sut.fh.getControl(homunRemotePeerID) == sess {
				sut.fh.setControl(homunRemotePeerID, nil)
			}
			if quiet {
				sut.tr.forgetQuiet(homunRemotePeerID, sess)
			} else {
				sut.tr.forget(homunRemotePeerID, sess)
			}
			if willDrop {
				return waitForDrop(sut)
			}
			return true
		},
		func(m *trustSeqModel, id int, quiet bool, ok bool) error {
			if !ok {
				return errors.New("timed out waiting for OnDrop after forget")
			}
			if !m.HasPeer || id != m.ActiveSessID {
				return nil
			}
			if !quiet && (m.SettledOK || m.HadSettledOK) {
				m.ExpectedDrops++
			}
			m.HasPeer = false
			m.ActiveSessID = 0
			m.Settled = false
			m.SettledOK = false
			m.HadSettledOK = false
			m.HasCarry = false
			m.CarryDeadline = time.Time{}
			return nil
		},
	)

	toggleKeyRule := stateful.StaticRule("ToggleKeyAndReconsider", 5, gen.Const(struct{}{}),
		func(sut *trustSUT, _ struct{}) bool {
			if sut.keys.Has(sut.fx.keyA) {
				_, _ = sut.keys.Remove(sut.fx.keyAFP)
			} else {
				_ = sut.keys.Add(sut.fx.keyA, "keyA")
			}
			sut.tr.reconsider()
			return sut.keys.Has(sut.fx.keyA)
		},
		func(m *trustSeqModel, _ struct{}, nowAuth bool) error {
			m.KeyAAuthorized = nowAuth
			if m.HasPeer {
				if m.Settled && m.SettledOK {
					prev := m.PeerTrusts
					m.PeerTrusts = m.lets(m.ActiveKeyB, m.PeerHasOwner)
					if prev && !m.PeerTrusts {
						m.Revocations++
					}
				} else if m.HasCarry {
					prev := m.CarryTrusts
					m.CarryTrusts = m.lets(m.CarryKeyB, m.CarryHasOwner)
					if prev && !m.CarryTrusts {
						m.Revocations++
					}
				}
			}
			return nil
		},
	)

	expireCertsRule := stateful.StaticRule("ExpireCerts", 2, gen.Const(struct{}{}),
		func(sut *trustSUT, _ struct{}) struct{} {
			sut.clockMu.Lock()
			nowUnix := sut.now.Unix()
			sut.clockMu.Unlock()
			if sut.tr.expirePeerCerts(nowUnix) {
				sut.tr.reconsider()
			}
			return struct{}{}
		},
		func(m *trustSeqModel, _ struct{}, _ struct{}) error {
			nowUnix := m.Now.Unix()
			expired := false
			if m.HasPeer {
				if m.PeerCertExpires > 0 && nowUnix > m.PeerCertExpires {
					m.PeerCertExpires = 0
					m.PeerHasOwner = false
					expired = true
				}
				if m.HasCarry && m.CarryCertExpires > 0 && nowUnix > m.CarryCertExpires {
					m.CarryCertExpires = 0
					m.CarryHasOwner = false
					prev := m.CarryTrusts
					m.CarryTrusts = m.lets(m.CarryKeyB, false)
					if prev && !m.CarryTrusts {
						m.Revocations++
					}
					expired = true
				}
				if expired && m.Settled && m.SettledOK {
					prev := m.PeerTrusts
					m.PeerTrusts = m.lets(m.ActiveKeyB, m.PeerHasOwner)
					if prev && !m.PeerTrusts {
						m.Revocations++
					}
				}
			}
			return nil
		},
	)

	advanceClockRule := stateful.StaticRule("AdvanceClock", 2, gen.OneOf(3*time.Second, 6*time.Second, 11*time.Second),
		func(sut *trustSUT, delta time.Duration) struct{} {
			sut.clockMu.Lock()
			sut.now = sut.now.Add(delta)
			sut.clockMu.Unlock()
			return struct{}{}
		},
		func(m *trustSeqModel, delta time.Duration, _ struct{}) error {
			m.Now = m.Now.Add(delta)
			return nil
		},
	)

	stateful.Run(t, stateful.Config[*trustSUT, trustSeqModel]{
		MaxSteps: 35,
		NewSUT:   func() *trustSUT { return newTrustSUT(fx) },
		CloseSUT: func(s *trustSUT) { s.close() },
		NewModel: func() trustSeqModel {
			return trustSeqModel{Now: fx.baseClock, KeyAAuthorized: true}
		},
		Actions: []stateful.ActionSpec[*trustSUT, trustSeqModel]{
			bindRule,
			settleOKRule,
			settleErrRule,
			forgetRule,
			toggleKeyRule,
			expireCertsRule,
			advanceClockRule,
		},
		CheckInvariant: checkTrustSeqInvariants,
		AfterStep: func(t *homun.T, _ *trustSUT, m trustSeqModel) {
			t.Target(float64(m.CarryTransitions*10 + m.Revocations*5 + int(m.ExpectedDrops)*3))
			t.Cover("carry_active", 10, m.HasCarry)
			t.Cover("revocation_seen", 5, m.Revocations > 0)
			t.Cover("drop_emitted", 10, m.ExpectedDrops > 0)
		},
	}, homun.WithChecks(150), homun.WithPropID("p2p_trust_state_machine_seq"))
}

// Concurrent linearizability model for atomic trust session operations.
// Uses monotonically-revoking keyA and Bundle[int] session handles so every
// concurrent operation has a crisp linearizable point under trust.mu.
type trustParModel struct {
	Sessions     stateful.Bundle[int]
	ActiveSessID int
	KeyARevoked  bool
	HasPeer      bool
	SettledOK    bool
	PeerTrusts   bool
	HasCarry     bool
	CarryTrusts  bool
}

func cloneTrustParModel(m trustParModel) trustParModel {
	m.Sessions = m.Sessions.Clone()
	return m
}

func equalTrustParModel(a, b trustParModel) bool {
	return a.ActiveSessID == b.ActiveSessID &&
		a.KeyARevoked == b.KeyARevoked &&
		a.HasPeer == b.HasPeer &&
		a.SettledOK == b.SettledOK &&
		a.PeerTrusts == b.PeerTrusts &&
		a.HasCarry == b.HasCarry &&
		a.CarryTrusts == b.CarryTrusts &&
		a.Sessions.Equal(b.Sessions)
}

func hashTrustParModel(m trustParModel) uint64 {
	var h uint64 = 1469598103934665603
	mix := func(v uint64) {
		h *= 1099511628211
		h ^= v
	}
	mixBool := func(b bool) {
		if b {
			mix(1)
		} else {
			mix(0)
		}
	}
	mix(uint64(m.ActiveSessID))
	mixBool(m.KeyARevoked)
	mixBool(m.HasPeer)
	mixBool(m.SettledOK)
	mixBool(m.PeerTrusts)
	mixBool(m.HasCarry)
	mixBool(m.CarryTrusts)
	for _, id := range m.Sessions.Items() {
		mix(uint64(id))
	}
	return h
}

func TestTrustStateMachineHomunParallel(t *testing.T) {
	t.Parallel()
	fx := newTrustKeyFixture(t)

	type queryObs struct {
		OK     bool
		Trusts bool
	}

	bindSameKey := stateful.StaticRule("BindSameKey", 4, gen.Const(struct{}{}),
		func(sut *trustSUT, _ struct{}) int {
			return sut.bind(false)
		},
		func(m *trustParModel, _ struct{}, id int) error {
			m.Sessions.Add(id)
			if m.HasPeer && m.SettledOK {
				m.HasCarry = true
				m.CarryTrusts = m.PeerTrusts
				m.SettledOK = false
				m.PeerTrusts = false
			} else if !m.HasPeer {
				m.HasPeer = true
				m.SettledOK = false
				m.HasCarry = false
				m.PeerTrusts = false
			}
			// If HasPeer && !SettledOK: rebind in place preserves carry unchanged (clock static).
			m.ActiveSessID = id
			return nil
		},
	)

	settleSession := stateful.BundleRule("SettleSessionOK", 5,
		func(m trustParModel) stateful.Bundle[int] { return m.Sessions },
		nil,
		func(sut *trustSUT, id int, _ struct{}) struct{} {
			sess, st := sut.getSess(id)
			if sess == nil || st == nil {
				return struct{}{}
			}
			sut.tr.mu.Lock()
			gen := sut.tr.gen
			sut.tr.mu.Unlock()
			trusts := sut.tr.lets(sess.remoteKey, nil)
			sut.tr.applyExchange(homunRemotePeerID, sess, st, gen, 1, 0, Peer{
				ID: homunRemotePeerID, Node: "remote", Key: sess.remoteKey, Trusts: trusts, TrustedBy: true,
			})
			sut.tr.settle(homunRemotePeerID, sess, st, gen, nil)
			return struct{}{}
		},
		func(m *trustParModel, id int, _ struct{}, _ struct{}) error {
			if !m.HasPeer || m.ActiveSessID != id {
				// Superseded or forgotten session settle is ignored by trust.go.
				return nil
			}
			m.SettledOK = true
			m.PeerTrusts = !m.KeyARevoked
			m.HasCarry = false
			m.CarryTrusts = false
			return nil
		},
	)

	forgetSession := stateful.BundleRule("ForgetSession", 3,
		func(m trustParModel) stateful.Bundle[int] { return m.Sessions },
		nil,
		func(sut *trustSUT, id int, _ struct{}) struct{} {
			sess, _ := sut.getSess(id)
			if sess == nil {
				return struct{}{}
			}
			sut.tr.forgetQuiet(homunRemotePeerID, sess)
			return struct{}{}
		},
		func(m *trustParModel, id int, _ struct{}, _ struct{}) error {
			if !m.HasPeer || m.ActiveSessID != id {
				return nil
			}
			m.HasPeer = false
			m.ActiveSessID = 0
			m.SettledOK = false
			m.PeerTrusts = false
			m.HasCarry = false
			m.CarryTrusts = false
			return nil
		},
	)

	queryGet := stateful.StaticRule("QueryGet", 4, gen.Const(struct{}{}),
		func(sut *trustSUT, _ struct{}) queryObs {
			p, ok := sut.tr.get(homunRemotePeerID)
			return queryObs{OK: ok, Trusts: p.Trusts}
		},
		func(m *trustParModel, _ struct{}, got queryObs) error {
			wantOK := m.HasPeer && m.SettledOK
			if got.OK != wantOK {
				return fmt.Errorf("get ok=%v, want %v", got.OK, wantOK)
			}
			if wantOK && got.Trusts != m.PeerTrusts {
				return fmt.Errorf("get Trusts=%v, want %v", got.Trusts, m.PeerTrusts)
			}
			return nil
		},
	)

	queryGetForSession := stateful.BundleRule("QueryGetForSession", 4,
		func(m trustParModel) stateful.Bundle[int] { return m.Sessions },
		nil,
		func(sut *trustSUT, id int, _ struct{}) queryObs {
			sess, _ := sut.getSess(id)
			p, ok := sut.tr.getForSession(homunRemotePeerID, sess)
			return queryObs{OK: ok, Trusts: p.Trusts}
		},
		func(m *trustParModel, id int, _ struct{}, got queryObs) error {
			wantOK := m.HasPeer && m.SettledOK && m.ActiveSessID == id
			if got.OK != wantOK {
				return fmt.Errorf("getForSession(%d) ok=%v, want %v (active=%d)", id, got.OK, wantOK, m.ActiveSessID)
			}
			if wantOK && got.Trusts != m.PeerTrusts {
				return fmt.Errorf("getForSession(%d) Trusts=%v, want %v", id, got.Trusts, m.PeerTrusts)
			}
			return nil
		},
	)

	queryStanding := stateful.StaticRule("QueryStanding", 4, gen.Const(struct{}{}),
		func(sut *trustSUT, _ struct{}) queryObs {
			p, ok := sut.tr.standing(homunRemotePeerID)
			return queryObs{OK: ok, Trusts: p.Trusts}
		},
		func(m *trustParModel, _ struct{}, got queryObs) error {
			wantOK := m.HasPeer && (m.SettledOK || m.HasCarry)
			wantTrust := m.PeerTrusts
			if m.HasPeer && !m.SettledOK && m.HasCarry {
				wantTrust = m.CarryTrusts
			}
			if got.OK != wantOK {
				return fmt.Errorf("standing ok=%v, want %v", got.OK, wantOK)
			}
			if wantOK && got.Trusts != wantTrust {
				return fmt.Errorf("standing Trusts=%v, want %v", got.Trusts, wantTrust)
			}
			return nil
		},
	)

	revokeOnce := stateful.StaticRule("RevokeKeyA", 2, gen.Const(struct{}{}),
		func(sut *trustSUT, _ struct{}) struct{} {
			_, _ = sut.keys.Remove(sut.fx.keyAFP)
			sut.tr.reconsider()
			return struct{}{}
		},
		func(m *trustParModel, _ struct{}, _ struct{}) error {
			m.KeyARevoked = true
			if m.HasPeer {
				if m.SettledOK {
					m.PeerTrusts = false
				}
				if m.HasCarry {
					m.CarryTrusts = false
				}
			}
			return nil
		},
	)

	stateful.RunParallel(t, stateful.ParallelConfig[*trustSUT, trustParModel]{
		Config: stateful.Config[*trustSUT, trustParModel]{
			NewSUT:   func() *trustSUT { return newTrustSUT(fx) },
			CloseSUT: func(s *trustSUT) { s.close() },
			NewModel: func() trustParModel { return trustParModel{} },
			Actions: []stateful.ActionSpec[*trustSUT, trustParModel]{
				bindSameKey,
				settleSession,
				forgetSession,
				queryGet,
				queryGetForSession,
				queryStanding,
				revokeOnce,
			},
		},
		Workers:          3,
		MaxPrefixSteps:   3,
		MaxParallelSteps: 4,
		ParallelRetries:  5,
		AttemptTimeout:   2 * time.Second,
		CloneModel:       cloneTrustParModel,
		EqualModel:       equalTrustParModel,
		HashModel:        hashTrustParModel,
		FinalSnapshot: func(sut *trustSUT) func(trustParModel) error {
			gp, gok := sut.tr.get(homunRemotePeerID)
			sp, sok := sut.tr.standing(homunRemotePeerID)
			return func(finalM trustParModel) error {
				wantGet := finalM.HasPeer && finalM.SettledOK
				if gok != wantGet || (wantGet && gp.Trusts != finalM.PeerTrusts) {
					return fmt.Errorf("final get=(%v,%v), want (%v,%v)", gok, gp.Trusts, wantGet, finalM.PeerTrusts)
				}
				wantStand := finalM.HasPeer && (finalM.SettledOK || finalM.HasCarry)
				wantStandTrust := finalM.PeerTrusts
				if finalM.HasPeer && !finalM.SettledOK && finalM.HasCarry {
					wantStandTrust = finalM.CarryTrusts
				}
				if sok != wantStand || (wantStand && sp.Trusts != wantStandTrust) {
					return fmt.Errorf("final standing=(%v,%v), want (%v,%v)", sok, sp.Trusts, wantStand, wantStandTrust)
				}
				return nil
			}
		},
	}, homun.WithChecks(60), homun.WithPropID("p2p_trust_state_machine_parallel"))
}

// --- 3. Virtual-Time Probe Deadline Property (homun.SyncTest) ---

type probeDeadlineOpKind int

const (
	probeOpRequest probeDeadlineOpKind = iota
	probeOpApplyReadDeadline
	probeOpNoteReadNow
	probeOpNoteReadBeforeLastProbe
	probeOpNoteReadBetweenProbes
)

type probeDeadlineStep struct {
	Sleep time.Duration
	Op    probeDeadlineOpKind
}

func TestCtrlSessionProbeDeadlineHomunSyncTest(t *testing.T) {
	t.Parallel()
	stepGen := homun.Custom(func(s *homun.Source) probeDeadlineStep {
		return probeDeadlineStep{
			Sleep: s.Draw(gen.OneOf(
				500*time.Millisecond,
				2*time.Second,
				5*time.Second,
				16*time.Second,
			)),
			Op: s.Draw(gen.OneOf(
				probeOpRequest,
				probeOpRequest,
				probeOpApplyReadDeadline,
				probeOpNoteReadNow,
				probeOpNoteReadBeforeLastProbe,
				probeOpNoteReadBetweenProbes,
				probeOpNoteReadBetweenProbes,
			)),
		}
	})

	homun.Check(t, func(t *homun.T) {
		steps := t.Draw("steps", gen.SliceOf(stepGen, 1, 20))
		repeatedProbeThenValidRead := false

		homun.SyncTest(t, func(t *homun.T) {
			rec := &deadlineRecordingConn{Conn: newDiscardNetConn()}
			sess := &ctrlSession{
				conn:   rec,
				pingCh: make(chan struct{}, 1),
				closed: make(chan struct{}),
			}
			t.Cleanup(func() { sess.close() })

			timeout := min(revalidateProbeTimeout, controlReadDeadline)
			var (
				activeDeadline   time.Time
				probeStartedAt   time.Time
				secondProbeAt    time.Time
				repeatedInWindow bool
			)

			lastRecordedDeadline := func() (time.Time, bool) {
				rec.mu.Lock()
				defer rec.mu.Unlock()
				if len(rec.deadlines) == 0 {
					return time.Time{}, false
				}
				return rec.deadlines[len(rec.deadlines)-1], true
			}

			for i, st := range steps {
				if st.Sleep > 0 {
					time.Sleep(st.Sleep)
				}
				now := time.Now()
				switch st.Op {
				case probeOpRequest:
					sess.requestProbe()
					next := now.Add(timeout)
					if !activeDeadline.IsZero() && activeDeadline.UnixNano() < next.UnixNano() {
						// Preserve earliest active probe deadline AND original probeStartedAt.
						repeatedInWindow = true
						secondProbeAt = now
					} else {
						activeDeadline = next
						probeStartedAt = now
						secondProbeAt = time.Time{}
						repeatedInWindow = false
					}
					gotDL, ok := lastRecordedDeadline()
					if !ok || gotDL.UnixNano() != activeDeadline.UnixNano() {
						t.Fatalf("step %d requestProbe: recorded deadline=%v, want %v", i, gotDL, activeDeadline)
					}

				case probeOpApplyReadDeadline:
					sess.applyReadDeadline()
					wantDL := now.Add(controlReadDeadline)
					if !activeDeadline.IsZero() && activeDeadline.Before(wantDL) {
						wantDL = activeDeadline
					}
					gotDL, ok := lastRecordedDeadline()
					if !ok || gotDL.UnixNano() != wantDL.UnixNano() {
						t.Fatalf("step %d applyReadDeadline: recorded deadline=%v, want %v", i, gotDL, wantDL)
					}

				case probeOpNoteReadNow:
					sess.noteReadSuccess(now)
					if !activeDeadline.IsZero() && !probeStartedAt.After(now) {
						activeDeadline = time.Time{}
						probeStartedAt = time.Time{}
						secondProbeAt = time.Time{}
						repeatedInWindow = false
					}

				case probeOpNoteReadBeforeLastProbe:
					// Read completed strictly before the probe started must NOT clear the active probe.
					readAt := now.Add(-time.Second)
					if !probeStartedAt.IsZero() {
						readAt = probeStartedAt.Add(-time.Millisecond)
					}
					sess.noteReadSuccess(readAt)
					if !activeDeadline.IsZero() && !probeStartedAt.After(readAt) {
						activeDeadline = time.Time{}
						probeStartedAt = time.Time{}
						secondProbeAt = time.Time{}
						repeatedInWindow = false
					}

				case probeOpNoteReadBetweenProbes:
					// Directly tests the regression where a second requestProbe() must not advance
					// probeStartedAt and prevent a valid post-first-probe reply from clearing the probe.
					readAt := now
					if repeatedInWindow && secondProbeAt.After(probeStartedAt) {
						readAt = probeStartedAt.Add(secondProbeAt.Sub(probeStartedAt) / 2)
						repeatedProbeThenValidRead = true
					}
					sess.noteReadSuccess(readAt)
					if !activeDeadline.IsZero() && !probeStartedAt.After(readAt) {
						activeDeadline = time.Time{}
						probeStartedAt = time.Time{}
						secondProbeAt = time.Time{}
						repeatedInWindow = false
					}
				}

				gotNano := sess.probeDeadlineNano.Load()
				var wantNano int64
				if !activeDeadline.IsZero() {
					wantNano = activeDeadline.UnixNano()
				}
				if gotNano != wantNano {
					t.Fatalf("step %d (%v): probeDeadlineNano=%d, want %d (probeStartedAt=%v)",
						i, st.Op, gotNano, wantNano, probeStartedAt)
				}
			}
		})

		t.Cover("repeated_probe_then_valid_read_clears", 15, repeatedProbeThenValidRead)
	}, homun.WithChecks(200), homun.WithPropID("p2p_ctrl_probe_deadline_synctest"))
}
