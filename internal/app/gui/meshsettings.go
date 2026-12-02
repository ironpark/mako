package gui

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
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
				ui.Switch(m.Host.Field(func(d *hostDraft) *bool { return &d.MeshAllowlist }), "").Name(T("Allowlist only"))),
			stackedRow(T("Allowed routers"), T("Router hashes, one per line: the router_hash of each node's mesh-router.json."),
				ui.TextField(hostField(m, func(d *hostDraft) *string { return &d.MeshAllowed })).Multiline().Lines(3).Style(mono).Name(T("Allowed routers"))),
			row(T("Advertised address"), T("The IP address and port the other nodes reach this one at, for a floodfill behind NAT; it needs a listen address with a fixed port. Empty uses the listen address when it names one IP, and otherwise what UPnP or NAT-PMP finds."),
				widget.Box(ui.TextField(hostField(m, func(d *hostDraft) *string { return &d.MeshAdvertise })).Placeholder("203.0.113.7:4243").Name(T("Advertised address"))).Width(200)),
			row(T("Mesh only"), T("With a network ID set, leave the public IVNP and I2P overlays off, whatever Public I2P fallback says, so this node reaches its peers only over the mesh and the LAN."),
				ui.Switch(m.Host.Field(func(d *hostDraft) *bool { return &d.MeshExclusive }), "").Name(T("Mesh only"))),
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
	return ggui.Derived(func() string {
		// Minute too, so a record the daemon writes again while the page
		// is open shows within a minute.
		_, _, _ = m.Conn.Get(), m.HostSaves.Get(), m.Minute.Get()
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

// diskP2P is the p2p section, its mesh with it, config.json holds now, and
// whether there is a config.json; one there that does not read is an
// error.
func diskP2P() (config.P2P, bool, error) {
	path, err := config.Path()
	if err != nil {
		return config.P2P{}, false, err
	}
	body, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return config.P2P{}, false, nil
	}
	if err != nil {
		return config.P2P{}, false, err
	}
	var disk config.Config
	if err := json.Unmarshal(body, &disk); err != nil {
		return config.P2P{}, false, fmt.Errorf("parse %s: %w", path, err)
	}
	return disk.P2P, true, nil
}

// withP2POnDisk is next to save with the p2p section config.json holds now.
// A save of anything but it writes it back as the file has it, though it
// was changed there since the window read it (the mesh made exclusive,
// removed, or written so it no longer reads; the listen address it
// advertises from set), rather than as the window read it; a config.json
// that does not read is not written over.
func withP2POnDisk(next config.Config) (config.Config, error) {
	disk, ok, err := diskP2P()
	if err != nil {
		return next, err
	}
	if ok {
		next.P2P = disk
	}
	return next, nil
}

// withP2P is d with the p2p fields of from: IVNP, the listen address, the
// LAN, the fallback, relaying, participation, and the dedicated mesh.
func (d hostDraft) withP2P(from hostDraft) hostDraft {
	d.P2P, d.Listen, d.LAN, d.I2PFallback = from.P2P, from.Listen, from.LAN, from.I2PFallback
	d.RelayedOnly, d.Participation = from.RelayedOnly, from.Participation
	return d.withMesh(from)
}

// mergedP2P is page with its p2p fields merged with disk's as they differ
// from read's, what the page was read from: each the page edited keeps the
// page's, each it did not takes the file's now.
func mergedP2P(page, read, disk hostDraft) hostDraft {
	page = p2pAsRead(page, read)
	return page.withP2P(mergedFields(page, read, disk))
}

// p2pAsRead is page with each p2p text field as read when it reads the
// same: the listen address, the network ID and the advertised address,
// spaces about them aside; the lists, blank lines and spaces about each
// entry aside. Spaces or blank lines typed into one are no edit, to be
// merged as one or taken for the mesh edited.
func p2pAsRead(page, read hostDraft) hostDraft {
	for _, f := range []struct{ page, read *string }{
		{&page.Listen, &read.Listen}, {&page.MeshNetID, &read.MeshNetID}, {&page.MeshAdvertise, &read.MeshAdvertise},
	} {
		if strings.TrimSpace(*f.page) == strings.TrimSpace(*f.read) {
			*f.page = *f.read
		}
	}
	// Network IDs that read as numbers are the same number however
	// written (042 for 42), as the save writes them; a blank one, or one
	// that does not read, is told as written.
	if a, err := strconv.ParseUint(strings.TrimSpace(page.MeshNetID), 10, 32); err == nil {
		if b, err := strconv.ParseUint(strings.TrimSpace(read.MeshNetID), 10, 32); err == nil && a == b {
			page.MeshNetID = read.MeshNetID
		}
	}
	for _, f := range []struct{ page, read *string }{
		{&page.MeshFloodfills, &read.MeshFloodfills}, {&page.MeshReseedURLs, &read.MeshReseedURLs},
		{&page.MeshReseedCerts, &read.MeshReseedCerts},
	} {
		if slices.Equal(lines(*f.page), lines(*f.read)) {
			*f.page = *f.read
		}
	}
	// Router hashes as the page writes them, one line of I2P base64,
	// however pasted.
	if slices.Equal(routerHashLines(lines(page.MeshAllowed)), routerHashLines(lines(read.MeshAllowed))) {
		page.MeshAllowed = read.MeshAllowed
	}
	return page
}

// mergedFields is draft with each field it has as base has it taken from
// disk: a three-way merge of a struct of comparable fields.
func mergedFields[T any](draft, base, disk T) T {
	d, b, k := reflect.ValueOf(&draft).Elem(), reflect.ValueOf(base), reflect.ValueOf(disk)
	for i := range d.NumField() {
		if d.Field(i).CanSet() && d.Field(i).Equal(b.Field(i)) {
			d.Field(i).Set(k.Field(i))
		}
	}
	return draft
}

// sameMeshWritten reports whether two meshes are written the same: a mesh
// that does not read is told from another that does not by what it says.
func sameMeshWritten(a, b config.Mesh) bool {
	// As a p2p section writes them: a mesh written twice as two mesh keys,
	// not as the list it is kept as.
	ja, errA := json.Marshal(config.P2P{Mesh: a})
	jb, errB := json.Marshal(config.P2P{Mesh: b})
	return errA == nil && errB == nil && bytes.Equal(ja, jb)
}

// stillHeld reports whether page still holds any of the mesh edits held,
// field by field: a field held (held otherwise than from, what the sync
// read) not yet back to what the sync read. Another field edited since,
// or the field edited further over the user's own text, lifts none of
// them: what the file holds there is seen only by a revert.
func stillHeld(page, held, from hostDraft) bool {
	p, h, f := reflect.ValueOf(page), reflect.ValueOf(held), reflect.ValueOf(from)
	for i := range h.NumField() {
		if !h.Field(i).Equal(f.Field(i)) && !p.Field(i).Equal(f.Field(i)) {
			return true
		}
	}
	return false
}
