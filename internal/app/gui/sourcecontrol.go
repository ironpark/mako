package gui

import (
	"context"
	"strings"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/app/gui/skin"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// The source control tab is the bundled mako-git plugin's block: the work
// tree's changes, history, branches and stashes, and its repository's pull
// requests, issues and runs on its forge, in one panel. What the window
// asks of it, a pull request or run to show or a pull request to open, it
// hands the plugin as the argument of its hidden open command.

// sourceControlPlugin is the plugin whose block the source control tab is.
const sourceControlPlugin = "mako-git"

// sourceControlOpen is the plugin's command that shows what its argument
// names: "pr:<n>", "run:<id>", "issue:<n>", "create_pr", or a view.
const sourceControlOpen = "open"

// openSourceControl shows the source control tab on root, the folder the
// tab follows when it is "", and has it open what names.
func (m *model) openSourceControl(root fileRoot, what string) {
	if root.Path == "" {
		root = signal.Untrack(m.repoFolder)
	} else if signal.Untrack(m.repoFolder) != root {
		signal.Set(m.overlays.RepoPick, repoPick{For: signal.Peek(m.Roots).own(), At: root})
	}
	m.revealBlock(gitTab)
	if root.Path == "" {
		return
	}
	m.actOnPlugin(&protocol.PluginAction{
		PluginId: sourceControlPlugin,
		Op:       protocol.PluginRun,
		Command:  sourceControlOpen,
		Scope:    protocol.FolderScope(m.remoteID(root.Node), root.Path),
		Value:    what,
	})
}

// fetchPullHead fetches pull request n's head into the repository at root,
// then calls done with its commit; a failure is told, and done not called.
func (m *model) fetchPullHead(root fileRoot, n int64, done func(head string)) {
	req := &protocol.ForgeRun{NodeId: m.remoteID(root.Node), Root: root.Path, Op: protocol.ForgeOpFetchPR, Number: n}
	m.showPluginToast(T("Fetching the pull request…"))
	fetch(m, gitOpTimeout, func(ctx context.Context, c *client.Client) (*protocol.GitResult, error) {
		return c.ForgeRun(ctx, req)
	}, func(r *protocol.GitResult, err error) {
		if err != nil {
			m.showPluginToast(nodeErr(err))
			return
		}
		done(strings.TrimSpace(r.GetOutput()))
	})
}

// tabGlyph is the glyph a tab of the window's own block leads with, nil for
// none: the source control tab's graph, in the accent while it is chosen.
func tabGlyph(block string, chosen bool) ggui.Widget {
	if block != gitTab {
		return nil
	}
	fg := skin.Muted
	if chosen {
		fg = skin.AccentBright
	}
	return icon("git-fork").Size(13).Color(fg)
}
