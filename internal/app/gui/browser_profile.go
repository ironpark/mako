package gui

import (
	"context"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"

	"github.com/ironpark/mako/internal/app/gui/signal"
	"github.com/ironpark/mako/internal/sys/browserprofile"
	"github.com/ironpark/mako/internal/wire/guiprefs"
)

// browserProfileRefreshInterval prevents re-reading the external browser
// database repeatedly when opening several tabs in quick succession, while
// still picking up newly completed logins automatically on later tab opens.
// browserProfileCacheTTL drops the in-memory cookie snapshot once idle so
// thousands of synced cookie strings do not stay pinned in Go heap indefinitely.
const (
	browserProfileRefreshInterval = 60 * time.Second
	browserProfileCacheTTL        = 2 * time.Minute
)

func browserProfileConfigKey(cfg guiprefs.BrowserProfileConfig) string {
	cfg = cfg.Normalized()
	if !cfg.Enabled() {
		return ""
	}
	return cfg.Browser + "\x00" + cfg.Profile + "\x00" + strings.Join(cfg.Domains, ",")
}

func browserTabAcceptsProfileCookies(kind webTabKind, cfg guiprefs.BrowserProfileConfig) bool {
	if !cfg.Enabled() {
		return false
	}
	switch kind {
	case webTabNormal:
		return true
	case webTabAgentVerify:
		return cfg.ShareWithAgent
	default:
		return false
	}
}

func toGGUICookies(in []browserprofile.Cookie) []ggui.WebViewCookie {
	if len(in) == 0 {
		return nil
	}
	out := make([]ggui.WebViewCookie, len(in))
	for i, c := range in {
		var ss ggui.WebViewCookieSameSite
		switch c.SameSite {
		case browserprofile.SameSiteNone:
			ss = ggui.WebViewCookieSameSiteNone
		case browserprofile.SameSiteLax:
			ss = ggui.WebViewCookieSameSiteLax
		case browserprofile.SameSiteStrict:
			ss = ggui.WebViewCookieSameSiteStrict
		default:
			ss = ggui.WebViewCookieSameSiteDefault
		}
		out[i] = ggui.WebViewCookie{
			Name:     c.Name,
			Value:    c.Value,
			Domain:   c.Domain,
			Path:     c.Path,
			Expires:  c.Expires,
			Secure:   c.Secure,
			HTTPOnly: c.HTTPOnly,
			SameSite: ss,
		}
	}
	return out
}

func (wm *webManager) cachedProfileCookies(cfg guiprefs.BrowserProfileConfig) (cookies []ggui.WebViewCookie, fresh bool) {
	if wm == nil {
		return nil, false
	}
	key := browserProfileConfigKey(cfg)
	if key == "" {
		return nil, false
	}
	now := wm.clock()
	wm.profileMu.Lock()
	defer wm.profileMu.Unlock()
	if wm.syncedKey != key {
		return nil, false
	}
	if !wm.syncedAt.IsZero() && now.Sub(wm.syncedAt) >= browserProfileCacheTTL {
		wm.syncedCookies = nil
		return nil, false
	}
	cookies = slices.Clone(wm.syncedCookies)
	fresh = !wm.syncedAt.IsZero() && now.Sub(wm.syncedAt) < browserProfileRefreshInterval
	return cookies, fresh
}

// expireStaleProfileCookies releases the cached cookie slice once it ages past
// browserProfileCacheTTL so idle windows do not retain full browser cookie jars.
func (wm *webManager) expireStaleProfileCookies() {
	if wm == nil {
		return
	}
	now := wm.clock()
	wm.profileMu.Lock()
	if len(wm.syncedCookies) > 0 && !wm.syncedAt.IsZero() && now.Sub(wm.syncedAt) >= browserProfileCacheTTL {
		wm.syncedCookies = nil
	}
	wm.profileMu.Unlock()
}

func (wm *webManager) invalidateBrowserProfileCache() {
	if wm == nil {
		return
	}
	wm.profileMu.Lock()
	wm.syncGen++
	wm.syncedKey = ""
	wm.syncedAt = time.Time{}
	wm.syncedCookies = nil
	wm.syncInFlight = false
	wm.profileMu.Unlock()
}

func (m *model) readConfiguredBrowserCookies(cfg guiprefs.BrowserProfileConfig) ([]browserprofile.Cookie, browserprofile.Profile, error) {
	if m != nil && m.web != nil && m.web.profileReader != nil {
		return m.web.profileReader(cfg)
	}
	prof, err := browserprofile.FindProfile(browserprofile.BrowserKind(cfg.Browser), cfg.Profile)
	if err != nil {
		return nil, browserprofile.Profile{}, err
	}
	cookies, err := browserprofile.ReadCookies(prof, browserprofile.ReadOptions{
		Domains: cfg.Domains,
	})
	return cookies, prof, err
}

func (m *model) discoverBrowserProfilesList() []browserprofile.Profile {
	if m != nil && m.web != nil && m.web.profileDiscover != nil {
		return m.web.profileDiscover()
	}
	return browserprofile.Discover()
}

// refreshBrowserProfiles scans installed browsers and profiles off the UI
// goroutine and updates Settings state.
func (m *model) refreshBrowserProfiles() {
	if m == nil || m.settings == nil {
		return
	}
	go func() {
		found := m.discoverBrowserProfilesList()
		if m.post != nil {
			m.post(func() {
				signal.Set(m.settings.BrowserProfiles, found)
				signal.Set(m.settings.BrowserProfilesLoaded, true)
			})
		}
	}()
}

// ensureBrowserProfilesLoaded triggers one initial discovery scan when Settings
// renders the browser profile card.
func (m *model) ensureBrowserProfilesLoaded() {
	if m == nil || m.settings == nil {
		return
	}
	if signal.Peek(m.settings.BrowserProfilesLoaded) {
		return
	}
	signal.Set(m.settings.BrowserProfilesLoaded, true)
	m.refreshBrowserProfiles()
}

// initialCookiesForTab returns the cached external browser cookies eligible for
// kind, and kicks off an async refresh when SyncOnOpen is enabled and the cache
// is cold or stale.
func (m *model) initialCookiesForTab(kind webTabKind) []ggui.WebViewCookie {
	if m == nil || m.web == nil {
		return nil
	}
	cfg := signal.Peek(m.Prefs).BrowserProfile.Normalized()
	if !browserTabAcceptsProfileCookies(kind, cfg) {
		return nil
	}
	cookies, fresh := m.web.cachedProfileCookies(cfg)
	if !fresh && cfg.SyncOnOpen {
		m.syncBrowserProfileCookies(false)
	}
	return cookies
}

// collectBrowserControllers returns live WebViewControllers matching includeAgent.
// UI goroutine only.
func (m *model) collectBrowserControllers(includeAgent bool) []*ggui.WebViewController {
	if m == nil {
		return nil
	}
	seen := map[*ggui.WebViewController]bool{}
	var out []*ggui.WebViewController
	add := func(wt *webTab) {
		if wt == nil || wt.Ctrl == nil || seen[wt.Ctrl] {
			return
		}
		if wt.Info.Kind == webTabArtifact {
			return
		}
		if wt.Info.Kind == webTabAgentVerify && !includeAgent {
			return
		}
		seen[wt.Ctrl] = true
		out = append(out, wt.Ctrl)
	}
	for _, wt := range m.layout.webTabs {
		add(wt)
	}
	if m.web != nil {
		for _, wt := range m.web.panelTabs {
			add(wt)
		}
		for _, wt := range m.web.blockTabs {
			add(wt)
		}
	}
	return out
}

// syncBrowserProfileCookies reads cookies from the configured external browser
// profile in a background goroutine, caches them strictly in memory, and pushes
// them to every open eligible browser tab.
func (m *model) syncBrowserProfileCookies(userInitiated bool) {
	if m == nil || m.web == nil {
		return
	}
	cfg := signal.Peek(m.Prefs).BrowserProfile.Normalized()
	if !cfg.Enabled() {
		if userInitiated && m.toaster != nil {
			m.toaster.Push(ui.Toast(T("Browser login profile"), T("Choose a source browser first.")))
		}
		return
	}
	key := browserProfileConfigKey(cfg)

	m.web.profileMu.Lock()
	if m.web.syncInFlight && !userInitiated {
		m.web.profileMu.Unlock()
		return
	}
	m.web.syncGen++
	gen := m.web.syncGen
	m.web.syncInFlight = true
	m.web.profileMu.Unlock()

	if m.settings != nil {
		signal.Set(m.settings.BrowserProfileSyncing, true)
		signal.Set(m.settings.BrowserProfileErr, "")
	}

	go func() {
		rawCookies, prof, err := m.readConfiguredBrowserCookies(cfg)
		if err != nil {
			m.web.profileMu.Lock()
			stale := m.web.syncGen != gen
			if !stale {
				m.web.syncInFlight = false
			}
			m.web.profileMu.Unlock()
			if stale {
				return
			}
			if m.post != nil {
				m.post(func() {
					if m.settings != nil {
						signal.Set(m.settings.BrowserProfileSyncing, false)
						signal.Set(m.settings.BrowserProfileErr, err.Error())
					}
					if userInitiated && m.toaster != nil {
						m.toaster.Push(ui.Toast(T("Could not sync browser cookies"), err.Error()).Destructive())
					}
				})
			}
			return
		}

		gguiCookies := toGGUICookies(rawCookies)
		now := m.web.clock()
		m.web.profileMu.Lock()
		stale := m.web.syncGen != gen
		if !stale {
			m.web.syncedKey = key
			m.web.syncedAt = now
			m.web.syncedCookies = gguiCookies
		}
		m.web.profileMu.Unlock()
		if stale {
			return
		}

		// Collect live eligible controllers on the UI goroutine, then call
		// SetCookies from a worker goroutine (never on the UI goroutine).
		if m.post == nil {
			m.web.profileMu.Lock()
			if m.web.syncGen == gen {
				m.web.syncInFlight = false
			}
			m.web.profileMu.Unlock()
			return
		}
		m.post(func() {
			ctrls := m.collectBrowserControllers(cfg.ShareWithAgent)
			go func() {
				var pushErr error
				if len(gguiCookies) > 0 {
					for _, ctrl := range ctrls {
						ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
						err := ctrl.SetCookies(ctx, gguiCookies)
						cancel()
						if err != nil && pushErr == nil {
							pushErr = err
						}
					}
				}
				m.web.profileMu.Lock()
				still := m.web.syncGen == gen
				if still {
					m.web.syncInFlight = false
				}
				m.web.profileMu.Unlock()
				if !still {
					return
				}
				browserName := cfg.Browser
				if spec, ok := browserprofile.LookupBrowser(browserprofile.BrowserKind(cfg.Browser)); ok {
					browserName = spec.Name
				}
				profLabel := prof.Name
				if profLabel == "" {
					profLabel = prof.ID
				}
				if profLabel == "" {
					profLabel = T("Default")
				}
				status := Tf("Synced %d cookies from %s (%s).", len(gguiCookies), browserName, profLabel)
				m.post(func() {
					if m.settings != nil {
						signal.Set(m.settings.BrowserProfileSyncing, false)
						signal.Set(m.settings.BrowserProfileStatus, status)
						if pushErr != nil {
							signal.Set(m.settings.BrowserProfileErr, pushErr.Error())
						} else {
							signal.Set(m.settings.BrowserProfileErr, "")
						}
					}
					if userInitiated && m.toaster != nil {
						if pushErr != nil {
							m.toaster.Push(ui.Toast(T("Browser cookies synced with warning"), pushErr.Error()).Destructive())
						} else {
							m.toaster.Push(ui.Toast(T("Browser login profile"), status))
						}
					}
				})
			}()
		})
	}()
}

// clearBrowserProfileCookies drops the in-memory synced cookie snapshot and
// clears cookies from all currently open Mako browser tabs.
func (m *model) clearBrowserProfileCookies() {
	if m == nil || m.web == nil {
		return
	}
	m.web.invalidateBrowserProfileCache()
	ctrls := m.collectBrowserControllers(true)
	if m.settings != nil {
		signal.Set(m.settings.BrowserProfileSyncing, true)
		signal.Set(m.settings.BrowserProfileErr, "")
	}
	go func() {
		var firstErr error
		for _, ctrl := range ctrls {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			err := ctrl.DeleteAllCookies(ctx)
			cancel()
			if err != nil && firstErr == nil {
				firstErr = err
			}
		}
		if m.post == nil {
			return
		}
		m.post(func() {
			if m.settings != nil {
				signal.Set(m.settings.BrowserProfileSyncing, false)
				if firstErr != nil {
					signal.Set(m.settings.BrowserProfileErr, firstErr.Error())
				} else {
					signal.Set(m.settings.BrowserProfileErr, "")
					signal.Set(m.settings.BrowserProfileStatus, T("Cleared synced browser cookies."))
				}
			}
			if m.toaster != nil {
				if firstErr != nil {
					m.toaster.Push(ui.Toast(T("Could not clear browser cookies"), firstErr.Error()).Destructive())
				} else {
					m.toaster.Push(ui.Toast(T("Browser login profile"), T("Cleared synced browser cookies.")))
				}
			}
		})
	}()
}
