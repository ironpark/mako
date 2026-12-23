package gui

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/sys/browserext"
	"github.com/ironpark/mako/internal/wire/config"
	"github.com/ironpark/mako/internal/wire/guiprefs"
)

const makoBrowserExtensionProfile = "mako-default"

// loadedBrowserExt combines ggui's native extension metadata with a decoded
// GPU image for rendering the toolbar and settings icons cleanly.
type loadedBrowserExt struct {
	Info ggui.WebViewExtensionInfo
	Img  *ggfx.Image
}

func (m *model) browserExtensionsDir() string {
	dir, err := config.Dir()
	if err != nil || dir == "" {
		return ""
	}
	return filepath.Join(dir, "browser-extensions")
}

func (m *model) browserExtensionsAvailable() bool {
	if m != nil && m.web != nil && m.web.extSyncer != nil {
		return true
	}
	return ggui.WebViewExtensionsAvailable()
}

// extensionProfileForTab returns the WebExtension profile ID to bind when
// creating a WebView for kind, or "" when extensions should not run in it.
func (m *model) extensionProfileForTab(kind webTabKind) string {
	if !m.browserExtensionsAvailable() {
		return ""
	}
	cfg := signal.Peek(m.Prefs).BrowserExtensions.Normalized()
	switch kind {
	case webTabNormal:
		// Always bind normal tabs to Mako's extension profile so newly enabled
		// extensions apply immediately without reopening existing tabs.
		return makoBrowserExtensionProfile
	case webTabAgentVerify:
		if cfg.ShareWithAgent {
			return makoBrowserExtensionProfile
		}
		return ""
	default:
		return ""
	}
}

func (m *model) ensureBrowserExtensionHooks() {
	if m == nil || m.web == nil || !ggui.WebViewExtensionsAvailable() {
		return
	}
	m.web.extHooksOnce.Do(func() {
		ggui.SetWebViewExtensionHooks(makoBrowserExtensionProfile, ggui.WebViewExtensionHooks{
			OnOpenTab: func(rawURL string) {
				rawURL = strings.TrimSpace(rawURL)
				if rawURL == "" || m.post == nil {
					return
				}
				m.post(func() {
					m.openWebTab(webTabOptions{URL: rawURL, Kind: webTabNormal})
				})
			},
			OnActionUpdate: func(_ string) {
				m.refreshLoadedBrowserExts()
			},
		})
	})
}

func toLoadedBrowserExts(infos []ggui.WebViewExtensionInfo) []loadedBrowserExt {
	if len(infos) == 0 {
		return nil
	}
	out := make([]loadedBrowserExt, len(infos))
	for i, info := range infos {
		var img *ggfx.Image
		if info.Icon != nil {
			img = ggfx.NewImageFromImage(info.Icon)
		}
		out[i] = loadedBrowserExt{Info: info, Img: img}
	}
	return out
}

// syncBrowserExtensions reconciles Mako's native WebExtension profile with the
// enabled entries in m.Prefs.BrowserExtensions off the UI goroutine.
func (m *model) syncBrowserExtensions(userInitiated bool) {
	if m == nil || m.web == nil {
		return
	}
	if !m.browserExtensionsAvailable() {
		if m.settings != nil {
			signal.Set(m.settings.BrowserLoadedExts, nil)
		}
		return
	}
	cfg := signal.Peek(m.Prefs).BrowserExtensions.Normalized()
	specs := make([]ggui.WebViewExtensionSpec, 0, len(cfg.Items))
	for _, item := range cfg.Items {
		if item.Enabled {
			specs = append(specs, ggui.WebViewExtensionSpec{
				ID:   item.ID,
				Path: item.Path,
			})
		}
	}
	if !userInitiated && len(specs) == 0 && (m.settings == nil || len(signal.Peek(m.settings.BrowserLoadedExts)) == 0) {
		return
	}
	m.ensureBrowserExtensionHooks()

	m.web.extMu.Lock()
	m.web.extSyncGen++
	gen := m.web.extSyncGen
	syncer := m.web.extSyncer
	m.web.extMu.Unlock()

	if m.settings != nil {
		signal.Set(m.settings.BrowserExtSyncing, true)
		signal.Set(m.settings.BrowserExtErr, "")
	}

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()

		var (
			infos []ggui.WebViewExtensionInfo
			err   error
		)
		if syncer != nil {
			infos, err = syncer(ctx, makoBrowserExtensionProfile, specs)
		} else {
			infos, err = ggui.SyncWebViewExtensions(ctx, makoBrowserExtensionProfile, specs)
		}

		m.web.extMu.Lock()
		stale := m.web.extSyncGen != gen
		m.web.extMu.Unlock()
		if stale || m.post == nil {
			return
		}

		loaded := toLoadedBrowserExts(infos)
		m.post(func() {
			if m.settings != nil {
				signal.Set(m.settings.BrowserExtSyncing, false)
				signal.Set(m.settings.BrowserLoadedExts, loaded)
				if err != nil {
					signal.Set(m.settings.BrowserExtErr, err.Error())
				} else {
					signal.Set(m.settings.BrowserExtErr, "")
					if len(loaded) > 0 {
						signal.Set(m.settings.BrowserExtStatus, Tf("%d extensions active.", len(loaded)))
					} else {
						signal.Set(m.settings.BrowserExtStatus, "")
					}
				}
			}
			if userInitiated && m.toaster != nil {
				if err != nil {
					m.toaster.Push(ui.Toast(T("Could not load browser extensions"), err.Error()).Destructive())
				}
			}
			if len(loaded) > 0 && syncer == nil {
				time.AfterFunc(800*time.Millisecond, func() {
					m.refreshLoadedBrowserExts()
				})
			}
		})
	}()
}

// refreshLoadedBrowserExts refreshes toolbar badge/label metadata from the live
// WebExtension controller after an extension updates its action state.
func (m *model) refreshLoadedBrowserExts() {
	if m == nil || m.web == nil || !ggui.WebViewExtensionsAvailable() {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		infos, err := ggui.LoadedWebViewExtensions(ctx, makoBrowserExtensionProfile)
		if err != nil || m.post == nil {
			return
		}
		loaded := toLoadedBrowserExts(infos)
		m.post(func() {
			if m.settings != nil {
				signal.Set(m.settings.BrowserLoadedExts, loaded)
			}
		})
	}()
}

// installBrowserExtensionFromPath validates and installs an unpacked folder or
// .zip/.xpi/.crx archive, persists it to gui.json, and loads it immediately.
func (m *model) installBrowserExtensionFromPath(srcPath string, copyDir bool, preferredID string) {
	if m == nil || m.web == nil {
		return
	}
	storeDir := m.browserExtensionsDir()
	if m.settings != nil {
		signal.Set(m.settings.BrowserExtSyncing, true)
		signal.Set(m.settings.BrowserExtErr, "")
	}
	go func() {
		inst, err := browserext.InstallFromPath(storeDir, srcPath, copyDir, preferredID)
		if m.post == nil {
			return
		}
		m.post(func() {
			if err != nil {
				if m.settings != nil {
					signal.Set(m.settings.BrowserExtSyncing, false)
					signal.Set(m.settings.BrowserExtErr, err.Error())
				}
				if m.toaster != nil {
					m.toaster.Push(ui.Toast(T("Could not add browser extension"), err.Error()).Destructive())
				}
				return
			}
			entry := guiprefs.BrowserExtensionEntry{
				ID:      inst.ID,
				Name:    inst.Manifest.Name,
				Path:    inst.Path,
				Enabled: true,
				Managed: inst.Managed,
			}
			signal.Update(m.Prefs, func(p prefs) prefs {
				items := slices.Clone(p.BrowserExtensions.Items)
				replaced := false
				for i := range items {
					if items[i].ID == entry.ID {
						items[i] = entry
						replaced = true
						break
					}
				}
				if !replaced {
					items = append(items, entry)
				}
				p.BrowserExtensions.Items = items
				return p.normalized()
			})
			if m.toaster != nil {
				m.toaster.Push(ui.Toast(T("Browser extensions"), Tf("Added %s.", entry.Name)))
			}
			m.syncBrowserExtensions(true)
		})
	}()
}

func (m *model) toggleBrowserExtension(id string, enabled bool) {
	if m == nil {
		return
	}
	signal.Update(m.Prefs, func(p prefs) prefs {
		items := slices.Clone(p.BrowserExtensions.Items)
		for i := range items {
			if items[i].ID == id {
				items[i].Enabled = enabled
				break
			}
		}
		p.BrowserExtensions.Items = items
		return p.normalized()
	})
	m.syncBrowserExtensions(false)
}

func (m *model) removeBrowserExtension(id string) {
	if m == nil {
		return
	}
	var removed guiprefs.BrowserExtensionEntry
	var found bool
	signal.Update(m.Prefs, func(p prefs) prefs {
		items := make([]guiprefs.BrowserExtensionEntry, 0, len(p.BrowserExtensions.Items))
		for _, item := range p.BrowserExtensions.Items {
			if item.ID == id {
				removed = item
				found = true
				continue
			}
			items = append(items, item)
		}
		p.BrowserExtensions.Items = items
		return p.normalized()
	})
	if !found {
		return
	}
	m.syncBrowserExtensions(false)
	if removed.Managed && removed.Path != "" {
		storeDir := m.browserExtensionsDir()
		go func() {
			_ = browserext.RemoveManaged(storeDir, removed.Path)
		}()
	}
}

func (m *model) triggerBrowserExtensionAction(wt *webTab, extID string, anchorRect ggui.Rect) {
	if m == nil || wt == nil || wt.Ctrl == nil || extID == "" {
		return
	}
	ctrl := wt.Ctrl
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err := ctrl.TriggerExtensionAction(ctx, extID, anchorRect)
		if err != nil && m.post != nil {
			m.post(func() {
				if m.toaster != nil {
					m.toaster.Push(ui.Toast(T("Browser extensions"), err.Error()).Destructive())
				}
			})
		}
	}()
}

func (m *model) openBrowserExtensionOptions(extID string) {
	if m == nil || extID == "" {
		return
	}
	var ctrl *ggui.WebViewController
	for _, wt := range m.layout.webTabs {
		if wt != nil && wt.Info.Kind == webTabNormal && wt.Ctrl != nil {
			ctrl = wt.Ctrl
			break
		}
	}
	if ctrl == nil {
		if m.toaster != nil {
			m.toaster.Push(ui.Toast(T("Browser extensions"), T("Open a browser tab first to view extension options.")))
		}
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err := ctrl.OpenExtensionOptions(ctx, extID)
		if err != nil && m.post != nil {
			m.post(func() {
				if m.toaster != nil {
					m.toaster.Push(ui.Toast(T("Browser extensions"), err.Error()).Destructive())
				}
			})
		}
	}()
}

func (m *model) refreshDiscoveredBrowserExts() {
	if m == nil || m.settings == nil {
		return
	}
	signal.Set(m.settings.BrowserExtsScanning, true)
	discover := browserext.Discover
	if m.web != nil && m.web.extDiscover != nil {
		discover = m.web.extDiscover
	}
	go func() {
		found := discover()
		if m.post != nil {
			m.post(func() {
				signal.Set(m.settings.BrowserDiscoveredExts, found)
				signal.Set(m.settings.BrowserExtsScanned, true)
				signal.Set(m.settings.BrowserExtsScanning, false)
			})
		}
	}()
}
