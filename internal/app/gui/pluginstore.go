package gui

import (
	"context"
	"maps"
	"strings"
	"time"

	"github.com/ironpark/ggui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/mesh/client"
	"github.com/ironpark/mako/internal/wire/protocol"
)

// The plugin store, in Settings ▸ Add-ons: the plugins the daemon's
// registries list, searched across them all, installed, updated and
// removed by the daemon (internal/plugin/store), and the registries it
// reads. Nobody reviews a registry, so the store names, for every plugin,
// the registry it is from and its publisher's key, and nothing in it reads
// as "verified".

// storeState is the store as the window last had it. Its fields are the
// UI goroutine's.
type storeState struct {
	Results *ggui.StateValue[storeSearch]
	Busy    *ggui.StateValue[map[string]bool] // plugins being installed, updated or removed
	Err     *ggui.StateValue[string]
	// Registries are the daemon's, and RegistryURL the one being added.
	Registries  *ggui.StateValue[[]*protocol.RegistryInfo]
	RegistryURL *ggui.StateValue[string]
	// Known are the listings of plugins whose blocks a document places
	// but this node lacks, by ID, for their placeholders to offer them.
	Known *ggui.StateValue[map[string][]*protocol.PluginListing]
	// NewKey are the plugins installed by another publisher key than the
	// one this node had for their IDs, by ID: the fingerprints before and
	// now, said where the plugin asks to be allowed.
	NewKey *ggui.StateValue[map[string][2]string]
	asking map[string]bool
}

// storeSearch is the registries' answer to a search.
type storeSearch struct {
	Query    string
	Listings []*protocol.PluginListing
	Err      string
	Loading  bool
}

// unasked is whether the registries have not been searched yet.
func (r storeSearch) unasked() bool {
	return r.Query == "" && r.Listings == nil && !r.Loading && r.Err == ""
}

func newStoreState() *storeState {
	return &storeState{
		Results:     ggui.State(storeSearch{}).WithEqual(deepEqual),
		Busy:        ggui.State(map[string]bool{}).WithEqual(maps.Equal),
		Err:         ggui.State(""),
		Registries:  ggui.State([]*protocol.RegistryInfo(nil)).WithEqual(deepEqual),
		RegistryURL: ggui.State(""),
		Known:       ggui.State(map[string][]*protocol.PluginListing{}).WithEqual(deepEqual),
		NewKey:      ggui.State(map[string][2]string{}).WithEqual(maps.Equal),
		asking:      map[string]bool{},
	}
}

// searchStore asks the daemon's registries for the plugins matching
// query.
func (m *model) searchStore(query string) {
	if m.post == nil {
		return
	}
	query = strings.TrimSpace(query)
	signal.Set(m.store.Results, storeSearch{Query: query, Listings: signal.Peek(m.store.Results).Listings, Loading: true})
	fetch(m, 40*time.Second, func(ctx context.Context, c *client.Client) (*protocol.PluginListings, error) {
		return c.SearchPlugins(ctx, &protocol.SearchPlugins{Query: query})
	}, func(found *protocol.PluginListings, err error) {
		if signal.Peek(m.store.Results).Query != query {
			return // another search went out meanwhile
		}
		r := storeSearch{Query: query, Listings: found.GetListings()}
		if err != nil {
			r.Err = errorText(err)
		}
		signal.Set(m.store.Results, r)
		m.loadRegistries() // reading them may have failed, or come back
	})
}

// loadRegistries lists the daemon's registries again.
func (m *model) loadRegistries() {
	if m.post == nil {
		return
	}
	fetch(m, 15*time.Second, func(ctx context.Context, c *client.Client) (*protocol.Registries, error) {
		return c.Registries(ctx)
	}, func(regs *protocol.Registries, err error) {
		if err == nil {
			signal.Set(m.store.Registries, regs.GetRegistries())
		}
	})
}

// changeRegistry adds, removes or reads again the daemon's registries,
// then searches again, for the listings to follow.
func (m *model) changeRegistry(op, url string) {
	if m.post == nil {
		return
	}
	signal.Set(m.store.Err, "")
	fetch(m, 40*time.Second, func(ctx context.Context, c *client.Client) (*protocol.Registries, error) {
		return c.RegistryAction(ctx, &protocol.RegistryAction{Op: op, Url: url})
	}, func(regs *protocol.Registries, err error) {
		if err != nil {
			signal.Set(m.store.Err, errorText(err))
			return
		}
		if op == protocol.RegistryAdd {
			signal.Set(m.store.RegistryURL, "")
		}
		signal.Set(m.store.Registries, regs.GetRegistries())
		signal.Set(m.store.Known, map[string][]*protocol.PluginListing{})
		m.store.asking = map[string]bool{}
		m.searchStore(signal.Peek(m.addons.Query))
	})
}

// installPlugin installs, updates or removes a plugin by the daemon. What
// it asks for is then asked in the window's bar, as for any plugin.
func (m *model) installPlugin(op, id, registry string) {
	if m.post == nil {
		return
	}
	busy := func(on bool) {
		next := maps.Clone(signal.Peek(m.store.Busy))
		if on {
			next[id] = true
		} else {
			delete(next, id)
		}
		signal.Set(m.store.Busy, next)
	}
	busy(true)
	signal.Set(m.store.Err, "")
	fetch(m, 3*time.Minute, func(ctx context.Context, c *client.Client) (*protocol.PluginInstalled, error) {
		return c.InstallPlugin(ctx, &protocol.InstallPlugin{Op: op, Id: id, Registry: registry})
	}, func(done *protocol.PluginInstalled, err error) {
		busy(false)
		if err != nil {
			signal.Set(m.store.Err, errorText(err))
		}
		signal.Update(m.store.NewKey, func(k map[string][2]string) map[string][2]string {
			next := maps.Clone(k)
			delete(next, id)
			if prev := done.GetPreviousFingerprint(); err == nil && prev != "" {
				next[id] = [2]string{prev, done.GetFingerprint()}
			}
			return next
		})
		// What is asked for is asked at once, whatever was put off before.
		signal.Update(m.plugins.Later, func(l map[string]bool) map[string]bool {
			next := maps.Clone(l)
			delete(next, id)
			return next
		})
		m.link.pluginsStale.Store(true)
		m.link.pollNow()
		delete(m.store.asking, id)
		m.lookUpPlugin(id)
		if r := signal.Peek(m.store.Results); r.Listings != nil || r.Query != "" {
			m.searchStore(r.Query)
		}
	})
}

// lookUpPlugin asks the registries once for a plugin whose block a
// document places but this node lacks, for its placeholder to offer it.
func (m *model) lookUpPlugin(id string) {
	if m.post == nil || m.store.asking[id] {
		return
	}
	m.store.asking[id] = true
	fetch(m, 40*time.Second, func(ctx context.Context, c *client.Client) (*protocol.PluginListings, error) {
		return c.SearchPlugins(ctx, &protocol.SearchPlugins{Id: id})
	}, func(found *protocol.PluginListings, err error) {
		if err != nil {
			return
		}
		signal.Update(m.store.Known, func(k map[string][]*protocol.PluginListing) map[string][]*protocol.PluginListing {
			next := maps.Clone(k)
			next[id] = found.GetListings()
			return next
		})
	})
}

// storeOpen says this window's daemon has registries to install from.
func (m *model) storeOpen() bool {
	return m.sessions.peekConn().Self.GetRevision() >= protocol.RevisionPluginStore
}

// hasStore is storeOpen, for what shows it.
func (m *model) hasStore() bool {
	return m.sessions.conn().Self.GetRevision() >= protocol.RevisionPluginStore
}
