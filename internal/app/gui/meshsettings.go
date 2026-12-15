package gui

import (
	"path/filepath"
	"reflect"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/wire/config"
)

// meshSection edits the dedicated mesh (p2p.mesh): a self-hosted IVNP
// network of the user's own, with its own bootstrap nodes and admission.
func meshSection(m *model) ggui.Widget {
	mono := ggui.TextStyle{Font: ggui.DefaultMonoFont()}
	return section(T("Dedicated mesh"),
		card(
			row(T("Network ID"), T("1 to 255, the same on every node of the mesh. Empty leaves the dedicated mesh off."),
				widget.Box(ui.TextField(hostField(m, func(d *hostDraft) *string { return &d.MeshNetID })).Placeholder(T("Off")).Name(T("Mesh network ID"))).Width(120)),
			stackedRow(T("Floodfills"), T("The signed RouterInfos of the mesh's bootstrap nodes, one per line: the path of a node's mesh-router.json, kept current, or its router_info, which is left out 85 minutes after the node publishes it."),
				ui.TextField(hostField(m, func(d *hostDraft) *string { return &d.MeshFloodfills })).Multiline().Lines(3).Style(mono).Name(T("Floodfills"))),
			stackedRow(T("Reseed URLs"), T("https:// ivnp-reseed endpoints of the mesh, one per line, each ending in ?netid= and its network ID."),
				ui.TextField(hostField(m, func(d *hostDraft) *string { return &d.MeshReseedURLs })).Multiline().Lines(2).Style(mono).Name(T("Reseed URLs"))),
			stackedRow(T("Reseed certificates"), T("Paths to the certificates that sign the reseed servers' bundles, one per line."),
				ui.TextField(hostField(m, func(d *hostDraft) *string { return &d.MeshReseedCerts })).Multiline().Lines(2).Style(mono).Name(T("Reseed certificates"))),
			row(T("Allowlist only"), T("Let only the routers below and the floodfills open sessions on the mesh. Off, any router that has the network ID may."),
				ui.Switch(m.settings.Host.Field(func(d *hostDraft) *bool { return &d.MeshAllowlist }), "").Name(T("Allowlist only"))),
			stackedRow(T("Allowed routers"), T("Router hashes, one per line: the router_hash of each node's mesh-router.json."),
				ui.TextField(hostField(m, func(d *hostDraft) *string { return &d.MeshAllowed })).Multiline().Lines(3).Style(mono).Name(T("Allowed routers"))),
			row(T("Advertised address"), T("The IP address and port the other nodes reach this one at, for a floodfill behind NAT; it needs a listen address with a fixed port. Empty uses the listen address when it names one IP, and otherwise what UPnP or NAT-PMP finds."),
				widget.Box(ui.TextField(hostField(m, func(d *hostDraft) *string { return &d.MeshAdvertise })).Placeholder("203.0.113.7:4243").Name(T("Advertised address"))).Width(200)),
			row(T("Mesh only"), T("With a network ID set, leave the public IVNP and I2P overlays off, whatever Public I2P fallback says, so this node reaches its peers only over the mesh and the LAN."),
				ui.Switch(m.settings.Host.Field(func(d *hostDraft) *bool { return &d.MeshExclusive }), "").Name(T("Mesh only"))),
			stackedRow(T("This node's mesh router"), T("Give the other nodes this router hash for their allowlists, and a floodfill's RouterInfo, in mesh-router.json, for their floodfills."),
				ggui.View(meshRouterSignal(m), func(text string) ggui.Widget {
					return widget.Text(text).Size(12).Color(skin.Muted).Selectable()
				})),
		),
	)
}

// meshRouterSignal is what Settings shows of the mesh router, kept that of
// the mesh configured now. The saved configuration is no signal: the count
// of saves, and the link, which follows the daemon, stand for it.
func meshRouterSignal(m *model) *ggui.DerivedValue[string] {
	return ggui.Derived(func(read ggui.Read) string {
		// Minute too, so a record the daemon writes again while the page
		// is open shows within a minute.
		_, _, _ = m.sessions.conn(), read.Get(m.settings.HostSaves), m.sessions.minute()
		return meshRouterText(m.cfg.P2P)
	})
}

// meshRouterText is what Settings shows of this node's router on the mesh
// p2p is set to join.
func meshRouterText(p config.P2P) string {
	if err := p.Mesh.DecodeError(); err != nil {
		return Tf("p2p.mesh in config.json does not read (%v). Its fields are shown here as meant; saving a change to any of them writes them all as shown. Or fix the file.", err)
	}
	if hash, path := meshRouterHash(p); hash != "" {
		return hash + "\n" + path
	}
	return T("Not on a dedicated mesh")
}

// meshRouterHash is the router hash the local daemon wrote to its
// mesh-router.json for the mesh p2p is set to join, and the file's path,
// or "" when there is none: a file of another mesh, or of one since left,
// names a router no one should be handed.
func meshRouterHash(p config.P2P) (hash, path string) {
	if p.Disabled || !p.Mesh.Enabled() {
		return "", ""
	}
	dir, err := config.Dir()
	if err != nil {
		return "", ""
	}
	rec, err := config.ReadMeshRouterRecord(dir)
	if err != nil || rec.RouterHash == "" || rec.NetID != p.Mesh.NetID {
		return "", ""
	}
	return rec.RouterHash, filepath.Join(dir, config.MeshRouterFile)
}

// withP2P is d with the p2p fields of from: IVNP, the listen address, the
// LAN, the fallback, relaying, participation, and the dedicated mesh.
func (d hostDraft) withP2P(from hostDraft) hostDraft {
	d.P2P, d.Listen, d.LAN, d.I2PFallback = from.P2P, from.Listen, from.LAN, from.I2PFallback
	d.RelayedOnly, d.Participation = from.RelayedOnly, from.Participation
	return d.withMesh(from)
}

// sameMeshWritten reports whether two meshes are written the same: a mesh
// that does not read is told from another that does not by what it says.
func sameMeshWritten(a, b config.Mesh) bool {
	return config.SameMeshWritten(a, b)
}

// stillHeld reports whether page still holds any of the mesh edits held,
// field by field: a field held (held otherwise than from, what the sync
// read) not yet back to what the sync read.
func stillHeld(page, held, from hostDraft) bool {
	p, h, f := reflect.ValueOf(page), reflect.ValueOf(held), reflect.ValueOf(from)
	for i := range h.NumField() {
		if !h.Field(i).Equal(f.Field(i)) && !p.Field(i).Equal(f.Field(i)) {
			return true
		}
	}
	return false
}
