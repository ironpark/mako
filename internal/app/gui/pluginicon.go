package gui

import (
	"cmp"
	"sync"

	"github.com/ironpark/ggui/ui/icons"

	"github.com/ironpark/mako/internal/app/gui/signal"
)

// blockIcon is the icon called name as the plugin of block has it, the
// package glyph for no name. Reactive: reads m.plugins.List.
func blockIcon(m *model, block, name string) *icons.Widget {
	return shippedIcon(m, pluginIDFromBlock(block), cmp.Or(name, "package"))
}

// shippedIcon is the icon called name that the plugin ships, else the
// bundled one. Reactive: reads m.plugins.List.
func shippedIcon(m *model, pluginID, name string) *icons.Widget {
	if svg := shippedSVG(m, pluginID, name); svg != nil {
		return icons.New(svg)
	}
	return pluginIcon(name)
}

// shippedSVG is the icon called name that the plugin ships, nil for none.
func shippedSVG(m *model, pluginID, name string) *icons.SVG {
	for _, p := range signal.Get(m.plugins.List) {
		if p.GetId() == pluginID {
			return parseIcon(p.GetIcons()[name])
		}
	}
	return nil
}

// parsedIcons holds the icons plugins ship by their source, nil for one
// that is no icon: a listing comes with every change of a plugin's state,
// and each parse would draw into a texture of its own.
var parsedIcons sync.Map // string → *icons.SVG

func parseIcon(source string) *icons.SVG {
	if source == "" {
		return nil
	}
	if svg, ok := parsedIcons.Load(source); ok {
		return svg.(*icons.SVG)
	}
	svg, err := icons.Parse([]byte(source))
	if err != nil {
		svg = nil
	}
	kept, _ := parsedIcons.LoadOrStore(source, svg)
	return kept.(*icons.SVG)
}
