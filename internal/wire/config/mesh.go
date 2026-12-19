package config

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"unicode"

	"github.com/ironpark/ggrep/regexp"
	"github.com/ironpark/mako/pkg/fsutil"
)

// Mesh admission policies.
const (
	// MeshAdmissionOpen admits every authenticated router that speaks the
	// mesh's netId. The netId keeps the mesh apart from the public networks,
	// but anyone who learns it and an address can join.
	MeshAdmissionOpen = "open"
	// MeshAdmissionAllowlist admits only the routers listed in
	// Mesh.AllowRouters and those whose RouterInfos are in Mesh.Floodfills.
	MeshAdmissionAllowlist = "allowlist"
)

// MeshRouterFile is the file in the configuration directory where the
// daemon keeps its router's identity hash and signed RouterInfo on the
// dedicated mesh, for other nodes' allow_routers and floodfills.
const MeshRouterFile = "mesh-router.json"

// Network IDs a dedicated mesh cannot take: public I2P (2), the official
// IVNP overlay (105) and its testnet (106), and the local "lan" network (109).
var reservedMeshNetIDs = map[uint32]string{
	2:   "public I2P",
	105: "ivnp_net",
	106: "the IVNP testnet",
	109: "lan",
}

// Bounds IVNP sets on one network's bootstrap configuration.
const (
	maxMeshReseedURLs  = 32
	maxMeshReseedCerts = 16
	maxMeshFloodfills  = 64
	maxMeshReseedURL   = 512
)

// Mesh is a self-hosted dedicated IVNP network the daemon joins beside, or
// with Exclusive instead of, the public ivnp_net and i2p overlays. Every
// daemon of the mesh shares its NetID and finds the others through its own
// bootstrap: an ivnp-reseed server (ReseedURLs) or the signed RouterInfos of
// floodfill nodes (Floodfills). NetID zero leaves the mesh off.
type Mesh struct {
	// NetID is the mesh's 1-byte network ID (1..255), the same on every
	// node of it, other than 2, 105, 106 and 109. Zero leaves the mesh off.
	// It is signed so that a negative one is read, and refused by
	// Validate, rather than failing config.json as a whole.
	NetID int `json:"net_id,omitempty"`
	// ReseedURLs are https:// SU3 reseed endpoints of the mesh, each with
	// the exact query ?netid=<NetID>, as an ivnp-reseed server run with
	// -dedicated-netids serves them.
	ReseedURLs []string `json:"reseed_urls,omitempty"`
	// ReseedCerts are paths to the PEM X.509 certificates, RSA-4096, that
	// sign the reseed servers' SU3 bundles: the reseed-rsa.crt an
	// ivnp-reseed server serves.
	ReseedCerts []string `json:"reseed_certs,omitempty"`
	// Floodfills are signed RouterInfos of the mesh's bootstrap or
	// floodfill nodes, each a path to a file holding one (a node's
	// mesh-router.json, or a RouterInfo raw or as base64 text) or the
	// base64 text itself: the router_info of a node's mesh-router.json.
	// IVNP takes a RouterInfo for 90 minutes after its router publishes
	// it, and Mako seeds with one for 85, so a file kept current outlasts
	// text copied once.
	Floodfills []string `json:"floodfills,omitempty"`
	// Admission is which routers the node lets open transport sessions to
	// it on the mesh: "open" (default) or "allowlist".
	Admission string `json:"admission,omitempty"`
	// AllowRouters are the router identity hashes (I2P base64, as the
	// router_hash of a node's mesh-router.json) admitted when Admission is
	// "allowlist", besides the floodfills'.
	AllowRouters []string `json:"allow_routers,omitempty"`
	// Advertise is the IP address and port other nodes reach this one on
	// the mesh at, when it differs from the listen address: a floodfill's
	// public address behind a NAT or a load balancer. It needs P2P.Listen,
	// so that the port it forwards to stays put.
	Advertise string `json:"advertise,omitempty"`
	// Exclusive leaves the public ivnp_net and i2p overlays off, so the
	// daemon reaches peers only over the mesh and, if on, the LAN.
	Exclusive bool `json:"exclusive,omitempty"`

	// raw and decodeErr keep a p2p.mesh that does not decode as written,
	// so that one mistyped field fails the mesh alone rather than
	// config.json as a whole, and a save writes it back untouched.
	raw       json.RawMessage
	decodeErr error
	// failClosed is set when a mesh that does not decode counts as
	// exclusive though it does not say so: kept apart from Exclusive, which
	// stays what the file says, so a save never writes it in.
	failClosed bool
	// netIDText is net_id as written when it does not read as a number,
	// for the page to show and refuse until it is put right, rather than
	// show nothing and save no mesh.
	netIDText string
	// saysNotExclusive is set when the file writes "exclusive": false
	// outright, which a save writes back though false is left out
	// otherwise: it is the way out of failing closed the docs give.
	saysNotExclusive bool
	// netIDRead is whether, in a mesh that did not read, net_id did: once,
	// as a whole number.
	netIDRead bool
	// relativeLeftOut is set by WithoutRelativeFiles: the floodfills named
	// by relative paths are passed over when read.
	relativeLeftOut bool
	// blocks are the mesh blocks of a p2p that has more than one, in
	// order, written back as they were.
	blocks []json.RawMessage
}

// SaysNotExclusive reports whether the mesh writes "exclusive": false
// outright.
func (m Mesh) SaysNotExclusive() bool { return m.saysNotExclusive && !m.Exclusive }

// SayNotExclusive has the mesh write "exclusive": false outright, as the
// mesh it was edited from did.
func (m *Mesh) SayNotExclusive() { m.saysNotExclusive = !m.Exclusive }

// NetIDText is net_id as the page shows it: as written when it does not
// read as a number, the number otherwise, or "" for none.
func (m Mesh) NetIDText() string {
	if m.netIDText != "" {
		return m.netIDText
	}
	if m.NetID == 0 {
		return ""
	}
	return strconv.Itoa(m.NetID)
}

// ExclusiveEffective is whether the daemon keeps off the public overlays:
// as the mesh says, or, for one that does not decode, unless it plainly
// says it does not.
func (m Mesh) ExclusiveEffective() bool { return m.Exclusive || m.failClosed }

// meshFields is Mesh's own decoding, without its methods.
type meshFields Mesh

// UnmarshalJSON decodes p2p.mesh. A mesh that does not decode, a field of
// the wrong type, a value that is no object, null in net_id, admission or
// exclusive (which decide whether and how the mesh runs, and which null
// would quietly turn off or open), or exclusive written twice in two cases,
// fails the mesh alone, not config.json: it is kept as written, fails
// Validate and counts as on. Each field that does decode is kept, for the
// page to show and edit, and the rest fail closed: an admission that does
// not read is the allowlist, and the mesh is exclusive unless its one
// exclusive field is plainly false. "mesh": null is no mesh, as absent.
func (m *Mesh) UnmarshalJSON(data []byte) error {
	if string(bytes.TrimSpace(data)) == "null" {
		*m = Mesh{}
		return nil
	}
	var f meshFields
	decodeErr := json.Unmarshal(data, &f)
	fields, counts, objErr := meshObject(data)
	var bad, unknown []string
	if objErr == nil {
		for _, name := range []string{"net_id", "admission", "exclusive"} {
			if v, ok := fields[name]; ok && string(bytes.TrimSpace(v)) == "null" {
				bad = append(bad, "p2p.mesh."+name+" is null")
			}
		}
		// A key written twice in two cases keeps only the last value, which
		// for a list drops an entry meant to count: no field may be.
		var twice []string
		for name, n := range counts {
			if n > 1 {
				twice = append(twice, name)
			}
		}
		slices.Sort(twice)
		for _, name := range twice {
			bad = append(bad, "p2p.mesh."+name+" is written twice")
		}
		// null in a list reads as "", a quiet blank where an entry was
		// meant: a mistake, said of its place.
		for _, name := range []string{"reseed_urls", "reseed_certs", "floodfills", "allow_routers"} {
			var items []json.RawMessage
			if json.Unmarshal(fields[name], &items) != nil {
				continue
			}
			for i, item := range items {
				if string(bytes.TrimSpace(item)) == "null" {
					bad = append(bad, fmt.Sprintf("p2p.mesh.%s[%d] is null", name, i))
				}
			}
		}
		// A key of no field, a typo of one most likely (netid, exlusive),
		// would leave the field it meant at its default: on, open, or off
		// the mesh without a word. It is a mistake, failing closed.
		for k := range fields {
			if !meshKeys[k] {
				unknown = append(unknown, k)
			}
		}
		slices.Sort(unknown)
		for _, k := range unknown {
			bad = append(bad, "p2p.mesh."+k+" is no field of p2p.mesh")
		}
	}
	if decodeErr == nil && objErr == nil && len(bad) == 0 {
		*m = Mesh(f)
		m.saysNotExclusive = string(bytes.TrimSpace(fields["exclusive"])) == "false"
		return nil
	}
	// Kept compact, as a save writes it back indented: read again, it is
	// the same, and a later save no more a change of it.
	var raw bytes.Buffer
	if json.Compact(&raw, data) != nil {
		raw.Reset()
		raw.Write(data)
	}
	*m = Mesh{raw: raw.Bytes(), failClosed: true}
	if objErr != nil {
		// Nothing of it reads: the page shows it closed, as the daemon
		// reads it.
		m.decodeErr = errors.New("p2p.mesh is not an object")
		m.Exclusive, m.Admission = true, MeshAdmissionAllowlist
		return nil
	}
	field := func(name string, to any) bool {
		v, ok := fields[name]
		if !ok {
			return true
		}
		if string(bytes.TrimSpace(v)) == "null" {
			if name == "net_id" {
				m.netIDText = "null" // shown as written, not as no mesh
			}
			return false // said of already, for the fields where it matters
		}
		if json.Unmarshal(v, to) != nil {
			bad = append(bad, "p2p.mesh."+name+" is not of the type it takes")
			// The slips most made are kept as meant, for the page to show
			// and a save of it to write right: one string where a list
			// goes, a number written as a string.
			var text string
			if json.Unmarshal(v, &text) == nil {
				switch to := to.(type) {
				case *[]string:
					*to = []string{text}
				case *int:
					if n, err := strconv.Atoi(strings.TrimSpace(text)); err == nil {
						*to = n
					} else if name == "net_id" {
						// A blank one shows as the JSON written, "", which the
						// page refuses, rather than as no mesh.
						m.netIDText = text
						if strings.TrimSpace(text) == "" {
							m.netIDText = string(bytes.TrimSpace(v))
						}
					}
				}
			} else if name == "net_id" {
				m.netIDText = string(bytes.TrimSpace(v))
			}
			return false
		}
		return true
	}
	netIDOK := field("net_id", &m.NetID)
	if _, ok := fields["net_id"]; ok && netIDOK && counts["net_id"] == 1 {
		m.netIDRead = true // once, as a whole number: neither null nor text
	}
	// A net_id written that comes to no mesh (0, "0", or 0 last of two)
	// shows as written too: blank on the page, a save would turn it off.
	if v, ok := fields["net_id"]; ok && m.NetID == 0 && m.netIDText == "" {
		m.netIDText = string(bytes.TrimSpace(v))
	}
	field("reseed_urls", &m.ReseedURLs)
	field("reseed_certs", &m.ReseedCerts)
	field("floodfills", &m.Floodfills)
	field("allow_routers", &m.AllowRouters)
	field("advertise", &m.Advertise)
	if !field("admission", &m.Admission) {
		m.Admission = MeshAdmissionAllowlist
	}
	// exclusive as the file means it: a true written as a string is true,
	// and one that does not read at all shows as true, failing closed on
	// the page too; left out, it is false, as the file says nothing.
	if !field("exclusive", &m.Exclusive) {
		var text string
		if v, ok := fields["exclusive"]; ok && json.Unmarshal(v, &text) == nil {
			b, err := strconv.ParseBool(strings.TrimSpace(text))
			m.Exclusive = err != nil || b
		} else {
			m.Exclusive = true
		}
	}
	m.failClosed = counts["exclusive"] > 1 || string(bytes.TrimSpace(fields["exclusive"])) != "false"
	m.saysNotExclusive = !m.failClosed
	// A field written twice shows on the page as the closed of its values,
	// as the daemon reads it, so a save of another field never opens it.
	if counts["exclusive"] > 1 {
		m.Exclusive = true
	}
	if counts["admission"] > 1 {
		m.Admission = MeshAdmissionAllowlist
	}
	// A key of no field is likely a typo of one: exclusive or admission
	// left unsaid beside one shows closed on the page, as the daemon reads
	// the mesh, so a save of another field never opens what it meant.
	if len(unknown) > 0 {
		if _, ok := fields["exclusive"]; !ok {
			m.Exclusive = true
		}
		if _, ok := fields["admission"]; !ok {
			m.Admission = MeshAdmissionAllowlist
		}
	}
	if len(bad) == 0 {
		bad = []string{"p2p.mesh does not read"} // a failure no single field owns
	}
	m.decodeErr = errors.New(strings.Join(bad, "; "))
	return nil
}

// meshKeys are the keys of p2p.mesh's fields, in lower case.
var meshKeys = map[string]bool{
	"net_id": true, "reseed_urls": true, "reseed_certs": true, "floodfills": true,
	"admission": true, "allow_routers": true, "advertise": true, "exclusive": true,
}

// meshObject reads a JSON object's fields in the order they are written,
// keyed in lower case as encoding/json matches keys whatever their case:
// the last of a key written twice wins, as it does there, and counts says
// how often each was written.
func meshObject(data []byte) (fields map[string]json.RawMessage, counts map[string]int, err error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, nil, errors.New("not an object")
	}
	fields, counts = map[string]json.RawMessage{}, map[string]int{}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, nil, err
		}
		key, _ := tok.(string)
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, nil, err
		}
		k := foldKey(key)
		fields[k] = v
		counts[k]++
	}
	return fields, counts, nil
}

// MarshalJSON writes a mesh that did not decode back as it was written.
func (m Mesh) MarshalJSON() ([]byte, error) {
	if m.raw != nil {
		return m.raw, nil
	}
	if m.SaysNotExclusive() {
		// meshFields leaves a false exclusive out; this one is written.
		type written struct {
			meshFields
			Exclusive bool `json:"exclusive"`
		}
		return json.Marshal(written{meshFields: meshFields(m)})
	}
	return json.Marshal(meshFields(m))
}

// DecodeError is why p2p.mesh did not decode, or nil.
func (m Mesh) DecodeError() error { return m.decodeErr }

// Enabled reports whether the daemon joins a dedicated mesh.
func (m Mesh) Enabled() bool { return m.NetID != 0 || m.decodeErr != nil }

// NetworkName is the mesh's local network handle, "mesh_<net_id>". IVNP
// keeps a network's router identity under its handle, so the handle
// follows the network ID alone: the node keeps one router hash on a mesh
// for as long as it is on it, and has another on any other mesh.
func (m Mesh) NetworkName() string {
	return "mesh_" + strconv.Itoa(m.NetID)
}

// AdmissionPolicy is the normalized admission policy: MeshAdmissionOpen or
// MeshAdmissionAllowlist.
func (m Mesh) AdmissionPolicy() string {
	if strings.EqualFold(strings.TrimSpace(m.Admission), MeshAdmissionAllowlist) {
		return MeshAdmissionAllowlist
	}
	return MeshAdmissionOpen
}

// Clone is a deep copy of m.
func (m Mesh) Clone() Mesh {
	m.raw = append(json.RawMessage(nil), m.raw...)
	if m.blocks != nil {
		blocks := make([]json.RawMessage, len(m.blocks))
		for i, b := range m.blocks {
			blocks[i] = append(json.RawMessage(nil), b...)
		}
		m.blocks = blocks
	}
	m.ReseedURLs = cloneStrings(m.ReseedURLs)
	m.ReseedCerts = cloneStrings(m.ReseedCerts)
	m.Floodfills = cloneStrings(m.Floodfills)
	m.AllowRouters = cloneStrings(m.AllowRouters)
	return m
}

func cloneStrings(s []string) []string {
	if s == nil {
		return nil
	}
	return append([]string(nil), s...)
}

// Validate checks the mesh's settings without reading the files they name.
// A mesh that is off is always valid.
func (m Mesh) Validate() error {
	if m.decodeErr != nil {
		return m.decodeErr
	}
	if !m.Enabled() {
		return nil
	}
	if m.NetID < 1 || m.NetID > 255 {
		return fmt.Errorf("p2p.mesh.net_id %d: a network ID is 1 to 255", m.NetID)
	}
	if what, ok := reservedMeshNetIDs[uint32(m.NetID)]; ok {
		return fmt.Errorf("p2p.mesh.net_id %d is %s's", m.NetID, what)
	}
	if err := validateReseedURLs(m.ReseedURLs, uint32(m.NetID)); err != nil {
		return err
	}
	if len(m.ReseedCerts) > maxMeshReseedCerts {
		return fmt.Errorf("p2p.mesh.reseed_certs: at most %d certificates", maxMeshReseedCerts)
	}
	if len(m.ReseedURLs) > 0 && len(m.ReseedCerts) == 0 {
		return errors.New("p2p.mesh.reseed_certs: reseed URLs need the certificate that signs their bundles")
	}
	if len(m.Floodfills) > maxMeshFloodfills {
		return fmt.Errorf("p2p.mesh.floodfills: at most %d RouterInfos", maxMeshFloodfills)
	}
	switch strings.ToLower(strings.TrimSpace(m.Admission)) {
	case "", MeshAdmissionOpen, MeshAdmissionAllowlist:
	default:
		return fmt.Errorf("p2p.mesh.admission %q: either %q or %q", m.Admission, MeshAdmissionOpen, MeshAdmissionAllowlist)
	}
	if _, err := m.RouterHashes(); err != nil {
		return err
	}
	if m.AdmissionPolicy() == MeshAdmissionAllowlist && len(m.AllowRouters) == 0 && len(m.Floodfills) == 0 {
		return errors.New("p2p.mesh.allow_routers: an allowlist with no routers and no floodfills admits no one")
	}
	if _, err := m.AdvertiseAddr(); err != nil {
		return err
	}
	return nil
}

// validateReseedURLs holds the reseed URLs to the rules IVNP checks them by,
// so that a mistake is reported when the configuration is saved rather than
// when the daemon starts.
func validateReseedURLs(urls []string, netID uint32) error {
	if len(urls) > maxMeshReseedURLs {
		return fmt.Errorf("p2p.mesh.reseed_urls: at most %d URLs", maxMeshReseedURLs)
	}
	want := "netid=" + strconv.FormatUint(uint64(netID), 10)
	// The errors name a URL by its place, never by its text, which may
	// carry a password put there by mistake and would be kept in the log.
	for i, raw := range urls {
		u, err := url.Parse(raw)
		if err != nil || len(raw) > maxMeshReseedURL || u.Scheme != "https" || u.Hostname() == "" ||
			u.User != nil || u.Fragment != "" || u.ForceQuery {
			return fmt.Errorf("p2p.mesh.reseed_urls[%d]: a reseed URL is an https:// URL without credentials or a fragment", i)
		}
		if p := u.Port(); p != "" {
			if n, err := strconv.Atoi(p); err != nil || n < 1 || n > 65535 {
				return fmt.Errorf("p2p.mesh.reseed_urls[%d]: the URL's port is not one from 1 to 65535", i)
			}
		}
		if u.RawQuery != want {
			return fmt.Errorf("p2p.mesh.reseed_urls[%d]: the URL's query must be exactly ?%s", i, want)
		}
	}
	return nil
}

// ValidMeshNetID reports whether id is a network ID a mesh can take: 1 to
// 255, and none of those reserved.
func ValidMeshNetID(id int) bool {
	if id < 1 || id > 255 {
		return false
	}
	_, reserved := reservedMeshNetIDs[uint32(id)]
	return !reserved
}

// RouterHashes decodes AllowRouters into 32-byte router identity hashes.
func (m Mesh) RouterHashes() ([][32]byte, error) {
	out := make([][32]byte, 0, len(m.AllowRouters))
	for _, raw := range m.AllowRouters {
		h, err := ParseRouterHash(raw)
		if err != nil {
			return nil, fmt.Errorf("p2p.mesh.allow_routers: %w", err)
		}
		out = append(out, h)
	}
	return out, nil
}

// AdvertiseAddr parses Advertise: an IP literal with a port, or the zero
// AddrPort when it is empty.
func (m Mesh) AdvertiseAddr() (netip.AddrPort, error) {
	raw := strings.TrimSpace(m.Advertise)
	if raw == "" {
		return netip.AddrPort{}, nil
	}
	ap, err := netip.ParseAddrPort(raw)
	addr := ap.Addr().Unmap()
	// IVNP advertises only an address other routers can dial: a unicast
	// one with no zone, and not link-local.
	if err != nil || ap.Port() == 0 || ap.Addr().Zone() != "" || !AdvertisableAddr(addr) {
		return netip.AddrPort{}, fmt.Errorf("p2p.mesh.advertise %q: an IP address and a port, such as 203.0.113.7:4243", raw)
	}
	return netip.AddrPortFrom(addr, ap.Port()), nil
}

// AdvertisableAddr reports whether IVNP would advertise addr to the other
// routers: a unicast address with no zone, not link-local, and not an IPv4
// address mapped into IPv6.
func AdvertisableAddr(addr netip.Addr) bool {
	return addr.Zone() == "" && !addr.Is4In6() && (addr.IsGlobalUnicast() || addr.IsLoopback())
}

// ValidateMesh checks the dedicated mesh with the rest of p2p: its own
// settings, and that an advertised address has a fixed port to forward to.
// Without p2p.listen the mesh listens on a port picked anew at each start.
func (p P2P) ValidateMesh() error {
	if err := p.Mesh.Validate(); err != nil {
		return err
	}
	if !p.Mesh.Enabled() || strings.TrimSpace(p.Mesh.Advertise) == "" {
		return nil
	}
	if strings.TrimSpace(p.Listen) == "" {
		return errors.New("p2p.mesh.advertise needs p2p.listen: without it the mesh listens on a port picked at each start")
	}
	advertise, _ := p.Mesh.AdvertiseAddr()
	host, port, err := p.HostPort()
	if err != nil {
		return err
	}
	if port == 0 {
		return fmt.Errorf("p2p.mesh.advertise needs p2p.listen with a fixed port, not %q", p.Listen)
	}
	// The mesh listens on p2p.listen's host, or on every IPv4 interface
	// when it names none, and IVNP advertises only an address of the
	// family it listens on.
	bindV4 := true
	if host != "" {
		bindV4 = netip.MustParseAddr(host).Is4()
	}
	if advertise.Addr().Is4() != bindV4 {
		return fmt.Errorf("p2p.mesh.advertise %q is not of the IP version p2p.listen %q listens on", p.Mesh.Advertise, p.Listen)
	}
	return nil
}

// LoadReseedCerts reads the reseed certificates ReseedCerts names.
func (m Mesh) LoadReseedCerts() ([][]byte, error) {
	out := make([][]byte, 0, len(m.ReseedCerts))
	for _, path := range m.ReseedCerts {
		body, err := readSmallFile(fsutil.ExpandHome(strings.TrimSpace(path)), maxCertBytes)
		if err != nil {
			return nil, fmt.Errorf("p2p.mesh.reseed_certs: %w", err)
		}
		out = append(out, body)
	}
	return out, nil
}

// maxCertBytes bounds one reseed certificate: a PEM certificate is a few
// kilobytes.
const maxCertBytes = 64 << 10

// readSmallFile reads a regular file of at most limit bytes, holding the
// limit to what it reads, so that a file swapped or grown after it is
// opened does not slip past it. It opens without blocking, so that a FIFO
// put where a file belongs is refused rather than left to hang the daemon.
func readSmallFile(path string, limit int64) ([]byte, error) {
	f, err := openNonBlock(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: not a regular file", path)
	}
	body, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("%s: larger than %d bytes", path, limit)
	}
	return body, nil
}

// Floodfill is one floodfill entry read: its RouterInfo bytes, where it
// sits in Mesh.Floodfills and as it is written there, and whether it came
// from a file, which can be caught half written.
type Floodfill struct {
	Index      int
	Entry      string
	FromFile   bool
	RouterInfo []byte
}

// LoadFloodfills reads the signed RouterInfos Floodfills holds or names. It
// does not parse or verify them; the IVNP host does.
//
// A file that cannot be read now, gone or not yet synced, is left out and
// reported in skipped, so that one bootstrap node's file gone does not keep
// the others from seeding the mesh. An entry that is neither a file, nor
// the path of one, nor base64 is a mistake in the configuration, and fails.
func (m Mesh) LoadFloodfills() (loaded []Floodfill, skipped []error, err error) {
	for i, entry := range m.Floodfills {
		if m.relativeLeftOut && relativeFloodfill(entry) {
			continue
		}
		ri, fromFile, err := loadRouterInfo(entry)
		var unreadable *unreadableFileError
		switch {
		case errors.As(err, &unreadable):
			skipped = append(skipped, fmt.Errorf("p2p.mesh.floodfills[%d] %w", i, err))
		case err != nil:
			return nil, nil, fmt.Errorf("p2p.mesh.floodfills[%d]: %w", i, err)
		default:
			loaded = append(loaded, Floodfill{Index: i, Entry: strings.TrimSpace(entry), FromFile: fromFile, RouterInfo: ri})
		}
	}
	return loaded, skipped, nil
}

// unreadableFileError is a floodfill file that cannot be read as one now.
type unreadableFileError struct {
	path string
	err  error
}

func (e *unreadableFileError) Error() string { return e.path + ": " + e.err.Error() }
func (e *unreadableFileError) Unwrap() error { return e.err }

// maxRouterInfoBytes bounds one RouterInfo read from a file: a RouterInfo
// is a few hundred bytes to a few kilobytes.
const maxRouterInfoBytes = 64 << 10

// minRouterInfoBytes is less than any signed RouterInfo: its identity
// alone is at least 387 bytes. Text that decodes to less is not one.
const minRouterInfoBytes = 387

// loadRouterInfo reads one floodfill entry: a file holding a RouterInfo
// (a node's mesh-router.json, or the RouterInfo raw or as base64 text), or
// the base64 text itself. An entry that is no RouterInfo's base64 but has a
// path's marks ('.', a separator, a leading '~') is the path of a file that
// is not there now.
func loadRouterInfo(entry string) (ri []byte, fromFile bool, err error) {
	entry = strings.TrimSpace(entry)
	if entry == "" {
		return nil, false, errors.New("an empty entry")
	}
	path := fsutil.ExpandHome(entry)
	unreadable := func(err error) error { return &unreadableFileError{path: entry, err: err} }
	// A file there by an odd name, as one with a colon, is read as one;
	// what names none is looked at for the mistakes most made.
	_, statErr := os.Stat(path)
	if statErr != nil && addressLike(entry) {
		if _, err := netip.ParseAddrPort(entry); err == nil {
			return nil, false, errors.New("an IP address and port, not a RouterInfo: give the path of the node's mesh-router.json")
		}
		if _, err := netip.ParseAddr(entry); err == nil {
			return nil, false, errors.New("an IP address, not a RouterInfo: give the path of the node's mesh-router.json")
		}
		if hostPort.MatchString(strings.ReplaceAll(entry, " ", "")) {
			return nil, false, errors.New("a host and port, not a RouterInfo: give the path of the node's mesh-router.json")
		}
		if isHostName(entry) {
			return nil, false, errors.New("a host name, not a RouterInfo: give the path of the node's mesh-router.json")
		}
		if remoteLocation(entry) {
			return nil, false, errors.New("a file on another machine, as scp names one: the daemon copies no RouterInfo; give the path of a local copy of the node's mesh-router.json")
		}
		if urlScheme.MatchString(entry) {
			// Said without the URL, which may carry a password or a token.
			return nil, false, errors.New("a URL: the daemon fetches no RouterInfo; give the path of a local copy of the node's mesh-router.json, or use reseed_urls")
		}
		return nil, false, fmt.Errorf("%q is a destination address, not a RouterInfo; use the path of the node's mesh-router.json", entry)
	}
	if statErr == nil {
		body, err := readSmallFile(path, maxRouterInfoBytes)
		if err != nil {
			return nil, true, unreadable(err)
		}
		// A mesh-router.json is a JSON object. A raw RouterInfo can start
		// with '{' too, but is no JSON, and is taken as it is; so is a
		// mesh-router.json cut short, which the host then fails to parse
		// and leaves out as a file half written.
		var rec map[string]json.RawMessage
		if json.Unmarshal(body, &rec) == nil {
			var text string
			if json.Unmarshal(rec["router_info"], &text) != nil || text == "" {
				return nil, true, unreadable(errors.New("JSON without a router_info"))
			}
			ri, err := decodeBase64(text)
			if err != nil {
				return nil, true, unreadable(errors.New("router_info is not base64"))
			}
			return ri, true, nil
		}
		if ri, err := decodeBase64(strings.TrimSpace(string(body))); err == nil && len(ri) >= minRouterInfoBytes {
			return ri, true, nil
		}
		return body, true, nil
	}
	// A name under a folder that is there, below the root (the file's
	// own, or one above it, as /Users or /mnt with the rest not synced or
	// mounted yet), is a file gone for a moment, whatever letters it is
	// written in, long as it may be: base64 pasted names no folder that is.
	// Two paths run together on lines, or a name too long to be one, are
	// no file gone.
	if !strings.ContainsAny(entry, "\r\n") && !errors.Is(statErr, syscall.ENAMETOOLONG) && underAFolderThatIs(path) {
		return nil, true, unreadable(statErr)
	}
	// Base64 pasted keeps to one alphabet; a path mixing them, long as it
	// may be, is none, whatever a lenient decoding would make of it.
	if ri, err := decodeBase64(entry); err == nil && len(ri) >= minRouterInfoBytes && oneBase64Alphabet(entry) {
		return ri, false, nil
	}
	// Text as long as a RouterInfo's base64, of nothing but the letters
	// of one of its alphabets, is one pasted, cut short or mistyped: a
	// mistake, not a path.
	if len(entry) >= minRouterInfoBase64 && isBase64Text(entry) && oneBase64Alphabet(entry) {
		return nil, false, fmt.Errorf("%s: a base64 RouterInfo cut short or mistyped", clip(entry))
	}
	if looksLikePath(entry) && !errors.Is(statErr, syscall.ENAMETOOLONG) {
		return nil, true, unreadable(statErr)
	}
	return nil, false, fmt.Errorf("%s: neither a file nor a base64 RouterInfo; give a file's full path, or one from ./ or ~/", clip(entry))
}

// looksLikePath reports whether an entry that names no file now is the path
// of one gone rather than text pasted wrong: it starts as a path does, or
// holds a path's separators or a dot and none of the quotes, commas, spaces
// or '+' and '=' that pasted base64 or JSON carries.
func looksLikePath(entry string) bool {
	if strings.ContainsAny(entry, "\r\n") {
		return false // wrapped text pasted, not a path
	}
	// A path written from home, from here or above, or a drive is one,
	// whatever letters follow.
	for _, prefix := range []string{"./", "../", ".\\", "..\\", "~/", "~\\"} {
		if strings.HasPrefix(entry, prefix) {
			return true
		}
	}
	if entry == "~" || filepathVolume(entry) {
		return true
	}
	// base64 pasted, a piece of it, or with what a paste brings about it
	// (spaces, quotes, a comma), is no path, though it start with a slash,
	// as base64 may.
	if pastedBase64(entry) {
		return false
	}
	for _, prefix := range []string{"/", "\\"} {
		if strings.HasPrefix(entry, prefix) {
			return true
		}
	}
	// A name with a file's extension and nothing pasted text carries is a
	// file's, though it holds '=' or '+' as I2P base64 does (the
	// routerInfo-<hash>.dat ivnp-reseed hands out), or spaces (mesh-router
	// (1).json, Team Mesh/...).
	if fileExtension.MatchString(entry) && !strings.ContainsAny(entry, "\"',;\t{}[]") {
		return true
	}
	// Without such a start, base64 letters alone are a path only as a
	// short one into a folder (seeds/routerA), as Settings takes it; else
	// a line of a RouterInfo's base64 pasted: a relative path is written
	// from ./, or has a file's extension.
	if isBase64Text(entry) {
		// A long one too when it mixes base64's alphabets, as no base64
		// does ('/' with '-' or '_').
		return strings.ContainsAny(entry, "/\\") && (len(entry) < minPastedBase64 || !oneBase64Alphabet(entry))
	}
	// A path into a folder may have spaces in its names (Team Mesh/primary).
	return strings.ContainsAny(entry, "./\\") && !strings.ContainsAny(entry, "+=\"',;\t\r\n")
}

// hostPort matches a host name and port, as ff1.corp.example:4243.
var hostPort = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?:[0-9]{1,5}$`)

// fileExtension matches a name ending in a file's extension, which base64,
// having no '.', never does.
var fileExtension = regexp.MustCompile(`\.[A-Za-z0-9]{1,8}$`)

// filepathVolume reports whether s starts with a Windows drive, as C:\.
func filepathVolume(s string) bool {
	return len(s) >= 3 && s[1] == ':' && (s[2] == '\\' || s[2] == '/') &&
		(s[0] >= 'A' && s[0] <= 'Z' || s[0] >= 'a' && s[0] <= 'z')
}

// hostName is a host name of two dots or more, its last label letters.
var hostName = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?)+\.[A-Za-z]{2,}$`)

// routerInfoFileExt is the extension a RouterInfo's file is named with,
// or a copy kept of one.
var routerInfoFileExt = regexp.MustCompile(`(?i)\.(json|dat|txt|b64|bin|info|bak|old|orig|tmp)$`)

// urlScheme matches an entry that is a URL of any scheme, as https://,
// sftp://, x:// or file:/srv/x; a Windows drive (C:\ or C:/) has a
// one-letter "scheme" and no "//", which this leaves to be a path.
var urlScheme = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*://|^[A-Za-z][A-Za-z0-9+.-]+:`)

// OneLineFloodfill is a floodfill entry as one line: base64 text pasted
// wrapped into lines, which the daemon reads whitespace and all, joined
// back, so that a list edited one entry per line keeps it whole. An entry
// of one line is left as it is, a path may hold spaces; so is one of lines
// that are no base64 joined (two paths run together), which the daemon
// refuses as written.
func OneLineFloodfill(entry string) string {
	trimmed := strings.TrimSpace(entry)
	if !strings.ContainsAny(trimmed, "\r\n") {
		return trimmed
	}
	// Joined only as the daemon reads the lines: split where decodeBase64
	// drops what it drops, into a RouterInfo's base64 of one alphabet, as
	// long as one. Two paths of base64's letters run together
	// (/srv/mesh/ff1, /srv/mesh/ff2) are not.
	joined := strings.Join(strings.FieldsFunc(trimmed, func(r rune) bool { return strings.ContainsRune(" \t\r\n", r) }), "")
	if isBase64Text(joined) && oneBase64Alphabet(joined) && len(joined) >= minRouterInfoBase64 {
		return joined
	}
	return trimmed
}

// clip shortens an entry for an error, marking what it leaves out.
func clip(s string) string {
	if r := []rune(s); len(r) > 24 {
		return string(r[:24]) + "…"
	}
	return s
}

// minPastedBase64 is the length past which text of base64's letters alone
// is taken for base64 pasted (a RouterInfo's, or a piece of one), not a
// relative path written in those letters.
const minPastedBase64 = 64

// minRouterInfoBase64 is the length of the shortest RouterInfo's base64.
const minRouterInfoBase64 = (minRouterInfoBytes + 2) / 3 * 4

// isBase64Text reports whether s is made of base64 letters alone, in any of
// the alphabets decodeBase64 takes.
func isBase64Text(s string) bool {
	for _, r := range s {
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r >= '0' && r <= '9',
			r == '+', r == '/', r == '-', r == '~', r == '_', r == '=':
		default:
			return false
		}
	}
	return true
}

// decodeBase64 decodes standard, URL-safe or I2P base64, padded or not.
// I2P's alphabet swaps '+' and '/' for '-' and '~'.
func decodeBase64(s string) ([]byte, error) {
	s = strings.Map(func(r rune) rune {
		switch r {
		case '-':
			return '+'
		case '~', '_':
			return '/'
		case '\n', '\r', '\t', ' ':
			return -1
		}
		return r
	}, s)
	s = strings.TrimRight(s, "=")
	return base64.RawStdEncoding.DecodeString(s)
}

// ParseRouterHash decodes a router identity hash written in I2P base64
// (44 characters, as IVNP prints it) or standard base64.
func ParseRouterHash(raw string) ([32]byte, error) {
	var h [32]byte
	s := strings.TrimSpace(raw)
	b, err := decodeBase64(s)
	if err != nil || len(b) != len(h) {
		if strings.HasSuffix(strings.ToLower(s), ".b32.i2p") {
			return h, fmt.Errorf("%q is a destination address, not a router hash; use the router_hash of the node's mesh-router.json", raw)
		}
		return h, fmt.Errorf("%q is not a router hash (32 bytes in base64)", raw)
	}
	copy(h[:], b)
	return h, nil
}

// EncodeRouterHash writes a router identity hash in I2P base64.
func EncodeRouterHash(h [32]byte) string {
	return strings.NewReplacer("+", "-", "/", "~").Replace(base64.StdEncoding.EncodeToString(h[:]))
}

// RemoveMeshRouterFile takes away the MeshRouterFile in dir, left from a
// mesh the daemon is no longer on, so that no one is handed a router of it.
func RemoveMeshRouterFile(dir string) error {
	if dir == "" {
		return nil
	}
	if err := os.Remove(filepath.Join(dir, MeshRouterFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// MeshRouterRecord is what the daemon keeps in MeshRouterFile.
type MeshRouterRecord struct {
	Network    string `json:"network"`
	NetID      int    `json:"net_id"`
	RouterHash string `json:"router_hash"`
	RouterInfo string `json:"router_info"`
}

// ReadMeshRouterRecord reads the MeshRouterFile in dir, under the same
// bounds as the files the mesh's settings name.
func ReadMeshRouterRecord(dir string) (MeshRouterRecord, error) {
	var rec MeshRouterRecord
	body, err := readSmallFile(filepath.Join(dir, MeshRouterFile), maxRouterInfoBytes)
	if err != nil {
		return rec, err
	}
	err = json.Unmarshal(body, &rec)
	return rec, err
}

// p2pFields is P2P's own decoding, without its methods.
type p2pFields P2P

// UnmarshalJSON decodes p2p. A mesh block written twice (as pasted twice,
// in any case) would have the last quietly take the place of the first,
// exclusive and all: it is a mesh that does not read, failing closed.
func (p *P2P) UnmarshalJSON(data []byte) error {
	if err := json.Unmarshal(data, (*p2pFields)(p)); err != nil {
		return err
	}
	if blocks := keyValues(data, "mesh"); len(blocks) > 1 {
		p.Mesh.writtenTwice(blocks)
	}
	return nil
}

// MarshalJSON writes p2p, a mesh written twice back as it was, every block
// in order, so that it reads again as written twice until it is fixed.
func (p P2P) MarshalJSON() ([]byte, error) {
	if len(p.Mesh.blocks) < 2 {
		return json.Marshal(p2pFields(p))
	}
	q := p
	q.Mesh = Mesh{}
	body, err := json.Marshal(p2pFields(q))
	if err != nil {
		return nil, err
	}
	out := append([]byte(nil), body[:len(body)-1]...)
	for i, b := range p.Mesh.blocks {
		if i > 0 || len(body) > 2 {
			out = append(out, ',')
		}
		out = append(out, `"mesh":`...)
		out = append(out, b...)
	}
	return append(out, '}'), nil
}

// writtenTwice marks the mesh as written more than once, blocks the ones
// written, in order: it does not read, and fails closed.
func (m *Mesh) writtenTwice(blocks []json.RawMessage) {
	twice := errors.New("p2p.mesh is written twice")
	if m.decodeErr != nil && m.blocks == nil {
		twice = fmt.Errorf("%w; %w", twice, m.decodeErr)
	}
	raw, _ := json.Marshal(blocks)
	m.blocks, m.raw, m.decodeErr, m.failClosed, m.netIDRead = blocks, raw, twice, true, false
	m.Exclusive, m.Admission, m.saysNotExclusive = true, MeshAdmissionAllowlist, false
}

// keyValues is every value of the JSON object data under a key encoding/json
// takes for key, in order; nil when data is no object.
func keyValues(data []byte, key string) []json.RawMessage {
	var out []json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(data))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil
	}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return out
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return out
		}
		if k, _ := tok.(string); foldKey(k) == key {
			// Kept compact, as a save writes it back indented.
			var c bytes.Buffer
			if json.Compact(&c, v) != nil {
				c.Reset()
				c.Write(bytes.TrimSpace(v))
			}
			out = append(out, c.Bytes())
		}
	}
	return out
}

// configFields is Config's own decoding, without its methods.
type configFields Config

// UnmarshalJSON decodes a config.json. Its p2p is the file's alone: what it
// does not say is the default (the zero P2P), though the Config decoded
// onto held more (as the daemon's, read again before a write), so that a
// mesh left, or IVNP turned back on by leaving disabled out, is not
// written back as it was; and a mesh written in two p2p blocks is written
// twice.
func (c *Config) UnmarshalJSON(data []byte) error {
	c.P2P = P2P{}
	if err := json.Unmarshal(data, (*configFields)(c)); err != nil {
		return err
	}
	c.meshAcrossP2P(data)
	return nil
}

// meshAcrossP2P marks a mesh written in more than one p2p block of a
// config.json as written twice: encoding/json would keep the last.
func (c *Config) meshAcrossP2P(body []byte) {
	p2ps := keyValues(body, "p2p")
	if len(p2ps) < 2 {
		return
	}
	var blocks []json.RawMessage
	for _, p := range p2ps {
		blocks = append(blocks, keyValues(p, "mesh")...)
	}
	if len(blocks) > 1 {
		c.P2P.Mesh.writtenTwice(blocks)
	}
}

// foldKey folds a JSON key as encoding/json matches it to a field: each
// rune to the least of its simple case folding, ASCII letters to lower
// case. A key it takes for a field (as "meſh" for mesh) is counted as that
// field; one it does not (as "advertıse") is not.
func foldKey(key string) string {
	return strings.Map(func(r rune) rune {
		for {
			r2 := unicode.SimpleFold(r)
			if r2 <= r {
				r = r2
				break
			}
			r = r2
		}
		if 'A' <= r && r <= 'Z' {
			r += 'a' - 'A'
		}
		return r
	}, key)
}

// WithoutRelativeFiles is the mesh to check from a page run elsewhere than
// the daemon: a reseed certificate or a floodfill file named by a relative
// path is the daemon's to read, from where it runs, and is left out, the
// reseed URLs with the last certificate. An address written as a floodfill
// is kept, a mistake wherever it is read.
func (m Mesh) WithoutRelativeFiles() Mesh {
	var certs []string
	for _, c := range m.ReseedCerts {
		// A certificate is always a file's path.
		if t := strings.TrimSpace(c); t == "" || filepath.IsAbs(fsutil.ExpandHome(t)) {
			certs = append(certs, c)
		}
	}
	relative := slices.ContainsFunc(m.Floodfills, relativeFloodfill)
	if len(certs) == len(m.ReseedCerts) && !relative {
		return m
	}
	m = m.Clone()
	if relative {
		// The floodfills named by relative paths stay where they are
		// written, so a mistake after them is told by its own index, and
		// are passed over when read. The routers of those are not here to
		// allow: what is checked is the files, the allowlist checked as
		// written.
		m.relativeLeftOut = true
		m.Admission = MeshAdmissionOpen
	}
	m.ReseedCerts = certs
	if len(certs) == 0 {
		m.ReseedURLs = nil
	}
	return m
}

// NetIDThatReads is the mesh's network ID and whether it is known: always
// for a mesh that read; for one that did not, when net_id was written once,
// as a whole number, and the mesh once.
func (m Mesh) NetIDThatReads() (int, bool) {
	return m.NetID, m.decodeErr == nil || m.netIDRead
}

// addressLike reports whether a floodfill entry is written as an address
// (an IP, a host and port, a URL, a destination) rather than a RouterInfo
// or the path of one.
func addressLike(entry string) bool {
	if _, err := netip.ParseAddrPort(entry); err == nil {
		return true
	}
	if _, err := netip.ParseAddr(entry); err == nil {
		return true
	}
	if hostPort.MatchString(strings.ReplaceAll(entry, " ", "")) || urlScheme.MatchString(entry) {
		return true
	}
	// A host name of two dots or more (seed.mesh.lan), its last label no
	// RouterInfo file's extension, is an address, not a file's name.
	if isHostName(entry) {
		return true
	}
	if remoteLocation(entry) {
		return true
	}
	return strings.HasSuffix(strings.ToLower(entry), ".b32.i2p") && !strings.ContainsAny(entry, "/\\")
}

// remoteLocation reports whether entry names a file on another machine, as
// scp writes one: a host before a ':' ahead of any folder, the host a
// user@ one, an IP, a bracketed one or a name (admin@ff1:/etc/mako/mesh-router.json,
// 10.0.0.5:/etc/..., [fe80::1]:/..., 10.0.0.5:4243/). A drive (C:\) is no
// such host.
func remoteLocation(entry string) bool {
	head := entry
	if i := strings.IndexAny(head, "/\\"); i >= 0 {
		head = head[:i]
	}
	if strings.HasPrefix(head, "[") {
		return strings.Contains(head, "]:")
	}
	i := strings.IndexByte(head, ':')
	if i <= 0 {
		return false
	}
	if strings.HasPrefix(entry[i+1:], "//") {
		return false // a URL's scheme, told as a URL
	}
	host := head[:i]
	if strings.Contains(host, "@") {
		return true
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return true
	}
	// A host's name, of letters, digits, dashes and dots, longer than a
	// drive's one letter (01-ff.corp.example:/etc/...).
	return len(host) > 1 && scpHost.MatchString(host)
}

// scpHost is a host's name as scp writes one before its ':'.
var scpHost = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?$`)

// pastedBase64 reports whether entry is base64 pasted, a RouterInfo's or a
// piece of one: base64's letters alone, longer than a path is written, told
// without the spaces, quotes, commas and semicolons a paste brings.
func pastedBase64(entry string) bool {
	bare := strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || strings.ContainsRune("\"',;", r) {
			return -1
		}
		return r
	}, entry)
	// An ellipsis after it, as a long value is shown cut short, is the
	// paste's too.
	bare = strings.TrimRight(bare, ".…")
	return len(bare) >= minPastedBase64 && isBase64Text(bare) && oneBase64Alphabet(bare)
}

// oneBase64Alphabet reports whether text keeps to one base64 alphabet, as
// base64 does: the standard one ('+', '/'), the URL one ('-', '_') or I2P's
// ('-', '~'). A path mixes them ('/' with '-', '_' or '~').
func oneBase64Alphabet(text string) bool {
	std := strings.ContainsAny(text, "+/")
	url := strings.ContainsAny(text, "_")
	i2p := strings.ContainsAny(text, "~")
	dash := strings.ContainsAny(text, "-")
	switch {
	case std:
		return !dash && !url && !i2p
	case url:
		return !i2p
	default:
		return true
	}
}

// isHostName reports whether entry is a host name of two dots or more, a
// DNS name's root dot after it or not, its last label no RouterInfo file's
// extension.
func isHostName(entry string) bool {
	h := strings.TrimSuffix(entry, ".")
	return hostName.MatchString(h) && !routerInfoFileExt.MatchString(h)
}

// underAFolderThatIs reports whether a folder above path, below the root
// and other than ".", is there.
func underAFolderThatIs(path string) bool {
	for dir := filepath.Dir(path); dir != "." && filepath.Dir(dir) != dir; dir = filepath.Dir(dir) {
		if fi, err := os.Stat(dir); err == nil && fi.IsDir() {
			return true
		}
	}
	return false
}

// relativeFloodfill reports whether a floodfill entry is a file named by a
// relative path, the daemon's to find from where it runs.
func relativeFloodfill(entry string) bool {
	t := strings.TrimSpace(entry)
	// Text in quotes, as a router_info pasted with them, or JSON, as a
	// whole mesh-router.json pasted on one line, is no path: it is
	// checked here, and refused as the daemon would.
	if t == "" || addressLike(t) || filepath.IsAbs(fsutil.ExpandHome(t)) || strings.ContainsAny(t[:1], "\"'{[") {
		return false
	}
	// What could be a RouterInfo's base64, or a piece of one pasted,
	// is checked here as one, whatever it starts with.
	if pastedBase64(t) {
		return false
	}
	// A path as one is written, or a short one in base64's letters
	// (seeds/routerA), or a file of that name here, is the daemon's to
	// find from where it runs; anything else (a router_info with a
	// comma or a label about it) is checked here, and refused.
	if looksLikePath(t) {
		return true
	}
	_, err := os.Stat(t)
	return err == nil
}
