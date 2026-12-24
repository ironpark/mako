package p2p

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"path/filepath"
	"time"

	"gosuda.org/ivnp"
	"gosuda.org/ivnp/controlplane"
	"gosuda.org/ivnp/dataplane"
	"gosuda.org/ivnp/foundation"

	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/pkg/fsutil"
)

// MeshConfig is a self-hosted dedicated IVNP network the host joins
// (config.Mesh with its files read).
type MeshConfig struct {
	// NetID is the mesh's 1-byte network ID.
	NetID uint32
	// ReseedURLs are the mesh's SU3 reseed endpoints and ReseedCerts the
	// certificates that sign their bundles.
	ReseedURLs  []string
	ReseedCerts [][]byte
	// RouterInfos are the signed RouterInfos of the mesh's bootstrap and
	// floodfill nodes, seeded into its NetDB at start, and Unreadable the
	// floodfill files left out for want of one that can be read now.
	RouterInfos [][]byte
	Unreadable  []error
	// SeedIndex is each RouterInfo's place in p2p.mesh.floodfills, for
	// what is said of it; nil when they are in their places.
	SeedIndex []int
	// Allowlist admits only AllowRouters and the RouterInfos' routers to
	// transport sessions on the mesh; false admits every router of NetID.
	Allowlist    bool
	AllowRouters []ivnp.Hash
	// Advertise is the address other nodes reach this one at, when set.
	Advertise netip.AddrPort
	// Exclusive leaves the public ivnp_net and i2p overlays off.
	Exclusive bool
}

// network is the mesh's network handle, which IVNP keeps its router
// identity under.
func (m *MeshConfig) network() string { return config.Mesh{NetID: int(m.NetID)}.NetworkName() }

// MeshConfigFrom reads the files p.Mesh names into a MeshConfig, or nil when
// the mesh is off.
func MeshConfigFrom(p config.P2P) (*MeshConfig, error) {
	m := p.Mesh
	if !m.Enabled() {
		return nil, nil
	}
	if err := p.ValidateMesh(); err != nil {
		return nil, err
	}
	// Certificates are read only for reseed URLs to check: a mesh that
	// seeds from floodfills alone does not fail on one left listed.
	var certs [][]byte
	if len(m.ReseedURLs) > 0 {
		var err error
		if certs, err = m.LoadReseedCerts(); err != nil {
			return nil, err
		}
		// Checked as IVNP checks them, to name the file at fault. IVNP
		// keys signers by name, so two certificates of one name and two
		// keys would leave only the last key to check bundles by.
		byName := map[string]int{}
		var keys [][]byte
		for i, cert := range certs {
			name, signer, err := controlplane.ReseedParseSU3SignerCertificate(cert, time.Now())
			if err != nil {
				return nil, fmt.Errorf("p2p.mesh.reseed_certs %q: not a current RSA-4096 SU3 signer certificate: %w", m.ReseedCerts[i], err)
			}
			keys = append(keys, signer.PublicKey)
			if j, ok := byName[name]; ok && !bytes.Equal(keys[j], signer.PublicKey) {
				return nil, fmt.Errorf("p2p.mesh.reseed_certs %q and %q: two keys sign as %q; give each reseed server its own -signer-id", m.ReseedCerts[j], m.ReseedCerts[i], name)
			}
			byName[name] = i
		}
	}
	loaded, unreadable, err := m.LoadFloodfills()
	if err != nil {
		return nil, err
	}
	// A seed of another mesh, or one tampered with, is a mistake in the
	// configuration, found now, before the host is started on it. A file
	// that parses as no RouterInfo was likely caught half written, and is
	// left out as a file that cannot be read now.
	infos := make([][]byte, 0, len(loaded))
	var seedIndex []int
	for _, f := range loaded {
		ri, err := foundation.NetworkDatabaseParseRouterInfo(f.RouterInfo)
		if err != nil {
			if f.FromFile {
				unreadable = append(unreadable, fmt.Errorf("p2p.mesh.floodfills[%d] %s: not a whole RouterInfo: %w", f.Index, f.Entry, err))
				continue
			}
			return nil, fmt.Errorf("p2p.mesh.floodfills[%d]: parse RouterInfo: %w", f.Index, err)
		}
		if err := checkSeed(ri, uint32(m.NetID)); err != nil {
			// A file of another mesh is one a node rewrites, as while a team
			// moves its mesh to another network ID: left out like a file not
			// yet synced. A signature that fails is no such passing state.
			var other *otherMeshError
			if f.FromFile && errors.As(err, &other) {
				unreadable = append(unreadable, fmt.Errorf("p2p.mesh.floodfills[%d] %s: %w", f.Index, f.Entry, err))
				continue
			}
			if f.FromFile {
				return nil, fmt.Errorf("p2p.mesh.floodfills[%d] %s: %w", f.Index, f.Entry, err)
			}
			return nil, fmt.Errorf("p2p.mesh.floodfills[%d]: %w", f.Index, err)
		}
		infos = append(infos, f.RouterInfo)
		seedIndex = append(seedIndex, f.Index)
	}
	hashes, err := m.RouterHashes()
	if err != nil {
		return nil, err
	}
	advertise, err := m.AdvertiseAddr()
	if err != nil {
		return nil, err
	}
	allow := make([]ivnp.Hash, 0, len(hashes))
	for _, h := range hashes {
		allow = append(allow, ivnp.Hash(h))
	}
	return &MeshConfig{
		NetID:        uint32(m.NetID),
		ReseedURLs:   append([]string(nil), m.ReseedURLs...),
		ReseedCerts:  certs,
		RouterInfos:  infos,
		Unreadable:   unreadable,
		SeedIndex:    seedIndex,
		Allowlist:    m.AdmissionPolicy() == config.MeshAdmissionAllowlist,
		AllowRouters: allow,
		Advertise:    advertise,
		Exclusive:    m.Exclusive,
	}, nil
}

// IVNP refuses to start on a seed RouterInfo published more than
// seedMaxAge ago or more than seedMaxFuture ahead; mesh seeds are held to a
// few minutes less, so that one does not lapse between the check and the
// router's start.
const (
	seedMaxAge    = 90*time.Minute - 5*time.Minute
	seedMaxFuture = 2 * time.Minute
)

// meshSeeds are the seed RouterInfos a mesh starts with.
type meshSeeds struct {
	// fresh are those IVNP will take now, and routers the routers of all of
	// them, which the mesh's allowlist admits whether or not their
	// RouterInfos have lapsed: a router keeps its identity.
	fresh   [][]byte
	routers []ivnp.Hash
	// lapsed indexes the RouterInfos too old, or too far ahead, to seed,
	// and unreachable those with no NTCP2 or SSU2 address to dial: a
	// mobile node's, or one written before its router knew its address.
	lapsed, unreachable []int
}

// checkSeed checks a seed RouterInfo's signature and netId.
func checkSeed(ri foundation.NetworkDatabaseRouterInfo, netID uint32) error {
	if ok, err := ri.Verify(); err != nil || !ok {
		return errors.New("the RouterInfo's signature does not verify")
	}
	id, err := ri.NetID()
	if err != nil {
		return err
	}
	if id != netID {
		return &otherMeshError{id: id, want: netID}
	}
	return nil
}

// otherMeshError is a seed RouterInfo of another mesh than the one joined.
type otherMeshError struct{ id, want uint32 }

func (e *otherMeshError) Error() string {
	return fmt.Sprintf("the RouterInfo is of network %d, not %d", e.id, e.want)
}

// seedError is a seed's mistake, said of its place among the RouterInfos.
type seedError struct {
	i   int
	err error
}

func (e *seedError) Error() string { return fmt.Sprintf("p2p.mesh.floodfills[%d]: %v", e.i, e.err) }
func (e *seedError) Unwrap() error { return e.err }

// verifyMeshRouterInfos checks each seed RouterInfo's signature and netId,
// which a mistake in the configuration fails, and sorts out those IVNP
// would refuse to start on: those whose publication has lapsed, which the
// passing of time does, and those with no address to dial.
func verifyMeshRouterInfos(netID uint32, infos [][]byte, now time.Time) (meshSeeds, error) {
	var out meshSeeds
	nowMillis := uint64(now.UnixMilli())
	for i, raw := range infos {
		ri, err := foundation.NetworkDatabaseParseRouterInfo(raw)
		if err != nil {
			return out, &seedError{i, fmt.Errorf("parse RouterInfo: %w", err)}
		}
		if err := checkSeed(ri, netID); err != nil {
			return out, &seedError{i, err}
		}
		out.routers = append(out.routers, ri.Hash())
		published := ri.Published
		if (published <= nowMillis && nowMillis-published > uint64(seedMaxAge.Milliseconds())) ||
			(published > nowMillis && published-nowMillis > uint64(seedMaxFuture.Milliseconds())) {
			out.lapsed = append(out.lapsed, i)
			continue
		}
		if !dataplane.RouterNTCP2PeerCapable(ri, nowMillis) && !dataplane.RouterSSU2PeerCapable(ri, nowMillis/1000) {
			out.unreachable = append(out.unreachable, i)
			continue
		}
		out.fresh = append(out.fresh, raw)
	}
	return out, nil
}

// meshAdmission is the mesh's transport admission policy: nil for an open
// mesh, and otherwise an allowlist of the configured routers and the seed
// RouterInfos' routers, which a node must reach to bootstrap.
func meshAdmission(m *MeshConfig, seeds []ivnp.Hash) ivnp.PeerAdmissionFunc {
	if !m.Allowlist {
		return nil
	}
	allow := make([]ivnp.Hash, 0, len(m.AllowRouters)+len(seeds))
	allow = append(allow, m.AllowRouters...)
	allow = append(allow, seeds...)
	return ivnp.AdmitPeers(allow...)
}

// meshNetwork builds the dedicated mesh's network context. listen holds
// the options that place its listeners, as for the other overlays, and
// bind is the explicit p2p.listen address, if any.
func (h *Host) meshNetwork(m *MeshConfig, listen []ivnp.NetworkOption, bind netip.AddrPort) (ivnp.NetworkConfig, error) {
	cfg := h.cfg
	// Said of the floodfills by their places in the configuration.
	places := func(idx []int) []int {
		if len(m.SeedIndex) != len(m.RouterInfos) {
			return idx
		}
		out := make([]int, len(idx))
		for i, j := range idx {
			out[i] = m.SeedIndex[j]
		}
		return out
	}
	seeds, err := verifyMeshRouterInfos(m.NetID, m.RouterInfos, time.Now())
	if se, ok := err.(*seedError); ok {
		return ivnp.NetworkConfig{}, fmt.Errorf("p2p.mesh.floodfills[%d]: %w", places([]int{se.i})[0], se.err)
	}
	if err != nil {
		return ivnp.NetworkConfig{}, err
	}
	for _, err := range m.Unreadable {
		h.log.Warn("leaving out a floodfill file that cannot be read now; on an allowlist, its router is admitted only if allow_routers names it", "err", err)
	}
	if len(seeds.lapsed) > 0 {
		// A lapsed seed would keep IVNP from starting at all. Start on the
		// rest and the reseed servers.
		h.log.Warn("leaving out floodfill RouterInfos published more than 85 minutes ago, or over 2 minutes ahead of this clock; give the nodes a current mesh-router.json of theirs, check the clocks, or use reseed_urls",
			"floodfills", places(seeds.lapsed), "max_age", seedMaxAge)
	}
	if len(seeds.unreachable) > 0 {
		h.log.Warn("leaving out floodfill RouterInfos with no address to dial; a bootstrap node needs p2p.listen, and p2p.mesh.advertise unless it listens on its own reachable IP",
			"floodfills", places(seeds.unreachable))
	}
	// A team mesh is 2 to 20 nodes: ready as soon as it knows one other
	// router, rather than the dedicated preset's two, so that a single
	// floodfill bootstraps it. With a floodfill quorum of one besides, IVNP
	// has a floodfill answer lookups of its own destination, which in a mesh
	// of two no other node could: the bootstrap node would be unreachable.
	opts := []ivnp.NetworkOption{
		ivnp.WithNetDBConfig(ivnp.NetDBConfig{MinRouters: 1, LeaseSetFloodfillK: 1}),
	}
	if h.allowLoopback {
		// Loopback test meshes share one address: no subnet quotas or hop
		// IP diversity.
		opts = append(opts, ivnp.WithBucketSubnetQuota(0), ivnp.WithIPRestriction(0))
	}
	if cfg.Mobile {
		// As on ivnp_net: the client profile's slow exploration and small
		// pools spare a phone's battery.
		opts = append(opts,
			ivnp.WithNetworkProfile(ivnp.NetworkProfileClient),
			ivnp.WithParticipation(ivnp.ParticipationClient),
			ivnp.WithOutboundOnly(),
		)
	} else {
		// Every desktop node of a mesh is a floodfill and relays for the
		// others: a closed network has no one else to.
		opts = append(opts, ivnp.WithParticipation(ivnp.ParticipationContributor))
		opts = append(opts, listen...)
		// A node's RouterInfo carries the address the others dial: the
		// one configured, else p2p.listen's when it names one IP, else
		// what NAT-PMP or UPnP finds. A floodfill needs one of the first
		// two for its RouterInfo to be worth seeding.
		switch {
		case m.Advertise.IsValid():
			opts = append(opts, ivnp.WithAdvertise(m.Advertise))
		case bind.IsValid() && config.AdvertisableAddr(bind.Addr()):
			opts = append(opts, ivnp.WithAdvertise(bind))
		case !cfg.NoNAT:
			opts = append(opts, ivnp.WithAutoNAT())
		}
	}
	if len(m.ReseedURLs) > 0 {
		opts = append(opts,
			ivnp.WithReseedURLs(m.ReseedURLs...),
			ivnp.WithTrustedReseedCerts(m.ReseedCerts...),
		)
	} else {
		opts = append(opts, ivnp.WithDisableReseed())
	}
	if len(seeds.fresh) > 0 {
		opts = append(opts, ivnp.WithPeerSeeds(seeds.fresh...))
	}
	if m.Allowlist && len(m.AllowRouters)+len(seeds.routers) == 0 {
		h.log.Error("the mesh's allowlist admits no router: allow_routers is empty and no floodfill could be read")
	}
	if admit := meshAdmission(m, seeds.routers); admit != nil {
		opts = append(opts, ivnp.WithPeerAdmission(admit))
	}
	netCfg := ivnp.NewDedicatedNetwork(m.network(), m.NetID, opts...)
	if cfg.Mobile {
		applyMobileClientCaps(&netCfg)
	} else {
		applyDesktopKeepalives(&netCfg)
	}
	return netCfg, nil
}

// MeshRouterInfo is the local router's identity hash and signed RouterInfo
// on the dedicated mesh.
func (h *Host) MeshRouterInfo() (ivnp.Hash, []byte, error) {
	m := h.cfg.Mesh
	router := h.routerPtr.Load()
	if m == nil || router == nil {
		return ivnp.Hash{}, nil, errors.New("p2p: no dedicated mesh")
	}
	raw, err := router.ExportLocalRouterInfo(m.network())
	if err != nil {
		return ivnp.Hash{}, nil, err
	}
	ri, err := foundation.NetworkDatabaseParseRouterInfo(raw)
	if err != nil {
		return ivnp.Hash{}, nil, err
	}
	return ri.Hash(), raw, nil
}

// writeMeshRouterFile keeps config.MeshRouterFile current with the router's
// RouterInfo on the mesh, which it republishes as time passes and as it
// learns its addresses.
func (h *Host) writeMeshRouterFile() {
	if h.cfg.Mesh == nil || h.cfg.Dir == "" {
		return
	}
	h.meshFileMu.Lock()
	defer h.meshFileMu.Unlock()
	hash, raw, err := h.MeshRouterInfo()
	if err != nil {
		h.log.Debug("could not export the mesh RouterInfo", "err", err)
		return
	}
	want := config.MeshRouterRecord{
		Network:    h.cfg.Mesh.network(),
		NetID:      int(h.cfg.Mesh.NetID),
		RouterHash: config.EncodeRouterHash(hash),
		RouterInfo: base64.StdEncoding.EncodeToString(raw),
	}
	// Rewritten when the router republishes, or when the file no longer
	// holds what was written, as when it was removed or copied over.
	if bytes.Equal(raw, h.meshRouterInfo) {
		if rec, err := config.ReadMeshRouterRecord(h.cfg.Dir); err == nil && rec == want {
			return
		}
	}
	body, err := json.MarshalIndent(want, "", "  ")
	if err != nil {
		return
	}
	// The record is public and meant to be handed out: a copy that keeps
	// its mode stays readable wherever it is copied, though the private
	// configuration directory itself is not.
	if err := fsutil.WriteMode(filepath.Join(h.cfg.Dir, config.MeshRouterFile), append(body, '\n'), 0o644); err != nil {
		h.log.Warn("could not write the mesh RouterInfo", "err", err)
		return
	}
	h.meshRouterInfo = raw
}
