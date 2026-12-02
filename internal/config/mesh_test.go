package config

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestMeshOffByDefault(t *testing.T) {
	var p P2P
	if p.Mesh.Enabled() {
		t.Fatal("a zero mesh is on")
	}
	if err := p.Mesh.Validate(); err != nil {
		t.Fatalf("a mesh that is off does not validate: %v", err)
	}
	body, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "mesh") {
		t.Fatalf("a mesh that is off is written out: %s", body)
	}
}

// The mesh's network handle, under which IVNP keeps the router's identity,
// follows the network ID alone.
func TestMeshNetworkName(t *testing.T) {
	if got := (Mesh{NetID: 42, Admission: "allowlist"}).NetworkName(); got != "mesh_42" {
		t.Fatalf("NetworkName = %q, want mesh_42", got)
	}
}

func TestMeshValidate(t *testing.T) {
	hash := EncodeRouterHash([32]byte{1, 2, 3})
	for _, tc := range []struct {
		name string
		mesh Mesh
		want string // a substring of the error, "" for none
	}{
		{"minimal", Mesh{NetID: 42}, ""},
		{"net id too large", Mesh{NetID: 256}, "1 to 255"},
		{"public i2p", Mesh{NetID: 2}, "public I2P"},
		{"ivnp_net", Mesh{NetID: 105}, "ivnp_net"},
		{"testnet", Mesh{NetID: 106}, "testnet"},
		{"lan", Mesh{NetID: 109}, "lan"},
		{"reseed ok", Mesh{NetID: 42, ReseedURLs: []string{"https://seed.corp.example/i2pseeds.su3?netid=42"}, ReseedCerts: []string{"seed.crt"}}, ""},
		{"reseed without cert", Mesh{NetID: 42, ReseedURLs: []string{"https://seed.corp.example/i2pseeds.su3?netid=42"}}, "certificate"},
		{"reseed http", Mesh{NetID: 42, ReseedURLs: []string{"http://seed.corp.example/i2pseeds.su3?netid=42"}, ReseedCerts: []string{"c"}}, "https://"},
		{"reseed wrong netid", Mesh{NetID: 42, ReseedURLs: []string{"https://seed.corp.example/i2pseeds.su3?netid=43"}, ReseedCerts: []string{"c"}}, "?netid=42"},
		{"reseed no query", Mesh{NetID: 42, ReseedURLs: []string{"https://seed.corp.example/net/42/i2pseeds.su3"}, ReseedCerts: []string{"c"}}, "?netid=42"},
		{"reseed credentials", Mesh{NetID: 42, ReseedURLs: []string{"https://u:p@seed.corp.example/i2pseeds.su3?netid=42"}, ReseedCerts: []string{"c"}}, "credentials"},
		{"admission unknown", Mesh{NetID: 42, Admission: "closed"}, "allowlist"},
		{"allowlist", Mesh{NetID: 42, Admission: "allowlist", AllowRouters: []string{hash}}, ""},
		{"allowlist upper", Mesh{NetID: 42, Admission: "Allowlist", AllowRouters: []string{hash}}, ""},
		{"allowlist empty", Mesh{NetID: 42, Admission: "allowlist"}, "admits no one"},
		{"allowlist floodfills only", Mesh{NetID: 42, Admission: "allowlist", Floodfills: []string{"ff.dat"}}, ""},
		{"bad hash", Mesh{NetID: 42, AllowRouters: []string{"abc"}}, "not a router hash"},
		{"destination for hash", Mesh{NetID: 42, AllowRouters: []string{strings.Repeat("a", 52) + ".b32.i2p"}}, "destination address"},
		{"advertise", Mesh{NetID: 42, Advertise: "203.0.113.7:4243"}, ""},
		{"advertise v6", Mesh{NetID: 42, Advertise: "[2001:db8::1]:4243"}, ""},
		{"advertise no port", Mesh{NetID: 42, Advertise: "203.0.113.7"}, "IP address and a port"},
		{"advertise zero port", Mesh{NetID: 42, Advertise: "203.0.113.7:0"}, "IP address and a port"},
		{"advertise hostname", Mesh{NetID: 42, Advertise: "seed.example:4243"}, "IP address and a port"},
		{"advertise unspecified", Mesh{NetID: 42, Advertise: "0.0.0.0:4243"}, "IP address and a port"},
		{"advertise mapped unspecified", Mesh{NetID: 42, Advertise: "[::ffff:0.0.0.0]:4243"}, "IP address and a port"},
		{"advertise v6 unspecified", Mesh{NetID: 42, Advertise: "[::]:4243"}, "IP address and a port"},
		{"advertise multicast", Mesh{NetID: 42, Advertise: "224.0.0.1:4243"}, "IP address and a port"},
		{"advertise link-local", Mesh{NetID: 42, Advertise: "169.254.1.1:4243"}, "IP address and a port"},
		{"advertise link-local v6", Mesh{NetID: 42, Advertise: "[fe80::1]:4243"}, "IP address and a port"},
		{"advertise zone", Mesh{NetID: 42, Advertise: "[2001:db8::1%lo0]:4243"}, "IP address and a port"},
		{"advertise mapped zone", Mesh{NetID: 42, Advertise: "[::ffff:203.0.113.7%en0]:4243"}, "IP address and a port"},
		{"advertise private", Mesh{NetID: 42, Advertise: "10.0.0.5:4243"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.mesh.Validate()
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("Validate() = %v, want nil", err)
			case tc.want != "" && err == nil:
				t.Fatalf("Validate() = nil, want an error with %q", tc.want)
			case tc.want != "" && !strings.Contains(err.Error(), tc.want):
				t.Fatalf("Validate() = %v, want an error with %q", err, tc.want)
			}
		})
	}
}

func TestMeshAdvertiseMapped(t *testing.T) {
	got, err := (Mesh{NetID: 42, Advertise: "[::ffff:203.0.113.7]:4243"}).AdvertiseAddr()
	if err != nil || got.String() != "203.0.113.7:4243" {
		t.Fatalf("AdvertiseAddr = %v, %v; want 203.0.113.7:4243", got, err)
	}
}

// An advertised address needs p2p.listen's fixed port: without it the
// mesh listens on a port picked at each start.
func TestMeshAdvertiseNeedsListen(t *testing.T) {
	m := Mesh{NetID: 42, Advertise: "203.0.113.7:4243"}
	if err := (P2P{Mesh: m}).ValidateMesh(); err == nil || !strings.Contains(err.Error(), "p2p.listen") {
		t.Fatalf("ValidateMesh without listen = %v, want an error naming p2p.listen", err)
	}
	if err := (P2P{Listen: "0.0.0.0:4243", Mesh: m}).ValidateMesh(); err != nil {
		t.Fatalf("ValidateMesh with listen = %v", err)
	}
	if err := (P2P{Mesh: Mesh{NetID: 42}}).ValidateMesh(); err != nil {
		t.Fatalf("ValidateMesh without advertise = %v", err)
	}
	// IVNP advertises only an address of the family it listens on.
	for _, tc := range []struct {
		listen, advertise string
		ok                bool
	}{
		{":4243", "203.0.113.7:4243", true},
		{":4243", "[2001:db8::1]:4243", false},
		{"[::]:4243", "[2001:db8::1]:4243", true},
		{"[::]:4243", "203.0.113.7:4243", false},
		{"10.0.0.5:4243", "203.0.113.7:4243", true},
		{"127.0.0.1:0", "127.0.0.1:4243", false}, // no fixed port to forward to
	} {
		err := (P2P{Listen: tc.listen, Mesh: Mesh{NetID: 42, Advertise: tc.advertise}}).ValidateMesh()
		if (err == nil) != tc.ok {
			t.Fatalf("ValidateMesh(listen %s, advertise %s) = %v, want ok=%v", tc.listen, tc.advertise, err, tc.ok)
		}
	}
}

func TestRouterHashRoundTrip(t *testing.T) {
	var h [32]byte
	for i := range h {
		h[i] = byte(i*7 + 250) // exercises '+' and '/' in standard base64
	}
	enc := EncodeRouterHash(h)
	if len(enc) != 44 || strings.ContainsAny(enc, "+/") {
		t.Fatalf("EncodeRouterHash = %q, want 44 characters of I2P base64", enc)
	}
	for _, s := range []string{enc, " " + enc + "\n", base64.StdEncoding.EncodeToString(h[:]), base64.RawStdEncoding.EncodeToString(h[:])} {
		got, err := ParseRouterHash(s)
		if err != nil || got != h {
			t.Fatalf("ParseRouterHash(%q) = %x, %v; want %x", s, got, err, h)
		}
	}
}

func TestMeshLoadFloodfills(t *testing.T) {
	dir := t.TempDir()
	ri := bytes.Repeat([]byte{0xfb, 0xef, 0x01}, 200) // stands in for a RouterInfo: the loader does not parse it
	b64 := base64.StdEncoding.EncodeToString(ri)
	i2p := strings.NewReplacer("+", "-", "/", "~").Replace(b64)

	raw := filepath.Join(dir, "raw.dat")
	text := filepath.Join(dir, "router.info")
	if err := os.WriteFile(raw, ri, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(text, []byte(b64+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(dir, MeshRouterFile)
	if err := os.WriteFile(record, []byte(`{"network": "mesh_42", "net_id": 42, "router_hash": "x", "router_info": "`+b64+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	m := Mesh{NetID: 42, Floodfills: []string{raw, text, b64, i2p, record}}
	got, skipped, err := m.LoadFloodfills()
	if err != nil || len(skipped) != 0 {
		t.Fatalf("LoadFloodfills: %v, skipped %v", err, skipped)
	}
	if len(got) != 5 {
		t.Fatalf("LoadFloodfills returned %d RouterInfos, want 5", len(got))
	}
	for i, g := range got {
		if !bytes.Equal(g.RouterInfo, ri) || g.Index != i || g.FromFile != (i != 2 && i != 3) {
			t.Fatalf("floodfill %d = index %d, from a file %v, %d bytes; want the RouterInfo at %d", i, g.Index, g.FromFile, len(g.RouterInfo), i)
		}
	}

	// A raw RouterInfo whose first byte is '{' is no JSON, and loads raw.
	brace := append([]byte{'{'}, ri[1:]...)
	braceFile := filepath.Join(dir, "brace.dat")
	if err := os.WriteFile(braceFile, brace, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, _, err := (Mesh{NetID: 42, Floodfills: []string{braceFile}}).LoadFloodfills(); err != nil || len(got) != 1 || !bytes.Equal(got[0].RouterInfo, brace) {
		t.Fatalf("a raw RouterInfo starting with '{' = %v", err)
	}
	noInfo := filepath.Join(dir, "other.json")
	if err := os.WriteFile(noInfo, []byte(`{"router_hash": "x"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// A file that cannot be read now is left out, and the rest load: one
	// bootstrap node's file gone must not keep the others from seeding.
	// A path without an extension counts as one, and an entry's index is
	// kept for what is said of it.
	for _, gone := range []string{filepath.Join(dir, "missing.dat"), "~/missing.dat", "/no-such-dir/primary", noInfo, dir} {
		got, skipped, err := (Mesh{NetID: 42, Floodfills: []string{gone, raw}}).LoadFloodfills()
		if err != nil || len(skipped) != 1 || len(got) != 1 || !bytes.Equal(got[0].RouterInfo, ri) || got[0].Index != 1 {
			t.Fatalf("LoadFloodfills(%q, raw) = %d, skipped %v, %v; want the raw one and %q left out", gone, len(got), skipped, err, gone)
		}
		if !strings.Contains(skipped[0].Error(), "floodfills[0]") {
			t.Fatalf("skipped %q does not name its index", skipped[0])
		}
	}
	// An entry that is neither a file nor base64 is a mistake in the
	// configuration.
	for _, bad := range []string{"short", "", strings.Repeat("a", 52) + ".b32.i2p"} {
		if _, _, err := (Mesh{NetID: 42, Floodfills: []string{bad}}).LoadFloodfills(); err == nil {
			t.Fatalf("LoadFloodfills(%q) = nil error", bad)
		}
	}
}

func TestMeshCloneIsDeep(t *testing.T) {
	m := Mesh{NetID: 42, ReseedURLs: []string{"a"}, ReseedCerts: []string{"b"}, Floodfills: []string{"c"}, AllowRouters: []string{"d"}}
	c := m.Clone()
	c.ReseedURLs[0], c.ReseedCerts[0], c.Floodfills[0], c.AllowRouters[0] = "x", "x", "x", "x"
	if m.ReseedURLs[0] != "a" || m.ReseedCerts[0] != "b" || m.Floodfills[0] != "c" || m.AllowRouters[0] != "d" {
		t.Fatalf("Clone shares its lists: %+v", m)
	}
}

func TestMeshLoadReseedCerts(t *testing.T) {
	dir := t.TempDir()
	cert := filepath.Join(dir, "reseed.crt")
	if err := os.WriteFile(cert, []byte("-----BEGIN CERTIFICATE-----\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := (Mesh{NetID: 42, ReseedCerts: []string{cert}}).LoadReseedCerts()
	if err != nil || len(got) != 1 {
		t.Fatalf("LoadReseedCerts = %d, %v", len(got), err)
	}
	for _, bad := range []string{dir, filepath.Join(dir, "missing.crt")} {
		if _, err := (Mesh{NetID: 42, ReseedCerts: []string{bad}}).LoadReseedCerts(); err == nil {
			t.Fatalf("LoadReseedCerts(%q) = nil error", bad)
		}
	}
}

func TestRemoveMeshRouterFile(t *testing.T) {
	dir := t.TempDir()
	if err := RemoveMeshRouterFile(dir); err != nil {
		t.Fatalf("removing no file: %v", err)
	}
	path := filepath.Join(dir, MeshRouterFile)
	if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RemoveMeshRouterFile(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("%s left: %v", MeshRouterFile, err)
	}
}

func TestReadMeshRouterRecord(t *testing.T) {
	dir := t.TempDir()
	if _, err := ReadMeshRouterRecord(dir); err == nil {
		t.Fatal("read a record that is not there")
	}
	if err := os.WriteFile(filepath.Join(dir, MeshRouterFile), []byte(`{"network": "mesh_42", "net_id": 42, "router_hash": "h"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	rec, err := ReadMeshRouterRecord(dir)
	if err != nil || rec.NetID != 42 || rec.RouterHash != "h" {
		t.Fatalf("ReadMeshRouterRecord = %+v, %v", rec, err)
	}
}

func TestAdvertisableAddr(t *testing.T) {
	for addr, want := range map[string]bool{
		"203.0.113.7": true, "10.0.0.5": true, "127.0.0.1": true, "2001:db8::1": true,
		"0.0.0.0": false, "::": false, "169.254.1.1": false, "fe80::1": false,
		"224.0.0.1": false, "::ffff:203.0.113.7": false, "2001:db8::1%en0": false,
	} {
		if got := AdvertisableAddr(netip.MustParseAddr(addr)); got != want {
			t.Errorf("AdvertisableAddr(%s) = %v, want %v", addr, got, want)
		}
	}
}

// A reseed URL is named in errors by its place, never by its text, which
// may carry a password put there by mistake.
func TestMeshReseedErrorsKeepURLsOut(t *testing.T) {
	for _, u := range []string{"https://user:hunter2@seed.example/i2pseeds.su3?netid=42", "https://seed.example/i2pseeds.su3?netid=42&token=hunter2"} {
		err := (Mesh{NetID: 42, ReseedURLs: []string{u}, ReseedCerts: []string{"c"}}).Validate()
		if err == nil || strings.Contains(err.Error(), "hunter2") || !strings.Contains(err.Error(), "reseed_urls[0]") {
			t.Fatalf("Validate(%q) = %v", u, err)
		}
	}
}

// A RouterInfo's base64 pasted cut short is a mistake, not the path of a
// file gone, though base64 holds '/'.
func TestMeshInlineRouterInfoCutShort(t *testing.T) {
	ri := bytes.Repeat([]byte{0xff, 0xfe, 0xfd}, 200)
	b64 := base64.StdEncoding.EncodeToString(ri)
	if !strings.Contains(b64, "/") {
		t.Fatal("the test text has no '/'")
	}
	cut := b64[:len(b64)-3]
	if _, _, err := (Mesh{NetID: 42, Floodfills: []string{cut}}).LoadFloodfills(); err == nil {
		t.Fatal("a cut-short base64 RouterInfo was taken for a file gone")
	}
	// Pasted with its JSON quotes and comma, or as I2P base64 starting
	// with '~', it is a mistake as well.
	quoted := `"` + b64[:600] + `",`
	i2p := "~" + strings.NewReplacer("+", "-", "/", "~").Replace(b64[:600])
	for _, bad := range []string{quoted, i2p} {
		if _, _, err := (Mesh{NetID: 42, Floodfills: []string{bad}}).LoadFloodfills(); err == nil {
			t.Fatalf("%.30s… was taken for a file gone", bad)
		}
	}
	// A short path of base64 letters is still a path.
	got, skipped, err := (Mesh{NetID: 42, Floodfills: []string{"/etc/mako/seed"}}).LoadFloodfills()
	if err != nil || len(got) != 0 || len(skipped) != 1 {
		t.Fatalf("a missing path = %d, %v, %v", len(got), skipped, err)
	}
}

// A negative network ID is read, and refused by Validate, rather than
// failing config.json as a whole.
func TestMeshNegativeNetID(t *testing.T) {
	var p P2P
	if err := json.Unmarshal([]byte(`{"mesh": {"net_id": -1}}`), &p); err != nil {
		t.Fatalf("a negative net_id fails the whole p2p section: %v", err)
	}
	if !p.Mesh.Enabled() || p.Mesh.Validate() == nil {
		t.Fatalf("net_id -1: enabled %v, Validate %v; want on and refused", p.Mesh.Enabled(), p.Mesh.Validate())
	}
}

// One line of a RouterInfo's base64 pasted, '/' and all, is a mistake; a
// relative path is written from ./ or has an extension.
func TestMeshPastedBase64Line(t *testing.T) {
	line := "AbCd/EfGh/IjKl/MnOp/QrSt/UvWx/YzAb/CdEf/GhIj/KlMn/OpQr/StUv/WxYz"
	if _, _, err := (Mesh{NetID: 42, Floodfills: []string{line}}).LoadFloodfills(); err == nil {
		t.Fatal("a pasted base64 line was taken for a file gone")
	}
	for _, path := range []string{"./seeds/ff1", "seeds/ff1.json"} {
		got, skipped, err := (Mesh{NetID: 42, Floodfills: []string{path}}).LoadFloodfills()
		if err != nil || len(got) != 0 || len(skipped) != 1 {
			t.Fatalf("%s: %d, %v, %v; want a file gone", path, len(got), skipped, err)
		}
	}
}

// A URL among the floodfills is a mistake, said without the URL, which may
// carry a token: the daemon fetches nothing.
func TestMeshFloodfillURL(t *testing.T) {
	for _, u := range []string{"https://mesh.example/b/mesh-router.json?token=s3cret", "HTTP://mesh.example/x"} {
		_, skipped, err := (Mesh{NetID: 42, Floodfills: []string{u}}).LoadFloodfills()
		if err == nil || len(skipped) != 0 || strings.Contains(err.Error(), "mesh.example") || strings.Contains(err.Error(), "s3cret") {
			t.Fatalf("%s: skipped %v, err %v; want a mistake without the URL", u, skipped, err)
		}
	}
}

// Base64 pasted wrapped into lines is one entry, joined back into one line;
// a path of one line is left as it is, spaces and all.
func TestOneLineFloodfill(t *testing.T) {
	b64 := strings.Repeat("AbCd", 130)
	if got := OneLineFloodfill(b64[:64] + "\n" + b64[64:300] + "\r\n" + b64[300:] + "\n"); got != b64 {
		t.Fatalf("wrapped: %q", got)
	}
	// Split only where the daemon's decoding drops what it drops: a
	// no-break space in it is left, as the daemon refuses it.
	if nbsp := b64[:64] + "\u00a0\n" + b64[64:]; OneLineFloodfill(nbsp) != nbsp {
		t.Fatalf("joined across a no-break space: %q", OneLineFloodfill(nbsp))
	}
	// Two paths of base64's letters run together are not joined into one.
	if got := OneLineFloodfill("/srv/mesh/ff1\n/srv/mesh/ff2"); got != "/srv/mesh/ff1\n/srv/mesh/ff2" {
		t.Fatalf("two paths: %q", got)
	}
	if got := OneLineFloodfill("/Users/me/Google Drive/mesh-router.json"); got != "/Users/me/Google Drive/mesh-router.json" {
		t.Fatalf("path: %q", got)
	}
}

// Wrapped text cut short is a mistake even when it starts with '/', as one
// RouterInfo's base64 in 64 does.
func TestMeshWrappedTextIsNoPath(t *testing.T) {
	if _, _, err := (Mesh{NetID: 42, Floodfills: []string{"/AbC\nDeF"}}).LoadFloodfills(); err == nil {
		t.Fatal("wrapped text starting with '/' was taken for a file gone")
	}
	if got := clip(strings.Repeat("가", 30)); !utf8.ValidString(got) || !strings.HasSuffix(got, "…") {
		t.Fatalf("clip = %q", got)
	}
}

// A p2p.mesh with a field of the wrong type, or a value that is no object,
// fails the mesh alone, not config.json: it counts as on and fails
// Validate, is exclusive unless it says plainly it is not, keeps each field
// that reads, and is written back as it was.
func TestMeshThatDoesNotDecode(t *testing.T) {
	for _, tc := range []struct {
		body      string
		exclusive bool
	}{
		{`{"net_id": 42, "floodfills": "/srv/ff.json"}`, true},
		{`{"net_id": 42, "floodfills": "/srv/ff.json", "exclusive": false}`, false},
		{`{"net_id": 42, "floodfills": "/srv/ff.json", "exclusive": null}`, true},
		{`{"net_id": "42", "exclusive": "no"}`, true},
		{`[]`, true},
		{`42`, true},
	} {
		var p P2P
		if err := json.Unmarshal([]byte(`{"mesh": `+tc.body+`}`), &p); err != nil {
			t.Fatalf("%s fails the whole p2p section: %v", tc.body, err)
		}
		if !p.Mesh.Enabled() || p.Mesh.Validate() == nil || p.Mesh.DecodeError() == nil || p.Mesh.ExclusiveEffective() != tc.exclusive {
			t.Fatalf("%s: enabled %v, validate %v, exclusive %v; want on, refused, exclusive %v", tc.body, p.Mesh.Enabled(), p.Mesh.Validate(), p.Mesh.ExclusiveEffective(), tc.exclusive)
		}
		if p.Mesh.Exclusive && !strings.Contains(tc.body, `"exclusive"`) && strings.HasPrefix(tc.body, "{") {
			t.Fatalf("%s: exclusive written in where the file does not say it", tc.body)
		}
		out, err := json.Marshal(p.Mesh.Clone())
		var want bytes.Buffer
		_ = json.Compact(&want, []byte(tc.body))
		if err != nil || string(out) != want.String() {
			t.Fatalf("written back as %s, %v; want %s", out, err, want.String())
		}
	}
	// The fields that read are kept; an admission that does not read is the
	// allowlist.
	hash := EncodeRouterHash([32]byte{3})
	var p P2P
	body := `{"mesh": {"net_id": 42, "admission": "allowlist", "allow_routers": ["` + hash + `"], "floodfills": "/srv/ff.json", "advertise": "203.0.113.7:4243"}}`
	if err := json.Unmarshal([]byte(body), &p); err != nil {
		t.Fatal(err)
	}
	if m := p.Mesh; m.NetID != 42 || m.Admission != MeshAdmissionAllowlist || len(m.AllowRouters) != 1 || m.Advertise != "203.0.113.7:4243" || !slices.Equal(m.Floodfills, []string{"/srv/ff.json"}) {
		t.Fatalf("salvaged %+v", m)
	}
	// A net_id written as a string is kept as meant.
	if err := json.Unmarshal([]byte(`{"mesh": {"net_id": "42"}}`), &p); err != nil || p.Mesh.NetID != 42 || p.Mesh.DecodeError() == nil {
		t.Fatalf("net_id as a string: %d, %v, %v", p.Mesh.NetID, p.Mesh.DecodeError(), err)
	}
	if err := json.Unmarshal([]byte(`{"mesh": {"net_id": 42, "admission": 7}}`), &p); err != nil || p.Mesh.Admission != MeshAdmissionAllowlist {
		t.Fatalf("an admission that does not read: %q, %v", p.Mesh.Admission, err)
	}
}

// A URL of any scheme among the floodfills is a mistake, said without the
// URL; a Windows drive is no scheme.
func TestMeshFloodfillAnyURLScheme(t *testing.T) {
	for _, u := range []string{"sftp://user:s3cret@host/mesh-router.json", "file:/srv/s3cret/seed.json"} {
		_, skipped, err := (Mesh{NetID: 42, Floodfills: []string{u}}).LoadFloodfills()
		if err == nil || len(skipped) != 0 || strings.Contains(err.Error(), "s3cret") {
			t.Fatalf("%s: skipped %v, err %v", u, skipped, err)
		}
	}
	if urlScheme.MatchString(`C:\\mesh\\ff.json`) || urlScheme.MatchString("C:/mesh/ff.json") {
		t.Fatal("a Windows drive taken for a URL")
	}
}

// A path with spaces and a newline after it keeps its spaces.
func TestOneLineFloodfillTrimsFirst(t *testing.T) {
	if got := OneLineFloodfill("/shared/Team Mesh/mesh-router.json\r\n"); got != "/shared/Team Mesh/mesh-router.json" {
		t.Fatalf("OneLineFloodfill = %q", got)
	}
}

// A mesh that does not read names the field at fault, matches keys in any
// case as encoding/json does, and names no type of the code.
func TestMeshDecodeErrorNamesTheField(t *testing.T) {
	var p P2P
	if err := json.Unmarshal([]byte(`{"mesh": {"Net_ID": 42, "Exclusive": false, "reseed_certs": "/etc/c.crt"}}`), &p); err != nil {
		t.Fatal(err)
	}
	err := p.Mesh.DecodeError()
	if err == nil || !strings.Contains(err.Error(), "p2p.mesh.reseed_certs") || strings.Contains(err.Error(), "meshFields") {
		t.Fatalf("decode error = %v", err)
	}
	if p.Mesh.NetID != 42 || p.Mesh.ExclusiveEffective() {
		t.Fatalf("keys in another case: net_id %d, exclusive %v", p.Mesh.NetID, p.Mesh.ExclusiveEffective())
	}
}

// A null in the fields that decide whether and how the mesh runs, or
// exclusive written twice in two cases, is a mistake that keeps the mesh
// exclusive, whatever order the keys come in; "mesh": null is no mesh.
func TestMeshNullsAndTwiceWrittenKeys(t *testing.T) {
	for _, body := range []string{
		`{"net_id": null, "exclusive": true}`,
		`{"net_id": 42, "admission": null}`,
		`{"net_id": 42, "exclusive": null}`,
		`{"net_id": 42, "EXCLUSIVE": false, "exclusive": true}`,
		`{"net_id": 42, "exclusive": true, "EXCLUSIVE": false}`,
	} {
		for range 50 {
			var p P2P
			if err := json.Unmarshal([]byte(`{"mesh": `+body+`}`), &p); err != nil {
				t.Fatalf("%s: %v", body, err)
			}
			if !p.Mesh.Enabled() || p.Mesh.Validate() == nil || !p.Mesh.ExclusiveEffective() {
				t.Fatalf("%s: enabled %v, validate %v, exclusive %v; want on, refused, exclusive", body, p.Mesh.Enabled(), p.Mesh.Validate(), p.Mesh.ExclusiveEffective())
			}
		}
	}
	var p P2P
	if err := json.Unmarshal([]byte(`{"mesh": null}`), &p); err != nil || p.Mesh.Enabled() {
		t.Fatalf("mesh null: enabled %v, %v", p.Mesh.Enabled(), err)
	}
	// A URL with a one-letter scheme is a URL; a file by an odd name is a
	// file.
	if _, _, err := (Mesh{NetID: 42, Floodfills: []string{"x://example.invalid/mesh-router.json"}}).LoadFloodfills(); err == nil {
		t.Fatal("x:// taken for a file gone")
	}
	dir := t.TempDir()
	odd := filepath.Join(dir, "nodeA:mesh-router.json")
	if err := os.WriteFile(odd, []byte(`{"router_info": "`+base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 400))+`"}`), 0o600); err != nil {
		t.Skip("no ':' in file names here")
	}
	t.Chdir(dir)
	if got, _, err := (Mesh{NetID: 42, Floodfills: []string{"nodeA:mesh-router.json"}}).LoadFloodfills(); err != nil || len(got) != 1 {
		t.Fatalf("a file named nodeA:mesh-router.json: %d, %v", len(got), err)
	}
}

// exclusive written as the string "true" shows, and saves, as true; one
// that does not read at all shows as true; left out, it is false.
func TestMeshExclusiveAsWritten(t *testing.T) {
	for body, want := range map[string]bool{
		`{"net_id": 42, "exclusive": "true", "floodfills": "x"}`:  true,
		`{"net_id": 42, "exclusive": "false", "floodfills": "x"}`: false,
		`{"net_id": 42, "exclusive": 7, "floodfills": "x"}`:       true,
		`{"net_id": 42, "floodfills": "x"}`:                       false,
	} {
		var p P2P
		if err := json.Unmarshal([]byte(`{"mesh": `+body+`}`), &p); err != nil {
			t.Fatal(err)
		}
		if p.Mesh.Exclusive != want || !p.Mesh.ExclusiveEffective() {
			t.Errorf("%s: exclusive %v (effective %v), want %v (effective true)", body, p.Mesh.Exclusive, p.Mesh.ExclusiveEffective(), want)
		}
	}
}

// The routerInfo-<hash>.dat name ivnp-reseed hands out, '=' and all, is a
// file's: gone for a moment, it is left out beside a file that is there.
func TestMeshReseedRouterInfoFileName(t *testing.T) {
	dir := t.TempDir()
	ri := bytes.Repeat([]byte{0xfb, 0xef, 0x01}, 200)
	good := filepath.Join(dir, "good.dat")
	if err := os.WriteFile(good, ri, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	gone := "routerInfo-" + EncodeRouterHash([32]byte{9, 9}) + ".dat"
	got, skipped, err := (Mesh{NetID: 42, Floodfills: []string{good, gone}}).LoadFloodfills()
	if err != nil || len(got) != 1 || len(skipped) != 1 {
		t.Fatalf("%d loaded, skipped %v, %v; want the good one, and %s left out", len(got), skipped, err, gone)
	}
}

// A key of no field, a typo most likely, and net_id or admission written
// twice in two cases, are mistakes that fail closed rather than leave the
// field meant at its default.
func TestMeshUnknownAndTwiceWrittenKeys(t *testing.T) {
	for _, body := range []string{
		`{"netid": 42, "exclusive": true}`,
		`{"net_id": 42, "exclusive": true, "admision": "allowlist"}`,
		`{"net_id": 42, "exlusive": true}`,
		`{"net_id": 42, "admission": "allowlist", "Admission": "open"}`,
		`{"net_id": 42, "NET_ID": 43}`,
	} {
		var p P2P
		if err := json.Unmarshal([]byte(`{"mesh": `+body+`}`), &p); err != nil {
			t.Fatalf("%s: %v", body, err)
		}
		if !p.Mesh.Enabled() || p.Mesh.Validate() == nil || !p.Mesh.ExclusiveEffective() {
			t.Errorf("%s: enabled %v, validate %v, exclusive %v; want on, refused, exclusive", body, p.Mesh.Enabled(), p.Mesh.Validate(), p.Mesh.ExclusiveEffective())
		}
	}
}

// A node's address among the floodfills is a mistake, not a file gone.
func TestMeshFloodfillAddress(t *testing.T) {
	for _, e := range []string{"203.0.113.7:4243", "10.0.0.5", "[2001:db8::1]:4243"} {
		if _, skipped, err := (Mesh{NetID: 42, Floodfills: []string{e}}).LoadFloodfills(); err == nil {
			t.Errorf("%s: skipped %v; want a mistake", e, skipped)
		}
	}
}

// A net_id that does not read as a number is kept as written for the page;
// null in a list, and any field written twice in two cases, are mistakes.
func TestMeshNetIDTextNullItemsAndTwiceWrittenLists(t *testing.T) {
	var p P2P
	if err := json.Unmarshal([]byte(`{"mesh": {"net_id": "4O", "exclusive": true}}`), &p); err != nil {
		t.Fatal(err)
	}
	if p.Mesh.NetIDText() != "4O" || p.Mesh.DecodeError() == nil {
		t.Fatalf("net_id \"4O\": text %q, error %v", p.Mesh.NetIDText(), p.Mesh.DecodeError())
	}
	for _, body := range []string{
		`{"net_id": 42, "allow_routers": [null]}`,
		`{"net_id": 42, "floodfills": ["/a.json", null]}`,
		`{"net_id": 42, "floodfills": ["/first.json"], "Floodfills": ["/second.json"]}`,
	} {
		var p P2P
		if err := json.Unmarshal([]byte(`{"mesh": `+body+`}`), &p); err != nil {
			t.Fatal(err)
		}
		if p.Mesh.DecodeError() == nil || !p.Mesh.ExclusiveEffective() {
			t.Errorf("%s: error %v, exclusive %v; want a mistake, failing closed", body, p.Mesh.DecodeError(), p.Mesh.ExclusiveEffective())
		}
	}
}

// "exclusive": false written outright is written back by a save; left out,
// it stays left out.
func TestMeshKeepsExclusiveFalseWritten(t *testing.T) {
	for body, want := range map[string]bool{
		`{"net_id": 42, "exclusive": false}`: true,
		`{"net_id": 42}`:                     false,
	} {
		var p P2P
		if err := json.Unmarshal([]byte(`{"mesh": `+body+`}`), &p); err != nil {
			t.Fatal(err)
		}
		out, err := json.Marshal(p.Mesh.Clone())
		if err != nil || strings.Contains(string(out), `"exclusive":false`) != want {
			t.Errorf("%s written back as %s, %v", body, out, err)
		}
	}
}

// Host names with a port among the floodfills are mistakes, said as such;
// so are IPv6 addresses without brackets.
func TestMeshFloodfillHostAndPort(t *testing.T) {
	for e, want := range map[string]string{
		"localhost:4243":            "host and port",
		"ff1.corp.example:4243":     "host and port",
		"fd12:3456::1":              "IP address",
		"https://ff.example/x.json": "URL",
	} {
		_, _, err := (Mesh{NetID: 42, Floodfills: []string{e}}).LoadFloodfills()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v; want an error naming a %s", e, err, want)
		}
	}
}

// exclusive or admission written twice shows as the closed of its values,
// whichever came last.
func TestMeshTwiceWrittenShowsClosed(t *testing.T) {
	var p P2P
	if err := json.Unmarshal([]byte(`{"mesh": {"net_id": 42, "exclusive": true, "Exclusive": false, "admission": "allowlist", "Admission": "open"}}`), &p); err != nil {
		t.Fatal(err)
	}
	if !p.Mesh.Exclusive || p.Mesh.AdmissionPolicy() != MeshAdmissionAllowlist {
		t.Fatalf("shown as exclusive %v, admission %q", p.Mesh.Exclusive, p.Mesh.Admission)
	}
}

// A net_id that is null, or a blank string, shows as written, not as no
// mesh, so a save of another field cannot turn the mesh off.
func TestMeshNullOrBlankNetIDShowsAsWritten(t *testing.T) {
	for body, want := range map[string]string{
		`{"net_id": null, "exclusive": true}`:        "null",
		`{"net_id": "", "exclusive": true}`:          `""`,
		`{"net_id": "  ", "exclusive": true}`:        `"  "`,
		`{"net_id": "0", "exclusive": true, "x": 1}`: `"0"`,
		`{"net_id": 42, "NET_ID": 0}`:                "0",
	} {
		var p P2P
		if err := json.Unmarshal([]byte(`{"mesh": `+body+`}`), &p); err != nil {
			t.Fatal(err)
		}
		if got := p.Mesh.NetIDText(); got != want {
			t.Errorf("%s: shown as %q, want %q", body, got, want)
		}
	}
}

// Beside a key of no field, likely a typo of one, exclusive and admission
// left unsaid show closed on the page.
func TestMeshUnknownKeyShowsClosed(t *testing.T) {
	var p P2P
	if err := json.Unmarshal([]byte(`{"mesh": {"net_id": 42, "exlusive": true, "admision": "allowlist", "floodfills": ["/x/a.json"]}}`), &p); err != nil {
		t.Fatal(err)
	}
	if !p.Mesh.Exclusive || p.Mesh.AdmissionPolicy() != MeshAdmissionAllowlist {
		t.Fatalf("shown as exclusive %v, admission %q", p.Mesh.Exclusive, p.Mesh.Admission)
	}
	if err := json.Unmarshal([]byte(`{"mesh": {"net_id": 42, "exclusive": false, "flodfills": ["/x/a.json"]}}`), &p); err != nil {
		t.Fatal(err)
	}
	if p.Mesh.Exclusive {
		t.Fatal("an exclusive written false shown true beside a typo of another key")
	}
}

// A mesh that is no object shows closed on the page.
func TestMeshNoObjectShowsClosed(t *testing.T) {
	for _, body := range []string{`[]`, `42`, `"x"`} {
		var p P2P
		if err := json.Unmarshal([]byte(`{"mesh": `+body+`}`), &p); err != nil {
			t.Fatal(err)
		}
		if !p.Mesh.Exclusive || p.Mesh.AdmissionPolicy() != MeshAdmissionAllowlist {
			t.Errorf("%s shown as exclusive %v, admission %q", body, p.Mesh.Exclusive, p.Mesh.Admission)
		}
	}
}

// A file named like a destination address, there on disk, is read as the
// file it is; one not there is the mistake of an address.
func TestMeshFloodfillNamedLikeAnAddress(t *testing.T) {
	dir := t.TempDir()
	name := filepath.Join(dir, strings.Repeat("a", 52)+".b32.i2p")
	ri := bytes.Repeat([]byte{0xfb, 0xef, 0x01}, 200)
	if err := os.WriteFile(name, ri, 0o600); err != nil {
		t.Fatal(err)
	}
	got, _, err := (Mesh{NetID: 42, Floodfills: []string{name}}).LoadFloodfills()
	if err != nil || len(got) != 1 || !got[0].FromFile {
		t.Fatalf("a file named like an address: %d, %v", len(got), err)
	}
	if _, _, err := (Mesh{NetID: 42, Floodfills: []string{strings.Repeat("b", 52) + ".b32.i2p"}}).LoadFloodfills(); err == nil {
		t.Fatal("an address taken for a file gone")
	}
}

// A mesh block written twice in one p2p fails closed rather than have the
// last quietly drop the first's exclusive; a destination-like file name
// with a directory, gone for a moment, is a file gone.
func TestMeshBlockTwiceAndAddressLikePaths(t *testing.T) {
	var p P2P
	if err := json.Unmarshal([]byte(`{"mesh": {"net_id": 42, "exclusive": true}, "Mesh": {"net_id": 42}}`), &p); err != nil {
		t.Fatal(err)
	}
	if p.Mesh.DecodeError() == nil || !p.Mesh.ExclusiveEffective() || !p.Mesh.Enabled() {
		t.Fatalf("mesh written twice: error %v, exclusive %v", p.Mesh.DecodeError(), p.Mesh.ExclusiveEffective())
	}
	var one P2P
	if err := json.Unmarshal([]byte(`{"mesh": {"net_id": 42}}`), &one); err != nil || one.Mesh.DecodeError() != nil || one.Mesh.NetID != 42 {
		t.Fatalf("mesh once: %+v, %v", one.Mesh, err)
	}
	gone := filepath.Join(t.TempDir(), strings.Repeat("a", 52)+".b32.i2p")
	got, skipped, err := (Mesh{NetID: 42, Floodfills: []string{gone}}).LoadFloodfills()
	if err != nil || len(got) != 0 || len(skipped) != 1 {
		t.Fatalf("%s gone: %d, %v, %v; want it left out", gone, len(got), skipped, err)
	}
}

// A mesh written twice stays closed through a save of anything else: both
// blocks are written back, as a mesh that does not read.
func TestMeshBlockTwiceSurvivesASave(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	path, _ := Path()
	if err := os.WriteFile(path, []byte(`{"node_id": "n", "name": "mbp", "p2p": {"mesh": {"net_id": 42, "exclusive": true}, "Mesh": {"net_id": 43}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load()
	if err != nil || cfg.P2P.Mesh.DecodeError() == nil {
		t.Fatalf("first load: %v, %v", cfg.P2P.Mesh.DecodeError(), err)
	}
	cfg.Name = "renamed"
	if err := Save(cfg); err != nil {
		t.Fatal(err)
	}
	again, err := Load()
	if err != nil || again.P2P.Mesh.DecodeError() == nil || !again.P2P.Mesh.ExclusiveEffective() {
		t.Fatalf("after a save: %+v, %v", again.P2P.Mesh, err)
	}
	b, _ := os.ReadFile(path)
	if !bytes.Contains(b, []byte(`"net_id": 42`)) || !bytes.Contains(b, []byte(`"net_id": 43`)) {
		t.Fatalf("blocks not both kept:\n%s", b)
	}
}

// A mesh written twice whose last block is null, or whose second key folds
// to mesh only as encoding/json folds it, stays closed through a save.
func TestMeshBlockTwiceNullOrFolded(t *testing.T) {
	for _, p2p := range []string{
		`{"mesh": {"net_id": 42, "exclusive": true}, "mesh": null}`,
		`{"mesh": {"net_id": 42, "exclusive": true}, "meſh": {"net_id": 42}}`,
	} {
		t.Setenv("MAKO_HOME", t.TempDir())
		path, _ := Path()
		if err := os.WriteFile(path, []byte(`{"node_id": "n", "name": "mbp", "p2p": `+p2p+`}`), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := Load()
		if err != nil || !cfg.P2P.Mesh.ExclusiveEffective() {
			t.Fatalf("%s: %+v, %v", p2p, cfg.P2P.Mesh, err)
		}
		if err := Save(cfg); err != nil {
			t.Fatal(err)
		}
		again, err := Load()
		if err != nil || again.P2P.Mesh.DecodeError() == nil || !again.P2P.Mesh.ExclusiveEffective() {
			t.Fatalf("%s after a save: %+v, %v", p2p, again.P2P.Mesh, err)
		}
	}
}

// A mesh written twice reads again, after a save, as it did: written twice,
// closed, the last block's fields shown.
func TestMeshBlockTwiceReadsTheSameAfterASave(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	path, _ := Path()
	if err := os.WriteFile(path, []byte(`{"node_id": "n", "name": "mbp", "p2p": {"mesh": {"net_id": 42, "exclusive": true}, "Mesh": {"net_id": 43, "floodfills": ["/srv/ff.json"]}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		cfg, err := Load()
		if err != nil {
			t.Fatal(err)
		}
		m := cfg.P2P.Mesh
		if m.DecodeError() == nil || !strings.Contains(m.DecodeError().Error(), "written twice") || !m.ExclusiveEffective() ||
			m.NetIDText() != "43" || len(m.Floodfills) != 1 {
			t.Fatalf("load %d: %+v, %v", i, m, m.DecodeError())
		}
		cfg.Name = fmt.Sprint("renamed", i)
		if err := Save(cfg); err != nil {
			t.Fatal(err)
		}
	}
}

// A mesh in each of two p2p blocks of config.json is written twice.
func TestMeshAcrossTwoP2PBlocks(t *testing.T) {
	t.Setenv("MAKO_HOME", t.TempDir())
	path, _ := Path()
	if err := os.WriteFile(path, []byte(`{"node_id": "n", "name": "mbp", "p2p": {"mesh": {"net_id": 42, "exclusive": true}}, "P2P": {"mesh": {"net_id": 43}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		cfg, err := Load()
		if err != nil || cfg.P2P.Mesh.DecodeError() == nil || !cfg.P2P.Mesh.ExclusiveEffective() {
			t.Fatalf("load %d: %+v, %v", i, cfg.P2P.Mesh, err)
		}
		if err := Save(cfg); err != nil {
			t.Fatal(err)
		}
	}
}

// Keys fold as encoding/json folds them: ſ is s, but ı is not i.
func TestMeshKeysFoldAsEncodingJSON(t *testing.T) {
	for key, want := range map[string]string{"me\u017fh": "mesh", "MESH": "mesh", "advert\u0131se": "advert\u0131se", "\u0130": "\u0130", "\u212a": "k"} {
		var k, w string
		json.Unmarshal([]byte(`"`+key+`"`), &k)
		json.Unmarshal([]byte(`"`+want+`"`), &w)
		if got := foldKey(k); got != w {
			t.Errorf("foldKey(%q) = %q, want %q", k, got, w)
		}
	}
	var p P2P
	if err := json.Unmarshal([]byte(`{"mesh": {"net_id": 42, "advert\u0131se": "203.0.113.7:4243"}}`), &p); err != nil {
		t.Fatal(err)
	}
	if p.Mesh.DecodeError() == nil {
		t.Fatal("a key encoding/json takes for no field read")
	}
}

// The mesh Settings checks leaves out the files named by relative paths,
// the reseed URLs with the last certificate, and nothing else; the mesh it
// is taken from is left as it was.
func TestMeshWithoutRelativeFiles(t *testing.T) {
	m := Mesh{NetID: 42, ReseedURLs: []string{"https://seed.example/?netid=42"},
		ReseedCerts: []string{"./a.crt", "/abs.crt", "~/b.crt", "c.crt"},
		Floodfills:  []string{"./ff.json", "/srv/ff.json", "203.0.113.7:4243", "https://ff.example/x.json"}}
	got := m.WithoutRelativeFiles()
	if !slices.Equal(got.ReseedCerts, []string{"/abs.crt", "~/b.crt"}) || len(got.ReseedURLs) != 1 ||
		!slices.Equal(checkedFloodfills(got), []string{"/srv/ff.json", "203.0.113.7:4243", "https://ff.example/x.json"}) {
		t.Fatalf("checked %+v", got)
	}
	if len(m.ReseedCerts) != 4 || len(m.Floodfills) != 4 {
		t.Fatalf("the mesh itself changed: %+v", m)
	}
	if got := (Mesh{NetID: 42, ReseedURLs: m.ReseedURLs, ReseedCerts: []string{"./a.crt"}}).WithoutRelativeFiles(); got.ReseedURLs != nil {
		t.Fatalf("reseed URLs kept with no certificate: %+v", got)
	}
}

// A net_id of null, in a mesh that does not read, is no network ID known.
func TestMeshNullNetIDIsNoneKnown(t *testing.T) {
	var p P2P
	if err := json.Unmarshal([]byte(`{"mesh": {"net_id": null, "exclusive": true}}`), &p); err != nil {
		t.Fatal(err)
	}
	if _, ok := p.Mesh.NetIDThatReads(); ok {
		t.Fatal("a null net_id taken for one known")
	}
	if err := json.Unmarshal([]byte(`{"mesh": {"net_id": 43, "floodfills": "/srv/ff.json"}}`), &p); err != nil {
		t.Fatal(err)
	}
	if id, ok := p.Mesh.NetIDThatReads(); !ok || id != 43 {
		t.Fatalf("net_id 43 beside a mistake: %d, %v", id, ok)
	}
}

// A reseed URL's port is one from 1 to 65535.
func TestMeshReseedURLPortInRange(t *testing.T) {
	m := Mesh{NetID: 42, ReseedURLs: []string{"https://seed.example:84443/i2pseeds.su3?netid=42"}, ReseedCerts: []string{"/x.crt"}}
	if err := m.Validate(); err == nil || !strings.Contains(err.Error(), "reseed_urls[0]") {
		t.Fatalf("port 84443: %v", err)
	}
	m.ReseedURLs = []string{"https://seed.example:8443/i2pseeds.su3?netid=42"}
	if err := m.Validate(); err != nil {
		t.Fatalf("port 8443: %v", err)
	}
}

// A relative floodfill path written in base64's letters is left to the
// daemon from a page run elsewhere; what could be a RouterInfo's base64
// is checked.
func TestMeshWithoutRelativeFilesLeavesAPathInBase64Letters(t *testing.T) {
	long := strings.Repeat("A", minRouterInfoBase64)
	got := Mesh{NetID: 42, Floodfills: []string{"seeds/routerA", long}}.WithoutRelativeFiles()
	if !slices.Equal(checkedFloodfills(got), []string{long}) {
		t.Fatalf("checked %v", checkedFloodfills(got))
	}
}

// A relative floodfill path into a folder with spaces, gone for a moment,
// is a file gone, left out, not a mistake failing the rest; a quoted entry
// is no path to leave to the daemon.
func TestMeshFloodfillPathWithSpacesAndQuotedEntries(t *testing.T) {
	got, skipped, err := (Mesh{NetID: 42, Floodfills: []string{"Team Mesh/mesh-router.json"}}).LoadFloodfills()
	if err != nil || len(got) != 0 || len(skipped) != 1 {
		t.Fatalf("a path with spaces gone: %d, %v, %v", len(got), skipped, err)
	}
	quoted := `"` + strings.Repeat("A/", minRouterInfoBase64/2) + `"`
	if got := (Mesh{NetID: 42, Floodfills: []string{quoted}}).WithoutRelativeFiles(); len(checkedFloodfills(got)) != 1 {
		t.Fatal("a quoted entry left to the daemon")
	}
}

// A floodfill file named with spaces, gone for a moment, is a file gone,
// left out; the others are still read.
func TestMeshFloodfillNameWithSpacesGone(t *testing.T) {
	_, skipped, err := (Mesh{NetID: 42, Floodfills: []string{"mesh-router (1).json"}}).LoadFloodfills()
	if err != nil || len(skipped) != 1 {
		t.Fatalf("a name with spaces gone: %v, %v", skipped, err)
	}
}

// Long base64 starting with a slash is checked as base64 pasted, whatever
// a path starting with one is on the platform.
func TestMeshWithoutRelativeFilesChecksBase64StartingWithASlash(t *testing.T) {
	long := "/" + strings.Repeat("A", minPastedBase64)
	if got := (Mesh{NetID: 42, Floodfills: []string{long}}).WithoutRelativeFiles(); len(checkedFloodfills(got)) != 1 {
		t.Fatal("base64 starting with a slash left to the daemon")
	}
	if got := (Mesh{NetID: 42, Floodfills: []string{"seeds/routerA"}}).WithoutRelativeFiles(); len(checkedFloodfills(got)) != 0 {
		t.Fatal("a short path in base64's letters checked here")
	}
}

// A host name written as a floodfill (seed.mesh.lan) is a mistake, as an
// IP address or a host and port is, not a file gone; a file named so, there,
// still reads, and one with a RouterInfo file's extension is a file.
func TestMeshFloodfillHostName(t *testing.T) {
	for _, entry := range []string{"seed.mesh.lan", "ff1.corp.example", "ff1.corp.example: 4243"} {
		if _, _, err := (Mesh{NetID: 42, Floodfills: []string{entry}}).LoadFloodfills(); err == nil || !strings.Contains(err.Error(), "host") {
			t.Errorf("%s: %v", entry, err)
		}
	}
	if _, skipped, err := (Mesh{NetID: 42, Floodfills: []string{"router.backup.json"}}).LoadFloodfills(); err != nil || len(skipped) != 1 {
		t.Fatalf("a file named with dots gone: %v, %v", skipped, err)
	}
	if got := (Mesh{NetID: 42, Floodfills: []string{"seed.mesh.lan"}}).WithoutRelativeFiles(); len(checkedFloodfills(got)) != 1 {
		t.Fatal("a host name left to the daemon")
	}
}

// A file name of one dot, gone, is a file gone, not a host name.
func TestMeshFloodfillOneDotNameIsAFile(t *testing.T) {
	if _, skipped, err := (Mesh{NetID: 42, Floodfills: []string{"notes.yaml"}}).LoadFloodfills(); err != nil || len(skipped) != 1 {
		t.Fatalf("notes.yaml gone: %v, %v", skipped, err)
	}
}

// A short relative path into a folder in base64's letters, gone for a
// moment, is a file gone, left out, as Settings takes it for a path; a
// piece of base64 starting with a slash, or with a paste's quote and comma
// after it, is a mistake, not an absolute path gone.
func TestMeshFloodfillShortPathAndSlashBase64(t *testing.T) {
	if _, skipped, err := (Mesh{NetID: 42, Floodfills: []string{"seeds/routerA"}}).LoadFloodfills(); err != nil || len(skipped) != 1 {
		t.Fatalf("seeds/routerA gone: %v, %v", skipped, err)
	}
	piece := "/" + strings.Repeat("ab/C", 16)
	for _, entry := range []string{piece, piece + `",`} {
		if _, skipped, err := (Mesh{NetID: 42, Floodfills: []string{entry}}).LoadFloodfills(); err == nil {
			t.Errorf("%.12q: left out as %v", entry, skipped)
		}
	}
}

// A path from home, long and with no extension, gone for a moment, is a
// file gone, left out, not base64 pasted; a host name with a DNS root dot
// after it is a mistake as one without is.
func TestMeshFloodfillLongHomePathAndRootedHostName(t *testing.T) {
	home := "~/Documents/Infrastructure/production/overlay/bootstrap/floodfills/primary/routerInfo"
	if _, skipped, err := (Mesh{NetID: 42, Floodfills: []string{home}}).LoadFloodfills(); err != nil || len(skipped) != 1 {
		t.Fatalf("%s gone: %v, %v", home, skipped, err)
	}
	if _, _, err := (Mesh{NetID: 42, Floodfills: []string{"seed.mesh.lan."}}).LoadFloodfills(); err == nil || !strings.Contains(err.Error(), "host name") {
		t.Fatalf("seed.mesh.lan.: %v", err)
	}
	if got := (Mesh{NetID: 42, Floodfills: []string{"seed.mesh.lan."}}).WithoutRelativeFiles(); len(checkedFloodfills(got)) != 1 {
		t.Fatal("a rooted host name left to the daemon")
	}
}

// A long path of no extension, gone for a moment, is a file gone, left
// out: it mixes base64's alphabets ('/' with '-', '_' or '~'), as no
// base64 does; a piece of one alphabet is base64 pasted, a mistake.
func TestMeshFloodfillLongPathMixingAlphabets(t *testing.T) {
	for _, path := range []string{
		"/srv/mako/clusters/production-eu-west-1/dedicated-mesh/floodfills/bootstrap-01",
		"/var/lib/mako/organizations/engineering/dedicated-mesh/floodfills/seed_01",
	} {
		if _, skipped, err := (Mesh{NetID: 42, Floodfills: []string{path}}).LoadFloodfills(); err != nil || len(skipped) != 1 {
			t.Errorf("%s gone: %v, %v", path, skipped, err)
		}
	}
	if _, _, err := (Mesh{NetID: 42, Floodfills: []string{"/" + strings.Repeat("ab+C", 16)}}).LoadFloodfills(); err == nil {
		t.Fatal("a piece of standard base64 taken for a path")
	}
}

// A name in a folder that is there, gone for a moment, is a file gone, left
// out, though it is written in one base64 alphabet alone (a router hash);
// a copy kept of a mesh-router.json, gone, is a file gone, not a host name.
func TestMeshFloodfillGoneFromAFolderThatIs(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "floodfills")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	hashed := filepath.Join(dir, strings.Repeat("AbCd", 16))
	for _, entry := range []string{hashed, "mesh-router.json.bak"} {
		if _, skipped, err := (Mesh{NetID: 42, Floodfills: []string{entry}}).LoadFloodfills(); err != nil || len(skipped) != 1 {
			t.Errorf("%s gone: %v, %v", entry, skipped, err)
		}
	}
}

// A long relative path that mixes base64's alphabets, gone, is a file gone,
// left out, and left to the daemon from a page run elsewhere.
func TestMeshFloodfillLongRelativePathMixingAlphabets(t *testing.T) {
	path := "shared-seeds/production-cluster/europe-west/engineering/bootstrap/routerInfo"
	if _, skipped, err := (Mesh{NetID: 42, Floodfills: []string{path}}).LoadFloodfills(); err != nil || len(skipped) != 1 {
		t.Fatalf("%s gone: %v, %v", path, skipped, err)
	}
	if got := (Mesh{NetID: 42, Floodfills: []string{path}}).WithoutRelativeFiles(); len(checkedFloodfills(got)) != 0 {
		t.Fatal("a long relative path checked where Settings runs")
	}
}

// A long absolute path of one base64 alphabet, gone with folders of it
// (not synced or mounted yet) under one that is there, is a file gone, left
// out; base64 pasted starting with a slash is still a mistake.
func TestMeshFloodfillGoneUnderAFolderAboveThatIs(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil || strings.Trim(home, "/abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789") != "" {
		t.Skip("no home folder written in base64's letters alone")
	}
	path := filepath.Join(home, "MakoMeshTestNotThere", "Infrastructure", "production", "overlay", "bootstrap", "floodfills", "primary", "routerInfo")
	if _, skipped, err := (Mesh{NetID: 42, Floodfills: []string{path}}).LoadFloodfills(); err != nil || len(skipped) != 1 {
		t.Fatalf("%s gone: %v, %v", path, skipped, err)
	}
	if _, _, err := (Mesh{NetID: 42, Floodfills: []string{"/" + strings.Repeat("ab/C", 16)}}).LoadFloodfills(); err == nil {
		t.Fatal("base64 pasted taken for a path")
	}
}

// A very long path of no extension that mixes base64's alphabets, gone with
// its folders, is a file gone, left out: not decoded as a RouterInfo, nor a
// base64 one cut short.
func TestMeshFloodfillVeryLongPathMixingAlphabets(t *testing.T) {
	path := "~/" + strings.Repeat("production-eu-west/", 30) + "routerInfo"
	if _, skipped, err := (Mesh{NetID: 42, Floodfills: []string{path}}).LoadFloodfills(); err != nil || len(skipped) != 1 {
		t.Fatalf("a %d-letter path gone: %v, %v", len(path), skipped, err)
	}
}

// A path long enough to decode as base64, under a folder that is there, is
// a file gone, left out; base64 pasted with an ellipsis after it, as a long
// value is shown cut short, is a mistake, not a path; a path into a folder
// with a space in its name, gone with it, is a file gone.
func TestMeshFloodfillLongHexPathEllipsisAndSpacedFolder(t *testing.T) {
	entries := []string{"Team Mesh/primary"}
	if home, err := os.UserHomeDir(); err == nil && strings.Trim(home, "/abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789") == "" {
		path := filepath.Join(home, "MakoMeshTestNotThere")
		for range 8 {
			path = filepath.Join(path, strings.Repeat("0a1b2c3d", 8))
		}
		entries = append(entries, filepath.Join(path, "routerInfo"))
	}
	for _, entry := range entries {
		if _, skipped, err := (Mesh{NetID: 42, Floodfills: []string{entry}}).LoadFloodfills(); err != nil || len(skipped) != 1 {
			t.Errorf("%.40s… gone: %v, %v", entry, skipped, err)
		}
	}
	if got := (Mesh{NetID: 42, Floodfills: []string{"Team Mesh/primary"}}).WithoutRelativeFiles(); len(checkedFloodfills(got)) != 0 {
		t.Error("a relative path with a space checked where Settings runs")
	}
	for _, cut := range []string{"…", "..."} {
		entry := "/" + strings.Repeat("Ab9/Qv7+", 20) + cut
		if _, _, err := (Mesh{NetID: 42, Floodfills: []string{entry}}).LoadFloodfills(); err == nil {
			t.Errorf("base64 pasted with %q after it taken for a path", cut)
		}
	}
}

// A file on another machine, written as scp writes one, is an address, a
// mistake, not a file gone: the daemon refuses it, and Settings checks it.
func TestMeshFloodfillRemoteLocationIsAnAddress(t *testing.T) {
	for _, entry := range []string{
		"admin@ff1.corp.example:/etc/mako/mesh-router.json",
		"admin@ff1:~/.config/mako/mesh-router.json",
		"10.0.0.5:/etc/mako/mesh-router.json",
		"10.0.0.5:4243/",
		"[fe80::1]:/etc/mako/mesh-router.json",
		"01-ff.corp.example:/etc/mako/mesh-router.json",
	} {
		m := Mesh{NetID: 42, Floodfills: []string{entry}}
		if _, _, err := m.LoadFloodfills(); err == nil {
			t.Errorf("%s taken for a file", entry)
		}
		if got := m.WithoutRelativeFiles(); len(checkedFloodfills(got)) != 1 {
			t.Errorf("%s left to the daemon by Settings", entry)
		}
	}
	for _, alias := range []string{"ff1:/etc/mako/mesh-router.json", "ff1.corp.example:/srv/mesh-router.json"} {
		if _, _, err := (Mesh{NetID: 42, Floodfills: []string{alias}}).LoadFloodfills(); err == nil || !strings.Contains(err.Error(), "another machine") {
			t.Errorf("%s told as %v", alias, err)
		}
	}
	if remoteLocation(`C:\mako\mesh-router.json`) || remoteLocation("C:/mako/mesh-router.json") {
		t.Fatal("a drive taken for a host")
	}
}

// Two paths run together on lines in one entry, under a folder that is
// there, are a mistake, not a file gone.
func TestMeshFloodfillTwoPathsOnLinesAreAMistake(t *testing.T) {
	dir := t.TempDir()
	entry := filepath.Join(dir, "a.json") + "\n" + filepath.Join(dir, "b.json")
	if _, _, err := (Mesh{NetID: 42, Floodfills: []string{entry}}).LoadFloodfills(); err == nil {
		t.Fatal("two paths on lines left out as a file gone")
	}
}

// checkedFloodfills is what of a mesh's floodfills is read: those
// WithoutRelativeFiles left to the daemon are passed over.
func checkedFloodfills(m Mesh) []string {
	var out []string
	for _, f := range m.Floodfills {
		if !m.relativeLeftOut || !relativeFloodfill(f) {
			out = append(out, f)
		}
	}
	return out
}

// Settings leaves a relative path where it is written, so a mistake after it
// is told by the index the daemon tells it by.
func TestMeshWithoutRelativeFilesKeepsIndexes(t *testing.T) {
	_, _, err := (Mesh{NetID: 42, Floodfills: []string{"./seed.dat", "203.0.113.7:4243"}}).WithoutRelativeFiles().LoadFloodfills()
	if err == nil || !strings.Contains(err.Error(), "floodfills[1]") {
		t.Fatalf("the mistake told as %v", err)
	}
}
