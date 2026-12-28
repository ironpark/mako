package gui

import (
	"image/color"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui/icons"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// blockIcon draws the icon a plugin's block declares, "package" for none.
func blockIcon(m *model, block string, size float64, col color.Color) ggui.Widget {
	return namedBlockIcon(m, block, "", size, col)
}

// namedBlockIcon draws the icon called name as the plugin of block has it,
// or for no name the one the block declares.
func namedBlockIcon(m *model, block, name string, size float64, col color.Color) ggui.Widget {
	return shippedIcon(m, pluginIDFromBlock(block), size, col, func(list []*protocol.PluginInfo) string {
		if name != "" {
			return name
		}
		return declaredIcon(list, block)
	})
}

// pluginBadgeIcon draws the icon of the plugin's first block that declares
// one, "package" when none does.
func pluginBadgeIcon(m *model, pluginID string, size float64, col color.Color) ggui.Widget {
	return shippedIcon(m, pluginID, size, col, func(list []*protocol.PluginInfo) string {
		for _, b := range pluginIn(list, pluginID).GetBlocks() {
			if b.GetIcon() != "" && b.GetIcon() != noIcon {
				return b.GetIcon()
			}
		}
		return "package"
	})
}

// iconFace is what a plugin's icon is drawn from: the plugin's own file, or
// for none a bundled icon's name.
type iconFace struct {
	svg     *icons.SVG
	bundled string
}

// shippedIcon draws the icon nameOf finds in the plugins' listing: the
// plugin's own file of the name, else the bundled icon. It follows the
// listing by itself, so that what it stands in need not be built reactively
// to show an icon that changed, nor be built again for what else changes in
// the listing.
func shippedIcon(m *model, pluginID string, size float64, col color.Color, nameOf func([]*protocol.PluginInfo) string) ggui.Widget {
	face := ggui.Derived(func(read ggui.Read) iconFace {
		list := read.Get(m.plugins.List)
		name := nameOf(list)
		if svg := m.plugins.parsedIcon(pluginIn(list, pluginID).GetIcons()[name]); svg != nil {
			return iconFace{svg: svg}
		}
		return iconFace{bundled: name}
	})
	return ggui.View(face, func(f iconFace) *icons.Widget {
		w := pluginIcon(f.bundled)
		if f.svg != nil {
			w = icons.New(f.svg)
		}
		return w.Size(size).Color(col)
	})
}

// declaredIcon is the icon a plugin's block declares; for an aside that
// declares none, its page's; else "package".
func declaredIcon(list []*protocol.PluginInfo, block string) string {
	page := ""
	for _, b := range pluginIn(list, pluginIDFromBlock(block)).GetBlocks() {
		switch {
		case b.GetIcon() == "":
		case b.GetName() == block:
			return b.GetIcon()
		case b.GetAside() == block && page == "":
			page = b.GetIcon()
		}
	}
	if page != "" {
		return page
	}
	return "package"
}

// noIcon is the icon a block names to have none, and no room kept for one.
const noIcon = "none"

// withoutIcon tells whether block asks for no icon, following the listing.
func withoutIcon(m *model, block string) ggui.Readable[bool] {
	return ggui.Derived(func(read ggui.Read) bool {
		return declaredIcon(read.Get(m.plugins.List), block) == noIcon
	})
}

// pluginIn is the plugin of the ID in list, nil for none.
func pluginIn(list []*protocol.PluginInfo, id string) *protocol.PluginInfo {
	for _, p := range list {
		if p.GetId() == id {
			return p
		}
	}
	return nil
}

// parsedIcon is an icon plugins ship, by its source, nil for none. A
// listing comes with every change of a plugin's state, and an icon parsed
// again would draw into a texture of its own. UI goroutine only.
func (s *pluginsState) parsedIcon(source string) *icons.SVG {
	if source == "" {
		return nil
	}
	svg, ok := s.icons[source]
	if !ok {
		svg, _ = icons.Parse([]byte(source)) // nil for one that is no icon
		s.icons[source] = svg
	}
	return svg
}

// pruneIcons lets go of the parsed icons the listing no longer has.
func (s *pluginsState) pruneIcons() {
	listed := map[string]bool{}
	for _, p := range signal.Peek(s.List) {
		for _, source := range p.GetIcons() {
			listed[source] = true
		}
	}
	for source := range s.icons {
		if !listed[source] {
			delete(s.icons, source)
		}
	}
}
