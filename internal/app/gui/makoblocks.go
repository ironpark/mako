package gui

import (
	"image/color"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/widget"

	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/wire/layoutdoc"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// The right panel's tabs, which the panel, a stack in the default
// document, shows one of: the details stack's active state holds one of
// these.
const (
	filesTab  = layoutdoc.BlockFiles
	gitTab    = layoutdoc.BlockGit
	agentsTab = layoutdoc.BlockAgents

	// gitPluginBlock is the bundled Git plugin block aliased by mako.git.
	gitPluginBlock = "plugin:mako-git/panel"
)

// makoViews are what the window's own blocks draw, by name; layoutdoc
// declares the blocks themselves.
var makoViews = map[string]blockDef{
	layoutdoc.BlockSidebar: {Build: func(m *model, _ map[string]any, _ blockPlace) blockView {
		// The space's colour washes the sidebar and the edge beside it
		// as one.
		tint := spaceTint(m)
		return blockView{
			Body: sidebarIn(m, tint),
			Edge: func(line ggui.Widget, vertical bool) ggui.Widget {
				return ggui.View(tint, func(c color.NRGBA) ggui.Widget {
					return edgeBox(line, vertical).Fill(skin.Sidebar).Gradient(spaceWash(c))
				})
			},
		}
	}},
	layoutdoc.BlockHeader: {Build: func(m *model, _ map[string]any, _ blockPlace) blockView { return blockView{Body: workspaceHeader(m)} }},
	filesTab:              {Chrome: chromePanel, Icon: "folder", Build: func(m *model, _ map[string]any, at blockPlace) blockView { return filesPanelView(m, at) }},
	// The source control tab: the work tree's changes and history, and its
	// repository's pull requests, issues and runs on its forge.
	gitTab: {Chrome: chromePanel, Icon: "git-fork", Label: func(*model) string { return T("Source Control") },
		Build: func(m *model, _ map[string]any, at blockPlace) blockView {
			// The plugin's toolbar picks among the project's folders.
			v := treeBlockView(m, gitPluginBlock, blockOrigin{plugin: sourceControlPlugin}, T("Source Control"), protocol.ScopeFolder, nil, at)
			v.Body = widget.Column(worktreeLeftoversBanner(m), widget.Expanded(v.Body)).Stretch()
			return v
		}},
	agentsTab:             {Chrome: chromePanel, Icon: "users", Build: func(m *model, _ map[string]any, at blockPlace) blockView { return projectAgentsPanelView(m, at) }},
	layoutdoc.BlockAvatar: {Chrome: chromePanel, Icon: "bot", Build: func(m *model, _ map[string]any, _ blockPlace) blockView { return blockView{Body: avatarBlockPanel(m)} }},
	layoutdoc.BlockBrowser: {Chrome: chromePanel, Icon: "globe", Label: func(*model) string { return T("Browser") },
		Build: func(m *model, _ map[string]any, at blockPlace) blockView { return browserPanelView(m, at) }},
}

// builtinBlocks is a registry of the window's own blocks.
func builtinBlocks() *blockRegistry {
	r := newBlockRegistry()
	for _, b := range layoutdoc.Builtin() {
		d := makoViews[b.Name]
		d.Name, d.Title, d.Props = b.Name, b.Title, b.Props
		if err := r.register(d); err != nil {
			panic(err) // the window's own names are the code's
		}
	}
	return r
}
