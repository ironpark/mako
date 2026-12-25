package gui

import (
	"path/filepath"
	"reflect"
	"strings"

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
	lines := func(name, hint string, n int, f func(*hostDraft) *string) ggui.Widget {
		return stackedRow(name, hint, ui.TextField(hostField(m, f)).Multiline().Lines(n).Style(mono).Name(name))
	}
	joined := ggui.Map(m.settings.Host, func(d hostDraft) bool { return strings.TrimSpace(d.MeshNetID) != "" })
	listed := ggui.Map(m.settings.Host, func(d hostDraft) bool { return d.MeshAllowlist })
	return section(T("Dedicated mesh"),
		card(
			row(T("Network ID"), T("A private network of your own: 1 to 255, the same on every device. Most people never need this."),
				widget.Box(ui.TextField(hostField(m, func(d *hostDraft) *string { return &d.MeshNetID })).Placeholder(T("Off")).Name(T("Mesh network ID"))).Width(numberWidth)),
			rowsUnder(joined,
				lines(T("Bootstrap nodes (floodfills)"), T("The bootstrap nodes, one per line: the path of a node's mesh-router.json, or its router_info, good for 85 minutes."), 2,
					func(d *hostDraft) *string { return &d.MeshFloodfills }),
				lines(T("Reseed URLs"), T("One https:// address per line, each ending in ?netid= and the network ID."), 2,
					func(d *hostDraft) *string { return &d.MeshReseedURLs }),
				lines(T("Reseed certificates"), T("The path of one certificate per line."), 2,
					func(d *hostDraft) *string { return &d.MeshReseedCerts }),
				row(T("Only listed routers"), T("Off, any router that knows the network ID may connect."),
					hostSwitch(m, T("Only listed routers"), func(d *hostDraft) *bool { return &d.MeshAllowlist })),
				rowsUnder(listed, lines(T("Allowed routers"), T("One router_hash per line, from each node's mesh-router.json."), 3,
					func(d *hostDraft) *string { return &d.MeshAllowed })),
				row(T("Advertised address"), T("For a bootstrap node behind NAT, with a listen address of a fixed port."),
					widget.Box(ui.TextField(hostField(m, func(d *hostDraft) *string { return &d.MeshAdvertise })).Placeholder("203.0.113.7:4243").Name(T("Advertised address"))).Width(fieldWidth)),
				row(T("Leave the public networks"), T("Leave the public networks: reach devices only over the mesh and the LAN."),
					hostSwitch(m, T("Leave the public networks"), func(d *hostDraft) *bool { return &d.MeshExclusive })),
				stackedRow(T("This computer's router"), T("Give the hash to the other nodes' allowlists."),
					ggui.View(meshRouterSignal(m), func(text string) ggui.Widget {
						return widget.Text(text).Size(12).Color(skin.Muted).Selectable()
					})),
			),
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
