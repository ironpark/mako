package p2p

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"log/slog"
	"math/big"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"gosuda.org/ivnp"
	"gosuda.org/ivnp/foundation"

	"github.com/ironpark/mako/internal/wire/config"
)

const testMeshNetID = 77

// testMeshNetwork is the network handle of the test mesh.
var testMeshNetwork = config.Mesh{NetID: testMeshNetID}.NetworkName()

// newMeshHost starts a host on a loopback-only exclusive dedicated mesh,
// with its state in dir so that its router keeps its identity across
// restarts.
func newMeshHost(t *testing.T, dir string, mesh MeshConfig) *Host {
	t.Helper()
	mesh.NetID = testMeshNetID
	mesh.Exclusive = true
	h, err := New(context.Background(), Config{
		Dir:            dir,
		Host:           "127.0.0.1",
		Port:           0,
		ExplicitListen: true,
		NoNAT:          true,
		Node:           filepath.Base(dir),
		Name:           filepath.Base(dir),
		Mesh:           &mesh,
	})
	if err != nil {
		t.Fatalf("start mesh host: %v", err)
	}
	t.Cleanup(func() { h.Close() })
	return h
}

// meshRouterHash is the router identity hash of the host whose state is in
// dir, learned by starting it once on the mesh.
func meshRouterHash(t *testing.T, dir string) ivnp.Hash {
	t.Helper()
	h := newMeshHost(t, dir, MeshConfig{})
	hash, _, err := h.MeshRouterInfo()
	if err != nil {
		t.Fatalf("MeshRouterInfo: %v", err)
	}
	if err := h.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	return hash
}

// readMeshRouterFile reads the mesh-router.json a host wrote.
func readMeshRouterFile(t *testing.T, dir string) config.MeshRouterRecord {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(dir, config.MeshRouterFile))
	if err != nil {
		t.Fatalf("read %s: %v", config.MeshRouterFile, err)
	}
	var rec config.MeshRouterRecord
	if err := json.Unmarshal(body, &rec); err != nil {
		t.Fatalf("parse %s: %v", config.MeshRouterFile, err)
	}
	return rec
}

// roundTripWithin retries a to b until it echoes or the time is up.
func roundTripWithin(a, b *Host, d time.Duration) error {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	var err error
	for ctx.Err() == nil {
		attempt, cancelAttempt := context.WithTimeout(ctx, 10*time.Second)
		err = roundTrip(attempt, a, b, nil)
		cancelAttempt()
		if err == nil {
			return nil
		}
		time.Sleep(250 * time.Millisecond)
	}
	return err
}

// A self-hosted mesh of a floodfill and the nodes it admits carries their
// streams by .b32.i2p address alone, with no public network, and keeps out
// a router no allowlist names even when it knows every address and the
// node it dials lets its destination in. d, set up as c but allowlisted,
// shows that what keeps c out is admission and nothing else.
func TestDedicatedMeshAdmission(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("starts several IVNP routers")
	}
	root := t.TempDir()
	dirF, dirA, dirB, dirC, dirD := filepath.Join(root, "f"), filepath.Join(root, "a"), filepath.Join(root, "b"), filepath.Join(root, "c"), filepath.Join(root, "d")

	// A router keeps its identity across restarts, which an allowlist
	// written into another node's config.json relies on.
	hashA := meshRouterHash(t, dirA)
	hashB := meshRouterHash(t, dirB)
	hashD := meshRouterHash(t, dirD)
	if again := meshRouterHash(t, dirA); again != hashA {
		t.Fatalf("router hash changed across a restart: %x then %x", hashA, again)
	}
	allowed := []ivnp.Hash{hashA, hashB, hashD}

	f := newMeshHost(t, dirF, MeshConfig{Allowlist: true, AllowRouters: allowed})
	rec := readMeshRouterFile(t, dirF)
	fHash, _, err := f.MeshRouterInfo()
	if err != nil {
		t.Fatal(err)
	}
	if rec.NetID != testMeshNetID || rec.Network != testMeshNetwork || rec.RouterHash != config.EncodeRouterHash(fHash) {
		t.Fatalf("%s = %+v, want network %s, net_id %d, router_hash %s", config.MeshRouterFile, rec, testMeshNetwork, testMeshNetID, config.EncodeRouterHash(fHash))
	}
	// The other nodes seed from the floodfill's mesh-router.json by its
	// path, as the docs have them, through the config's loader.
	floodfill := filepath.Join(dirF, config.MeshRouterFile)
	fromFile, err := MeshConfigFrom(config.P2P{Mesh: config.Mesh{NetID: testMeshNetID, Floodfills: []string{floodfill}}})
	if err != nil {
		t.Fatalf("load the floodfill's %s: %v", config.MeshRouterFile, err)
	}
	seeds := fromFile.RouterInfos
	inline, err := MeshConfigFrom(config.P2P{Mesh: config.Mesh{NetID: testMeshNetID, Floodfills: []string{rec.RouterInfo}}})
	if err != nil || len(seeds) != 1 || len(inline.RouterInfos) != 1 || !slices.Equal(inline.RouterInfos[0], seeds[0]) {
		t.Fatalf("the router_info text loads otherwise than the file: %v", err)
	}

	// a, b and d admit the allowlist and the floodfill, admitted for being
	// their seed. c and d admit anyone; only d is on the others' lists.
	a := newMeshHost(t, dirA, MeshConfig{Allowlist: true, AllowRouters: allowed, RouterInfos: seeds})
	b := newMeshHost(t, dirB, MeshConfig{Allowlist: true, AllowRouters: allowed, RouterInfos: seeds})
	c := newMeshHost(t, dirC, MeshConfig{RouterInfos: seeds})
	d := newMeshHost(t, dirD, MeshConfig{RouterInfos: seeds})

	// b lets a, c and d in, so only admission can keep c out.
	letIn(t, b, a)
	letIn(t, b, c)
	letIn(t, b, d)
	echo(b)

	if err := roundTripWithin(a, b, 45*time.Second); err != nil {
		t.Fatalf("a to b over the dedicated mesh: %v", err)
	}

	// c and d know b's RouterInfo outright, so each can try b directly as
	// well as through the floodfill.
	_, bRI, err := b.MeshRouterInfo()
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range []*Host{c, d} {
		if _, err := h.routerPtr.Load().ImportRouterInfo(context.Background(), testMeshNetwork, bRI); err != nil {
			t.Fatalf("give %s b's RouterInfo: %v", h.cfg.Name, err)
		}
	}
	if err := roundTripWithin(d, b, 30*time.Second); err != nil {
		t.Fatalf("allowlisted d to b: %v", err)
	}
	denied, cancelDenied := context.WithTimeout(context.Background(), 12*time.Second)
	defer cancelDenied()
	if err := roundTrip(denied, c, b, nil); err == nil {
		t.Fatal("a router outside the allowlist reached b over the mesh")
	}
	// a still reaches b: the denial was c's alone.
	if err := roundTripWithin(a, b, 15*time.Second); err != nil {
		t.Fatalf("a to b after c was denied: %v", err)
	}
}

// A seed RouterInfo too old or too far ahead for IVNP to take is left out
// rather than kept to stop the router from starting, and its router stays
// on the allowlist.
func TestLapsedMeshSeedsAreLeftOut(t *testing.T) {
	t.Parallel()
	seedHost := newMeshHost(t, t.TempDir(), MeshConfig{})
	hash, seed, err := seedHost.MeshRouterInfo()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		now    time.Time
		lapsed bool
	}{
		{"current", time.Now(), false},
		{"an hour on", time.Now().Add(time.Hour), false},
		{"91 minutes on", time.Now().Add(91 * time.Minute), true},
		{"from the future", time.Now().Add(-10 * time.Minute), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := verifyMeshRouterInfos(testMeshNetID, [][]byte{seed}, tc.now)
			if err != nil {
				t.Fatal(err)
			}
			if lapsed := len(got.lapsed) == 1; lapsed != tc.lapsed || len(got.fresh) == 1 == tc.lapsed {
				t.Fatalf("lapsed %v fresh %d, want lapsed %v", got.lapsed, len(got.fresh), tc.lapsed)
			}
			if !slices.Equal(got.routers, []ivnp.Hash{hash}) {
				t.Fatalf("routers = %x, want the seed's", got.routers)
			}
		})
	}
}

// buildConfig builds a host's router and destination configuration without
// starting it.
func buildConfig(t *testing.T, cfg Config) (ivnp.RouterConfig, ivnp.DestinationConfig) {
	t.Helper()
	ident, err := ivnp.GenerateIdentity()
	if err != nil {
		t.Fatal(err)
	}
	cfg.Dir = t.TempDir()
	cfg.NoNAT = true
	h := &Host{log: slog.New(slog.NewTextHandler(io.Discard, nil)), cfg: cfg}
	var cleanups []func()
	t.Cleanup(func() {
		for _, fn := range cleanups {
			fn()
		}
	})
	rCfg, destOpts, err := h.buildRouterAndDestConfig(ident, &cleanups)
	if err != nil {
		t.Fatalf("buildRouterAndDestConfig: %v", err)
	}
	return rCfg, ivnp.DefaultDestinationConfig(destOpts...)
}

func networkNames(rCfg ivnp.RouterConfig) []string {
	var out []string
	for _, n := range rCfg.Networks {
		out = append(out, n.Name)
	}
	return out
}

func TestDedicatedMeshRouterConfig(t *testing.T) {
	t.Parallel()
	seedHost := newMeshHost(t, t.TempDir(), MeshConfig{})
	_, seed, err := seedHost.MeshRouterInfo()
	if err != nil {
		t.Fatal(err)
	}

	t.Run("beside_public_overlays", func(t *testing.T) {
		rCfg, dCfg := buildConfig(t, Config{
			LAN: true, I2PFallback: true, Participation: "light",
			Mesh: &MeshConfig{NetID: testMeshNetID, RouterInfos: [][]byte{seed}},
		})
		if got, want := networkNames(rCfg), []string{lanNetworkName, testMeshNetwork, ivnp.NetworkNameIVNP, "i2p"}; !slices.Equal(got, want) {
			t.Fatalf("networks = %v, want %v", got, want)
		}
		mesh := rCfg.Networks[1]
		if mesh.NetworkID != testMeshNetID || mesh.Profile != ivnp.NetworkProfileDedicated {
			t.Fatalf("mesh netId=%d profile=%v, want %d dedicated", mesh.NetworkID, mesh.Profile, testMeshNetID)
		}
		if mesh.Participation != ivnp.ParticipationContributor {
			t.Fatalf("mesh participation = %v, want contributor", mesh.Participation)
		}
		if len(mesh.Bootstrap.RouterInfos) != 1 || len(mesh.Bootstrap.ReseedURLs) != 0 || len(mesh.Bootstrap.PriorityReseedURLs) != 0 {
			t.Fatalf("mesh bootstrap = %d RouterInfos, %v reseeds; want the seed and no reseed", len(mesh.Bootstrap.RouterInfos), mesh.Bootstrap.ReseedURLs)
		}
		if mesh.AdmitPeer != nil {
			t.Fatal("an open mesh installs an admission policy")
		}
		if mesh.PortGroup != "overlay" {
			t.Fatalf("mesh port group = %q, want the overlays' shared port", mesh.PortGroup)
		}
		var legs []string
		for _, l := range dCfg.DialPolicy.Legs {
			legs = append(legs, l.Network)
		}
		if want := []string{lanNetworkName, testMeshNetwork, ivnp.NetworkNameIVNP, "i2p"}; !slices.Equal(legs, want) {
			t.Fatalf("dial legs = %v, want %v", legs, want)
		}
		if len(dCfg.MigrationDomains) != 1 || !slices.Equal(dCfg.MigrationDomains[0].Networks, []string{lanNetworkName, testMeshNetwork, ivnp.NetworkNameIVNP}) {
			t.Fatalf("migration domains = %+v, want lan, the mesh and ivnp_net", dCfg.MigrationDomains)
		}
		if _, ok := dCfg.NetworkTunnels[testMeshNetwork]; !ok {
			t.Fatal("no tunnel pool on the mesh")
		}
	})

	t.Run("exclusive_leaves_public_overlays_off", func(t *testing.T) {
		rCfg, dCfg := buildConfig(t, Config{
			LAN: true, I2PFallback: true,
			Mesh: &MeshConfig{NetID: testMeshNetID, Exclusive: true, Allowlist: true, RouterInfos: [][]byte{seed}},
		})
		if got, want := networkNames(rCfg), []string{lanNetworkName, testMeshNetwork}; !slices.Equal(got, want) {
			t.Fatalf("networks = %v, want %v", got, want)
		}
		if rCfg.Networks[1].AdmitPeer == nil {
			t.Fatal("an allowlisted mesh admits every router")
		}
		for name := range dCfg.NetworkTunnels {
			if name == ivnp.NetworkNameIVNP || name == "i2p" {
				t.Fatalf("exclusive mesh still has a tunnel pool on %s", name)
			}
		}
		if len(dCfg.MigrationDomains) != 1 || !slices.Equal(dCfg.MigrationDomains[0].Networks, []string{lanNetworkName, testMeshNetwork}) {
			t.Fatalf("migration domains = %+v, want lan and the mesh", dCfg.MigrationDomains)
		}
	})

	t.Run("relayed_only_keeps_streams_put", func(t *testing.T) {
		_, dCfg := buildConfig(t, Config{
			LAN: true, RelayedOnly: true,
			Mesh: &MeshConfig{NetID: testMeshNetID},
		})
		if len(dCfg.MigrationDomains) != 0 {
			t.Fatalf("relayed_only roams: %+v", dCfg.MigrationDomains)
		}
		pool := dCfg.NetworkTunnels[testMeshNetwork]
		if pool.Inbound.Hops != 1 || pool.Outbound.Hops != 1 || pool.Path.Mode != ivnp.PathRelayed {
			t.Fatalf("relayed_only mesh hops in:%d out:%d mode:%v, want 1/1 relayed", pool.Inbound.Hops, pool.Outbound.Hops, pool.Path.Mode)
		}
	})

	t.Run("mobile_is_an_outbound_client", func(t *testing.T) {
		rCfg, _ := buildConfig(t, Config{
			LAN: true, Mobile: true,
			Mesh: &MeshConfig{NetID: testMeshNetID, RouterInfos: [][]byte{seed}},
		})
		mesh := rCfg.Networks[slices.Index(networkNames(rCfg), testMeshNetwork)]
		if mesh.Profile != ivnp.NetworkProfileClient || mesh.Participation != ivnp.ParticipationClient || !mesh.NTCP2.OutboundOnly || !mesh.SSU2.OutboundOnly {
			t.Fatalf("mobile mesh participation=%v ntcp2 outbound-only=%v ssu2 outbound-only=%v", mesh.Participation, mesh.NTCP2.OutboundOnly, mesh.SSU2.OutboundOnly)
		}
	})

	t.Run("exclusive_lan_keeps_its_probe", func(t *testing.T) {
		// With ivnp_net out there is no REALITY camouflage for lan's probe
		// to override on a shared p2p.listen port, so lan keeps it and a
		// peer given this node's host:port learns who it is.
		ident, err := ivnp.GenerateIdentity()
		if err != nil {
			t.Fatal(err)
		}
		h := &Host{log: slog.New(slog.NewTextHandler(io.Discard, nil)), cfg: Config{
			Dir: t.TempDir(), NoNAT: true, LAN: true, ExplicitListen: true, Host: "0.0.0.0", Port: 0,
			Mesh: &MeshConfig{NetID: testMeshNetID, Exclusive: true},
		}}
		var cleanups []func()
		defer func() {
			for _, fn := range cleanups {
				fn()
			}
		}()
		rCfg, _, err := h.buildRouterAndDestConfig(ident, &cleanups)
		if err != nil {
			t.Fatal(err)
		}
		if h.probeSrv == nil || rCfg.Networks[0].VTLS.FallbackAddr == "" {
			t.Fatal("an exclusive mesh's lan has no probe")
		}
	})

	t.Run("seed_of_another_network_is_refused", func(t *testing.T) {
		ident, err := ivnp.GenerateIdentity()
		if err != nil {
			t.Fatal(err)
		}
		h := &Host{log: slog.New(slog.NewTextHandler(io.Discard, nil)), cfg: Config{
			Dir: t.TempDir(), NoNAT: true,
			Mesh: &MeshConfig{NetID: testMeshNetID + 1, RouterInfos: [][]byte{seed}},
		}}
		var cleanups []func()
		defer func() {
			for _, fn := range cleanups {
				fn()
			}
		}()
		if _, _, err := h.buildRouterAndDestConfig(ident, &cleanups); err == nil {
			t.Fatal("a RouterInfo of another network was taken for a seed")
		}
		tampered := slices.Clone(seed)
		tampered[len(tampered)-1] ^= 0xff
		h.cfg.Mesh = &MeshConfig{NetID: testMeshNetID, RouterInfos: [][]byte{tampered}}
		if _, _, err := h.buildRouterAndDestConfig(ident, &cleanups); err == nil {
			t.Fatal("a RouterInfo whose signature fails was taken for a seed")
		}
	})
}

// A mesh beside lan, ivnp_net and i2p shares their listeners: the overlays'
// ephemeral port group, or the one p2p.listen port. The router starts on
// either.
func TestDedicatedMeshBesidePublicOverlaysStarts(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("starts IVNP routers with public overlays")
	}
	seedHost := newMeshHost(t, t.TempDir(), MeshConfig{})
	_, seed, err := seedHost.MeshRouterInfo()
	if err != nil {
		t.Fatal(err)
	}
	for _, explicit := range []bool{false, true} {
		cfg := Config{LAN: true, I2PFallback: true, Participation: "light",
			Mesh: &MeshConfig{NetID: testMeshNetID, Allowlist: true, RouterInfos: [][]byte{seed}}}
		if explicit {
			cfg.ExplicitListen, cfg.Host = true, "0.0.0.0"
		} else {
			// lan would take the default port, which a running daemon may
			// hold; the overlays' port group is what this case is about.
			cfg.LAN, cfg.RelayedOnly = false, true
		}
		rCfg, _ := buildConfig(t, cfg)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		r, err := ivnp.NewRouter(ctx, rCfg)
		cancel()
		if err != nil {
			t.Fatalf("explicit listen %v: NewRouter: %v", explicit, err)
		}
		addrs, err := r.ListenAddrs(testMeshNetwork)
		ivnpAddrs, _ := r.ListenAddrs(ivnp.NetworkNameIVNP)
		r.Close()
		if err != nil || len(addrs) == 0 {
			t.Fatalf("explicit listen %v: mesh listeners %v, %v", explicit, addrs, err)
		}
		if addrs[0].Addr.Port() != ivnpAddrs[0].Addr.Port() {
			t.Fatalf("explicit listen %v: mesh on %v, ivnp_net on %v; want one port", explicit, addrs, ivnpAddrs)
		}
	}
}

// A seed RouterInfo with no address to dial, a mobile node's, is left out
// rather than kept to stop the router from starting, and its router stays
// on the allowlist.
func TestUnreachableMeshSeedsAreLeftOut(t *testing.T) {
	t.Parallel()
	mesh := MeshConfig{NetID: testMeshNetID, Exclusive: true}
	phone, err := New(context.Background(), Config{Dir: t.TempDir(), NoNAT: true, Mobile: true, Node: "phone", Name: "phone", Mesh: &mesh})
	if err != nil {
		t.Fatalf("start a mobile mesh host: %v", err)
	}
	t.Cleanup(func() { phone.Close() })
	hash, seed, err := phone.MeshRouterInfo()
	if err != nil {
		t.Fatal(err)
	}
	got, err := verifyMeshRouterInfos(testMeshNetID, [][]byte{seed}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if len(got.unreachable) != 1 || len(got.fresh) != 0 || !slices.Equal(got.routers, []ivnp.Hash{hash}) {
		t.Fatalf("unreachable %v fresh %d routers %x; want the seed unreachable and its router kept", got.unreachable, len(got.fresh), got.routers)
	}
	// A node seeded with it alone still starts.
	newMeshHost(t, t.TempDir(), MeshConfig{RouterInfos: [][]byte{seed}})
}

// Reseed certificates are read only for reseed URLs to check.
func TestMeshConfigFromReadsCertificatesForReseedsOnly(t *testing.T) {
	t.Parallel()
	missing := filepath.Join(t.TempDir(), "gone.crt")
	if _, err := MeshConfigFrom(config.P2P{Mesh: config.Mesh{NetID: 42, ReseedCerts: []string{missing}}}); err != nil {
		t.Fatalf("a mesh without reseed URLs read its certificates: %v", err)
	}
	withURL := config.Mesh{NetID: 42, ReseedURLs: []string{"https://seed.example/i2pseeds.su3?netid=42"}, ReseedCerts: []string{missing}}
	if _, err := MeshConfigFrom(config.P2P{Mesh: withURL}); err == nil {
		t.Fatal("a missing certificate for a reseed URL went unnoticed")
	}
	if m, err := MeshConfigFrom(config.P2P{}); m != nil || err != nil {
		t.Fatalf("a mesh that is off = %v, %v", m, err)
	}
}

// testSignerCert is a self-signed RSA-4096 SU3 signer certificate, as an
// ivnp-reseed server's reseed-rsa.crt is.
func testSignerCert(t *testing.T) []byte {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 4096)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "seed@corp.example"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
}

// A mesh bootstrapped by a private reseed server alone carries its URL and
// signer certificate, and no public endpoint, into a router that starts:
// IVNP checks the certificate then. A certificate IVNP would refuse is
// refused when the configuration is read, naming its file.
func TestDedicatedMeshPrivateReseed(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	certPath := filepath.Join(dir, "reseed-rsa.crt")
	if err := os.WriteFile(certPath, testSignerCert(t), 0o600); err != nil {
		t.Fatal(err)
	}
	url := "https://127.0.0.1:1/i2pseeds.su3?netid=77"
	mesh, err := MeshConfigFrom(config.P2P{Mesh: config.Mesh{NetID: testMeshNetID, Exclusive: true, ReseedURLs: []string{url}, ReseedCerts: []string{certPath}}})
	if err != nil {
		t.Fatalf("MeshConfigFrom: %v", err)
	}
	rCfg, _ := buildConfig(t, Config{Host: "127.0.0.1", ExplicitListen: true, Mesh: mesh})
	b := rCfg.Networks[slices.Index(networkNames(rCfg), testMeshNetwork)].Bootstrap
	if !slices.Equal(b.ReseedURLs, []string{url}) || len(b.PriorityReseedURLs) != 0 || len(b.TrustedCerts) != 1 || len(b.RouterInfos) != 0 {
		t.Fatalf("bootstrap = reseeds %v, %d priority, %d certificates, %d seeds; want the private reseed and its certificate alone",
			b.ReseedURLs, len(b.PriorityReseedURLs), len(b.TrustedCerts), len(b.RouterInfos))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	r, err := ivnp.NewRouter(ctx, rCfg)
	if err != nil {
		t.Fatalf("NewRouter with a private reseed: %v", err)
	}
	r.Close()

	bad := filepath.Join(dir, "bad.crt")
	if err := os.WriteFile(bad, []byte("-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err = MeshConfigFrom(config.P2P{Mesh: config.Mesh{NetID: testMeshNetID, ReseedURLs: []string{url}, ReseedCerts: []string{bad}}})
	if err == nil || !strings.Contains(err.Error(), "bad.crt") {
		t.Fatalf("MeshConfigFrom took a certificate IVNP refuses: %v", err)
	}
}

// One floodfill file gone, as while a bootstrap node is reinstalled, leaves
// the others to seed the mesh; a seed of another mesh is a mistake found
// before the host starts.
func TestMeshConfigFromLeavesOutAFloodfillGone(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	newMeshHost(t, dir, MeshConfig{})
	good := filepath.Join(dir, config.MeshRouterFile)
	gone := filepath.Join(t.TempDir(), config.MeshRouterFile)
	m, err := MeshConfigFrom(config.P2P{Mesh: config.Mesh{NetID: testMeshNetID, Floodfills: []string{gone, good}}})
	if err != nil {
		t.Fatalf("MeshConfigFrom with one floodfill gone: %v", err)
	}
	if len(m.RouterInfos) != 1 || len(m.Unreadable) != 1 || !slices.Equal(m.SeedIndex, []int{1}) {
		t.Fatalf("%d seeds at %v, %d unreadable; want the good one at 1 and the one gone", len(m.RouterInfos), m.SeedIndex, len(m.Unreadable))
	}
	// A file of another mesh, as while a team moves to a new net_id, is
	// left out too; the same RouterInfo as text in the configuration is a
	// mistake.
	other, err := MeshConfigFrom(config.P2P{Mesh: config.Mesh{NetID: testMeshNetID + 1, Floodfills: []string{good}}})
	if err != nil || len(other.RouterInfos) != 0 || len(other.Unreadable) != 1 {
		t.Fatalf("a file of another mesh: %v; want it left out", err)
	}
	rec := readMeshRouterFile(t, dir)
	if _, err := MeshConfigFrom(config.P2P{Mesh: config.Mesh{NetID: testMeshNetID + 1, Floodfills: []string{rec.RouterInfo}}}); err == nil {
		t.Fatal("inline text of another mesh went unnoticed")
	}
}

// A floodfill file caught half written parses as no RouterInfo and is left
// out beside a whole one, and a mistake is said of the entry at its place.
func TestMeshConfigFromLeavesOutAHalfWrittenFloodfill(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	newMeshHost(t, dir, MeshConfig{})
	good := filepath.Join(dir, config.MeshRouterFile)
	rec := readMeshRouterFile(t, dir)
	half := filepath.Join(t.TempDir(), "half.json")
	body, _ := json.Marshal(rec)
	if err := os.WriteFile(half, body[:len(body)/2], 0o600); err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(t.TempDir(), "empty.json")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	m, err := MeshConfigFrom(config.P2P{Mesh: config.Mesh{NetID: testMeshNetID, Floodfills: []string{half, empty, good}}})
	if err != nil || len(m.RouterInfos) != 1 || len(m.Unreadable) != 2 {
		t.Fatalf("MeshConfigFrom = %v; want the whole one seeded and the half one left out", err)
	}
	// The second entry's mistake is said of floodfills[1].
	missing := filepath.Join(t.TempDir(), "gone.json")
	_, err = MeshConfigFrom(config.P2P{Mesh: config.Mesh{NetID: testMeshNetID + 1, Floodfills: []string{missing, rec.RouterInfo}}})
	if err == nil || !strings.Contains(err.Error(), "floodfills[1]") {
		t.Fatalf("MeshConfigFrom = %v; want a mistake said of floodfills[1]", err)
	}
}

// Two reseed certificates of one signer name and two keys are refused: IVNP
// would keep only the last key to check bundles by.
func TestMeshConfigFromRefusesTwoKeysOfOneSigner(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	a, b := filepath.Join(dir, "a.crt"), filepath.Join(dir, "b.crt")
	if err := os.WriteFile(a, testSignerCert(t), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(b, testSignerCert(t), 0o600); err != nil {
		t.Fatal(err)
	}
	url := "https://seed.example/i2pseeds.su3?netid=77"
	_, err := MeshConfigFrom(config.P2P{Mesh: config.Mesh{NetID: testMeshNetID, ReseedURLs: []string{url}, ReseedCerts: []string{a, b}}})
	if err == nil || !strings.Contains(err.Error(), "a.crt") || !strings.Contains(err.Error(), "b.crt") {
		t.Fatalf("MeshConfigFrom = %v; want both certificates named", err)
	}
	if _, err := MeshConfigFrom(config.P2P{Mesh: config.Mesh{NetID: testMeshNetID, ReseedURLs: []string{url}, ReseedCerts: []string{a, a}}}); err != nil {
		t.Fatalf("one certificate listed twice: %v", err)
	}
}

// Mako seeds with a RouterInfo up to 85 minutes after its publication, to
// the millisecond, and no longer; its router stays on the allowlist.
func TestMeshSeedCutoffIs85Minutes(t *testing.T) {
	t.Parallel()
	seedHost := newMeshHost(t, t.TempDir(), MeshConfig{})
	hash, seed, err := seedHost.MeshRouterInfo()
	if err != nil {
		t.Fatal(err)
	}
	ri, err := foundation.NetworkDatabaseParseRouterInfo(seed)
	if err != nil {
		t.Fatal(err)
	}
	published := time.UnixMilli(int64(ri.Published))
	at := published.Add(85 * time.Minute)
	if got, _ := verifyMeshRouterInfos(testMeshNetID, [][]byte{seed}, at); len(got.fresh) != 1 {
		t.Fatalf("at 85 minutes: lapsed %v", got.lapsed)
	}
	got, _ := verifyMeshRouterInfos(testMeshNetID, [][]byte{seed}, at.Add(time.Millisecond))
	if len(got.fresh) != 0 || !slices.Equal(got.routers, []ivnp.Hash{hash}) {
		t.Fatalf("past 85 minutes: fresh %d, routers %x", len(got.fresh), got.routers)
	}
}

// A p2p.mesh that did not decode fails MeshConfigFrom, which the daemon
// takes as a mesh it cannot read.
func TestMeshConfigFromAMeshThatDoesNotDecode(t *testing.T) {
	t.Parallel()
	var p config.P2P
	if err := json.Unmarshal([]byte(`{"mesh": {"net_id": 42, "floodfills": "x"}}`), &p); err != nil {
		t.Fatal(err)
	}
	if m, err := MeshConfigFrom(p); err == nil {
		t.Fatalf("MeshConfigFrom = %+v; want the decode error", m)
	}
}

// The bootstrap node the docs describe: lan on and an exclusive mesh on one
// p2p.listen port. A node seeded with its RouterInfo reaches it over the
// mesh through that shared port.
func TestBootstrapNodeWithLANOnTheSharedPort(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("starts IVNP routers")
	}
	dirF := t.TempDir()
	f, err := New(context.Background(), Config{
		Dir: dirF, Host: "127.0.0.1", Port: 0, ExplicitListen: true, NoNAT: true,
		LAN: true, Node: "f", Name: "f",
		Mesh: &MeshConfig{NetID: testMeshNetID, Exclusive: true},
	})
	if err != nil {
		t.Fatalf("start the bootstrap node: %v", err)
	}
	t.Cleanup(func() { f.Close() })
	seeds, err := MeshConfigFrom(config.P2P{Mesh: config.Mesh{NetID: testMeshNetID, Floodfills: []string{filepath.Join(dirF, config.MeshRouterFile)}}})
	if err != nil || len(seeds.RouterInfos) != 1 {
		t.Fatalf("seed from the bootstrap node: %v", err)
	}
	a := newMeshHost(t, t.TempDir(), MeshConfig{RouterInfos: seeds.RouterInfos})
	letIn(t, f, a)
	echo(f)
	if err := roundTripWithin(a, f, 45*time.Second); err != nil {
		t.Fatalf("a to the bootstrap node over the mesh: %v", err)
	}
}

// A mesh-router.json removed while the host runs is written again at the
// next check, not only when the router republishes.
func TestMeshRouterFileIsRewrittenWhenRemoved(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	h := newMeshHost(t, dir, MeshConfig{})
	path := filepath.Join(dir, config.MeshRouterFile)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	h.writeMeshRouterFile()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("%s not written again: %v", config.MeshRouterFile, err)
	}
}

// A mesh-router.json whose router_hash was blanked, its router_info left,
// is written whole again at the next check.
func TestMeshRouterFileIsRewrittenWhenAFieldIsLost(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	h := newMeshHost(t, dir, MeshConfig{})
	rec := readMeshRouterFile(t, dir)
	want := rec.RouterHash
	rec.RouterHash = ""
	body, _ := json.Marshal(rec)
	if err := os.WriteFile(filepath.Join(dir, config.MeshRouterFile), body, 0o644); err != nil {
		t.Fatal(err)
	}
	h.writeMeshRouterFile()
	if got := readMeshRouterFile(t, dir).RouterHash; got != want {
		t.Fatalf("router_hash %q, want %q", got, want)
	}
}

// A seed's mistake is said of its place in the configuration, not among
// the RouterInfos read.
func TestMeshSeedErrorNamesItsPlace(t *testing.T) {
	t.Parallel()
	h := &Host{log: discardLogger()}
	_, err := h.meshNetwork(&MeshConfig{NetID: testMeshNetID, RouterInfos: [][]byte{{1, 2, 3}}, SeedIndex: []int{3}}, nil, netip.AddrPort{})
	if err == nil || !strings.Contains(err.Error(), "floodfills[3]") {
		t.Fatalf("err = %v, want floodfills[3]", err)
	}
}
