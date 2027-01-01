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
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/netip"
	"os"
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

	"github.com/ironpark/mako/internal/mesh/knownnodes"
	"github.com/ironpark/mako/internal/mesh/meshstate"
	"github.com/ironpark/mako/internal/wire/mux"
)

const (
	// portMako carries legacy per-request Mako protocol streams (/mako/3).
	portMako = 4243
	// portControl carries the persistent framed control stream (trust, access, keepalive).
	portControl = 4244
	// portState carries dedicated NodeState push streams so large snapshots cannot
	// disrupt or disconnect the persistent portControl session.
	portState = 4245
	// portMakoMux carries persistent multiplexed Mako protocol lanes (LaneControl
	// and LaneBulk) for peers advertising intro.MuxStreams; see mux.go.
	portMakoMux = 4246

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

	// goodbyeTimeout bounds how long a host that closes waits for a peer to
	// have heard so.
	goodbyeTimeout = time.Second

	// preferredDialGrace is how long a dial that wins the simultaneous-dial
	// tie-break may still complete after an inbound session settled first,
	// and how long a session the peer superseded holds its place meanwhile.
	preferredDialGrace = 2 * time.Second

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

	// maxPendingInboundControl bounds concurrent candidate inbound control
	// connections per peer waiting for their opening frameTrustIntro while an
	// active control session already exists for that peer.
	maxPendingInboundControl = 4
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

// Stream is an authenticated bidirectional Mako protocol stream over IVNP
// (either a direct IVNP stream or a logical stream over a multiplexed lane).
type Stream struct {
	net.Conn
	remote    PeerID
	onClose   func()
	onReset   atomic.Pointer[func()]
	closeOnce sync.Once
	reset     atomic.Bool // by this end, as when the peer's link went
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

// CloseRead stops reading from the stream when supported.
func (s *Stream) CloseRead() error {
	if cr, ok := s.Conn.(interface{ CloseRead() error }); ok {
		return cr.CloseRead()
	}
	return nil
}

// Read reads from the stream. One that is reset reads ErrReset, whichever
// end reset it.
func (s *Stream) Read(b []byte) (int, error) {
	n, err := s.Conn.Read(b)
	return n, s.resetErr(err)
}

// Write writes to the stream, failing with ErrReset as Read does.
func (s *Stream) Write(b []byte) (int, error) {
	n, err := s.Conn.Write(b)
	return n, s.resetErr(err)
}

func (s *Stream) resetErr(err error) error {
	if errors.Is(err, mux.ErrStreamReset) {
		return ErrReset
	}
	if errors.Is(err, net.ErrClosed) && s.reset.Load() {
		return ErrReset
	}
	return err
}

// setOnReset installs a hook invoked when Reset is called (e.g., to cascade
// an abortive reset to a mux.Session hosted on this carrier stream).
func (s *Stream) setOnReset(fn func()) {
	s.onReset.Store(&fn)
}

// Reset abortively tears down the stream with FlagReset so the peer observes ErrReset.
func (s *Stream) Reset() error {
	s.reset.Store(true)
	if fn := s.onReset.Swap(nil); fn != nil && *fn != nil {
		(*fn)()
	}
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
	// Known says which peer is which node; nil has the host keep its own.
	Known *knownnodes.Book
	Peers []string // the peers configured; see SetConfigured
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
	dialAllFunc           func(context.Context, string) (net.Conn, error)

	admittedLANMu  sync.RWMutex
	admittedLANIPs map[netip.Addr]struct{}

	// meshRouterInfo is the RouterInfo last written to config.MeshRouterFile,
	// under meshFileMu, which keeps writes of the file one at a time.
	meshFileMu     sync.Mutex
	meshRouterInfo []byte

	makoLn          net.Listener
	muxLn           net.Listener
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
	ctrlPending map[PeerID]int // inbound candidates waiting for initial frameTrustIntro
	ctrlChanged chan struct{}  // closed and replaced whenever ctrlPeers gains a session
	ctrlDialing map[PeerID]*ctrlDialAttempt
	hintProbing map[PeerID]*hintProbeFlight
	peerHints   map[PeerID]string // peer ID -> last probed local host:port hint
	peerHintGen map[PeerID]uint64 // peer ID -> monotonic count of successful LAN RouterInfo imports

	inboundMu     sync.Mutex // guards outbound too
	inboundClosed bool
	inbound       map[PeerID]map[*Stream]struct{}
	outbound      map[PeerID]map[*Stream]struct{} // streams this host opened
	stateConns    map[PeerID]map[net.Conn]stateConnEntry

	muxMu      sync.Mutex
	muxClosed  bool
	muxOut     map[muxLaneKey]*muxLane
	muxDialing map[muxLaneKey]*muxDialAttempt
	muxInCount map[PeerID]int
	muxWG      sync.WaitGroup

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
		peerHintGen:       map[PeerID]uint64{},
		inbound:           map[PeerID]map[*Stream]struct{}{},
		outbound:          map[PeerID]map[*Stream]struct{}{},
		stateConns:        map[PeerID]map[net.Conn]stateConnEntry{},
		muxOut:            map[muxLaneKey]*muxLane{},
		muxDialing:        map[muxLaneKey]*muxDialAttempt{},
		muxInCount:        map[PeerID]int{},
		stateSem:          make(chan struct{}, maxGlobalStateStreams),
		untrustedStateSem: make(chan struct{}, maxUntrustedGlobalStateStreams),
		ctx:               hostCtx,
		cancel:            hostCancel,
		done:              make(chan struct{}),
		watchDone:         make(chan struct{}),
		trust: newTrust(
			NewKeys(cfg.Dir),
			NewSSHKeys(cfg.SSHAuthorizedKeys),
			intro{Node: cfg.Node, Name: cfg.Name, OS: runtime.GOOS, Arch: runtime.GOARCH, KeepsStates: true, MuxStreams: true},
			cfg.Owner,
			log,
		),
	}
	h.trust.host = h
	if cfg.Known != nil {
		h.trust.know(cfg.Known)
	}
	h.trust.known.SetSelf(localID.String(), cfg.Node, cfg.Name)
	h.trust.known.SetConfigured(configuredIDs(cfg.Peers))
	if cfg.Dir != "" {
		h.trust.known.Open(cfg.Dir)
	}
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

	muxLn, err := dest.ListenStream(ctx, ":"+strconv.Itoa(portMakoMux))
	if err != nil {
		cleanupAll()
		return nil, fmt.Errorf("listen mako mux stream: %w", err)
	}
	cleanupOnErr = append(cleanupOnErr, func() { _ = muxLn.Close() })
	h.muxLn = muxLn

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

	h.acceptWG.Add(4)
	go h.acceptMakoLoop()
	go h.acceptMakoMuxLoop()
	go h.acceptControlLoop()
	go h.acceptStateLoop()
	go h.watch()
	return h, nil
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
		if h.muxLn != nil {
			_ = h.muxLn.Close()
		}
		if h.ctrlLn != nil {
			_ = h.ctrlLn.Close()
		}
		if h.stateLn != nil {
			_ = h.stateLn.Close()
		}
		h.acceptWG.Wait()
		h.closeMuxLanes()

		h.ctrlMu.Lock()
		h.ctrlClosed = true
		sessions := make([]*ctrlSession, 0, len(h.ctrlPeers))
		for _, s := range h.ctrlPeers {
			sessions = append(sessions, s)
		}
		clear(h.ctrlPeers)
		h.ctrlMu.Unlock()
		var goodbyes sync.WaitGroup
		for _, s := range sessions {
			goodbyes.Go(s.leave)
		}
		goodbyes.Wait()

		h.inboundMu.Lock()
		h.inboundClosed = true
		var streams []*Stream
		for _, peers := range []map[PeerID]map[*Stream]struct{}{h.inbound, h.outbound} {
			for _, set := range peers {
				streams = slices.AppendSeq(streams, maps.Keys(set))
			}
			clear(peers)
		}
		var stateStreams []net.Conn
		for _, set := range h.stateConns {
			for c := range set {
				stateStreams = append(stateStreams, c)
			}
		}
		clear(h.stateConns)
		h.inboundMu.Unlock()
		for _, s := range streams {
			_ = s.Close()
		}
		for _, c := range stateStreams {
			resetConn(c)
		}
		if h.trust != nil {
			h.trust.known.Close()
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
		h.muxWG.Wait()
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
	node := h.trust.self.Node
	h.trust.mu.Unlock()
	h.trust.known.SetSelf(h.id.String(), node, name)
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

// OpenStage is how far opening a stream to a peer got.
type OpenStage string

const (
	// StageLink is reaching the peer at all: the control session to it.
	StageLink OpenStage = "link"
	// StageTrust is the two saying who they are over that session.
	StageTrust OpenStage = "trust"
	// StageStream is opening the stream itself over a link that stands.
	StageStream OpenStage = "stream"
)

// OpenError is a stream that could not be opened to a peer, and the stage
// it failed at: which says what to look at, a peer that is off or a link
// that only looks alive, where the cause alone, most often a deadline that
// passed, says nothing of it.
type OpenError struct {
	Stage OpenStage
	Err   error
}

func (e *OpenError) Error() string {
	switch e.Stage {
	case StageLink:
		return "p2p: no link to the peer: " + e.Err.Error()
	case StageTrust:
		return "p2p: the peer did not introduce itself: " + e.Err.Error()
	default:
		return "p2p: no stream to the peer: " + e.Err.Error()
	}
}

func (e *OpenError) Unwrap() error { return e.Err }

// OpenNode is Open to the peer id as the node: a peer that does not go by
// that node ID is asked nothing, and returns ErrNotNode.
func (h *Host) OpenNode(ctx context.Context, node, id string, addrs []string) (*Stream, error) {
	return h.OpenNodeLane(ctx, node, id, addrs, LaneControl)
}

// OpenNodeLane is OpenNode on the given traffic lane (LaneControl or LaneBulk).
func (h *Host) OpenNodeLane(ctx context.Context, node, id string, addrs []string, lane Lane) (*Stream, error) {
	p, stage, err := h.linkStaged(ctx, id, addrs)
	if err != nil {
		return nil, &OpenError{Stage: stage, Err: err}
	}
	if p.Node == "" || p.Node != node {
		return nil, ErrNotNode
	}
	return h.openLaneTo(ctx, p, lane)
}

// Open opens a mako protocol stream to peer id on LaneControl, importing any
// local host:port hints in addrs first if needed. A peer that does not let this
// host in returns ErrNotTrusted, and one a stream could not be opened to an
// OpenError. The stream is reset when the link to the peer goes: nothing
// else ends a read from a peer that is no longer there.
func (h *Host) Open(ctx context.Context, id string, addrs []string) (*Stream, error) {
	return h.OpenLane(ctx, id, addrs, LaneControl)
}

// OpenLane opens a mako protocol stream to peer id on the given traffic lane.
func (h *Host) OpenLane(ctx context.Context, id string, addrs []string, lane Lane) (*Stream, error) {
	p, stage, err := h.linkStaged(ctx, id, addrs)
	if err != nil {
		return nil, &OpenError{Stage: stage, Err: err}
	}
	return h.openLaneTo(ctx, p, lane)
}

// openLaneTo opens a mako protocol stream to the linked peer p, using a
// persistent multiplexed lane when p advertises MuxStreams and falling back to
// a direct portMako stream for older peers.
func (h *Host) openLaneTo(ctx context.Context, p Peer, lane Lane) (*Stream, error) {
	if !p.TrustedBy {
		return nil, ErrNotTrusted
	}
	if p.MuxStreams {
		return h.openMuxStream(ctx, p, lane)
	}
	return h.openDirectTo(ctx, p)
}

// openDirectTo opens a dedicated per-request IVNP stream on portMako.
func (h *Host) openDirectTo(ctx context.Context, p Peer) (*Stream, error) {
	conn, err := h.dialPeerStream(ctx, p.ID, portMako)
	if err != nil {
		return nil, &OpenError{Stage: StageStream, Err: err}
	}
	s := &Stream{Conn: conn, remote: p.ID}
	s.onClose = func() { h.unregisterStream(h.outbound, p.ID, s) }
	// The link may have gone before the stream was kept to be reset with it.
	if !h.registerStream(h.outbound, p.ID, s) || h.liveControl(ctx, p.ID) == nil {
		_ = s.Reset()
		return nil, &OpenError{Stage: StageStream, Err: errGone}
	}
	return s, nil
}

// Follow a working LAN control path before racing all networks for every
// request. A one-leg schedule still allows the stream to migrate later.
// Only stream establishment may be repeated, never an RPC or its payload.
//
// A stream that cannot be opened over a link that stands asks the link to
// prove it does (requestProbe): a link whose other end is gone, as after a
// sleep or a change of network, still looks up until its next keepalive
// goes unanswered, and every request meanwhile waits out its whole bound.
// Asked now, a dead one is closed within revalidateProbeTimeout and linked
// anew; one that answers is left as it is. A stream its asker gave up says
// nothing of the link, and asks nothing of it.
func (h *Host) dialPeerStream(ctx context.Context, id PeerID, port int) (net.Conn, error) {
	addr := net.JoinHostPort(id.String(), strconv.Itoa(port))
	sess := h.getControl(id)
	prove := func() {
		if !errors.Is(ctx.Err(), context.Canceled) {
			sess.requestProbe()
		}
	}
	if sess != nil {
		if info, ok := ivnp.ConnInfo(sess.conn); ok && info.Network == lanNetworkName {
			local, cancel := context.WithTimeout(ctx, lanStreamTimeout)
			conn, err := h.dialLegs(local, id, []ivnp.DialLeg{{Network: lanNetworkName}}, addr)
			cancel()
			if err == nil {
				return conn, nil
			}
			prove()
			if ctx.Err() != nil {
				return nil, err
			}
			h.logger().Debug("LAN stream dial failed, trying all networks", "peer", id, "port", port, "err", err)
		}
	}
	conn, err := h.dialAll(ctx, addr)
	if err != nil {
		prove()
	}
	return conn, err
}

// dialAll opens a stream to addr over whichever network gets there first.
func (h *Host) dialAll(ctx context.Context, addr string) (net.Conn, error) {
	if h.dialAllFunc != nil {
		return h.dialAllFunc(ctx, addr)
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

// SendState sends st to peer id over a dedicated portState stream stamped
// with a monotonic Host-level sequence number so oversized or timed-out
// snapshots never disrupt portControl. It goes as a patch from the last state
// the peer said it has, whole when there is none, and SendState returns once
// the peer has answered, or gives no answer. One that says nothing the peer
// has not heard does not go; see statekeep.go.
func (h *Host) SendState(ctx context.Context, id PeerID, st *meshstate.State) error {
	return h.SendStateFor(ctx, id, false, st)
}

// SendStateFor sends st over portState, additionally enforcing that local
// trust (Trusts) still holds across dial, registration, write, and retry when
// requireTrust is true (private workspace/session snapshots).
func (h *Host) SendStateFor(ctx context.Context, id PeerID, requireTrust bool, st *meshstate.State) error {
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
	peer, _ := h.trust.get(id)
	if peer.KeepsStates && sess.quiet(st) {
		return nil
	}
	seq := h.nextStateSeq()

	sendOnce := func(base uint64, packed []byte) (uint64, error) {
		if len(packed) > maxStateBytes {
			return 0, fmt.Errorf("p2p: state payload of %d bytes exceeds limit %d", len(packed), maxStateBytes)
		}
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		if h.getControl(id) != sess || sess.isClosed() {
			return 0, errGone
		}
		if !stateAllowed() {
			return 0, ErrNotTrusted
		}
		if answer, sent := h.sendKept(ctx, id, sess, requireTrust, seq, base, packed); sent {
			return answer, nil
		}
		if ctx.Err() != nil {
			return 0, ctx.Err()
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
				return 0, errGone
			}
			return 0, err
		}
		if !h.registerStateConn(id, sess, requireTrust, conn) {
			resetConn(conn)
			return 0, errGone
		}
		stopCtx := context.AfterFunc(ctx, func() { resetConn(conn) })
		kept := false
		defer func() {
			if stopCtx(); !kept {
				h.unregisterStateConn(id, conn)
				_ = conn.Close()
			}
		}()
		if ctx.Err() != nil {
			resetConn(conn)
			return 0, ctx.Err()
		}
		if h.getControl(id) != sess || sess.isClosed() {
			resetConn(conn)
			return 0, errGone
		}
		if !stateAllowed() {
			resetConn(conn)
			return 0, ErrNotTrusted
		}
		answer, answered, err := exchangeState(ctx, conn, seq, base, packed, !peer.KeepsStates)
		kept = peer.KeepsStates && err == nil && answered && stopCtx() && sess.keepOut(conn)
		return answer, err
	}

	send := func(base uint64, packed []byte) (uint64, error) {
		answer, err := sendOnce(base, packed)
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
				answer, err = sendOnce(base, packed)
			case <-sess.closed:
				timer.Stop()
				return answer, errGone
			case <-ctx.Done():
				timer.Stop()
				return 0, ctx.Err()
			}
		}
		return answer, err
	}

	var answer uint64
	var err error
	last := sess.sentLast()
	patch := st.Patch(last.state)
	if patch != nil {
		answer, err = send(last.seq, patch)
	}
	if patch == nil || err == nil && answer < seq { // it has not the state the patch is from
		answer, err = send(0, st.Whole())
	}
	if err != nil {
		answer = 0
	}
	sess.answered(seq, st, answer)
	return err
}

// SetConfigured says which peers the configuration names, as it has them in
// its peers: those named by their peer ID have the user's word for them; see
// knownnodes.
func (h *Host) SetConfigured(specs []string) {
	if h == nil || h.trust == nil {
		return
	}
	h.trust.known.SetConfigured(configuredIDs(specs))
	h.trust.reclaim()
}

func configuredIDs(specs []string) []string {
	var ids []string
	for _, spec := range specs {
		if id, _, ok := ParsePeerSpec(spec); ok {
			ids = append(ids, id.String())
		}
	}
	return ids
}

// RequestAccess asks peer id to let this host in, with note and optional
// pairing token, returning how the two stand after. Asking is the user's
// choice of the peer as the node it says it is; it fails if that node is
// known by another key.
func (h *Host) RequestAccess(ctx context.Context, id string, addrs []string, note, token string) (Peer, error) {
	p, err := h.linkTo(ctx, id, addrs)
	if err != nil {
		return Peer{}, err
	}
	sess := h.getControl(p.ID)
	if sess == nil {
		return Peer{}, errGone
	}
	if err := h.trust.choose(p.ID, token != ""); err != nil {
		return Peer{}, err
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
