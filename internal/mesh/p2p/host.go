// Package p2p links mako daemons to each other over IVNP.
//
// Each daemon runs an embedded IVNP router and destination identity kept in
// its configuration directory (ivnp.key). Peers reach each other directly on
// the local LAN/Tailscale context ("lan") or globally over the IVNP overlay
// ("ivnp_net") and optional public I2P fallback ("i2p"), and optionally over
// a self-hosted dedicated mesh (see mesh.go), seamlessly roaming active
// streams between "lan", the mesh and "ivnp_net" inside a MigrationDomain. Who
// may ask what of whom is a matter of keys, and runs one way (see trust.go):
// a host serves the mako protocol's streams, and sends its state, to the peers
// it lets in.
package p2p

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/crypto/ssh"
	"gosuda.org/ivnp"

	"github.com/ironpark/mako/internal/wire/config"
)

const (
	// portMako carries Mako protocol request streams (/mako/3).
	portMako = 4243
	// portControl carries the persistent framed control stream (trust, access, keepalive).
	portControl = 4244
	// portState carries dedicated NodeState push streams so large snapshots cannot
	// disrupt or disconnect the persistent portControl session.
	portState = 4245

	// lanNetworkName and lanNetworkID identify Mako's local direct LAN network context.
	lanNetworkName = "lan"
	lanNetworkID   = 109

	// Bound a fresh LAN stream handshake even if the control stream is
	// healthy. Leave the rest of the caller's deadline for normal routing.
	lanStreamTimeout = time.Second

	// migrationDomainName identifies the trust-boundary-safe roaming domain
	// joining lan, the dedicated mesh and ivnp_net, whichever are on.
	migrationDomainName = "device-mesh"

	// maxStateBytes caps a single compressed NodeState push on portState from a trusted peer.
	maxStateBytes = 8 << 20
	// maxUntrustedStateBytes caps a single NodeState push on portState from a peer
	// that this host does not trust (!Trusts && TrustedBy).
	maxUntrustedStateBytes = 1 << 20

	// maxProbeHints, hintProbeBudget, and hintProbeHeadStart bound local hint
	// probing per link attempt.
	maxProbeHints      = 4
	hintProbeBudget    = 2 * time.Second
	hintProbeHeadStart = 350 * time.Millisecond

	// retireWriteTimeout bounds asynchronous frameSuperseded retirement so a
	// wedged writer unblocks deterministically.
	retireWriteTimeout = 500 * time.Millisecond

	// maxNetChangeRetries bounds retries of NotifyNetworkChange on DeadlineExceeded.
	maxNetChangeRetries = 2

	// DoS bounds for control and state sessions.
	maxPendingTrust                = 2
	maxControlHandlersPerSession   = 2
	maxStateHandlersPerSession     = 2
	maxGlobalStateStreams          = 32
	maxUntrustedGlobalStateStreams = 8

	// lightMaxTransitTunnels and lightMaxTransitBandwidthBytesS size desktop
	// "light" transit contribution so reachable desktops stay net-positive on
	// ivnp_net (covering exploratory + client renewal overlap and mobile peers).
	lightMaxTransitTunnels         = 32
	lightMaxTransitBandwidthBytesS = 1 << 20 // 1 MiB/s

	// lightMaxSessions caps each transport's sessions on a public network a
	// desktop takes a light part in, or uses only to fall back on: ivnp's
	// own default, 256, sized for a contributor, kept 256 NTCP2 sessions of
	// some 130 KB each open on the public I2P fallback and ivnp_net alike.
	// 32 transit tunnels and the node's own pools need far fewer peers.
	lightMaxSessions = 64
)

var (
	// trustTimeout bounds how long a host waits for another to introduce
	// itself and for control-plane replies.
	trustTimeout = 10 * time.Second

	// trustedStateReadTimeout bounds reading a verified locally trusted peer's
	// portState payload after its 12-byte header has been read under trustTimeout.
	trustedStateReadTimeout = 25 * time.Second

	// controlKeepaliveInterval sends periodic pings on idle control streams
	// so dropped peer links are detected promptly.
	controlKeepaliveInterval = 15 * time.Second

	// controlReadDeadline bounds how long a settled control stream may sit silent
	// without any frame (including keepalive ping/pong) before being closed.
	controlReadDeadline = 3 * controlKeepaliveInterval

	// revalidateProbeTimeout bounds how long a control session may remain silent
	// after an on-demand liveness probe (RevalidateLinks or tie-break rejection).
	revalidateProbeTimeout = 15 * time.Second

	// sleepWakeThreshold is the positive wall-vs-monotonic clock skew threshold
	// that indicates host sleep/wake suspension.
	sleepWakeThreshold = 12 * time.Second

	// i2pUpgradeBaseInterval, i2pUpgradeMaxInterval, and i2pUpgradeDialTimeout
	// govern periodic background upgrades from public I2P fallback to faster paths.
	i2pUpgradeBaseInterval = 45 * time.Second
	i2pUpgradeMaxInterval  = 5 * time.Minute
	i2pUpgradeDialTimeout  = 15 * time.Second

	// maxUnauthControlPeers bounds concurrent inbound unauthenticated control peers.
	maxUnauthControlPeers = 64
)

// Control frame kinds on portControl. Kind 5 is reserved (NodeState travels on portState).
const (
	frameTrustIntro  byte = 1
	frameTrustReply  byte = 2
	frameTrustFinal  byte = 3
	frameTrustReject byte = 4
	frameAccessReq   byte = 6
	frameAccessResp  byte = 7
	framePing        byte = 8
	framePong        byte = 9
	// frameSuperseded precedes closing a control session that a newer
	// session to the same peer replaced, so the peer waits for that session
	// instead of reporting the link gone. Older hosts ignore it.
	frameSuperseded byte = 10
)

// ErrReset reports an abortively reset peer stream (for example after trust revocation).
var ErrReset = ivnp.ErrStreamReset

// NetworkChangeKind classifies an OS-level network transition forwarded to IVNP.
type NetworkChangeKind uint8

const (
	// NetworkChangeTopology indicates an interface, IP, or route change.
	NetworkChangeTopology NetworkChangeKind = iota
	// NetworkChangeDown indicates connectivity loss on the specified networks.
	NetworkChangeDown
	// NetworkChangeUp indicates connectivity restoration on the specified networks.
	NetworkChangeUp
)

// NetworkChange describes an OS network transition reported to a Host.
type NetworkChange struct {
	Kind NetworkChangeKind
	// Networks names affected IVNP contexts ("lan", "ivnp_net", "i2p", or a
	// mesh handle). Empty applies to all configured networks on the host.
	Networks         []string
	ResetConnections bool
}

// selectLANAddrsFunc, networkSnapshotFunc, and defaultRouteEgressFunc are
// overridden in tests to inject deterministic LAN/Tailscale IP, egress, and
// OS interface transitions.
var (
	selectLANAddrsFunc     = selectLANAddrs
	networkSnapshotFunc    = networkSnapshot
	defaultRouteEgressFunc = defaultRouteEgressSnapshot
)

// Stream is an authenticated bidirectional Mako protocol stream over IVNP.
type Stream struct {
	net.Conn
	remote    PeerID
	onClose   func()
	closeOnce sync.Once
}

// RemotePeer returns the cryptographically authenticated IVNP peer ID.
func (s *Stream) RemotePeer() PeerID { return s.remote }

// CloseWrite half-closes the outbound side of the stream when supported.
func (s *Stream) CloseWrite() error {
	if cw, ok := s.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}

// Reset abortively tears down the stream with FlagReset so the peer observes ErrReset.
func (s *Stream) Reset() error {
	var err error
	if r, ok := s.Conn.(interface{ Reset() error }); ok {
		err = r.Reset()
	} else {
		err = s.Conn.Close()
	}
	s.closeOnce.Do(func() {
		if s.onClose != nil {
			s.onClose()
		}
	})
	return err
}

// Close gracefully closes the stream and unregisters it from host tracking.
func (s *Stream) Close() error {
	err := s.Conn.Close()
	s.closeOnce.Do(func() {
		if s.onClose != nil {
			s.onClose()
		}
	})
	return err
}

// Config controls how a Mako IVNP Host listens, discovers, and roams.
type Config struct {
	// Dir keeps ivnp.key, authorized_keys, and encrypted IVNP router state.
	Dir string
	// Host is the address to listen on, "" for every interface.
	Host string
	// Port is the TCP and UDP port; 0 picks an ephemeral port.
	Port int
	// ExplicitListen is true when p2p.listen was explicitly set in config.json.
	// When false (default Option B), "lan" binds :4243 and overlay networks
	// share one random ephemeral port via WithPortGroup("overlay").
	// When true, all enabled networks share one TCP/UDP port via WithSharedPorts().
	ExplicitListen bool
	// Node and Name are the daemon's node ID and name.
	Node, Name string
	// Owner is the SSH key that vouches for the host, nil for none.
	Owner ssh.Signer
	// SSHAuthorizedKeys is the user's own SSH authorized_keys file.
	SSHAuthorizedKeys string
	// OnPeer is told how the host stands with a peer each time the two introduce themselves.
	OnPeer func(Peer)
	// OnDrop is told of a peer the host no longer has a link to, off the network goroutine.
	OnDrop func(id string)
	// OnEvict is told of an unauthenticated inbound peer evicted by the control
	// peer cap so the caller can release per-peer resources without auto-relinking.
	OnEvict func(id string)
	// OnLANChange is invoked when the desktop OS watcher or periodic LAN scan
	// observes a LAN interface or address change so discovery can refresh mDNS.
	OnLANChange func()
	// OnNetworkChange is invoked when the desktop OS watcher observes an online
	// network transition so the daemon can clear peer relink backoff immediately,
	// even when local LAN transport is disabled.
	OnNetworkChange func()
	// SocketControl optionally configures raw OS sockets opened by IVNP
	// transports and local LAN probes (for example Android Network.bindSocket).
	SocketControl func(network, address string, c syscall.RawConn) error
	// LAN enables the local 0-hop direct LAN/Tailscale network context (default true).
	LAN bool
	// I2PFallback enables the public I2P (netId=2) fallback overlay alongside ivnp_net (default true).
	I2PFallback bool
	// RelayedOnly disables 0-hop direct paths on ivnp_net and isolates ivnp_net from lan roaming.
	RelayedOnly bool
	// Participation controls overlay transit contribution on ivnp_net:
	// "off", "light", "warm", or "contributor".
	Participation string
	// Mesh joins a self-hosted dedicated IVNP network, nil for none.
	Mesh *MeshConfig
	// Mobile pins all networks to ParticipationClient + WithOutboundOnly() with zero listeners.
	Mobile bool
	// LANOnly starts a fast deterministic loopback-only "lan" host without internet overlays
	// or disk persistence, used by unit and daemon mesh tests.
	LANOnly bool
	// UserAgent names the build.
	UserAgent string
	// NoNAT disables NAT-PMP / UPnP port mapping.
	NoNAT bool
	Log   *slog.Logger

	// customNetworks and customDestOpts allow in-package tests to inject isolated
	// loopback dedicated relay topologies without polluting production options.
	customNetworks []ivnp.NetworkConfig
	customDestOpts []ivnp.DestinationOption
}

// Host is a daemon's embedded IVNP router and destination host.
type Host struct {
	cfg           Config
	router        *ivnp.Router
	routerPtr     atomic.Pointer[ivnp.Router]
	dest          *ivnp.Destination
	id            PeerID
	sshPub        ssh.PublicKey
	lanEnabled    bool
	allowLoopback bool
	networkNames  []string

	lanDynamic            bool
	lanRefreshMu          sync.Mutex
	lanLastPrimary        netip.Addr
	lanLastTailscale      netip.Addr
	lastNetSnap           string
	lastEgressSnap        string
	netSnapInit           bool
	egressSnapInit        bool
	netPendingSnap        string
	netRetryCount         int
	netRetryCallbacksSent bool
	netRetryChanges       []NetworkChange
	netWatchStop          func()
	notifyNetChangeFunc   func(context.Context, NetworkChange) error
	dialLegsFunc          func(context.Context, PeerID, []ivnp.DialLeg, string) (net.Conn, error)

	admittedLANMu  sync.RWMutex
	admittedLANIPs map[netip.Addr]struct{}

	// meshRouterInfo is the RouterInfo last written to config.MeshRouterFile,
	// under meshFileMu, which keeps writes of the file one at a time.
	meshFileMu     sync.Mutex
	meshRouterInfo []byte

	makoLn          net.Listener
	ctrlLn          net.Listener
	stateLn         net.Listener
	probeSrv        *probeServer
	standaloneProbe *probeServer

	trust *trust
	log   *slog.Logger

	handlersMu    sync.RWMutex
	streamHandler func(*Stream)
	stateHandler  func(Peer, []byte)
	accessHandler func(Peer, string, string)

	ctrlMu      sync.Mutex
	ctrlClosed  bool
	ctrlPeers   map[PeerID]*ctrlSession
	ctrlChanged chan struct{} // closed and replaced whenever ctrlPeers gains a session
	ctrlDialing map[PeerID]*ctrlDialAttempt
	hintProbing map[PeerID]*hintProbeFlight
	peerHints   map[PeerID]string // peer ID -> last probed local host:port hint

	inboundMu     sync.Mutex
	inboundClosed bool
	inbound       map[PeerID]map[*Stream]struct{}
	stateConns    map[PeerID]map[net.Conn]stateConnEntry

	stateSem          chan struct{}
	untrustedStateSem chan struct{}
	stateSeq          atomic.Uint64

	ctx       context.Context
	cancel    context.CancelFunc
	done      chan struct{}
	watchDone chan struct{}
	acceptWG  sync.WaitGroup
	sessionWG sync.WaitGroup
	once      sync.Once
	closeErr  error
}

type stateConnEntry struct {
	sess         *ctrlSession
	requireTrust bool
}

type ctrlDialAttempt struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	sess    *ctrlSession
	err     error
}

type hintProbeFlight struct {
	done chan struct{}
	once sync.Once
}

func (f *hintProbeFlight) finish() {
	f.once.Do(func() { close(f.done) })
}

type trustWaitResult struct {
	reply trustReplyMsg
	err   error
}

type accessReqMsg struct {
	Seq   uint64 `json:"seq"`
	Note  string `json:"note"`
	Token string `json:"token,omitempty"`
}

type accessRespMsg struct {
	Seq uint64 `json:"seq"`
}

type stateEnvelope struct {
	seq  uint64
	data []byte
}

type ctrlSession struct {
	host          *Host
	remote        PeerID
	remoteKey     ssh.PublicKey
	conn          net.Conn
	outbound      bool
	preAuthorized bool
	created       time.Time

	writeMu sync.Mutex
	seq     atomic.Uint64

	mu               sync.Mutex
	trustWaiters     map[uint64]chan trustWaitResult
	pendingFinal     map[uint64]pendingInboundTrust
	pendingFinalBusy int
	pendingFinalDone chan struct{}
	accessWait       map[uint64]chan struct{}

	stateMu      sync.Mutex
	pendingState *stateEnvelope
	stateNotify  chan struct{}

	pingCh            chan struct{}
	pongCh            chan struct{}
	readDeadlineMu    sync.Mutex
	probeDeadlineNano atomic.Int64
	probeStartedAt    time.Time
	lastTrafficNano   atomic.Int64
	handlerSem        chan struct{}
	stateSem          chan struct{}

	closed    chan struct{}
	closeOnce sync.Once
	// superseded is set when this session is replaced by a newer control
	// session (either locally via retireSession or announced by the peer).
	superseded atomic.Bool
}

func (s *ctrlSession) requestProbe() {
	if s == nil || s.isClosed() {
		return
	}
	timeout := min(revalidateProbeTimeout, controlReadDeadline)
	s.readDeadlineMu.Lock()
	if s.isClosed() {
		s.readDeadlineMu.Unlock()
		return
	}
	now := time.Now()
	next := now.Add(timeout)
	dl := next
	if existing := s.probeDeadlineNano.Load(); existing > 0 && existing < next.UnixNano() {
		dl = time.Unix(0, existing)
	} else {
		s.probeDeadlineNano.Store(next.UnixNano())
		s.probeStartedAt = now
	}
	if s.conn != nil {
		_ = s.conn.SetReadDeadline(dl)
	}
	s.readDeadlineMu.Unlock()
	select {
	case s.pingCh <- struct{}{}:
	default:
	}
}

func (s *ctrlSession) applyReadDeadline() {
	s.readDeadlineMu.Lock()
	defer s.readDeadlineMu.Unlock()
	if s.isClosed() || s.conn == nil {
		return
	}
	dl := time.Now().Add(controlReadDeadline)
	if pNano := s.probeDeadlineNano.Load(); pNano > 0 {
		if pd := time.Unix(0, pNano); pd.Before(dl) {
			dl = pd
		}
	}
	_ = s.conn.SetReadDeadline(dl)
}

func (s *ctrlSession) noteReadSuccess(readAt time.Time) {
	s.lastTrafficNano.Store(readAt.UnixNano())
	s.readDeadlineMu.Lock()
	if s.probeDeadlineNano.Load() > 0 && !s.probeStartedAt.After(readAt) {
		s.probeDeadlineNano.Store(0)
		s.probeStartedAt = time.Time{}
	}
	s.readDeadlineMu.Unlock()
}

func (s *ctrlSession) lastTraffic() time.Time {
	if n := s.lastTrafficNano.Load(); n > 0 {
		return time.Unix(0, n)
	}
	return s.created
}

func (s *ctrlSession) nextSeq() uint64 { return s.seq.Add(1) }

func (s *ctrlSession) isClosed() bool {
	select {
	case <-s.closed:
		return true
	default:
		return false
	}
}

func (s *ctrlSession) enqueueState(env stateEnvelope) {
	s.stateMu.Lock()
	if s.pendingState == nil || env.seq == 0 || env.seq >= s.pendingState.seq {
		cp := env
		s.pendingState = &cp
	}
	s.stateMu.Unlock()
	select {
	case s.stateNotify <- struct{}{}:
	default:
	}
}

func (s *ctrlSession) takePendingState() (stateEnvelope, bool) {
	s.stateMu.Lock()
	env := s.pendingState
	s.pendingState = nil
	s.stateMu.Unlock()
	if env == nil {
		return stateEnvelope{}, false
	}
	return *env, true
}

func (s *ctrlSession) peerAddr() string {
	if info, ok := ivnp.ConnInfo(s.conn); ok && info.Network != "" {
		if info.Network == lanNetworkName && s.host != nil {
			s.host.ctrlMu.Lock()
			hint := s.host.peerHints[s.remote]
			s.host.ctrlMu.Unlock()
			if hint != "" {
				return hint
			}
		}
		return info.Network
	}
	return s.remote.String()
}

func (s *ctrlSession) sendRaw(kind byte, data []byte) error {
	if len(data) > maxControlMessage {
		return fmt.Errorf("p2p: control frame of %d bytes exceeds limit %d", len(data), maxControlMessage)
	}
	s.writeMu.Lock()
	_ = s.conn.SetWriteDeadline(time.Now().Add(trustTimeout))
	err := writeFrame(s.conn, kind, data)
	_ = s.conn.SetWriteDeadline(time.Time{})
	s.writeMu.Unlock()
	if err != nil {
		// Any failed write may have left a partial frame on the stream; tear
		// down the session immediately so framing can never desynchronize.
		s.close()
	}
	return err
}

func (s *ctrlSession) sendJSON(kind byte, v any) error {
	data, err := marshalJSONFrame(v)
	if err != nil {
		return err
	}
	return s.sendRaw(kind, data)
}

func (s *ctrlSession) registerTrustWaiter(seq uint64) chan trustWaitResult {
	ch := make(chan trustWaitResult, 1)
	s.mu.Lock()
	if s.trustWaiters == nil {
		s.trustWaiters = map[uint64]chan trustWaitResult{}
	}
	s.trustWaiters[seq] = ch
	s.mu.Unlock()
	return ch
}

func (s *ctrlSession) unregisterTrustWaiter(seq uint64) {
	s.mu.Lock()
	delete(s.trustWaiters, seq)
	s.mu.Unlock()
}

func (s *ctrlSession) deliverTrustReply(seq uint64, res trustWaitResult) {
	s.mu.Lock()
	ch := s.trustWaiters[seq]
	delete(s.trustWaiters, seq)
	s.mu.Unlock()
	if ch != nil {
		select {
		case ch <- res:
		default:
		}
	}
}

func (s *ctrlSession) storePendingFinal(seq uint64, p pendingInboundTrust) bool {
	s.mu.Lock()
	if s.pendingFinal == nil {
		s.pendingFinal = map[uint64]pendingInboundTrust{}
	}
	if _, exists := s.pendingFinal[seq]; !exists {
		if len(s.pendingFinal) >= maxPendingTrust {
			s.mu.Unlock()
			return false
		}
		if s.pendingFinalDone == nil {
			s.pendingFinalDone = make(chan struct{})
		}
	}
	s.pendingFinal[seq] = p
	s.mu.Unlock()
	return true
}

func (s *ctrlSession) beginPendingFinal(seq uint64) (pendingInboundTrust, bool) {
	s.mu.Lock()
	p, ok := s.pendingFinal[seq]
	if ok {
		delete(s.pendingFinal, seq)
		s.pendingFinalBusy++
	}
	s.mu.Unlock()
	return p, ok
}

func (s *ctrlSession) finishPendingFinal() {
	s.mu.Lock()
	if s.pendingFinalBusy > 0 {
		s.pendingFinalBusy--
	}
	if len(s.pendingFinal) == 0 && s.pendingFinalBusy == 0 && s.pendingFinalDone != nil {
		close(s.pendingFinalDone)
		s.pendingFinalDone = nil
	}
	s.mu.Unlock()
}

func (s *ctrlSession) cancelPendingFinal(seq uint64) {
	s.mu.Lock()
	delete(s.pendingFinal, seq)
	if len(s.pendingFinal) == 0 && s.pendingFinalBusy == 0 && s.pendingFinalDone != nil {
		close(s.pendingFinalDone)
		s.pendingFinalDone = nil
	}
	s.mu.Unlock()
}

func (s *ctrlSession) pendingTrustDone() <-chan struct{} {
	s.mu.Lock()
	ch := s.pendingFinalDone
	s.mu.Unlock()
	return ch
}

func (s *ctrlSession) registerAccessWaiter(seq uint64) chan struct{} {
	ch := make(chan struct{}, 1)
	s.mu.Lock()
	if s.accessWait == nil {
		s.accessWait = map[uint64]chan struct{}{}
	}
	s.accessWait[seq] = ch
	s.mu.Unlock()
	return ch
}

func (s *ctrlSession) unregisterAccessWaiter(seq uint64) {
	s.mu.Lock()
	delete(s.accessWait, seq)
	s.mu.Unlock()
}

func (s *ctrlSession) deliverAccessResp(seq uint64) {
	s.mu.Lock()
	ch := s.accessWait[seq]
	delete(s.accessWait, seq)
	s.mu.Unlock()
	if ch != nil {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

func (s *ctrlSession) close() {
	s.closeOnce.Do(func() {
		close(s.closed)
		if s.conn != nil {
			_ = s.conn.Close()
		}
		if s.host != nil {
			s.host.shutSessionStateConns(s.remote, s)
		}
	})
}

// New starts an IVNP-backed Mako host. It runs until Close.
func New(ctx context.Context, cfg Config) (*Host, error) {
	log := cfg.Log
	if log == nil {
		log = slog.Default()
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ident, err := loadOrCreateIdentity(cfg.Dir)
	if err != nil {
		return nil, err
	}
	defer ident.ReleaseSensitive()

	localID, err := ParsePeerID(ident.B32())
	if err != nil {
		return nil, err
	}
	hostCtx, hostCancel := context.WithCancel(context.Background())

	allowLoopback := cfg.LANOnly || len(cfg.customNetworks) > 0 || isLoopbackHost(cfg.Host)
	h := &Host{
		cfg:               cfg,
		id:                localID,
		log:               log,
		allowLoopback:     allowLoopback,
		admittedLANIPs:    map[netip.Addr]struct{}{},
		ctrlPeers:         map[PeerID]*ctrlSession{},
		ctrlChanged:       make(chan struct{}),
		ctrlDialing:       map[PeerID]*ctrlDialAttempt{},
		hintProbing:       map[PeerID]*hintProbeFlight{},
		peerHints:         map[PeerID]string{},
		inbound:           map[PeerID]map[*Stream]struct{}{},
		stateConns:        map[PeerID]map[net.Conn]stateConnEntry{},
		stateSem:          make(chan struct{}, maxGlobalStateStreams),
		untrustedStateSem: make(chan struct{}, maxUntrustedGlobalStateStreams),
		ctx:               hostCtx,
		cancel:            hostCancel,
		done:              make(chan struct{}),
		watchDone:         make(chan struct{}),
		trust: newTrust(
			NewKeys(cfg.Dir),
			NewSSHKeys(cfg.SSHAuthorizedKeys),
			intro{Node: cfg.Node, Name: cfg.Name, OS: runtime.GOOS, Arch: runtime.GOARCH},
			cfg.Owner,
			log,
		),
	}
	h.trust.host = h
	h.trust.changed = cfg.OnPeer
	h.trust.dropped = cfg.OnDrop
	h.trust.evicted = cfg.OnEvict

	var routerCfg ivnp.RouterConfig
	var destOpts []ivnp.DestinationOption
	var cleanupOnErr []func()
	cleanupOnErr = append(cleanupOnErr, hostCancel)
	cleanupAll := func() {
		for _, c := range slices.Backward(cleanupOnErr) {
			c()
		}
	}

	if len(cfg.customNetworks) > 0 {
		routerCfg = ivnp.NewRouterConfig(cfg.customNetworks[0], cfg.customNetworks[1:]...)
		routerCfg.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
		destOpts = append(destOpts, ivnp.WithIdentity(ident), ivnp.WithReadyMode(ivnp.ReadyBlocking))
		destOpts = append(destOpts, cfg.customDestOpts...)
	} else {
		var buildErr error
		routerCfg, destOpts, buildErr = h.buildRouterAndDestConfig(ident, &cleanupOnErr)
		if buildErr != nil {
			cleanupAll()
			return nil, buildErr
		}
	}
	h.networkNames = make([]string, 0, len(routerCfg.Networks))
	for _, nc := range routerCfg.Networks {
		h.networkNames = append(h.networkNames, nc.Name)
	}

	router, err := ivnp.NewRouter(ctx, routerCfg)
	if err != nil {
		cleanupAll()
		return nil, fmt.Errorf("ivnp router: %w", err)
	}
	cleanupOnErr = append(cleanupOnErr, func() { _ = router.Close() })
	h.router = router
	h.routerPtr.Store(router)

	dest, err := router.NewDestination(ctx, ivnp.DefaultDestinationConfig(destOpts...))
	if err != nil {
		cleanupAll()
		return nil, fmt.Errorf("ivnp destination: %w", err)
	}
	cleanupOnErr = append(cleanupOnErr, func() { _ = dest.Close() })
	h.dest = dest

	sshPub, err := destinationSSHKey(dest.Destination())
	if err != nil {
		cleanupAll()
		return nil, err
	}
	h.sshPub = sshPub

	if _, err := h.trust.vouch(h.id); err != nil {
		cleanupAll()
		return nil, fmt.Errorf("vouching with the SSH key: %w", err)
	}

	makoLn, err := dest.ListenStream(ctx, ":"+strconv.Itoa(portMako))
	if err != nil {
		cleanupAll()
		return nil, fmt.Errorf("listen mako stream: %w", err)
	}
	cleanupOnErr = append(cleanupOnErr, func() { _ = makoLn.Close() })
	h.makoLn = makoLn

	ctrlLn, err := dest.ListenStream(ctx, ":"+strconv.Itoa(portControl))
	if err != nil {
		cleanupAll()
		return nil, fmt.Errorf("listen control stream: %w", err)
	}
	cleanupOnErr = append(cleanupOnErr, func() { _ = ctrlLn.Close() })
	h.ctrlLn = ctrlLn

	stateLn, err := dest.ListenStream(ctx, ":"+strconv.Itoa(portState))
	if err != nil {
		cleanupAll()
		return nil, fmt.Errorf("listen state stream: %w", err)
	}
	h.stateLn = stateLn

	h.writeMeshRouterFile()

	if !cfg.Mobile && !cfg.LANOnly && len(cfg.customNetworks) == 0 {
		h.lastNetSnap = networkSnapshotFunc()
		h.lastEgressSnap = defaultRouteEgressFunc()
		h.netSnapInit = true
		h.egressSnapInit = true
		if stopWatch, ok := startOSNetWatcher(hostCtx, log, h.handleOSNetworkChange); ok {
			h.netWatchStop = stopWatch
		}
	}

	h.acceptWG.Add(3)
	go h.acceptMakoLoop()
	go h.acceptControlLoop()
	go h.acceptStateLoop()
	go h.watch()
	return h, nil
}

func (h *Host) buildRouterAndDestConfig(ident *ivnp.Identity, cleanup *[]func()) (ivnp.RouterConfig, []ivnp.DestinationOption, error) {
	cfg := h.cfg

	// Determine bind address for LAN / explicit shared listen.
	bindHost := cfg.Host
	bindPort := cfg.Port
	if cfg.LANOnly {
		if bindHost == "" {
			bindHost = "127.0.0.1"
		}
		bindIP, err := netip.ParseAddr(bindHost)
		if err != nil {
			return ivnp.RouterConfig{}, nil, fmt.Errorf("invalid listen host %q: %w", bindHost, err)
		}
		bindAddr := netip.AddrPortFrom(bindIP.Unmap(), uint16(bindPort))
		probeSrv, err := newProbeServer("127.0.0.1:0", h.localProbePayload)
		if err != nil {
			return ivnp.RouterConfig{}, nil, fmt.Errorf("start probe server: %w", err)
		}
		h.probeSrv = probeSrv
		*cleanup = append(*cleanup, probeSrv.close)

		lanNet := ivnp.NewDirectNetwork(
			lanNetworkName,
			lanNetworkID,
			ivnp.WithVTLS(ivnp.VeilTransportConfig{
				Enabled:        true,
				DisableAutoPin: true,
				FallbackAddr:   probeSrv.addr(),
			}),
			ivnp.WithVQUIC(ivnp.VeilTransportConfig{
				Enabled:        true,
				DisableAutoPin: true,
			}),
			ivnp.WithListen(bindAddr),
			ivnp.WithAdvertise(bindAddr),
			ivnp.WithSharedPort(),
			ivnp.WithDisableReseed(),
			ivnp.WithParticipation(ivnp.ParticipationContributor),
		)
		applyDesktopKeepalives(&lanNet)
		h.lanEnabled = true
		rCfg := ivnp.NewRouterConfig(lanNet)
		if cfg.SocketControl != nil {
			rCfg = rCfg.With(ivnp.WithAllNetworks(ivnp.WithSocketControl(ivnp.SocketControlFunc(cfg.SocketControl))))
		}
		rCfg.Logger = h.ivnpLogger()
		destOpts := []ivnp.DestinationOption{
			ivnp.WithIdentity(ident),
			ivnp.WithReadyMode(ivnp.ReadyAsync),
			ivnp.WithTunnelsOn(lanNetworkName, ivnp.TunnelPoolConfig{
				Inbound:  ivnp.TunnelDirectionConfig{ZeroHop: true, Count: 1, Backup: 1},
				Outbound: ivnp.TunnelDirectionConfig{ZeroHop: true, Count: 1, Backup: 1},
			}),
		}
		return rCfg, destOpts, nil
	}

	lanEnabled := cfg.LAN
	h.lanEnabled = lanEnabled
	overlayPart := mapParticipation(cfg.Participation)
	if cfg.Mobile {
		overlayPart = ivnp.ParticipationClient
	}

	var explicitBind netip.AddrPort
	if cfg.ExplicitListen {
		ip := netip.IPv4Unspecified()
		if cfg.Host != "" {
			parsed, err := netip.ParseAddr(cfg.Host)
			if err != nil {
				return ivnp.RouterConfig{}, nil, fmt.Errorf("p2p.listen host %q: %w", cfg.Host, err)
			}
			ip = parsed.Unmap()
		}
		explicitBind = netip.AddrPortFrom(ip, uint16(cfg.Port))
	}

	var nets []ivnp.NetworkConfig
	var dialLegs []ivnp.DialLeg

	// 1. Local LAN direct network ("lan", netId=109).
	if lanEnabled {
		if cfg.Mobile {
			lanNet := ivnp.NewDirectNetwork(
				lanNetworkName,
				lanNetworkID,
				ivnp.WithDisableReseed(),
				ivnp.WithParticipation(ivnp.ParticipationClient),
				ivnp.WithVTLS(ivnp.VeilTransportConfig{
					Enabled:        true,
					DisableAutoPin: true,
				}),
				ivnp.WithVQUIC(ivnp.VeilTransportConfig{
					Enabled:        true,
					DisableAutoPin: true,
				}),
				ivnp.WithOutboundOnly(),
				ivnp.WithPeerAdmission(h.lanPeerAdmission),
			)
			applyMobileClientCaps(&lanNet)
			nets = append(nets, lanNet)
		} else {
			lanBind := netip.AddrPortFrom(netip.IPv4Unspecified(), 4243)
			if cfg.ExplicitListen {
				lanBind = explicitBind
			} else if cfg.Port > 0 || cfg.Host != "" {
				ip := netip.IPv4Unspecified()
				if cfg.Host != "" {
					parsed, err := netip.ParseAddr(cfg.Host)
					if err != nil {
						return ivnp.RouterConfig{}, nil, fmt.Errorf("p2p.listen host %q: %w", cfg.Host, err)
					}
					ip = parsed.Unmap()
				}
				port := cfg.Port
				if port == 0 {
					port = 4243
				}
				lanBind = netip.AddrPortFrom(ip, uint16(port))
			}

			// Do not attach probeSrv as VTLS FallbackAddr when sharing an
			// internet-facing port with ivnp_net (cfg.ExplicitListen && !h.allowLoopback),
			// otherwise lan's higher FallbackPriority would override ivnp_net REALITY camouflage.
			// An exclusive mesh leaves ivnp_net out, and has no VTLS of its own.
			var probeFallback string
			if !cfg.ExplicitListen || h.allowLoopback || (cfg.Mesh != nil && cfg.Mesh.Exclusive) {
				probeSrv, err := newProbeServer("127.0.0.1:0", h.localProbePayload)
				if err != nil {
					return ivnp.RouterConfig{}, nil, fmt.Errorf("start local probe server: %w", err)
				}
				h.probeSrv = probeSrv
				*cleanup = append(*cleanup, probeSrv.close)
				probeFallback = probeSrv.addr()
			}

			lanOpts := []ivnp.NetworkOption{
				ivnp.WithVTLS(ivnp.VeilTransportConfig{
					Enabled:        true,
					DisableAutoPin: true,
					FallbackAddr:   probeFallback,
				}),
				ivnp.WithVQUIC(ivnp.VeilTransportConfig{
					Enabled:        true,
					DisableAutoPin: true,
				}),
				ivnp.WithListen(lanBind),
				ivnp.WithDisableReseed(),
				ivnp.WithParticipation(ivnp.ParticipationContributor),
			}
			if !cfg.ExplicitListen {
				lanOpts = append(lanOpts, ivnp.WithSharedPort())
			}
			if !h.allowLoopback {
				lanOpts = append(lanOpts, ivnp.WithPeerAdmission(h.lanPeerAdmission))
			}
			lanNet := ivnp.NewDirectNetwork(lanNetworkName, lanNetworkID, lanOpts...)
			applyDesktopKeepalives(&lanNet)
			primary, ts := applyLANAdvertisedAddrs(&lanNet, lanBind)
			if lanBind.IsValid() && lanBind.Addr().Is4() && lanBind.Addr().IsUnspecified() {
				h.lanDynamic = true
				h.lanLastPrimary = primary
				h.lanLastTailscale = ts
			}
			nets = append(nets, lanNet)
		}
		dialLegs = append(dialLegs, ivnp.DialLeg{Network: lanNetworkName, After: 0})
	} else if !cfg.Mobile && !cfg.ExplicitListen && !cfg.RelayedOnly {
		// LAN transport disabled & p2p.listen unset: keep lightweight {b32} probe on :4243.
		probeBind := net.JoinHostPort(cfg.Host, "4243")
		if srv, err := newProbeServer(probeBind, h.localProbePayload); err != nil {
			h.log.Warn("local b32 probe could not bind :4243; continuing without LAN probe", "err", err)
		} else {
			h.standaloneProbe = srv
			*cleanup = append(*cleanup, srv.close)
		}
	}

	// overlayListen places an internet overlay's listeners: on the
	// explicit p2p.listen address shared by every network, or on one
	// ephemeral port shared by the overlays.
	overlayListen := func() []ivnp.NetworkOption {
		if cfg.ExplicitListen {
			return []ivnp.NetworkOption{ivnp.WithListen(explicitBind)}
		}
		return []ivnp.NetworkOption{
			ivnp.WithListen(netip.AddrPortFrom(netip.IPv4Unspecified(), 0)),
			ivnp.WithPortGroup("overlay"),
		}
	}

	// 2. Optional self-hosted dedicated mesh (p2p.mesh).
	mesh := cfg.Mesh
	if mesh != nil {
		meshNet, err := h.meshNetwork(mesh, overlayListen(), explicitBind)
		if err != nil {
			return ivnp.RouterConfig{}, nil, err
		}
		nets = append(nets, meshNet)
		dialLegs = append(dialLegs, ivnp.DialLeg{Network: mesh.network(), After: 0})
	}
	if mesh != nil && mesh.Exclusive {
		return h.finishRouterAndDestConfig(ident, nets, dialLegs, lanEnabled, false)
	}

	// 3. Official IVNP overlay ("ivnp_net", netId=105).
	ivnpOpts := []ivnp.NetworkOption{
		ivnp.WithParticipation(overlayPart),
	}
	if overlayPart == ivnp.ParticipationLight {
		ivnpOpts = append(ivnpOpts, ivnp.WithTransitLimits(ivnp.TransitLimits{
			MaxTunnels:         lightMaxTransitTunnels,
			MaxBandwidthBytesS: lightMaxTransitBandwidthBytesS,
		}))
	}
	if cfg.Mobile {
		ivnpOpts = append(ivnpOpts,
			ivnp.WithNetworkProfile(ivnp.NetworkProfileClient),
			ivnp.WithOutboundOnly(),
		)
	} else {
		ivnpOpts = append(ivnpOpts, overlayListen()...)
		if !cfg.NoNAT {
			ivnpOpts = append(ivnpOpts, ivnp.WithAutoNAT())
		}
	}
	ivnpNet := ivnp.IVNPNetwork(ivnpOpts...)
	if cfg.Mobile {
		applyMobileClientCaps(&ivnpNet)
	} else {
		applyDesktopKeepalives(&ivnpNet)
		if overlayPart == ivnp.ParticipationLight || overlayPart == ivnp.ParticipationOnDemand {
			capSessions(&ivnpNet, lightMaxSessions)
		}
	}
	nets = append(nets, ivnpNet)
	dialLegs = append(dialLegs, ivnp.DialLeg{Network: ivnp.NetworkNameIVNP, After: 0})

	// 4. Optional public I2P fallback ("i2p", netId=2).
	// Public I2P is strictly fallback-only and never contributes transit or floodfill.
	if cfg.I2PFallback {
		i2pPart := ivnp.ParticipationOnDemand
		if cfg.Mobile {
			i2pPart = ivnp.ParticipationClient
		}
		i2pOpts := []ivnp.NetworkOption{
			ivnp.WithParticipation(i2pPart),
		}
		if cfg.Mobile {
			i2pOpts = append(i2pOpts,
				ivnp.WithOutboundOnly(),
				ivnp.WithExploratoryPool(ivnp.TunnelPoolConfig{
					Inbound:     ivnp.TunnelDirectionConfig{Hops: 2, Count: 1},
					Outbound:    ivnp.TunnelDirectionConfig{Hops: 2, Count: 1},
					RenewBefore: 180 * time.Second,
				}),
				ivnp.WithNetDBConfig(ivnp.NetDBConfig{MinRouters: 16}),
			)
		} else {
			i2pOpts = append(i2pOpts, overlayListen()...)
			if !cfg.NoNAT {
				i2pOpts = append(i2pOpts, ivnp.WithAutoNAT())
			}
		}
		i2pNet := ivnp.I2PNetwork(i2pOpts...)
		if cfg.Mobile {
			applyMobileClientCaps(&i2pNet)
		} else {
			applyDesktopKeepalives(&i2pNet)
			capSessions(&i2pNet, lightMaxSessions)
		}
		nets = append(nets, i2pNet)
		dialLegs = append(dialLegs, ivnp.DialLeg{Network: ivnp.NetworkNamePublicI2P, After: 1500 * time.Millisecond})
	}

	return h.finishRouterAndDestConfig(ident, nets, dialLegs, lanEnabled, true)
}

// finishRouterAndDestConfig assembles the router and destination options
// for the networks built: tunnel pools per network, the dial schedule, and
// the roaming domain. public is whether ivnp_net (and i2p, if on) are among
// them.
func (h *Host) finishRouterAndDestConfig(ident *ivnp.Identity, nets []ivnp.NetworkConfig, dialLegs []ivnp.DialLeg, lanEnabled, public bool) (ivnp.RouterConfig, []ivnp.DestinationOption, error) {
	cfg := h.cfg
	rCfg := ivnp.NewRouterConfig(nets[0], nets[1:]...)
	if cfg.SocketControl != nil {
		rCfg = rCfg.With(ivnp.WithAllNetworks(ivnp.WithSocketControl(ivnp.SocketControlFunc(cfg.SocketControl))))
	}
	rCfg.Logger = h.ivnpLogger()
	if cfg.ExplicitListen && !cfg.Mobile {
		rCfg.SharedPorts = true
	}
	if cfg.Dir != "" {
		ivnpDir := filepath.Join(cfg.Dir, "ivnp")
		tmpDir := filepath.Join(ivnpDir, ".tmp")
		if err := os.MkdirAll(tmpDir, 0o700); err != nil {
			return ivnp.RouterConfig{}, nil, fmt.Errorf("prepare ivnp persistence dir: %w", err)
		}
		rCfg.Persistence = &ivnp.PersistenceConfig{
			Directory: ivnpDir,
			TempDir:   tmpDir,
			LockMode:  ivnp.PersistenceExclusive,
		}
	}

	destOpts := []ivnp.DestinationOption{
		ivnp.WithIdentity(ident),
		ivnp.WithReadyMode(ivnp.ReadyAsync),
		ivnp.WithDialSchedule(ivnp.DialAdvanceFastFail, dialLegs...),
	}
	if lanEnabled {
		destOpts = append(destOpts, ivnp.WithTunnelsOn(lanNetworkName, ivnp.TunnelPoolConfig{
			Inbound:  ivnp.TunnelDirectionConfig{ZeroHop: true, Count: 1, Backup: 2},
			Outbound: ivnp.TunnelDirectionConfig{ZeroHop: true, Count: 1, Backup: 2},
		}))
	}
	// The dedicated mesh's tunnels are shaped as ivnp_net's: 1-hop inbound
	// through a floodfill for NAT traversal and direct-first outbound, or
	// 1-hop both ways when relayed_only.
	if cfg.Mesh != nil {
		destOpts = append(destOpts, h.overlayTunnels(cfg.Mesh.network())...)
	}
	if public {
		destOpts = append(destOpts, h.overlayTunnels(ivnp.NetworkNameIVNP)...)
		if cfg.I2PFallback {
			inCnt, outCnt := 2, 2
			if cfg.Mobile {
				inCnt, outCnt = 1, 1
			}
			destOpts = append(destOpts, ivnp.WithTunnelsOn(ivnp.NetworkNamePublicI2P, ivnp.TunnelPoolConfig{
				Inbound:  ivnp.TunnelDirectionConfig{Count: inCnt, Backup: 1},
				Outbound: ivnp.TunnelDirectionConfig{Count: outCnt, Backup: 1},
			}))
		}
	}
	if roam := roamingNetworks(lanEnabled, cfg.RelayedOnly, cfg.Mesh, public); len(roam) >= 2 {
		var policy ivnp.RoutePolicy
		if cfg.Mobile {
			policy = ivnp.PreferNetworkOrderRoutePolicy(25 * time.Millisecond)
		} else {
			policy = ivnp.BalancedRoutePolicy(ivnp.DefaultBalancedRoutePolicyConfig())
		}
		destOpts = append(destOpts, ivnp.WithMigrationDomain(ivnp.MigrationDomain{
			Name:     migrationDomainName,
			Networks: roam,
			Policy:   policy,
		}))
	}
	return rCfg, destOpts, nil
}

// roamingNetworks are the networks live streams roam across, in order of
// preference: lan, the dedicated mesh, and ivnp_net. relayed_only keeps
// every stream on the network it opened on, so that no path reveals more
// of a node than the one it chose.
func roamingNetworks(lanEnabled, relayedOnly bool, mesh *MeshConfig, public bool) []string {
	if relayedOnly {
		return nil
	}
	var roam []string
	if lanEnabled {
		roam = append(roam, lanNetworkName)
	}
	if mesh != nil {
		roam = append(roam, mesh.network())
	}
	if public {
		roam = append(roam, ivnp.NetworkNameIVNP)
	}
	return roam
}

// overlayTunnels are the tunnel pools of an overlay network (ivnp_net or
// the dedicated mesh): 1-hop inbound and 0-hop direct-first outbound by
// default, outbound-direct on mobile, and 1-hop both ways when
// relayed_only.
func (h *Host) overlayTunnels(network string) []ivnp.DestinationOption {
	cfg := h.cfg
	inCnt, outCnt := 2, 1
	if cfg.RelayedOnly {
		outCnt = 2
	}
	if cfg.Mobile {
		inCnt, outCnt = 1, 1
	}
	pool := ivnp.WithTunnelsOn(network, ivnp.TunnelPoolConfig{
		Inbound:  ivnp.TunnelDirectionConfig{Count: inCnt, Backup: 2},
		Outbound: ivnp.TunnelDirectionConfig{Count: outCnt, Backup: 2},
	})
	switch {
	case cfg.RelayedOnly:
		return []ivnp.DestinationOption{ivnp.WithHopsOn(network, 1, 1), pool}
	case cfg.Mobile:
		return []ivnp.DestinationOption{ivnp.WithHopsOn(network, 1, 0), ivnp.WithDirectOutboundOn(network), pool}
	default:
		return []ivnp.DestinationOption{ivnp.WithHopsOn(network, 1, 0), ivnp.WithDirectFirstOn(network), pool}
	}
}

// discardLogger quiets logging in tests that don't inspect router logs.
func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func ivnpLogLevel() slog.Level {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("MAKO_IVNP_LOG"))) {
	case "debug":
		return slog.LevelDebug
	case "info":
		return slog.LevelInfo
	case "warn", "warning":
		return slog.LevelWarn
	default:
		return slog.LevelError
	}
}

type minLevelHandler struct {
	min slog.Level
	h   slog.Handler
}

func (m minLevelHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return level >= m.min && m.h.Enabled(ctx, level)
}

func (m minLevelHandler) Handle(ctx context.Context, r slog.Record) error {
	if r.Level < m.min {
		return nil
	}
	return m.h.Handle(ctx, r)
}

func (m minLevelHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return minLevelHandler{min: m.min, h: m.h.WithAttrs(attrs)}
}

func (m minLevelHandler) WithGroup(name string) slog.Handler {
	return minLevelHandler{min: m.min, h: m.h.WithGroup(name)}
}

func (h *Host) logger() *slog.Logger {
	if h != nil && h.log != nil {
		return h.log
	}
	return discardLogger()
}

func (h *Host) ivnpLogger() *slog.Logger {
	base := h.log
	if base == nil {
		base = slog.Default()
	}
	return slog.New(minLevelHandler{
		min: ivnpLogLevel(),
		h:   base.Handler(),
	}).With("component", "ivnp")
}

func connectionPathName(p ivnp.ConnectionPath) string {
	switch p {
	case ivnp.ConnectionPathDirect:
		return "direct"
	case ivnp.ConnectionPathRelayed:
		return "relayed"
	default:
		return "unknown"
	}
}

func networkChangeKindName(kind NetworkChangeKind) string {
	switch kind {
	case NetworkChangeTopology:
		return "topology"
	case NetworkChangeDown:
		return "down"
	case NetworkChangeUp:
		return "up"
	default:
		return fmt.Sprintf("unknown(%d)", kind)
	}
}

func mapParticipation(mode string) ivnp.Participation {
	norm, _ := config.NormalizeParticipation(mode)
	switch norm {
	case config.ParticipationOff:
		return ivnp.ParticipationOnDemand
	case config.ParticipationWarm:
		return ivnp.ParticipationWarm
	case config.ParticipationContributor:
		return ivnp.ParticipationContributor
	default:
		return ivnp.ParticipationLight
	}
}

func applyDesktopKeepalives(netCfg *ivnp.NetworkConfig) {
	if netCfg.NTCP2.Enabled && netCfg.NTCP2.Keepalive == 0 {
		netCfg.NTCP2.Keepalive = 45 * time.Second
	}
	if netCfg.VTLS.Enabled && netCfg.VTLS.Keepalive == 0 {
		netCfg.VTLS.Keepalive = 45 * time.Second
	}
	if netCfg.SSU2.Enabled && netCfg.SSU2.Keepalive == 0 {
		netCfg.SSU2.Keepalive = 22 * time.Second
	}
	if netCfg.VQUIC.Enabled && netCfg.VQUIC.Keepalive == 0 {
		netCfg.VQUIC.Keepalive = 22 * time.Second
	}
}

// capSessions caps the sessions of each transport netCfg enables at
// most, where it would keep more.
func capSessions(netCfg *ivnp.NetworkConfig, most int) {
	for _, tc := range []*ivnp.TransportConfig{&netCfg.NTCP2, &netCfg.SSU2, &netCfg.VTLS.TransportConfig, &netCfg.VQUIC.TransportConfig} {
		if tc.Enabled && (tc.MaxSessions <= 0 || tc.MaxSessions > most) {
			tc.MaxSessions = most
		}
	}
}

func applyMobileClientCaps(netCfg *ivnp.NetworkConfig) {
	const mobileMaxSessions = 16
	if netCfg.NTCP2.Enabled {
		netCfg.NTCP2.OutboundOnly = true
		netCfg.NTCP2.MaxSessions = mobileMaxSessions
		netCfg.NTCP2.Keepalive = 45 * time.Second
	}
	if netCfg.VTLS.Enabled {
		netCfg.VTLS.OutboundOnly = true
		netCfg.VTLS.MaxSessions = mobileMaxSessions
		netCfg.VTLS.Keepalive = 45 * time.Second
	}
	if netCfg.SSU2.Enabled {
		netCfg.SSU2.OutboundOnly = true
		netCfg.SSU2.MaxSessions = mobileMaxSessions
		netCfg.SSU2.Keepalive = 22 * time.Second
	}
	if netCfg.VQUIC.Enabled {
		netCfg.VQUIC.OutboundOnly = true
		netCfg.VQUIC.MaxSessions = mobileMaxSessions
		netCfg.VQUIC.Keepalive = 22 * time.Second
	}
}

// applyLANAdvertisedAddrs pins up to 2 filtered local interface IPv4 addresses
// on the "lan" network: primary LAN IP on NTCP2 + VQUIC, and Tailscale
// 100.64.0.0/10 IP (falling back to primary LAN IP) on VTLS + SSU2.
func applyLANAdvertisedAddrs(lanNet *ivnp.NetworkConfig, bind netip.AddrPort) (primaryLAN, tailscaleIP netip.Addr) {
	if bind.IsValid() && !bind.Addr().IsUnspecified() {
		lanNet.NTCP2.Advertised = bind
		lanNet.SSU2.Advertised = bind
		lanNet.VTLS.Advertised = bind
		lanNet.VQUIC.Advertised = bind
		return bind.Addr(), netip.Addr{}
	}
	if bind.IsValid() && bind.Addr().Is6() {
		// Do not assign IPv4 addresses onto an IPv6 wildcard bind.
		return netip.Addr{}, netip.Addr{}
	}
	primaryLAN, tailscaleIP = selectLANAddrsFunc()
	if !primaryLAN.IsValid() && !tailscaleIP.IsValid() {
		return netip.Addr{}, netip.Addr{}
	}
	lanIP, tsIP := primaryLAN, tailscaleIP
	if !lanIP.IsValid() {
		lanIP = tsIP
	}
	if !tsIP.IsValid() {
		tsIP = lanIP
	}
	port := bind.Port()
	lanNet.NTCP2.Advertised = netip.AddrPortFrom(lanIP, port)
	lanNet.VQUIC.Advertised = netip.AddrPortFrom(lanIP, port)
	lanNet.VTLS.Advertised = netip.AddrPortFrom(tsIP, port)
	lanNet.SSU2.Advertised = netip.AddrPortFrom(tsIP, port)
	return primaryLAN, tailscaleIP
}

type lanIface struct {
	Name  string
	Flags net.Flags
	Addrs []netip.Addr
}

// selectLANAddrs scans active host interfaces and selects at most one RFC1918
// LAN IPv4 address and one Tailscale CGNAT (100.64.0.0/10) IPv4 address,
// filtering out loopback, link-local, and virtual container/VM bridges.
func selectLANAddrs() (primaryLAN, tailscaleIP netip.Addr) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return netip.Addr{}, netip.Addr{}
	}
	egress4, _ := defaultRouteEgressAddrs()
	list := make([]lanIface, 0, len(ifaces))
	for _, iface := range ifaces {
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		var ips []netip.Addr
		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			if ip, ok := netip.AddrFromSlice(ipNet.IP); ok {
				ips = append(ips, ip.Unmap())
			}
		}
		list = append(list, lanIface{
			Name:  iface.Name,
			Flags: iface.Flags,
			Addrs: ips,
		})
	}
	return pickLANAddrs(list, egress4)
}

// pickLANAddrs selects at most one RFC1918 LAN IPv4 address (preferring egress4
// when it belongs to an active non-virtual interface) and one Tailscale CGNAT
// IPv4 address.
func pickLANAddrs(ifaces []lanIface, egress4 netip.Addr) (primaryLAN, tailscaleIP netip.Addr) {
	if egress4.IsValid() {
		egress4 = egress4.Unmap()
	}
	matchedEgress := false
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		virtual := IsVirtualInterface(iface.Name)
		for _, ip := range iface.Addrs {
			if !ip.IsValid() {
				continue
			}
			ip = ip.Unmap()
			if !ip.Is4() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast() {
				continue
			}
			if isCGNAT(ip) {
				if !tailscaleIP.IsValid() {
					tailscaleIP = ip
				}
				continue
			}
			if virtual || iface.Flags&net.FlagPointToPoint != 0 {
				continue
			}
			if ip.IsPrivate() {
				if egress4.IsValid() && ip == egress4 {
					primaryLAN = ip
					matchedEgress = true
				} else if !matchedEgress && !primaryLAN.IsValid() {
					primaryLAN = ip
				}
			}
		}
	}
	return primaryLAN, tailscaleIP
}

func isContainerOrVMInterface(name string) bool {
	return isContainerOrVMInterfaceForOS(name, runtime.GOOS)
}

func isContainerOrVMInterfaceForOS(name, goos string) bool {
	lower := strings.ToLower(name)
	if goos == "darwin" && strings.HasPrefix(lower, "bridge") && lower != "bridge0" {
		return true
	}
	for _, prefix := range []string{
		"lo", "docker", "br-", "veth", "vmnet", "vmenet", "vboxnet", "virbr", "bridge100",
		"pktap", "awdl", "llw", "anpi", "ap",
		"vethernet", "virtualbox", "vmware", "hyper-v", "wsl",
		"cni", "flannel", "podman", "lxc", "kube",
	} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

// IsVirtualInterface reports whether name identifies a container, VM,
// loopback, or VPN tunnel interface that should be excluded from LAN and mDNS
// binding.
func IsVirtualInterface(name string) bool {
	if isContainerOrVMInterface(name) {
		return true
	}
	lower := strings.ToLower(name)
	for _, prefix := range []string{"utun", "tun", "tap", "wg", "zt", "tailscale"} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	return false
}

// networkSnapshot returns a deterministic fingerprint of active non-loopback,
// non-container/VM interfaces (never excluding the interface owning egress4)
// and their IPv4 addresses and IPv6 /64 prefixes.
// Masking IPv6 addresses to /64 ignores RFC 4941 / SLAAC privacy IID rotations
// while still catching Wi-Fi/Ethernet/VPN transitions and prefix renumbering.
func networkSnapshot() string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	egress4, egress6 := defaultRouteEgressAddrs()
	var entries []string
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		var ips []string
		ownsEgress4 := false
		for _, a := range addrs {
			ipNet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip, ok := netip.AddrFromSlice(ipNet.IP)
			if !ok {
				continue
			}
			ip = ip.Unmap()
			if ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast() {
				continue
			}
			if ip.Is4() {
				if egress4.IsValid() && ip == egress4 {
					ownsEgress4 = true
				}
				ips = append(ips, "4:"+ip.String())
			} else if ip.Is6() {
				prefix := netip.PrefixFrom(ip, 64).Masked()
				ips = append(ips, "6:"+prefix.String())
			}
		}
		if isContainerOrVMInterface(iface.Name) && !ownsEgress4 {
			continue
		}
		if len(ips) == 0 {
			continue
		}
		slices.Sort(ips)
		ips = slices.Compact(ips)
		entries = append(entries, iface.Name+"="+strings.Join(ips, ","))
	}
	slices.Sort(entries)
	if len(entries) == 0 {
		return ""
	}
	if egress := formatDefaultRouteEgress(egress4, egress6); egress != "" {
		entries = append(entries, egress)
	}
	return strings.Join(entries, ";")
}

// defaultRouteEgressAddrs queries the OS routing table via zero-packet UDP
// connect() calls to documentation addresses to learn the default-route IPv4
// address and IPv6 /64 prefix.
func defaultRouteEgressAddrs() (egress4 netip.Addr, egress6 netip.Prefix) {
	if c, err := net.Dial("udp4", "192.0.2.1:80"); err == nil {
		if ua, ok := c.LocalAddr().(*net.UDPAddr); ok {
			if ip, ok := netip.AddrFromSlice(ua.IP); ok {
				ip = ip.Unmap()
				if ip.Is4() && !ip.IsLoopback() && !ip.IsUnspecified() {
					egress4 = ip
				}
			}
		}
		_ = c.Close()
	}
	if c, err := net.Dial("udp6", "[2001:db8::1]:80"); err == nil {
		if ua, ok := c.LocalAddr().(*net.UDPAddr); ok {
			if ip, ok := netip.AddrFromSlice(ua.IP); ok && ip.Is6() && !ip.IsLoopback() && !ip.IsLinkLocalUnicast() && !ip.IsUnspecified() {
				egress6 = netip.PrefixFrom(ip, 64).Masked()
			}
		}
		_ = c.Close()
	}
	return egress4, egress6
}

func formatDefaultRouteEgress(egress4 netip.Addr, egress6 netip.Prefix) string {
	var parts []string
	if egress4.IsValid() {
		parts = append(parts, "egress4="+egress4.String())
	}
	if egress6.IsValid() {
		parts = append(parts, "egress6="+egress6.String())
	}
	return strings.Join(parts, ";")
}

// defaultRouteEgressSnapshot queries the OS routing table via zero-packet UDP
// connect() calls to documentation addresses so default-gateway or route-metric
// switches between active NICs (with unchanged interface IPs) update the snapshot.
func defaultRouteEgressSnapshot() string {
	egress4, egress6 := defaultRouteEgressAddrs()
	return formatDefaultRouteEgress(egress4, egress6)
}

func isLoopbackHost(host string) bool {
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.Unmap().IsLoopback()
}

func (h *Host) allowAdmittedLANIP(ip netip.Addr) {
	if !ip.IsValid() {
		return
	}
	ip = ip.Unmap()
	if ip.IsPrivate() || isCGNAT(ip) || ip.IsLoopback() {
		return
	}
	h.admittedLANMu.Lock()
	if h.admittedLANIPs == nil {
		h.admittedLANIPs = map[netip.Addr]struct{}{}
	}
	h.admittedLANIPs[ip] = struct{}{}
	h.admittedLANMu.Unlock()
}

func (h *Host) isAdmittedLANIP(ip netip.Addr) bool {
	h.admittedLANMu.RLock()
	_, ok := h.admittedLANIPs[ip]
	h.admittedLANMu.RUnlock()
	return ok
}

// IVNP invokes admission both for sockets and synchronously during RouterInfo
// import. Only the latter has no socket address. Bind that approval to the exact
// signed record validated against the probe, never to the peer in general.
type lanImportKey struct{}

func (h *Host) lanPeerAdmission(ctx context.Context, peer ivnp.PeerAdmission) error {
	if h.allowLoopback {
		return nil
	}
	if peer.RemoteAddr == nil {
		raw, _ := ctx.Value(lanImportKey{}).([]byte)
		if !peer.Inbound && len(raw) > 0 && bytes.Equal(raw, peer.RouterInfo.Bytes()) {
			return nil
		}
		return fmt.Errorf("%w: invalid LAN peer address", ivnp.ErrPeerDenied)
	}
	var ip netip.Addr
	switch addr := peer.RemoteAddr.(type) {
	case *net.TCPAddr:
		if a, ok := netip.AddrFromSlice(addr.IP); ok {
			ip = a.Unmap()
		}
	case *net.UDPAddr:
		if a, ok := netip.AddrFromSlice(addr.IP); ok {
			ip = a.Unmap()
		}
	default:
		if ap, err := netip.ParseAddrPort(peer.RemoteAddr.String()); err == nil {
			ip = ap.Addr().Unmap()
		}
	}
	if !ip.IsValid() {
		return fmt.Errorf("%w: invalid LAN peer address", ivnp.ErrPeerDenied)
	}
	if !isBasePermittedIP(ip, h.allowLoopback) {
		return fmt.Errorf("%w: LAN peer address %s denied", ivnp.ErrPeerDenied, ip)
	}
	if ip.IsPrivate() || isCGNAT(ip) || h.isAdmittedLANIP(ip) {
		return nil
	}
	return fmt.Errorf("%w: non-local LAN peer address %s denied", ivnp.ErrPeerDenied, ip)
}

func (h *Host) localProbePayload() (string, []byte) {
	router := h.routerPtr.Load()
	if router == nil || h.id == "" {
		return "", nil
	}
	var ri []byte
	if h.lanEnabled {
		ri, _ = router.ExportLocalRouterInfo(lanNetworkName)
	}
	return h.id.String(), ri
}

// ImportLANRouterInfo validates raw against SSRF/NetDB-poisoning rules and
// imports it into the local "lan" IVNP network context.
func (h *Host) ImportLANRouterInfo(ctx context.Context, raw []byte, probedAddr string) error {
	return h.ImportLANRouterInfoFrom(ctx, raw, probedAddr, netip.Addr{})
}

// ImportLANRouterInfoFrom validates raw using the verified socket IP observed
// during probing (when available) and imports it into the local "lan" context.
func (h *Host) ImportLANRouterInfoFrom(ctx context.Context, raw []byte, probedAddr string, probedIP netip.Addr) error {
	router := h.routerPtr.Load()
	if h == nil || router == nil || !h.lanEnabled || len(raw) == 0 {
		return nil
	}
	if err := validateProbedRouterInfo(raw, probedAddr, probedIP, h.allowLoopback); err != nil {
		return err
	}
	ctx = context.WithValue(ctx, lanImportKey{}, raw)
	if _, err := router.ImportRouterInfo(ctx, lanNetworkName, raw); err != nil {
		return err
	}
	if probedIP.IsValid() {
		h.allowAdmittedLANIP(probedIP)
	} else if probedAddr != "" {
		if host, _, err := net.SplitHostPort(probedAddr); err == nil {
			if ip, err := netip.ParseAddr(host); err == nil {
				h.allowAdmittedLANIP(ip)
			}
		}
	}
	return nil
}

// NotifyNetworkChange forwards an OS-level network transition event to the
// embedded IVNP router, filtering unknown network handles and expanding empty
// NetworkChangeDown targets to all configured host networks.
func (h *Host) NotifyNetworkChange(ctx context.Context, change NetworkChange) error {
	if h == nil {
		return nil
	}
	router := h.routerPtr.Load()
	if router == nil {
		return nil
	}
	if ctx == nil {
		ctx = h.hostCtx()
	}
	var kind ivnp.NetworkChangeKind
	switch change.Kind {
	case NetworkChangeTopology:
		kind = ivnp.NetworkChangeTopology
	case NetworkChangeDown:
		kind = ivnp.NetworkChangeDown
	case NetworkChangeUp:
		kind = ivnp.NetworkChangeUp
	default:
		return fmt.Errorf("p2p: unknown network change kind %d", change.Kind)
	}
	var targets []string
	if len(change.Networks) > 0 {
		seen := make(map[string]struct{}, len(change.Networks))
		for _, raw := range change.Networks {
			name := strings.TrimSpace(raw)
			if name == "" {
				continue
			}
			if _, dup := seen[name]; dup {
				continue
			}
			if !slices.Contains(h.networkNames, name) {
				continue
			}
			seen[name] = struct{}{}
			targets = append(targets, name)
		}
		if len(targets) == 0 {
			return nil
		}
	} else if kind == ivnp.NetworkChangeDown {
		if len(h.networkNames) == 0 {
			return nil
		}
		targets = append([]string(nil), h.networkNames...)
	}
	err := router.NotifyNetworkChange(ctx, ivnp.NetworkChangeEvent{
		Kind:             kind,
		Networks:         targets,
		ResetConnections: change.ResetConnections,
	})
	if err != nil {
		h.logger().Warn("p2p network change failed",
			"kind", networkChangeKindName(change.Kind),
			"networks", targets,
			"reset", change.ResetConnections,
			"wake", false,
			"err", err,
		)
	} else {
		h.logger().Info("p2p network change",
			"kind", networkChangeKindName(change.Kind),
			"networks", targets,
			"reset", change.ResetConnections,
			"wake", false,
		)
	}
	return err
}

func (h *Host) dispatchNetworkChange(ctx context.Context, change NetworkChange) error {
	if h.notifyNetChangeFunc != nil {
		return h.notifyNetChangeFunc(ctx, change)
	}
	return h.NotifyNetworkChange(ctx, change)
}

func (h *Host) handleOSNetworkChange() {
	if h.isClosed() || h.hostCtx().Err() != nil {
		return
	}
	h.refreshLANAddrs(true)
}

// NonLANNetworkNames returns the configured overlay handles, including private meshes.
// An empty result must not be passed as a network scope: it would select all networks.
func (h *Host) NonLANNetworkNames() []string {
	var out []string
	for _, name := range h.networkNames {
		if name != lanNetworkName {
			out = append(out, name)
		}
	}
	return out
}

// topologyTargets limits a snapshot-only change to overlays. Tailscale and
// local Wi-Fi share the LAN controller, so keep its live sessions when only
// Tailscale changed and the primary LAN address is still available.
func (h *Host) topologyTargets(primary netip.Addr, lanChanged, snapshotChanged bool) []string {
	var targets []string
	if snapshotChanged {
		targets = h.NonLANNetworkNames()
	}
	if lanChanged && (!primary.IsValid() || primary != h.lanLastPrimary) {
		targets = append(targets, lanNetworkName)
	}
	return targets
}

func (h *Host) refreshLANAddrs(fromOSWatcher bool) {
	if h.isClosed() || h.hostCtx().Err() != nil {
		return
	}
	router := h.routerPtr.Load()
	if router == nil {
		return
	}

	var (
		notifyLAN     bool
		notifyNetwork bool
	)

	h.lanRefreshMu.Lock()
	if h.isClosed() || h.hostCtx().Err() != nil {
		h.lanRefreshMu.Unlock()
		return
	}

	var (
		primary, ts netip.Addr
		lanChanged  bool
		hadLAN      bool
		hasLAN      bool
		lanLost     bool
		lanGained   bool
	)
	if h.lanDynamic {
		primary, ts = selectLANAddrsFunc()
		hadLAN = h.lanLastPrimary.IsValid() || h.lanLastTailscale.IsValid()
		hasLAN = primary.IsValid() || ts.IsValid()
		lanChanged = primary != h.lanLastPrimary || ts != h.lanLastTailscale
		lanLost = lanChanged && hadLAN && !hasLAN
		lanGained = lanChanged && !hadLAN && hasLAN
	}

	var (
		snap            string
		egressSnap      string
		snapChanged     bool
		egressChanged   bool
		wentOffline     bool
		recoveredOnline bool
	)
	if fromOSWatcher || h.netSnapInit {
		snap = networkSnapshotFunc()
		egressSnap = defaultRouteEgressFunc()
		if h.netSnapInit {
			prevSnap := h.lastNetSnap
			snapChanged = snap != prevSnap
			wentOffline = prevSnap != "" && snap == ""
			recoveredOnline = prevSnap == "" && snap != ""
			if h.egressSnapInit {
				egressChanged = egressSnap != h.lastEgressSnap
			} else {
				h.lastEgressSnap = egressSnap
				h.egressSnapInit = true
			}
		}
	}

	pendingKey := snap + "|" + egressSnap + "|" + primary.String() + "|" + ts.String()
	isRetry := !lanChanged && len(h.netRetryChanges) > 0 && pendingKey == h.netPendingSnap

	if !isRetry {
		if h.netSnapInit {
			if !lanChanged && !snapChanged && !egressChanged {
				h.netRetryCount = 0
				h.netRetryCallbacksSent = false
				h.netRetryChanges = nil
				h.netPendingSnap = ""
				h.lanRefreshMu.Unlock()
				return
			}
		} else if !lanChanged {
			h.netRetryCount = 0
			h.netRetryCallbacksSent = false
			h.netRetryChanges = nil
			h.netPendingSnap = ""
			h.lanRefreshMu.Unlock()
			return
		}
		// Do not fall through to Topology + mDNS/relink churn on repeated OS path
		// notifications (for example macOS NWPathMonitor updates) while still offline.
		if h.netSnapInit && snap == "" && !wentOffline && !lanLost {
			h.lanRefreshMu.Unlock()
			return
		}
		if pendingKey != h.netPendingSnap {
			h.netPendingSnap = pendingKey
			h.netRetryCount = 0
			h.netRetryCallbacksSent = false
			h.netRetryChanges = nil
		}
	}

	updCtx, cancel := context.WithTimeout(h.hostCtx(), 5*time.Second)

	var changes []NetworkChange
	if isRetry {
		changes = append([]NetworkChange(nil), h.netRetryChanges...)
	} else {
		targets := h.topologyTargets(primary, lanChanged, snapChanged || egressChanged)
		lanUpdateFailed := false
		if h.lanDynamic && lanChanged {
			if hasLAN {
				lanIP, tsIP := primary, ts
				if !lanIP.IsValid() {
					lanIP = tsIP
				}
				if !tsIP.IsValid() {
					tsIP = lanIP
				}
				// Pass port 0 so IVNP preserves each transport's distinct bound TCP/UDP port.
				var lanAddrs []ivnp.TransportAddr
				if listenAddrs, err := router.ListenAddrs(lanNetworkName); err == nil {
					for _, la := range listenAddrs {
						switch la.Transport {
						case ivnp.TransportNTCP2, ivnp.TransportVQUIC:
							lanAddrs = append(lanAddrs, ivnp.TransportAddr{
								Transport: la.Transport,
								Addr:      netip.AddrPortFrom(lanIP, 0),
							})
						case ivnp.TransportVTLS, ivnp.TransportSSU2:
							lanAddrs = append(lanAddrs, ivnp.TransportAddr{
								Transport: la.Transport,
								Addr:      netip.AddrPortFrom(tsIP, 0),
							})
						}
					}
				}
				if len(lanAddrs) > 0 {
					if err := router.UpdateAdvertisedAddrs(updCtx, lanNetworkName, lanAddrs); err != nil {
						h.log.Debug("refresh LAN advertised addresses failed", "err", err)
						lanUpdateFailed = true
					} else {
						// Commit only after UpdateAdvertisedAddrs succeeds so transient
						// failures are retried on the next watcher or periodic scan.
						h.lanLastPrimary, h.lanLastTailscale = primary, ts
					}
				} else {
					lanUpdateFailed = true
				}
			} else {
				h.lanLastPrimary, h.lanLastTailscale = primary, ts
			}
		}

		// If periodic LAN address publishing failed without any underlying OS
		// snapshot transition, keep lanLast* uncommitted for retry on the next tick
		// without tearing down all active overlay connections every 10 seconds.
		if lanUpdateFailed && !fromOSWatcher && !snapChanged && !egressChanged && !wentOffline && !recoveredOnline && !lanLost && !lanGained {
			cancel()
			h.lanRefreshMu.Unlock()
			return
		}

		resetOverlay := wentOffline || recoveredOnline || egressChanged
		switch {
		case wentOffline:
			changes = append(changes, NetworkChange{
				Kind:             NetworkChangeDown,
				ResetConnections: true,
			})
		case recoveredOnline:
			changes = append(changes, NetworkChange{
				Kind:             NetworkChangeUp,
				ResetConnections: true,
			})
			notifyLAN = h.lanEnabled
			notifyNetwork = true
		case lanLost:
			changes = append(changes, NetworkChange{
				Kind:             NetworkChangeDown,
				Networks:         []string{lanNetworkName},
				ResetConnections: true,
			})
			if nonLAN := h.NonLANNetworkNames(); len(nonLAN) > 0 && (snapChanged || egressChanged) {
				changes = append(changes, NetworkChange{
					Kind:             NetworkChangeTopology,
					Networks:         nonLAN,
					ResetConnections: resetOverlay,
				})
				notifyNetwork = true
			}
		case lanGained:
			changes = append(changes, NetworkChange{
				Kind:             NetworkChangeUp,
				Networks:         []string{lanNetworkName},
				ResetConnections: true,
			})
			if nonLAN := h.NonLANNetworkNames(); len(nonLAN) > 0 && (snapChanged || egressChanged) {
				changes = append(changes, NetworkChange{
					Kind:             NetworkChangeTopology,
					Networks:         nonLAN,
					ResetConnections: resetOverlay,
				})
			}
			notifyLAN = true
			notifyNetwork = true
		default:
			if len(targets) > 0 {
				if resetOverlay {
					changes = append(changes, NetworkChange{
						Kind:             NetworkChangeTopology,
						Networks:         targets,
						ResetConnections: true,
					})
				} else {
					var nonLAN []string
					hasLANTarget := false
					for _, t := range targets {
						if t == lanNetworkName {
							hasLANTarget = true
						} else {
							nonLAN = append(nonLAN, t)
						}
					}
					if hasLANTarget {
						changes = append(changes, NetworkChange{
							Kind:             NetworkChangeTopology,
							Networks:         []string{lanNetworkName},
							ResetConnections: true,
						})
					}
					if len(nonLAN) > 0 {
						changes = append(changes, NetworkChange{
							Kind:             NetworkChangeTopology,
							Networks:         nonLAN,
							ResetConnections: false,
						})
					}
				}
			}
			notifyLAN = lanChanged || ((fromOSWatcher || snapChanged || egressChanged) && h.lanEnabled)
			notifyNetwork = true
		}
	}

	var retryableFailed []NetworkChange
	for _, change := range changes {
		if err := h.dispatchNetworkChange(updCtx, change); err != nil {
			h.log.Debug("notify network change failed",
				"kind", networkChangeKindName(change.Kind),
				"networks", change.Networks,
				"reset", change.ResetConnections,
				"err", err,
			)
			if errors.Is(err, context.DeadlineExceeded) {
				retryableFailed = append(retryableFailed, change)
			}
		}
	}

	shouldRetry := len(retryableFailed) > 0 && h.netRetryCount < maxNetChangeRetries
	if shouldRetry {
		h.netRetryCount++
		h.netRetryChanges = retryableFailed
		if h.netRetryCallbacksSent {
			notifyLAN = false
			notifyNetwork = false
		} else if notifyLAN || notifyNetwork {
			h.netRetryCallbacksSent = true
		}
	} else {
		if fromOSWatcher || h.netSnapInit {
			h.lastNetSnap = snap
			h.lastEgressSnap = egressSnap
			h.netSnapInit = true
			h.egressSnapInit = true
		}
		if h.netRetryCallbacksSent {
			notifyLAN = false
			notifyNetwork = false
		}
		h.netRetryCount = 0
		h.netRetryCallbacksSent = false
		h.netRetryChanges = nil
		h.netPendingSnap = ""
	}

	cancel()
	h.lanRefreshMu.Unlock()

	if h.isClosed() || h.hostCtx().Err() != nil {
		return
	}
	if notifyLAN && h.cfg.OnLANChange != nil {
		h.cfg.OnLANChange()
	}
	if notifyNetwork && h.cfg.OnNetworkChange != nil {
		h.cfg.OnNetworkChange()
	}
}

// watch introduces the host to its peers again when its keys change, renews
// its certificate before it runs out, checks live peer cert expiry, detects
// host sleep/wake clock skew, and refreshes dynamic LAN advertised addresses
// until Close.
func (h *Host) watch() {
	defer close(h.watchDone)
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	lastTick := time.Now()
	lastWallNano := lastTick.Round(0).UnixNano()
	lanTicks := 0
	for {
		select {
		case <-h.done:
			return
		case <-tick.C:
		}
		now := time.Now()
		monoElapsed := now.Sub(lastTick)
		wallNano := now.Round(0).UnixNano()
		wallElapsed := time.Duration(wallNano - lastWallNano)
		lastTick = now
		lastWallNano = wallNano
		if skew := wallElapsed - monoElapsed; skew > sleepWakeThreshold {
			h.handleClockSkewWake(skew)
		}

		renewed, err := h.trust.vouch(h.id)
		if err != nil {
			h.log.Warn("could not renew the SSH key's certificate", "err", err)
		}
		expired := h.trust.expirePeerCerts(now.Unix())
		keys, sshKeys := h.trust.keys.reload(), h.trust.sshKeys.reload()
		if keys || sshKeys || renewed || expired {
			h.Reconsider()
		}
		lanTicks++
		if lanTicks%5 == 0 {
			h.refreshLANAddrs(false)
		}
		if lanTicks%15 == 0 {
			h.writeMeshRouterFile()
		}
	}
}

func (h *Host) handleClockSkewWake(skew time.Duration) {
	if h == nil || h.isClosed() || h.hostCtx().Err() != nil {
		return
	}
	if skew >= controlReadDeadline {
		h.logger().Info("p2p network change",
			"kind", "wake_reset",
			"networks", h.networkNames,
			"reset", true,
			"wake", true,
			"skew", skew.Round(time.Second),
		)
		h.ctrlMu.Lock()
		if h.ctrlClosed {
			h.ctrlMu.Unlock()
			return
		}
		sessions := make([]*ctrlSession, 0, len(h.ctrlPeers))
		for _, s := range h.ctrlPeers {
			if !s.isClosed() {
				sessions = append(sessions, s)
			}
		}
		h.sessionWG.Add(1)
		h.ctrlMu.Unlock()
		now := time.Now()
		go func() {
			defer h.sessionWG.Done()
			for _, s := range sessions {
				if now.Sub(s.lastTraffic()) >= controlReadDeadline {
					s.close()
				} else {
					s.requestProbe()
				}
			}
			if h.isClosed() || h.hostCtx().Err() != nil {
				return
			}
			if h.cfg.OnLANChange != nil {
				h.cfg.OnLANChange()
			}
			if h.cfg.OnNetworkChange != nil {
				h.cfg.OnNetworkChange()
			}
		}()
		return
	}
	h.logger().Info("p2p network change",
		"kind", "wake_revalidate",
		"networks", h.networkNames,
		"reset", false,
		"wake", true,
		"skew", skew.Round(time.Second),
	)
	h.RevalidateLinks()
}

// RevalidateLinks triggers a non-blocking liveness probe and bounded read
// deadline on all active control sessions so half-open links fail fast without
// disrupting healthy sessions.
func (h *Host) RevalidateLinks() {
	if h == nil {
		return
	}
	h.ctrlMu.Lock()
	if h.ctrlClosed {
		h.ctrlMu.Unlock()
		return
	}
	sessions := make([]*ctrlSession, 0, len(h.ctrlPeers))
	for _, s := range h.ctrlPeers {
		if !s.isClosed() {
			sessions = append(sessions, s)
		}
	}
	h.ctrlMu.Unlock()
	for _, s := range sessions {
		s.requestProbe()
	}
}

// ID is the host's canonical IVNP .b32.i2p peer ID.
func (h *Host) ID() PeerID { return h.id }

func (h *Host) hostCtx() context.Context {
	if h == nil || h.ctx == nil {
		return context.Background()
	}
	return h.ctx
}

func (h *Host) isClosed() bool {
	h.ctrlMu.Lock()
	closed := h.ctrlClosed
	h.ctrlMu.Unlock()
	return closed
}

// Close stops the host and releases all IVNP router, destination, and probe resources.
func (h *Host) Close() error {
	h.once.Do(func() {
		if h.cancel != nil {
			h.cancel()
		}
		if h.netWatchStop != nil {
			h.netWatchStop()
		}
		close(h.done)
		<-h.watchDone

		if h.makoLn != nil {
			_ = h.makoLn.Close()
		}
		if h.ctrlLn != nil {
			_ = h.ctrlLn.Close()
		}
		if h.stateLn != nil {
			_ = h.stateLn.Close()
		}
		h.acceptWG.Wait()

		h.ctrlMu.Lock()
		h.ctrlClosed = true
		sessions := make([]*ctrlSession, 0, len(h.ctrlPeers))
		for _, s := range h.ctrlPeers {
			sessions = append(sessions, s)
		}
		clear(h.ctrlPeers)
		h.ctrlMu.Unlock()
		for _, s := range sessions {
			s.close()
		}

		h.inboundMu.Lock()
		h.inboundClosed = true
		var inboundStreams []*Stream
		for _, set := range h.inbound {
			for s := range set {
				inboundStreams = append(inboundStreams, s)
			}
		}
		clear(h.inbound)
		var stateStreams []net.Conn
		for _, set := range h.stateConns {
			for c := range set {
				stateStreams = append(stateStreams, c)
			}
		}
		clear(h.stateConns)
		h.inboundMu.Unlock()
		for _, s := range inboundStreams {
			_ = s.Close()
		}
		for _, c := range stateStreams {
			resetConn(c)
		}

		h.probeSrv.close()
		h.standaloneProbe.close()

		var errs []error
		if h.dest != nil {
			if err := h.dest.Close(); err != nil {
				errs = append(errs, err)
			}
		}
		if h.router != nil {
			if err := h.router.Close(); err != nil {
				errs = append(errs, err)
			}
		}
		h.sessionWG.Wait()
		if c, ok := h.trust.owner.(io.Closer); ok {
			if err := c.Close(); err != nil {
				errs = append(errs, err)
			}
		}
		h.closeErr = errors.Join(errs...)
	})
	return h.closeErr
}

// Keys are the keys the host lets in. After changing them, Reconsider.
func (h *Host) Keys() *Keys { return h.trust.keys }

// SSHKeys are the keys of the user's own SSH authorized_keys file.
func (h *Host) SSHKeys() *Keys { return h.trust.sshKeys }

// Reconsider introduces the host to its peers again, so a key let in or
// taken out holds at once. Any active inbound stream whose peer is no longer
// trusted is reset immediately even if its control session already closed.
func (h *Host) Reconsider() {
	h.trust.reconsider()
	h.shutUntrustedInbound()
}

// SetName updates this host's announced display name and re-introduces it to
// live peers without restarting the IVNP host or dropping streams.
func (h *Host) SetName(name string) {
	if h == nil || h.trust == nil {
		return
	}
	h.trust.mu.Lock()
	h.trust.self.Name = name
	h.trust.mu.Unlock()
	h.Reconsider()
}

func (h *Host) shutUntrustedInbound() {
	h.inboundMu.Lock()
	peers := make(map[PeerID]struct{}, len(h.inbound)+len(h.stateConns))
	for p := range h.inbound {
		peers[p] = struct{}{}
	}
	for p := range h.stateConns {
		peers[p] = struct{}{}
	}
	h.inboundMu.Unlock()
	for p := range peers {
		st, ok := h.trust.get(p)
		if !ok || !(st.Trusts || st.TrustedBy) {
			h.shutInbound(p)
		} else if !st.Trusts {
			h.shutTrusted(p)
		}
	}
}

// Key is the host's own Ed25519 signing key, as SSH writes it.
func (h *Host) Key() ssh.PublicKey { return h.sshPub }

// Owner is the SSH key that vouches for the host, nil for none.
func (h *Host) Owner() ssh.PublicKey { return h.trust.own }

// Peer is how the host stands with the peer id, once the two have introduced themselves.
func (h *Host) Peer(id string) (Peer, bool) {
	pid, err := ParsePeerID(id)
	if err != nil {
		return Peer{}, false
	}
	return h.trust.get(pid)
}

// Peers is how the host stands with each peer linked to it.
func (h *Host) Peers() []Peer { return h.trust.list() }

// Standing is how the host stands with the peer id, including unexpired
// carried standing while a replacement control session settles.
func (h *Host) Standing(id string) (Peer, bool) {
	pid, err := ParsePeerID(id)
	if err != nil {
		return Peer{}, false
	}
	return h.trust.standing(pid)
}

// Standings is how the host stands with each peer linked to it, including
// unexpired carried standing while replacement control sessions settle.
func (h *Host) Standings() []Peer { return h.trust.standings() }

// Connected reports whether the host has an active control session to peer id.
func (h *Host) Connected(id string) bool {
	pid, err := ParsePeerID(id)
	if err != nil {
		return false
	}
	return h.getControl(pid) != nil
}

// Port is the local TCP port peers can probe (0 on mobile or when no local
// listener is active).
func (h *Host) Port() int {
	if h == nil || h.cfg.Mobile {
		return 0
	}
	if h.router != nil && h.lanEnabled {
		if addrs, err := h.router.ListenAddrs(lanNetworkName); err == nil {
			for _, a := range addrs {
				if (a.Transport == ivnp.TransportVTLS || a.Transport == ivnp.TransportNTCP2) && a.Addr.Port() > 0 {
					return int(a.Addr.Port())
				}
			}
		}
	}
	if h.standaloneProbe != nil {
		return h.standaloneProbe.port()
	}
	return 0
}

// Addrs returns local host:port dial hints for LAN/Tailscale peers (or loopback
// in test mode). Mobile outbound-only hosts return nil.
func (h *Host) Addrs() []string {
	port := h.Port()
	if port == 0 {
		return nil
	}
	portStr := strconv.Itoa(port)
	if h.cfg.Host != "" && h.cfg.Host != "0.0.0.0" && h.cfg.Host != "::" {
		return []string{net.JoinHostPort(h.cfg.Host, portStr)}
	}
	primaryLAN, tailscaleIP := selectLANAddrsFunc()
	var out []string
	if primaryLAN.IsValid() {
		out = append(out, net.JoinHostPort(primaryLAN.String(), portStr))
	}
	if tailscaleIP.IsValid() && tailscaleIP != primaryLAN {
		out = append(out, net.JoinHostPort(tailscaleIP.String(), portStr))
	}
	if len(out) == 0 && h.allowLoopback {
		out = append(out, net.JoinHostPort("127.0.0.1", portStr))
	}
	return out
}

// HostPort returns the primary local host:port for people and probes to reach,
// or "" when no local TCP port is listening.
func (h *Host) HostPort() string {
	addrs := h.Addrs()
	if len(addrs) == 0 {
		return ""
	}
	return addrs[0]
}

// HandleStreams serves the mako protocol's streams with fn, from the hosts
// it lets in; another's are reset.
func (h *Host) HandleStreams(fn func(s *Stream)) {
	h.handlersMu.Lock()
	h.streamHandler = fn
	h.handlersMu.Unlock()
}

// HandleState takes in the states peers send with fn: from a peer that
// lets this host in, or that this host lets in.
func (h *Host) HandleState(fn func(from Peer, data []byte)) {
	h.handlersMu.Lock()
	h.stateHandler = fn
	h.handlersMu.Unlock()
}

// HandleAccess takes in with fn the peers' asking this host to let them in.
func (h *Host) HandleAccess(fn func(from Peer, note, token string)) {
	h.handlersMu.Lock()
	h.accessHandler = fn
	h.handlersMu.Unlock()
}

// Open opens a mako protocol stream to peer id, importing any local host:port
// hints in addrs first if needed. A peer that does not let this host in
// returns ErrNotTrusted.
func (h *Host) Open(ctx context.Context, id string, addrs []string) (*Stream, error) {
	p, err := h.linkTo(ctx, id, addrs)
	if err != nil {
		return nil, err
	}
	if !p.TrustedBy {
		return nil, ErrNotTrusted
	}
	conn, err := h.dialPeerStream(ctx, p.ID, portMako)
	if err != nil {
		return nil, err
	}
	return &Stream{Conn: conn, remote: p.ID}, nil
}

// Follow a working LAN control path before racing all networks for every
// request. A one-leg schedule still allows the stream to migrate later.
// Only stream establishment may be repeated, never an RPC or its payload.
func (h *Host) dialPeerStream(ctx context.Context, id PeerID, port int) (net.Conn, error) {
	addr := net.JoinHostPort(id.String(), strconv.Itoa(port))
	if sess := h.getControl(id); sess != nil {
		if info, ok := ivnp.ConnInfo(sess.conn); ok && info.Network == lanNetworkName {
			local, cancel := context.WithTimeout(ctx, lanStreamTimeout)
			conn, err := h.dialLegs(local, id, []ivnp.DialLeg{{Network: lanNetworkName}}, addr)
			cancel()
			if err == nil || ctx.Err() != nil {
				return conn, err
			}
			h.logger().Debug("LAN stream dial failed, trying all networks", "peer", id, "port", port, "err", err)
		}
	}
	return h.dest.DialStream(ctx, addr)
}

// Ensure links to peer id (importing local host:port hints in addrs when
// applicable) and waits for the two to introduce themselves.
func (h *Host) Ensure(ctx context.Context, id string, addrs []string) error {
	_, err := h.linkTo(ctx, id, addrs)
	return err
}

// EnsureAddr links to a canonical .b32.i2p peer ID.
func (h *Host) EnsureAddr(ctx context.Context, addr string) error {
	id, err := ParsePeerID(addr)
	if err != nil {
		return err
	}
	_, err = h.linkTo(ctx, id.String(), nil)
	return err
}

func (h *Host) nextStateSeq() uint64 { return h.stateSeq.Add(1) }

// SendState sends data, a compressed NodeState snapshot, to peer id over a
// dedicated portState stream stamped with a monotonic Host-level sequence
// number so oversized or timed-out snapshots never disrupt portControl.
func (h *Host) SendState(ctx context.Context, id PeerID, data []byte) error {
	return h.SendStateFor(ctx, id, false, data)
}

// SendStateFor sends data over portState, additionally enforcing that local
// trust (Trusts) still holds across dial, registration, write, and retry when
// requireTrust is true (private workspace/session snapshots).
func (h *Host) SendStateFor(ctx context.Context, id PeerID, requireTrust bool, data []byte) error {
	if len(data) > maxStateBytes {
		return fmt.Errorf("p2p: state payload of %d bytes exceeds limit %d", len(data), maxStateBytes)
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	stateAllowed := func() bool {
		cur, ok := h.trust.get(id)
		if !ok {
			return false
		}
		if requireTrust {
			return cur.Trusts
		}
		return cur.Trusts || cur.TrustedBy
	}
	sess := h.getControl(id)
	if sess == nil || sess.isClosed() {
		return errGone
	}
	if !stateAllowed() {
		return ErrNotTrusted
	}
	seq := h.nextStateSeq()

	sendOnce := func() error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if h.getControl(id) != sess || sess.isClosed() {
			return errGone
		}
		if !stateAllowed() {
			return ErrNotTrusted
		}
		dialCtx, dialCancel := context.WithCancel(ctx)
		stopHost := context.AfterFunc(h.ctx, dialCancel)
		dialDone := make(chan struct{})
		go func() {
			select {
			case <-sess.closed:
				dialCancel()
			case <-dialDone:
			}
		}()
		conn, err := h.dialPeerStream(dialCtx, id, portState)
		close(dialDone)
		stopHost()
		dialCancel()
		if err != nil {
			if sess.isClosed() {
				return errGone
			}
			return err
		}
		if !h.registerStateConn(id, sess, requireTrust, conn) {
			resetConn(conn)
			return errGone
		}
		stopCtx := context.AfterFunc(ctx, func() { resetConn(conn) })
		defer func() {
			stopCtx()
			h.unregisterStateConn(id, conn)
			_ = conn.Close()
		}()
		if ctx.Err() != nil {
			resetConn(conn)
			return ctx.Err()
		}
		if h.getControl(id) != sess || sess.isClosed() {
			resetConn(conn)
			return errGone
		}
		if !stateAllowed() {
			resetConn(conn)
			return ErrNotTrusted
		}
		if deadline, ok := ctx.Deadline(); ok {
			_ = conn.SetWriteDeadline(deadline)
		} else {
			_ = conn.SetWriteDeadline(time.Now().Add(trustTimeout))
		}
		var hdr [12]byte
		binary.BigEndian.PutUint64(hdr[0:8], seq)
		binary.BigEndian.PutUint32(hdr[8:12], uint32(len(data)))
		if _, err := conn.Write(hdr[:]); err != nil {
			return err
		}
		if len(data) > 0 {
			if _, err := conn.Write(data); err != nil {
				return err
			}
		}
		if cw, ok := conn.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
		return nil
	}

	err := sendOnce()
	// Immediately after initial handshake settle or a mid-session Reconsider()
	// trust grant, the peer may not have processed the trust update yet and may
	// reset the first portState stream. Retry briefly while ctx, control session,
	// and required trust remain live.
	for _, wait := range []time.Duration{50 * time.Millisecond, 150 * time.Millisecond, 300 * time.Millisecond} {
		if err == nil || !errors.Is(err, ErrReset) {
			break
		}
		if ctx.Err() != nil || h.getControl(id) != sess || sess.isClosed() || !stateAllowed() {
			break
		}
		timer := time.NewTimer(wait)
		select {
		case <-timer.C:
			err = sendOnce()
		case <-sess.closed:
			timer.Stop()
			return errGone
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		}
	}
	return err
}

// RequestAccess asks peer id to let this host in, with note and optional
// pairing token, returning how the two stand after.
func (h *Host) RequestAccess(ctx context.Context, id string, addrs []string, note, token string) (Peer, error) {
	p, err := h.linkTo(ctx, id, addrs)
	if err != nil {
		return Peer{}, err
	}
	sess := h.getControl(p.ID)
	if sess == nil {
		return Peer{}, errGone
	}
	seq := sess.nextSeq()
	done := sess.registerAccessWaiter(seq)
	defer sess.unregisterAccessWaiter(seq)

	if err := sess.sendJSON(frameAccessReq, accessReqMsg{
		Seq:   seq,
		Note:  note,
		Token: token,
	}); err != nil {
		return Peer{}, err
	}
	timer := time.NewTimer(trustTimeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-sess.closed:
		return Peer{}, errGone
	case <-ctx.Done():
		return Peer{}, ctx.Err()
	case <-timer.C:
		return Peer{}, context.DeadlineExceeded
	}
	if st, ok := h.trust.get(p.ID); ok {
		p = st
	}
	return p, nil
}

func (h *Host) linkTo(ctx context.Context, id string, addrs []string) (Peer, error) {
	pid, err := ParsePeerID(id)
	if err != nil {
		return Peer{}, err
	}
	if pid == h.id {
		return Peer{}, errors.New("p2p: a link to itself")
	}
	h.importPeerHints(ctx, pid, addrs)
	sess, err := h.dialControl(ctx, pid)
	if err != nil {
		return Peer{}, err
	}
	h.trust.begin(pid, sess)
	p, err := h.trust.wait(ctx, pid, sess)
	if errors.Is(err, errGone) {
		live := h.getControl(pid)
		if sess.superseded.Load() {
			// The peer replaced sess with a newer session it has already
			// opened or accepted; it reaches this host's control
			// listener or dialer shortly.
			live = h.replacementControl(ctx, pid, sess)
		}
		if live != nil && live != sess {
			h.trust.begin(pid, live)
			return h.trust.wait(ctx, pid, live)
		}
	}
	return p, err
}

// replacementControl waits, for at most trustTimeout, until p's control
// session is one other than old.
func (h *Host) replacementControl(ctx context.Context, p PeerID, old *ctrlSession) *ctrlSession {
	timer := time.NewTimer(trustTimeout)
	defer timer.Stop()
	for {
		h.ctrlMu.Lock()
		cur, changed := h.ctrlPeers[p], h.ctrlChanged
		h.ctrlMu.Unlock()
		if cur != nil && cur != old && !cur.isClosed() {
			return cur
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return nil
		case <-h.done:
			return nil
		case <-timer.C:
			return nil
		}
	}
}

// importPeerHints probes local host:port hints in addrs (prioritizing any
// previously verified hint in h.peerHints[target]) when "lan" is active and
// imports the verified "lan" RouterInfo. Probing runs detached on h.ctx via
// per-peer singleflight (bounded to 2s and tracked in sessionWG), waiting at
// most 350ms before returning so linkTo does not stall overlay dialing while
// still permitting late LAN imports (even after getControl != nil).
func (h *Host) importPeerHints(ctx context.Context, target PeerID, addrs []string) {
	if !h.lanEnabled || h.cfg.RelayedOnly {
		return
	}
	if existing := h.getControl(target); existing != nil {
		if info, ok := ivnp.ConnInfo(existing.conn); ok && info.Network == lanNetworkName {
			return
		}
	}

	h.ctrlMu.Lock()
	cachedHint := h.peerHints[target]
	h.ctrlMu.Unlock()

	var hints []string
	seen := make(map[string]struct{}, maxProbeHints)
	addHint := func(raw string) {
		if len(hints) >= maxProbeHints {
			return
		}
		raw = strings.TrimSpace(raw)
		if raw == "" || IsLegacyMultiaddr(raw) || strings.HasSuffix(strings.ToLower(raw), ".b32.i2p") {
			return
		}
		if !isPermittedHintAddr(raw, h.allowLoopback) {
			return
		}
		if _, dup := seen[raw]; dup {
			return
		}
		seen[raw] = struct{}{}
		hints = append(hints, raw)
	}
	addHint(cachedHint)
	for _, raw := range addrs {
		addHint(raw)
	}
	if len(hints) == 0 {
		return
	}

	h.ctrlMu.Lock()
	if h.ctrlClosed {
		h.ctrlMu.Unlock()
		return
	}
	if h.hintProbing == nil {
		h.hintProbing = map[PeerID]*hintProbeFlight{}
	}
	flight := h.hintProbing[target]
	if flight == nil {
		flight = &hintProbeFlight{done: make(chan struct{})}
		h.hintProbing[target] = flight
		h.sessionWG.Add(1)
		go h.runHintProbe(target, hints, flight)
	}
	h.ctrlMu.Unlock()

	timer := time.NewTimer(hintProbeHeadStart)
	defer timer.Stop()
	select {
	case <-flight.done:
	case <-timer.C:
	case <-ctx.Done():
	case <-h.done:
	}
}

func (h *Host) runHintProbe(target PeerID, hints []string, flight *hintProbeFlight) {
	defer h.sessionWG.Done()
	defer func() {
		h.ctrlMu.Lock()
		if h.hintProbing[target] == flight {
			delete(h.hintProbing, target)
		}
		h.ctrlMu.Unlock()
		flight.finish()
	}()

	budgetCtx, budgetCancel := context.WithTimeout(h.hostCtx(), hintProbeBudget)
	defer budgetCancel()

	type probeOutcome struct {
		raw string
		res ProbeResult
	}
	results := make(chan probeOutcome, len(hints))
	var wg sync.WaitGroup
	for _, raw := range hints {
		wg.Add(1)
		go func(addr string) {
			defer wg.Done()
			probeCtx, cancel := context.WithTimeout(budgetCtx, probeReadTimeout)
			defer cancel()
			res, err := ProbeInfoWithControl(probeCtx, addr, h.cfg.SocketControl)
			if err != nil || res.ID != target || len(res.RouterInfo) == 0 {
				return
			}
			select {
			case results <- probeOutcome{raw: addr, res: res}:
			default:
			}
		}(raw)
	}
	go func() {
		wg.Wait()
		close(results)
	}()

	for out := range results {
		if err := h.ImportLANRouterInfoFrom(budgetCtx, out.res.RouterInfo, out.raw, out.res.RemoteIP); err == nil {
			h.ctrlMu.Lock()
			if h.peerHints == nil {
				h.peerHints = map[PeerID]string{}
			}
			h.peerHints[target] = out.raw
			h.ctrlMu.Unlock()
			flight.finish()
			budgetCancel()
			break
		}
	}
	budgetCancel()
	wg.Wait()
}

func (h *Host) dialControl(ctx context.Context, target PeerID) (*ctrlSession, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	h.ctrlMu.Lock()
	if h.ctrlClosed {
		h.ctrlMu.Unlock()
		return nil, net.ErrClosed
	}
	if existing := h.ctrlPeers[target]; existing != nil && !existing.isClosed() {
		h.ctrlMu.Unlock()
		return existing, nil
	}
	attempt := h.ctrlDialing[target]
	if attempt == nil {
		dialCtx, dialCancel := context.WithCancel(h.ctx)
		attempt = &ctrlDialAttempt{done: make(chan struct{}), cancel: dialCancel, waiters: 1}
		h.ctrlDialing[target] = attempt
		h.sessionWG.Add(1)
		go h.runControlDial(dialCtx, target, attempt)
	} else {
		attempt.waiters++
	}
	h.ctrlMu.Unlock()

	select {
	case <-attempt.done:
		return attempt.sess, attempt.err
	case <-h.done:
		return nil, net.ErrClosed
	case <-ctx.Done():
		h.ctrlMu.Lock()
		attempt.waiters--
		if attempt.waiters == 0 && h.ctrlDialing[target] == attempt {
			delete(h.ctrlDialing, target)
			attempt.cancel()
		}
		h.ctrlMu.Unlock()
		return nil, ctx.Err()
	}
}

func (h *Host) runControlDial(dialCtx context.Context, target PeerID, attempt *ctrlDialAttempt) {
	defer h.sessionWG.Done()
	addr := net.JoinHostPort(target.String(), strconv.Itoa(portControl))
	var (
		conn net.Conn
		sess *ctrlSession
		err  error
	)
	for range 3 {
		if existing := h.getControl(target); existing != nil {
			sess, err = existing, nil
			break
		}
		conn, err = h.dest.DialStream(dialCtx, addr)
		if err == nil || dialCtx.Err() != nil {
			break
		}
		if !isRetryableNetDBLookupErr(err) {
			break
		}
		timer := time.NewTimer(100 * time.Millisecond)
		select {
		case <-timer.C:
		case <-dialCtx.Done():
			timer.Stop()
		}
		if dialCtx.Err() != nil {
			break
		}
	}
	attempt.cancel()
	if err == nil && conn != nil {
		sess, err = h.installControl(target, conn, true)
		if err != nil {
			_ = conn.Close()
		}
	}

	h.ctrlMu.Lock()
	if (err != nil || sess == nil) && !h.ctrlClosed {
		if existing := h.ctrlPeers[target]; existing != nil && !existing.isClosed() {
			sess, err = existing, nil
		}
	}
	h.finishControlDialLocked(target, attempt, sess, err)
	h.ctrlMu.Unlock()
}

// An inbound handshake can finish while the preferred outbound stream is
// still dialing. Release all callers once the inbound session is usable,
// without waiting for the transport to acknowledge cancellation.
func (h *Host) inboundReady(sess *ctrlSession) {
	h.ctrlMu.Lock()
	target := sess.remote
	attempt := h.ctrlDialing[target]
	if attempt == nil || h.ctrlPeers[target] != sess || sess.isClosed() {
		h.ctrlMu.Unlock()
		return
	}
	h.finishControlDialLocked(target, attempt, sess, nil)
	h.ctrlMu.Unlock()
	attempt.cancel()
}

func (h *Host) finishControlDialLocked(target PeerID, attempt *ctrlDialAttempt, sess *ctrlSession, err error) {
	if h.ctrlDialing[target] != attempt {
		return // already satisfied by an inbound session, or all callers left
	}
	delete(h.ctrlDialing, target)
	attempt.sess, attempt.err = sess, err
	close(attempt.done)
}

func isRetryableNetDBLookupErr(err error) bool {
	return err != nil && strings.Contains(err.Error(), "netdb: lookup request expired")
}

func (h *Host) retireConn(conn net.Conn) {
	defer h.sessionWG.Done()
	if conn == nil {
		return
	}
	var closeOnce sync.Once
	closeFn := func() {
		closeOnce.Do(func() {
			_ = conn.Close()
		})
	}
	timer := time.AfterFunc(retireWriteTimeout, closeFn)
	defer timer.Stop()
	_ = conn.SetWriteDeadline(time.Now().Add(retireWriteTimeout))
	_ = writeFrame(conn, frameSuperseded, nil)
	closeFn()
}

func (h *Host) retireSession(sess *ctrlSession) {
	defer h.sessionWG.Done()
	if sess == nil {
		return
	}
	sess.superseded.Store(true)
	timer := time.AfterFunc(retireWriteTimeout, sess.close)
	defer timer.Stop()
	sess.writeMu.Lock()
	if !sess.isClosed() && sess.conn != nil {
		_ = sess.conn.SetWriteDeadline(time.Now().Add(retireWriteTimeout))
		_ = writeFrame(sess.conn, frameSuperseded, nil)
		_ = sess.conn.SetWriteDeadline(time.Time{})
	}
	sess.writeMu.Unlock()
	sess.close()
}

func (h *Host) installControl(target PeerID, conn net.Conn, outbound bool) (*ctrlSession, error) {
	return h.installControlReplacing(target, conn, outbound, nil)
}

func (h *Host) installControlReplacing(target PeerID, conn net.Conn, outbound bool, expectedOld *ctrlSession) (*ctrlSession, error) {
	info, ok := ivnp.ConnInfo(conn)
	if !ok {
		return nil, errors.New("p2p: missing IVNP connection metadata")
	}
	pub, err := info.RemoteSigningKey()
	if err != nil {
		return nil, fmt.Errorf("p2p: extract peer signing key: %w", err)
	}
	remoteKey, err := ed25519SSHKey(pub)
	if err != nil {
		return nil, err
	}
	preAuthorized := h.trust != nil && ((h.trust.keys != nil && h.trust.keys.Has(remoteKey)) || sameKey(remoteKey, h.trust.own))
	created := time.Now()
	sess := &ctrlSession{
		host:          h,
		remote:        target,
		remoteKey:     remoteKey,
		conn:          conn,
		outbound:      outbound,
		preAuthorized: preAuthorized,
		created:       created,
		pingCh:        make(chan struct{}, 1),
		pongCh:        make(chan struct{}, 1),
		stateNotify:   make(chan struct{}, 1),
		handlerSem:    make(chan struct{}, maxControlHandlersPerSession),
		stateSem:      make(chan struct{}, maxStateHandlersPerSession),
		closed:        make(chan struct{}),
	}
	sess.lastTrafficNano.Store(created.UnixNano())

	h.ctrlMu.Lock()
	if h.ctrlClosed {
		h.ctrlMu.Unlock()
		return nil, net.ErrClosed
	}
	old := h.ctrlPeers[target]
	if expectedOld != nil && old != expectedOld {
		h.ctrlMu.Unlock()
		return nil, errGone
	}
	oldAlive := old != nil && !old.isClosed()
	var (
		evicted        *ctrlSession
		evictedInbound map[*Stream]struct{}
		evictedState   []net.Conn
	)
	if !oldAlive && !outbound && !preAuthorized && !h.trust.trusts(target) {
		unauthCount := 0
		var oldestUnilateral *ctrlSession
		var oldestOneWay *ctrlSession
		for _, s := range h.ctrlPeers {
			if s.outbound || s.isClosed() {
				continue
			}
			if p, settled := h.trust.get(s.remote); settled {
				if p.Trusts {
					continue
				}
				unauthCount++
				if !p.TrustedBy {
					if oldestUnilateral == nil || s.created.Before(oldestUnilateral.created) {
						oldestUnilateral = s
					}
				} else if oldestOneWay == nil || s.created.Before(oldestOneWay.created) {
					oldestOneWay = s
				}
			} else if !s.preAuthorized {
				unauthCount++
			}
		}
		if unauthCount >= maxUnauthControlPeers {
			evict := oldestUnilateral
			if evict == nil {
				evict = oldestOneWay
			}
			if evict != nil {
				evicted, evictedInbound, evictedState = h.detachPeerSessionLocked(evict.remote, evict)
			} else {
				h.ctrlMu.Unlock()
				return nil, errors.New("p2p: too many concurrent unauthenticated control peers")
			}
		}
	}
	var cancelDial context.CancelFunc
	if oldAlive {
		simultaneous := !old.isClosed() && old.outbound != outbound && time.Since(old.created) < 5*time.Second
		if simultaneous {
			// Deterministic tie-breaking: keep the stream initiated by the lexicographically smaller PeerID.
			preferInbound := h.id > target
			keepNew := (outbound && !preferInbound) || (!outbound && preferInbound)
			if !keepNew {
				h.sessionWG.Add(1)
				h.ctrlMu.Unlock()
				go h.retireConn(conn)
				if h.trust != nil && h.trust.isSettled(target, old) {
					old.requestProbe()
				}
				return old, nil
			}
		}
	}
	h.ctrlPeers[target] = sess
	close(h.ctrlChanged)
	h.ctrlChanged = make(chan struct{})
	h.trust.bindSession(target, sess)
	h.sessionWG.Add(1)
	if oldAlive {
		old.superseded.Store(true)
		h.sessionWG.Add(1)
	}
	if !outbound && h.id > target {
		if att := h.ctrlDialing[target]; att != nil {
			cancelDial = att.cancel
		}
	}
	h.ctrlMu.Unlock()

	dir := "inbound"
	if outbound {
		dir = "outbound"
	}
	h.logger().Info("p2p control connected",
		"peer", target.String(),
		"network", info.Network,
		"path", connectionPathName(info.Path),
		"dir", dir,
	)

	go h.runControlSession(sess)
	if oldAlive {
		go h.retireSession(old)
	}
	if evicted != nil {
		h.trust.forgetQuiet(evicted.remote, evicted)
		evicted.close()
		for s := range evictedInbound {
			_ = s.Reset()
		}
		for _, c := range evictedState {
			resetConn(c)
		}
	}
	if cancelDial != nil {
		cancelDial()
	}
	if outbound {
		h.trust.begin(target, sess)
	}
	return sess, nil
}

func (h *Host) nonI2PDialLegs() []ivnp.DialLeg {
	var legs []ivnp.DialLeg
	for _, name := range h.networkNames {
		if name == ivnp.NetworkNamePublicI2P {
			continue
		}
		legs = append(legs, ivnp.DialLeg{Network: name, After: 0})
	}
	return legs
}

func (h *Host) dialLegs(ctx context.Context, target PeerID, legs []ivnp.DialLeg, addr string) (net.Conn, error) {
	if h.dialLegsFunc != nil {
		return h.dialLegsFunc(ctx, target, legs, addr)
	}
	if h.dest == nil {
		return nil, errors.New("p2p: destination unavailable")
	}
	return (&ivnp.Dialer{
		Destination: h.dest,
		Policy: &ivnp.DialPolicy{
			Strategy: ivnp.DialHappyEyeballs,
			Advance:  ivnp.DialAdvanceFastFail,
			Legs:     legs,
		},
	}).DialContext(ctx, "", addr)
}

func (h *Host) runI2PUpgrade(sess *ctrlSession, nonI2PLegs []ivnp.DialLeg) {
	backoff := i2pUpgradeBaseInterval
	if backoff <= 0 {
		backoff = 45 * time.Second
	}
	maxBackoff := max(i2pUpgradeMaxInterval, backoff)
	for {
		timer := time.NewTimer(backoff)
		select {
		case <-sess.closed:
			timer.Stop()
			return
		case <-h.done:
			timer.Stop()
			return
		case <-timer.C:
		}
		if sess.isClosed() || h.getControl(sess.remote) != sess {
			return
		}
		if info, ok := ivnp.ConnInfo(sess.conn); !ok || info.Network != ivnp.NetworkNamePublicI2P {
			return
		}
		if h.trust != nil && !h.trust.isSettled(sess.remote, sess) {
			continue
		}

		dialTimeout := i2pUpgradeDialTimeout
		if dialTimeout <= 0 {
			dialTimeout = 15 * time.Second
		}
		upgradeCtx, upgradeCancel := context.WithTimeout(h.hostCtx(), dialTimeout)
		stopWatch := make(chan struct{})
		go func() {
			select {
			case <-sess.closed:
				upgradeCancel()
			case <-stopWatch:
			}
		}()

		if h.lanEnabled {
			h.importPeerHints(upgradeCtx, sess.remote, nil)
		}
		addr := net.JoinHostPort(sess.remote.String(), strconv.Itoa(portControl))
		conn, err := h.dialLegs(upgradeCtx, sess.remote, nonI2PLegs, addr)
		close(stopWatch)
		upgradeCancel()
		if err != nil {
			backoff = min(backoff*2, maxBackoff)
			continue
		}
		if conn == nil {
			backoff = min(backoff*2, maxBackoff)
			continue
		}
		if _, err := h.installControlReplacing(sess.remote, conn, true, sess); err != nil {
			_ = conn.Close()
		}
		return
	}
}

func (h *Host) runControlSession(sess *ctrlSession) {
	defer h.sessionWG.Done()
	if sess.lastTrafficNano.Load() == 0 {
		t := sess.created
		if t.IsZero() {
			t = time.Now()
		}
		sess.lastTrafficNano.Store(t.UnixNano())
	}
	var handshakeTimedOut atomic.Bool
	handshakeTimer := time.AfterFunc(trustTimeout, func() {
		if !h.trust.isSettled(sess.remote, sess) {
			handshakeTimedOut.Store(true)
			sess.close()
		}
	})
	defer handshakeTimer.Stop()

	keepDone := make(chan struct{})
	go func() {
		defer close(keepDone)
		ticker := time.NewTicker(controlKeepaliveInterval)
		defer ticker.Stop()
		for {
			select {
			case <-sess.closed:
				return
			case <-h.done:
				return
			case <-sess.pongCh:
				if err := sess.sendRaw(framePong, nil); err != nil {
					sess.close()
					return
				}
			case <-sess.pingCh:
				if err := sess.sendRaw(framePing, nil); err != nil {
					sess.close()
					return
				}
			case <-ticker.C:
				if err := sess.sendRaw(framePing, nil); err != nil {
					sess.close()
					return
				}
			}
		}
	}()

	// Single ordered, latest-wins state consumer per session so NodeState
	// snapshots cannot race out of order across ephemeral portState streams.
	stateDone := make(chan struct{})
	go func() {
		defer close(stateDone)
		var lastSeq uint64
		for {
			select {
			case <-sess.closed:
				return
			case <-h.done:
				return
			case <-sess.stateNotify:
				env, ok := sess.takePendingState()
				if !ok {
					continue
				}
				if env.seq != 0 && env.seq <= lastSeq {
					continue
				}
				if env.seq > lastSeq {
					lastSeq = env.seq
				}
				h.dispatchState(sess, env.data)
			}
		}
	}()

	var upgradeDone chan struct{}
	if sess.outbound && !h.cfg.RelayedOnly {
		if info, ok := ivnp.ConnInfo(sess.conn); ok && info.Network == ivnp.NetworkNamePublicI2P {
			if nonI2PLegs := h.nonI2PDialLegs(); len(nonI2PLegs) > 0 {
				upgradeDone = make(chan struct{})
				go func() {
					defer close(upgradeDone)
					h.runI2PUpgrade(sess, nonI2PLegs)
				}()
			}
		}
	}

	var (
		handlerWG sync.WaitGroup
		readErr   error
	)
	defer func() {
		sess.close()
		<-keepDone
		<-stateDone
		if upgradeDone != nil {
			<-upgradeDone
		}
		handlerWG.Wait()

		netName := ""
		if info, ok := ivnp.ConnInfo(sess.conn); ok {
			netName = info.Network
		}
		sup := sess.superseded.Load()
		age := time.Since(sess.created).Round(time.Millisecond)
		reason := "closed"
		switch {
		case sup:
			reason = "superseded"
		case handshakeTimedOut.Load():
			reason = "handshake_timeout"
		case h.isClosed():
			reason = "host_closed"
		case readErr != nil:
			if ne, ok := readErr.(net.Error); ok && ne.Timeout() {
				reason = "read_timeout"
			} else if errors.Is(readErr, io.EOF) {
				reason = "eof"
			} else {
				reason = readErr.Error()
			}
		}
		if sup || h.isClosed() {
			h.logger().Info("p2p control closed",
				"peer", sess.remote.String(),
				"network", netName,
				"reason", reason,
				"age", age,
				"superseded", sup,
			)
		} else {
			h.logger().Warn("p2p control closed",
				"peer", sess.remote.String(),
				"network", netName,
				"reason", reason,
				"age", age,
				"superseded", sup,
			)
		}

		h.ctrlMu.Lock()
		cur, inboundSet, stateList := h.detachPeerSessionLocked(sess.remote, sess)
		h.ctrlMu.Unlock()
		if cur != nil {
			for s := range inboundSet {
				_ = s.Reset()
			}
			for _, c := range stateList {
				resetConn(c)
			}
			h.trust.forget(sess.remote, sess)
		}
	}()

	runBounded := func(fn func()) {
		select {
		case sess.handlerSem <- struct{}{}:
			handlerWG.Go(func() {
				defer func() { <-sess.handlerSem }()
				fn()
			})
		default:
		}
	}

	for {
		sess.applyReadDeadline()
		kind, payload, err := readFrame(sess.conn)
		if err != nil {
			readErr = err
			return
		}
		sess.noteReadSuccess(time.Now())
		switch kind {
		case frameTrustIntro:
			var msg trustIntroMsg
			if json.Unmarshal(payload, &msg) == nil {
				h.trust.handleTrustIntro(sess, msg)
			}
		case frameTrustReply:
			var msg trustReplyMsg
			if json.Unmarshal(payload, &msg) == nil {
				sess.deliverTrustReply(msg.Seq, trustWaitResult{reply: msg})
			}
		case frameTrustFinal:
			var msg trustFinalMsg
			if json.Unmarshal(payload, &msg) == nil {
				h.trust.handleTrustFinal(sess, msg)
			}
		case frameTrustReject:
			var msg trustRejectMsg
			if json.Unmarshal(payload, &msg) == nil {
				sess.deliverTrustReply(msg.Seq, trustWaitResult{err: errTrustRejected})
			}
		case frameAccessReq:
			// Drop access requests from unsettled or superseded sessions immediately so
			// unauthenticated or retiring peers cannot occupy handlers or deliver under
			// a replacement session's trust state.
			if p, ok := h.trust.getForSession(sess.remote, sess); ok {
				var msg accessReqMsg
				if json.Unmarshal(payload, &msg) == nil {
					runBounded(func() { h.dispatchAccess(sess, p, msg) })
				}
			}
		case frameAccessResp:
			var msg accessRespMsg
			if json.Unmarshal(payload, &msg) == nil {
				sess.deliverAccessResp(msg.Seq)
			}
		case framePing:
			select {
			case sess.pongCh <- struct{}{}:
			default:
			}
		case framePong:
		case frameSuperseded:
			sess.superseded.Store(true)
		}
	}
}

func (h *Host) dispatchState(sess *ctrlSession, data []byte) {
	if sess == nil {
		return
	}
	h.handlersMu.RLock()
	fn := h.stateHandler
	h.handlersMu.RUnlock()
	if fn == nil {
		return
	}
	p, ok := h.trust.getForSession(sess.remote, sess)
	if !ok || !(p.Trusts || p.TrustedBy) {
		return
	}
	if !p.Trusts && len(data) > maxUntrustedStateBytes {
		return
	}
	fn(p, data)
}

func (h *Host) dispatchAccess(sess *ctrlSession, from Peer, msg accessReqMsg) {
	h.handlersMu.RLock()
	fn := h.accessHandler
	h.handlersMu.RUnlock()
	if fn == nil {
		return
	}
	fn(from, msg.Note, msg.Token)
	_ = sess.sendJSON(frameAccessResp, accessRespMsg{Seq: msg.Seq})
}

func (h *Host) getControl(p PeerID) *ctrlSession {
	h.ctrlMu.Lock()
	sess := h.ctrlPeers[p]
	h.ctrlMu.Unlock()
	if sess == nil || sess.isClosed() {
		return nil
	}
	return sess
}

// detachPeerSessionLocked removes p's active control session (when it matches
// sess, or unconditionally when sess == nil) and atomically detaches p's
// inbound /mako/3 streams and cur-owned portState connections under ctrlMu ->
// inboundMu so a concurrently installed replacement session's streams are never
// reset by a retiring caller. Caller must hold h.ctrlMu.
func (h *Host) detachPeerSessionLocked(p PeerID, sess *ctrlSession) (*ctrlSession, map[*Stream]struct{}, []net.Conn) {
	cur := h.ctrlPeers[p]
	if cur == nil || (sess != nil && cur != sess) {
		return nil, nil, nil
	}
	delete(h.ctrlPeers, p)
	h.inboundMu.Lock()
	inboundSet := h.inbound[p]
	delete(h.inbound, p)
	var stateList []net.Conn
	if set := h.stateConns[p]; set != nil {
		for c, entry := range set {
			if entry.sess == cur {
				stateList = append(stateList, c)
				delete(set, c)
			}
		}
		if len(set) == 0 {
			delete(h.stateConns, p)
		}
	}
	h.inboundMu.Unlock()
	return cur, inboundSet, stateList
}

func (h *Host) closePeerSession(p PeerID, sess *ctrlSession) {
	h.ctrlMu.Lock()
	cur, inboundSet, stateList := h.detachPeerSessionLocked(p, sess)
	h.ctrlMu.Unlock()
	if cur == nil {
		return
	}
	cur.close()
	for s := range inboundSet {
		_ = s.Reset()
	}
	for _, c := range stateList {
		resetConn(c)
	}
}

func (h *Host) registerInbound(p PeerID, s *Stream) bool {
	h.inboundMu.Lock()
	if h.inboundClosed {
		h.inboundMu.Unlock()
		return false
	}
	set := h.inbound[p]
	if set == nil {
		set = map[*Stream]struct{}{}
		h.inbound[p] = set
	}
	set[s] = struct{}{}
	h.inboundMu.Unlock()
	return true
}

func (h *Host) unregisterInbound(p PeerID, s *Stream) {
	h.inboundMu.Lock()
	if set := h.inbound[p]; set != nil {
		delete(set, s)
		if len(set) == 0 {
			delete(h.inbound, p)
		}
	}
	h.inboundMu.Unlock()
}

func resetConn(c net.Conn) {
	if c == nil {
		return
	}
	if r, ok := c.(interface{ Reset() error }); ok {
		_ = r.Reset()
	} else {
		_ = c.Close()
	}
}

func (h *Host) registerStateConn(p PeerID, sess *ctrlSession, requireTrust bool, c net.Conn) bool {
	if sess == nil || sess.isClosed() {
		return false
	}
	h.inboundMu.Lock()
	if h.inboundClosed || sess.isClosed() {
		h.inboundMu.Unlock()
		return false
	}
	if h.stateConns == nil {
		h.stateConns = map[PeerID]map[net.Conn]stateConnEntry{}
	}
	set := h.stateConns[p]
	if set == nil {
		set = map[net.Conn]stateConnEntry{}
		h.stateConns[p] = set
	}
	set[c] = stateConnEntry{sess: sess, requireTrust: requireTrust}
	h.inboundMu.Unlock()
	return true
}

func (h *Host) unregisterStateConn(p PeerID, c net.Conn) {
	h.inboundMu.Lock()
	if set := h.stateConns[p]; set != nil {
		delete(set, c)
		if len(set) == 0 {
			delete(h.stateConns, p)
		}
	}
	h.inboundMu.Unlock()
}

func (h *Host) shutSessionStateConns(p PeerID, sess *ctrlSession) {
	h.inboundMu.Lock()
	var conns []net.Conn
	if set := h.stateConns[p]; set != nil {
		for c, entry := range set {
			if sess == nil || entry.sess == sess {
				conns = append(conns, c)
				delete(set, c)
			}
		}
		if len(set) == 0 {
			delete(h.stateConns, p)
		}
	}
	h.inboundMu.Unlock()
	for _, c := range conns {
		resetConn(c)
	}
}

func (h *Host) markStateConnTrusted(p PeerID, sess *ctrlSession, c net.Conn) bool {
	if sess == nil || sess.isClosed() {
		return false
	}
	h.inboundMu.Lock()
	if h.inboundClosed || sess.isClosed() {
		h.inboundMu.Unlock()
		return false
	}
	set := h.stateConns[p]
	entry, ok := set[c]
	if !ok || entry.sess != sess {
		h.inboundMu.Unlock()
		return false
	}
	entry.requireTrust = true
	set[c] = entry
	h.inboundMu.Unlock()
	return true
}

func (h *Host) shutTrusted(p PeerID) {
	h.inboundMu.Lock()
	set := h.inbound[p]
	delete(h.inbound, p)
	var conns []net.Conn
	if stateSet := h.stateConns[p]; stateSet != nil {
		for c, entry := range stateSet {
			if entry.requireTrust {
				conns = append(conns, c)
				delete(stateSet, c)
			}
		}
		if len(stateSet) == 0 {
			delete(h.stateConns, p)
		}
	}
	h.inboundMu.Unlock()
	for s := range set {
		_ = s.Reset()
	}
	for _, c := range conns {
		resetConn(c)
	}
}

func (h *Host) shutInbound(p PeerID) {
	h.inboundMu.Lock()
	set := h.inbound[p]
	delete(h.inbound, p)
	stateSet := h.stateConns[p]
	delete(h.stateConns, p)
	h.inboundMu.Unlock()
	for s := range set {
		_ = s.Reset()
	}
	for c := range stateSet {
		resetConn(c)
	}
}

func (h *Host) acceptControlLoop() {
	defer h.acceptWG.Done()
	for {
		conn, err := h.ctrlLn.Accept()
		if err != nil {
			return
		}
		h.sessionWG.Add(1)
		go func(c net.Conn) {
			defer h.sessionWG.Done()
			info, ok := ivnp.ConnInfo(c)
			if !ok {
				_ = c.Close()
				return
			}
			host, _, err := net.SplitHostPort(info.RemoteAddr.String())
			if err != nil {
				_ = c.Close()
				return
			}
			remote, err := ParsePeerID(host)
			if err != nil {
				_ = c.Close()
				return
			}
			if _, err := h.installControl(remote, c, false); err != nil {
				_ = c.Close()
			}
		}(conn)
	}
}

func (h *Host) acceptStateLoop() {
	defer h.acceptWG.Done()
	for {
		conn, err := h.stateLn.Accept()
		if err != nil {
			return
		}
		h.sessionWG.Add(1)
		go func(c net.Conn) {
			defer h.sessionWG.Done()
			h.handleStateConn(c)
		}(conn)
	}
}

func (h *Host) handleStateConn(conn net.Conn) {
	resetAndClose := func() { resetConn(conn) }
	info, ok := ivnp.ConnInfo(conn)
	if !ok {
		resetAndClose()
		return
	}
	host, _, err := net.SplitHostPort(info.RemoteAddr.String())
	if err != nil {
		resetAndClose()
		return
	}
	remote, err := ParsePeerID(host)
	if err != nil {
		resetAndClose()
		return
	}
	sess := h.getControl(remote)
	if sess == nil || sess.isClosed() {
		resetAndClose()
		return
	}
	// Bound concurrent inbound state streams per peer session separately from
	// handlerSem so portState traffic cannot starve frameAccessReq.
	select {
	case sess.stateSem <- struct{}{}:
		defer func() { <-sess.stateSem }()
	default:
		resetAndClose()
		return
	}
	if !h.registerStateConn(remote, sess, false, conn) {
		resetAndClose()
		return
	}
	defer func() {
		h.unregisterStateConn(remote, conn)
		_ = conn.Close()
	}()
	if h.getControl(remote) != sess || sess.isClosed() {
		resetAndClose()
		return
	}
	p, ok := h.trust.getForSession(remote, sess)
	if !ok {
		arrCtx, arrCancel := context.WithCancel(h.ctx)
		arrDone := make(chan struct{})
		go func() {
			select {
			case <-sess.closed:
				arrCancel()
			case <-arrDone:
			}
		}()
		_, _ = h.trust.arrived(arrCtx, remote)
		close(arrDone)
		arrCancel()
		p, ok = h.trust.getForSession(remote, sess)
	}
	if ok && !(p.Trusts || p.TrustedBy) {
		// A mid-session Reconsider() trust grant sends frameTrustFinal on
		// portControl right before dialing portState. If an inbound trust
		// re-introduction is already awaiting its frameTrustFinal on this
		// control session, wait briefly for it to apply before rejecting.
		if waitCh := sess.pendingTrustDone(); waitCh != nil {
			timer := time.NewTimer(500 * time.Millisecond)
			select {
			case <-waitCh:
			case <-sess.closed:
			case <-h.ctx.Done():
			case <-timer.C:
			}
			timer.Stop()
			p, ok = h.trust.getForSession(remote, sess)
		}
	}
	if !ok || !(p.Trusts || p.TrustedBy) || h.getControl(remote) != sess || sess.isClosed() {
		resetAndClose()
		return
	}
	if p.Trusts {
		if !h.markStateConnTrusted(remote, sess, conn) {
			resetAndClose()
			return
		}
		if cur, ok := h.trust.getForSession(remote, sess); !ok || !cur.Trusts || h.getControl(remote) != sess || sess.isClosed() {
			resetAndClose()
			return
		}
	}
	// Acquire the global state stream semaphore AFTER trust settles, isolating
	// locally trusted peers from untrusted (!Trusts && TrustedBy) peers so
	// unsettled or self-declared Sybils cannot exhaust trusted state delivery.
	globalSem := h.stateSem
	if !p.Trusts {
		globalSem = h.untrustedStateSem
	}
	if globalSem != nil {
		select {
		case globalSem <- struct{}{}:
			defer func() { <-globalSem }()
		default:
			resetAndClose()
			return
		}
	}
	limit := uint32(maxStateBytes)
	if !p.Trusts {
		limit = maxUntrustedStateBytes
	}
	_ = conn.SetReadDeadline(time.Now().Add(trustTimeout))
	var hdr [12]byte
	if _, err := io.ReadFull(conn, hdr[:]); err != nil {
		return
	}
	seq := binary.BigEndian.Uint64(hdr[0:8])
	size := binary.BigEndian.Uint32(hdr[8:12])
	if size > limit {
		resetAndClose()
		return
	}
	var payload []byte
	if size > 0 {
		if p.Trusts {
			_ = conn.SetReadDeadline(time.Now().Add(trustedStateReadTimeout))
		}
		// Read progressively without eager make([]byte, size) so a 12-byte
		// header cannot trigger an 8 MiB pre-allocation DoS.
		var buf bytes.Buffer
		if _, err := io.Copy(&buf, io.LimitReader(conn, int64(size))); err != nil {
			return
		}
		if uint64(buf.Len()) != uint64(size) {
			return
		}
		payload = buf.Bytes()
	}
	if h.getControl(remote) != sess || sess.isClosed() {
		resetAndClose()
		return
	}
	p, ok = h.trust.getForSession(remote, sess)
	if !ok || !(p.Trusts || p.TrustedBy) {
		resetAndClose()
		return
	}
	if !p.Trusts && uint64(len(payload)) > maxUntrustedStateBytes {
		resetAndClose()
		return
	}
	sess.enqueueState(stateEnvelope{seq: seq, data: payload})
}

func (h *Host) acceptMakoLoop() {
	defer h.acceptWG.Done()
	for {
		conn, err := h.makoLn.Accept()
		if err != nil {
			return
		}
		h.sessionWG.Add(1)
		go func(c net.Conn) {
			defer h.sessionWG.Done()
			h.handleMakoConn(c)
		}(conn)
	}
}

func (h *Host) handleMakoConn(conn net.Conn) {
	info, ok := ivnp.ConnInfo(conn)
	if !ok {
		_ = conn.Close()
		return
	}
	host, _, err := net.SplitHostPort(info.RemoteAddr.String())
	if err != nil {
		_ = conn.Close()
		return
	}
	remote, err := ParsePeerID(host)
	if err != nil {
		_ = conn.Close()
		return
	}
	s := &Stream{Conn: conn, remote: remote}
	s.onClose = func() { h.unregisterInbound(remote, s) }
	if h.getControl(remote) == nil {
		_ = s.Reset()
		return
	}
	if p, ok := h.trust.arrived(h.ctx, remote); !ok || !p.Trusts {
		_ = s.Reset()
		return
	}
	h.handlersMu.RLock()
	fn := h.streamHandler
	h.handlersMu.RUnlock()
	if fn == nil {
		_ = s.Reset()
		return
	}
	if !h.registerInbound(remote, s) {
		_ = s.Reset()
		return
	}
	// Re-check trust and control session after registration so a concurrent
	// revoke or control drop cannot race past shutInbound.
	if h.getControl(remote) == nil || !h.trust.trusts(remote) {
		_ = s.Reset()
		return
	}
	fn(s)
}

// AddrsAt returns the host:port address for ip and port.
func AddrsAt(ip string, port int) []string {
	return []string{net.JoinHostPort(ip, strconv.Itoa(port))}
}

// AddrsOf validates addr (host:port) and returns its normalized host:port slice.
func AddrsOf(addr string) ([]string, error) {
	host, p, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return nil, err
	}
	port, err := strconv.Atoi(p)
	if err != nil || port < 0 || port > 65535 {
		return nil, fmt.Errorf("p2p: invalid port in %q", addr)
	}
	return []string{net.JoinHostPort(host, strconv.Itoa(port))}, nil
}
