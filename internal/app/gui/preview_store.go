package gui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/dev/zed"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// storePreview renders a plugin's way from a registry into the window,
// as something else drives the registry: its block missing with an offer
// to install it, the store, the install asking, the block, an update
// that asks for more, one signed by another key refused, and the plugin
// blocked. The window acts as the user would, with the calls its buttons
// make; between steps it leaves a file in sig, named for what it waits
// for next, for the driver to do it.
func storePreview(m *model, id string, semantics func() string, sig string, do func(func()) previewStep,
	frames func(int) previewStep, shot func(string) previewStep) []previewStep {
	waitFor := func(what string, cond func() bool) previewStep {
		var since time.Time
		return func() (bool, error) {
			if since.IsZero() {
				since = time.Now()
			}
			if cond() {
				return true, nil
			}
			if time.Since(since) > 2*time.Minute {
				return false, fmt.Errorf("preview: timed out waiting for %s", what)
			}
			return false, nil
		}
	}
	notifyStep := func(name string) previewStep {
		return do(func() { _ = os.WriteFile(filepath.Join(sig, name), nil, 0o644) })
	}
	plugin := func() *protocol.PluginInfo { return m.pluginOf(id) }
	state := func(s string) func() bool { return func() bool { return plugin().GetState() == s } }
	shows := func(text string) func() bool { return func() bool { return strings.Contains(semantics(), text) } }
	theme := func(t string) func() {
		return func() { signal.Update(m.Prefs, func(p prefs) prefs { p.Theme = t; return p }) }
	}
	settings := do(func() { m.openSettings(addonStoresSection) })
	workspace := do(func() { signal.Set(m.settings.Page, "workspace") })
	listed := func() bool {
		for _, l := range signal.Peek(m.store.Results).Listings {
			if l.GetId() == id {
				return true
			}
		}
		return false
	}
	return []previewStep{
		do(theme("dark")),
		waitFor("the daemon", func() bool { return m.sessions.peekConn().OK && m.storeOpen() }),
		waitFor("the offer to install", func() bool { return len(signal.Peek(m.store.Known)[id]) > 0 }),
		frames(30), shot("89-store-missing-offer"),
		settings, waitFor("the listing", listed), frames(30), shot("90-store"),
		do(theme("light")), frames(20), shot("90-store-light"), do(theme("dark")),
		workspace,
		do(func() { m.installPlugin(protocol.InstallOp, id, "") }),
		waitFor("the plugin to ask", state(protocol.PluginWaiting)),
		notifyStep("installed"),
		frames(30), shot("91-store-install-asks"),
		do(func() { m.actOnPlugin(&protocol.PluginAction{PluginId: id, Op: protocol.PluginGrant}) }),
		waitFor("the plugin to run", state(protocol.PluginRunning)),
		waitFor("its runs", shows("lint")),
		frames(30), shot("92-store-block"),
		notifyStep("publish-v2"),
		waitFor("the update", func() bool { return plugin().GetUpdate() != "" }),
		settings, frames(30), shot("93-store-update-available"),
		do(func() { m.installPlugin(protocol.UpdateOp, id, "") }),
		waitFor("the update to ask", func() bool { return plugin().GetState() == protocol.PluginWaiting && plugin().GetVersion() == "0.2.0" }),
		workspace, frames(30), shot("94-store-update-asks"),
		settings, frames(20), shot("95-store-update-asks-settings"),
		do(func() { m.actOnPlugin(&protocol.PluginAction{PluginId: id, Op: protocol.PluginGrant}) }),
		waitFor("the update to run", state(protocol.PluginRunning)),
		notifyStep("publish-v3"),
		waitFor("v0.3 listed", func() bool {
			for _, l := range signal.Peek(m.store.Results).Listings {
				if l.GetId() == id && l.GetVersion() == "0.3.0" {
					return true
				}
			}
			if r := signal.Peek(m.store.Results); !r.Loading {
				m.searchStore("") // the driver says when it published; ask again until it has
			}
			return false
		}),
		do(func() { m.installPlugin(protocol.UpdateOp, id, "") }),
		waitFor("the refusal", func() bool { return strings.Contains(signal.Peek(m.store.Err), "same key") }),
		frames(30), shot("96-store-other-key-refused"),
		notifyStep("block"),
		waitFor("the plugin blocked", state(protocol.PluginBlocked)),
		frames(30), shot("97-store-blocked-settings"),
		workspace, frames(30), shot("98-store-blocked-block"),
		notifyStep("done"),
	}
}

// previewAddons fills Settings ▸ Add-ons, with no daemon and no store asked.
func previewAddons(m *model) {
	const registry, key = "https://github.com/ironpark/mako", "3f9a-12c4-77be-9d01-55aa-e210"
	signal.Set(m.sessions.Conn, connState{OK: true, Self: &protocol.Node{Id: "n1", Name: "studio", Revision: protocol.Revision}})
	signal.Set(m.plugins.List, []*protocol.PluginInfo{
		{Id: "kanban", Version: "1.2.0", Publisher: "mako", State: protocol.PluginRunning, Bundled: true},
		{Id: "ci-status", Version: "0.4.1", Publisher: "mako", State: protocol.PluginWaiting, Installed: true, Source: registry, Update: "0.5.0",
			Permissions: []string{"net:api.github.com", "storage"}, Asked: []string{"net:api.github.com", "storage"},
			Settings: []*protocol.PluginSetting{{Key: "repo", Type: "string", Label: "Repository"}}},
	})
	signal.Set(m.ext.Installed, []zed.Extension{
		{ID: "context7", Name: "Context7", Version: "1.0.3", Description: "Current documentation for libraries.", ContextServers: map[string]struct{}{"context7": {}}},
		{ID: "svelte", Name: "Svelte", Version: "0.2.7", Languages: []string{"languages/svelte"}},
	})
	signal.Set(m.ext.Results, extSearch{Listings: []zed.Listing{
		{ID: "svelte", Name: "Svelte", Version: "0.2.8", Description: "Svelte support.", Provides: []string{"languages", "language-servers"}, Authors: []string{"Zed"}, DownloadCount: 812_000},
		{ID: "postgres", Name: "Postgres", Version: "1.4.0", Description: "Query a database.", Provides: []string{"context-servers"}, Authors: []string{"Zed"}, DownloadCount: 90_500},
	}})
	signal.Set(m.store.Results, storeSearch{Listings: []*protocol.PluginListing{
		{Id: "okf", Version: "0.3.0", Publisher: "mako", Fingerprint: key, Registry: registry, Description: "Notes of a project, as pages.", Permissions: []string{"storage"}},
	}})
	signal.Set(m.store.Registries, []*protocol.RegistryInfo{{Url: registry, Name: "mako", Builtin: true, Plugins: 6, FetchedAt: 1_767_000_000}})
}
