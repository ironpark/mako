package gui

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/wire/layoutdoc"
)

// A block is a piece of the window a layout document places by name
// (internal/layoutdoc). The window's own are registered here as
// mako.<name>, their names, titles and props as layoutdoc declares them,
// with what each draws; plugins' will be plugin:<id>/<block> and agents'
// agent:<session>/<id>, in the same registry, so a document names them
// all alike.

// blockChrome says whether the layout frames a block with chrome (a tab label
// when tabbed, a dock header when solo) or draws it bare.
type blockChrome int

const (
	chromeBare  blockChrome = iota // sidebar, header: no chrome from the layout
	chromePanel                    // a tab label when tabbed, a dock header when solo
)

// blockPlace is where the layout draws a block.
type blockPlace struct {
	Solo        bool                // only child of a stack, or a bare panel block
	SoloState   ggui.Readable[bool] // live standalone state in a layout; nil falls back to Solo
	SpaceWindow *spaceWindowState
	Center      bool // in the central area, as a sidebar page or a tab, not in a panel
}

// isSolo reports whether the block is currently rendered standalone,
// subscribing to SoloState when provided.
func (at blockPlace) isSolo() bool {
	if at.SoloState != nil {
		return signal.Get(at.SoloState)
	}
	return at.Solo
}

// soloReadable returns a reactive standalone signal for the block's placement.
func (at blockPlace) soloReadable() ggui.Readable[bool] {
	if at.SoloState != nil {
		return at.SoloState
	}
	return ggui.Const(at.Solo)
}

// blockDef is a registered block.
type blockDef struct {
	Name  string
	Title string // in English, drawn through T
	Scope string // "", "global", "space", "project", "session", or "folder"
	// Props is the JSON Schema of the block's props: an object schema whose
	// properties each give a type. A document's props for the block are
	// checked against it (layoutdoc.CheckProps).
	Props  map[string]any
	Chrome blockChrome
	Icon   string // dock header / tab glyph; "" none
	// Dynamic is true for runtime-registered plugin/agent blocks whose
	// availability changes across blockRegistry.rev updates.
	Dynamic bool
	// OnClose overrides closeBlockActionIn when non-nil; nil defaults to
	// m.closeLayoutBlockIn(sw, child.ID).
	OnClose func(m *model, sw *spaceWindowState, child *layoutdoc.Node)
	// Label, when set, is the block's name on a stack's tab, read as it
	// changes; otherwise the tab reads T(Title).
	Label func(m *model) string
	Build func(m *model, props map[string]any, at blockPlace) blockView
}

// blockView is a block as drawn: its body, and, for one a document sizes,
// the face of the edge that resizes it, so the edge reads as part of the
// block. Edge gets the edge's line and makes the face around it with
// edgeBox; nil draws it on the workspace's surface.
type blockView struct {
	Body ggui.Widget
	Edge func(line ggui.Widget, vertical bool) ggui.Widget
	// Tools are the block's header controls. The layout draws them in the dock
	// header when solo, or as a slim row atop Body when tabbed. nil means none.
	Tools ggui.Widget
	// Accessory goes right of Tools: the scope chip, and the provenance badge
	// for third-party plugins. nil means none.
	Accessory ggui.Widget
	// Menu adds items to the header ⋯ menu and to the tab's context menu
	// (Reload, Pin scope ▸ …).
	Menu func() []ui.MenuEntry
	// TitleInTools: Tools replace the title in the dock header (a plugin's
	// chrome = "toolbar", e.g. Git's branch dropdown).
	TitleInTools bool

	// Optional reactive overrides for blocks whose toolbar or chrome arrives
	// asynchronously (plugin blocks) or depends on active state (files/forge).
	hasTools       ggui.Readable[bool]
	hasToolbar     ggui.Readable[bool]
	titleInToolsOf ggui.Readable[bool]
}

// blockRegistry holds the blocks by name, in the order registered. The
// window's own are there from the start; plugins' and agents' come and
// go as the daemon has them, and rev counts the changes, for what draws
// them to follow.
type blockRegistry struct {
	defs  map[string]*blockDef
	names []string
	rev   *ggui.StateValue[int]
	// revs are the revs each plugin's and agent's block last changed at.
	revs map[string]int
}

func newBlockRegistry() *blockRegistry {
	return &blockRegistry{defs: map[string]*blockDef{}, rev: ggui.State(0), revs: map[string]int{}}
}

// replaceOf makes the blocks of a namespace, "plugin:" or "agent:", those
// of defs, by name: the others of it go. It reports whether any came,
// went or changed its title.
func (r *blockRegistry) replaceOf(prefix string, defs []blockDef) bool {
	want := map[string]blockDef{}
	for _, d := range defs {
		if strings.HasPrefix(d.Name, prefix) && layoutdoc.CheckBlockName(d.Name) == nil {
			d.Chrome = chromePanel
			d.Dynamic = true
			if d.OnClose == nil {
				d.OnClose = func(m *model, sw *spaceWindowState, child *layoutdoc.Node) { m.removePluginBlockIn(sw, child.Block) }
			}
			want[d.Name] = d
		}
	}
	changed := false
	for _, name := range slices.Clone(r.names) {
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		d, keep := want[name]
		wantProps := d.Props
		if wantProps == nil {
			wantProps = layoutdoc.NoProps()
		}
		cur := r.defs[name]
		if keep && d.Title == cur.Title && d.Scope == cur.Scope && d.Chrome == cur.Chrome && d.Icon == cur.Icon && reflect.DeepEqual(wantProps, cur.Props) {
			delete(want, name)
			continue
		}
		delete(r.defs, name)
		r.revs[name] = signal.Peek(r.rev) + 1
		r.names = slices.DeleteFunc(r.names, func(n string) bool { return n == name })
		changed = true
	}
	added := slices.Sorted(maps.Keys(want))
	for _, name := range added {
		if err := r.register(want[name]); err == nil {
			r.revs[name] = signal.Peek(r.rev) + 1
			changed = true
		}
	}
	if changed {
		signal.Update(r.rev, func(n int) int { return n + 1 })
	}
	return changed
}

// revOf counts the changes of one block, for what draws it to follow.
func (r *blockRegistry) revOf(name string) ggui.Readable[int] {
	return ggui.Map(r.rev, func(int) int { return r.revs[name] })
}

// register adds d; a name of no namespace, or one taken, is refused.
func (r *blockRegistry) register(d blockDef) error {
	if err := layoutdoc.CheckBlockName(d.Name); err != nil {
		return err
	}
	if _, ok := r.defs[d.Name]; ok {
		return fmt.Errorf("block %q is registered already", d.Name)
	}
	if d.Build == nil {
		return fmt.Errorf("block %q draws nothing", d.Name)
	}
	if d.Props == nil {
		d.Props = layoutdoc.NoProps()
	}
	if t, _ := d.Props["type"].(string); t != "object" {
		return fmt.Errorf("block %q: props schema is not an object schema", d.Name)
	}
	r.defs[d.Name] = &d
	r.names = append(r.names, d.Name)
	return nil
}

// BlockProps makes the registry a layoutdoc.Catalog.
func (r *blockRegistry) BlockProps(name string) (map[string]any, bool) {
	d, ok := r.defs[name]
	if !ok {
		return nil, false
	}
	return d.Props, true
}

func (r *blockRegistry) lookup(name string) (*blockDef, bool) {
	d, ok := r.defs[name]
	return d, ok
}

// list is every block, in the order registered: the catalog an agent
// building a document will read.
func (r *blockRegistry) list() []*blockDef {
	out := make([]*blockDef, len(r.names))
	for i, n := range r.names {
		out[i] = r.defs[n]
	}
	return out
}

// edgeBox is the face of a resize edge around line: panelEdgeWidth across
// the way the panel resizes.
func edgeBox(line ggui.Widget, vertical bool) *widget.BoxWidget {
	if vertical {
		return widget.Box(line).Height(panelEdgeWidth)
	}
	return widget.Box(line).Width(panelEdgeWidth)
}

// missingBlock stands where a document names a block not registered here,
// as a plugin's not installed on this node: the document keeps it, and the
// block comes back in its place once registered.
func missingBlock(name string) ggui.Widget {
	return widget.Box(widget.Center(widget.Column(
		icon("layout-grid").Size(22).Color(skin.ExtraMuted),
		widget.Text(T("Missing block")).Size(13).Weight(ggui.WeightMedium),
		muted(widget.Text(name).Size(12).Font(ggui.DefaultMonoFont())),
		muted(widget.Text(T("No block of this name is registered on this node.")).Size(12)),
	).Gap(6).Align(widget.AlignCenter))).Pad(12).Fill(skin.Surface0)
}
